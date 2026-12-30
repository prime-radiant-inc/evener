# Repository Project Identity Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give a git repository one project identity across hosts and hubs so that showing a project and messaging a project's sessions reach the same sessions everywhere.

**Architecture:** Directory identity stays. A hub resolves a normalized git origin to the projects that share it on every source it can read: its own per-source tree rows, and each connected host's own project roster, asked over the cross-hub operation the hubs already use to list and message each other's sessions. Peer rows, rail coalescing and a project-wide `delegate_send` read that resolution. Project deliveries ride the existing cross-hub message path with a delivery kind, a listed session instance and one record per delivery.

**Tech Stack:** Go (hub, daemon, `identifier`, `appwire`), TypeScript (`appwire-client`), Swift (generated wire types), scripted-provider tests.

**Spec:** [docs/superpowers/specs/2026-12-30-repo-project-identity-design.md](../specs/2026-12-30-repo-project-identity-design.md)

## Global Constraints

- A project is its git repository when git names one and otherwise that directory on that host. No third kind. Per-directory identities and storage keys do not change.
- A project message reaches running sessions only and never resumes a session. A direct message resumes an exited receiver as today.
- No cap on receivers, no per-hub limit and no exchange limit. The existing per-session rate window of 20 messages per 10 minutes stays; a project send counts once at the sender's hub and a project delivery is not counted at a receiving hub.
- No origin is probed for on any host. The session's own record is the only source.
- Cross-hub listing and messaging already exist (`cmd/evener-hub/session_peer_hubs.go`: identify with hub ID and peer key, `controllerHubs`, `answerHub`, `messageAcross`, `peerHub.list`). This plan adds to them and replaces none of them.
- Every peer message carries actor `peer` and the authority label; it never counts as Jesse speaking.
- Tests assert behaviour, never copy. Default tests are deterministic and use the scripted provider; no network, no credentials.
- Every task that changes a wire type runs `make generate` and commits the regenerated outputs in the same commit as the type, or `make lint` fails on `lint-generated`.
- Each PR runs `make lint-changed` before pushing and leaves `make lint`, `make vet`, `make test` to CI.
- The hub works with any older daemon; no compatibility layer for an older hub on the far side of a bridge.
- Generated clients (`appwire-client/typescript/types.gen.ts`, `ios/Packages/EvenerKit/Sources/AppWireTypes/Generated/*`) are regenerated with `make generate`, never edited by hand.

## Review Focus

1. A remote URL carrying a token in a query string on an scp-shaped remote, such as `git@host:owner/repo.git?token=x`: the repository value must not contain `token`. Pinned in Task 1.
2. Two hosts with the same directory path and different repositories: neither host's directory may lose or borrow a repository, and the rail must still merge the hosts that share one. Pinned in Tasks 2 and 4.
3. A receiver cleared between listing and delivery: the replacement session must receive nothing and the receipt must say why; an archived project with a still-running daemon must not receive it. Pinned in Task 11.
4. A hub restart between a send and its retry, with the only receiver since exited: the retry must not report a definite refusal in place of the first attempt. Pinned in Task 12.
5. A bridge drop after a host hub accepted a project delivery: the resend must answer from the record and deliver nothing twice. Pinned in Task 11.

---

## PR 1: Resolve and show

Branch: `repo-identity-resolve`. Base: `origin/main`.

### Task 1: NormalizeRepository drops query strings and credentials-bearing shapes

**Files:**
- Modify: `identifier/repository.go`
- Test: `identifier/repository_test.go`

**Interfaces:**
- Produces: `func NormalizeRepository(raw string) string` (unchanged signature; new rules below). Later tasks call it on raw origins only.

- [ ] **Step 1: Write the failing tests**

Add to `identifier/repository_test.go`:

```go
func TestNormalizeRepositoryDropsQueryAndFragmentFromSchemelessRemote(t *testing.T) {
	// git@gitbox.example:owner/repo.git?token=x and git@gitbox.example:owner/repo.git
	// both normalize to "git@gitbox.example/~/owner/repo"; the result contains no "token".
}

func TestNormalizeRepositoryRejectsOpaqueSchemeAuthority(t *testing.T) {
	// "https:token@github.com/owner/repo.git" normalizes to "".
	// "gitbox:/srv/repo.git" and "github.com:owner/repo" still normalize to their values.
}

func TestNormalizeRepositoryTreatsTrailingDotHostAsLoopback(t *testing.T) {
	// "ssh://localhost./srv/repo.git" and "git@127.0.0.1.:srv/repo.git" normalize to "".
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./identifier/ -run 'TestNormalizeRepository(DropsQueryAndFragment|RejectsOpaqueSchemeAuthority|TreatsTrailingDotHostAsLoopback)'`
Expected: FAIL.

- [ ] **Step 3: Implement the rules in `identifier/repository.go`**

In `normalizeRepositorySCP`, cut the raw string at the first `?` or `#` before the colon lookup. Route an input whose text before the first `:` is a known URI scheme (`http`, `https`, `ssh`, `git`) to `normalizeRepositoryURL` even without `://`, and return `""` there when `parsed.Host == ""` or `parsed.Opaque != ""`, so the opaque credential form is rejected while short-host scp origins keep working. In `isLocalRepositoryHost`, strip one trailing `.` from the host before the comparisons.

- [ ] **Step 4: Run the identifier tests and the hub's thread-list metadata test**

Run: `go test ./identifier/ && go test ./cmd/evener-hub/ -run 'TestThreadList.*Origin'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add identifier/repository.go identifier/repository_test.go
git commit -m "fix(identifier): keep credentials and loopback spellings out of repository identity"
```

### Task 2: Directory facts are decided per source

**Files:**
- Modify: `cmd/evener-hub/internal/hubcore/tree.go` (`groupTopLevel`, `projectAccumulator`)
- Modify: `cmd/evener-hub/navigation_projection.go` (`navigationMergeProjectContext`)
- Test: `cmd/evener-hub/internal/hubcore/tree_source_repository_test.go`
- Test: `cmd/evener-hub/navigation_projection_test.go`

**Interfaces:**
- Produces: `TreeProject.Repository` is decided among sessions of one source only. A row that has a repository is never path-merged across sources with a row that has a different repository or none; rows with no repository keep today's path merge.

- [ ] **Step 1: Write the failing tests**

In `tree_source_repository_test.go`:

```go
func TestGroupTopLevelKeepsRepositoryPerSource(t *testing.T) {
	// Same directory path on "local" with origin A and on "sfo" with origin B:
	// two rows, Repository A with Sources {""} and Repository B with Sources {"sfo"}.
}

func TestGroupTopLevelDoesNotLendRepositoryAcrossSources(t *testing.T) {
	// Same directory path, "local" with no origin and "sfo" with origin B:
	// two rows; the local row has Repository "".
}

func TestGroupTopLevelMergesRepositoryWhenSourcesAgree(t *testing.T) {
	// Local A and sfo A at the same path: one row with Repository A and Sources {"", "sfo"}.
	// Two sources with no origin at the same path: one row, Repository "", as today
	// (TestBuildTreeLiveFilterUsesEntrySourceForMergedProject must keep passing unchanged).
}
```

In `navigation_projection_test.go`:

```go
func TestMergeProjectRepositoryRequiresAgreement(t *testing.T) {
	// Two groups merged by the same key with Repository X and Y: the merged row has Repository "".
	// Two groups with X and X: the merged row has X.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/internal/hubcore/ -run 'TestGroupTopLevel(KeepsRepositoryPerSource|DoesNotLendRepositoryAcrossSources)' && go test ./cmd/evener-hub/ -run TestMergeProjectRepositoryRequiresAgreement`
Expected: FAIL.

- [ ] **Step 3: Partition the accumulator key by source**

In `groupTopLevel`, accumulate per (source, project key) first, applying `repositoryConflict` within one source, then merge accumulators that share a project key only when their repository values are equal, where "" merges only with "". The merged row's `Repository` is that common value. In `navigationMergeProjectContext`, set the merged `Repository` to the common value only when every group's `Repository` is equal and non-empty.

- [ ] **Step 4: Run the tree, projection and navigation tests**

Run: `go test ./cmd/evener-hub/internal/hubcore/ && go test ./cmd/evener-hub/ -run 'TestNavigation|TestMergeProject|TestGroupTopLevel|TestCoalesc'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/internal/hubcore/tree.go cmd/evener-hub/internal/hubcore/tree_source_repository_test.go cmd/evener-hub/navigation_projection.go cmd/evener-hub/navigation_projection_test.go
git commit -m "fix(hub): decide a directory's repository among its own host's sessions"
```

### Task 3: The owner's normalized repository travels on the thread row

**Files:**
- Modify: `appwire/types_thread.go` (`GitInfo.Repository string` with JSON key `repository`)
- Modify: `agent/schema/env_info.go` (`EnvironmentInfo.GitRepository string`)
- Modify: `cmd/evener-hub/app_threadread.go` (set `GitInfo.Repository` beside `OriginURL`)
- Modify: `cmd/evener-hub/web_api_tree.go` (copy a remote row's `GitInfo.Repository` into tree meta)
- Modify: `cmd/evener-hub/internal/hubcore/tree.go` (read the normalized value; normalize the raw origin only for the hub's own sessions)
- Modify: `cmd/evener-hub/internal/hubcore/past_root_fingerprint.go` (classify `EnvInfo.GitRepository` in the shown-meta fingerprint lists so `TestShownMetaFieldsCoverSessionMeta` passes)
- Test: `cmd/evener-hub/app_threadlist_metadata_test.go`, `cmd/evener-hub/app_threadread_project_identity_test.go`
- Regenerate: `make generate` (also regenerates `docs/appwire-protocol.md`)

**Interfaces:**
- Produces: `appwire.GitInfo.Repository`, set by the owning hub to `identifier.NormalizeRepository(meta.EnvInfo.GitOriginURL)`; empty when there is none.
- Produces: `schema.EnvironmentInfo.GitRepository`, copied by the controller from a remote row.

- [ ] **Step 1: Write the failing tests**

```go
func TestThreadRowCarriesOwnerNormalizedRepository(t *testing.T) {
	// A past row with origin "git@github.com:owner/evener.git" serves a thread row whose GitInfo.Repository
	// equals identifier.NormalizeRepository of that origin; a row with no origin serves "".
}

func TestShortHostRemoteKeepsRepositoryOnTheWire(t *testing.T) {
	// A branchless past row with origin "gitbox:repos/tool.git": GitInfo.OriginURL is "" (the sanitizer cannot link it)
	// and GitInfo.Repository is the normalized value, so the row carries GitInfo.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestThreadRowCarriesOwnerNormalizedRepository|TestShortHostRemoteKeepsRepositoryOnTheWire'`
Expected: FAIL.

- [ ] **Step 3: Add the fields, populate them, regenerate**

In both saved-row constructors that build `GitInfo`, compute `identifier.NormalizeRepository` of the raw origin before the presence check and include it in that check, so a branchless session with a repository-only identity still carries its `GitInfo`; update the existing whole-struct expectations (such as `TestThreadListCarriesSanitizedGitOriginForNavigation`) to include `Repository`; copy it into `EnvInfo.GitRepository` for remote rows; in `groupTopLevel` read `GitRepository` when non-empty and otherwise normalize `GitOriginURL`. Run `make generate`.

- [ ] **Step 4: Run the hub read, list and tree tests**

Run: `go test ./cmd/evener-hub/internal/hubcore/ && go test ./cmd/evener-hub/ -run 'TestThreadList|TestThreadRead|TestTree|TestNavigation'`
Expected: PASS.

- [ ] **Step 5: Commit, including the schema and regenerated outputs**

```bash
git add appwire/types_thread.go agent/schema/env_info.go cmd/evener-hub/app_threadread.go cmd/evener-hub/web_api_tree.go cmd/evener-hub/internal/hubcore/tree.go cmd/evener-hub/internal/hubcore/past_root_fingerprint.go cmd/evener-hub/app_threadlist_metadata_test.go cmd/evener-hub/app_threadread_project_identity_test.go docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null; git status --short   # confirm every regenerated file is staged
git commit -m "feat(hub,appwire): carry the owning hub's normalized repository on thread rows"
```

### Task 4: The repository index and the rail through it

**Files:**
- Create: `cmd/evener-hub/internal/hubcore/repository_index.go`
- Test: `cmd/evener-hub/internal/hubcore/repository_index_test.go`
- Modify: `cmd/evener-hub/navigation_projection.go` (build the index from the per-source rows before the path merge; `navigationCoalesceRepositoryProjectsContext` groups through it)
- Modify: `hubapi/navigation.go` (`NavigationProjectSummary.Repository`)
- Modify: `cmd/evener-hub/testdata/navigation/value-records.json` (the `project` record gains `repository`; `TestNavigationValueRecordFixtureNamesEveryWireField` reflects over the Go type and fails while the field is missing)
- Modify: `appwire-client/typescript/state/navigation/codec.ts` (`PROJECT_KEYS` gains `repository`; decoding preserves an absent value)
- Modify: `cmd/evener-hub/navigation_projection.go` (`projectSummary`)
- Test: `cmd/evener-hub/navigation_project_repository_test.go`
- Test: `appwire-client/typescript/state/navigation/codec.test.ts`
- Regenerate: `make generate`
- Docs: `docs/product/subsystems.md` (navigation row)

**Interfaces:**
- Produces:
  - `type RepositoryIndex map[string][]hubcore.TreeProjectMember`, reusing the existing member type and moving `navigationCollectProjectMembers`'s logic into the index builder.
  - `func BuildRepositoryIndex(projects []TreeProject) RepositoryIndex` keyed by `TreeProject.Repository`, local (`Source == ""`) first, then by source, key and directory.
  - `hubapi.NavigationProjectSummary.Repository string` with JSON key `repository`, plus its entry in the navigation codec's key table (`appwire-client/typescript/state/navigation/codec.ts`, `PROJECT_KEYS`) and its field in the shared fixture's `project` record (`cmd/evener-hub/testdata/navigation/value-records.json`).

- [ ] **Step 1: Write the failing tests**

```go
func TestBuildRepositoryIndexOrdersLocalFirst(t *testing.T) {
	// Projects: local "a" and "b" and "sfo" "c" with Repository R: index[R] == [local a, local b, sfo c].
	// A project with Repository "" is in no index entry.
}
```

In `navigation_project_repository_test.go`:

```go
func TestCoalescingGroupsThroughRepositoryIndex(t *testing.T) {
	// The same membership as the existing coalescing tests, produced through BuildRepositoryIndex built from the
	// per-source rows: a local /work with repository A, a host /work with repository B and a host /q with repository A
	// yields a coalesced row for A whose members are the local /work and the host /q; the host /work stays its own row
	// with repository B under a distinct display key, and every session appears in exactly one project page.
	// Two hosts whose same-path rows carry repositories that neither coalesce also stay two rows with distinct keys.
}

func TestProjectSummaryCarriesRepository(t *testing.T) {
	// A coalesced row's summary has repository == the normalized value; a row whose project has none omits it.
}
```

In `codec.test.ts`:

```ts
test("a project record decodes its repository and one without it keeps the field absent", () => {
  // The shared fixture's project record decodes with its repository; a separate case with no repository in the
  // record decodes to an absent value, not an empty string.
});
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/internal/hubcore/ -run TestBuildRepositoryIndex && go test ./cmd/evener-hub/ -run 'TestCoalescingGroupsThroughRepositoryIndex|TestProjectSummaryCarriesRepository'`
Expected: FAIL.

- [ ] **Step 3: Implement the index and route coalescing through it**

Task 2 guarantees that a row with a repository is intact per source and never path-merged with a row of a different repository, so the tree the projection receives already separates repository A's sessions from B's at a shared path. `BuildRepositoryIndex` walks those rows once per catalog and collects members as `navigationCollectProjectMembers` does. `navigationCoalesceRepositoryProjectsContext` groups from that index before the remaining rows are folded by path key. Rows that Task 2 kept apart because their repositories differ stay apart through that fold too: when two such rows would share a navigation key, each keeps a distinct display key (the repository-scoped key `identifier.RepositoryProjectIDForScope` already provides, or the bare key for a row with no repository) and the member metadata keeps its original source and directory key, so a project action still addresses it. A repository's page lists only its members' sessions. `projectSummary` sets `Repository` from `TreeProject.Repository` when non-empty. The shared fixture's `project` record gains `repository`: `TestNavigationValueRecordFixtureNamesEveryWireField` reflects over `hubapi.NavigationProjectSummary` and fails while a JSON field is missing from that record, and `codec.test.ts` decodes the same file.

- [ ] **Step 4: Run the navigation tests**

Run: `make generate && go test ./cmd/evener-hub/internal/hubcore/ && go test ./cmd/evener-hub/ -run 'TestNavigation|TestCoalesc|TestProjectSummary' && make test-web`
Expected: PASS.

- [ ] **Step 5: Update the subsystem map row**

In `docs/product/subsystems.md`, the navigation row gains one sentence: a directory's repository is decided among its own host's sessions; rows merged across hosts carry a repository only when every member agrees; the summary carries `repository`.

- [ ] **Step 6: Commit**

```bash
git add cmd/evener-hub/internal/hubcore/repository_index.go cmd/evener-hub/internal/hubcore/repository_index_test.go cmd/evener-hub/navigation_projection.go hubapi/navigation.go cmd/evener-hub/testdata/navigation/value-records.json appwire-client/typescript/state/navigation/codec.ts appwire-client/typescript/state/navigation/codec.test.ts cmd/evener-hub/navigation_project_repository_test.go docs/product/subsystems.md docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(hub): resolve a repository to its members through one index"
```

- [ ] **Step 7: Run `make lint-changed`, push, open the PR Ready for Review, shepherd it**

---

## PR 2: See across hubs

Branch: `repo-identity-see`. Base: `origin/main` after PR 1 merges.

### Task 5: The dialing hub's display name in identify

**Files:**
- Modify: `appwire/session_tools.go` (`SessionToolsPeerParams.HubName string`)
- Modify: `internal/appserver/session_tools_connection.go` (store the name beside `peerHubID`; `SessionToolsPeerName(ctx) string`; a confirmation identify that omits the name keeps the one already stored on that connection)
- Modify: `cmd/evener-hub/internal/sshconn/ensure.go` (send `Options.SessionToolsHubName` as `HubName` on the initial identify)
- Modify: `cmd/evener-hub/internal/sshconn/manager.go` (`Options.SessionToolsHubName string`, the name the dialing hub sends)
- Modify: `cmd/evener-hub/hub_startup.go` (the `sshconn.Options` construction passes the hub's resolved display name)
- Modify: `appwire/client_session_tools.go` (the signed confirmation identify it builds carries `HubName` too)
- Test: `internal/appserver/session_tools_connection_test.go`, `cmd/evener-hub/internal/sshconn/session_tools_peer_test.go`

**Interfaces:**
- Produces: `func SessionToolsPeerName(ctx context.Context) string`, read by Task 14 for `from_hub`.
- Produces: `sshconn.Options.SessionToolsHubName`, which `hub_startup.go` sets to `hubDisplayName(cfg.HubName, cfg.LocalHostName)`, the name the initialize response reports, so a bridge started through the production options identifies with the same name.

- [ ] **Step 1: Write the failing tests**

```go
func TestIdentifyStoresDialerHubName(t *testing.T) {
	// After the full signed exchange (initial identify with HubName "magic-kingdom", then the confirmation identify),
	// SessionToolsPeerName(ctx) still returns it; a confirmation that omits the name keeps the stored one.
}
```

In `session_tools_peer_test.go`:

```go
func TestAttachedBridgeIdentifiesWithOptionsHubName(t *testing.T) {
	// A manager built with the options hub_startup.go passes, SessionToolsHubID and SessionToolsHubName included,
	// attaches to a test appserver and completes identify; the host then holds SessionToolsHubName as the dialer's name.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/appserver/ -run TestIdentifyStoresDialerHubName && go test ./cmd/evener-hub/internal/sshconn/ -run TestAttachedBridgeIdentifiesWithOptionsHubName`
Expected: FAIL.

- [ ] **Step 3: Implement and regenerate**

Run `make generate`; `ensure.go` sends `Options.SessionToolsHubName` as `HubName`; the handler stores it. `hub_startup.go` sets the option to `hubDisplayName(cfg.HubName, cfg.LocalHostName)`, the name the initialize response reports, so a bridge started through the production options completes identify with that name.

- [ ] **Step 4: Run the tests**

Run: `go test ./internal/appserver/ ./cmd/evener-hub/internal/sshconn/`
Expected: PASS.

- [ ] **Step 5: Commit, staging the regenerated outputs**

```bash
git add appwire/session_tools.go internal/appserver/session_tools_connection.go internal/appserver/session_tools_connection_test.go cmd/evener-hub/internal/sshconn/ensure.go cmd/evener-hub/internal/sshconn/manager.go cmd/evener-hub/hub_startup.go cmd/evener-hub/internal/sshconn/session_tools_peer_test.go appwire/client_session_tools.go docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(hub): carry the dialing hub's display name in identify"
```

### Task 6: The host's project roster on the cross-hub operation

**Files:**
- Modify: `appwire/session_tools.go` (`SessionOperationRequest.Projects *ProjectRosterParams`, added to the exactly-one-operation check in `Validate`; `SessionOperationResponse.Projects *ProjectRosterResponse`, the envelope `answerHub` fills in both bridge directions; `type ProjectRosterParams struct { Source, Cursor string }`, where `Source` is what the asking hub calls the answering one, as `SessionPeersRequest.Source` is; `type ProjectRosterProject struct { Key, Source, WorkingDir, Repository string }` mirroring `hubcore.TreeProjectMember`; `type ProjectRosterResponse struct { Projects []ProjectRosterProject; Sessions []SessionPeer; NextCursor string }`)
- Modify: `appwire/session_peers.go` (`SessionPeer.Repository`, `SessionPeer.ProjectKey`, `SessionPeer.InstanceID`)
- Create: `cmd/evener-hub/project_roster.go`
- Modify: `cmd/evener-hub/session_peer_hubs.go` (`answerHub` gains the `Projects` case)
- Test: `cmd/evener-hub/project_roster_test.go`
- Regenerate: `make generate`

**Interfaces:**
- Produces: `func (o *sessionOperations) projectRoster(ctx context.Context, params appwire.ProjectRosterParams) (appwire.ProjectRosterResponse, error)`, answered from the roster and `BuildRepositoryIndex`. Session rows carry the send's facts only (ref qualified with `params.Source`, instance, project key, repository, working directory, status); the branch and whiteboard a listing shows stay in `Peers`. The caller iterates `NextCursor` until empty.

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectRosterReportsProjectsAndRunningSessions(t *testing.T) {
	// Two projects in the index, one with repository R: the response lists both project rows with their repository
	// and one session row per running top-level session with projectKey, instanceId, repository and a ref
	// qualified with the asking hub's source name.
}

func TestProjectRosterPagesThroughAllSessions(t *testing.T) {
	// With more running sessions than one page holds, following NextCursor through the bridge call returns every session once.
}

func TestAnswerHubRefusesProjectsFromNonBridgeCaller(t *testing.T) {
	// The Projects member is refused without the bridge origin.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestProjectRoster|TestAnswerHubRefusesProjects'`
Expected: FAIL.

- [ ] **Step 3: Implement**

`answerHub` adds `case request.Projects != nil` calling `projectRoster`; session rows come from the roster through `peerFromEntry` with `peerRef` qualified by `params.Source`, skipping `peerBranch` and `AgentNote`; the connection's peer ID still identifies the caller. `Validate` counts `Projects` among the operations of which exactly one is set.

- [ ] **Step 4: Run the hub tests and regenerate**

Run: `make generate && go test ./cmd/evener-hub/ -run 'TestProjectRoster|TestAnswerHub|TestPeerHub'`
Expected: PASS.

- [ ] **Step 5: Commit, staging the regenerated outputs**

```bash
git add appwire/session_tools.go appwire/session_peers.go cmd/evener-hub/project_roster.go cmd/evener-hub/project_roster_test.go cmd/evener-hub/session_peer_hubs.go docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(hub,appwire): let a hub report its projects and running sessions to a peer hub"
```

### Task 7: `peers` rows with the caller's scope

**Files:**
- Modify: `cmd/evener-hub/session_peers.go` (`localPeers` fills `Repository`, `ProjectKey`, `InstanceID`; `peers` fills `Scope`)
- Modify: `appwire/session_peers.go` (`SessionPeersResponse.Scope *SessionScope`)
- Modify: `appwire/session_tools.go` (`type SessionScope struct { Repository string `json:"repository,omitempty"`; Directory, Host string }`)
- Test: `cmd/evener-hub/session_peers_test.go`, `cmd/evener-hub/session_peer_hubs_test.go`
- Docs: `docs/product/session-input.md`, `docs/product/subsystems.md` (session input row)

**Interfaces:**
- Consumes: `BuildRepositoryIndex` (Task 4).
- Produces: `SessionScope`, reused by the project receipt (Task 8).

- [ ] **Step 1: Write the failing tests**

```go
func TestPeersCarriesCallerScopeAndRepositoryFields(t *testing.T) {
	// scope.repository equals the caller's directory project repository; a row carries repository, projectKey and instanceId;
	// a connected host's row arrives through the existing cross-hub listing with the same fields.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./cmd/evener-hub/ -run TestPeersCarriesCallerScopeAndRepositoryFields`
Expected: FAIL.

- [ ] **Step 3: Implement, regenerate, run the peers tests, update the docs**

Run: `make generate && go test ./cmd/evener-hub/ -run 'TestPeers|TestPeerHub'`
Expected: PASS. `peerMatches` includes `SessionPeer.Repository`, with a test that a repository name appearing only in that field matches. `docs/product/session-input.md` gains `scope`, `repository` and the roster fields in present tense.

- [ ] **Step 4: Commit, staging the regenerated outputs**

```bash
git add appwire/session_peers.go appwire/session_tools.go cmd/evener-hub/session_peers.go cmd/evener-hub/session_peers_test.go cmd/evener-hub/session_peer_hubs_test.go docs/product/session-input.md docs/product/subsystems.md docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(hub): list peers with the caller's project scope and repository facts"
```

- [ ] **Step 5: Run `make lint-changed`, push, open the PR Ready for Review, shepherd it**

---

## PR 3: Message a project

Branch: `repo-identity-message`. Base: `origin/main` after PR 2 merges. This PR changes `delegate_send`'s tool definition: open it as a GitHub Draft (Hard Gate 1) and ask Jesse before marking it Ready.

### Task 8: Wire shapes

**Files:**
- Modify: `appwire/session_message.go` (`SessionMessageRequest.ToProject bool`; `SessionMessageRequest.ProjectDelivery bool` and `InstanceID string` for a delivery the hub sends on a listed receiver's behalf; `SessionMessageResponse.Project *SessionProjectReceipt`; `SessionProjectReceipt` with its fields in this order, because the tool result cap keeps the end: `Delivered []SessionProjectDelivered`, `NotDelivered []SessionProjectNotDelivered`, `Unknown []string` (receiver refs), `Unreachable []SessionProjectUnreachable` with `{Host, Reason string}` (the peer listing's own `Unreachable []string` stays as it is), `Counts SessionProjectCounts`, `Scope SessionScope`, `MessageID string`, `KnownRecord bool`)
- Modify: `appwire/session_tools.go` (`Validate`: `toProject` requires an empty `ref`)
- Test: `appwire/session_message_test.go`
- Regenerate: `make generate`

**Interfaces:**
- Produces: `SessionProjectDelivered{Ref, Delivery string}`, `SessionProjectNotDelivered{Ref, Reason string}`, `SessionProjectCounts{Delivered, NotDelivered, Unknown, Unreachable int}`.

- [ ] **Step 1: Write the failing test**

```go
func TestSessionOperationValidateRefusesProjectWithRef(t *testing.T) {
	// ToProject true with a non-empty Ref fails Validate; with an empty Ref it passes.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./appwire/ -run TestSessionOperationValidateRefusesProjectWithRef`
Expected: FAIL.

- [ ] **Step 3: Implement, regenerate, run the appwire tests, commit the outputs with the types**

Run: `make generate && go test ./appwire/`
Expected: PASS.

```bash
git add appwire/session_message.go appwire/session_tools.go appwire/session_message_test.go docs/appwire-protocol.md
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(appwire): add the project message request, delivery kind and receipt shapes"
```

### Task 9: Delivery IDs

**Files:**
- Create: `identifier/delivery.go`
- Test: `identifier/delivery_test.go`

**Interfaces:**
- Produces: `func DeriveDeliveryID(messageID, receiverRef, hubID string) (ClientMutationID, error)` in the client mutation ID format, a hash of the three inputs joined with `\x00`.

- [ ] **Step 1: Write the failing test**

```go
func TestDeriveDeliveryIDIsStableAndDistinct(t *testing.T) {
	// Same inputs give the same ID; changing any one input gives a different ID; every ID passes the validator.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./identifier/ -run TestDeriveDeliveryID`
Expected: FAIL.

- [ ] **Step 3: Implement, then run the identifier tests and commit**

Run: `go test ./identifier/`
Expected: PASS.

```bash
git add identifier/delivery.go identifier/delivery_test.go
git commit -m "feat(identifier): derive a delivery ID per receiver from a message ID"
```

### Task 10: Records, the known-ID gate, and counting once

**Files:**
- Modify: `cmd/evener-hub/session_messages.go` (`sentSessionMessage` gains `Deliveries []deliveryRecord`; `deliveryRecord{ID, Sender, Instance string; Outcome deliveryOutcome}`; `deliveryOutcome{Kind string /* accepted, refused, unknown */; Delivery, Reason string}`)
- Modify: `cmd/evener-hub/session_messages.go` (remove `maxLineageSessionMessages` and its check)
- Modify: `cmd/evener-hub/session_messages_test.go` and `cmd/evener-hub/session_peer_hubs_test.go` (replace the lineage-cap assertions with coverage that an exchange continues past ten messages; keep the rate-window and content-limit assertions)
- Test: `cmd/evener-hub/session_messages_test.go`

**Interfaces:**
- Produces: `func (r *sessionMessageRates) lookup(deliveryID string) (deliveryRecord, bool)`; `func (r *sessionMessageRates) record(rec deliveryRecord)`.

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionMessageKnownDeliveryAnswersFromRecordBeforeAdmission(t *testing.T) {
	// Deliver once, archive the receiver, deliver again with the same ID: the second answer equals the first and nothing is delivered again.
}

func TestSessionMessageUnknownOutcomeIsNotDowngraded(t *testing.T) {
	// A delivery recorded unknown, then retried while the receiver is archived: the outcome stays unknown.
}

func TestProjectDeliveryNotCountedAtReceivingHub(t *testing.T) {
	// Twenty-five project deliveries from one sender to this hub's sessions in ten minutes: all delivered, the sender's window unchanged.
}

func TestProjectDeliveryDoesNotResumeAndPinsInstance(t *testing.T) {
	// A project delivery to an exited receiver is refused as not running and nothing starts; a delivery whose listed
	// instance no longer matches is refused as cleared and the replacement session receives nothing.
}

func TestSessionMessageNoExchangeLimit(t *testing.T) {
	// Two sessions exchange twelve messages without a user turn; the twelfth is delivered.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestSessionMessage|TestProjectDeliveryNotCounted'`
Expected: FAIL.

- [ ] **Step 3: Implement**

Extend the in-memory record. In `deliverMessage`, consult it before `admitSessionMessage`, and skip `admit`'s count when `m.ProjectDelivery` is set; a project delivery runs under `withDeletionTargetOwnership` instead of `withSessionResume` and passes the listed `InstanceID` as `ExpectedInstanceID`, so an instance changed by a Clear is refused as cleared. `messageAcross` does not call `admitSenderMessageRate` for a project delivery; the send was charged once at entry by Task 11. Delete the lineage cap.

- [ ] **Step 4: Run the session message tests and commit**

Run: `go test ./cmd/evener-hub/ -run 'TestSessionMessage|TestProjectDelivery'`
Expected: PASS.

```bash
git add cmd/evener-hub/session_messages.go cmd/evener-hub/session_messages_test.go cmd/evener-hub/session_peer_hubs_test.go
git commit -m "feat(hub): record each delivery, answer known IDs from the record, and drop the exchange cap"
```

### Task 11: The fan-out

**Files:**
- Create: `cmd/evener-hub/session_project_message.go`
- Modify: `cmd/evener-hub/session_tools.go` (dispatch `Message.ToProject`)
- Modify: `cmd/evener-hub/session_peer_hubs.go` (`messageAcross` carries `ProjectDelivery` and `InstanceID`)
- Test: `cmd/evener-hub/session_project_message_test.go`, `cmd/evener-hub/e2e_peer_messages_hosts_test.go`
- Docs: `docs/product/session-input.md`, `docs/product/subsystems.md`

**Interfaces:**
- Consumes: `BuildRepositoryIndex`, `sessionMessageRates`, `DeriveDeliveryID`, the `Projects` roster member (Task 6), `messageAcross`, `withDeletionTargetOwnership`, `liveEntryArchived`.
- Produces: `func (o *sessionOperations) messageProject(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error)`.

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectMessageReachesRunningSessionsOfEveryClone(t *testing.T) {
	// Two local clones with a running session each and one exited session: both running sessions receive the message
	// once; the exited session is not resumed; the caller is not a receiver.
}

func TestProjectMessagePinsTheListedInstance(t *testing.T) {
	// A receiver cleared between listing and delivery: reported not delivered; the replacement session's transcript holds no message.
}

func TestProjectMessageSkipsArchivedReceiverWithRunningDaemon(t *testing.T) {
	// A project archived while its receiver's daemon still runs: that receiver is reported not delivered as archived.
}

func TestProjectMessageReachesHostReceiverThroughExistingSend(t *testing.T) {
	// Over a real two-hub bridge: a project send from the controller reaches the host's running session with
	// ProjectDelivery set and the listed instance; the host hub does not resume an exited receiver and does not count it.
}

func TestProjectMessageResendAfterLostAnswerDeliversOnce(t *testing.T) {
	// The host hub accepts a delivery and its answer is lost; the resend with the same delivery ID is answered from
	// the record and the host session's transcript holds one message.
}

func TestProjectMessageReportsUnreachableHostAndScope(t *testing.T) {
	// A host that cannot be reached: the receipt's unreachable names it, counts are exact, and scope names the repository.
	// A peer that answers the roster read with CodeInvalidParams is listed with that reason and the send continues.
	// With the caller alone and that host unreachable, the send is accepted; with every source in scope answered and no
	// receiver, refused.
}

func TestProjectMessageFromDirectoryWithoutRepositoryEndsAtLocalRoster(t *testing.T) {
	// The caller is alone in a directory with no recorded repository and a configured host is offline: no peer hub is
	// asked, nothing is reported unreachable, and the send is refused as having no other running session. With another
	// local session in that directory, that session receives the message, no host session does, and no host is listed.
}

func TestProjectDeliveryHoldsDeletionFence(t *testing.T) {
	// A receiver whose deletion starts at delivery is not reported as delivered.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestProject(Message|Delivery)'`
Expected: FAIL.

- [ ] **Step 3: Implement**

Validate the send through the existing content admission (`validateSessionMessageContent`) and charge it once with `admitSenderMessageRate` at entry, before any receiver is listed. Resolve the caller's scope from the index, or, for a caller with no repository, from its local directory project and the local roster, and take receivers only from the sources within that scope. A directory-scoped send ends at the local roster: it asks no peer hub, reports no unreachable host, and is refused as empty when no other session runs in that directory. A repository-scoped send enumerates peers with the existing `peerHubs()`, which covers the hosts this hub dials and the controllers dialed in, so a host session's project send reaches controller sessions too, and reads each peer's roster in parallel, following each `NextCursor`; a peer that answers the roster read with `appwire.CodeInvalidParams`, because it predates the member and its `SessionOperationRequest.UnmarshalJSON` rejects the unknown field, is reported unreachable with that reason and the send continues. It is refused as empty only when the local roster and every peer hub answered and none had a receiver; with the caller alone and a host unanswered, it is accepted and names that host. List receivers with their instance IDs; derive delivery IDs from each receiver's ref as its own hub spells it and that hub's verified hub ID, taking one source per hub ID so two names for one hub list a receiver once; deliver local receivers through the same `deliverMessage` project branch a bridged delivery uses (content already validated, archived check inside the deletion fence, no resume, the listed instance, no second charge); deliver remote receivers through `messageAcross` with `ProjectDelivery` and `InstanceID`, resent once with the same ID when the answer is lost; record each outcome; build the receipt with its summary last.

- [ ] **Step 4: Run the hub message tests and update the docs**

Run: `go test ./cmd/evener-hub/ -run 'TestProject|TestSessionMessage|TestPeerMessages'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/session_project_message.go cmd/evener-hub/session_project_message_test.go cmd/evener-hub/session_tools.go cmd/evener-hub/session_peer_hubs.go cmd/evener-hub/e2e_peer_messages_hosts_test.go docs/product/session-input.md docs/product/subsystems.md
git commit -m "feat(hub): send one message to a project's running sessions on every host"
```

### Task 12: Retries that keep the first attempt's uncertainty

**Files:**
- Modify: `cmd/evener-hub/session_project_message.go` (a known message ID answers from the records; an unknown ID that carries text is a first attempt; an unknown ID with no text is refused as unresolved; `KnownRecord`)
- Modify: `agent/session_tools_peer_send.go`, `agent/session_tools_peer_send_test.go` (report both outcomes)

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectMessageRetryAnswersFromRecords(t *testing.T) {
	// After a lost first answer: a receiver that exited since is still reported delivered; an unknown receiver is
	// delivered again once; no accepting receiver sees the message twice.
}

func TestProjectMessageRetryAfterRestartIsFirstAttempt(t *testing.T) {
	// With no record and the retry carrying the original text: the send lists the sessions running now, repeats nothing
	// to a receiver that accepted, reaches a session that started since, and the receipt reports KnownRecord false.
}

func TestProjectMessageRetryWithoutRecordOrTextIsRefused(t *testing.T) {
	// With no record and empty content: the retry is refused before any receiver is listed, nothing is sent, and the
	// result says the first attempt's outcome remains unresolved and that a fresh attempt needs the original text.
}

func TestProjectMessageRetryReplaysRecordedText(t *testing.T) {
	// A retry with retryMessageId and empty content replays the recorded text; different content is refused.
}

func TestPeerSendReportsUncertainFirstAttempt(t *testing.T) {
	// First attempt's answer lost, retry refused: the tool result reports the refusal and that the first attempt may have delivered.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestProjectMessageRetry' && go test ./agent/ -run TestPeerSendReportsUncertainFirstAttempt`
Expected: FAIL.

- [ ] **Step 3: Implement and run**

A known ID with empty content replays the recorded envelope. An unknown ID with content is a first attempt with `KnownRecord` false. An unknown ID with empty content is refused before any receiver is listed: there is no text to send and no envelope to replay, and the refusal says the first attempt's outcome remains unresolved and that a fresh attempt needs the original text.

Run: `go test ./cmd/evener-hub/ -run 'TestProjectMessage' && go test ./agent/ -run 'TestPeerSend'`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add cmd/evener-hub/session_project_message.go agent/session_tools_peer_send.go cmd/evener-hub/session_project_message_test.go agent/session_tools_peer_send_test.go
git commit -m "feat(hub,agent): retry a project send from its records"
```

### Task 13: The tool surface

**Files:**
- Modify: `agent/internal/tool/definitions.go` (`to` accepts `"project"` in both `delegate_send` forms, `DefPeerSend` and `WithPeerRecipient`, and `peerRefDescription`; `retryMessageId` string property on both)
- Modify: `agent/session_tools_peer_send.go` (`"project"` sets `ToProject`; `retryMessageId` sets the request's `ClientMutationID`)
- Modify: `agent/session_tools_delegate.go` (`addressesPeer` accepts `"project"` so the native `delegate_send` dispatch routes it to the peer path)
- Test: `agent/session_tools_peer_send_test.go`, `agent/session_tools_delegate_test.go`
- Regenerate: `make generate`

- [ ] **Step 1: Write the failing tests**

```go
func TestPeerSendProjectTargetSetsToProject(t *testing.T) {
	// delegate_send with to "project" sends a request with ToProject true and an empty Ref; with retryMessageId set
	// the request's ClientMutationID equals it and its content is empty.
}

func TestDelegateSendRoutesProjectToPeerPath(t *testing.T) {
	// In a session with native delegates, delegate_send with to "project" reaches the peer path, not delegate lookup.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./agent/ -run 'TestPeerSendProjectTarget|TestDelegateSendRoutesProject'`
Expected: FAIL.

- [ ] **Step 3: Implement, regenerate, run**

Run: `make generate && go test ./agent/ -run 'TestPeerSend|TestDelegateSend'`
Expected: PASS.

- [ ] **Step 4: Commit, lint, push, open the PR as a GitHub Draft**

```bash
git add agent/internal/tool/definitions.go agent/session_tools_peer_send.go agent/session_tools_delegate.go agent/session_tools_peer_send_test.go agent/session_tools_delegate_test.go
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(agent): let delegate_send address a project and retry a message by ID"
```

`gh pr create --draft`. Record the tool-definition change and the live-model comparison evidence in the PR body, and stop at the queue edge for Jesse's approval before marking it Ready.

---

## PR 4: Sender name and Manager replies

Branch: `repo-identity-name`. Base: `origin/main` after PR 3 merges.

### Task 14: The sending hub's name on the message and the sender row

**Files:**
- Modify: `appwire/session_message.go` (`SessionMessageSender.Hub string`; `SessionMessageDeliverParams.FromHub string`)
- Modify: `cmd/evener-hub/session_peer_hubs.go` (`answerHub` fills `Hub` from `SessionToolsPeerName`)
- Modify: `cmd/evener-hub/session_messages.go` (`deliverMessage` passes `FromHub`)
- Modify: `agent/session_peer_message.go` and the daemon's `handleAppSessionMessage` in `server/appwire_session_tools.go` (`PeerMessage.FromHub`; `from_hub` attribute)
- Modify: `appwire/types_session.go` (`ServerInfo.HubID`) and the appserver initialize handler
- Modify: `appwire-client/typescript/steeringNotifications.ts` and `ios/.../SteeringNotifications.swift` (parse `from_hub`)
- Modify: the web `navigablePeerSessionRef` resolution and the phone `InlineAgent` row (the link rule, where each client resolves the link)
- Test: `agent/session_peer_message_test.go`, `appwire-client/typescript/steeringNotifications.test.ts` (decoding `from_hub`), `cmd/evener-hub/frontend/src/panes/session/transcript/messages/NotificationCard.test.tsx` (the link rule beside the suite's existing peer-link cases)
- Regenerate: `make generate`
- Docs: `docs/appwire-protocol.md`, `docs/product/session-input.md`

- [ ] **Step 1: Write the failing tests**

```go
func TestPeerMessageFrameNamesFromHub(t *testing.T) {
	// A message delivered with FromName "x" and FromHub "magic-kingdom" produces a frame with from_hub="magic-kingdom"
	// through the daemon handler; the attribute is absent when FromHub is empty.
}
```

In `steeringNotifications.test.ts`:

```ts
test("a session notification decodes from_hub when present and leaves it absent otherwise", () => {
  // A frame with from="hub-abc:x" from_hub="magic-kingdom" decodes fromHub "magic-kingdom"; the same frame without
  // from_hub decodes no value.
});
```

In `NotificationCard.test.tsx`:

```ts
test("a controller sender in a remote transcript links to the controller's local session and an unknown hub shows as text", () => {
  // Viewing on the controller (sessionRef "sfo:me") a session notification from "hub-abc:x" with from_hub
  // "magic-kingdom": when the serving hub's own ID is "hub-abc", the From session link's resolved target is "local:x";
  // when "hub-abc" is neither local, the serving hub's ID nor a known host, the row shows the sender's name and
  // "magic-kingdom" as text and renders no link.
});
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./agent/ -run TestPeerMessageFrameNamesFromHub`
Run, from `cmd/evener-hub/frontend`: `npx vitest run src/panes/session/transcript/messages/NotificationCard.test.tsx appwire-client/typescript/steeringNotifications.test.ts`
Expected: FAIL.

- [ ] **Step 3: Implement through both producers and regenerate**

`answerHub` sets `Hub` from the name the receiving hub has for the sender's hub: on a host, the controller's name stored from identify (Task 5); on the controller, the configured host name for the connection's peer hub ID. `deliverMessage` passes it; the daemon handler copies it into `PeerMessage`; `ServerInfo.HubID` comes from the hub's existing ID; both client parsers read `from_hub`, and each client applies the link rule where it resolves the link, so a controller sender opens the controller-local session from a remote transcript. The stored frame is never rewritten. Run `make generate`.

- [ ] **Step 4: Run the tests and the frontend gates**

Run: `go test ./agent/ -run 'TestPeerMessage' && make test-web`
Expected: PASS.

- [ ] **Step 5: Commit, staging the regenerated outputs**

```bash
git add appwire/session_message.go cmd/evener-hub/session_peer_hubs.go cmd/evener-hub/session_messages.go agent/session_peer_message.go server/appwire_session_tools.go appwire/types_session.go appwire-client/typescript/steeringNotifications.ts appwire-client/typescript/steeringNotifications.test.ts cmd/evener-hub/frontend/src/panes/session/transcript/messages/NotificationCard.test.tsx ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/SteeringNotifications.swift docs/appwire-protocol.md docs/product/session-input.md
git add -u cmd/evener-hub/frontend/src ios/Packages/EvenerUI 2>/dev/null
git add -u appwire-client ios internal 2>/dev/null
git commit -m "feat(agent,clients): name the sending hub on a cross-hub session message"
```

### Task 15: Manager replies through the session message path

**Files:**
- Modify: `agent/session_tools_peers.go` (`peerMessagingEnabled` admits a top-level Manager when peer messaging is on)
- Modify: `agent/session_tool_registry.go` and `agent/session_tools_delegate.go` (a top-level Manager's native `delegate_send` registration gains peer recipients through `WithPeerRecipient`; the standalone peer form is registered only where no native delegate tool exists)
- Modify: `agent/session_tools_hub.go` (`composeHubSendTool`: a plain reply whose `to` is a peer ref goes to `sendToPeer`; explicit Manager input keeps its route; a child send still reaches the native delegate tool)
- Test: `agent/session_tools_peers_test.go`, `agent/session_tools_peer_send_test.go`
- Docs: `docs/product/session-input.md`

- [ ] **Step 1: Write the failing tests**

```go
func TestTopLevelManagerHasPeerSendWhenPeerMessagingOn(t *testing.T) {
	// A top-level Manager session with peer messaging on, after its Manager hub binding composes the tool, can reply
	// to a peer ref through the registered delegate_send without an input_mode, can still message its own child, and
	// an explicit Manager input keeps its route; a subagent has none of these.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./agent/ -run TestTopLevelManagerHasPeerSendWhenPeerMessagingOn`
Expected: FAIL.

- [ ] **Step 3: Implement, run, update the doc, commit**

Run: `go test ./agent/ -run 'TestTopLevelManager|TestPeerSend'`
Expected: PASS.

```bash
git add agent/session_tools_peers.go agent/session_tool_registry.go agent/session_tools_hub.go agent/session_tools_delegate.go agent/session_tools_peers_test.go agent/session_tools_peer_send_test.go docs/product/session-input.md
git commit -m "feat(agent): let a top-level Manager reply through the session message path"
```

- [ ] **Step 4: Run `make lint-changed`, push, open the PR.** It changes which sessions receive a tool: open it as a GitHub Draft and stop at the queue edge for Jesse's approval before marking it Ready.

---

## Self-review notes

- Spec coverage: identity and resolver (Tasks 1 to 4), seeing (5 to 7), the project message, its limits and retries (8 to 13), the sender name, rows and Manager replies (14, 15). Cross-hub transport itself is on `main` and is reused, not rebuilt.
- Each PR is independently testable. PRs 3 and 4 touch the agent's tool surface and open as Drafts under Hard Gate 1.
- Estimates remain the spec's: about 1,450 production lines across the four PRs.
