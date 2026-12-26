# Cross-layer duplication: the same behavior proven at several layers

Read-only audit. No tests, builds or benchmarks were run. Line estimates are estimates. Every removal below needs its seeded mutation shown failing in the named survivor at PR time.

## Verdict

The Go layers mostly divide work well: goal, session activity, model/effort and history outline each have an owner with thin wiring tests above it. The largest duplication is in TypeScript. State stores moved into `@evener/appwire-client`, but their exhaustive tests stayed in the web app and were then written again in the package or in native. The most valuable gap is `internal/mcpstatus`: a 145-line pure decision function shared by CLI and hub that has no test file, so each consumer proves it through TLS servers.

## Inventory: contracts and owners

| Contract | Owns the matrix | Wiring only | Redundant today |
|---|---|---|---|
| Steering / queue / Stop delivery (client side) | package `testing/mutationOutboxStorageConformance.ts` and package `state/mutation` | web IndexedDB and native SQLite adapters: raw rows, faults, migrations, locks | native hand copies; web-hosted dispatcher tests (1, 2) |
| ask_user answer | agent (pending set), package `askDock.ts` (dock state) | server frame test, web hydration, native | server stamper twins (9); dock tests in web (5) |
| Pending-ask paging | hub whole-response measurement | server normalization | server repeats the cap check (10) |
| Credentials (client) | package `state/credentials/instances.test.ts` | web host partitioning and hook, native | web store tests (3) |
| MCP OAuth status | `internal/mcpstatus` (no tests today) | one hub Overview test, one CLI status test | multi-issuer pair (6) |
| Keybindings | package `keybindingsStore.test.ts` | web connection, registry and preference wiring | web fence and patch tests (4) |
| Fork | agent `fork_test.go`, `fork_at_test.go` | hub RPC: key parsing, error code, admission | covtest trio, hub defer-input twin (13) |
| Retirement | agent evidence, `cmd/evener/serve_retirement_test.go` | hub process e2e | DirectZero (12) |
| Goal | agent `session_goal_*` | server callback, hub capability and resume, one daemon e2e | none found; e2e has a timing race (16) |
| Session / delegate activity | agent `session_activity_*` | server route and context, hub route and relay | none: the same-named PublicRoutes tests check two different routers |
| Reasoning effort | server normalization, package `reasoningEffort` | hub resume, web and native controls | none found |
| Notes | agent atomic save | server RPC retry | none: agent and server retry tests cross different boundaries |
| Schedules | `internal/schedule` | hub adapter, RPC, integration | titles only; no duplicate claimed |
| Host operations | web `hostOps.test.ts` | settings section | section repeats the store matrix (14) |
| Plugins / marketplaces | `internal/plugins` | hub wire codes, CLI output | hub refusal singles (15) |
| Tool argument repair | agent root test using the real validator | `repair` unit branches | hand-typed-location twins (7) |

## Findings

### 1. Native outbox tests hand-copy a conformance suite they already run (high, about -500)
- Suite: `appwire-client/typescript/testing/mutationOutboxStorageConformance.ts` (624 lines). `mobile-native/src/mutationOutboxStorage.test.ts` (1687 lines) still carries 22 `Oracle:` comments pointing at web lines.
- Delete from native, conformance survivor in parentheses: :283 (:186), :314 (:215), :444 (:223), :564 (:231), :576 (:415), :689 (:431), :706 (:555), :882 (:517), :982 (:531), :1179 (:444), :1217 (:470), :1296 (:490), :1407 (:506). Move any raw-row or rollback assertion into a named adapter test first.
- Move into the suite once, then delete both copies: id collision (web `mutationOutbox.test.ts`:119,143; native :349,:370), Stop collision rollback (web :162; native :405), markUnknown guards (web cancel test :724,:755; native :598,:619), canceled never reopens (web :118; native :1363), canceled head (web :765; native :1382), born-canceled barrier (web :158; native :1423), post-stop enqueue (web :183; native :1439), stop epoch (web :242; native :1457).

### 2. Package dispatcher and outbox tests live in the web app (medium, about -60)
- `stores/mutationDispatcher.test.ts` (2341 lines) imports `MutationDispatcher` from the package at :3; the web has no such module. `state/mutation/outbox.ts` (577 lines) has no package test; its tests are web `mutationOutbox.test.ts`:862-1552.
- Move whole. Delete native cadence copies :1026 and :1043 once the scanTargetRefs contract is in the suite.

### 3. Web credentials tests re-prove the package listing store (high, about -450)
- Web `credentials.test.ts` is 3115 lines, package `instances.test.ts` 1517. Pairs read on both sides: web :78/pkg :204, :121 and :139/:334, :179/:362, :325/:219, :93/:375, :2086, :2382 and :2417/:1007 and :1106.
- Delete those web copies, move the rest of the package behavior (the :380-1168 concurrency matrix looks web-only, so move it, never delete it), table the per-verb tests at :1211-1323 and :1773-1893. Keep host partitioning (:1383-1712), host device calls and the hook in web.

### 4. Web keybindings tests re-prove package fences (medium, about -400)
- Package `keybindingsStore.test.ts`:1584-1660 is a reset-site by write-path matrix. Web `keybindings.test.ts`:1445,1479,1529,1577,1808,1863 are single cells. Also web :305/pkg :852 and web :71/pkg :1796.
- Keep web connection replacement, live registry rollback, character-key preference and pref-flip tests. Move pre-flight and serialization tests.

### 5. Ask dock rules have no package test (medium, about 0)
- `appwire-client/typescript/askDock.ts`:293-351 holds seeding, auto-advance and activation epochs. The package `askDock.test.ts` covers none of them; web `askDockStore.test.ts`:371-680 does. Native ships the same module. Move them; web keeps :171-249 as wiring and :683-913 hydration.

### 6. Shared MCP status decision has no test of its own (high, about -130)
- `internal/mcpstatus/status.go` (145 lines, `Select` and `RequiredScopes`, narrow `StatusReader` interface) has no `_test.go`. CLI (`mcp_status.go`) and hub (`app_mcp_oauth.go` fillOverviewOAuth) both call it.
- The same multi-issuer 403 scenario is built with TLS servers and token stores in `cmd/evener/mcp_test.go`:1105 (113 lines) and `app_mcp_oauth_test.go`:1102 (155 lines).
- Add a table over `Select`, including both issuer-read error branches, and over `RequiredScopes`. Then delete the two multi-issuer tests, moving the step-up Login assertion into hub :1679. Survivors at the edges: hub :1679, CLI :1219.

### 7. Tool-repair explanations tested twice, once with hand-typed locations (medium, about -350)
- `agent/internal/tool/repair/explain_oneof_test.go` (1211 lines) feeds typed keyword locations. `agent/session_tool_repair_issue621_test.go` (739 lines) gets them from the real validator and makes the same assertions. Read pairs, unit/root: :357/:261, :295/:238, :480/:286, :1207/:306. Example: the first pair both assert that `argument "x"` is named and "Branch 0 requires" is absent.
- One table in agent of schema, args, location prefix, expectations. Delete proven unit twins; keep `TestBranchCombinator_Attribution` and shapes the validator cannot reach. Rename the file without the issue number.

### 8. Job output rune alignment repeated for the closed-file reader (low, about -95)
- `agent/jobs_output_head_align_test.go` and `jobs_output_tail_align_test.go` repeat `jobstore/output_rune_align_test.go`:140-275. Both readers call `trimOutputSnapshotWindow`, but separately, so the closed path needs its own wiring cases.
- Keep head mid-rune, tail mid-rune with projection, narrow tail projection, and whole-file intact. Delete the rest; move the ASCII sweep to jobstore.

### 9. Pending-ask status stampers tested below a stronger recorded-frame test (medium, about -130)
- `server/appwire_askpending_status_test.go`:40,:58 and :137,:152 are true and false of two stampers. The recorded-frame tests (:98 and its awaitingAnswer twin :186) drive both values through the production loop.
- `appwire_runtime_test.go`:581 and `awaiting_status_test.go`:25 are subsumed by `thread_envelope_question_test.go`:16. The second claims to simulate a restart but builds a fresh stub set to true.

### 10. Pending-ask page cap measured twice; hub compiles a test binary (medium, about -25)
- `server/pending_ask_page_measurement_test.go`:36 checks the 262144 cap on a smaller response than hub `pending_ask_page_measurement_test.go`:46. The hub test runs `go test -c ./server` at :250-268, in short mode by deliberate comment.
- Drop the server cap and round-trip check. Decision for Jesse: move the hub measurement to the hub integration lane.

### 11. Hub e2e re-proves an agent-side refusal (medium, about -105)
- `e2e_manager_session_test.go`:517 (132 lines) starts a full stack to show an unknown watch event creates nothing. `session_tools_hub_creation_test.go`:61 shows zero Create calls. The e2e uniquely sees the pre-dispatch refusal recorded, so add one ProcessInput case in agent first.

### 12. Direct zero-timeout process e2e repeats the Hub one (low, -33)
- `daemon_retirement_e2e_test.go`:1486 and :1553 have the same assertions. The Hub passes `--daemon-idle-timeout` through `internal/launchconfig/args.go`:136, so the Hub test reaches the same path. In-process sibling: `serve_retirement_test.go`:1183.

### 13. Fork refusals and defer-input repeated (low, about -85)
- `agent/aside_covtest_test.go`:98,:111,:123 only check err != nil; `fork_at_test.go`:245,:267 check the same inputs plus sentinels.
- `app_rpc_fork_test.go`:181 sends the same request as `app_threadlifecycle_fork_key_test.go`:55, which asserts more.
- `cov_s2_fork_test.go`:135 is the only assistant-divergence test for `ForkSession`: keep it, move it to `fork_test.go`.

### 14. Host settings section repeats the hostOps store matrix (medium, about -250)
- `hosts.test.tsx` section/store pairs read: :837/:348, :858/:439, :1122/:915, :1172/:495, :1201/:570, :1239/:598, :1268/:546. Keep one deploy, one restart, one rendering per refusal action.

### 15. Hub plugin refusal tests dominated by stronger ones (low, about -70)
- `app_plugins_test.go`:188 and :211 only check err != nil; :595 checks the same calls and the wire code. Fold :152,:163,:177,:492,:562 into one table. `plugincmd_test.go`:320 should use the shared permission guard the hub uses at :652.

### 16. Goal daemon e2e races a poller against a five-second wait (low, about -40)
- `cmd/evener/serve_goal_test.go`:59 waits up to 5s for a file that a 150ms RPC poller writes. The third scripted step only runs on a continuation, so that step can release the gate itself.

### 17. Package coverage is invisible inside the web row (medium, about +15)
- `cmd/evener-hub/frontend/vite.config.ts`:244 runs package tests under the web and reports one blended row in `scripts/coverage/coverage-floors.txt`. Findings 2 to 5 stayed unnoticed because web tests cover package files. Report a package row, from package tests only. Reporting, not a gate.

### 18. Image marker translation repeated in both send paths (low, about -70)
- `attachmentMarkers.test.ts`:10-109 owns it. Keep one case each in `threads.sessionActions.test.ts`:1850-1933 and `startThread.test.ts`:135-173, plus the privacy case.

### 19. Small exact twins (low, about -100)
- `serve_test.go`:1305,:1314 and the cache-only test after them run a one-line wrapper over `EvenerUsageFromLLM`; owner `appwire/cost_test.go`:10,:16. Move the cache-only case.
- `roster_listing_test.go`:101 `TestRosterListingSharesThePublication` is a subset of :67.
- `hooks_test.go`:524,:1642,:1656,:1776 are one four-row table; `hook_continue_false_test.go` stays as the effect test.

## Looked at and kept
- `TestSessionActivityPublicRoutes` in hub and server; notes retry in agent and server; web and native model-list caps (two UIs); system event wording in package, web and native (each renders the recorded wire fixture); transcriptindex quiet-yield tests (index parity across catch-up); roster and local-entry torn-read tests (two caches).

## Recommended sequence
1. Finding 6: add the missing table before anything is removed.
2. Finding 17, so later moves show in the numbers.
3. Finding 1, then 2.
4. Findings 5, 3, 4: move first, dedupe second, separate commits.
5. Findings 7, 14, 9.
6. Finding 10 after Jesse decides on the lane; the rest are independent small PRs.

## Coverage of this audit
- Read in full or for the cited bodies: the Go pairs cited above, the conformance contracts and their native and web twins, cited credentials, keybindings and hostOps pairs, `mcpstatus`.
- Sampled by title: most remaining credentials and keybindings cases, transcriptDisplay, extensions, schedules, goal and retirement agent tests, iOS (inventory only).
- Not opened: `delegate_tree_retirement` tests, hub `app_retirement_resume_test.go` bodies, iOS test bodies, most web component tests.
- Leads came from a test-title similarity scan (TS 180 cross-layer pairs, Go 305). Similar titles are not counted as findings.
