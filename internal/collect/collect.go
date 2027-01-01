// Package collect fills the inventory (D8): a full sweep over the org on a
// schedule, one repository after a reconciler run and on demand. GitHub is
// read through GraphQL as the App installation the way the prototype learned
// — repository metadata 50 a page and commit history in aliased batches of
// 20, since one combined query made GitHub answer 502 — and the engine's
// checks run in read mode per accepted declaration.
package collect

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/giantswarm/devctl/v8/pkg/reposetup"
	"github.com/giantswarm/devctl/v8/pkg/reposetup/reconcile"
	"github.com/google/go-github/v93/github"

	"github.com/giantswarm/giantswarm-repo-manager/internal/gh"
	"github.com/giantswarm/giantswarm-repo-manager/internal/inventory"
)

// Options tune a sweep.
type Options struct {
	// Org is the GitHub organization.
	Org string
	// EngineChecks runs the engine's read-mode checks for every accepted
	// declaration during a sweep (REST, the read identity's budget); a refresh
	// always runs them.
	EngineChecks bool
	// Concurrency bounds the parallel engine reads.
	Concurrency int
	// PageSize, HistoryBatch and HistoryDepth are the GraphQL paging shape.
	PageSize, HistoryBatch, HistoryDepth int
	// BudgetFloor stops a sweep cleanly when the GraphQL budget's remaining
	// points fall below it; 0 never stops.
	BudgetFloor int
	// RESTFloor pauses a sweep's engine checks until the REST budget resets
	// when its remaining requests fall below it; 0 never pauses.
	RESTFloor int
	// Interval is the schedule's: RunSchedule sweeps every interval (0
	// never), and a sweep takes up an unfinished one younger than it (0
	// always starts afresh).
	Interval time.Duration
	// Reconciler says where the reconciler's runs are read from.
	Reconciler ReconcilerOptions
	// Releases tunes the release watch: the latest release of every declared
	// repository followed on CircleCI by its tag's own pipeline.
	Releases ReleaseOptions
	// Schema is the engine's own repositories schema — the copy embedded in
	// the devctl the manager builds with, the process's one instance the
	// tools' validator and get_info read too. A declaration is validated
	// with the schema its team file declares, read beside the team files at
	// the same commit; the engine's schema says which of an accepted entry's
	// fields the engine's checks know (Declaration.UnknownFields names the
	// rest). nil fails the sweep's team-file read: nothing stands in.
	Schema *reposetup.Schema
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Sleep waits d or until ctx ends — the schedule, the REST budget pause;
	// nil is a timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultPageSize is the repositories page a sweep starts with. The
// prototype's 50 held for the active repositories; over the whole org GitHub
// answered 50 with 502 and 25 with a truncated body (2026-09-16), 12 went
// through — a failed page is retried at half the size down to minPageSize.
const DefaultPageSize = 20

func (o *Options) defaults() {
	if o.Org == "" {
		o.Org = reposetup.DefaultOwner
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	if o.PageSize <= 0 {
		o.PageSize = DefaultPageSize
	}
	if o.HistoryBatch <= 0 {
		o.HistoryBatch = 20
	}
	if o.HistoryDepth <= 0 {
		o.HistoryDepth = 30
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleep
	}
	o.Reconciler.defaults()
	o.Releases.defaults()
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// progressEvery is how many written records a sweep logs its progress after.
const progressEvery = 50

// Checker runs the engine's checks in read mode for one accepted
// declaration: the collector's request, its entry, team and CODEOWNERS
// override resolved from the sweep's sources.
type Checker interface {
	Check(ctx context.Context, req reconcile.Request) (*reconcile.Result, error)
}

// ErrSweepRunning is returned when a sweep is already running.
var ErrSweepRunning = errors.New("a sweep is already running")

// Collector fills the store.
type Collector struct {
	reconciled func(context.Context, *inventory.Record) error
	conflicted func(context.Context, *inventory.Record, *github.PullRequest)
	// released tells the team about a release nothing was published for and
	// returns the sentence and whether it reached the channel (releases.go).
	released func(context.Context, *inventory.Record) (string, bool)
	opts     Options
	reader   *gh.Reader
	gql      *graphQL
	store    *inventory.Store
	checker  Checker
	log      *slog.Logger
	now      func() time.Time
	// blobs fetches artifact blobs from their signed URLs: no token.
	blobs   *http.Client
	running atomic.Bool
	// paceMu lets one of a sweep's checks wait out the REST budget at a time.
	paceMu sync.Mutex
	// wake wakes the reconciler poller between ticks: WakeReconciler sends,
	// the poller receives; one buffered wake is all a poll needs.
	wake chan struct{}
	// holder names this collector in the reconciler poller's lease.
	holder string

	srcMu    sync.Mutex
	srcCache *sources
	srcAt    time.Time

	// schema is the repositories schema the team files declare, compiled
	// from schemaDoc, the document last read beside them (declaredSchema).
	schemaMu  sync.Mutex
	schema    *reposetup.Schema
	schemaDoc string

	// watching are the repositories whose release the watch follows between
	// passes; nil until the first pass seeds it from the store.
	watchMu  sync.Mutex
	watching map[string]bool
	// started is when the collector was built: a record written before it
	// may come from a manager that did not keep status target URLs.
	started time.Time
}

// New builds a collector; checker may be nil.
func New(opts Options, reader *gh.Reader, store *inventory.Store, checker Checker, log *slog.Logger) *Collector {
	opts.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &Collector{opts: opts, reader: reader, gql: newGraphQL(reader.GraphQLURL(), reader.HTTP(), opts.BudgetFloor), store: store, checker: checker, log: log, now: opts.Now,
		blobs: &http.Client{Timeout: 90 * time.Second}, wake: make(chan struct{}, 1), holder: leaseHolder(), started: opts.Now()}
}

// Options are the collector's options.
func (c *Collector) Options() Options { return c.opts }

// Running says whether a sweep is in progress.
func (c *Collector) Running() bool { return c.running.Load() }

// Sweep fills one record per repository of the org and stores the summary.
// Each record is written as soon as it is built and checked, so an
// interrupted sweep keeps what it reached, and the cursor lets the next sweep
// take an unfinished one up — the records refreshed since its start are kept
// — instead of starting over. Stale records are removed and the cursor with
// them only after a complete pass. A budget stop keeps what was collected
// and removes nothing.
func (c *Collector) Sweep(ctx context.Context) (*inventory.SweepSummary, error) {
	if !c.running.CompareAndSwap(false, true) {
		return nil, ErrSweepRunning
	}
	defer c.running.Store(false)
	return c.sweep(ctx)
}

// sweep is Sweep for the caller that set running.
func (c *Collector) sweep(ctx context.Context) (*inventory.SweepSummary, error) {
	cur, err := c.cursor(ctx)
	if err != nil {
		return nil, err
	}
	sum := &inventory.SweepSummary{StartedAt: cur.StartedAt, Resumes: cur.Resumes}
	restBefore := c.reader.Usage()
	gqlBefore := c.gql.snapshot()
	c.log.Info("sweep starting", "org", c.opts.Org, "identity", c.reader.Name(), "engineChecks", c.opts.EngineChecks && c.checker != nil,
		"startedAt", cur.StartedAt, "resumes", cur.Resumes)

	src, stop := c.fetchSources(ctx)
	if stop != nil && !errors.Is(stop, ErrBudget) {
		return nil, stop
	}
	c.setCachedSources(src)
	sum.Errors = append(sum.Errors, src.problems...)
	nodes := map[string]*repoNode{}
	if stop == nil {
		if nodes, stop = c.fetchRepositories(ctx, sum); stop != nil && !errors.Is(stop, ErrBudget) {
			return nil, stop
		}
	}
	// The records written since the sweep started — by a pod before this
	// one, or a refresh — are done: kept as they are, their history not read
	// again.
	old, err := c.existing(ctx)
	if err != nil {
		return nil, err
	}
	done := map[string]bool{}
	for _, r := range old {
		if !r.RefreshedAt.Before(cur.StartedAt) {
			done[r.Name] = true
		}
	}
	if stop == nil {
		var names []string
		for n, node := range nodes {
			if !node.IsEmpty && !done[n] {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		if stop = c.fetchHistories(ctx, names, nodes); stop != nil && !errors.Is(stop, ErrBudget) {
			return nil, stop
		}
	}
	complete := stop == nil
	if !complete {
		sum.Errors = append(sum.Errors, "stopped at the budget floor: "+stop.Error())
	}

	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	if complete {
		for n := range src.declarations {
			if _, ok := nodes[n]; !ok {
				names = append(names, n)
			}
		}
	}
	sort.Strings(names)

	key := func(name string) string { return c.opts.Org + "/" + name }
	records := make([]*inventory.Record, 0, len(names))
	for _, n := range names {
		if done[n] {
			c.count(sum, old[key(n)])
			sum.Carried++
			continue
		}
		records = append(records, c.build(n, nodes[n], src, old[key(n)], nil))
	}
	c.log.Info("records assembled", "repositories", len(names), "pending", len(records), "carried", sum.Carried, "engineChecks", c.opts.EngineChecks && c.checker != nil)
	sum.EngineChecks, err = c.writeRecords(ctx, records, src, len(names), sum.Carried)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		c.count(sum, r)
	}
	if complete {
		want := make(map[string]bool, len(names))
		for _, n := range names {
			want[key(n)] = true
		}
		var stale []string
		for k, r := range old {
			if !want[k] && !r.AwaitsCreation() {
				stale = append(stale, k)
			}
		}
		if err := c.store.Delete(ctx, stale...); err != nil {
			return nil, err
		}
		sum.Removed = len(stale)
	}

	sum.FinishedAt = c.now()
	sum.Duration = sum.FinishedAt.Sub(sum.StartedAt).Round(time.Second).String()
	sum.GraphQL = c.gql.snapshot()
	sum.GraphQL.Calls -= gqlBefore.Calls
	sum.GraphQL.Cost -= gqlBefore.Cost
	rest := c.reader.Usage()
	sum.REST = inventory.Budget{Calls: rest.Calls - restBefore.Calls, Cost: rest.Calls - restBefore.Calls, Remaining: rest.Remaining, Limit: rest.Limit}
	if !rest.ResetAt.IsZero() {
		t := rest.ResetAt
		sum.REST.ResetAt = &t
	}
	if err := c.store.PutSweep(ctx, sum); err != nil {
		return nil, err
	}
	if complete {
		if err := c.store.DeleteSweepCursor(ctx); err != nil {
			return nil, err
		}
	}
	c.log.Info("sweep finished", "repositories", sum.Repositories, "declared", sum.Declared, "undeclared", sum.Undeclared, "gone", sum.Gone,
		"duration", sum.Duration, "graphqlCalls", sum.GraphQL.Calls, "graphqlCost", sum.GraphQL.Cost, "graphqlRemaining", sum.GraphQL.Remaining,
		"restCalls", sum.REST.Calls, "restRemaining", sum.REST.Remaining, "resumes", sum.Resumes, "carried", sum.Carried, "complete", complete)
	if !complete {
		return sum, ErrBudget
	}
	return sum, nil
}

// cursor is the sweep this run does: the unfinished one when it is younger
// than the interval, taken up once more, else a new one from now. It is
// stored before anything is read, so a pod that stops at any point leaves it
// to the next.
func (c *Collector) cursor(ctx context.Context) (*inventory.SweepCursor, error) {
	now := c.now()
	cur, err := c.store.SweepCursor(ctx)
	if err != nil {
		return nil, err
	}
	if cur != nil && c.opts.Interval > 0 && now.Sub(cur.StartedAt) < c.opts.Interval {
		cur.Resumes++
		c.log.Info("sweep resuming", "startedAt", cur.StartedAt, "resumes", cur.Resumes, "age", now.Sub(cur.StartedAt).Round(time.Second).String())
	} else {
		cur = &inventory.SweepCursor{StartedAt: now}
	}
	if err := c.store.PutSweepCursor(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// writeRecords checks and stores each record, Concurrency at a time, and
// returns the engine checks it ran; total and carried are the sweep's
// repositories and those done before, for the progress log. A check the
// context's end cut short is no result: its record is not written, and the
// sweep ends with the context's error.
func (c *Collector) writeRecords(ctx context.Context, records []*inventory.Record, src *sources, total, carried int) (int, error) {
	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var checks, written atomic.Int32
	parallel(c.opts.Concurrency, records, func(r *inventory.Record) {
		if wctx.Err() != nil {
			return
		}
		if c.opts.EngineChecks && c.check(wctx, r, src, true, c.restPause) {
			checks.Add(1)
		}
		if wctx.Err() != nil {
			return
		}
		r.Finalize()
		c.keepRelease(wctx, r)
		r.RefreshedAt, r.Source = c.now(), inventory.SourceSweep
		if err := c.store.Put(wctx, r); err != nil {
			stop(err)
			return
		}
		if n := int(written.Add(1)); n%progressEvery == 0 || n == len(records) {
			c.log.Info("sweep progress", "done", carried+n, "of", total, "checks", checks.Load(), "restRemaining", c.reader.Usage().Remaining)
		}
	})
	n := int(checks.Load())
	if err := ctx.Err(); err != nil {
		c.log.Info("sweep interrupted", "done", carried+int(written.Load()), "of", total, "checks", n, "error", err.Error())
		return n, err
	}
	if wctx.Err() != nil {
		return n, context.Cause(wctx)
	}
	return n, nil
}

// restPause holds a sweep's next check while the REST budget is below
// RESTFloor and its reset is ahead, where the check would fail its steps
// with GitHub's rate-limit refusal. One check waits at a time; the others
// queue behind it and find the reset passed.
func (c *Collector) restPause(ctx context.Context) error {
	if c.opts.RESTFloor <= 0 {
		return nil
	}
	c.paceMu.Lock()
	defer c.paceMu.Unlock()
	u := c.reader.Usage()
	if u.Limit == 0 || u.Remaining >= c.opts.RESTFloor || !u.ResetAt.After(c.now()) {
		return nil
	}
	wait := u.ResetAt.Sub(c.now()) + time.Second
	c.log.Info("sweep paused at the REST budget floor", "restRemaining", u.Remaining, "floor", c.opts.RESTFloor, "resetAt", u.ResetAt, "wait", wait.Round(time.Second).String())
	if err := c.opts.Sleep(ctx, wait); err != nil {
		return err
	}
	c.log.Info("sweep continues after the REST budget reset", "resetAt", u.ResetAt)
	return nil
}

func (c *Collector) count(sum *inventory.SweepSummary, r *inventory.Record) {
	sum.Repositories++
	switch {
	case r.Reality == nil:
		sum.Gone++
	case r.Declaration == nil:
		sum.Undeclared++
	default:
		sum.Declared++
	}
	if r.Reality != nil && r.Reality.IsArchived {
		sum.Archived++
	}
}

// existing reads the current records by repository.
func (c *Collector) existing(ctx context.Context) (map[string]*inventory.Record, error) {
	list, err := c.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*inventory.Record, len(list))
	for i := range list {
		out[list[i].Repository] = &list[i]
	}
	return out, nil
}

// Refresh rebuilds one record: after a reconciler run (run set, source
// reconciler — the poller read the run's artifact) or on demand. A repository neither declared nor on GitHub loses
// its record and is reported as inventory.ErrNotFound.
// OnReconciled registers the hook a refresh with a reconciler run calls after
// the record is stored: the completion message to the team's channel. Its
// error says the team was not told of the run; the poller tells it again.
func (c *Collector) OnReconciled(fn func(context.Context, *inventory.Record) error) {
	c.reconciled = fn
}

// tell calls the completion hook for a record's run; errNotTold with the
// hook's error.
func (c *Collector) tell(ctx context.Context, rec *inventory.Record) error {
	if err := c.reconciled(ctx, rec); err != nil {
		return fmt.Errorf("%w: %s: %w", errNotTold, rec.Repository, err)
	}
	return nil
}

// leaseHolder names a collector in the poller's lease: the host (the pod)
// and a random part, unique per process.
func leaseHolder() string {
	host, _ := os.Hostname()
	return host + "/" + rand.Text()
}

func (c *Collector) Refresh(ctx context.Context, repository string, run *inventory.LastRun, source string) (*inventory.Record, error) {
	name := strings.TrimPrefix(repository, c.opts.Org+"/")
	if name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("refresh: %q is not a repository of %s", repository, c.opts.Org)
	}
	src, err := c.sourcesFor(ctx, run)
	if err != nil {
		return nil, err
	}
	node, err := c.fetchOne(ctx, name)
	if err != nil {
		return nil, err
	}
	key := c.opts.Org + "/" + name
	old, err := c.store.Get(ctx, key)
	if err != nil && !errors.Is(err, inventory.ErrNotFound) {
		return nil, err
	}
	if node == nil && src.declarations[name] == nil {
		if old != nil && old.AwaitsCreation() {
			return old, nil
		}
		if old != nil {
			_ = c.store.Delete(ctx, key)
		}
		return nil, fmt.Errorf("%w: %s is neither declared nor on GitHub", inventory.ErrNotFound, key)
	}
	rec := c.build(name, node, src, old, run)
	c.check(ctx, rec, src, false, nil)
	rec.Finalize()
	rec.RefreshedAt, rec.Source = c.now(), source
	if err := c.store.Put(ctx, rec); err != nil {
		return nil, err
	}
	if run != nil && c.reconciled != nil {
		return rec, c.tell(ctx, rec)
	}
	return rec, nil
}

// sourcesTTL is how long a refresh reuses the last sources read.
const sourcesTTL = 5 * time.Minute

// sourcesFor is the sources a refresh builds the record from: the last read
// while it is younger than sourcesTTL — unless it predates the team-file
// change the run followed. A run behind a person's merged change reaches the
// poller minutes after the merge; a read from before the run finished may be
// from before the merge and then has no entry for a repository created or
// added, and the giving team for one transferred. Such a run reads the team
// files again, once: the read serves the run's other artifacts.
func (c *Collector) sourcesFor(ctx context.Context, run *inventory.LastRun) (*sources, error) {
	c.srcMu.Lock()
	src, at := c.srcCache, c.srcAt
	c.srcMu.Unlock()
	if src != nil && c.now().Sub(at) < sourcesTTL && !predates(at, run) {
		return src, nil
	}
	src, err := c.fetchSources(ctx)
	if err != nil {
		return nil, err
	}
	c.setCachedSources(src)
	return src, nil
}

// predates says whether sources read at `at` may miss the team-file change
// a run followed: the run is behind a person's merged change and the read is
// from before the run finished.
func predates(at time.Time, run *inventory.LastRun) bool {
	return run != nil && run.Change.PersonMade() && at.Before(run.Timestamp)
}

func (c *Collector) setCachedSources(src *sources) {
	c.srcMu.Lock()
	defer c.srcMu.Unlock()
	c.srcCache, c.srcAt = src, c.now()
}

// check runs the engine's read-mode check for one record of an accepted,
// present declaration and says whether the engine ran; keepOld leaves an
// older result in place where the check fails. pace, when set, runs right
// before the engine does (the sweep's REST budget pause); its error, the
// context's, leaves the record as it is.
func (c *Collector) check(ctx context.Context, r *inventory.Record, src *sources, keepOld bool, pace func(context.Context) error) bool {
	if c.checker == nil {
		if r.Declaration != nil && r.Setup.Checks == nil {
			r.Setup.CheckError = "engine checks need a GitHub read identity"
		}
		return false
	}
	d := src.declarations[r.Name]
	switch {
	case r.Declaration == nil || d == nil:
		r.Setup.Checks, r.Setup.CheckedAt, r.Setup.CheckError = nil, nil, ""
		return false
	case !d.entry.Accepted:
		// A refused entry is the engine's result without a run — the entry
		// step reported, one finding per problem, what `devctl repo
		// reconcile` prints for it. Read from the declaration alone, so a
		// gone repository keeps the refusal beside declared-but-gone.
		at := c.now()
		r.Setup.Checks = reconcile.Refused(c.request(d), at)
		r.Setup.CheckedAt, r.Setup.CheckError = &at, ""
		return false
	case r.Reality == nil:
		r.Setup.Checks, r.Setup.CheckedAt, r.Setup.CheckError = nil, nil, ""
		return false
	}
	if pace != nil {
		if err := pace(ctx); err != nil {
			return false
		}
	}
	// The engine compares CODEOWNERS with the repository's align-files
	// override when it has one, read at the team files' commit; nil
	// compares it with the generated file naming the team.
	req := c.request(d)
	override, err := src.overrides.Codeowners(ctx, r.Name)
	if err != nil {
		c.checkFailed(r, keepOld, fmt.Errorf("read the CODEOWNERS override: %w", err))
		return false
	}
	req.CodeownersOverride = override
	res, err := c.checker.Check(ctx, req)
	if err != nil {
		c.checkFailed(r, keepOld, err)
		return true
	}
	at := c.now()
	r.Setup.Checks, r.Setup.CheckedAt, r.Setup.CheckError = res, &at, ""
	// The check read the CircleCI statuses now, after the reconciler's run.
	refineCircleCI(r.CircleCI, res)
	// The release watch read the tag's own pipeline: its answer decides the
	// release step where it is the finer one.
	rewriteReleaseStep(r)
	return true
}

// request is the engine's read-mode request for a declaration.
func (c *Collector) request(d *declared) reconcile.Request {
	return reconcile.Request{Owner: c.opts.Org, Team: d.Team, Entry: d.entry, Mode: reconcile.ModeCheck}
}

// checkFailed records a check that did not produce a result; keepOld leaves
// the older result in place.
func (c *Collector) checkFailed(r *inventory.Record, keepOld bool, err error) {
	if !keepOld {
		r.Setup.Checks, r.Setup.CheckedAt = nil, nil
	}
	r.Setup.CheckError = err.Error()
}

// parallel runs fn over items, concurrency at a time, and returns when every
// call has.
func parallel[T any](concurrency int, items []T, fn func(T)) {
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, item := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(item T) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(item)
		}(item)
	}
	wg.Wait()
}

// build assembles the record from the sources, the GraphQL node (nil: gone)
// and the old record (the set-up state survives); run is the reconciler's run
// a refresh hands in, else the stored one counts for the CircleCI state.
func (c *Collector) build(name string, node *repoNode, src *sources, old *inventory.Record, run *inventory.LastRun) *inventory.Record {
	rec := &inventory.Record{Repository: c.opts.Org + "/" + name, Name: name}
	if d := src.declarations[name]; d != nil {
		decl := d.Declaration
		rec.Declaration = &decl
	}
	if node != nil {
		rec.Reality, rec.Renovate = c.reality(node, src)
		rec.CI = ciFacts(node, rec.Reality)
	}
	rec.Catalog.Present = src.catalog[name]
	if team, ok := src.mapping[name]; ok {
		rec.Mapping = inventory.Mapping{Present: true, Team: team}
	}
	if old != nil {
		rec.Setup = old.Setup
	}
	if run != nil {
		// The run reported: a pending Align now is answered, a missing
		// one no longer is.
		rec.Setup.LastRun, rec.Setup.PendingRun, rec.Setup.MissingRun = run, nil, nil
	}
	if node != nil {
		rec.CircleCI = circleCI(node, rec.Setup.LastRun)
		// Checks kept from an earlier sweep or refresh read the statuses
		// after the run did: they stand until a newer run, whether or not
		// this pass checks again.
		if checksAfterRun(rec.Setup) {
			refineCircleCI(rec.CircleCI, rec.Setup.Checks)
		}
	}
	return rec
}

// reality maps a GraphQL node to the record's reality and Renovate state.
func (c *Collector) reality(n *repoNode, src *sources) (*inventory.Reality, inventory.Renovate) {
	r := &inventory.Reality{
		URL: n.URL, Description: n.Description, Visibility: strings.ToLower(n.Visibility),
		IsArchived: n.IsArchived, IsFork: n.IsFork, IsTemplate: n.IsTemplate, IsEmpty: n.IsEmpty,
		CreatedAt: n.CreatedAt, PushedAt: n.PushedAt, OpenIssues: n.OpenIssues.TotalCount,
	}
	if n.PrimaryLanguage != nil {
		r.Language = n.PrimaryLanguage.Name
	}
	for _, t := range n.RepositoryTopics.Nodes {
		r.Topics = append(r.Topics, t.Topic.Name)
	}
	if n.LatestRelease != nil {
		r.LatestRelease = &inventory.Release{Tag: n.LatestRelease.TagName, PublishedAt: n.LatestRelease.PublishedAt}
		r.LatestRelease.Build, r.LatestRelease.BuildTruncated = releaseBuild(n.LatestRelease.TagCommit)
	}
	if n.DefaultBranchRef != nil {
		r.DefaultBranch = n.DefaultBranchRef.Name
	}
	if ps := n.AlignFilesPRs.Nodes; len(ps) > 0 {
		r.AlignFiles = alignFilesPullRequest(ps[0])
	}
	r.Has = inventory.Presence{
		Dependabot: n.Dependabot != nil, CircleCI: n.CIConfig != nil || n.CIWorkflows != nil, Dockerfile: n.Dockerfile != nil, Helm: n.Helm != nil, Readme: n.Readme != nil,
		Workflows:  n.Workflows != nil && len(n.Workflows.Entries) > 0,
		Codeowners: n.Codeowners != nil || n.CodeownersGh != nil || n.CodeownersDocs != nil,
	}
	r.CodeownersTeams = codeownersTeams(c.opts.Org, blobText(n.Codeowners), blobText(n.CodeownersGh), blobText(n.CodeownersDocs))
	if len(src.teams) > 0 {
		for _, t := range r.CodeownersTeams {
			if !src.teams[t] {
				r.UnknownCodeownersTeams = append(r.UnknownCodeownersTeams, t)
			}
		}
	}

	var ren inventory.Renovate
	for i, b := range []*blob{n.Renovate0, n.Renovate1, n.Renovate2, n.Renovate3, n.Renovate4, n.Renovate5} {
		if b != nil {
			ren = renovateState(renovatePaths[i], b.Text)
			r.Has.Renovate = true
			break
		}
	}
	for _, is := range n.OldestIssues.Nodes {
		if strings.EqualFold(is.Title, "Dependency Dashboard") {
			ren.DashboardIssue = &inventory.Issue{Number: is.Number, Title: is.Title}
			break
		}
	}

	prs := &r.OpenPullRequests
	prs.Total = n.OpenPRs.TotalCount
	for _, p := range n.OpenPRs.Nodes {
		login := ""
		if p.Author != nil {
			login = p.Author.Login
		}
		pr := inventory.PullRequest{Number: p.Number, Title: p.Title, Author: login, CreatedAt: p.CreatedAt}
		bot := isBot(login, "", "")
		if bot {
			prs.Bots++
			if prs.OldestBotAt == nil || p.CreatedAt.Before(*prs.OldestBotAt) {
				t := p.CreatedAt
				prs.OldestBotAt = &t
			}
			if isRenovate(login, "", "") {
				prs.Renovate++
				if ren.LastPullRequest == nil || p.CreatedAt.After(ren.LastPullRequest.CreatedAt) {
					lp := pr
					ren.LastPullRequest = &lp
				}
			}
		}
		if isOnboarding(p.HeadRefName, p.Title, login) {
			prs.Onboarding = append(prs.Onboarding, pr)
		}
	}
	prs.People = prs.Total - prs.Bots
	if prs.People < 0 {
		prs.People = 0
	}

	if n.DefaultBranchRef != nil && n.DefaultBranchRef.Target != nil && n.DefaultBranchRef.Target.History != nil {
		h := n.DefaultBranchRef.Target.History
		r.HistorySampled = len(h.Nodes)
		for _, cm := range h.Nodes {
			login := ""
			if cm.Author.User != nil {
				login = cm.Author.User.Login
			}
			commit := &inventory.Commit{Date: cm.CommittedDate, Author: firstNonEmpty(login, cm.Author.Name, cm.Author.Email), Message: cm.MessageHeadline}
			if r.LastCommit == nil {
				r.LastCommit = commit
			}
			if isBot(login, cm.Author.Name, cm.Author.Email) {
				r.BotCommits++
				if ren.LastCommit == nil && isRenovate(login, cm.Author.Name, cm.Author.Email) {
					t := cm.CommittedDate
					ren.LastCommit = &t
				}
			} else if r.LastPersonCommit == nil {
				r.LastPersonCommit = commit
			}
		}
	}
	return r, ren
}

// isOnboarding recognises the set-up automation's pull requests.
func isOnboarding(head, title, login string) bool {
	title = strings.ToLower(title)
	return strings.HasPrefix(head, "reposetup/") || strings.HasPrefix(head, "renovate/configure") ||
		(login == alignFilesLogin && (head == alignFilesBranch || strings.Contains(title, "align"))) || strings.Contains(title, "configure renovate")
}

// align-files opens its pull requests from one branch, as its App: a run
// that changes the generated files force-pushes the branch, one that changes
// nothing closes an open pull request and deletes the branch.
const (
	alignFilesBranch = "teams-alignment-branch"
	alignFilesLogin  = "giantswarm-align-files"
)

// alignFilesNode is the latest pull request from alignFilesBranch.
type alignFilesNode struct {
	Number    int        `json:"number"`
	URL       string     `json:"url"`
	State     string     `json:"state"`
	CreatedAt time.Time  `json:"createdAt"`
	ClosedAt  *time.Time `json:"closedAt"`
	MergedAt  *time.Time `json:"mergedAt"`
	Author    *struct {
		Login string `json:"login"`
	} `json:"author"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				CommittedDate time.Time `json:"committedDate"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// alignFilesPullRequest is the record's align-files pull request, nil for
// one align-files did not open (a person's branch of the same name) or in a
// state GitHub did not have when this was written.
func alignFilesPullRequest(p alignFilesNode) *inventory.AlignFilesPullRequest {
	if p.Author == nil || p.Author.Login != alignFilesLogin {
		return nil
	}
	pr := &inventory.AlignFilesPullRequest{Number: p.Number, URL: p.URL, CreatedAt: p.CreatedAt, ClosedAt: p.ClosedAt, MergedAt: p.MergedAt}
	switch p.State {
	case "OPEN":
		pr.State = inventory.PullRequestOpen
	case "MERGED":
		pr.State = inventory.PullRequestMerged
	case "CLOSED":
		pr.State = inventory.PullRequestClosed
	default:
		return nil
	}
	if cs := p.Commits.Nodes; len(cs) > 0 {
		t := cs[0].Commit.CommittedDate
		pr.LastCommitAt = &t
	}
	return pr
}

func blobText(b *blob) string {
	if b == nil {
		return ""
	}
	return b.Text
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// RunSchedule sweeps every Interval. At start it sweeps at once when an
// unfinished sweep younger than the interval waits to be taken up, or the
// last sweep is older than the interval (or none ran); else when the
// interval since the last one is over. A failed sweep is retried after an
// hour at most. It returns when ctx is done.
func (c *Collector) RunSchedule(ctx context.Context) {
	interval := c.opts.Interval
	if interval <= 0 {
		return
	}
	wait := c.firstWait(ctx, interval)
	for {
		if err := c.opts.Sleep(ctx, wait); err != nil {
			return
		}
		if _, err := c.Sweep(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			c.log.Error("scheduled sweep failed", "error", err)
			wait = min(interval, time.Hour)
			continue
		}
		wait = interval
	}
}

// firstWait is how long the schedule waits before its first sweep.
func (c *Collector) firstWait(ctx context.Context, interval time.Duration) time.Duration {
	now := c.now()
	if cur, err := c.store.SweepCursor(ctx); err == nil && cur != nil && now.Sub(cur.StartedAt) < interval {
		c.log.Info("unfinished sweep found, taking it up now", "startedAt", cur.StartedAt, "resumes", cur.Resumes)
		return 0
	}
	if last, err := c.store.Sweep(ctx); err == nil && last != nil {
		if since := now.Sub(last.FinishedAt); since < interval {
			return interval - since
		}
	}
	return 0
}

// StartSweep runs a sweep in the background; false when one is running. The
// sweep counts as running once StartSweep returns.
func (c *Collector) StartSweep() bool {
	if !c.running.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer c.running.Store(false)
		if _, err := c.sweep(context.Background()); err != nil {
			c.log.Error("sweep failed", "error", err)
		}
	}()
	return true
}

// --- GraphQL shapes ---

const repoFields = `
fragment RepoFields on Repository {
  name url description visibility isArchived isFork isTemplate isEmpty createdAt pushedAt
  primaryLanguage { name }
  repositoryTopics(first: 20) { nodes { topic { name } } }
  latestRelease { tagName publishedAt tagCommit { statusCheckRollup { state contexts(first: 40) {
    pageInfo { hasNextPage } nodes { ... on StatusContext { context state createdAt targetUrl } }
  } } } }
  openIssues: issues(states: OPEN) { totalCount }
  oldestIssues: issues(states: OPEN, first: 5, orderBy: {field: CREATED_AT, direction: ASC}) { nodes { number title } }
  openPRs: pullRequests(states: OPEN, first: 40, orderBy: {field: CREATED_AT, direction: ASC}) {
    totalCount nodes { number title createdAt headRefName author { login } }
  }
  alignFilesPRs: pullRequests(headRefName: "` + alignFilesBranch + `", first: 1, orderBy: {field: CREATED_AT, direction: DESC}) {
    nodes { number url state createdAt closedAt mergedAt author { login } commits(last: 1) { nodes { commit { committedDate } } } }
  }
  defaultBranchRef { name target { ... on Commit { statusCheckRollup { state contexts(first: 100) {
    pageInfo { hasNextPage } nodes { ... on StatusContext { context state createdAt } }
  } } } } }
  codeowners: object(expression: "HEAD:CODEOWNERS") { ... on Blob { text } }
  codeownersGh: object(expression: "HEAD:.github/CODEOWNERS") { ... on Blob { text } }
  codeownersDocs: object(expression: "HEAD:docs/CODEOWNERS") { ... on Blob { text } }
  renovate0: object(expression: "HEAD:renovate.json5") { ... on Blob { text } }
  renovate1: object(expression: "HEAD:renovate.json") { ... on Blob { text } }
  renovate2: object(expression: "HEAD:.github/renovate.json5") { ... on Blob { text } }
  renovate3: object(expression: "HEAD:.github/renovate.json") { ... on Blob { text } }
  renovate4: object(expression: "HEAD:.renovaterc") { ... on Blob { text } }
  renovate5: object(expression: "HEAD:.renovaterc.json") { ... on Blob { text } }
  dependabot: object(expression: "HEAD:.github/dependabot.yml") { id }
  ciConfig: object(expression: "HEAD:.circleci/config.yml") { ... on Blob { text } }
  ciWorkflows: object(expression: "HEAD:.circleci/workflows.yml") { ... on Blob { text } }
  ciCustom: object(expression: "HEAD:.circleci/custom.yml") { ... on Blob { text } }
  workflows: object(expression: "HEAD:.github/workflows") { ... on Tree { entries { name } } }
  readme: object(expression: "HEAD:README.md") { id }
  dockerfile: object(expression: "HEAD:Dockerfile") { id }
  helm: object(expression: "HEAD:helm") { id }
}`

const reposQuery = repoFields + `
query($org: String!, $first: Int!, $after: String) {
  organization(login: $org) {
    repositories(first: $first, after: $after, orderBy: {field: NAME, direction: ASC}) {
      totalCount pageInfo { hasNextPage endCursor } nodes { ...RepoFields }
    }
  }
  rateLimit { cost remaining limit resetAt }
}`

const historyFields = `history(first: %d) { totalCount nodes { committedDate messageHeadline author { name email user { login } } } }`

const oneQuery = repoFields + `
query($org: String!, $name: String!) {
  repository(owner: $org, name: $name) {
    ...RepoFields
    defaultBranchRef { target { ... on Commit { ` + "%s" + ` } } }
  }
  rateLimit { cost remaining limit resetAt }
}`

type repoNode struct {
	Name            string    `json:"name"`
	URL             string    `json:"url"`
	Description     string    `json:"description"`
	Visibility      string    `json:"visibility"`
	IsArchived      bool      `json:"isArchived"`
	IsFork          bool      `json:"isFork"`
	IsTemplate      bool      `json:"isTemplate"`
	IsEmpty         bool      `json:"isEmpty"`
	CreatedAt       time.Time `json:"createdAt"`
	PushedAt        time.Time `json:"pushedAt"`
	PrimaryLanguage *struct {
		Name string `json:"name"`
	} `json:"primaryLanguage"`
	RepositoryTopics struct {
		Nodes []struct {
			Topic struct {
				Name string `json:"name"`
			} `json:"topic"`
		} `json:"nodes"`
	} `json:"repositoryTopics"`
	LatestRelease *struct {
		TagName     string         `json:"tagName"`
		PublishedAt time.Time      `json:"publishedAt"`
		TagCommit   *tagCommitNode `json:"tagCommit"`
	} `json:"latestRelease"`
	OpenIssues struct {
		TotalCount int `json:"totalCount"`
	} `json:"openIssues"`
	OldestIssues struct {
		Nodes []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
		} `json:"nodes"`
	} `json:"oldestIssues"`
	OpenPRs struct {
		TotalCount int      `json:"totalCount"`
		Nodes      []prNode `json:"nodes"`
	} `json:"openPRs"`
	AlignFilesPRs struct {
		Nodes []alignFilesNode `json:"nodes"`
	} `json:"alignFilesPRs"`
	DefaultBranchRef *struct {
		Name   string        `json:"name"`
		Target *branchTarget `json:"target"`
	} `json:"defaultBranchRef"`
	Codeowners     *blob   `json:"codeowners"`
	CodeownersGh   *blob   `json:"codeownersGh"`
	CodeownersDocs *blob   `json:"codeownersDocs"`
	Renovate0      *blob   `json:"renovate0"`
	Renovate1      *blob   `json:"renovate1"`
	Renovate2      *blob   `json:"renovate2"`
	Renovate3      *blob   `json:"renovate3"`
	Renovate4      *blob   `json:"renovate4"`
	Renovate5      *blob   `json:"renovate5"`
	Dependabot     *idNode `json:"dependabot"`
	CIConfig       *blob   `json:"ciConfig"`
	CIWorkflows    *blob   `json:"ciWorkflows"`
	CICustom       *blob   `json:"ciCustom"`
	Workflows      *struct {
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	} `json:"workflows"`
	Readme     *idNode `json:"readme"`
	Dockerfile *idNode `json:"dockerfile"`
	Helm       *idNode `json:"helm"`
}

// tagCommitNode is a release's tag commit: its status rollup says whether
// CircleCI built the tag.
type tagCommitNode struct {
	StatusCheckRollup *statusRollup `json:"statusCheckRollup"`
}

// branchTarget is the default branch's head commit: its recent history (the
// aliased batch) and its status rollup (read with the repository).
type branchTarget struct {
	History           *historyConn  `json:"history"`
	StatusCheckRollup *statusRollup `json:"statusCheckRollup"`
}

// statusRollup is the head commit's statusCheckRollup: the contexts are
// commit statuses and check runs; only the StatusContext fields are read.
type statusRollup struct {
	State    string `json:"state"`
	Contexts struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []statusContextNode `json:"nodes"`
	} `json:"contexts"`
}

// statusContextNode is one StatusContext of a status rollup.
type statusContextNode struct {
	Context   string    `json:"context"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
	// TargetURL is read for a release's tag commit only.
	TargetURL string `json:"targetUrl"`
}

type idNode struct {
	ID string `json:"id"`
}

type prNode struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	CreatedAt   time.Time `json:"createdAt"`
	HeadRefName string    `json:"headRefName"`
	Author      *struct {
		Login string `json:"login"`
	} `json:"author"`
}

type historyConn struct {
	TotalCount int `json:"totalCount"`
	Nodes      []struct {
		CommittedDate   time.Time `json:"committedDate"`
		MessageHeadline string    `json:"messageHeadline"`
		Author          struct {
			Name  string `json:"name"`
			Email string `json:"email"`
			User  *struct {
				Login string `json:"login"`
			} `json:"user"`
		} `json:"author"`
	} `json:"nodes"`
}

// minPageSize is the smallest repositories page a sweep falls back to.
const minPageSize = 5

// fetchRepositories pages the org's repositories, PageSize a page, halving
// the page when GitHub cannot answer one.
func (c *Collector) fetchRepositories(ctx context.Context, sum *inventory.SweepSummary) (map[string]*repoNode, error) {
	nodes := map[string]*repoNode{}
	vars := map[string]any{varOrg: c.opts.Org, "first": c.opts.PageSize}
	for page := 1; ; page++ {
		var data struct {
			Organization struct {
				Repositories struct {
					TotalCount int         `json:"totalCount"`
					PageInfo   pageInfo    `json:"pageInfo"`
					Nodes      []*repoNode `json:"nodes"`
				} `json:"repositories"`
			} `json:"organization"`
		}
		partial, err := c.gql.do(ctx, reposQuery, vars, &data)
		if err != nil && !errors.Is(err, ErrBudget) {
			// A page GitHub cannot answer (502 after the retries) is asked again
			// at half the size; the prototype's 50 held for the active
			// repositories, the whole org needs less.
			if first, _ := vars["first"].(int); first > minPageSize && ctx.Err() == nil {
				vars["first"] = max(minPageSize, first/2)
				c.log.Warn("repositories page failed, halving the page size", "error", err, "pageSize", vars["first"])
				sum.Errors = append(sum.Errors, fmt.Sprintf("repositories page %d at %d a page: %v; continuing at %d", page, first, err, vars["first"]))
				continue
			}
			return nil, fmt.Errorf("repositories page %d: %w", page, err)
		}
		sum.Errors = append(sum.Errors, partial...)
		for _, n := range data.Organization.Repositories.Nodes {
			if n != nil {
				nodes[n.Name] = n
			}
		}
		u := c.gql.snapshot()
		c.log.Info("repositories page", "page", page, "pageSize", vars["first"], "repositories", len(nodes), "of", data.Organization.Repositories.TotalCount, "graphqlRemaining", u.Remaining)
		if err != nil {
			return nodes, err
		}
		if !data.Organization.Repositories.PageInfo.HasNextPage {
			return nodes, nil
		}
		vars["after"] = data.Organization.Repositories.PageInfo.EndCursor
	}
}

// fetchHistories reads the default-branch history of names in aliased
// batches of HistoryBatch and attaches it to the nodes.
func (c *Collector) fetchHistories(ctx context.Context, names []string, nodes map[string]*repoNode) error {
	batch := c.opts.HistoryBatch
	for len(names) > 0 {
		n := min(batch, len(names))
		chunk := names[:n]
		var b strings.Builder
		b.WriteString("query($org: String!) { ")
		for i, name := range chunk {
			q, _ := json.Marshal(name)
			fmt.Fprintf(&b, "r%d: repository(owner: $org, name: %s) { name defaultBranchRef { target { ... on Commit { %s } } } } ", i, q, fmt.Sprintf(historyFields, c.opts.HistoryDepth))
		}
		b.WriteString("rateLimit { cost remaining limit resetAt } }")
		var data map[string]*struct {
			Name             string `json:"name"`
			DefaultBranchRef *struct {
				Target *struct {
					History *historyConn `json:"history"`
				} `json:"target"`
			} `json:"defaultBranchRef"`
		}
		_, err := c.gql.do(ctx, b.String(), map[string]any{varOrg: c.opts.Org}, &data)
		if err != nil && !errors.Is(err, ErrBudget) {
			if batch > 3 && ctx.Err() == nil {
				batch = max(3, batch/2)
				c.log.Warn("history batch failed, halving", "error", err, "batch", batch)
				continue
			}
			return fmt.Errorf("histories: %w", err)
		}
		for _, r := range data {
			if r == nil || r.DefaultBranchRef == nil || r.DefaultBranchRef.Target == nil {
				continue
			}
			// The history joins the head's status rollup the page read.
			if node := nodes[r.Name]; node != nil && node.DefaultBranchRef != nil {
				if node.DefaultBranchRef.Target == nil {
					node.DefaultBranchRef.Target = &branchTarget{}
				}
				node.DefaultBranchRef.Target.History = r.DefaultBranchRef.Target.History
			}
		}
		if err != nil {
			return err
		}
		names = names[n:]
		u := c.gql.snapshot()
		c.log.Info("history batch", "batch", batch, "left", len(names), "graphqlRemaining", u.Remaining)
	}
	return nil
}

// fetchOne reads one repository with its history; nil when it is gone.
func (c *Collector) fetchOne(ctx context.Context, name string) (*repoNode, error) {
	var data struct {
		Repository *repoNode `json:"repository"`
	}
	partial, err := c.gql.do(ctx, fmt.Sprintf(oneQuery, fmt.Sprintf(historyFields, c.opts.HistoryDepth)), map[string]any{varOrg: c.opts.Org, "name": name}, &data)
	if err != nil && !errors.Is(err, ErrBudget) {
		return nil, fmt.Errorf("repository %s: %w", name, err)
	}
	if data.Repository == nil {
		for _, p := range partial {
			if !strings.Contains(p, "Could not resolve to a Repository") {
				return nil, fmt.Errorf("repository %s: %s", name, p)
			}
		}
		return nil, nil
	}
	return data.Repository, nil
}
