# agent-mcp-2: mcpauth transport/refresh/store/logout, mcpconfig, mcpprobe tests

Read-only audit. No test, benchmark, mutation or build was run, so every "covered by" claim below comes from reading both tests and still needs its seeded-mutation proof. Line estimates are net and approximate.

## Inventory (25 files, 24637 lines)

| Package | Files (lines) |
|---|---|
| `agent/mcpauth` | transport_session 3416, transport 2579, refresh 2240, registration 1751, transport_challenge 1665, logout 1400, store 1362, store_unix 1264, token 987, protocol 822, status 462, oauth_helpers 319, store_root 47, oauth_fuzz 42 |
| `agent/mcpconfig` | config 2931, oauth_discovery_mode 391, discovery_program_fuzz 265, load_fuzz 189, inline_merge_fuzz 187, cli_only_namespace 64, cov_s5_globalpath 24, config_unix 20, testmain 18 |
| `agent/mcpprobe` | mcpprobe 1958, mcpprobe_fuzz 234 |

Read in full: the three transport files, refresh, logout, store, store_unix, status, store_root, oauth_fuzz, all of mcpconfig, both mcpprobe files. Mostly read: registration (lines 1-130 and 400-1751) and oauth_helpers. Sampled: token (690 to about 740) and protocol (640-822); their remaining tests were seen only as a function list.

## Health

Behavior coverage is strong. Most tests assert typed error kinds, on-disk state and wire traffic. In the files read, `strings.Contains(err.Error(), ...)` in mcpauth is almost always a negative secret-leak check, which the testing guide allows. The cost is volume. Concurrency tests hand-write a complete OAuth server each time because the scripted server cannot hold a request. The probe and config suites repeat their setup inline although helpers sit in the same file.

## Findings

### agent-mcp-2-1 (high, missing-kit): scripted OAuth server cannot hold a request, so tests hand-write servers
- `oauthScriptResponse` (oauth_helpers_test.go:26) has status, body and headers, and no gate. 27 `case "/prm":` handlers exist in this slice: session 13, challenge 5, transport 3, logout 3, store_unix 3.
- Each brings held/release channels, `sync.Once` pairs, a goroutine GET with its own result struct, an inline warm GET and an inline `NewHTTPClient` block. Examples: transport_challenge_test.go:86, :208; transport_session_test.go:465, :969, :2708; logout_test.go:968, :1029; store_unix_test.go:751, :904, :1001.
- `newTransportTestEnv`, `transportNewClientWithNow`, `transportWarmUp`, `transportMustLoadChallenge` and `transportMustLoadToken` (transport_test.go:166-225) already exist but are little used outside transport_test.go.
- Plan: add an optional `Before func(*http.Request)` to `oauthScriptResponse`, run by `oauthTestServer` before it writes. Add one gate helper (reached/release, released in Cleanup) and one `getAsync` helper. Convert a file per commit, adopting the existing helpers. Net about -850.
- Keep a hand-written handler where routing depends on the request header or on concurrent arrival order (transport_challenge_test.go:208).

### agent-mcp-2-2 (high, missing-kit): mcpprobe repeats the probe harness in every subtest
- mcpprobe_test.go has 32 `mcpprobe.Probe(` calls and 19 `len(results) != 1` blocks. The "no interactive OAuth request" loop is copied at :695, :774, :975 and :1060. The 401 handler, canonical endpoint, metadata, store and config sequence recurs through :623-1475 and :1606-1907.
- Plan: a `probeFixture` (OAuth server, MCP server behind a challenge wrapper, store, authenticator, config), `probeOne(t, ctx, cfg, opts) Result`, and `requireNoInteractiveOAuth`. Replace `awaitProbeSignal` only if a shared equivalent lands. Split the 853-line `TestProbe_OAuthStatuses` into top-level tests. Net about -320.

### agent-mcp-2-3 (medium, duplicate-tests): transport scenarios proven twice
| Remove | Survivor |
|---|---|
| transport_session_test.go:804-872, titled "on 401" though no 401 follows the rotation | transport_session_test.go:1460 GET row (pre-send adoption and fingerprint); transport_challenge_test.go:86 (real 401 path) |
| transport_session_test.go:465-591 | transport_challenge_test.go:86, after adding a `/token` count of 0; move the SignInID assertion at :572 into a refresh test first |
| transport_session_test.go:2708-2791 | transport_challenge_test.go:208 (same cold-after-bind retry, plus challenge and fingerprint) |
| transport_challenge_test.go:1476-1540 | transport_test.go:2218 (rotated expired record) plus transport_session_test.go:3023 (non-replayable POST) |

- Net about -335. The SignInID assertion at transport_session_test.go:572 is the only one found in the transport, refresh and flow tests that says a real refresh preserves sign-in identity. Move it before deleting.
- Mutations: skip the pre-send adoption block in `RoundTrip` (transport.go:752); skip newer-record adoption on 401; make `handleColdAfterBind` return the response without retrying; drop `tokenRecordExpired(record, now)` from the proactive-refresh condition; clear SignInID in the refreshed record.

### agent-mcp-2-4 (medium, weak-oracle): the "after logout" abandoned-refresh test never logs out or checks its claim
- transport_session_test.go:969-1070 says an abandoned refresh "does not resurrect challenge or stamp fingerprint". It calls `store.DeleteChallenge` and then asserts only `reauth_required`. It never loads the challenge or reads the fingerprint.
- `DeleteChallenge` (store.go:1234) only deletes the file. The abandoned branch (transport.go:1302-1322) can call `recordChallenge`, so the named behavior is unproven.
- Plan: use a real `Logout`, assert the challenge is absent, and assert the fingerprint was not restamped. If that fails, it is a product defect to triage. Mutation: remove the `sameBound()` guard. Net about +10.

### agent-mcp-2-5 (medium, duplicate-tests): cached-credential fencing has two method matrices
- transport_session_test.go:1204-1289 (logout or account switch, GET/POST) and :1383-1458 (account switch, then follow-up POST/GET/DELETE) share setup.
- Fold into mutation x method, with a first request and a follow-up. Keep the first-request POST rows, the DELETE follow-up and the fingerprint assertion. Net about -65.
- Mutations: skip record revalidation before send; let a cleared transport cold-attach.

### agent-mcp-2-6 (medium, duplicate-tests): two probe scenarios repeat others
- mcpprobe_test.go:1068-1161 and :1776-1906 both cancel the probe after `/token` is dispatched and require an uncancelled refresh. Fold into one table with outcomes `invalid_grant` and `rotated`. Keep the abandoned-challenge check, the still-pending check, the lock-released check and the RemoveAll check.
- mcpprobe_test.go:1278-1308 (static header with options) is contained in the static-header row at :1169, whose server answers 401 unless the header is present and which must read available.
- Net about -110. Mutations: tie the refresh context to the probe context; drop static headers when options are supplied.

### agent-mcp-2-7 (high, duplicate-helpers): config_test.go rewrites its fixtures inline
- config_test.go has 30 `os.MkdirAll` and 52 `os.WriteFile` calls. The by-name loop is written out 7 times while `serverConfigByName` (:1363) is used 19 times. The startup-evidence capture appears 11 times.
- `writeGlobalMCPConfigAt` (:935) and `projectLayerRepo` (:1337) exist. Blocks at :511-534, :551-574, :679-692, :710-727, :768-795 and :886-914 still build the layers by hand.
- oauth_discovery_mode_test.go:14 and :123 define the same `writeConfig` closure, and :158, :308 and :325 repeat the by-name loop.
- Plan: move helpers to `config_helpers_test.go`. Add `writeMCPLayer(t, path, body)` and `captureStartupEvidence`. Adopt `serverConfigByName` everywhere. Net about -330.

### agent-mcp-2-8 (medium, duplicate-tests): clone tests in config_test.go should be table rows
- :511 and :551 differ only in one args value. :679 and :710 differ only in file bytes. :710 is also contained in :768 once that test asserts the warning names the path. The overlay-routing group (:950, :977, :1009) and the project-layer variable-source group (:1072, :1106, :1141) are each one table.
- Net about -160. Mutations: use the trusted expander for the project layer; drop the warning append for a failed global layer; ignore the overlay for XDG, HOME and EVENER_NO_USER_SKILLS in turn.

### agent-mcp-2-9 (medium, organization): `TestResolveClientPriorityAndCache` is a table written longhand
- registration_test.go:676-1137. Most subtests repeat server, metadata, cached record, `ResolveClient`, then record or error kind and request paths. "Manual wins over configured CIMD" (:725) is a fourth row of the table in the subtest at :751.
- Plan: columns for metadata mutation, seeded record, config, want record or kind, want paths and want stored. Leave the re-registration and derived-redirect cases separate because they make second calls. Net about -190. No case is dropped.

### agent-mcp-2-10 (medium, flaky-risk): fixed deadlines and unbounded receives beside a budgeted wait helper
- Fixed `time.After` guards: logout_test.go:887, :1245, :1314; refresh_test.go:234, :593, :2105; registration_test.go:438; transport_session_test.go:1336. Under load, a 2-5 s guard fails a correct run.
- Bare receives such as transport_session_test.go:1053 and :2773 hang until the package timeout with no message.
- Plan: add `awaitSignalOr(t, signal, done, what)` on `testwait.Budget`, use `awaitSignal`/`awaitValue` elsewhere, and add `watchLockContention(store) <-chan struct{}` for the repeated once-close hook (logout_test.go:870, :1296; refresh_test.go:2085; registration_test.go:431; transport_session_test.go:666, :1326, :3287). Net about -50.

### agent-mcp-2-11 (low, flaky-risk): two permission tests skip the enforcement probe
- logout_test.go:359 and :650 chmod a directory to 0500 and require the unlink to fail. A user that bypasses mode bits, such as root in a container, fails them. Other tests call `requireMCPAuthUnwritableDirEnforced` (logout_test.go:694), which `requireStoreUnwritableDirEnforced` (store_unix_test.go:493) duplicates.
- Plan: one helper in oauth_helpers_test.go, called from both tests. Net about -14.

### agent-mcp-2-12 (medium, over-testing): `FuzzMCPConfigDiscoveryProgram` fuzzes nothing
- discovery_program_fuzz_test.go:34-55 turns input into a hex token used only as a fixture value. The comment at :25-26 says bytes never become a path, command or variable name. No input can reach a new branch, and it is built only under `evenerfuzz` with a row at scripts/fuzz/fuzz-targets.txt:136.
- Its scenarios largely repeat config_test.go:448, :633, :679, :745 and :977. Unique cases to move to ordinary tests first: malformed global and project layers together, missing `--mcp-config` file and malformed inline spec as fatal errors, nil env, and home lookup failure giving an empty path.
- Then delete the target and its registry row in the same change. Net about -200. `FuzzMCPConfigLoad` and `FuzzMCPInlineMerge` have real input-dependent oracles and stay.
- Mutations: make a missing CLI file a warning; return a relative path when home lookup fails.

### agent-mcp-2-13 (low, duplicate-tests): delete the cov-named global-path test
- cov_s5_globalpath_test.go:13 checks `HasPrefix` and `Contains(".config")`. config_test.go:950 and :977 drive real discovery through the XDG and HOME/.config paths. The name also breaks the no-coverage-label rule. Net -24.
- Mutation: change the `.config` fallback segment in `globalMCPConfigPathWithHome`.

### agent-mcp-2-14 (low, weak-oracle): copy used as an oracle in config_test.go
- :291 matches a full error sentence. :311 matches `status 7`. :539 and :579 match "command expressions".
- Plan: return a sentinel from the fake `RunCommand` and use `errors.Is`, and use `errors.As` to `*valueexpr.CommandError` for the status, if the chain survives the OAuth redaction. If it does not, keep only the leak check and the field name. For :539 and :579 the zero-run counter, the skipped layer and the single warning are already the oracle. Net about -4.

### agent-mcp-2-15 (low, slow): serial tests without a process-wide reason
- `TestTokenManager_RefreshPendingSemantics` (refresh_test.go:810-1098) is serial throughout. Only the table at :980 swaps `slog.Default`. Move that table to its own serial test and mark the rest parallel.
- config_test.go tests with no Setenv or global swap also lack `t.Parallel`: :55, :114, :143, :200, :213, :368, :411, :441. Leave tests that touch `RunCommand`, `readConfigFile` or allocation counts serial. The gain is unmeasured. Net about +18.

### agent-mcp-2-16 (medium, organization): three files over the size guide, and helpers living in topic files
- transport_session_test.go 3416, transport_test.go 2579 and config_test.go 2931 exceed the roughly 2,500-line guide (docs/developing-evener/testing.md:1854).
- `loadStoredTokenRecord` (refresh_test.go:81) and `transportMustLoadToken` (transport_test.go:218) are the same function, and refresh_test.go still calls `LoadToken` directly 32 times.
- store_unix_test.go:304, :510 and :1071 hold transport, login and logout behavior behind a unix file name.
- Plan, after the reductions: merge the token loaders, move helpers to oauth_helpers_test.go, split session tests into account-switch/fingerprint and in-flight/refresh files, and split config tests into load/expand, layers and project authorization. Unwrap test functions holding one static subtest. Move tests whole and compare with `scripts/ops/test-inventory.sh`. Net about -110.

### agent-mcp-2-17 (low, docs): comments record review history
- config_test.go:877-881, :1819, :1930-1932, :2047, :2349-2357, :2451-2453 and :2595 refer to "High #1's proof", "Finding 3's proof", "pre-fix" code and moved helpers. transport_session_test.go:1121-1128 keeps a mid-thought "Wait: ListTokens happens AFTER AS metadata!". transport_session_test.go:2551 says "in-flight" though the sign-in precedes the request.
- Plan: restate each as the invariant and correct the title. Net about -25.

## Recommended sequence
1. Fix the abandoned-refresh oracle (4) first, because it may expose a defect.
2. Move the unique assertions, prove mutations, then delete duplicates (3, 5, 6, 8, 12, 13).
3. Add the gate and async helpers and convert one transport file per commit (1), with the wait cleanup (10).
4. Build the probe fixture (2) and adopt the config helpers (7).
5. Table-fold registration (9), then the small fixes (11, 14, 15, 17).
6. Split files last (16), so the moves are pure.

Estimated total: about -2,750 lines, with overlap between items 1, 3, 5 and 10 not netted out.

## Checked and left alone
- `NestedRepositoryInsideSandboxedSessionIsRefused` (config_test.go:2611) and `UnrelatedRepositoryWithIdenticalBytesIsRefused` (:1743) use different identity paths. Keep both.
- `TestStoreRootResolution`, `TestStoreRootHelpers` (store_test.go:1049, :1073) and store_root_test.go:14 cover different resolution rules. Keep all three.
- `FuzzProbe` also uses its inputs only as names and header values, but its injected lookup and transport check ordering and seam use that the public tests do not. Not proposed for removal.
- OAuth metadata handlers also appear in test files in `agent`, `agent/internal/mcp`, `agent/internal/mcphttp`, `cmd/evener` and `cmd/evener-hub` (found by grep, not opened). Whether one shared kit pays off belongs to a cross-slice decision.
