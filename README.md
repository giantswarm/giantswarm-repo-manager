# giantswarm-repo-manager

Giant Swarm's repository set-up service: an MCP server behind [muster](https://github.com/giantswarm/muster)
that lists, validates, creates and reconciles the repositories of the giantswarm GitHub org — every write
as the person calling it.

The `giantswarm-` prefix marks what sets it apart from `model-manager`, `agent-manager` and
`cluster-manager`: it is specific to the giantswarm org and of no use to other Agent Platform users, so it
ships as its own Giant Swarm app (this chart, its own Valkey), not in the `agent-platform` chart.

## What it does

The team files in [giantswarm/github](https://github.com/giantswarm/github) (`repositories/team-*.yaml`)
are the desired state of every repository; GitHub is the reality. giantswarm-repo-manager keeps one
inventory record per repository in Valkey — declaration, reality, set-up state and findings — and
exposes it, with the repository lifecycle, as MCP tools with the prefix `giantswarm-repo-manager`
(`x_giantswarm-repo-manager_<tool>` through muster):

| Tool | Purpose |
|---|---|
| `get_info` | how the call is authenticated: the caller (login and id, verified with `GET /user`), the pinned authorization server, App identity, inventory store, engine, write modes |
| `list_repositories`, `get_repository` | the inventory: one row per repository (team, lifecycle, visibility, archived on GitHub, fork, Renovate state, finding kinds, set-up state, record age), sorted by name, with the last sweep's summary, scoped per caller — `mine` (the caller's GitHub teams, read as them), `team`, `unassigned`, `all` — and filtered as on the Repositories page: `search`, `team` in every scope (under `mine` one of the caller's teams — another selects no rows and the answer's `note` says so; `none` under `all` is the undeclared), `renovate` (`configured`, `missing`, `active`, `inactive` against `inventory.renovate.activeDays`), `visibility`, `fork`, `lifecycle` (`active`, `deprecated`, `archived` — a repository archived on GitHub counts as archived whatever its declaration says —, `deleted`), the boolean `archived` (archived, or declared deleted), `inactiveDays`, `finding`; the full record of one repository. Shape in [`docs/inventory-record.md`](docs/inventory-record.md) |
| `refresh_repository` | rebuild one record now — writes the inventory cache, nothing on GitHub |
| `validate_repository` | the dry run of one or more new declarations: the engine's rendered entries with defaults, the implied template and options, the name check through the App, the creation rules' refusals as data, and the guard notices a person sees before any pull request exists (`team-review` for an author outside the owning team and team-planeteers, `batch-review` above three entries); every entry is rendered with `align: true` (the creation is the repository's opt-in to alignment), `align: false` is refused |
| `create_repository` | the declaration pull request adding the entries — each with `align: true`, the repository's opt-in to alignment — to `repositories/<team>.yaml` as the caller, reviewed by the owning team; once it merges, the reconciler creates each repository as its App, pushes the scaffold and sets it up, so no owner role is needed. The pull request commits the entry `validate_repository` rendered, the creation defaults (`gen.ci.generate: true`) written out, and each repository's `firstRelease` says whether v0.1.0 follows on its own. The record expects the reconciler run of that pull request (`setup.pendingRun`, as after an Align now), so the inventory reads its artifact within the pending interval |
| `watch_repository` | follows a new repository to readiness after `create_repository`, blocking up to `timeout` seconds (default 120, at most 150): the phases `declared`, `merged`, `created`, `scaffolded`, `setUp` (the reconciler run of the pull request, or a later run that finished after the merge, its failed steps and findings) and `released` (the first release with green CircleCI statuses; while CircleCI is silent the run's release step decides, and while the run found no CircleCI pipeline the phase waits until a member of the owning team sets it up with their CircleCI login, `devctl repo follow-circleci` at once or, for a repository devctl's pending pass picks, devctl v8.164.0 or later on a later command of theirs), each with its timestamp and duration — a repository whose release workflow is not auto-release (`gen.ci.releaseWorkflow`, else auto-release with `gen.ci.generate: true`) is ready once set up, with `withoutRelease`, and one without CI (`gen.ci.generate` false or absent, `withoutCI`) that auto-release still releases is released once its release exists; `ready`, `pending` (what is still waited for) and `failure` (the phase and why) — the data an agent narrates instead of reporting the link minutes early |
| `update_repository` | the entry replaced by the one passed (held to the schema, not the creation rules), one pull request as the caller |
| `transfer_repository` | the entry moved between two team files in one pull request naming the giving and the receiving team; the ask to the receiving team's channel, a notice to the giving team's |
| `set_lifecycle` | `deprecated`, `archived` or `deleted` set on the entry, with `align: true` beside it when the entry lacks it (the reconciler applies a lifecycle to an opted-in entry only); the ask to the owning team's channel says so. `deleted` needs `confirm`, the repository's name as the person typed it, and is refused without it: the reconciler deletes it on GitHub, the entry stays as the record |
| `approve_change` | the caller's GitHub team membership checked (the team named in the pull request), then the approving review submitted as the caller — what the Slack ask's Approve button calls as the clicking member; a pull request GitHub reports conflicting with its base (a neighbouring entry changed first) is re-rendered on the current base as the caller before the review, so it merges |
| `align_repository` | *Align now* for one repository, in the mode its team-file entry decides: `align` — the repository has opted in (`align: true` in its entry) and the reconciler workflow (`reconcile-repositories.yaml` in giantswarm/github) is dispatched for it as the caller, changing it to its declared set-up and the company baseline; `opt-in` — the repository is declared without the field: nothing is dispatched, the pull request that sets `align: true` in its entry (nothing else changes) is opened as the caller with auto-merge armed, the ask goes to the team's channel, and the reconciler's run of the merge aligns the repository; `check` — the repository has no entry and the workflow checks from the team alone, changing nothing; the answer carries the mode, the opt-in, whether the repository is declared, the planned changes of the last check, a warning paragraph and, for an opt-in, the plan and the opened pull request; the record shows `setup.pendingRun` until the inventory has read the run's artifact as `setup.lastRun` (with the run's `change` block); the team's standup channel hears nothing about a dispatch -- an Align now is the caller's, and its failed steps and findings are on the record and in the run |

Every tool's description and input schema as the server registers them, which `tools/list` answers and muster passes on: [`docs/tools.md`](docs/tools.md).

**Writes are pull requests.** Every write tool takes `dryRun` and `mode`. `dryRun: true` returns the plan —
the entry as it will read, the schema's verdict, the pull request and the ask that would follow — and
writes nothing. `mode: "commit"` is the only write mode: a branch and a pull request in giantswarm/github,
committed and opened with the caller's own GitHub token, so the author is the person. `mode: "apply"` is
refused for every write: a repository changed on GitHub without its declaration is the drift the reconciler
reports. Team files are edited byte for byte — header comment, comments on entries and the authors' key
order stay; only the one entry changes.

**A pull request stays mergeable.** When a neighbouring entry of the same team file changes first — a
repository declared next to the one being archived, two lifecycle changes side by side — GitHub reports the
pull request conflicting (`mergeable: false`) and neither a review nor auto-merge lands it. The change is
declarative, so `approve_change` re-renders it instead of anyone rebasing by hand: the entries the pull
request changes, found against its merge base, re-applied to the files as they read on the base now, the
branch force-pushed as the approver with that one commit — the pull request, its ask and its auto-merge
kept — then the review; the answer names the re-render (`rerendered`). The poller, which reads as the
inventory App and pushes nothing, notes a conflicting open pull request on the record
(`setup.pendingRun.conflictsSince`) and, for one approved already — its ask spent, its auto-merge unable to
fire — posts a fresh ask to the deciding team's channel, once, whose Approve re-renders and lands it.

**Existing entries are held to the schema, not the creation rules.** `gen.flavours`, `gen.language` and
`gen.ci.generate` are mandatory for an entry the reconciler *creates*; for a declared repository the
inventory validates the entry against the schema alone (the engine's checks then run for it), and the
creation rules appear only in `validate_repository`'s dry run for an added entry. The schema is the one
the team file declares — `.github/repositories.schema.json` beside the team files, read at the same
commit — not the copy embedded in the manager's devctl: an entry using a field of a newer devctl release
converges, with the advisory finding `entry-field-unknown` naming the fields the engine's checks do not
cover; a malformed entry stays `entry-refused`. The write tools' dry runs (`validate_repository`,
`update_repository`, `transfer_repository`, `adopt_repository`, `set_lifecycle`, `align_repository`'s
opt-in) validate with the same
declared schema, so a dry run accepts what the inventory converges; the embedded copy validates only
while the team files declare none.

**Asks and messages go through Swarmgeist.** Lifecycle and transfer asks — naming the asking person — are
posted to klaus-gateway's team-review endpoint (`POST /reviews`, an Approve button calling `approve_change`
as the clicking member) into the team's `asks` channel. Notices go to `POST /notices` into the team's
`notices` channel: the giving team's transfer notice, and after a reconciler run one sentence about the
change for the team, rendered from the artifact's `change` block and the declaration — `alice created a
new repo: bumblebee-repo (app, go)`, `alice added the existing repo … to team-bumblebee`, `alice
transferred the repo … (app, go) from team-planeteers to team-bumblebee`, `alice archived the repo …`,
`alice deprecated the repo …` — linking the pull request, plus one sentence per failed step or finding
of that person's run with what to do, linking the run.

Five rules decide which of a run's findings is news for the team; the others stay on the record, in the
run's summary per team and on the Repositories page, which is where what is open is read. An advisory
finding (`default-icon`, `foreign-ruleset`, `declared-ruleset-missing`, `rulesets-not-enabled`,
`open-pull-requests`, `circleci-oauth-follow`) does not keep the repository from converging, and some are on
most of the org at once — every repository still built by an OAuth follow carries `circleci-oauth-follow` —
so it is not told. A finding of
kind `unchecked` — a check the reconciler's own token could not run — is the platform's to fix, not the
team's. A finding of kind `pending-pull-request` is the engine's own repair in flight: the `codeowners`
step opened that pull request in the run that reports it and the bot-PR sweep merges it, so telling the
team to merge it asks for work nobody has to do. A finding the record's live check no longer reports was
fixed between the run and the poll — the poller reads a run's artifact minutes after the run finished,
the collector runs the engine's read-mode checks in the same refresh, and those checks are the state now:
per kind the step reported, the live check's findings are the ones posted, in its words, and none when it
found the step clean; a step the live check skipped, failed or has no result for leaves the run's
findings standing (silence about a missed tag build would be worse than a sentence from minutes ago). And a finding the team has already
been told about is not told again: `setup.told` holds the sentences posted, so a decision or chore that
stands is heard once rather than on every merged change of the entry, and again only after it has gone
away and come back. A failed step is always posted — it is a property of that run under the reconciler's
write identity, which the read-only check cannot reproduce.

A run nobody's change is behind — an Align now,
the schedule, an artifact without a `change` block — posts nothing, findings and failures included: the
reconciler doing its job is not news, and the nightly's findings would repeat every night; they stay on the
record and in the run's summary per team. An edit a person made (`changed`) posts its failed steps and
findings alone.

**A release nothing was published for is told once, within minutes.** The release watch
(`inventory.releases.interval`, default 5m) follows the latest release of every declared repository from
its tag to the end of the tag's own CircleCI pipeline: per pass, two GraphQL queries of 50 over the 100 most
recently pushed repositories (a tag follows the push of its commit within minutes; GitHub stops a query after
about ten seconds, and 100 repositories in one query take about that long), and for every release still
running the tag's pipeline on CircleCI — found by its tag (`vcs.tag`, or the trigger's ref of a pipeline the
CircleCI GitHub App started, which carries no `vcs`), never a branch pipeline at the same commit, which the
commit's statuses cannot tell apart — its workflows (the newest run per name: a rerun
from failed is a second run of the same name) and the jobs of a failed one. A red pipeline is one
sentence to the team's `notices` channel, naming the tag, the pull request behind it, the failed jobs and
how they failed, the rerun from failed as the fix and `devctl release wait` to confirm, linking the failed
workflow: `backstage: release v2.58.8 (pull request #2567) is red, the tag pipeline 11508 failed in
build-image-arm64 (timed out) — rerun the workflow from failed on CircleCI, then devctl release wait
giantswarm/backstage v2.58.8 confirms it`. A tag without a pipeline `inventory.releases.grace` (default
10m) after its creation is the missed build, told the same way, linking the project's pipelines — never a
tag whose pipeline an earlier pass found: the lookup reads the project's newest pipelines only, and a busy
project pushes the tag's out of them. Without a token CircleCI lists a public project's pipelines but answers
their workflows 404; it answers a workflow by id, and no job (404 since 2026-11-18). Then, and once a found
pipeline is no longer listed, the watch follows the target URLs of the tag commit's `ci/circleci:` statuses
(a GitHub App pipeline's status names its workflow; an OAuth follow's names a job, read for its workflow
only where CircleCI answers it) and keeps the workflows of the tag's own pipeline by its number, so a branch
or candidate pipeline's statuses at the same commit change nothing. A status of a job the declaration runs on
the tag that none of the read workflows has is another pipeline's, posted over the tag's: the release is not
built from such a read (it keeps watching, and reads `unchecked` once the pipeline is gone), and
`watch_repository` keeps waiting. Without a token an OAuth follow's tag
pipeline is therefore not read: the release keeps watching while the pipeline is listed, then reads
`unchecked`, and the record's `release` step falls back to the tag commit's statuses; nothing is told, a red
pipeline included. `watch_repository` reads the `released` phase the same way, and decides from the
statuses where no status leads to a workflow. What was
told is the record's `setup.release.told`, so the team hears about a release once: a later pass over the
same red tag says nothing, a rerun that goes green turns the record built silently, and the next tag is a
new watch. The record's `release` step and findings (`red-release`, `missed-tag-build`) follow the watch
once it has read the tag, so the Repositories page and `devctl repo status` say what the notice said. A
public repository's pipeline is found without a token, as CircleCI answers it; a private one needs
`circleci.existingSecret`, and reads `unchecked` without it — nothing is posted. Both channels come from
the team's channel file in the team-files repository, `teams/<team>.yaml` (`asks: {id, name}`,
`notices: {id, name}`), read strictly: an unknown key, a channel without its ID or name, or a file
without `notices` is refused, and nothing stands in for a missing channel. Messages are delivered to the
`id`; the `name` is only shown, as `channelName` beside the ID in every planned message and delivery.
Naming `asks` is the team's opt-in: a team whose file has no `asks`, or no file, hears nothing from
repository set-up, notices included. `reviews.debugChannel` (a channel ID) redirects every ask and notice
for a test round, the text closing with the team's channel name. Authentication is this pod's projected ServiceAccount token
(audience `klaus-gateway`). Every ask and notice carries an `Idempotency-Key` named after what it is posted for
(the pull request, the run, the release), so the client sends it again after a lost answer and a later run that
posts it again reuses the key: the gateway posts it to Slack once. An undelivered ask is reported in the result;
approving on GitHub is equivalent.

## The pattern

The server is one of the platform's *managers*: the logic lives here, MCP is the only surface, and every
write tool takes `dryRun` and `mode`.

- **Behind muster, acting as the caller.** The chart registers the server as a muster `MCPServer` in
  OAuth mode, pinned to the GitHub App `giantswarm-repo-manager` as its authorization server (issuer
  identity `https://github.com/apps/giantswarm-repo-manager`, GitHub's authorize and token endpoints, the
  App's client from the Secret `giantswarm-repo-manager-oauth-client`, `grantScope: subject`) — the
  pattern of the `github` and `pro` servers on the platform. muster runs the consent once per person,
  stores and refreshes their user token and puts it on every call as the bearer; the server verifies it
  with `GET /user` (once per token, cached for 15 minutes) and the caller and the token travel with the
  request. Without a bearer, or with one GitHub refuses, the MCP endpoint is a 401 naming the sign-in
  (`core_auth_login server=giantswarm-repo-manager`) — nothing runs as the ServiceAccount. Its
  protected-resource metadata names the pinned App. muster and the Dev Portal changed nothing for this.
- **Every GitHub call as the person.** The bearer is the person's own token through the App: their teams,
  the team-file commit, the pull request and the workflow dispatch land as them, bounded by GitHub to the
  person's rights ∩ the App's. This server holds no token, exchanges none and lets no personal token stand in.
- **The engine is imported, not re-implemented.** Validation of a declaration against the repositories
  schema, the creation rules, template derivation and the name check come from devctl's
  `pkg/reposetup` package; `get_info` reports the engine's module version from the build info.
- **Only `mode: commit`.** The write framework (`internal/tools/write.go`) owns `dryRun` and `mode` for
  every write tool: `dryRun: true` returns the rendered change and writes nothing; `mode: "commit"` opens
  the team-file pull request as the person; **`mode: "apply"` is refused before any tool body runs** — a
  repository changed on GitHub without its declaration is exactly the drift the reconciler reports. The
  tools' input schemas advertise `commit` as the only mode.

## Identities

| Identity | Used for | Configured by |
|---|---|---|
| **The person** (their GitHub user token through the App `giantswarm-repo-manager`, put on every call by muster) | who is calling (`get_info`'s `caller`, verified with `GET /user`); every write: team-file pull requests, the reconciler dispatch; the reads as the person (their teams) | `oauth.enabled`, `muster.mcpServer.auth.authorizationServer.*` (the pin; the Secret `giantswarm-repo-manager-oauth-client` holds the App's client) |
| **The inventory App installation** (`giantswarm-repo-manager-inventory`, read-only: Administration, Contents, Pull requests, Issues, Commit statuses, Checks — the engine's protection step reads the default branch head's check runs to learn which conditional checks exist, and without it every repository carries the finding `unchecked` (the checks on main not readable with this token, 403) —, Metadata, Organization members) | unattended, read-only inventory reads (GraphQL sweeps, the engine's checks in read mode) and the engine's name checks — its own rate budget; `get_info` names it as `inventory.identity` (`app giantswarm-repo-manager-inventory (installation <id>)`, or `not configured`). Nothing stands in for it: without the App there are no unattended reads, and the tools that need them say so | `githubApp.appID`, `githubApp.installationID`, `githubApp.existingSecret` (`private-key`) |

No CircleCI token. The inventory's CircleCI facts come from GitHub and the reconciler: whether CircleCI builds
a repository from the `ci/circleci:` commit statuses on its default branch head (read with the repository, as
the inventory App — CircleCI posts them for the projects it builds) together with the `.circleci/config.yml`
blob; which pipeline builds it — the CircleCI GitHub App's, an OAuth follow's, both, or none (`circleci.pipeline`) —
from the reconciler's run artifact, read from GitHub after every run (its `circleci` step), and from the engine's
read-mode check of the same step whenever that ran after the run. What neither source
yields, the record names as `unknown` — the last pipeline is not derivable and is not part of the record.
`get_info` reports `circleci.source: statuses+artifact`. The engine's read-mode checks need no CircleCI client
either: their `circleci` step reads who posted the CircleCI statuses of the default branch's recent commits
(`circleci-app[bot]` is the GitHub App pipeline; a person is an OAuth follow, the advisory finding
`circleci-oauth-follow`; none is `circleci-pipeline-missing`), their `release` step the tag commit's statuses from the
GitHub App. Where the release watch read the tag's own pipeline, its answer replaces the release step for that tag,
and for a release published after the check (waiting until it has found the pipeline).
CircleCI has no service accounts, so neither the reconciler nor this server creates a pipeline: a member of the
owning team does, with their own CircleCI login (`devctl auth login --circleci-only`, Write access; a repository
admin where CircleCI refuses the write). `devctl repo follow-circleci` does it at once. devctl v8.164.0 and later,
signed in to muster too (`devctl auth login --muster-only`), also sets up the pending pipelines of its person's
teams on a later command, at most once every six hours and not under `CI` or `DEVCTL_NO_CIRCLECI_PENDING`: it
picks the repositories whose records carry `circleci-pipeline-missing` and that have a team, are on GitHub, not
archived, and in production or without a lifecycle. `watch_repository` waits for the pipeline naming the command,
and promises the automatic set-up only for a repository devctl picks.
The record's `ci` block answers the rest from the configuration on the default branch (`.circleci/config.yml`,
`workflows.yml`, `custom.yml`, read with the repository): the architect orb version, whether the images include arm64, how they reach
the China registry (`split`, `inline`, `custom`, `none`) and whether images and charts are signed with cosign
(`signed`, `unsigned` with the reason, `unknown`, `none`); `list_repositories` rows carry and filter by them.

Effective rights of a write are the person's own ∩ the App `giantswarm-repo-manager`'s permissions, on
the repository at hand. No personal token, no token held or exchanged by this server, no broker; the
login App that signs people in to the portal is untouched and gains no write scope.

## The inventory

One Valkey record per repository of the org, filled by a full sweep on a schedule (`inventory.sweep.interval`,
default daily), one repository per artifact of each completed reconciler run (the poller reads the workflow's runs from
GitHub as the inventory App every `inventory.reconciler.pollInterval`, default 5 min, every 30 s while an Align now is
pending — nothing reaches the server from the workflow) and on demand (`refresh_repository`). GitHub is read as the App through
GraphQL — repository metadata 20 a page (halved when GitHub cannot answer a page), default-branch history in aliased batches of 20 — and the engine's checks run
in read mode per accepted declaration (`inventory.sweep.engineChecks`); the protection step compares the
ruleset's rules and reports its bypass list as not compared (`inventory.engine.devctlAppID` stays 0: GitHub shows a
ruleset's bypass actors to identities that administer the repository, which the inventory App does not). `--sweep-once` runs one sweep and prints the
summary (calls, GraphQL points, REST calls, duration); `inventory.sweep.graphqlBudgetFloor` stops a sweep cleanly when
the budget runs low, `inventory.sweep.restBudgetFloor` pauses its engine checks until the REST budget resets. Each
record is written as soon as it is built and checked, and a pod that starts during an unfinished sweep takes it up at
once, keeping the records written since its start (`inventory:sweep-cursor`). The record and its findings are described in
[`docs/inventory-record.md`](docs/inventory-record.md).

## What the tests prove

- The release watch (`internal/e2e/releases_test.go`, against a fake CircleCI API and the fake gateway): a green tag
  pipeline beside a red branch pipeline at the same commit is built and silent; a red tag pipeline is one notice to
  the team's standup channel naming the tag, the pull request, the failed jobs with how they failed and the rerun,
  linking the failed workflow, and nothing on the next pass; a rerun from failed that goes green turns the record
  built without a word; a tag without a pipeline is a missed build after the grace period, told once; a private
  repository read without a token is unchecked and silent; a refresh keeps what the watch knows and writes the
  record's release step from the tag's pipeline. Three CircleCI reads per red release, two per green one.

- **The tools** (`internal/e2e/tools_test.go`, a fake giantswarm/github with contents, git data, pull requests,
  reviews and dispatches, a fake klaus-gateway): `validate_repository` renders an accepted entry with its template and
  refuses a bad one as data, carries `team-review` for an outsider and `batch-review` for four entries;
  `create_repository` with `dryRun` opens nothing; `mode: apply` is refused on every write; a commit opens the pull
  request under the person's login; a transfer's pull request
  touches both files and names both teams, the ask reaches the receiving team's channel and the notice the giving
  team's; `set_lifecycle: archived` opens the pull request and posts the ask whose Approve calls
  `approve_change`; `approve_change` refuses the outsider and lands the member's review; `update_repository` rewrites
  one entry and leaves the rest of the file byte-identical; `list_repositories` scopes per caller (their GitHub
  teams, read as them) and applies the page's filters; `align_repository` dispatches the workflow as the person for an
  opted-in repository, the run's artifact lands as `setup.lastRun` with its `change` block and a converged Align now
  posts nothing, and for a declared repository without `align: true` it opens the pull request that opts it in as the
  person and dispatches nothing — the run of the merge lands on the record the same way; while the
  run of a merged pull request that created the repository posts the one sentence about it to the team's standup
  channel, linking the pull request, and its finding as a second sentence linking the run; `watch_repository` follows
  a creation — the record expects the run of its pull request and the poller runs at the pending interval — to
  `merged` pending before the merge, to `released` pending while CircleCI is silent, to ready once the statuses turn
  green during the wait, to ready once set up for a repository without CI, to a failed step, to a run that never
  reported (the finding worded for a creation) and to a red release, by the reconciler's finding and by CircleCI's status.
- `go test ./...` — the write framework refuses `mode: apply` for every registered write tool and
  advertises `commit` alone; the dry run is the engine's result; and, in `internal/e2e`, the whole
  identity chain against a fake GitHub: the person's user token as the bearer is verified with `GET /user`
  once (the next call is answered from the cache) and names the caller in `get_info` (`auth.mode: bearer`,
  the pinned App); a request without a bearer and one GitHub refuses are 401s whose challenge names the
  protected-resource metadata and whose body names the sign-in; the metadata names the pinned App; the
  App answers `GET /app`; a seeded Valkey is reported (a real one through `VALKEY_ADDR`, else in-process).
- **The inventory** (`internal/e2e/inventory_test.go`, a fake org behind the App's GraphQL): the full sweep leaves one
  record per repository — declared and present, declared but gone, a refused declaration, undeclared, archived — with
  the findings, the engine's read-mode result, CircleCI and Renovate; the tools list the rows by name, filter them (`team`
  under `mine`, `archived`, `lifecycle` counting GitHub's archived flag) and refresh one; the reconciler's run is stored and
  survives the next refresh; a sweep stops cleanly at the GraphQL budget floor; a sweep stopped mid-way twice is finished by
  the third pod, which checks only what is left and writes the summary once (`internal/e2e/sweep_resume_test.go`); the
  schedule takes an unfinished sweep up at once; the checks wait out the REST budget's end. Every filter value of `list_repositories`
  has a table test (`internal/tools/filter_test.go`).
- `make scenario-test` — muster's own scenario harness (`tests/scenarios`) with a mocked GitHub: a backend
  registered the way this chart registers the server (OAuth mode, pinned to the App as the authorization
  server, `grantScope: subject`); a person authorizes the App once and muster puts their token on the call
  (the backend echoes the bearer it received); a second session of the same person adopts the grant
  without a sign-in; a person without a grant is not authenticated and `core_auth_login` answers them the
  sign-in URL. The harness runs its mocks on ports of its own choosing, so the server half runs against
  fakes in Go; both halves run in the `scenario-test` CI job with a Valkey service container.
- The proof on an installation — this server registered with the installation's muster, a person's
  portal call carrying their App token — is the release's acceptance and is not covered by CI.

## Deploying

The chart is published to the Giant Swarm catalog as `giantswarm-repo-manager`; see
[`helm/giantswarm-repo-manager`](helm/giantswarm-repo-manager/README.md) for its values.
`muster.mcpServer.enabled` with `oauth.enabled` registers it with muster in OAuth mode, pinned to the App
(`muster.mcpServer.auth.authorizationServer.*`; the Secret `giantswarm-repo-manager-oauth-client` in the
release namespace carries the App's `client-id` and `client-secret`), `githubApp.*` sets the inventory App
`giantswarm-repo-manager-inventory` as the identity of the unattended reads.

## Development

See [docs/development.md](docs/development.md).
