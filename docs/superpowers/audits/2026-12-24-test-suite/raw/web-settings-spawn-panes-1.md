# web-settings-spawn-panes-1

73 files, 37,771 lines: the web settings, provider connection, hosts, schedules, doc and plugin pane tests.
Paths are relative to `cmd/evener-hub/frontend/src/panes/`. `S/` is `settings/sections/`, `C/` is `settings/sections/credentials/`.

## Health

The tests drive real stores and components through a boundary `FakeClient`; only three files use `vi.mock`. Behavior coverage is rich. The cost is repetition: four files hold 13,592 lines (36%), and most of their tests replay a long open-dialog or start-a-check preamble inline. A small number of assertions cannot fail, and `S/hosts.test.tsx` leans on copy. No product defect was found.

## What was read

- In full or nearly so: `C/ProviderConnection.test.tsx`, `S/hosts.test.tsx` (except 1786-1894 and most of 3200-3463), `C/InstanceSheet.wire.test.tsx`, `settings/sections.test.ts`, `settings/SettingsNav.test.tsx`, `S/launchShared/LaunchConfigForm.edge.test.tsx`, `S/dirListSetting.test.tsx` from line 60, `C/credentialsTestUtils.ts`, and the small `clientsSetupLoad`, `diagnostics` and `PlaceholderSection` tests.
- Sampled: `C/CredentialsSection.test.tsx`, `C/InstanceSheet.test.tsx`, `S/keybindings.test.tsx`, `C/CredentialsHostScope*.test.tsx`, `C/instanceDialogs.test.tsx`, `C/oauthDialogs.test.tsx`, `C/InstanceRow.test.tsx`, `doc/DocPane.test.tsx`, `S/agentsDoc*.test.tsx`, `S/inrepo*.test.tsx`, `S/launchServer*.test.tsx`, and the schedule fixtures.
- Names and grep counts only: every other file. They get no removal claim here.

All line estimates are estimates. No test, mutation or build was run, so each removal needs its named seeded mutation at PR time.

## Inventory (lines / test calls)

| File | Lines | Tests |
|---|---|---|
| C/ProviderConnection | 5094 | 163 |
| S/hosts | 3463 | 105 |
| C/CredentialsSection | 2668 | 93 |
| C/InstanceSheet | 2367 | 111 |
| S/keybindings | 1976 | 70 |
| C/CredentialsHostScope | 1398 | 41 |
| C/InstanceSheet.models | 1282 | 31 |
| doc/DocPane | 1276 | 44 |
| S/externalHarnesses | 1092 | 34 |
| C/oauthDialogs | 1033 | 28 |
| C/CredentialsHostScope.push | 958 | 25 |
| S/hostProvision | 793 | 12 |
| C/instanceDialogs | 771 | 19 |
| doc/useDocumentRead | 709 | 22 |
| S/launchServerHostScope | 616 | 16 |
| S/hubResidents | 580 | 15 |
| S/hubUpdates | 579 | 20 |
| C/instanceLanding | 552 | 4 (tables) |
| S/agentsDoc | 548 | 21 |
| 54 remaining files | under 500 each | |

## Findings

### 1. Hold-a-check preamble pasted through ProviderConnection (medium, missing-kit)

Each test repeats the same block: `setup()`, `scriptSave(client)`, a `deferred<{ provider; status; message }>()`, `client.on("evener/auth/test", () => first.promise)`, `choose`, enter `"fixture-key"`, click "Save and test", find "Testing…", and usually `vi.useFakeTimers({ toFake: [...] })` plus an `act` that settles it.

- Test start lines: 1314, 1374, 1427, 1608, 1635, 1659, 1681, 1707, 1738, 1778, 1834, 1872, 1898, 1925, 1976. Two more hold the refresh too: 1806, 1950.
- Counts: 29 inline copies of the deferred type, 34 `useFakeTimers(`, 16 finds of "Testing…", 91 `client.calls.filter(`.
- `scriptCreate`, `scriptEdit`, `scriptListing`, `createCalls` and `editCalls` exist at 1054-1071, yet `instance/create` and `instance/edit` handlers are written inline 21 times each.

Fix: add `startHeldCheck()` and `settleCheck(status)` in the file, and use the existing script helpers. About -300 lines.

### 2. Duplicate and prefix tests in ProviderConnection (medium, duplicate-tests)

| Remove or fold | Survivor | Why | Mutation the survivor must catch |
|---|---|---|---|
| 1681 switching provider clears the retry | 1872 | Same steps: failed check, Change provider, advance 60000, no further `auth/test`, not connected. 1681 also empties the listing; carry that into 1872 if wanted | Do not cancel the scheduled retry on Change provider |
| 3910 flow's own recovery read | 3932 | Same fingerprints, refusal and click. Move the `selfRefresh` and button-enabled assertions into 3932 | Use a plain `fetch()` for the recovery read |
| 2922 unconfirmed create keeps draft | 2937 | 2937 covers it except the draft-value assertion; move that | Clear the draft on an unconfirmed create |
| 2127 dismissal during a check | 2401 | 2401 cancels during a check and also proves the late answer is ignored | Disable Cancel while checking |
| 3965 check asserts reviewed endpoint | 1249 | 1249 pins the exact call list including `expectedEndpointFingerprint` | Drop the fingerprint from `auth/test` |

OAuth pairs 289/326, 383/430 and 2012/2058 run one scenario over device and redirect transports, so they become `test.each` rows with both rows kept. 4464/4486 are also a two-row table. 2959/2993/3227/3270 share a 20-line unconfirmed-settings preamble that needs one helper.

### 3. ProviderConnection.test.tsx is one flat 5,094-line file (medium, organization)

It is twice the ~2,500-line guide: 163 tests and no `describe`. `afterEach` sits at 935 and shared helpers at 999-1176, after more than 40 tests. After findings 1 and 2, move helpers to `providerConnectionTestHarness.tsx` and move tests whole into discovery, OAuth sign-in, save-and-check, unconfirmed/reload and destination-integrity files. The comment at 3907 cites a test that no longer exists.

### 4. An unsupported-Copilot test waits out a lookup and branches on it (medium, slow)

`C/ProviderConnection.test.tsx:678`: `findByRole("button", { name: "Continue without verification" }).catch(() => null)`, then `if (unverified) { ... }`, then `expect(unverified).toBeNull()`. On the passing path it always spends the full `findBy` timeout, and the branch can only run in a test that is about to fail. The preceding `waitFor` already waits for the settled state, so use `queryByRole(...)` and delete the branch.

### 5. hosts.test.tsx repeats its dialog-opening steps (medium, missing-kit)

Counts: `render(<HostsSection sectionId="hosts" />)` 98, `connectReadyFakeClient()` 105, the identical beta `host/list` line 32, Deploy dialog finds 33, Repair 17, Restart 9.

- Deploy sites: 751, 837, 858, 897, 932, 962, 994, 1018, 1048, 1098, 1122, 1146, 1172, 1319, 2234, 2328, 2639, 2840, 2877, 2927, 2967, 3039, 3173
- Restart sites: 1201, 1220, 1239, 1268, 1339, 1360, 2148, 2395, 3146
- Repair sites: 1899, 1928, 1949, 2006, 2040, 2074, 2101, 2129, 2205, 2269, 2300, 2371, 2435, 2538

Fix: `renderHosts(rows)` and one `openHostAction(name, action)` beside the existing `startDeploy` (1401). Replace the local `row()` (26) with the shared `hostRow` in `stores/hostsTestUtils.ts:4`, checking default differences. About -350 lines.

### 6. Technical-details folding is spelled out about 14 times (medium, duplicate-tests)

Sites in `S/hosts.test.tsx`: 630, 932, 1018, 1565, 1598, 1645, 2587, 2639, 2840, 2877, 2967, 2999, 3146, 3173. Each finds a `*-diagnostic:<host>` element, checks it is closed, opens it and compares `pre code`. Several also pin exact parser output, for example 2963, 2988, 3025 and 3165.

`appwire-client/typescript/hostDiagnostic.test.ts` already owns the parsing: host-key failure, stacked wrappers, unstamped deploys and the `remote hub unavailable` prefix. Add `expectFoldedDetail(container, testId, detail)`, keep one case per rendering surface, and move any raw string the parser suite lacks before dropping its pane case. The shell-quoted preflight at 2967 is already there (`hostDiagnostic.test.ts:123`). About -180 lines.

### 7. Overlapping hosts tests (low, duplicate-tests)

- 994 is contained in 1018: same handler-absent reason, and 1018 asserts more.
- 286 (hub.toml row offers Edit and Remove) is covered by 80.
- 424 (Connect disabled mid-attach) is contained in 545.
- 2129 (repair dialog closes when the remnant disappears) is a prefix of 2300.
- 897, 962, 994/1018, 1048 and 1098 differ by no-token reason and offered buttons: make one table and keep every reason.

### 8. hosts asserts on message wording (medium, weak-oracle)

testing.md forbids matching copy, and AGENTS.md also forbids comparing with constants imported from code.

- "Teardown completed; remnant remnant-7 is resolved.": 1091, 1924, 2178, 2286, 2359, 2527
- "Another operation is running on this host (op-42).": 1138, 1234
- "Recovered: cleared remnant…": 1983, 2426, 2471
- "Teardown failed again at update-host…": 2030
- "does not know teardown remnant remnant-7": 2389, 2557
- "Deploy complete": 1722. `friendlyErrorMessage(err)`: 528

`refusalReasons()` and `data-reason` markers already exist. Use them, and add an outcome marker where the teardown result has none.

### 9. A hosts test claims two cases and checks one (medium, coverage-gap)

`S/hosts.test.tsx:3173` is titled "target-path-mismatch and endpoint-migration without heal buttons". It scripts only `target-path-mismatch`, and I found no assertion in it that any button is absent. Make it a two-row table and assert that the heal actions are missing.

### 10. hosts toast state is reset per test (low, flaky-risk)

`resetToastStoreForTests()` is called inside 1875, 2721, 2770 and 3000, not in the `beforeEach` at 73. Those four are the tests that assert an exact `toastKinds()` list (1892, 2757, 2785, 3023), so nothing is order-dependent today; a fifth such test would be unless it remembers the call. Move the reset into `beforeEach` and delete the four calls.

### 11. Request checks inside FakeClient handlers are easy to lose (medium, weak-oracle)

`FakeClient` records the call before running the handler and turns a handler throw into a rejected request. An `expect(params)` inside a handler therefore becomes an RPC error, not a test failure. A scan found 43 such sites. Most have a later success assertion, so they still fail, with a misleading message. Two do not:

- `C/CredentialsSection.test.tsx:2260`: the only later check is that some `auth/apiKey/set` call exists, so wrong params pass.
- `C/CredentialsSection.test.tsx:1370`: the later checks are that a `setDefault` call exists and, immediately, that no alert is shown yet.

Fix those two by asserting `fake.calls` params after the click. Convert the rest only when their file is edited. Sites: CredentialsSection 477, 723, 908, 1374, 1409, 1430, 1546, 1730, 1804, 1836, 1862, 1887, 1917, 1939, 2081, 2115, 2265; InstanceSheet 1056, 1351; CredentialsHostScope 212; oauthDialogs 238, 581; instanceDialogs 61, 125, 275, 724; launchServerHostScope 107; agentsDoc 480, 521; dirListSetting 277, 349, 353, 369, 399; inrepo 53, 211, 312; inrepoHostScope 112, 169; agentsDocHostScope 82, 129, 165; launchServer 48, 103. I did not check the vacuity of every one.

### 12. Three tests have the wrong oracle (medium, weak-oracle)

- `C/InstanceRow.test.tsx:328` "the read-only row carries all of the chrome the tappable row carries" only checks that two class strings are non-empty. It never compares them. Class assertions are also ruled out by web-testing.md, so delete it.
- `C/InstanceSheet.wire.test.tsx:75` "every row the hub sends offers at least one way to reach it" reads `authModes` from the fixture and never renders the sheet. Render each row and assert an action, or delete it.
- `C/ProviderConnection.test.tsx:3702` asserts `className.includes("eyebrowLabel")`, which `widgets/propertyList/propertylist.test.tsx:96` already covers. Move its two-fact count into the access-review test at 3716 and delete it.

Related: `C/ProviderConnection.test.tsx:2738` and 4751 assert that wording is absent (`/read-only/i`, `/The connection was saved on the host/`). Both strings exist in production today (`ProviderConnection.tsx:2105`, 1416), but a rewording would make the tests pass forever. Assert the reason marker.

### 13. Credential confirm actions are cloned per action and per concern (medium, duplicate-tests)

`C/CredentialsSection.test.tsx` tests Clear, Clear stored key and Remove separately for the call (1726, 1791, 1824, 1858), the fingerprint (1882, 1903, 1934), the endpoint conflict (1962, 2017) and the failure toast (2167, 2185, 2211). The `SHADOWED` fixture is rebuilt in each group. Use one `CONFIRM_ACTIONS` table (row, button, dialog, RPC, params) for call-with-fingerprint and failure. Keep a no-fingerprint row and the credential-JSON row. About -200 lines.

### 14. The moving-endpoint dialog tests exist at two levels (low, duplicate-tests)

`C/CredentialsSection.test.tsx:2235` and 2260 repeat `C/instanceDialogs.test.tsx:90` and 122 under the same names. Keep section test 2235, because it alone proves the section captures the fingerprint at open. Drop 2260, whose param check is lost anyway (finding 11); instanceDialogs 122 keeps the submitted params.

### 15. InstanceSheet repeats badge cases and a save preamble (medium, duplicate-tests)

- 1966 is a strict prefix of 2096: same fixture, save, refresh and clean-state assertions. Move its one-edit count into 2096 and delete it. Mutation: skip re-anchoring after a superseded save.
- The same `before` fixture and `/x` save steps appear at 1967, 2006, 2097, 2190, 2226 and 2303. Add `supersededEndpointSave()`.
- The from-environment badge cases at 131-157 match `C/InstanceRow.test.tsx:96-155`, but they render another component. Make each a small table; keep both surfaces.
- Conditional-action tests in 116-400 largely restate the `C/InstanceSheet.wire.test.tsx` matrix. Table them, removing only rows proven identical.

About -250 lines.

### 16. Small builders copied between files (low, duplicate-helpers)

- `makeJob` is byte-for-byte the same 18 lines in `schedules/useSchedules.test.ts:9`, `schedules/JobRow.test.tsx:31` and `schedules/SchedulesPane.test.tsx:12`. Move it to `schedules/schedulesTestUtils.ts`.
- `instance()` exists in `C/credentialsTestUtils.ts`, yet `C/ConnectProviderDialog.test.tsx:20`, `C/oauthFlow.test.ts:125` and `C/InstanceSheet.models.test.tsx:22` define their own.
- `C/CredentialsHostScope.test.tsx:48-67,148-170` and `C/CredentialsHostScope.push.test.tsx:40-73` copy the same rows, listings and resets.

### 17. The navigation order is pinned four times (low, over-testing)

`settings/sections.test.ts` asserts a count of 17 (13), each cluster's list and slice (35, 68, 80, 86) and that about is last (92). `settings/SettingsNav.test.tsx` lists all 17 ids twice (12 and 87-117). Every added section edits five or more assertions. Keep SettingsNav 12 as the one order pin and compare the filter-cleared order with the order before filtering. Delete the count, the cluster lists and the last-item test. Also delete the filter tests the query table already covers (case-insensitivity, cluster hiding). Keep uniqueness, search ownership and the resolve table. About -90 lines.

### 18. The agents-file host switch race is tested twice (low, duplicate-tests)

`S/agentsDocHostScope.test.tsx:123` and 159 replay `S/agentsDoc.test.tsx:476` and 517 with the same documents and drafts, switching through the store instead of a rerender. The agentsDoc comments call its version the deterministic one. Keep 123 as the wiring check and delete 159. Survivor: agentsDoc 517. Mutation: stop resetting the draft and baseline together on a host change.

### 19. LaunchConfigForm.edge is a coverage-line file (low, organization)

`S/launchShared/LaunchConfigForm.edge.test.tsx:1-9` says it exists to "close remaining uncovered lines" and lists production line numbers, repeated in section comments. The tests are useful: they prove each list field's change reaches `onSave`. Fold the three "allows removing entries" tests into one table in `LaunchConfigForm.test.tsx`, move the explicit-empty test there, and drop the file. About -70 lines.

### 20. Keybindings repeats its failure staging (low, duplicate-helpers)

The `foreign.squatter` registration is pasted at 1808, 1887 and 1919, support flips are written inline, and the held-patch promise is rebuilt by hand. `wireEditableClient` already exists. Add `squatPaletteDefault()` and `setSupport(client, supported)`. The Reset (1703) and queued-write (1736) error-clearing tests look alike but take different paths; keep both.

### 21. DocPane download tests are a table (low, duplicate-tests)

`doc/DocPane.test.tsx` from 1023: local binary, local truncated, host-qualified binary and local image all render, click Download and call `expectDownloadAnchor`. Fold those four into rows. Keep the help-text, markdown-mode and attached-upload tests.

### 22. Review history in names and comments (low, docs)

AGENTS.md puts history, review rounds and issue ids in commit messages. A grep for those labels hits hosts 27, CredentialsHostScope 10, keybindings 7, CredentialsSection 5, push 5, ProviderConnection 4, InstanceSheet 2, ProviderInstanceGroups 2, and one each in four more files. Test names carry them at `S/keybindings.test.tsx:1834,1880,1907` ("finding 37") and `C/ProviderConnection.test.tsx:3426,3577` ("review regression:"). Clean each file when it is next edited, keeping the invariant text.

## Considered and rejected

- `S/dirListSetting.test.tsx:158,188` and `S/launchShared/collectionFields.test.tsx:209,232` share names, but `PathListEditor` and `PathListField` are separate components. Both sets stay.
- Host-scope suites repeat one local/remote contract, but each covers different RPCs. A shared contract helper would add a generic layer for little saving.
- `S/about.test.tsx` reading license files is a real license contract.

## Recommended sequence

1. Repair oracles: 11 (two tests), 12, 9, 4, 10.
2. Remove duplicates with mutation proof: 2, 7, 14, 15, 18, 17.
3. Add the in-file helpers and tables: 1, 5, 6, 13, 16, 20, 21, 19.
4. Replace copy oracles: 8.
5. Split `ProviderConnection.test.tsx`, and `hosts.test.tsx` if still over the guide, as pure moves: 3. Clean history labels in the same files: 22.
