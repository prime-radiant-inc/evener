# agent-subpackages-1

Slice: 87 files, 25,364 lines, across 12 packages under `agent/`. Paths below are relative to `agent/` unless they say otherwise.

## Health

Most of this slice tests real behavior against real files, journals and git repositories, with typed or structural assertions. `agent/doctor` carries the weight: 41 files, 16,190 lines and about 58 s of test time. Eight audit cap tests account for 37.6 s of that, because they build 1,717 sessions on disk to check four scenarios. The other problems are repeated fixture-and-call tests, review-round labels in names and comments, a payload guard that misses one payload type, and leftover coverage-wave files in `events` and `diagnostic`.

### What was read

- **Read in full:** `doctor/audit_test.go`, `apilog_test.go`, `cancellation_test.go`, `cross_bucket_test.go`, `selector_test.go`, `testhelpers_test.go`, all five `watches*` files, `stable_delegate_*`, `mutations_parity_test.go`; `acpdelegate/fence_test.go`, `stop_wait_test.go`; `htmlapps/store_test.go`; `hostresources/resource_limits_test.go`; `memorypages/memory_index_render_test.go`; `command/expand_test.go`, `expand_capped_test.go`, `expand_fuzz_test.go`; every `events` test file; most of `diagnostic`.
- **Read in part:** `doctor` sessions, health, transcript, jobs, locate, tree, turnids, mutations, harnesses, audit_metrics and `dr2_build_report_fuzz`; `acpdelegate/controller_test.go`, `reconcile_test.go`; `envctx`.
- **Function lists only:** the remaining `memorypages` files; `doctor` transcript_window, schedules, fabrication, apilog_recompute, audit_finding and the other fuzz files.
- **Not opened beyond counts:** `codemodewire`, `activitybound`, `argrepair`, `command/expand_program_fuzz_test.go`, `acpdelegate/fuzz_decode_test.go`, `doctor` lifecycle, statedir, sessions_sharedroot and apilog_cache_write, `diagnostic` usagelimit and close_budget.

### Limits

- Nothing was run. Every removal below still needs its seeded mutation at PR time.
- Timings come from the existing `data/go/agent.test.json` measurement on a shared host. Use them for ranking.
- Net line counts are estimates.
- No product defect was found.

## Inventory

| Package | Files | Lines | Seconds (sum of top-level tests) | State |
|---|---|---|---|---|
| doctor | 41 | 16,190 | 58.0 | Good assertions; slow and repetitive |
| acpdelegate | 5 | 2,527 | 6.5 | Strong; one test waits out a real 5 s budget; mostly serial |
| memorypages (this slice) | 6 | 1,425 | 0.39 (whole package) | Healthy, all parallel |
| command | 6 | 1,034 | 0.09 | Healthy; simple cases could be a table |
| events | 8 | 957 | near 0 | Kind tables duplicated; guard has a gap |
| diagnostic | 8 | 941 | near 0 | Coverage-wave leftovers; keyword table runs only under the fuzz tag |
| hostresources | 1 | 604 | 0.28 | Healthy, all parallel |
| envctx | 4 | 583 | 0.02 | Healthy |
| htmlapps | 2 | 526 | 10.95 | Healthy; five tests are serial for no visible reason |
| codemodewire, activitybound, argrepair | 6 | 577 | near 0 | Counts only |

Tests and `t.Parallel()` calls in the larger serial files (the second number includes subtests):

| File | Tests | Parallel calls |
|---|---|---|
| doctor/audit_test.go | 63 | 6 |
| doctor/apilog_test.go | 41 | 2 |
| doctor/sessions_test.go | 35 | 4 |
| doctor/transcript_test.go | 29 | 7 |
| doctor/health_test.go | 25 | 9 |
| doctor/jobs_test.go | 20 | 1 |
| acpdelegate/fence_test.go | 18 | 0 |
| doctor/locate_test.go | 17 | 0 |
| doctor/cancellation_test.go | 15 | 0 |
| doctor/turnids_test.go | 14 | 0 |

## Findings

### 1. Eight audit cap tests build 1,717 sessions to check four scenarios (high, slow)

These tests take 37.6 s of the package's 58.0 s.

| Site in `doctor/audit_test.go` | Sessions | Scenario | Seconds |
|---|---|---|---|
| :1530 DoctorCommandCapped | 205 | reproducible refs over the cap | 3.71 |
| :1747 R9F3 | 205 | same | 3.52 |
| :2225 R14F2 | 201 | same | 5.59 |
| :1958 R11F3 | 202 | over the cap, 101 ids shared by two buckets | 3.38 |
| :2078 R12F2 | 202 | 200 reproducible plus 2 not (zero budget left) | 3.68 |
| :2174 R13F4 | 202 | same | 6.93 |
| :1856 R10F3 | 250 | 150 reproducible plus 100 not (shared budget) | 4.14 |
| :2313 SessionLocationsShareNonReproBudget | 250 | same, exact count | 6.63 |

**Plan.** Keep one test per scenario: over cap (201 sessions), shared ids (202), zero budget (202) and shared budget (250). That is 855 sessions. Give each survivor the strictest assertion from its group, and assert an exact 200 refs where :1530 only checks `<=`. Move omission-wording checks to direct tests of `joinSessionRefs` (`audit.go:1191`) and `formatNonReproSessions` (`audit.go:657`), which take slices and need no disk.

**Mutations to prove.** Remove the cap on `DoctorCommand`; count deduplicated ids instead of selectors; give non-reproducible sessions a full 200 budget; drop the omitted count at zero budget.

Estimate: -200 lines, and about half the sessions.

### 2. Doctor fixtures fsync every record (medium, slow)

`writeRichSession` (`doctor/testhelpers_test.go:104`) uses `transcript.NewWriter`, which syncs the header. Its writer keeps `SyncInterval` at 0, so `transcript/transcript.go:788` also syncs every `Record`. The cancellation tests write 200 turns this way (`doctor/cancellation_test.go:36`). `writeSessionsFixtureSession` (`doctor/sessions_test.go:44`) already uses `NewWriterNoSync`, but its records still sync.

Delegate fixtures have the same cost: `writeDelegateEventsPerLine` (`doctor/cancellation_test.go:305`) commits 200 batches, and `delegatestore` syncs each one (`internal/delegatestore/store.go:151`).

**Plan.** In the two transcript fixture writers, use `NewWriterNoSync` and set `w.SyncInterval = time.Hour`, as `session_attention_test.go:745` does. `Close` still syncs once if records were written. For the delegate fixture, write many events in fewer batches if the reader still sees one line per event; otherwise leave it, since `delegatestore` has no no-sync open.

This is cross-cutting: `_test.go` files across the repo mention `transcript.NewWriter` 261 times and the no-sync form 24 times. No doctor test in this slice asserts crash durability.

Estimate: +4 lines. The gain has not been measured.

### 3. Audit reproducibility tests repeat the same fixtures (medium, duplicate-tests)

All in `doctor/audit_test.go`:

- **One of two unsafe buckets selected, nothing reproducible:** :1335, :1397, :1677, :1815. :1677 is strictest (the command must be empty). The loop in :1335 and a branch in :1397 never execute when the command is empty, so they check nothing. Keep :1677 and move :1815's JSON-presence check into it.
- **Both hex buckets with `--since`:** :1159 and :1485 use the same fixture and :1159 asserts more. Keep :1159. Keep :1225, which takes the explicit-selector path.
- **Shared bare id:** :2025 (`--since`) and :2117 (explicit) differ only in selection path. Make them two rows.
- **Unsafe names:** :1050 already covers `a^b` and a percent expansion; :1776 repeats both classes. Fold it in. Keep :1273 as the explicit-selector row.
- **Keep both** :1020 and :1645. They reach different branches (unreadable versus audited).

**Mutations to prove.** Emit a command for an ambiguous bare id; accept `%` or `^` as safe; drop bucket context from the disclosure.

Estimate: -250 lines.

### 4. Review-round labels in audit test names and comments (medium, organization)

Thirteen tests in `doctor/audit_test.go` are named after review rounds: :1645, :1677, :1715, :1747, :1776, :1815, :1856, :1922, :1958, :2025, :2078, :2174, :2225. The file has 74 lines matching `round N` or `finding N`, and production `doctor/audit.go` has 40. `AGENTS.md` bans round labels in test names and puts review history in commit messages.

The same narration appears in `doctor/turnids_test.go:253-331` ("RED case", "fails on current code", which is no longer true), `doctor/transcript_test.go:443`, `doctor/sessions_test.go:398` and `command/expand_test.go:226,362,440`.

**Plan.** Do this after findings 1 and 3, so deleted tests are not renamed first. Name survivors by behavior, cut comments to the invariant, and trim `audit.go` in the same PR. Then split the 2,460-line file into parsing, evidence and run tests. Move the metric tests at :286 and :803 into `TestMetricSourceResolve` (`doctor/audit_metrics_test.go`).

Estimate: -150 lines.

### 5. The one-kind-per-payload guard misses a payload (medium, weak-oracle)

`TestEveryPayloadTypeMapsToExactlyOneKind` (`events/kind_of_test.go:13`) says every sealed payload has exactly one kind, but it parses only `eventdata.go`. `SessionActivityChangedData.eventKind` is declared in `events/session_activity.go:17`. The tagged completeness check (`events/eventdata_program_coverage_fuzz_test.go:32`) reads the same single file, and its table has no `SessionActivityChangedData` row. A duplicate kind bound outside `eventdata.go` would pass both.

**Plan.** Parse every non-test `.go` file in the package in both checks, and add the missing row.

**Mutation to prove.** Point `SessionActivityChangedData` at another payload's kind. The guard must fail.

Estimate: +10 lines.

### 6. Event kinds are tabled three times (medium, duplicate-tests)

- `events/events_test.go:62` has 36 rows. `events/eventdata_covtest_test.go:12` has 12 more, two of which repeat the main table.
- `events/eventdata_program_fuzz_test.go:49` has 61 rows under the `evenerfuzz` tag.
- Single-kind tests sit at `events_test.go:178,192,203`, `payloads_test.go:339`, `notes_events_test.go:5` and `session_activity_test.go:9`.
- `payloads_test.go:328` sets a struct field and reads it back, so it tests nothing in production.

**Plan.** Merge the unique covtest rows and the single-kind cases into `TestNewDerivesCorrectKind`. Carry over the covtest's check that `KindOf` agrees; the main table already checks that `New` preserves the payload. Delete `eventdata_covtest_test.go` and `notes_events_test.go`, and move `TestCovToolResultOutputImage` (:47) to `payloads_test.go` under a behavior name. Keep any payload assertions from the singles, including the physical and logical session check in `session_activity_test.go`. Delete `payloads_test.go:328`.

**Mutation to prove.** Swap the kind returned by one payload from each removed test.

Estimate: -90 lines.

### 7. `diagnostic` keeps coverage-wave files, and its keyword table runs only under the fuzz tag (medium, duplicate-tests)

- `diagnostic/cov_s5_diagnostic_test.go` repeats `diagnostic_test.go`. Its unique cases are trimming and lowercasing a source (:44) and the unknown-source fallback (:58).
- `diagnostic/package_union_fuzz_test.go` ignores its fuzz input and calls 25 ordinary tests. It claims to replay every scenario but omits `TestClassifyEncryptedContentAsProvider` and `TestFromError_SignInRequired_IsSignInFailure`.
- `diagnostic/diagnostic_program_fuzz_test.go` holds a 25-message keyword table indexed by one byte. In the untagged tests I read, `must use provider/model`, `no model:`, `quota`, `invalid_grant` and `token endpoint` have no case.
- `diagnostic/diagnostic_test.go` has 22 tests, mostly one case each.

**Plan.** Move the keyword and override tables into an untagged table test asserting `Source`. Fold the single cases into `Classify`, `FromError` and `FromFields` tables. Delete the `cov_s5` and package-union files together, since the second calls the first, and remove `scripts/fuzz/fuzz-targets.txt:169`. If the program fuzz target goes too, remove line 167. Keep `FuzzDiagnosticClassification`.

`FuzzPackageUnion` is also registered for six root-module packages (`fuzz-targets.txt:501-506`). I did not open those.

**Mutations to prove.** Remove each keyword in turn; stop trimming the source; return the zero value for an unknown source.

Estimate: -250 lines.

### 8. Doctor report tests rebuild one fixture to check one field each (medium, duplicate-tests)

- **Sessions:** eight tests build the same three-session fixture and call `ListSessions` with empty options: `doctor/sessions_test.go:179,209,230,253,338,439,452,510`.
- **Health:** eight tests rebuild a fixture of about 20 turns and call `TranscriptHealth`: `doctor/health_test.go:267,301,319,419,433,447,465,490`. Each takes about 0.13-0.17 s.
- **Watches:** six tests call `Watches` with empty options on one fixture: `doctor/watches_test.go:116,140,155,176,198,229`.

**Plan.** Build once and call once per group, then keep each existing check as a named subtest. No assertion is removed. Watch filter tests keep their own calls.

Estimate: -150 lines, and 14 fewer session or health fixture builds.

### 9. Cancellation tests are one shape written many times (medium, duplicate-tests)

In `doctor/cancellation_test.go`, the tests at :36, :46, :60, :77, :92, :221, :233, :249, :262 and :273 each build a fixture, call a reader with `cancelMidRead(20)` and check `context.Canceled`. `doctor/sessions_test.go:763` is another. The seven slowest cancellation tests cost about 8.65 s, mostly fixture writes (finding 2).

**Plan.** Use one table with a fixture function and a reader function per row. Every row stays, because each covers a different reader loop. Keep :157 and :178 separate and serial, since they replace `delegateJournalRead`.

**Mutation to prove.** Remove the context check from each reader loop in turn; only its row should fail.

Estimate: -80 lines.

### 10. One ACP stop test waits out a real 5-second budget (medium, slow)

`TestStopFollowupRunClosesResumability` (`acpdelegate/stop_wait_test.go`, case "vendor never answers the cancel") takes 5.10 s because it waits for `acpStopBudget` (`acpdelegate/fence.go:27`, used at :335). The behavior matters: the budget lapses, then the child is closed.

**Plan.** Run that case in a `testing/synctest` bubble so the budget lapses on a fake clock. 57 test files under `agent`, `cmd`, `server` and `internal` already use it, and it needs no production change. Confirm the controller's goroutines all exit within the bubble. If they do not, keep the real wait and make the test parallel.

**Mutation to prove.** Remove the close after the budget lapses.

Estimate: +5 lines.

### 11. Serial tests with no stated reason (medium, slow)

`docs/developing-evener/testing.md` asks agent tests to start with `t.Parallel()` unless they touch process-wide state, and to say why when they do not.

- **acpdelegate:** 30 of 32 tests are serial. `controllerOptions` (`controller_test.go:130`) gives each its own directories, and I saw no package state changed in the files I read.
- **htmlapps:** `store_test.go:69,92,146,366,413` are serial and set no environment or directory. `TestPublishImmutable` (`t.Setenv`) and the `t.Chdir` prune test must stay serial.
- **doctor:** most files are serial. Tests that replace a package variable must stay so: `globProjectBuckets`, `doctorUserHomeDir`, `openDoctorTranscriptFile`, `decodeDoctorTranscriptEntry`, `sessionRowTranscriptTailBytes`, `delegateJournalRead`, `legacyFailureScanMaxBytes`, `scanLegacyFailuresJournal`, `pairToolResultsFor`. Harness tests use `t.Setenv`.

**Plan.** Add `t.Parallel()` file by file and a one-line reason where a test stays serial. Go finishes serial tests before resuming parallel ones, so the variable swaps stay safe. Run each package under the race detector in CI.

Raise the 2 s waits at `controller_test.go:492,505` and `fence_test.go:937` to the 10 s used elsewhere, because more parallel load makes them likelier to flake.

Estimate: +150 lines.

### 12. API health and runbook parsing cases should be tables (low, duplicate-tests)

- `doctor/apilog_test.go:1187,1244,1271,1298,1334` vary turn count, recorded count, log-file presence and a failure turn, then check status. Fold them into one table and keep all five rows.
- `doctor/apilog_test.go:1156` runs the full reader for two quota statuses that `TestClassifyAPIErrorClass_AllBranches` (:1424) already classifies. `TestAPIHealthVerdict` (:940) covers the wiring for other classes. Move one quota row there and delete :1156.
- `doctor/audit_test.go:145,152,159,241,264` have the same shape as the table at :2379. Fold them in and drop the message matches at :198-205 and :255.

**Mutations to prove.** Treat a missing log as healthy; ignore failure turns; classify quota as a rate limit; accept a missing category.

Estimate: -130 lines.

### 13. Shared doctor helpers live in topical test files (low, organization)

`doctor/testhelpers_test.go` exists, but widely used helpers are elsewhere: `writeSession`, `stateHomeBucket` and the id constants (`locate_test.go:13-32`), `sidC` (`turnids_test.go:18`), `writeJobsEvents` (`watches_test.go:14`), `newSessionsTestSID` (`sessions_test.go:30`), content builders (`transcript_test.go:17-47`), attempt builders (`apilog_test.go:23-83`) and `jobStartedAt` (`jobs_test.go:26`). The testing guide says helpers used by a second file belong in the helpers file.

Raw-append blocks at `apilog_test.go:395-404,422-431`, around `sessions_test.go:997`, and around `jobs_test.go:477,562` repeat `appendRawLine` (`testhelpers_test.go:62`).

**Plan.** Move the helpers without changing them, and call `appendRawLine` in the five blocks. Add no new abstraction.

Estimate: -40 lines.

### 14. Doctor tests match human-readable wording (low, weak-oracle)

Sites in `doctor/audit_test.go`: :1383, :1429, :1704, :1735, :1762, :1945, :1995-1999, :2098-2107, :2208-2213, :2238-2244. Others: `jobs_test.go:157,240,254`, `watches_test.go:229,247`, `watches_target_job_test.go` (render test), `mutations_test.go` (render tests), `turnids_test.go:207,243`, `apilog_test.go:824-861`.

:2244 checks that a clause production no longer emits is absent, so it cannot catch a differently worded double count.

**Plan.** Follow the existing copy-assertion ratchet. For audit evidence, assert `SessionLocations`, ref counts and an empty or non-empty command. For renderers, assert that ids, refs and counts appear. `watches_test.go:276` already does this well by comparing two renderings.

Estimate: -40 lines.

### 15. Smaller folds (low, duplicate-tests)

- `doctor/locate_test.go:34,70,87` share a fixture and call, and :34 already checks the exact jobs path that :87 checks. :178 covers the ref case in :124.
- `doctor/transcript_test.go:503,519,540` share a fixture and differ by text limit. :362 and :451 differ by one JSON key; keep both as rows, because the old key must still be read.
- `doctor/transcript_test.go:269,316` discard the returned error. Check it.
- `doctor/watches_target_job_test.go`, `watches_receiver_test.go` and `watches_end_notice_test.go` are small same-topic files (392 lines together). They could join `watches_test.go`.
- `hostresources/resource_limits_test.go:170,203,218` inline the body of `assertResourceCapsUnknown` (:123). Call it.
- `command/expand_test.go:52-130` has seven tests that differ only in template, arguments and result. Make one table.

Estimate: -150 lines.

### 16. Fuzz helper names carry a lane label (low, organization)

`doctor/dr2_build_report_fuzz_test.go` prefixes its identifiers `dr2_`, and says so to avoid clashes "with parallel same-package lanes" (:31-33). `fuzz_ar_render_transcript_test.go` has the same kind of prefix. The content is good: `FuzzDr2BuildWatchReport` (:178) compares production with an independent multi-pass build and checks counter invariants.

**Plan.** Rename the files, targets and helpers by behavior, with `scripts/fuzz/fuzz-targets.txt:394,395,420` in the same PR. Check for stored corpora keyed by target name first. Do this only when the files are touched for another reason.

Estimate: 0 lines.

## Healthy areas to copy

- `acpdelegate/fence_test.go`: refusals checked by typed code.
- `hostresources/resource_limits_test.go`: real parsing over injected host files, all parallel.
- `doctor/watches_singlepass_test.go`: comparison against an independent build over permuted journals.
- `memorypages`: small, parallel, and strong on migration races.
- `doctor/cross_bucket_test.go` and `htmlapps/store_test.go`.

## Recommended sequence

1. **Payload guard** (5). Small, and closes a real gap.
2. **Fixture sync** (2). Two helpers, no assertion changes. Measure before and after.
3. **Audit tests** (1, then 3, then 4). One file, so keep these in order.
4. **`events` and `diagnostic` cleanup** (6, 7), with the fuzz registry rows.
5. **Doctor folds** (8, 9, 12, 15), then helper moves (13).
6. **ACP stop budget** (10), then parallelism (11) once the folds have settled.
7. **Wording and names** (14, 16) as the files are touched.

Estimated net: about -1,110 lines. The estimates for 3, 4 and 14 overlap, so expect somewhat less.
