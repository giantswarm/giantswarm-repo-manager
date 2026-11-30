package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/giantswarm/devctl/v8/pkg/circleciclient"
	"github.com/giantswarm/devctl/v8/pkg/reposetup"
	"github.com/giantswarm/devctl/v8/pkg/reposetup/reconcile"
	tooldescmcpgo "github.com/giantswarm/mcp-toolkit/tooldesc/mcpgo"
	"github.com/google/go-github/v93/github"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/giantswarm-repo-manager/internal/collect"
	"github.com/giantswarm/giantswarm-repo-manager/internal/inventory"
)

// ToolWatchRepository follows a new repository to readiness.
const ToolWatchRepository = "watch_repository"

const argTimeout = "timeout"

// The watch's bounds: how often GitHub is read, how long the release's
// statuses must stay unchanged before they count — CircleCI posts one status
// per job as the job starts, 20–60 s apart, so a green set between two jobs
// is not the pipeline's verdict — how long one call waits without being
// told, and the most it may wait — under the MCPServer's 180 s.
const (
	DefaultWatchInterval = 5 * time.Second
	DefaultWatchSettle   = 60 * time.Second
	DefaultWatchTimeout  = 120
	MaxWatchTimeout      = 150
)

// contextImagePush is the CircleCI job that pushes the image, reported on a
// repository whose default branch carries a Dockerfile; a chart's jobs name
// chart (build-chart, push-chart).
const contextImagePush = "push-to-registries"

// The phases of a new repository, in order: the declaration pull request is
// open, merged, the reconciler created the repository, its default branch
// carries the scaffold, the reconciler run of that pull request has
// reported, and the
// first release exists with its tag pipeline's workflows green — or, where
// the manager reads no tag pipeline or its read finds no workflow (an OAuth
// follow without a token), its CircleCI statuses green, complete for the
// declaration and settled. A repository whose release workflow is
// not auto-release (withoutRelease) has no release to wait for: it is ready
// once set up. One without CI (withoutCI) whose auto-release still cuts a
// release is released once the release exists: no pipeline builds it.
const (
	PhaseDeclared   = "declared"
	PhaseMerged     = "merged"
	PhaseCreated    = "created"
	PhaseScaffolded = "scaffolded"
	PhaseSetUp      = "setUp"
	PhaseReleased   = "released"
)

// Watch is watch_repository's result: the phases done so far with when each
// was reached, whether a phase was reached during the call, and whether the
// repository is ready, still pending or failed.
type Watch struct {
	// Repository and PullRequest are the URLs on GitHub.
	Repository  string  `json:"repository"`
	PullRequest string  `json:"pullRequest,omitempty"`
	Phases      []Phase `json:"phases"`
	// Changed says a phase was reached during the call that was not done
	// when it started; the call returns as soon as one is. False when the
	// call ended ready, failed or on its timeout without a new phase.
	Changed bool `json:"changed"`
	// Ready says every phase is done without a failure.
	Ready bool `json:"ready"`
	// WithoutRelease says the entry's release workflow is not auto-release
	// (gen.ci.releaseWorkflow, else auto-release with gen.ci.generate: true):
	// no release comes, so it is ready once set up, without a released
	// phase.
	WithoutRelease bool `json:"withoutRelease,omitempty"`
	// WithoutCI says the repository is declared without CI
	// (gen.ci.generate false or absent): no CircleCI pipeline builds a
	// release, so one is released once it exists.
	WithoutCI bool `json:"withoutCI,omitempty"`
	// Pending names the phase still waited for when the call's timeout ran
	// out; empty when ready or failed.
	Pending string `json:"pending,omitempty"`
	// PendingReason says why the pending phase could not be decided on the
	// last read — a read GitHub or CircleCI refused, the statuses no
	// identity reads, or, once CircleCI builds the release, the tag
	// pipeline's workflows and their states (the statuses reported and what
	// is still awaited, where the manager reads no tag pipeline or its read
	// finds no workflow, an OAuth follow without a token); empty when
	// the phase is simply not reached yet.
	PendingReason string `json:"pendingReason,omitempty"`
	// Failure names the phase that failed and why; the phases before it are
	// done.
	Failure *Failure `json:"failure,omitempty"`
	// Release is the first release once it exists.
	Release *WatchRelease `json:"release,omitempty"`
	// Findings are the reconciler run's findings for a person, once it has
	// reported (a default icon, an unchecked step, …); they do not fail the
	// setUp phase unless they refuse the entry.
	Findings []reconcile.Finding `json:"findings,omitempty"`
	// Waited is how many seconds this call blocked.
	Waited int `json:"waited"`
}

// Phase is one phase done, with when it was reached and how many seconds
// after the phase before it.
type Phase struct {
	Name    string    `json:"name"`
	At      time.Time `json:"at"`
	Seconds int       `json:"seconds"`
}

// Failure is the phase that failed and why.
type Failure struct {
	Phase  string `json:"phase"`
	Reason string `json:"reason"`
}

// WatchRelease is the first release.
type WatchRelease struct {
	Tag string `json:"tag"`
	URL string `json:"url"`
}

func (t *tools) registerWatch(s *mcpserver.MCPServer) {
	s.AddTool(mcp.NewTool(ToolWatchRepository,
		tooldescmcpgo.Describe("After create_repository, follow the new repository until ready or a phase fails. Call again while changed or pending.",
			"Phases: declared, merged, created, scaffolded, setUp, released. Returns when ready, when a phase fails (failure says why; the watch ends), "+
				"when a phase completes (changed: true — tell the person) or at timeout (pending names the phase); pendingReason says what is awaited. "+
				"A repository without a release (withoutRelease: true) is ready once set up. "+
				"Without a CircleCI GitHub App pipeline, released stays pending; pendingReason says how it gets set up."),
		readOnly(),
		mcp.WithString(argRepository, mcp.Required(), mcp.Description("Repository name, with or without the org.")),
		mcp.WithNumber(argPullRequest, mcp.Required(), mcp.Description("The declaration pull request's number in the team files repository (create_repository's pullRequest.number).")),
		mcp.WithNumber(argTimeout, mcp.Description(fmt.Sprintf("Seconds to wait before answering with what is pending (default %d, at most %d — under the MCPServer's 180 s).", DefaultWatchTimeout, MaxWatchTimeout)),
			mcp.DefaultNumber(DefaultWatchTimeout), mcp.Max(MaxWatchTimeout)),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return result(t.watch(ctx, req.GetArguments()))
	})
}

// watchInterval is how often the watch reads GitHub.
func (d Deps) watchInterval() time.Duration {
	if d.WatchInterval > 0 {
		return d.WatchInterval
	}
	return DefaultWatchInterval
}

// watchSettle is how long the release's statuses must stay unchanged before
// the released phase is done.
func (d Deps) watchSettle() time.Duration {
	if d.WatchSettle > 0 {
		return d.WatchSettle
	}
	return DefaultWatchSettle
}

// watch reads the phases until the repository is ready, a phase fails, a
// phase completes that was not complete at the start, or the timeout runs
// out.
func (t *tools) watch(ctx context.Context, args map[string]any) (*Watch, error) {
	if t.d.Inventory == nil {
		return nil, errors.New("inventory store not configured (VALKEY_ADDR): the setUp phase is read from the record")
	}
	name, err := t.repositoryName(args)
	if err != nil {
		return nil, err
	}
	pr := int(number(args, argPullRequest, 0))
	if pr <= 0 {
		return nil, fmt.Errorf("%s is required: the declaration pull request's number", argPullRequest)
	}
	timeout := number(args, argTimeout, DefaultWatchTimeout)
	if timeout <= 0 || timeout > MaxWatchTimeout {
		return nil, fmt.Errorf("%s must be above 0 and at most %d seconds (the MCPServer's 180 s bound the call)", argTimeout, MaxWatchTimeout)
	}
	p, err := t.caller(ctx)
	if err != nil {
		return nil, err
	}
	w := &watcher{t: t, p: p, name: name, number: pr, out: &Watch{Phases: []Phase{}}}
	start := time.Now()
	deadline := start.Add(time.Duration(timeout * float64(time.Second)))
	if err := w.advance(ctx); err != nil {
		return nil, err
	}
	// The phases are done in order and stay done: one more than at the
	// start is the change the call returns on.
	known := len(w.out.Phases)
	for !w.out.Ready && w.out.Failure == nil && !w.out.Changed {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		if err := sleep(ctx, min(t.d.watchInterval(), remaining)); err != nil {
			return nil, err
		}
		if err := w.advance(ctx); err != nil {
			return nil, err
		}
		w.out.Changed = len(w.out.Phases) > known
	}
	w.out.Waited = int(time.Since(start).Round(time.Second) / time.Second)
	return w.out, nil
}

// sleep waits d unless ctx ends first.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// watcher is one watch: the caller, the repository and the pull request,
// and the phases reached so far.
type watcher struct {
	t      *tools
	p      *person
	name   string
	number int
	out    *Watch
	// branch is the default branch, from the created phase.
	branch string
	// flavours are the declaration's, from the record read in the setUp
	// phase: they say whether a chart job is expected on the release.
	flavours []string
	// ci is the record's CI block, from the same record: its jobs and their
	// filters say which statuses only the tag pipeline posts.
	ci *inventory.CI
	// knowsEntry says the record read in the setUp phase carries the
	// declaration; ciGenerate and releaseWorkflow are its gen.ci.generate
	// (nil when the entry does not say) and gen.ci.releaseWorkflow.
	knowsEntry      bool
	ciGenerate      *bool
	releaseWorkflow string
	// run is the reconciler run, from the setUp phase.
	run *inventory.LastRun
	// dockerfile says whether the default branch carries a Dockerfile — the
	// image push job's condition — once read; nil before.
	dockerfile *bool
	// private says the repository is private, from the created phase: an
	// anonymous CircleCI client does not read its pipelines.
	private bool
	// pipeline is the release's tag pipeline on CircleCI once found; later
	// reads list its workflows alone.
	pipeline *circleciclient.Pipeline
	// listedPending says devctl's pending pass picks the repository, read on
	// every released read (readListedPending): its record carries
	// circleci-pipeline-missing and its row passes pendingRow.
	listedPending bool
}

// outcome is what one read of a phase found: done at a time, failed for a
// reason, or neither — pending, with the reason it could not be decided
// when a read was refused.
type outcome struct {
	done   bool
	failed bool
	at     time.Time
	reason string
}

func done(at time.Time) outcome    { return outcome{done: true, at: at} }
func failed(reason string) outcome { return outcome{failed: true, reason: reason} }

// undecided is a phase left pending with why it could not be decided: a read
// refused, no identity that makes it, or the release's statuses still
// awaited — a fact about the phase, never the tool's error.
func undecided(reason string) outcome { return outcome{reason: reason} }

// decided says whether the outcome settles the phase for now: failed, or
// pending with what is awaited named.
func (o outcome) decided() bool { return o.failed || o.reason != "" }

var pending = outcome{}

// advance reads the phases after the ones done, in order, until one is
// pending or failed, or all are done — through setUp for a repository
// without a release. An error is the tool's own: a wrong
// argument or the inventory store, never a read GitHub refused.
func (w *watcher) advance(ctx context.Context) error {
	checks := []struct {
		name  string
		check func(context.Context) (outcome, error)
	}{
		{PhaseDeclared, w.declared}, {PhaseMerged, w.merged}, {PhaseCreated, w.created},
		{PhaseScaffolded, w.scaffolded}, {PhaseSetUp, w.setUp}, {PhaseReleased, w.released},
	}
	for _, c := range checks[len(w.out.Phases):] {
		o, err := c.check(ctx)
		if err != nil {
			return err
		}
		switch {
		case o.failed:
			w.out.Failure = &Failure{Phase: c.name, Reason: o.reason}
			w.out.Pending, w.out.PendingReason = "", ""
			return nil
		case !o.done:
			w.out.Pending, w.out.PendingReason = c.name, o.reason
			return nil
		}
		ph := Phase{Name: c.name, At: o.at.UTC()}
		if n := len(w.out.Phases); n > 0 {
			ph.Seconds = int(ph.At.Sub(w.out.Phases[n-1].At).Round(time.Second) / time.Second)
		}
		w.out.Phases = append(w.out.Phases, ph)
		if c.name == PhaseSetUp {
			w.out.WithoutCI = w.withoutCI()
			if w.withoutRelease() {
				w.out.WithoutRelease = true
				break
			}
		}
	}
	w.out.Ready, w.out.Pending, w.out.PendingReason = true, "", ""
	return nil
}

func (w *watcher) org() string { return w.t.org() }

// created: the repository exists.
func (w *watcher) created(ctx context.Context) (outcome, error) {
	repo, resp, err := w.p.gh.Repositories.Get(ctx, w.org(), w.name)
	switch {
	case notFound(resp, err):
		return pending, nil
	case err != nil:
		return undecided(fmt.Sprintf("read %s/%s as you: %v", w.org(), w.name, err)), nil
	}
	w.out.Repository, w.branch, w.private = repo.GetHTMLURL(), repo.GetDefaultBranch(), repo.GetPrivate()
	return done(repo.GetCreatedAt().Time), nil
}

// scaffolded: the default branch has a head commit — the scaffold, pushed
// as one commit.
func (w *watcher) scaffolded(ctx context.Context) (outcome, error) {
	commits, resp, err := w.p.gh.Repositories.ListCommits(ctx, w.org(), w.name, &github.CommitsListOptions{SHA: w.branch, ListOptions: github.ListOptions{PerPage: 1}})
	switch {
	case resp != nil && resp.StatusCode == http.StatusConflict, notFound(resp, err):
		// An empty repository answers 409; a branch not yet pushed 404.
		return pending, nil
	case err != nil:
		return undecided(fmt.Sprintf("read the commits of %s/%s as you: %v", w.org(), w.name, err)), nil
	case len(commits) == 0:
		return pending, nil
	}
	return done(commits[0].GetCommit().GetCommitter().GetDate().Time), nil
}

// pull reads the declaration pull request as the caller. Without the pull
// request the outcome stands: a refused read leaves the phase pending; a
// number that does not exist is the tool's error.
func (w *watcher) pull(ctx context.Context) (*github.PullRequest, outcome, error) {
	r := w.p.repo
	pr, resp, err := r.Client.PullRequests.Get(ctx, r.Owner, r.Name, w.number)
	switch {
	case notFound(resp, err):
		return nil, pending, fmt.Errorf("%s/%s#%d does not exist: pass the pull request number create_repository answered", r.Owner, r.Name, w.number)
	case err != nil:
		return nil, undecided(fmt.Sprintf("read %s/%s#%d as you: %v", r.Owner, r.Name, w.number, err)), nil
	}
	return pr, pending, nil
}

// declared: the pull request is open and declares this repository.
func (w *watcher) declared(ctx context.Context) (outcome, error) {
	pr, o, err := w.pull(ctx)
	if pr == nil {
		return o, err
	}
	if !strings.Contains(pr.GetTitle()+"\n"+pr.GetBody(), w.name) {
		return failed(fmt.Sprintf("%s does not declare %s: it names neither in its title nor in its body", pr.GetHTMLURL(), w.name)), nil
	}
	w.out.PullRequest = pr.GetHTMLURL()
	return done(pr.GetCreatedAt().Time), nil
}

// merged: the pull request is merged; closed without a merge fails.
func (w *watcher) merged(ctx context.Context) (outcome, error) {
	pr, o, err := w.pull(ctx)
	if pr == nil {
		return o, err
	}
	switch {
	case pr.GetMerged():
		return done(pr.GetMergedAt().Time), nil
	case pr.GetState() == "closed":
		return failed(fmt.Sprintf("%s was closed without being merged", pr.GetHTMLURL())), nil
	}
	return pending, nil
}

// setUp: the record's last run is the one of the pull request, or a later
// run that finished after the merge (setUpRun). Its failed steps fail the
// phase, so does a refused entry (the entry step's findings); the other
// findings are carried for the person. A run the poller gave up as missing
// after the merge fails the phase; one it still expects keeps it pending.
func (w *watcher) setUp(ctx context.Context) (outcome, error) {
	rec, err := w.t.d.Inventory.Get(ctx, w.org()+"/"+w.name)
	switch {
	case errors.Is(err, inventory.ErrNotFound):
		return pending, nil
	case err != nil:
		return pending, err
	}
	if rec.Declaration != nil {
		d := rec.Declaration
		w.knowsEntry, w.flavours, w.ciGenerate, w.releaseWorkflow = true, d.Flavours, d.CIGenerate, d.ReleaseWorkflow
	}
	w.ci = rec.CI
	if p := rec.Setup.PendingRun; p.Follows(w.number) && p.MergedAt == nil && w.t.d.Collector != nil {
		// The pull request merged (the phase before this one) and the poller
		// has not read the merge yet: wake it, so the run is looked for at
		// the pending cadence rather than from the poller's next tick.
		w.t.d.Collector.WakeReconciler()
	}
	if m := rec.Setup.MissingRun; m != nil && m.Follows(w.number) && m.MergedAt != nil {
		return failed(rec.MissingRunFinding().Message), nil
	}
	run := rec.Setup.LastRun
	if !w.setUpRun(run, rec.Setup.PendingRun) {
		return pending, nil
	}
	w.run = run
	w.out.Findings = run.Result.Findings()
	if fs := run.Result.Failed(); len(fs) > 0 {
		reasons := make([]string, 0, len(fs))
		for _, f := range fs {
			reasons = append(reasons, fmt.Sprintf("the %s step failed: %s", f.Step, f.Summary))
		}
		return failed(strings.Join(reasons, "; ") + " (" + run.RunURL + ")"), nil
	}
	if s := run.Result.Step(reconcile.StepEntry); s != nil {
		return failed(fmt.Sprintf("the reconciler refused the entry and ran no step: %s (%s)", findingsText(s.Findings), run.RunURL)), nil
	}
	return done(run.Timestamp), nil
}

// setUpRun says whether run sets the repository up for the watch: the run
// of the pull request, or — once a nightly run, an Align now or another
// pull request's run has replaced it on the record — a run that finished
// after the merge while the poller expects no run of the pull request any
// more. A run from before the merge says nothing about the declaration.
func (w *watcher) setUpRun(run *inventory.LastRun, expected *inventory.PendingRun) bool {
	switch {
	case run == nil:
		return false
	case run.Change != nil && run.Change.PullRequest != nil && run.Change.PullRequest.Number == w.number:
		return true
	case expected.Follows(w.number):
		return false
	}
	merged, ok := w.reached(PhaseMerged)
	return ok && run.Timestamp.After(merged)
}

// reached is when the phase named was reached, if it is done.
func (w *watcher) reached(name string) (time.Time, bool) {
	for _, p := range w.out.Phases {
		if p.Name == name {
			return p.At, true
		}
	}
	return time.Time{}, false
}

// withoutCI says the repository is declared without CI, as the setUp
// phase's record shows the entry: gen.ci.generate false, or absent, which
// align-files reads the same way. The reconciler scaffolds no pipeline; a
// CircleCI configuration a template left behind changes nothing. A record
// that does not know the declaration says nothing.
func (w *watcher) withoutCI() bool {
	return w.knowsEntry && (w.ciGenerate == nil || !*w.ciGenerate)
}

// withoutRelease says no release comes, as the setUp phase's record shows
// the entry: its release workflow is not auto-release (autoReleases). A
// record that does not know the declaration waits for the release.
func (w *watcher) withoutRelease() bool {
	ci := &reposetup.CIFields{Generate: w.ciGenerate, ReleaseWorkflow: w.releaseWorkflow}
	return w.knowsEntry && !autoReleases(&reposetup.Fields{Gen: &reposetup.GenFields{CI: ci}})
}

// released: the first release exists (read as the caller) and, where the
// manager reads the tag pipeline on CircleCI (readsTagPipeline), its
// workflows decide (tagPipelineVerdict). Elsewhere, and where that read
// finds no workflow (an OAuth follow without a token), the CircleCI statuses on
// its commit must be green, complete and settled — read as the
// inventory App, the identity of the unattended reads: the caller's token
// through the App giantswarm-repo-manager has no statuses permission. A
// failing status fails the phase at once. Until the tag pipeline itself has
// reported on the commit, the reconciler run's release step decides — the
// first tag's commit is the default branch head, which the branch pipeline
// builds too: a branch pipeline's green statuses there never make the
// release, and a tag no pipeline built (missed-tag-build) is nobody's to
// wait for, unless no GitHub App pipeline exists yet: the reconciler creates
// none, a member of the owning team creates it with their own CircleCI login
// (`devctl repo follow-circleci`, or their devctl on a later command)
// and it runs the tag then, so the phase waits saying so (awaitingPipeline)
// until the GitHub App pipeline has built the tag (appBuiltTag).
// Without the inventory App the release step alone decides, and the pending
// phase says so.
func (w *watcher) released(ctx context.Context) (outcome, error) {
	w.readListedPending(ctx)
	rel, resp, err := w.p.gh.Repositories.GetLatestRelease(ctx, w.org(), w.name)
	switch {
	case notFound(resp, err):
		return pending, nil
	case err != nil:
		return undecided(fmt.Sprintf("read the releases of %s/%s as you: %v", w.org(), w.name, err)), nil
	}
	tag := rel.GetTagName()
	w.out.Release = &WatchRelease{Tag: tag, URL: rel.GetHTMLURL()}
	if w.withoutCI() {
		return done(rel.GetPublishedAt().Time), nil
	}
	if w.readsTagPipeline() {
		if o, ok := w.tagPipelineVerdict(ctx, tag); ok {
			return o, nil
		}
		// CircleCI hid the tag pipeline's workflows: the statuses decide.
	}
	if w.t.d.App == nil {
		if o := w.releaseStepVerdict(tag); o.decided() {
			return o, nil
		}
		return undecided(fmt.Sprintf("the CircleCI statuses on %s are not read — %v; the reconciler run's release step alone decides", tag, ErrNoApp)), nil
	}
	st, _, err := w.t.d.App.Installation().Repositories.GetCombinedStatus(ctx, w.org(), w.name, tag, &github.ListOptions{PerPage: 100})
	if err != nil {
		return undecided(fmt.Sprintf("read the statuses of %s/%s@%s as the inventory App: %v", w.org(), w.name, tag, err)), nil
	}
	// While the run found no pipeline — it may predate the one the person
	// created — only a build of the tag on the GitHub App pipeline hands the
	// commit to the statuses, by the engine's rule, whatever jobs reported:
	// an OAuth follow posts the tag pipeline's own jobs too.
	if w.awaitingPipeline() != "" {
		o := w.releaseStepVerdict(tag)
		if o.failed || st.GetTotalCount() == 0 {
			return o, nil
		}
		built, err := w.appBuiltTag(ctx, tag, releasedAt(rel))
		switch {
		case err != nil:
			return undecided(fmt.Sprintf("read the CircleCI statuses of %s/%s@%s as the inventory App: %v", w.org(), w.name, tag, err)), nil
		case !built:
			return o, nil
		}
	} else if !w.tagPipelineReported(tag, st) {
		if o := w.releaseStepVerdict(tag); o.failed || st.GetTotalCount() == 0 {
			return o, nil
		}
	}
	return w.statusesVerdict(ctx, tag, st)
}

// releasedAt is when the release was published, else created, as the
// engine reads it.
func releasedAt(rel *github.RepositoryRelease) time.Time {
	if at := rel.GetPublishedAt(); !at.IsZero() {
		return at.Time
	}
	return rel.GetCreatedAt().Time
}

// appBuiltTag says whether the CircleCI GitHub App posted a status of a
// build of the tag on its commit, by the engine's rule (devctl
// reconcile.TagBuildStatuses): a workflow started after the release.
// Another system's status, an OAuth follow's, and the branch build of the
// commit that started before the release are not one. A branch build
// started after the release is, as for the engine: statuses do not name
// the ref.
func (w *watcher) appBuiltTag(ctx context.Context, tag string, published time.Time) (bool, error) {
	statuses, err := reconcile.ListCircleCIStatuses(ctx, w.t.d.App.Installation(), w.org(), w.name, tag)
	if err != nil {
		return false, err
	}
	return len(reconcile.TagBuildStatuses(reconcile.AppStatuses(statuses), published)) > 0, nil
}

// readsTagPipeline says whether the manager reads the repository's tag
// pipeline on CircleCI: it holds a client, with a token or — for a public
// repository — anonymously.
func (w *watcher) readsTagPipeline() bool {
	return w.t.d.CircleCI != nil && (w.t.d.TagPipelines == TagPipelinesToken || !w.private)
}

// tagPipelineVerdict is the released phase from the tag's own pipeline on
// CircleCI, by the release watch's rule (collect.TagPipeline): a failed
// workflow fails the phase with its failed jobs; every workflow that ran
// green, none still moving, is done — no settle window, a workflow's status
// is the pipeline's verdict; otherwise pending with the workflows and their
// states. Before CircleCI has a pipeline for the tag, the reconciler run's
// release step decides: a tag no pipeline built fails the phase with its
// fix, anything else keeps waiting. A read CircleCI refuses keeps the phase
// pending with the refusal — except the workflow listing CircleCI answers
// 404 without a token: then the workflows are read through the target URLs
// of the release commit's statuses (collect.ReadTagPipelineByTargets), as
// the inventory App reads them. ok false says that read found no workflow
// (an OAuth follow's job, which CircleCI does not answer without a token,
// or no status yet): the statuses decide the phase instead.
func (w *watcher) tagPipelineVerdict(ctx context.Context, tag string) (o outcome, ok bool) {
	cc, slug := w.t.d.CircleCI, w.org()+"/"+w.name
	if w.pipeline == nil || w.pipeline.VCS.Tag != tag {
		p, err := cc.FindPipelineByTag(ctx, w.org(), w.name, tag)
		switch {
		case err != nil:
			return undecided(fmt.Sprintf("read the pipelines of %s on CircleCI: %v", slug, err)), true
		case p == nil:
			if o := w.releaseStepVerdict(tag); o.decided() {
				return o, true
			}
			return undecided(fmt.Sprintf("CircleCI has no pipeline for %s of %s yet", tag, slug)), true
		}
		w.pipeline = p
	}
	tp, err := collect.ReadTagPipeline(ctx, cc, w.org(), w.name, w.pipeline)
	if circleciclient.IsNotFound(err) {
		if w.t.d.App == nil {
			return outcome{}, false
		}
		st, _, serr := w.t.d.App.Installation().Repositories.GetCombinedStatus(ctx, w.org(), w.name, tag, &github.ListOptions{PerPage: 100})
		if serr != nil {
			return undecided(fmt.Sprintf("read the statuses of %s/%s@%s as the inventory App: %v", w.org(), w.name, tag, serr)), true
		}
		targets := circleCITargets(st)
		tp, err = collect.ReadTagPipelineByTargets(ctx, cc, w.org(), w.name, w.pipeline.Number, targets)
		if err == nil && len(tp.Workflows) == 0 && !allNameWorkflows(targets) {
			return outcome{}, false
		}
		if unseen := tp.Unseen(circleCIContexts(st), w.ci, tag); err == nil && !tp.Red() && len(unseen) > 0 {
			return undecided(fmt.Sprintf("the tag pipeline of %s, pipeline %d (%s): another pipeline's statuses on the commit hide its jobs %s — waiting for the tag pipeline's own",
				tag, tp.Pipeline.Number, tp.Pipeline.URL, strings.Join(unseen, ", "))), true
		}
	}
	if err != nil {
		return undecided(fmt.Sprintf("read the tag pipeline of %s on CircleCI (%s): %v", tag, tp.Pipeline.URL, err)), true
	}
	line := fmt.Sprintf("the tag pipeline of %s, pipeline %d (%s)", tag, tp.Pipeline.Number, tp.Pipeline.URL)
	switch {
	case tp.Red():
		return failed(fmt.Sprintf("%s is red: %s — failed %s (%s)", line, strings.Join(tp.Workflows, ", "), strings.Join(tp.Failed, ", "), tp.Pipeline.Workflow)), true
	case tp.Built():
		return done(time.Now()), true
	case tp.Running:
		return undecided(fmt.Sprintf("%s: %s — waiting for the running workflows", line, strings.Join(tp.Workflows, ", "))), true
	case len(tp.Workflows) == 0:
		return undecided(line + ": no workflow yet"), true
	}
	return undecided(fmt.Sprintf("%s: %s — no workflow has run yet", line, strings.Join(tp.Workflows, ", "))), true
}

// allNameWorkflows says whether every target URL names its CircleCI
// workflow (a GitHub App pipeline's status), and there is one at least:
// such statuses that led to no workflow of the tag pipeline are another
// pipeline's, and the tag pipeline has not reported yet. An OAuth follow's
// job URL names no workflow, and CircleCI does not answer it without a
// token: where one is among the targets, the statuses decide.
func allNameWorkflows(targets []string) bool {
	for _, raw := range targets {
		u, err := url.Parse(raw)
		if err != nil || u.Host != "app.circleci.com" {
			return false
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		namesOne := len(parts) >= 2 && parts[0] == "workflow" || len(parts) >= 7 && parts[0] == "pipelines" && parts[5] == "workflows"
		if !namesOne {
			return false
		}
	}
	return len(targets) > 0
}

// circleCIContexts are the `ci/circleci:` status contexts of a commit.
func circleCIContexts(st *github.CombinedStatus) []string {
	var out []string
	for _, s := range st.Statuses {
		if strings.HasPrefix(s.GetContext(), inventory.CircleCIContext) {
			out = append(out, s.GetContext())
		}
	}
	return out
}

// circleCITargets are the target URLs of the `ci/circleci:` statuses of a
// commit.
func circleCITargets(st *github.CombinedStatus) []string {
	var out []string
	for _, s := range st.Statuses {
		if strings.HasPrefix(s.GetContext(), inventory.CircleCIContext) && s.GetTargetURL() != "" {
			out = append(out, s.GetTargetURL())
		}
	}
	return out
}

// tagPipelineReported says whether a status on the release's commit is the
// tag pipeline's for certain: its job is one the pipeline runs on the tag
// and not on the default branch (inventory.CI.TagOnly).
func (w *watcher) tagPipelineReported(tag string, st *github.CombinedStatus) bool {
	contexts := make([]string, 0, len(st.Statuses))
	for _, s := range st.Statuses {
		contexts = append(contexts, s.GetContext())
	}
	return inventory.Reported(contexts, w.ci.TagOnly(tag, w.branch))
}

// statusesVerdict is the released phase once CircleCI has reported on the
// release: a red status fails it at once; a pending status, a job the
// declaration implies that has not reported, or a set younger than the
// settle window keep it pending, with the statuses reported and what is
// awaited as the reason.
func (w *watcher) statusesVerdict(ctx context.Context, tag string, st *github.CombinedStatus) (outcome, error) {
	var red, waiting, reported []string
	for _, s := range st.Statuses {
		reported = append(reported, s.GetContext()+" ("+s.GetState()+")")
		switch s.GetState() {
		case "success":
		case "pending":
			waiting = append(waiting, s.GetContext())
		default:
			red = append(red, s.GetContext()+" ("+s.GetState()+")")
		}
	}
	if len(red) > 0 {
		return failed(fmt.Sprintf("the CircleCI statuses on %s are %s: %s", tag, st.GetState(), strings.Join(red, ", "))), nil
	}
	line := fmt.Sprintf("the CircleCI statuses on %s: %s", tag, strings.Join(reported, ", "))
	if len(waiting) > 0 {
		return undecided(line + " — waiting for the pending ones"), nil
	}
	awaited, err := w.awaited(ctx, st)
	switch {
	case err != nil:
		return undecided(fmt.Sprintf("%s — %v", line, err)), nil
	case len(awaited) > 0:
		return undecided(fmt.Sprintf("%s — awaiting %s", line, strings.Join(awaited, ", "))), nil
	}
	newest := newestStatus(st)
	if age := time.Since(newest); age < w.t.d.watchSettle() {
		return undecided(fmt.Sprintf("%s — green for %s, released once unchanged for %s (CircleCI posts a job's status as the job starts)",
			line, age.Round(time.Second), w.t.d.watchSettle())), nil
	}
	return done(newest), nil
}

// awaited names the jobs the declaration implies that have not reported on
// the release: a chart job (a context naming chart) when the flavours
// produce a chart, the image push when the default branch carries a
// Dockerfile.
func (w *watcher) awaited(ctx context.Context, st *github.CombinedStatus) ([]string, error) {
	has := func(sub string) bool {
		for _, s := range st.Statuses {
			if strings.Contains(s.GetContext(), sub) {
				return true
			}
		}
		return false
	}
	var out []string
	if reposetup.HasChart(w.flavours) && !has("chart") {
		out = append(out, "a chart job")
	}
	image, err := w.hasDockerfile(ctx)
	if err != nil {
		return nil, err
	}
	if image && !has(contextImagePush) {
		out = append(out, contextImagePush)
	}
	return out, nil
}

// hasDockerfile says whether the default branch carries a root Dockerfile,
// read once as the inventory App.
func (w *watcher) hasDockerfile(ctx context.Context) (bool, error) {
	if w.dockerfile == nil {
		_, _, resp, err := w.t.d.App.Installation().Repositories.GetContents(ctx, w.org(), w.name, "Dockerfile", &github.RepositoryContentGetOptions{Ref: w.branch})
		if err != nil && !notFound(resp, err) {
			return false, fmt.Errorf("read the Dockerfile of %s/%s as the inventory App: %w", w.org(), w.name, err)
		}
		has := err == nil
		w.dockerfile = &has
	}
	return *w.dockerfile, nil
}

// releaseStepVerdict is the released phase while the tag pipeline has not
// reported: the reconciler run's release step decides. A failed step fails
// the phase, so does a finding for tag that nothing will change by waiting —
// the tag pipeline red (red-release), or no pipeline for the tag at all
// (missed-tag-build) — with the finding's fix. While the run found no
// GitHub App pipeline, a missed tag build waits for one instead
// (awaitingPipeline): creating it runs the tag. A failed step or a red tag
// pipeline fails the phase whatever the run found.
func (w *watcher) releaseStepVerdict(tag string) outcome {
	s := w.run.Result.Step(reconcile.StepRelease)
	if s != nil && s.Verdict == reconcile.VerdictFailed {
		return failed(fmt.Sprintf("the reconciler's release step failed: %s (%s)", s.Summary, w.run.RunURL))
	}
	if s != nil {
		for _, f := range s.Findings {
			if f.Kind == reconcile.FindingRedRelease && strings.Contains(f.Message, tag) {
				return failed(fmt.Sprintf("%s — %s (%s)", f.Message, f.Fix, w.run.RunURL))
			}
		}
	}
	if reason := w.awaitingPipeline(); reason != "" {
		return undecided(reason)
	}
	if s == nil {
		return pending
	}
	for _, f := range s.Findings {
		if f.Kind == reconcile.FindingMissedTagBuild && strings.Contains(f.Message, tag) {
			return failed(fmt.Sprintf("%s — %s (%s)", f.Message, f.Fix, w.run.RunURL))
		}
	}
	return pending
}

// awaitingPipeline is the released phase's pending reason while the
// reconciler run's circleci step found no CircleCI pipeline (the finding
// circleci-pipeline-missing): the reconciler holds no CircleCI identity and
// creates none, so a member of the owning team does with their CircleCI
// login (Write access; a repository admin where CircleCI refuses the
// write): `devctl repo follow-circleci` at once. devctl v8.164.0 and later
// also sets up the pending pipelines of its person's teams on a later
// command, picking the repositories whose records carry the finding and
// whose rows it keeps (pendingRow: a team, on GitHub, not archived, in
// production or without a lifecycle); the reason promises that only for a
// repository the pass picks (listedPending), so it never names a set-up
// that will not come. The command comes first: it is what the person can
// do now. Empty otherwise.
func (w *watcher) awaitingPipeline() string {
	s := w.run.Result.Step(reconcile.StepCircleCI)
	if s == nil {
		return ""
	}
	for _, f := range s.Findings {
		if f.Kind != reconcile.FindingCircleCIPipelineMissing {
			continue
		}
		slug := w.org() + "/" + w.name
		reason := fmt.Sprintf("no CircleCI GitHub App pipeline builds %s yet, so nothing builds the release: "+
			"`devctl repo follow-circleci %s` sets it up now, run by a member of the owning team with their CircleCI login "+
			"(`devctl auth login --circleci-only`, Write access; a repository admin where CircleCI refuses the write)", slug, slug)
		if w.listedPending {
			reason += "; otherwise devctl v8.164.0 or later sets it up on such a member's later devctl command once they are " +
				"signed in to muster (`devctl auth login --muster-only`), at most once every six hours, " +
				"unless CI or DEVCTL_NO_CIRCLECI_PENDING is set"
		}
		return reason + " (" + w.run.RunURL + ")"
	}
	return ""
}

// readListedPending reads whether devctl's pending pass picks the
// repository: its inventory record carries circleci-pipeline-missing, and
// its list_repositories row is one the pass keeps (pendingRow). A read that
// fails promises nothing.
func (w *watcher) readListedPending(ctx context.Context) {
	rec, err := w.t.d.Inventory.Get(ctx, w.org()+"/"+w.name)
	w.listedPending = err == nil && hasFinding(rec, string(reconcile.FindingCircleCIPipelineMissing)) &&
		pendingRow(row(rec, 0, time.Now()))
}

// pendingRow says whether devctl v8.164.0's pending pass keeps a
// list_repositories row (devctl cmd/repo/followcircleci, pending.go): one
// with a team, on GitHub and not archived, whose lifecycle is production or
// unset. A deprecated repository, for one, is left alone.
func pendingRow(r Row) bool {
	return r.Team != "" && !r.Gone && !r.Archived && (r.Lifecycle == "" || r.Lifecycle == lifecycleProduction)
}

// lifecycleProduction is an entry's lifecycle in production, as devctl's
// pending pass compares it.
const lifecycleProduction = "production"

// newestStatus is when the newest of the combined status' statuses was
// posted.
func newestStatus(st *github.CombinedStatus) time.Time {
	var at time.Time
	for _, s := range st.Statuses {
		if u := s.GetUpdatedAt().Time; u.After(at) {
			at = u
		}
	}
	return at
}

func notFound(resp *github.Response, err error) bool {
	return err != nil && resp != nil && resp.StatusCode == http.StatusNotFound
}

func findingsText(fs []reconcile.Finding) string {
	parts := make([]string, 0, len(fs))
	for _, f := range fs {
		parts = append(parts, f.Message)
	}
	return strings.Join(parts, "; ")
}
