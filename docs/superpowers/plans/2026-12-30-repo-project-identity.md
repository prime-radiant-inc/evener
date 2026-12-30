# Repository Project Identity Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give a git repository one project identity across hosts and hubs so that showing a project and messaging a project's sessions reach the same sessions everywhere.

**Architecture:** Directory identity stays. A hub resolves a normalized git origin to the projects that share it on every source it can read: its own per-source tree rows, and each connected host's own project roster over the bridge. Peer rows, rail coalescing and a project-wide `delegate_send` read that resolution. Session messages cross hubs forward through the existing bridge input method and back through a reverse request on the same bridge, with one record per delivery at every hub.

**Tech Stack:** Go (hub, daemon, `identifier`, `internal/appserver`, `appwire`), TypeScript (`appwire-client`), Swift (generated wire types), scripted-provider tests.

**Spec:** [docs/superpowers/specs/2026-12-30-repo-project-identity-design.md](../specs/2026-12-30-repo-project-identity-design.md)

## Global Constraints

- A project is its git repository when git names one and otherwise that directory on that host. No third kind. Per-directory identities and storage keys do not change.
- A project message reaches running sessions only and never resumes a session. A direct message resumes an exited receiver as today.
- No cap on receivers, no per-hub limit and no exchange limit. The existing per-session rate window of 20 messages per 10 minutes stays; a project send counts once at the sender's hub and is not counted at a receiving hub.
- No origin is probed for on any host. The session's own record is the only source.
- Every peer message carries actor `peer` and the authority label; it never counts as Jesse speaking.
- Tests assert behaviour, never copy. Default tests are deterministic and use the scripted provider; no network, no credentials.
- Each PR runs `make lint-changed` before pushing and leaves `make lint`, `make vet`, `make test` to CI.
- The hub works with any older daemon; no compatibility layer for an older hub on the far side of a bridge.
- Generated clients (`appwire-client/typescript/types.gen.ts`, `ios/Packages/EvenerKit/Sources/AppWireTypes/Generated/*`) are regenerated with `make generate`, never edited by hand.

## Review Focus

1. A remote URL carrying a token in a query string on an scp-shaped remote, such as `git@host:owner/repo.git?token=x`: the repository value must not contain `token`. Pinned in Task 1.
2. Two hosts with the same directory path and different repositories: neither host's directory may lose or borrow a repository. Pinned in Task 2.
3. A receiver cleared between listing and delivery: the replacement session must receive nothing and the receipt must say why. Pinned in Task 12.
4. A hub restart between a send and its retry, with the only receiver since exited: the retry must not report a definite refusal in place of the first attempt. Pinned in Task 13.
5. A bridge drop after a host hub accepted a forward: the resend must answer from the record and deliver nothing twice. Pinned in Task 14.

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
}

func TestNormalizeRepositoryTreatsTrailingDotHostAsLoopback(t *testing.T) {
	// "ssh://localhost./srv/repo.git" and "git@127.0.0.1.:srv/repo.git" normalize to "".
}
```

Each case is table-driven with the spec's values: the query-string remote and its clean twin produce the same value; the opaque-scheme shape and the trailing-dot loopback hosts produce `""`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./identifier/ -run 'TestNormalizeRepository(DropsQueryAndFragment|RejectsOpaqueSchemeAuthority|TreatsTrailingDotHostAsLoopback)'`
Expected: FAIL, the query form keeps `?token=x`, the opaque form yields a value, the trailing-dot hosts yield a value.

- [ ] **Step 3: Implement the rules in `identifier/repository.go`**

In `normalizeRepositorySCP`, cut the raw string at the first `?` or `#` before the colon lookup. In `normalizeRepositoryURL`, return `""` when `parsed.Host == ""` or `parsed.Opaque != ""`. In `isLocalRepositoryHost`, strip one trailing `.` from the host before the comparisons.

- [ ] **Step 4: Run the identifier tests and the hub's thread-list metadata test**

Run: `go test ./identifier/ && go test ./cmd/evener-hub/ -run 'TestThreadList.*Origin'`
Expected: PASS. `cmd/evener-hub/app_threadlist_metadata_test.go` already asserts that a sanitized origin and its raw twin normalize alike; it must still pass.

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
- Produces: `TreeProject.Repository` is decided among sessions of one source only; a row merged across sources carries a `Repository` only when every merged group's `Repository` is equal.

- [ ] **Step 1: Write the failing tests**

In `tree_source_repository_test.go`:

```go
func TestGroupTopLevelKeepsRepositoryPerSource(t *testing.T) {
	// Same directory path on "local" with origin A and on "sfo" with origin B:
	// the two sessions are two projects, each with its own Repository, and neither is "".
}

func TestGroupTopLevelDoesNotLendRepositoryAcrossSources(t *testing.T) {
	// Same directory path, "local" with no origin and "sfo" with origin B:
	// the local project has Repository "" and the remote project has B.
}
```

In `navigation_projection_test.go`:

```go
func TestMergeProjectRepositoryRequiresAgreement(t *testing.T) {
	// Two groups merged by the same key with Repository X and Repository Y: the merged row has Repository "".
	// Two groups with X and X: the merged row has X.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/internal/hubcore/ -run 'TestGroupTopLevel(KeepsRepositoryPerSource|DoesNotLendRepositoryAcrossSources)' && go test ./cmd/evener-hub/ -run TestMergeProjectRepositoryRequiresAgreement`
Expected: FAIL; today the two sources share one accumulator.

- [ ] **Step 3: Partition the accumulator key by source**

In `groupTopLevel`, make the accumulator map key the pair (source, project key) and apply `repositoryConflict` within one accumulator. In `navigationMergeProjectContext`, set the merged `Repository` to the common value only when every group's `Repository` is equal and non-empty.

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
- Modify: `appwire/types_thread.go` (`GitInfo`)
- Modify: `cmd/evener-hub/app_threadread.go` (where `GitInfo` is built from a row)
- Modify: `cmd/evener-hub/web_api_tree.go` (where a remote row's `GitInfo` is copied into tree meta)
- Modify: `cmd/evener-hub/internal/hubcore/tree.go` (read the normalized value)
- Test: `cmd/evener-hub/app_threadlist_metadata_test.go`
- Test: `cmd/evener-hub/app_threadread_project_identity_test.go`
- Regenerate: `make generate`

**Interfaces:**
- Produces: `appwire.GitInfo.Repository string` with JSON key `repository`, set by the owning hub to `identifier.NormalizeRepository(meta.EnvInfo.GitOriginURL)`; empty when there is none.
- Produces: `schema.SessionMeta.EnvInfo.GitRepository string` beside `GitOriginURL`, which the controller copies from a remote row so the tree builder never normalizes another host's origin.

- [ ] **Step 1: Write the failing tests**

```go
func TestThreadRowCarriesOwnerNormalizedRepository(t *testing.T) {
	// A past row with origin "git@github.com:owner/evener.git" serves a thread row whose GitInfo.Repository
	// equals identifier.NormalizeRepository of that origin; a row with no origin serves "".
}

func TestShortHostRemoteKeepsRepositoryOnTheWire(t *testing.T) {
	// Origin "gitbox:repos/tool.git": GitInfo.OriginURL is "" (the sanitizer cannot link it) and GitInfo.Repository
	// is the normalized value, so a short-host tailnet remote keeps its identity for another hub.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestThreadRowCarriesOwnerNormalizedRepository|TestShortHostRemoteKeepsRepositoryOnTheWire'`
Expected: FAIL; the field does not exist.

- [ ] **Step 3: Add the field and populate it**

Add `Repository` to `appwire.GitInfo` and `GitRepository` to `schema.EnvInfo`; set both wherever `GitInfo.OriginURL` is set from a row; in the tree builder, read `EnvInfo.GitRepository` when it is non-empty and otherwise normalize `EnvInfo.GitOriginURL` for the hub's own sessions. Run `make generate`.

- [ ] **Step 4: Run the hub read, list and tree tests**

Run: `go test ./cmd/evener-hub/ -run 'TestThreadList|TestThreadRead|TestTree|TestNavigation'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/types_thread.go cmd/evener-hub/app_threadread.go cmd/evener-hub/web_api_tree.go cmd/evener-hub/internal/hubcore/tree.go cmd/evener-hub/app_threadlist_metadata_test.go cmd/evener-hub/app_threadread_project_identity_test.go
git commit -m "feat(hub,appwire): carry the owning hub's normalized repository on thread rows"
```

### Task 4: The resolver index and the rail through it

**Files:**
- Create: `cmd/evener-hub/internal/hubcore/repository_index.go`
- Test: `cmd/evener-hub/internal/hubcore/repository_index_test.go`
- Modify: `cmd/evener-hub/navigation_projection.go` (`navigationCoalesceRepositoryProjectsContext`)
- Modify: `hubapi/navigation.go` (`NavigationProjectSummary.Repository`)
- Modify: `cmd/evener-hub/navigation_projection.go` (`projectSummary`)
- Test: `cmd/evener-hub/navigation_project_repository_test.go`
- Docs: `docs/product/subsystems.md` (navigation row)

**Interfaces:**
- Produces:
  - `type RepositoryMember struct { Source, Key, WorkingDir string }`
  - `type RepositoryIndex map[string][]RepositoryMember`
  - `func BuildRepositoryIndex(projects []TreeProject) RepositoryIndex` keyed by `TreeProject.Repository`, local (`Source == ""`) first, then by source, key and directory.
  - `hubapi.NavigationProjectSummary.Repository string` with JSON key `repository`.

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
	// The same membership as before per the existing coalescing tests, produced through BuildRepositoryIndex.
}

func TestProjectSummaryCarriesRepository(t *testing.T) {
	// A coalesced row's summary has repository == the normalized value; a row whose project has none omits it.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/internal/hubcore/ -run TestBuildRepositoryIndex && go test ./cmd/evener-hub/ -run 'TestCoalescingGroupsThroughRepositoryIndex|TestProjectSummaryCarriesRepository'`
Expected: FAIL; the index and the field do not exist.

- [ ] **Step 3: Implement the index and route coalescing through it**

`BuildRepositoryIndex` walks `projects` once and collects members as `navigationCollectProjectMembers` does. `navigationCoalesceRepositoryProjectsContext` takes its groups from the index built once per catalog. `projectSummary` sets `Repository` from `TreeProject.Repository` when non-empty.

- [ ] **Step 4: Run the navigation tests**

Run: `go test ./cmd/evener-hub/internal/hubcore/ && go test ./cmd/evener-hub/ -run 'TestNavigation|TestCoalesc|TestProjectSummary'`
Expected: PASS.

- [ ] **Step 5: Update the subsystem map row**

In `docs/product/subsystems.md`, the navigation row gains one sentence: a directory's repository is decided among its own host's sessions; rows merged across hosts carry a repository only when every member agrees; the summary carries `repository`.

- [ ] **Step 6: Commit**

```bash
git add cmd/evener-hub/internal/hubcore/repository_index.go cmd/evener-hub/internal/hubcore/repository_index_test.go cmd/evener-hub/navigation_projection.go hubapi/navigation.go cmd/evener-hub/navigation_project_repository_test.go docs/product/subsystems.md
git commit -m "feat(hub): resolve a repository to its members through one index"
```

- [ ] **Step 7: Run `make lint-changed`, push, open the PR Ready for Review**

---

## PR 2: See across hubs

Branch: `repo-identity-see`. Base: `origin/main` after PR 1 merges.

### Task 5: Hub IDs and names from identify, one source per hub

**Files:**
- Modify: `appwire/session_tools.go` (`SessionToolsPeerParams.HubName string`)
- Modify: `internal/appserver/session_tools_connection.go` (store the name beside `peerHubID`)
- Modify: `cmd/evener-hub/internal/sshconn/ensure.go` (keep the identify answer)
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_source.go` (`HubID() string`)
- Modify: `cmd/evener-hub/internal/appsource/registry.go` (`SourceByHubID(id string) (Source, bool)`; a second configured name whose identify returns a known hub ID attaches to the existing source)
- Test: `cmd/evener-hub/internal/appsource/registry_hub_id_test.go`
- Test: `internal/appserver/session_tools_connection_test.go`

**Interfaces:**
- Produces: `func (s *RemoteHubSource) HubID() string`; `func (r *Registry) SourceByHubID(hubID string) (Source, bool)`.
- Produces: `appserver.ConnectionByName(hubID)` in Task 6 reads the name stored here.

- [ ] **Step 1: Write the failing tests**

```go
func TestSourceByHubIDAttachesSecondNameToOneSource(t *testing.T) {
	// Two configured names whose identify answers both return hub ID H: SourceByHubID(H) answers one source and
	// the registry lists each session once under it.
}

func TestIdentifyStoresDialerHubName(t *testing.T) {
	// After IdentifySessionToolsPeer with HubName "magic-kingdom", SessionToolsPeerName(ctx) returns it.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/internal/appsource/ -run TestSourceByHubID && go test ./internal/appserver/ -run TestIdentifyStoresDialerHubName`
Expected: FAIL.

- [ ] **Step 3: Implement**

`ensure.go` keeps `SessionToolsPeerResponse.HubID` and sets it on the source; the registry indexes sources by hub ID and attaches a second name to the source with that ID. `SessionToolsPeerName(ctx)` reads the stored name.

- [ ] **Step 4: Run the appsource, sshconn and appserver tests**

Run: `go test ./cmd/evener-hub/internal/appsource/ ./cmd/evener-hub/internal/sshconn/ ./internal/appserver/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/session_tools.go internal/appserver/session_tools_connection.go cmd/evener-hub/internal/sshconn/ensure.go cmd/evener-hub/internal/appsource/remote_hub_source.go cmd/evener-hub/internal/appsource/registry.go cmd/evener-hub/internal/appsource/registry_hub_id_test.go internal/appserver/session_tools_connection_test.go
git commit -m "feat(hub): keep each peer hub's identity from identify"
```

### Task 6: Identified connections indexed by hub ID

**Files:**
- Modify: `internal/appserver/server.go` (`registerConnection`, `unregisterConnectionLocked`)
- Modify: `internal/appserver/connection.go`
- Test: `internal/appserver/server_hub_connections_test.go`

**Interfaces:**
- Produces: `func (s *Server) ConnectionsByHubID(hubID string) []*Connection` returning every live connection identified as that hub.

- [ ] **Step 1: Write the failing test**

```go
func TestConnectionsByHubIDKeepsEveryLiveConnection(t *testing.T) {
	// Two connections identified as hub H: both are returned. Closing one leaves the other.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./internal/appserver/ -run TestConnectionsByHubIDKeepsEveryLiveConnection`
Expected: FAIL.

- [ ] **Step 3: Index connections by `peerHubID`**

Maintain the index inside `registerConnection` and `unregisterConnectionLocked`; no second registry.

- [ ] **Step 4: Run the appserver tests**

Run: `go test ./internal/appserver/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/appserver/server.go internal/appserver/connection.go internal/appserver/server_hub_connections_test.go
git commit -m "feat(appserver): find a peer hub's live connections by hub ID"
```

### Task 7: The host's project roster read

**Files:**
- Modify: `appwire/session_peers.go` (`SessionPeer.Repository`, `SessionPeer.ProjectKey`, `SessionPeer.InstanceID`; `ProjectRosterParams{Cursor string; Facts ProjectRosterFacts}`; `ProjectRosterResponse{Projects []ProjectRosterProject; Sessions []SessionPeer; NextCursor string}`; `ProjectRosterProject` as `hubapi.NavigationProjectMember` plus `Repository`)
- Modify: `appwire/types_protocol.go` (`MethodHubProjects = "evener/hub/projects"`)
- Create: `cmd/evener-hub/project_roster.go`
- Modify: `cmd/evener-hub/session_tools.go` (bridge handler registration)
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_source.go` (`ProjectRoster(ctx, params) (appwire.ProjectRosterResponse, error)`)
- Test: `cmd/evener-hub/project_roster_test.go`
- Regenerate: `make generate`

**Interfaces:**
- Produces: `func (o *sessionOperations) projectRoster(ctx context.Context, params appwire.ProjectRosterParams) (appwire.ProjectRosterResponse, error)` answered from the roster and `BuildRepositoryIndex`.
- Produces: `type ProjectRosterFacts string` with the constant `ProjectRosterFactsSend = "send"`; any other value returns every field.
- Produces: `func (s *RemoteHubSource) ProjectRoster(ctx context.Context, p appwire.ProjectRosterParams) (appwire.ProjectRosterResponse, error)`; it never dials (`clientIfAttached`).

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectRosterReportsProjectsAndRunningSessions(t *testing.T) {
	// Two projects on the local roster, one with repository R: the response lists both project rows with
	// their repository, and one session row per running top-level session with projectKey, instanceId and repository.
}

func TestProjectRosterFactsSendSkipsDisplayWork(t *testing.T) {
	// With Facts == "send", no git command runs and no whiteboard is read; with Facts == "" every row field is set.
}

func TestProjectRosterRefusesNonBridgeCaller(t *testing.T) {
	// A request without the bridge origin is refused.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestProjectRoster'`
Expected: FAIL.

- [ ] **Step 3: Implement the handler and the source method**

`projectRoster` builds rows with `peerFromEntry` for sessions and the index for projects; the `send` facts selector skips `peerBranch` and `AgentNote`. Register it beside `registerSessionToolsPeer`, requiring the bridge origin. `RemoteHubSource.ProjectRoster` sends it on the attached client.

- [ ] **Step 4: Run the hub and appsource tests and regenerate**

Run: `make generate && go test ./cmd/evener-hub/ -run 'TestProjectRoster|TestSessionTools' && go test ./cmd/evener-hub/internal/appsource/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/session_peers.go appwire/types_protocol.go cmd/evener-hub/project_roster.go cmd/evener-hub/project_roster_test.go cmd/evener-hub/session_tools.go cmd/evener-hub/internal/appsource/remote_hub_source.go
git commit -m "feat(hub,appwire): let a hub report its projects and running sessions to a peer hub"
```

### Task 8: `peers` across hosts, with the caller's scope

**Files:**
- Modify: `cmd/evener-hub/session_peers.go`
- Modify: `appwire/session_peers.go` (`SessionPeersResponse.Scope *SessionScope`, `NotReached []SourceNotReached`)
- Modify: `appwire/session_tools.go` (`SessionScope{Repository string; Directory, Host string}`)
- Test: `cmd/evener-hub/session_peers_test.go`
- Docs: `docs/product/session-input.md`, `docs/product/subsystems.md` (session input row)

**Interfaces:**
- Consumes: `RemoteHubSource.ProjectRoster` (Task 7), `BuildRepositoryIndex` (Task 4).
- Produces: `type SessionScope struct { Repository string `json:"repository,omitempty"`; Directory, Host string }` shared with the project receipt in Task 9; `type SourceNotReached struct { Source, Reason string }`.

- [ ] **Step 1: Write the failing tests**

```go
func TestPeersIncludesConnectedHostsAndReportsUnreachable(t *testing.T) {
	// A local session and a host session appear; a host whose source is not attached is named in notReached
	// and contributes no rows.
}

func TestPeersCarriesCallerScopeAndRepositoryFields(t *testing.T) {
	// scope.repository equals the caller's directory project repository; a row carries repository, projectKey and instanceId.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestPeers(IncludesConnectedHostsAndReportsUnreachable|CarriesCallerScopeAndRepositoryFields)'`
Expected: FAIL.

- [ ] **Step 3: Implement**

`peers` lists local rows, then reads each attached host's roster with the same cursor, merges rows in discovery order, and reports each unattached host. The response's `Scope` comes from the index for the caller's directory project.

- [ ] **Step 4: Run the peers tests and update the docs**

Run: `go test ./cmd/evener-hub/ -run 'TestPeers'`
Expected: PASS. `docs/product/session-input.md` gains the `scope`, `repository` and unreachable-host behaviour in present tense.

- [ ] **Step 5: Commit**

```bash
git add appwire/session_peers.go appwire/session_tools.go cmd/evener-hub/session_peers.go cmd/evener-hub/session_peers_test.go docs/product/session-input.md docs/product/subsystems.md
git commit -m "feat(hub): list peers from connected hosts with the caller's project scope"
```

- [ ] **Step 6: Run `make lint-changed`, push, open the PR Ready for Review**

---

## PR 3: Message a project

Branch: `repo-identity-message`. Base: `origin/main` after PR 2 merges.

### Task 9: Wire and tool surface

**Files:**
- Modify: `appwire/session_message.go` (`SessionMessageRequest.ToProject bool`; `SessionMessageResponse.Project *SessionProjectReceipt`; `SessionProjectReceipt{MessageID string; Scope SessionScope; Counts SessionProjectCounts; Delivered []SessionProjectDelivered; NotDelivered []SessionProjectNotDelivered; Unknown []string; NotReached []SourceNotReached}`)
- Modify: `appwire/session_tools.go` (`SessionOperationRequest.Validate`: `toProject` requires an empty `ref`)
- Modify: `agent/internal/tool/definitions.go` (`to` accepts `"project"`; `retryMessageId` string property)
- Modify: `agent/session_tools_peer_send.go` (`"project"` sets `ToProject`; `retryMessageId` sets the request's `ClientMutationID`)
- Test: `appwire/session_message_test.go`, `agent/session_tools_peer_send_test.go`
- Regenerate: `make generate`

**Interfaces:**
- Produces: the receipt types above; `SessionProjectDelivered{Ref, Delivery string}`, `SessionProjectNotDelivered{Ref, Reason string}`, `SessionProjectCounts{Delivered, NotDelivered, Unknown, NotReached int}`.

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionOperationValidateRefusesProjectWithRef(t *testing.T) {
	// A message request with ToProject true and a non-empty Ref fails Validate; with an empty Ref it passes.
}

func TestPeerSendProjectTargetSetsToProject(t *testing.T) {
	// delegate_send with to "project" sends a request with ToProject true and an empty Ref; with retryMessageId set
	// the request's ClientMutationID equals it and its content is empty.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./appwire/ -run TestSessionOperationValidate && go test ./agent/ -run TestPeerSendProjectTargetSetsToProject`
Expected: FAIL.

- [ ] **Step 3: Implement the wire, validation and tool argument plumbing**

Run `make generate` after the `appwire` change.

- [ ] **Step 4: Run the appwire and agent tool tests**

Run: `go test ./appwire/ ./agent/ -run 'TestSessionOperation|TestPeerSend'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/session_message.go appwire/session_tools.go agent/internal/tool/definitions.go agent/session_tools_peer_send.go appwire/session_message_test.go agent/session_tools_peer_send_test.go
git commit -m "feat(appwire,agent): add the project message request and receipt shapes"
```

### Task 10: Delivery IDs

**Files:**
- Create: `identifier/delivery.go`
- Test: `identifier/delivery_test.go`
- Modify: `cmd/evener-hub/session_messages.go` (per-delivery `ClientMutationID` is the derived ID)

**Interfaces:**
- Produces: `func DeriveDeliveryID(messageID, receiverRef, hubID string) (ClientMutationID, error)` in the client mutation ID format, a hash of the three inputs joined with `\x00`.

- [ ] **Step 1: Write the failing test**

```go
func TestDeriveDeliveryIDIsStableAndDistinct(t *testing.T) {
	// Same inputs give the same ID; changing any one of the three gives a different ID; every ID passes the
	// client mutation ID validator.
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./identifier/ -run TestDeriveDeliveryID`
Expected: FAIL.

- [ ] **Step 3: Implement, then run the identifier tests**

Run: `go test ./identifier/`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add identifier/delivery.go identifier/delivery_test.go
git commit -m "feat(identifier): derive a delivery ID per receiver from a message ID"
```

### Task 11: Records, the known-ID gate, and counting once

**Files:**
- Modify: `cmd/evener-hub/session_messages.go` (`sentSessionMessage` gains `Deliveries []deliveryRecord`; `deliveryRecord{ID, Sender, Instance string; Outcome deliveryOutcome}`; `deliveryOutcome{Kind string /* accepted, refused, unknown */; Delivery, Reason string}`)
- Modify: `cmd/evener-hub/session_messages.go` (`maxLineageSessionMessages` check removed)
- Test: `cmd/evener-hub/session_messages_test.go`

**Interfaces:**
- Produces: `func (r *sessionMessageRates) lookup(deliveryID string) (deliveryRecord, bool)`; `func (r *sessionMessageRates) record(rec deliveryRecord)`; the `admit` `known` result is the known-ID gate.

- [ ] **Step 1: Write the failing tests**

```go
func TestSessionMessageKnownDeliveryAnswersFromRecordBeforeAdmission(t *testing.T) {
	// Deliver once to a running receiver, archive it, deliver again with the same ID: the second answer equals the
	// first and nothing is delivered again.
}

func TestSessionMessageUnknownOutcomeIsNotDowngraded(t *testing.T) {
	// A delivery recorded unknown, then retried while the receiver is archived: the outcome stays unknown.
}

func TestSessionMessageNoExchangeLimit(t *testing.T) {
	// Two sessions exchange twelve messages without a user turn; the twelfth is delivered.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestSessionMessage(KnownDeliveryAnswersFromRecordBeforeAdmission|UnknownOutcomeIsNotDowngraded|NoExchangeLimit)'`
Expected: FAIL.

- [ ] **Step 3: Implement**

Extend the in-memory record; consult it before `admitSessionMessage`; delete the lineage cap check and its constant.

- [ ] **Step 4: Run the session message tests**

Run: `go test ./cmd/evener-hub/ -run 'TestSessionMessage'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/session_messages.go cmd/evener-hub/session_messages_test.go
git commit -m "feat(hub): record each session message delivery and drop the exchange cap"
```

### Task 12: The fan-out

**Files:**
- Create: `cmd/evener-hub/session_project_message.go`
- Modify: `cmd/evener-hub/session_tools.go` (dispatch `Message.ToProject`)
- Test: `cmd/evener-hub/session_project_message_test.go`
- Docs: `docs/product/session-input.md`, `docs/product/subsystems.md`

**Interfaces:**
- Consumes: `BuildRepositoryIndex`, `sessionMessageRates`, `DeriveDeliveryID`, `RemoteHubSource.ProjectRoster`, `withDeletionTargetOwnership`.
- Produces: `func (o *sessionOperations) messageProject(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error)`.

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectMessageReachesRunningSessionsOfEveryClone(t *testing.T) {
	// Two clones of one repository on the local host, each with a running session, and one exited session:
	// both running sessions receive the message once; the exited session is not resumed; the caller is not a receiver.
}

func TestProjectMessagePinsTheListedInstance(t *testing.T) {
	// A receiver cleared between listing and delivery: the receipt lists it as not delivered, and the replacement
	// session's transcript holds no message.
}

func TestProjectMessageReportsUnreachableHostAndScope(t *testing.T) {
	// A host source that is not attached: the receipt's notReached names it, counts are exact, and scope names the repository.
	// With the caller alone and that host unreachable, the send is accepted; with every source answered and no receiver, it is refused.
}

func TestProjectMessageFallsBackToDirectory(t *testing.T) {
	// A caller in a directory with no remote: scope carries directory and host, and the sessions beside it receive the message.
}

func TestProjectDeliveryHoldsDeletionFence(t *testing.T) {
	// A receiver whose deletion starts at delivery is not reported as delivered.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestProject(Message|Delivery)'`
Expected: FAIL.

- [ ] **Step 3: Implement**

Resolve the caller's scope from the index (remote members through the roster read, each host read in parallel); list receivers with their instance IDs; derive delivery IDs; deliver each through `withDeletionTargetOwnership` with `DeliverSessionMessage`, in parallel, recording each outcome; build the receipt with counts first. Until PR 4 lands, a remote member is reported as not reached with the reason that forwarding is not available.

- [ ] **Step 4: Run the hub message tests and update the docs**

Run: `go test ./cmd/evener-hub/ -run 'TestProject|TestSessionMessage'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/session_project_message.go cmd/evener-hub/session_project_message_test.go cmd/evener-hub/session_tools.go docs/product/session-input.md docs/product/subsystems.md
git commit -m "feat(hub): send one message to a project's running sessions"
```

### Task 13: Retries that keep the first attempt's uncertainty

**Files:**
- Modify: `cmd/evener-hub/session_project_message.go` (retry path: known message ID answers from records; unknown ID is a first attempt; receipt reports whether a record was found)
- Modify: `appwire/session_message.go` (`SessionProjectReceipt.KnownRecord bool`)
- Modify: `agent/session_tools_peer_send.go` and `agent/session_tools_peer_send_test.go` (report both outcomes)
- Test: `cmd/evener-hub/session_project_message_test.go`, `agent/session_tools_peer_send_test.go`

**Interfaces:**
- Consumes: `sentSessionMessage.Deliveries`, `retryMessageId` (Task 9).

- [ ] **Step 1: Write the failing tests**

```go
func TestProjectMessageRetryAnswersFromRecords(t *testing.T) {
	// After a lost first answer: a receiver that exited since is still reported delivered; an unknown receiver is
	// delivered again once; no accepting receiver sees the message twice.
}

func TestProjectMessageRetryAfterRestartIsFirstAttempt(t *testing.T) {
	// With no record: the send lists the sessions running now, repeats nothing to a receiver that accepted,
	// reaches a session that started since, and the receipt reports KnownRecord false.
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

- [ ] **Step 3: Implement**

In `messageProject`, a known message ID with records answers from them; an unknown ID runs the first-attempt path and sets `KnownRecord` accordingly. The agent's `sendToPeer` keeps the first attempt's error alongside the retry's result.

- [ ] **Step 4: Run the tests and regenerate**

Run: `make generate && go test ./cmd/evener-hub/ -run 'TestProjectMessage' && go test ./agent/ -run 'TestPeerSend'`
Expected: PASS.

- [ ] **Step 5: Commit, lint, push, open the PR Ready for Review**

```bash
git add cmd/evener-hub/session_project_message.go appwire/session_message.go agent/session_tools_peer_send.go cmd/evener-hub/session_project_message_test.go agent/session_tools_peer_send_test.go
git commit -m "feat(hub,agent): retry a project send from its records"
```

---

## PR 4: Forward across hubs

Branch: `repo-identity-forward`. Base: `origin/main` after PR 3 merges.

### Task 14: One admission procedure and the forward path

**Files:**
- Create: `cmd/evener-hub/session_bridge_message.go`
- Modify: `cmd/evener-hub/session_tools.go` (`registerRemoteInput` admits the session message inner method through the procedure; its caller-ref check moves into the procedure)
- Modify: `cmd/evener-hub/session_messages.go` (direct sends to host refs; the local-source and local-top-level refusals apply only to local refs)
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_source.go` (forward by inner method; resend a lost forward once with the same delivery ID)
- Test: `cmd/evener-hub/session_bridge_message_test.go`, `cmd/evener-hub/session_tools_hub_control_test.go`

**Interfaces:**
- Produces: `func (o *sessionOperations) admitBridgeSessionMessage(ctx context.Context, peerHubID, peerHubName string, params appwire.SessionMessageDeliverParams) (appwire.SessionMessageResponse, error)` implementing the six steps in the spec's "Admitting a bridge message".
- Produces: `appwire.SessionMessageDeliverParams.FromHub string`.

- [ ] **Step 1: Write the failing tests**

```go
func TestBridgeMessageTargetsTheReceivingHubOnly(t *testing.T) {
	// A bridge message whose ref names another hub, or is empty, is refused.
}

func TestForwardDirectMessageReachesHostSession(t *testing.T) {
	// A controller session's direct message reaches a host session; the host session sees from
	// "<controller hub ID>:<session>"; an exited host receiver is resumed.
}

func TestForwardResendAnswersFromRecord(t *testing.T) {
	// The host hub accepts a forward and its answer is lost; the resend with the same delivery ID is answered from
	// the record and the host session's transcript holds one message.
}

func TestForwardRefusesHubPartOnSender(t *testing.T) {
	// A forward whose caller ref carries a hub part is refused.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'Test(BridgeMessage|Forward)'`
Expected: FAIL.

- [ ] **Step 3: Implement the procedure and the forward**

Extract the caller-ref check from `registerRemoteInput`; add the inner method `MethodEvenerSessionMessage` to its switch with actor `peer`; lift the local-only refusals for a non-local source; the source's forward sends once more with the same delivery ID when the first answer is lost and the bridge is still attached.

- [ ] **Step 4: Run the bridge tests**

Run: `go test ./cmd/evener-hub/ -run 'TestBridgeMessage|TestForward|TestSessionTools' && go test ./cmd/evener-hub/internal/appsource/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/session_bridge_message.go cmd/evener-hub/session_bridge_message_test.go cmd/evener-hub/session_tools.go cmd/evener-hub/session_messages.go cmd/evener-hub/internal/appsource/remote_hub_source.go
git commit -m "feat(hub): carry session messages to connected hosts through one admission procedure"
```

### Task 15: The sending hub's name in the notification and the sender row

**Files:**
- Modify: `appwire/session_message.go` (`SessionMessageDeliverParams.FromHub`)
- Modify: `agent/session_peer_message.go` (`PeerMessage.FromHub`; `peerMessageFrame` emits `from_hub`)
- Modify: `appwire/types_session.go` (`ServerInfo.HubID string`)
- Modify: `appwire-client/typescript/steeringNotifications.ts` and `ios/.../SteeringNotifications.swift` (parse `from_hub`; link a `from` only when its source is `local`, the serving hub's hub ID, or a known host name)
- Test: `agent/session_peer_message_test.go`, `appwire-client/typescript/steeringNotifications.test.ts`
- Regenerate: `make generate`
- Docs: `docs/appwire-protocol.md`, `docs/product/session-input.md`

**Interfaces:**
- Produces: the `<session-notification>` attribute `from_hub`; `ServerInfo.HubID` so a client recognizes its own hub's ID in a stored `from`.

- [ ] **Step 1: Write the failing tests**

```go
func TestPeerMessageFrameNamesFromHub(t *testing.T) {
	// With FromHub "magic-kingdom" the frame carries from_hub="magic-kingdom"; without it the attribute is absent.
}
```

```ts
it("links a sender whose ref is local or a known host and shows another as text", () => {
  // from "local:x" links; from "sfo:x" links when sfo is a known source; from "hub-abc:x" with from_hub
  // "magic-kingdom" renders text naming the hub and no link; the same ref links when it equals the serving hub's ID.
});
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./agent/ -run TestPeerMessageFrameNamesFromHub && cd cmd/evener-hub/frontend && npx vitest run ../../appwire-client/typescript/steeringNotifications.test.ts`
Expected: FAIL.

- [ ] **Step 3: Implement and regenerate**

Run `make generate`; update both client parsers and the row's link rule; the stored frame is never rewritten.

- [ ] **Step 4: Run the tests and the frontend gates**

Run: `go test ./agent/ -run 'TestPeerMessage' && make test-web`
Expected: PASS.

- [ ] **Step 5: Commit, lint, push, open the PR Ready for Review**

```bash
git add appwire/session_message.go agent/session_peer_message.go appwire/types_session.go appwire-client/typescript/steeringNotifications.ts appwire-client/typescript/steeringNotifications.test.ts ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/SteeringNotifications.swift docs/appwire-protocol.md docs/product/session-input.md
git commit -m "feat(agent,clients): name the sending hub on a cross-hub session message"
```

---

## PR 5: Reverse across hubs

Branch: `repo-identity-reverse`. Base: `origin/main` after PR 4 merges.

### Task 16: Reverse requests on an identified peer connection

**Files:**
- Modify: `appwire/types_protocol.go` (`MethodHubSessionMessage = "evener/hub/session/message"`)
- Modify: `internal/appserver/session_tools_connection.go` (generalize the pending map, response routing and close cancellation to an identified peer connection; the dialer's identify installs it)
- Modify: `cmd/evener-hub/internal/sshconn/ensure.go` (answer the reverse method)
- Test: `internal/appserver/session_tools_connection_test.go`

**Interfaces:**
- Produces: `func (c *Connection) PeerRequest(ctx context.Context, hubID, method string, params any, result any) error` sending a request with a negative ID on an identified connection.
- Produces: `func (c *Connection) SetPeerHubHandler(handler func(ctx context.Context, method string, params json.RawMessage) (any, error))`.

- [ ] **Step 1: Write the failing tests**

```go
func TestIdentifiedPeerConnectionCarriesReverseRequest(t *testing.T) {
	// A server sends a request on an identified connection; the client's handler answers; the server receives the
	// result. A response on an unidentified connection is answered with an error.
}

func TestReverseRequestFailsWhenConnectionCloses(t *testing.T) {
	// Closing the connection fails the pending reverse request with the connection's error.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/appserver/ -run 'Test(IdentifiedPeerConnection|ReverseRequest)'`
Expected: FAIL.

- [ ] **Step 3: Generalize the pending-request machinery**

The dialer's identify installs a peer handler on the connection; the server's pending map, response routing and close cancellation apply to it as to a bound daemon connection.

- [ ] **Step 4: Run the appserver and appwire tests**

Run: `go test ./internal/appserver/ ./appwire/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add appwire/types_protocol.go internal/appserver/session_tools_connection.go cmd/evener-hub/internal/sshconn/ensure.go internal/appserver/session_tools_connection_test.go
git commit -m "feat(appserver,appwire): carry a reverse request on an identified peer connection"
```

### Task 17: The reverse message path and reply routing

**Files:**
- Modify: `cmd/evener-hub/internal/appsource/remote_hub_source.go` (a ref with a hub-ID source part resolves to the source with that hub ID)
- Modify: `cmd/evener-hub/session_tools.go` (the controller-side handler marks the request as bridge-originated and runs `admitBridgeSessionMessage`; a reverse request is sent on a live connection from `ConnectionsByHubID`)
- Modify: `cmd/evener-hub/session_messages.go` (a ref whose source is a hub ID neither dialed nor dialed in is refused as unreachable)
- Test: `cmd/evener-hub/session_reverse_message_test.go`
- Docs: `docs/product/remote-sessions.md`, `docs/product/subsystems.md`

**Interfaces:**
- Consumes: `ConnectionsByHubID` (Task 6), `PeerRequest` (Task 16), `admitBridgeSessionMessage` (Task 14).

- [ ] **Step 1: Write the failing tests**

```go
func TestReverseReplyReachesControllerSession(t *testing.T) {
	// A host session replies to from "<controller hub ID>:<session>": the controller session receives it, qualified
	// with the host's hub ID, and sees from_hub naming the host.
}

func TestReverseRequestRefusedWithoutIdentification(t *testing.T) {
	// The controller refuses the reverse method from an unidentified connection and a sender ref carrying a hub part.
}

func TestReverseRequestResendDoesNotDeliverTwice(t *testing.T) {
	// A reverse request accepted with its answer lost is sent again with the same delivery ID; the controller answers
	// from its record and the session's transcript holds one message.
}

func TestClosingOneConnectionKeepsReverseRoute(t *testing.T) {
	// With two connections from one controller, closing one leaves the other carrying the reverse request.
}

func TestManagerOnHostRepliesThroughSessionMessagePath(t *testing.T) {
	// A Manager session on the host replies to a controller session through the session message path with actor peer.
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/evener-hub/ -run 'TestReverse|TestClosingOneConnection|TestManagerOnHost'`
Expected: FAIL.

- [ ] **Step 3: Implement the controller-side handler and reply routing**

The handler refuses an unidentified connection and a sender ref with a hub part, marks the request as bridge-originated so `guardRemoteDispatch` holds, and runs `admitBridgeSessionMessage`. A reply to a hub-qualified ref goes forward when the hub is dialed and otherwise as a reverse request.

- [ ] **Step 4: Run the hub tests and update the docs**

Run: `go test ./cmd/evener-hub/ -run 'TestReverse|TestSessionTools|TestSessionMessage'`
Expected: PASS. `docs/product/remote-sessions.md` gains the reverse session message contract in present tense.

- [ ] **Step 5: Commit, lint, push, open the PR Ready for Review**

```bash
git add cmd/evener-hub/internal/appsource/remote_hub_source.go cmd/evener-hub/session_tools.go cmd/evener-hub/session_messages.go cmd/evener-hub/session_reverse_message_test.go docs/product/remote-sessions.md docs/product/subsystems.md
git commit -m "feat(hub): answer session messages back over the bridge that carried them"
```

---

## Self-review notes

- Spec coverage: identity and resolver (Tasks 1 to 4), seeing (7, 8), the project message and its limits (9 to 13), the bridge admission procedure and forward (14), the sender name and row (15), reverse requests and routing (16, 17). The delivery record's use at a receiving hub for a project delivery that is not counted is Task 11's record with Task 12's path.
- Each PR is independently testable and ships behind the existing `peer_messaging` hub switch and the feature's own shapes; no compatibility code is added.
- Estimates remain the spec's: about 2,000 production lines across the five PRs.
