# Test suite cleanup roadmap

Built from the 1,734 findings in this directory. Read `SYNTHESIS.md` for why. This file says what to do, in what order, and how to prove each step.

> **2026-12-26 applicability note:** Commit `c3d6dce395` (#9682, 2026-12-25) removed the React Native Android app (`mobile-native/`), its test suite, and its CI lane after this audit was drafted. Original item IDs, lane tables, and line estimates below are preserved unchanged so references from #9699, #9700, and `stage1-log/` stay stable:
> - **Superseded by #9682:** **Lane 17** (`CL-03`, `CL-04`, `CL-11`, `CL-12`, `CL-13`, `CL-27` through `CL-39`, `CL-46`), **`CL-09`**, **`CV-05`**, and **Decision 8** (`CL-03` and `CL-04a` landed before removal; see `stage1-log/client-fixes.md`). Do not schedule `mobile-native/` work from "Recommended cutoff".
> - **Recheck mixed items against surviving code:** **`CL-15a`**, **`WB-04a`**, **`XT-02`**, and **`XT-03`** (and any surviving `appwire-client/typescript` or `web/` follow-up in `CL-27`, `CL-35b`, or `CL-36`; `CL-05` and `CL-06` already landed in `stage1-log/client-fixes.md`) cite deleted `mobile-native/` paths alongside surviving `appwire-client/typescript` or `cmd/evener-hub/frontend` files — scope them to the surviving trees and re-verify cases rather than porting from deleted `mobile-native/` suites.

## Summary

- **Size.** 330 items, at least 701 PRs at review size. Item estimates add up to -218,682 lines. That includes retiring the prompt-arm harness (PE-01, -2,200) and porting the hub deploy harness (PE-02, -100), which the synthesis leaves out of its -218,100 and -210,000. The synthesis also removes about 5,000 lines of double counting, so plan on **about -210,000 as a ceiling**.
- **Wave 0** fixes defects and checks that cannot fail, turns on coverage reporting, then deletes tests shown to add nothing: -52,420.
- **Wave 1** finishes the shared kits, then folds copied tests into tables: -162,454. This is most of the lines and most of the work.
- **Wave 2** moves, splits and renames files, and rebaselines the timing budget: -3,808.
- **Waiting on Jesse:** items and marked PRs worth -8,910 are gated. WB-17 (-1,155) is partly gated on top of that. Nothing else in Wave 0 waits.

My view: Wave 0 is worth doing in full. After that, do the largest folds and only the kits they need. "Recommended cutoff" below lists which.

## Recommended cutoff

Doing all 330 items means at least 701 PRs, which is too much process for the return. I would sort them like this:

| Group | Items | PRs (at least) | Net lines | Lines per PR |
|---|--:|--:|--:|--:|
| Do now | 105 | 147 | -52,420 | 357 |
| Do next | 115 | 355 | -127,738 | 360 |
| Only when already in the file | 110 | 199 | -38,524 | 194 |

A script computed these from the item tables below. An item that says "several PRs" counts as one.

- **Do now:** all of Wave 0 (for `CL-08`, the initial `CL-08a` non-transcript nightly matrix; `CL-08b`'s transcript entries follow `CL-44`). Its gated items and PRs wait for their answer.
- **Do next:** the 98 Wave 1 folds worth 300 net lines or more per PR, the 14 kits and smaller items they depend on, and three that finish Wave 0: CV-06 (tests for uncovered behavior), FZ-02 (fuzz housekeeping) and CI-13 (timing budget).
- **Only when already in the file:** the rest. Do one when you are changing that file for another reason, and check its dependencies first. Skipping them all gives up 38,524 lines of possible savings.

Nothing in the first two groups names an item in the third as a dependency. CI-13 runs after whichever folds you do. **This cutoff drops 199 PRs and still leaves 502.** Folds were sized at about 450 lines per PR, so 300 filters only the small ones. For a much shorter plan, do Wave 0, then take one "do next" fold per lane and stop when the next one is not worth a review.

**Do next, folds:** AP-G1, AP-G2, AP-G3, AP-G4, AP-G5, AP-G6, AP-G7, AP-G8, AP-G9, AP-G10, AP-G11, AP-G12, AS-16, AS-17, AS-23, AS-24, AS-25, AS-29, AS-30, AS-31, AS-33, AS-34, AS-35, AS-37, AS-38, AS-39, AS-41, AS-42, HB-18, HB-19, HB-20, HB-21, HB-17, HB-24, HB-25, HB-26, HB-27, HB-28, HB-33, HB-36, HB-37, HB-38, HB-39, GO-D1, GO-D2, GO-D6, GO-D7, GO-D8, GO-D11, GO-D12, GO-E1, GO-E2, GO-E3, GO-E5, GO-E6, GO-E7, GO-E8, GO-E10, GO-E11, GO-F1, GO-F3, GO-F4, GO-F7, GO-G2, GO-G4, GO-G5, GO-G6, GO-G7, GO-G8, DT-01, DT-02, GO-G11, CL-16, CL-18, CL-20, CL-22, WB-04, WB-05, WB-06, WB-07, WB-10, WB-11, WB-12, WB-13, WB-14, WB-15, WB-16, WB-17, CL-27, CL-28, CL-31, CL-32, CL-33, CL-34, CL-35, CL-36, CL-37, CL-38.

**Do next, needed by those folds:** AP-H1, AS-28, AS-07, HB-15, GO-G1, KT-01, CL-10, XT-01, WB-08, WB-09 *(historical native prerequisites `CL-09`, `CL-11`, `CL-12`, `CL-13` are superseded by #9682)*.

**Do next, finishing Wave 0:** CV-06, FZ-02, CI-13.

**Only when already in the file, Wave 1:** AP-B1, AP-B2, KT-05, KT-06, AP-I1, XL-02, AS-06, AS-18, AS-19, AS-21, AS-22, AS-20, AS-05, AS-26, AS-27, AS-32, AS-36, AS-40, AS-43, HB-16, HB-22, HB-23, HB-29, HB-30, HB-31, HB-32, HB-34, HB-35, HB-40, HB-41, XL-05, GO-D3, GO-D4, GO-D5, GO-D9, GO-D10, XL-03, GO-C3, GO-E4, GO-C2, GO-E9, GO-E13, GO-C4, XL-01, GO-F2, GO-F5, GO-F6, GO-F8, XL-07, GO-C1, GO-G3, GO-G9, GO-G10, KT-09, KT-08, KT-07, KT-02, KT-03, KT-04, KT-10, CL-15, CL-17, CL-19, CL-21, CL-23, CL-24, CL-25, XT-03, XL-04, XL-06, XT-02, CL-29, CL-30, CL-39, CL-46, CL-14, CL-45, CL-40, CL-41, CL-42, CL-43.

**Only when already in the file, Wave 2:** MV-06, AP-J1, AP-J2, MV-01, MV-03, MV-09, AP-F5, AP-K1, HB-42, HB-43, HB-44, MV-02, MV-07, MV-08, GO-E12, GO-F9, MV-04, MV-05, MV-10, WB-18, LY-05, WB-19, CL-44 (followed by CL-08b for nightly transcript classes), DOC-02, DOC-01, LY-02, LY-04, LY-01, LY-03.

### Start here

Each row can start now, in the order written:

| Item | Why first |
|---|---|
| DF-01 | Two fixtures fail on macOS behind a symlinked temporary directory, which blocks a macOS job |
| CL-02, CL-03, CL-04, then CL-05 | Client live-frame fixtures skip the version rule. CL-05 follows a lead that the hub's "live updates unavailable" warning is lost |
| GO-A1 | A test signals process group 9999 on the host |
| CI-01 | One line gives Vitest its four cores |
| CI-02 | The real bubblewrap tests are skipped in CI |
| CV-01 to CV-03 | The "before" number that every deletion needs |
| HB-07, HB-08, GO-B5 | About 372 real hub checks are hidden behind fuzz selectors that `make test` skips |
| HB-01 to HB-06, GO-A2 to GO-A9, AS-01 to AS-04, AP-A1 to AP-A4 | Checks that cannot fail. They are the survivors for later deletions |

### Wave totals

| Wave | Items | PRs (at least) | Net lines |
|---|--:|--:|--:|
| Wave 0. Defects, honest numbers, and deletions | 105 | 147 | -52,420 |
| Wave 1. Kits, adoption and folds | 195 | 501 | -162,454 |
| Wave 2. Moves, splits and docs | 30 | 53 | -3,808 |

Inside Wave 0, repairs and CI come to -3,634 and deletions to -48,786.

## How every PR runs

Items name a recipe. The recipe applies in full, so items only list what is specific to them.

**All recipes**
1. Rebase and re-count the findings. Line numbers are from commit `e07fce9ff7`.
2. Record before: `scripts/ops/test-inventory.sh go <dir>` (it also has TypeScript modes; for Swift, compare sorted test names) and package coverage on the ordinary track.
3. Do the work. Never change an assertion and its setup in the same commit.
4. Record after, and run `scripts/ops/test-inventory.sh diff before.txt after.txt`. The PR body lists every name that went away with its survivor (for Go table folds, `go test -list` reports top-level `Test*` functions only, so map each removed top-level test to its surviving `TestTable/<row>` subtest).
5. Apply the item's seeded mutations one at a time and paste the failing test names. Restore with file-scoped `git restore`.
6. If a mutation does not fail the named survivor, the removal stops. Strengthen the survivor first.

| Recipe | Used for | Adds |
|---|---|---|
| **R** Repair | Weak checks, CI, coverage | Red first: the seeded bug must pass today and fail after. If a stronger check fails on current code, that is a product bug: report it and fix it separately. |
| **D** Delete | Bulk deletions | Port the named unique checks first, in their own commit. Then delete the files and every registry row in one PR. Compare coverage on both tracks: ordinary tests and seed replay. A drop needs a reason per block. When a fuzz target goes, delete its committed corpus, `testdata/fuzz/<Target>`, in the same PR. |
| **K** Kit | Shared helpers | No assertion changes and an empty inventory diff. Seed one bug per converted file: the same tests fail before and after. The PR must delete more than it adds, over at least three real callers. |
| **F** Fold | Tables | Every old case stays as a named row. Keep the `test-inventory.sh` diff for top-level names, and in Go (where `go test -list` omits `t.Run` subtests) include an explicit mapping from each removed top-level `Test*` name to its surviving `TestTable/<row>` subtest. One mutation per folded branch, and only its row fails. Look-alikes under "Keep separate" stay apart. |
| **M** Move | Splits, renames, docs | Whole-test moves only. The union of names is unchanged. `git grep` the old file name and fix the hits. |

Go removals can use `go run ./cmd/evener-dev/bin dev test-redundancy` (`cover`, `mutate`, `proof`). TypeScript, Python and Swift mutations are applied by hand.

**Sizing.** Folds and kits are cut at about 450 net lines per PR, which I take as roughly 800 changed lines. Bulk deletions and pure moves are exempt. Where a row says "split by file", one finding is bigger than one PR.

**Registries.** Items list only the entries they may touch; no line means none found.
- `scripts/fuzz/fuzz-targets.txt`: remove the row in the PR that removes the target, and run `make fuzz-gap-check`. The two Linux-only rows live in `run-fuzz.sh`. **The names in an item are every registered target in the files it cites, not a removal list.** Remove a target only if the finding's plan says so, and never one the finding names as a survivor.
- `scripts/coverage/coverage-floors.txt`: lowering a row is a hand edit. The floor is a report and never blocks a PR.
- `testing-budget.json`: package rows are rebaselined once, in CI-13. Edit the per-test ceilings when a named test is renamed or removed.
- `HubIntegrationRun` in `internal/devtool/gatesurface/gatesurface.go` names hub tests. Run `make generate` after editing it.
- **Ratchet allowlists.** The copy-phrase ratchet was deleted in #7420, so there is no list to shrink. What I found that still names test files by path is `.gitleaks.toml`, plus marker lists inside individual audit tests.

**Docs.** "Files that name these tests" are found by search. Edit them only if the name they cite changes. No line means none.

**Finding ids.** Tables give the slice and the numbers, so "`hub-app-rpc` 11" is `hub-app-rpc-11`. Proof text sometimes uses the area report's short form: `root-rest-2-1` is `hub-root-rest-2-1`, and `S1-1` is `web-stores-1-1` (keys in `areas/web.md` and `areas/agent-package.md`). "Step 12" in a hub, web or client item means HB-12, WB-12 or CL-12. Full evidence is in `verified/`.

**File lists** show the most-cited files first and stop at eight. They include cited production files, which mostly do not change. In web rows, `web/` means `cmd/evener-hub/frontend/src/`.

## Lanes

Items in a lane touch the same files, so they merge in the order shown. Different lanes can run in parallel, except where the last column says to check for shared test files.

| Lane | Merge order | Net | Check against lanes |
|---|---|--:|---|
| 1. Defects | DF-01, DF-02, GO-H2, DF-03 | +81 | none |
| 2. CI and gates | CI-01, CI-02, CI-04, CI-05, CI-03, CI-06, CI-08, CI-10, CI-09, CI-07, CI-11, CI-12, HB-45, CI-13, MV-06 | +241 | 4 |
| 3. Coverage | CV-01, CV-02, CV-03, CV-04, CV-05, CV-07, CV-06 | +285 | none |
| 4. Agent core | AP-A1, AP-A2, AP-A3, AP-A4, AP-D2, AP-D3, AP-D1, AP-D4, AP-D5, AP-C1, AP-C2, AP-E2, AP-F1, AP-F2, AP-F3, AP-E1, AP-F4, AP-H1, AP-B1, AP-B2, KT-05, KT-06, AP-G1, AP-G2, AP-G3, AP-G4, AP-G5, AP-G6, AP-G7, AP-G8, AP-G9, AP-G10, AP-G11, AP-G12, AP-I1, XL-02, AP-J1, AP-J2, MV-01, MV-03, MV-09, AP-F5, AP-K1 | -58,591 | 2, 7, 14, 20 |
| 5. Agent: execenv and sandbox | AS-03, AS-08, AS-09, AS-06, AS-16, AS-17, AS-18, AS-19, AS-21, AS-22, AS-23, AS-24, AS-20 | -7,025 | 7, 14 |
| 6. Agent: MCP, OAuth, code mode | AS-02, AS-05, AS-15, AS-25, AS-26, AS-27, AS-28, AS-29, AS-30, AS-31 | -5,724 | 7, 14 |
| 7. Agent: internal and other subpackages | AS-01, AS-04, AS-10, AS-11, AS-12, AS-13, AS-14, FZ-01, AS-07, AS-32, AS-33, AS-34, AS-35, AS-36, AS-37, AS-38, AS-39, AS-40, AS-41, AS-42, AS-43 | -17,214 | 4, 5, 6, 14 |
| 8. Hub root | HB-01, HB-02, HB-03, HB-06, HB-10, HB-11, HB-13, HB-14, HB-46, HB-15, HB-16, HB-18, HB-19, HB-20, HB-21, HB-22, HB-23, HB-17, HB-24, HB-25, HB-26, HB-27, HB-28, HB-29, HB-30, HB-31, HB-32, HB-33, HB-34, HB-35, HB-40, HB-41, XL-05, HB-42, HB-43, HB-44, MV-02, MV-07, MV-08 | -21,697 | 9, 12, 14 |
| 9. Hub internal packages | HB-04, HB-05, HB-08, HB-07, HB-09, HB-12, HB-36, HB-37, HB-38, HB-39 | -6,302 | 8 |
| 10. AppWire and server | GO-A3, GO-A6, GO-A7, GO-B2, GO-D1, GO-D2, GO-D3, GO-D4, GO-D5, GO-D6, GO-D7, GO-D8, GO-D9, GO-D10, GO-D11, GO-D12, XL-03 | -9,055 | 14 |
| 11. llm | GO-A2, GO-A8, GO-B1, GO-C3, GO-E1, GO-E2, GO-E3, GO-E4, GO-E5, GO-E6, GO-E7, GO-C2, GO-E8, GO-E9, GO-E10, GO-E11, GO-E13, GO-E12 | -7,391 | none |
| 12. evener CLI and daemon | GO-A4, GO-B4, GO-C4, GO-F1, XL-01, GO-F2, GO-F3, GO-F4, GO-F5, GO-F6, GO-F7, GO-F8, XL-07, GO-F9 | -6,311 | 8, 14 |
| 13. Go tools, plugins, root scripts | GO-A1, GO-A5, GO-A9, GO-B3, GO-B5, GO-B6, GO-B7, GO-B8, GO-B9, GO-B10, GO-B11, GO-B12, GO-B13, GO-C1, GO-G1, GO-G2, GO-G3, GO-G4, GO-G5, GO-G6, GO-G7, GO-G8, DT-01, DT-02, GO-G9, GO-G10, GO-G11, FZ-02, MV-04, MV-05, MV-10 | -15,300 | 14 |
| 14. Shared Go kits | KT-01, KT-09, KT-08, KT-07, KT-02, KT-03, KT-04, KT-10 | -9,020 | 4, 5, 6, 7, 8, 10, 12, 13 |
| 15. Shared client (TypeScript) | CL-02, CL-05, CL-06, CL-26, CL-09 *(superseded by #9682)*, CL-10, XT-01, CL-15, CL-16, CL-17, CL-18, CL-19, CL-20, CL-21, CL-22, CL-23, CL-24, CL-25, XT-03 | -8,457 | 16, 17 |
| 16. Web | WB-01, WB-02, WB-03, WB-04, WB-05, WB-06, WB-07, WB-08, WB-09, WB-10, WB-11, WB-12, WB-13, WB-14, WB-15, WB-16, WB-17, XL-04, XL-06, XT-02, WB-18, LY-05, WB-19 | -30,051 | 15 |
| 17. Native *(superseded by #9682)* | CL-03, CL-04, CL-11, CL-12, CL-13, CL-27, CL-28, CL-29, CL-30, CL-31, CL-32, CL-33, CL-34, CL-35, CL-36, CL-37, CL-38, CL-39, CL-46 | -10,271 | 15 |
| 18. iOS | CL-07, CL-08a, CL-14, CL-45, CL-40, CL-41, CL-42, CL-43, CL-44, CL-08b | -643 | none |
| 19. Docs and scripts | AU-01, GO-H1, PE-01, PE-02, DOC-02, DOC-01 | -3,107 | none |
| 20. Layout sweep | LY-02, LY-04, LY-01, LY-03 | -3,130 | 4 |

Four rules hold the lanes together:

- **Lane 14 follows the others.** KT-02, KT-03 and KT-10 touch files in every Go lane. Convert a package only when its Wave 0 deletions are in and no fold is open on the same file.
- **Coverage before bulk deletion.** CV-03 lands before every Wave 0 deletion of about 300 lines or more, so each has a recorded "before". GO-B8 and PE-01 are exempt: they remove tooling and its own tests. The smaller deletions HB-14, GO-B5 and PE-02 do not wait for it either; their PRs still record a before and after.
- **Replay targets go before the `cov_*` files** they call by name, and unique checks are ported before either.
- **History comments are riders.** AP-J2, HB-43 and WB-19 go in PRs that already open the file.

### Survivors that another item deletes

These are the places where two correct deletions would together lose a behavior:

| Hazard | Rule |
|---|---|
| `TestWebSocketReceiveCloseModes` | Keep it. Two findings each named the other's copy as survivor. |
| `TestLive_Session_RealSuperpowersPlugin` | Delete it in the same PR as `plugin_real_test.go` (AP-F2), or the build breaks. |
| Agent `cov_*` survivors listed in `areas/agent-package.md` | Rename them to domain names before pruning the files around them. |
| The two jobstore program files | One PR (AS-10). One uses four doubles from the other. |
| `appsource` selector row in `fuzz-targets.txt` | Keep it until the new JSON decoder target is registered (HB-07). |
| `cmd/evener` coverage files from both CLI slices | Delete together (GO-B4). They share `exactServe*`. |
| Twelve native merge tests | Port to the package table before deleting (CL-27). |
| `transcript` and `task` twins in package `agent` | AP-F1 deletes twins and ports what is unique. MV-01 moves only what is left. |

### Fuzz rows listed by two items

One item owns each row below: it removes or converts the target, its registry row and its `testdata/fuzz/<Target>` directory. The other item leaves the target alone.

| Target | Owner | Also cited by |
|---|---|---|
| `FuzzEvalLifecycleProgram` | AP-D5, which lands first | AP-F3 |
| `FuzzCmdutilScenarioReplay` | GO-B3 | GO-G6 |
| `FuzzCmdutilCoverage` (same file as the row above) | GO-G6, which moves its asserted cases first | GO-B3 |
| `FuzzSessionMetaPersistence`, `FuzzTaskStorePersistence`, `FuzzTranscriptWriterPersistence` | AS-14 | FZ-01 |
| `FuzzJobManagerErrorRecoveryProgram` | AP-D1 | AP-C2 |
| `FuzzCovJobShellSeed100` | AP-D4, whose finding deletes the target. AP-D1 only trims what it calls | AP-D1 |
| `FuzzSessionGoTailCoverage`, `FuzzSessionQueueLifecycleProgram` | AP-D2 | AP-C1, AP-J2 |
| `FuzzStoolCommunicationDispatch`, `FuzzStwebRegistrationEgress` | AP-D5 | AP-C1 |
| `FuzzSessionToolsAuxExact` | AP-D4 | AP-A4, AP-C1 |
| `FuzzSessionInitSeed100Exact` | AP-D2, after AP-A4 | AP-A4 |
| `FuzzInstallScript` | GO-B13 deletes it, so MV-05 has no target to move | MV-05 |

For any other shared name, the Wave 0 deletion owns the row. A later item that says "only if a target goes" does nothing if it is already gone.

## Wave 0. Defects, honest numbers, and deletions

Repairs come first in each lane, because later deletions name them as survivors.

### Wave 0, lane 1: Defects

#### DF-01. Compare physical paths in two macOS-failing fixtures

Lane 1. Net +15 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. The `measured-failures-1` fix ships as a separate change. What is left here is comparing physical paths in the two fixtures that fail on macOS (`FuzzStatefulSessionToolsProgram` and `TestHubRPCThreadStartWithFileDeliversInitialTurnAndServesScratchDoc`).
- **Proof:** Red first: both fixtures fail with `TMPDIR` behind a symlink and pass after.
- **Shares test files with other lanes:** CV-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DF-01 | `measured-failures` 1 | +15 | The two fixtures named above |

#### DF-02. Round timings on one clock, and the voice question flake

Lane 1. Net +25 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Issue 9130: use the session clock on both sides and move `TestRoundTimings_Emitted` into package `agent`. Issue 9243: diagnose first, and write down the cause before changing the test. Two PRs. Largest pieces: Round timings mix the session clock with time.Since, which is why issue 9130 flakes; The voice question E2E reads state once after an event that may not promise it (issue 9243).
- **Proof:** Drop one phase from the subtraction: the phase-sum check fails. For the voice test, hold the promised state back: it fails every time.
- **Docs:** files that name these tests: `docs/product/voice.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DF-02 | `x-determinism` 5, 6 | +25 | `agent/`: session_model_call.go, round_timings_test; `cmd/evener-hub/`: e2e_voice_questions_test |

#### GO-H2. Disposable hub without network

Lane 1. Net +1 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Rate-limit script help is cut mid-sentence and comments name moved script paths; The disposable web hub promises no network but clones two GitHub marketplaces at startup.
- **Proof:** Remove the `hub.toml` write; the recipe test must fail. Write the file only when absent, because a shared run directory can hold a live hub's config.
- **Docs:** files that name these tests: `test/scenarios/evener-doctor-forensics.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-H2 | `scripts-docs-python` 12, 15 | +1 | `scripts/e2e/`: e2e-webui-turn-controls.sh, e2e-ratelimited-provider.sh; `test/e2e/fake429/`: hub.toml; `scripts/lib/`: e2e-lib.sh; `cmd/evener-hub/`: config.go, main_background.go; `internal/plugins/`: seed.go, marketplaces.go (+4 more) |

#### DF-03. Find out whether a client can reach a closed session

Lane 1. Net +40 over 1 PR. Risk: low. Gate: none. Depends on: GO-A6.

- **Steps:** Recipe R. Read-only trace first. Test wrappers refuse on a closed session and the shipped handlers do not. If no client path exists, close the finding with the trace. If one exists, bring Jesse the behavior choice. After GO-A6.
- **Proof:** If reachable: a red test through the shipped handler for start, queue and drain on a closed session.
- **Docs:** files that name these tests: `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** GO-A6, GO-A7.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DF-03 | `server-appwire-internalapp-3` 2 | +40 | `agent/`: session_client_mutation_input.go; `server/`: appwire_server_test, appwire_mutation_test_helpers_test |

### Wave 0, lane 2: CI and gates

#### CI-01. Give Vitest all four cores

Lane 2. Net +6 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Set `LOAD_AWARE_LOAD1: "0"` on the `web-unit` step, as the Go lane already does at `ci.yml:910`. Fix the sentence in `testing.md`. If the row nears its failure limit, bring the budget change to the same PR.
- **Proof:** The Vitest worker count in the `web-unit` log reads 4. Read the `web` budget row over several runs.
- **Docs:** `testing.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-01 | `x-runtime` 1 | +6 | `.github/workflows/`: ci.yml; `scripts/lib/`: gate-budgets.sh, load-aware-workers.sh; `cmd/evener-hub/frontend/`: package.json |

#### CI-02. Run the real bubblewrap tests

Lane 2. Net +15 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Extend the existing `"Sandbox regressions that need a real bwrap"` step in `tests / root-repo` (`ci.yml`, `matrix.scope == 'root-repo'`, which already provisions enforcing bwrap) to run `agent/sandbox`, `agent/execenv` and `agent/internal/hooks` without `-short`, retaining its JSON `pass`-event assertions across the required cases (`TestBwrapProbeLeavesNoAdoptedChild`, `TestBwrapWorkspaceGitDirStays`, `TestBwrapConfinesAndMasks`, `TestEscapeNetOff`, etc.) so a skipped or missing test fails the job. Check the pid count in `escape_test.go`, which is only printed today.
- **Proof:** Drop the credential mask: `TestBwrapConfinesAndMasks` fails. Drop `--unshare-net`: `TestEscapeNetOff` fails. Remove bwrap from the runner: the step's `pass`-event check fails instead of skipping.
- **Docs:** `testing.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-02 | `x-never-run` 1 | +15 | `.github/workflows/`: ci.yml; `agent/sandbox/`: bwrap_integration_test, escape_test, reroot_integration_test, contract_backend_test, backend_test; `agent/execenv/`: sandbox_wrap_test; `agent/internal/hooks/`: sandbox_test; `scripts/gate/`: run-module-tests.sh |

#### CI-04. Stop one benchmark walk from running agent lanes on web-only PRs

Lane 2. Net +15 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Finding `package-boundaries-root-6`. Ignore whole-tree walks inside `Benchmark` functions in the lane classifier, and update the rule in `testing.md`.
- **Proof:** A new `plan_test.go` case: a change to `appwire-client/typescript` alone reaches no agent package. It fails before the fix.
- **Docs:** `testing.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-04 | `package-boundaries-root` 6 | +15 | `cmd/evener-cilanes/`: workspace.go, plan_test; `agent/execenv/`: gitignore_perf_test |

#### CI-05. Split `lint-golangci` into two cells

Lane 2. Net +45 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Linux and AppWire in one cell, darwin in the other. Print a time per pass. Limit `lint-eval` to packages that carry the tag. The darwin-only-16-packages idea waits for those times.
- **Proof:** An eval file added to a new module must be linted. An empty tag search must fail.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-05 | `x-runtime` 4 | +45 | `make/`: linting.mk; `.github/workflows/`: ci.yml |

#### CI-03. Shrink the name filter that hides untagged tests

Lane 2. Net -240 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Reduce `FuzzTestSkip` to `SeqFuzz`, `SchemaFuzz` and `FuzzBuildEnforces`, then `make generate`. Add `Provider`, `Model` and `Address` to the rendezvous survivor before deleting `TestWriteListRoundTrip`. Move the task-aggregate test to an untagged file. Delete the oracle self-tests that `testing.md` forbids. Largest pieces: Fifteen deterministic tests are filtered out of every lane; Fifteen tests run nowhere in CI because of the fuzz skip list or the evenerfuzz tag.
- **Proof:** Stop writing `Provider`: the extended `TestEntryRoundTripIncludesAppWireEndpoint` fails. Return the wrong current task: the moved task-aggregate test fails.
- **Registries:** `gatesurface.go`, then `make generate`. Keep rapid rows whose tests stay under `make fuzz`.
- **Docs:** files that name these tests: `docs/design/fuzzing-toolkit-design.md`, `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/05-unified-schema-registry.md`, `docs/design/plans/07-nightly-ci-automation.md`, `docs/design/plans/10-raising-detection-power.md`.
- **Shares test files with other lanes:** AP-D4, AP-E2, GO-B2, GO-B4.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-03 | `x-never-run` 2; `x-fuzz-and-programs` 2 | -240 | `agent/`: lifecycle_seqfuzz_test, transcript_render_fuzz_test, registry_schemafuzz_test; `internal/devtool/gatesurface/`: gatesurface.go; `internal/appserver/`: router_seqfuzz_test; `llm/providers/difftest/`: differential_fuzz_test, streamvsnonstream_differential_fuzz_test; `llm/providers/anthropic/`: stream_structured_fuzz_test (+9 more) |

#### CI-06. Balance the agent race lanes and report slow packages

Lane 2. Net +55 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Move the agent subpackages to the nonagent race lane. Print the ten slowest packages per lane. Largest pieces: Agent race work is split unevenly: agent-2 runs its shards, then every subpackage; The longest race lane does not report which package is slow.
- **Proof:** Seed a race in one in-process package that moved: its new lane fails.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-06 | `x-runtime` 3, 7 | +55 | `scripts/gate/`: run-module-tests.sh; `.github/workflows/`: ci.yml; `cmd/evener-cilanes/`: lanes.go; `./`: gatemodulerunner_test |

#### CI-08. Settle four delegate closes that wait 15 seconds

Lane 2. Net +10 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Trace the inline test first, because it could be a product stall. Measure the shared `go build` cost in `TestColdRestoreRecoversAReachabilityExcludedCLITool` separately.
- **Proof:** Assertions unchanged. Put the unsettled generation back: the test takes 15 s again, which the per-test log shows.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `test/scenarios/job-delegate-result-schema.md`.
- **Shares test files with other lanes:** AP-A2, AP-F2.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-08 | `x-runtime` 2 | +10 | `agent/`: delegate_cold_resume_restore_test, delegate_tool_ceiling_reachability_mcp_test, session_compaction_withheld_marker_test, delegate_inline_test, session_worktree_close.go, delegate_tree_stop.go, jobs.go, delegate_resource_runtime_test |

#### CI-10. Drop repeated fuzz steps and dead opt-in loops

Lane 2. Net -63 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Run the parser limit tests in short mode. Remove the `EVENER_E2E_LIVE` loop, which runs nothing. Largest pieces: EVENER_E2E_LIVE=1 runs nothing; make fuzz has three steps that repeat make test or its own later step; Agent tests behind testing.Short() never run because no target drops -short for agent.
- **Proof:** Add a type error to a tagged agent file: the seed replay build still fails.
- **Registries:** None in the registry. The steps are in `make/fuzzing.mk`.
- **Docs:** files that name these tests: `docs/developing-evener/fuzzing.md`, `docs/skills/fuzzing-an-api-surface/SKILL.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-10 | `x-fuzz-and-programs` 10, 11; `x-never-run` 9, 6, 8 | -63 | `make/`: fuzzing.mk; `appwire/`: golden_test; `scripts/fuzz/`: rapid-replay.sh; `agent/internal/frontmatter/`: dos_regression_test; `agent/plugin/`: json_depth_regression_test; `agent/`: session_concurrency_stress_test, transcript_structured_gen_test; `scripts/coverage/`: e2e-cover.sh (+3 more) |

#### CI-09. Smaller speedups

Lane 2. Net +93 over 3 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Three PRs: `-trimpath` in `install_test.go` with the code-mode prebuild; injected timeouts and the retention setup; the harvester split from `evener-dev` with the cache-restore retry. Drop the prebuild if the lane does not shorten. Largest pieces: Code-mode end-to-end tests build evener inside the test, once per shard process; Four tests sit out fixed production timeouts; Replacing a cache entry leaves a 12-16 second gap that sends other lanes in cold.
- **Proof:** Stale item count and stale turn boundary fail the sampled sweeps. Every other change keeps its assertions.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`.
- **Shares test files with other lanes:** GO-B13.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-09 (3 PRs, split by file) | `x-runtime` 5, 8, 9, 10, 12, 15 | +93 | `agent/`: codemode_agents_test, job_watch_hub.go; `cmd/evener-dev/bin/`: main.go; `docs/developing-evener/`: testing.md; `./`: install_test; `cmd/evener-fuzz-harvest/`: main.go; `scripts/gate/`: run-module-tests.sh; `cmd/evener-cilanes/`: lanes.go (+14 more) |

#### CI-07. Take the root tooling package out of the race lane

Lane 2. Net +15 over 1 PR. Risk: low. Gate: Decision: Root tooling in the race lane. Depends on: nothing.

- **Steps:** Recipe R. Race runs only. Do it before MV-05, which splits that package. Largest pieces: The race lane re-runs the root tooling package, which has no production Go code; The race lane re-runs the root package's shell-script tests.
- **Proof:** With the variable unset, the root package still runs in `tests / root-repo`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** GO-B9.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-07 | `x-runtime` 6; `x-never-run` 10 | +15 | `scripts/gate/`: run-module-tests.sh; `./`: gatemodulerunner_test, testing-budget.json, timingbudget_test; `cmd/evener-cilanes/`: lanes.go; `make/`: testing.mk |

#### CI-11. macOS Go job for sandbox, execenv, code mode and command paths

Lane 2. Net +40 over 1 PR. Risk: low. Gate: Decision: macOS Go job. Depends on: DF-01, CI-02.

- **Steps:** Recipe R. Path-filtered, with the live Seatbelt suite as its own step. DF-01 first. Issues 9131 and 9132 must be fixed before the job is required. `testing.md` calls the live suite manual, so its text changes too. Largest pieces: macOS is a shipped platform with almost no Go test job; Opt-in macOS sandbox tests depend on the host's git and Go state; The macOS sandbox backend has no CI run.
- **Proof:** Break a Seatbelt deny rule: the job fails. A deliberately failing darwin-only test turns it red.
- **Docs:** `testing.md` (sandbox section).
- **Shares test files with other lanes:** AS-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-11 | `x-never-run` 4; `x-determinism` 14; `agent-execenv-sandbox-2` 15 | +40 | `agent/sandbox/`: seatbelt_live_test, seatbelt_darwin_test, seatbelt_live_contract_test; `.github/workflows/`: hub-lock-proof.yml; `agent/execenv/`: securepath_darwin_test, securepath_fdunlinked_darwin_test; `internal/codeworker/`: seatbelt_security_darwin_test; `internal/daemonprocess/`: process_darwin_test (+3 more) |

#### CI-12. Schedule the opt-in suites that need no provider key

Lane 2. Net +80 over 1 PR. Risk: low. Gate: Decision: Opt-in suites. Depends on: nothing.

- **Steps:** Recipe R. One scheduled workflow. Provider-key suites stay manual. Document the gate on the live continuation proof and keep the test. The wake-word converter test stays manual with a README line. Largest pieces: Opt-in tests in 52 Go files have no schedule, and the guide lists only a few of them; Small shell, Swift, Node and Python suites have no runner; The live continuation proof has an undocumented gate.
- **Proof:** A seeded failure in each scheduled suite turns the run red.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `gitleaks_dist_allowlist_test.go`.
- **Docs:** `testing.md`.
- **Shares test files with other lanes:** HB-13.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-12 | `x-never-run` 7, 11; `agent-session-model-skill-memory-2` 17 | +80 | `docs/developing-evener/`: testing.md; `agent/`: session_openai_continuation_phase12_live_test; `./`: gitleaks_dist_allowlist_test; `cmd/evener-hub/internal/htmlviewer/`: viewer_test; `cmd/evener-hub/`: app_host_pipeline_container_e2e_test, device_pairing_e2e_test, update_e2e_test; `agent/sandbox/`: session_tmp_test (+9 more) |

#### HB-45. Opt-in checks nothing runs

Lane 2. Net +25 over 1 PR. Risk: low. Gate: Decision: Opt-in suites. Depends on: nothing.

- **Steps:** Recipe R. HTML viewer browser test, first-provider tutorial in the docs job, one scheduled container run of the SSH pipeline. Largest pieces: The HTML viewer's browser policy test runs in no gate; Two opt-in tutorial tests are outside the only pattern CI runs; Live SSH checks run nowhere automatically.
- **Proof:** Break the viewer page once: the scheduled run turns red.
- **Shares test files with other lanes:** HB-13.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-45 | `hub-app-host-b` 17; `hub-root-rest-3` 23; `hub-internal-rest` 22 | +25 | `cmd/evener-hub/internal/htmlviewer/`: viewer_test; `cmd/evener-hub/`: app_host_pipeline_container_e2e_test, app_host_compatible_connect_e2e_test, app_host_e2e_test, app_host_session_e2e_test, app_host_push_credentials_e2e_test, tutorial_provider_test; `docs/developing-evener/`: testing.md (+7 more) |

### Wave 0, lane 3: Coverage

#### CV-01. A coverage number that cannot lie

Lane 3. Net +30 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Explicit timeout, the same test skip as the gate, corrected command names, a warning on an incomplete profile. Hand-reset the August and September floors to the measured basis; the floor is a report and never a gate (ruling Q2). Largest pieces: One failing test or a slow host removes a module's coverage number; Coverage docs and comments are wrong in places; Stored coverage floors describe a much smaller repo.
- **Proof:** Make one package fail, time out, then go missing: that area prints no percentage each time.
- **Registries:** `coverage-floors.txt`, one hand reset.
- **Docs:** `coverage.md`.
- **Shares test files with other lanes:** DF-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-01 | `x-coverage-tracking` 2, 5, 3, 6, 15, 13 | +30 | `scripts/coverage/`: coverage-floor.sh, e2e-cover.sh, coverage-gaps.sh, coverage-floors.txt; `scripts/gate/`: test-timing-budget.sh, run-module-tests.sh; `make/`: coverage.mk; `agent/command/`: expand_test (+8 more) |

#### CV-02. `make coverage`: one row per area with honest denominators

Lane 3. Net +70 over 1 PR. Risk: low. Gate: none. Depends on: CV-01.

- **Steps:** Recipe R. Rows: agent, hub, CLI and server, llm, small modules, web (plus one row per top directory), shared client, native, iOS kit. Headline is the ordinary test track, with fuzz replay as a second column. Exclude dev tools and test helpers. In `vite.config.ts` exclude `src/**/*TestUtils.{ts,tsx}`, `src/**/testing/**`, `src/testing/**`, `src/**/*.testFixture.ts`, `src/test[A-Z]*.ts` and `*TestHarness.tsx`. Largest pieces: Shared package coverage is hidden inside the web coverage row; Web coverage scores test rigging, and native and iOS have no coverage number; Tests in one module get no coverage credit for code in another.
- **Proof:** Shared client and web rows add up to the old web total before exclusions. The scored file list loses only helpers. A test in one module covering another module's line gives credit.
- **Registries:** `coverage-floors.txt`: new row names.
- **Docs:** `coverage.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-02 | `x-coverage-tracking` 4, 7, 9; `appwire-client-ts-3` 18; `x-cross-layer-duplication` 17; `x-ts-swift-test-kits` 17 | +70 | `scripts/coverage/`: coverage-floor.sh, coverage-floors.txt; `cmd/evener-hub/frontend/`: vite.config.ts; `cmd/evener-hub/frontend/scripts/`: package-coverage.mjs; `agent/doctor/`: schedules.go; `cmd/evener-doctor/`: main_test; `agent/mcpconfig/`: config.go; `internal/mcpresolve/`: resolve.go (+4 more) |

#### CV-03. Nightly coverage workflow and commit status

Lane 3. Net +240 over 1 PR. Risk: low. Gate: none. Depends on: CV-02.

- **Steps:** Recipe R. Nightly plus manual, outside every required aggregate. Record its cost for two weeks before considering a run per push. The baseline it posts is the "before" for every later deletion. Largest pieces: Coverage is never measured in CI, on a PR or on main; Coverage numbers are local only and have not been refreshed since September.
- **Proof:** Run it by hand on a branch: the table appears in the job summary and one commit status carries the row. A broken package shows no number and the status stays green.
- **Docs:** `coverage.md`, `docs/developing-evener/README.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-03 | `x-coverage-tracking` 1; `x-meta-tests-and-docs` 10 | +240 | `make/`: coverage.mk; `.github/workflows/`: ci.yml; `scripts/coverage/`: coverage-floor.sh, coverage-floors.txt, coverage-gaps.sh; `internal/devtool/covstmt/`: covstmt.go; `internal/devtool/gatesurface/`: gatesurface.go |

#### CV-04. iOS kit coverage row

Lane 3. Net +45 over 1 PR. Risk: low. Gate: none. Depends on: CV-03.

- **Steps:** Recipe R. EvenerKit only. Exclude generated Swift. Label EvenerUI "not measured". Largest pieces: The Swift package has no coverage number; iOS has no coverage number, and only EvenerKit can have a cheap one; No Swift test coverage is collected.
- **Proof:** Delete a test file locally: the EvenerKit row drops.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-04 | `x-coverage-tracking` 10; `ios-swift-1` 4; `ios-swift-2` 17 | +45 | `ios/scripts/`: test-kit.sh, test-ci-simulator.sh; `.github/workflows/`: ios-swift.yml; `ios/`: project.yml |

#### CV-05. Native coverage row *(superseded by #9682)*

Lane 3. Net +35 over 1 PR (historical estimate; `mobile-native/` was removed in #9682). Risk: low. Gate: Decision: Native coverage dependency (superseded by #9682). Depends on: CV-03.

- **Steps:** Recipe R. Add `@vitest/coverage-v8` to `mobile-native` as a dev dependency. Report only. Largest pieces: The native app has no coverage number; The native package has no coverage number.
- **Proof:** Same check as CV-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-05 | `x-coverage-tracking` 8; `native-rest-2` 15 | +35 | `mobile-native/`: vitest.config.mts, package.json, package-lock.json; `cmd/evener-hub/frontend/`: package.json; `scripts/native/`: run-tests.sh |

#### CV-07. Drop byte parity with the deleted Python script

Lane 3. Net -185 over 1 PR. Risk: low. Gate: none. Depends on: CV-01.

- **Steps:** Recipe R. Keep the tool. Delete only the parity rules and their tests. Largest pieces: covstmt preserves a deleted Python script byte for byte; covstmt still reproduces a deleted Python script's output.
- **Proof:** Merge a repeated block wrongly: a kept covstmt test fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-07 | `x-coverage-tracking` 12; `x-meta-tests-and-docs` 17 | -185 | `cmd/evener-dev/`: covstmt_test, covstmt.go; `internal/devtool/covstmt/`: covstmt_test, covstmt.go, covstmt_gaps_test; `./`: coverage_covstmt_audit_test |

### Wave 0, lane 4: Agent core

#### AP-A1. Session, plugin and memory checks that cannot fail

Lane 4. Net -309 over 3 PRs. Risk: low. Gate: Decision for the marked PR only: `SetModel` across providers. Depends on: nothing.

- **Steps:** Recipe R. For mem1-3, sample the guard before the write runs. Afterwards it is empty for every row. Largest pieces: Read-before-write tests are vacuous or match prose; TestInitPlugins tests never call initPlugins; The same-ID concurrency test cannot fail on its ordering claim.
- **Proof:** Drop the second plugin in `initPlugins`; never warn, then always warn, on an unread overwrite; allow `..` in the memory environment; delete the byte clause at `session_codemode_refs.go:78`; pass 0 at `session.go:2928`. Each must fail a rewritten test that passes today.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzResponsesContinuationEligibility`, `FuzzSessionGoalCompactState`, `FuzzSessionMetadataHelpers`, `FuzzSandboxEscalationLifecycleProgram`, `FuzzSessionLoopRecoveryProgram`, `FuzzTurnFallbackLifecycleProgram`.
- **Docs:** files that name these tests: `docs/developing-evener/agentic-testing.md`, `docs/internals/llm-provider-config-and-launch.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-A1a **gated: `SetModel` across providers** | `agent-session-rest-2` 3 | +4 | `agent/`: session_resolve_profile_test, session.go |
| AP-A1b | `agent-session-model-skill-memory-1` 3, 4, 9, 5; `agent-session-model-skill-memory-2` 2, 3; `agent-session-rest-2` 2 | -198 | `agent/`: session_resolve_profile_test, session_dod_definition_test, session_model_switch_images_test, session_memory_test, session_notes_roborev4_test, session.go, session_notes_refine_test, session_fold_publication_test |
| AP-A1c | `agent-session-rest-2` 4, 24; `agent-cov-fuzz-files` 7; `agent-root-rest-1` 2, 3 | -115 | `agent/`: plugin_integration_test, session_scratch_end_unix_test, session_codemode_refs.go, session_stream_communicate_preview_test, session_turn_completion_program_fuzz_test, cov_w3init_subagents_test, cov_w3sub_session_tools_shell_test, session_shutdown_preserve_test (+7 more) |

#### AP-A2. Delegate, jobs and transcript checks that cannot fail

Lane 4. Net -412 over 3 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Coverage tests that cannot fail, with stale production line numbers in comments; Transcript lookup coverage tests accept any error; Progressive-truncation test cannot detect a wrong drop order.
- **Proof:** Delete each guard in `admitLeaseLocked` (`delegate_tree_controller.go:1514-1524`) and see only its row fail; swallow the jobs stat error (require the `*fs.PathError` path to be `jobs.jsonl`, or the delegate read hides it); emit a bogus ref for a legacy bucket.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzArBoundOutline`, `FuzzArResultSizeNote`.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`.
- **Shares test files with other lanes:** CI-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-A2a | `agent-session-tools-exec` 6, 15, 23; `agent-session-tools-rest` 5; `agent-session-goal-retirement-activity` 3, 19; `agent-delegate-resource-attention` 2 | -95 | `agent/`: session_tools_transcript_branches_test, delegate_resource_supervision_test, session_tools_doctor_test, session_tools_codemode_nodefs_test, session_tools_file_bundled_test, session_lifecycle_test, session_tools_covtest2_test; `agent/skill/`: discovery_test (+11 more) |
| AP-A2b | `agent-delegate-resource-attention` 14; `agent-delegate-tree-rest-1` 1, 2; `agent-jobs-watch-transcript-1` 4, 16, 15; `agent-jobs-watch-transcript-2` 7 | -325 | `agent/`: transcript_lookup_test, delegate_tree_controller_covtest2_test, delegate_resource_watch_test, job_transcript_read_covtest_test, jobs_activity_past_covtest_test, jobs_activity_incremental_fold_test, delegate_runtime_covtest3_test, delegate_tree_reclaim_branches_test (+12 more) |
| AP-A2c | `agent-cov-fuzz-files` 18; `x-oracles` 12 | +8 | `agent/`: fuzz_ar_outline_test, cov_s5_subagents_helpers_test, cov_s1_job_log_helpers_test |

#### AP-A3. Client-side checks that cannot fail

Lane 4. Net -255 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Five tests cannot fail for the reason they state; The headless URL removal test has no concurrent addition; The exactly-once escalation check stops at the first event.
- **Proof:** Emit the resolved escalation event twice; compute kept URLs from the first read; accept a boolean `output.message`.
- **Docs:** files that name these tests: `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `test/scenarios/attention-needs-you-end-to-end.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-A3 | `agent-session-client-attention-ask-1` 1; `agent-session-client-attention-ask-2` 2, 3, 20 | -255 | `agent/`: session_escalation_test, session_communicate_issue627_test, session_client_mutation_wrapper_test, session_awaiting_test, session_communicate_test, session_client_mutation_recovery_outcome_test, session_attention_branches_test, session_attention.go (+9 more) |

#### AP-A4. Named gaps

Lane 4. Net +25 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Eight session-start and restore fault points, three snapshot-validator branches, web-fetch faults, two adopt refusals, macOS escalation. The caa1-3 table lands with caa1-4 because the gaps are rows in it. The macOS change is useful only when someone runs it there: CI has no macOS Go job (x-never-run-4). Largest pieces: Fold 17 cloned snapshot-validator tests that match error text into one table; Nine session-start and restore failure points are tested only behind the evenerfuzz build tag; Web-fetch fault branches are executed but never asserted.
- **Proof:** Swallow the error at each `sessionInitFault` site; delete each validator block. Must land before D2.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzSessionInitSeed100Exact`, `FuzzSessionToolsAuxExact`.
- **Shares test files with other lanes:** AS-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-A4 (2 PRs, split by file) | `agent-session-tools-worktree` 23; `agent-session-tools-rest` 7; `agent-session-client-attention-ask-1` 3, 4; `agent-session-client-attention-ask-2` 17; `agent-session-rest-1` 1 | +25 | `agent/`: tool_web_fetch.go, session_client_mutation_persist_covtest_test, session_init_seed100_exact_fuzz_test, session_client_mutation_persist.go, session_escalation_invariants_test, session_tools_worktree_switch.go, session_tools_worktree_adopt_test, session_escalation_exec_test (+5 more) |

#### AP-D2. Session replay targets

Lane 4. Net -1,870 over 2 PRs. Risk: medium-high. Gate: none. Depends on: AP-A4, CV-03.

- **Steps:** Recipe D. Port the asserting cases first: stale retry generation, model change on a closing session, three transcript warnings, the autosave warning, and fork append, close and child-meta faults. Largest pieces: Five coverage-wave fuzz files replay existing tests, ignore their input or discard results; Coverage-label fuzz file is the only user of 11 production fault points; Two registered fuzz targets ignore their input; one replays 93 ordinary tests.
- **Proof:** Drop the warning in the append and autosave paths; swallow `persistErr` and `afterErr` in `session_lifecycle.go`.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzForkExactFaultProgram`, `FuzzSessionAuxExactProgram`, `FuzzSessionEngineCoverage`, `FuzzSessionGoTailCoverage`, `FuzzSessionInitErrorRestoreProgram`, `FuzzSessionInitSeed100Exact`, `FuzzInitWorktreeSeed100`, `FuzzSessionLifecycleNotificationFaultCoverage`, `FuzzSessionLifecyclePhaseFaultCoverage`, `FuzzSessionLifecyclePromptHookCoverage` (+9 more); `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-D2a | `agent-session-client-attention-ask-2` 23; `agent-session-model-skill-memory-1` 20; `agent-session-goal-retirement-activity` 1; `agent-session-rest-2` 1 | -870 | `scripts/fuzz/`: fuzz-targets.txt; `agent/`: session_lifecycle_tail_coverage_fuzz_test, session_model_call_tail_coverage_fuzz_test, session_lifecycle.go, session_queue_lifecycle_program_fuzz_test, session_model_round_contract_fuzz_test, session_state_goal_exact_fuzz_test, session_queue_stream_tail_fuzz_test (+3 more) |
| AP-D2b | `agent-session-rest-1` 2 | -1,000 | `agent/`: session_aux_exact_fuzz_test, session_engine_coverage_fuzz_test, session_init_seed100_exact_fuzz_test, session_go_tail_coverage_fuzz_test, session_init_error_restore_program_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt |

#### AP-D3. Worktree targets

Lane 4. Net -1,450 over 1 PR. Risk: medium. Gate: none. Depends on: AP-D2.

- **Steps:** Recipe D. `session_restore_close_status_program_fuzz_test.go` still needs `worktreeFaults`, so move those helpers first.
- **Proof:** Drop the rollback when unlocking the departed lane fails.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzWorktreeFaultLifecycleProgram`, `FuzzWorktreeSeed100ExactProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-D3 | `agent-session-tools-worktree` 2 | -1,450 | `scripts/fuzz/`: fuzz-targets.txt; `agent/`: session_tools_worktree_fault_fuzz_test, session_tools_worktree_seed100_exact_fuzz_test |

#### AP-D1. Job seed100 scripts

Lane 4. Net -1,335 over 2 PRs. Risk: medium-high. Gate: none. Depends on: AP-A2, CV-03.

- **Steps:** Recipe D. Port the asserting blocks: schema, prepare and forward faults, reconcile faults, drain contracts. Then make the batch append path unconditional. Largest pieces: seed100 scripts discard most results and run on every input of a real fuzz target; Six seed100 files run code per fuzz input and assert almost nothing; Singular-append fallback in jobManager runs only when a test nils appendEvents.
- **Proof:** Swallow the reconcile error; ignore the `appendEvents` error in `appendWatchRegistryEvents`; count a stop-gated child as outstanding.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzJobManagerErrorRecoveryProgram`. AP-D4 owns `FuzzCovJobShellSeed100`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-D1 (2 PRs, split by file) | `agent-session-tools-exec` 1; `agent-jobs-watch-transcript-1` 3; `agent-session-goal-retirement-activity` 2; `agent-jobs-watch-transcript-2` 10; `agent-cov-fuzz-files` 5 | -1,335 | `agent/`: jobs_seed100_fuzz_test, job_manager_error_recovery_fuzz_test, jobs.go, watch_send_rail.go, session_tools_jobs_seed100_final_test, session_tools_jobs_seed100_more_test, session_tools_jobs_seed100_range_a_test, session_tools_jobs_seed100_range_b_test (+12 more) |

#### AP-D4. Job, watch and transcript scenarios

Lane 4. Net -1,177 over 3 PRs. Risk: medium-high. Gate: none. Depends on: AP-D1.

- **Steps:** Recipe D. Most asserting bodies move to ordinary tests rather than disappear. The `stm*` helpers are tagged, so use `newSession`. Largest pieces: Deterministic behavior tests sit behind the evenerfuzz tag, so make test never runs them; Asserted deterministic scenarios run only in the fuzz lane; Fuzz targets that ignore their input are unit tests hidden from make test.
- **Proof:** Make `readTranscriptFull` swallow a body read error; return a malformed raster as success.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzDelegateReclaimStopRestart`, `FuzzCovJobShellSeed100`, `FuzzWatchCoreConfigEdges`, `FuzzJobWatchDrainRenderTail`, `FuzzJobWatchEventsOutput`, `FuzzWatchStoreLoadFaultSeams`, `FuzzWatchTimersObserveProgram`, `TestJobsFc2DescendantMergeSeqFuzz`, `FuzzSessionToolRoundTailCoverage` (+11 more). **Keep** `FuzzDelegateControllerTransitions`, `FuzzTranscriptDiscoveryReadProgram`, `FuzzWatchdelWatchOps` and `FuzzJobRuntimeRecoveryProgram`, which the findings name as real or as survivors; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/developing-evener/fuzzing.md`, `docs/developing-evener/testing.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/subagent-management/11-delegate-resource-model.md`.
- **Shares test files with other lanes:** CI-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-D4 (3 PRs, split by file) | `agent-session-tools-exec` 21; `agent-session-tools-rest` 6, 8, 9; `agent-delegate-tree-rest-1` 19, 12; `agent-jobs-watch-transcript-2` 22, 12; `agent-jobs-watch-transcript-1` 2 | -1,177 | `scripts/fuzz/`: fuzz-targets.txt; `agent/`: delegate_lifecycle_differential_test, session_tools_misc_contract_fuzz_test, session_tools_discovery_read_fuzz_test, transcript_render_lookup_exact_fuzz_test, session_tools_shell_program_fuzz_test, session_tools_aux_exact_fuzz_test, watch_config_validation_program_fuzz_test (+17 more) |

#### AP-D5. Program and finite-domain targets

Lane 4. Net -1,800 over 3 PRs. Risk: medium-high. Gate: none. Depends on: AP-D4.

- **Steps:** Recipe D. Add the timeout-plus-wait-error row to the shell table before deleting its fuzzer. Leave wrap-around readers alone so stored corpora keep their meaning. Largest pieces: Eight fuzz targets ignore or barely use their input, hiding fixed unit tests from make test; Finite-domain decision fuzzers duplicate complete untagged tables; Twenty hand-written byte-cursor readers in package agent.
- **Proof:** One seeded fault per named table (`TestClassifyStopOutcome`, `TestRouteNoToolCalls` and the others in cov-8); net-off `web_fetch` must never call its dependency.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzAgentMiscProgram`, `FuzzStoolCommunicationDispatch`, `FuzzStwebRegistrationEgress`, `FuzzEvalLifecycleProgram`, `FuzzFc2ClassifyStopOutcome`, `FuzzFc2OutputWindowStatus`, `FuzzFc2ToolStartDescription`, `FuzzFc2ShellTerminalDecision`, `FuzzJdKeepListedJobRow`, `FuzzJdRearmTerminalNotificationDecision` (+22 more); `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/11-deeper-fuzzing.md`, `docs/design/plans/13-structural-fuzz-leverage.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-D5a (2 PRs, split by file) | `agent-session-tools-exec` 20; `agent-jobs-watch-transcript-2` 13; `agent-cov-fuzz-files` 2, 3, 4, 9 | -1,465 | `agent/`: agent_misc_program_fuzz_test, cov_stweb_fuzz_test, session_tools_jobs_fuzz_test, session_tools_jobs_lifecycle_fuzz_test, remaining_exact_coverage_fuzz_test, workspace_prompt_program_fuzz_test, fuzz_fc2_dispatch_test; `scripts/fuzz/`: fuzz-targets.txt (+23 more) |
| AP-D5b | `agent-cov-fuzz-files` 8 | -335 | `agent/`: fuzz_fc2_dispatch_test, fuzz_jd_rearm_terminal_notification_decision_test, fuzz_jd_keep_listed_job_row_test, fuzz_fc2_shellterminal_test, fuzz_wv_validate_send_target_test, fuzz_lf_roundcontent_test, session_tools_jobs_cov_test, jobs_covtest2_test (+4 more) |

#### AP-C1. Test-only production shadows

Lane 4. Net -1,465 over 3 PRs. Risk: medium-high. Gate: none. Depends on: AP-D1, AP-D5.

- **Steps:** Recipe D. Repoint tests at production functions, then delete the helper. Keep widely used adapters such as `watchCount` and `writeTranscript`. Largest pieces: Test files hold about 50 production-shaped methods, and some tests cover only those methods; Tests exercise helper functions that exist only in _test.go files; Tests assert on functions that exist only in test files.
- **Proof:** Make `readOutputEdge` ignore `fromHead`; drop the session check in `watchListToolResultForReceiverShapes`; change the outcome in `delegatePermanentStartFailure`; reject an idle drain in `prepareDrainAsSteerInput`.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzDelegateSandboxPolicyProgram`, `FuzzLcyc_DiscardRestoredCandidate`, `FuzzLcyc_DrainAsSteer`, `FuzzLcyc_InitPlugins`, `FuzzLcyc_ReserveSlot` (+1 more). AP-D2, AP-D4 and AP-D5 own the other targets in these files; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-C1a (2 PRs, split by file) | `agent-session-tools-exec` 2, 3; `agent-root-rest-2` 2; `agent-cov-fuzz-files` 1; `agent-delegate-tree-rest-2` 3, 1; `agent-jobs-watch-transcript-2` 2, 15; `agent-delegate-tree-rest-1` 9 | -1,261 | `agent/`: test_only_helpers_test, wrappers_for_tests_test, session_tools_jobs_covtest2_test, jobs.go, subagents_branches_test, jobs_cov_test, jobs_covtest2_test, delegate_tree_start_test (+35 more) |
| AP-C1b | `agent-session-client-attention-ask-2` 1, 6, 9; `agent-session-model-skill-memory-2` 14; `agent-delegate-tree-rest-2` 4 | -204 | `agent/`: subagent_start_hook_test, session_client_mutation_test, session_queue_entrypoints_test, session_queue_cancel_test, session_lifecycle_test, session_tools_worktree_covtest_test, events_queue_covtest_test, cov_s3_communicate_test (+14 more) |

#### AP-C2. Rebuild `createShell` on the production start path

Lane 4. Net -100 over 1 PR. Risk: medium-high. Gate: none. Depends on: AP-C1.

- **Status (2026-12-26):** Deletions complete (`#9800` / `57ace9f833`). Helper rebuild blocked — see the four failing fixtures in [`stage1-log/leftovers.md`](stage1-log/leftovers.md#6-stopped-createshell-rebuild) (`TestDelegateResourceSupervision_QuietShellAttentionCompletesNoActionWithoutSecondReport`, `TestRetirementSafetyNotificationPinsDelegateResident`, `TestRetirementSafetyDescendantShellResidentRunning`, and `TestRetirementSafetyColdJobWatchContent`).
- **Steps:** Recipe D. Before rebuilding `createShell` on `newDelayedShell` and `commitDelayedShell`, first determine how production reaches a settled delegate with a live background job (see the comment at `agent/session_worktree_relock.go:402-412`) and preserve the retirement and notification assertions of those four fixtures as a prerequisite for the replacement. Reuse `TestJobCommitDelayedShellForwardFaultRecordsFailedStart` (`agent/job_shell_start_faults_test.go:12`) for the durable failed-start check instead of adding a duplicate assertion. 54 files call `createShell`, so expect a few tests to change behavior.
- **Proof:** Remove `appendStartForwardFailure`: `TestJobCommitDelayedShellForwardFaultRecordsFailedStart` fails.
- **Registries:** AP-D1 owns `FuzzJobManagerErrorRecoveryProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-C2 | `agent-jobs-watch-transcript-2` 3 | -100 | `agent/`: job_shell.go, jobs_test, jobs_testhelpers_test, cov_s1_createshell_test (deletions landed in `#9800`), job_manager_error_recovery_fuzz_test, session_worktree_orphan_test |

#### AP-E2. Delete the test-only schema projection engine

Lane 4. Net -615 over 1 PR. Risk: medium. Gate: none. Depends on: CI-03, CV-03.

- **Steps:** Recipe D. Call `schemagen.Generator` directly. Survivor: `registry_schemafuzz_test.go`, which must run in `make test` or keep its rapid-replay row.
- **Proof:** Drop one required property from the generated schema: the schema fuzz seeds fail in `make test` after CI-03 decides the name filter.
- **Registries:** `fuzz-targets.txt`: keep the `TestToolArgsSchemaFuzz` row unless CI-03 brings it into `make test`. It is this item's survivor; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/fuzzing-toolkit-design.md`, `docs/design/plans/05-unified-schema-registry.md`, `docs/design/plans/07-nightly-ci-automation.md`, `docs/developing-evener/fuzzing.md`.
- **Shares test files with other lanes:** CI-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-E2 | `agent-root-rest-2` 3 | -615 | `agent/`: registry_schema_projection_test, registry_schemafuzz_test |

#### AP-F1. Send tests home

Lane 4. Net -3,260 over 4 PRs. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. **Port before deleting.** For tasks: one task that waits on two dependencies (`agent/task_store_test.go:1206`, the only ordinary test of it; `agent/task/task_store_test.go:598` uses one); an update that omits `depends_on` keeps it (`:1347`); IDs continue after a reload (`:320`); `NextEligible` skips an in-progress task (`:1255`); two sessions in one directory stay separate (`:436`). Also disk round trips, transitive cycles, cancelled dependencies, template effort and insert, unchanged state after a refused second in-progress task; for the transcript writer, one `Writer` shared across goroutines and on-disk header fields. Largest pieces: 40 TaskStore tests in the agent root package re-test agent/task; profile_test.go and profile_overrides_test.go re-test agent/provider; Transcript writer tests repeat the agent/transcript package's own tests.
- **Proof:** Treat one satisfied dependency as enough in `NextEligible` (`agent/task/task_store.go:587-594`): the ported test must fail. Clear `depends_on` on an update that omits it; restart IDs at 1 after a load; return in-progress tasks; share one file between sessions. Then drop `depends_on` from the record; accept a transitive cycle; remove the writer mutex; lose the schema override on `WithModel`.
- **Registries:** `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/2026-03-10-prompt-composition-redesign.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`.
- **Shares test files with other lanes:** AS-13, AS-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-F1a (2 PRs, split by file) | `agent-session-tools-rest` 10; `agent-jobs-watch-transcript-2` 9; `agent-root-rest-1` 7; `agent-root-rest-2` 7, 14, 19 | -1,480 | `agent/`: transcript_test, session_tools_ask_covtest_test, plugin_agents_test, skills_test, profile_test; `agent/plugin/`: agents_test; `agent/transcript/`: cov_s4_transcript_fault_test; `agent/skill/`: discovery_test (+11 more) |
| AP-F1b | `agent-root-rest-2` 1, 20 | -1,130 | `agent/`: task_store_test, runtime_dir_test, sdk_alignment_test, workspace_test, workspace_info_meta_test, salvage_test; `agent/task/`: task_store_test; `agent/internal/tool/`: cov_s4_tool_test |
| AP-F1c | `agent-root-rest-2` 6 | -650 | `agent/`: profile_test, profile_overrides_test; `agent/provider/`: profile_test, profile_overrides_test |

#### AP-F2. Plugin tests

Lane 4. Net -1,142 over 2 PRs. Risk: medium. Gate: none. Depends on: AP-A1, CV-03.

- **Steps:** Recipe D. After AP-A1. Delete `TestLive_Session_RealSuperpowersPlugin` in the same commit as `plugin_real_test.go`, or the build breaks. Largest pieces: plugin_real_test.go never runs in CI and depends on a developer's home directory; Two full-plugin fixtures and overlapping load and hook tests; Deterministic tests are gated or named as live, and the !short tag does nothing.
- **Proof:** Drop skill discovery in `plugin.Load`; skip hook command execution.
- **Registries:** `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/subagent-management/10-runtime-contracts.md`.
- **Shares test files with other lanes:** CI-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-F2 (2 PRs, split by file) | `agent-cov-fuzz-files` 16; `agent-root-rest-1` 9, 8, 1, 24 | -1,142 | `agent/`: plugin_integration_live_test, plugin_real_test, events_test, integration_smoke_test, plugin_e2e_test, plugin_agents_integration_test, cov_intg_mcp_test, mcp_first_connect_retry_test (+3 more) |

#### AP-F3. Harness tests

Lane 4. Net -2,450 over 2 PRs. Risk: medium. Gate: none. Depends on: AP-A2, CV-03.

- **Steps:** Recipe D. Before dra-3, confirm that skipping the paced arm retry fails a supervision test. Keep the scripted-git honesty tests and the entry-kind audit. Largest pieces: Twelve tests in two files (839 lines) test the test harness's own timeout diagnostics; Tests that guard other tests' source or test-only helpers; evalCollector is test-only code with its own test file and fuzz target.
- **Proof:** Skip the paced arm retry: a supervision test must fail before any diagnostic test goes. Drop one eval classifier branch: the untagged copy fails.
- **Registries:** AP-D5 owns `FuzzEvalLifecycleProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/developing-evener/testing.md`, `test/scenarios/meta-flush-on-completion.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-F3a | `agent-session-tools-worktree` 19; `agent-session-model-skill-memory-1` 22; `agent-session-rest-2` 21; `agent-delegate-resource-attention` 3, 17 | -1,495 | `agent/`: session_model_call_alloc_test, delegate_update_live_test, session_test, delegate_resource_supervision_diagnostics_test, delegate_resource_supervision_test, session_worktree_orphan_test, delegate_resource_supervision_stall_report_test, session_tools_worktree_create_test (+7 more) |
| AP-F3b | `agent-root-rest-1` 5, 13 | -955 | `agent/`: eval_test, entrykind_audit_test, eval_collector_test, deadline_sweep_residue_test, deadline_audit_test, image_fixture_test (+3 more) |

#### AP-E1. Delete the unreachable API-log transcript reader

Lane 4. Net -2,600 over 1 PR. Risk: medium. Gate: Decision: API-log reader. Depends on: AP-A2, CV-03.

- **Steps:** Recipe D. **First:** extend `TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions` to `attempt_id` and `body`, and move `apiLogBodyContinuation` and `defaultExpansionBytes` out of `apilog_read.go`, since other code uses both. Keep `apiLogSource`, the placeholder code for old transcripts and its tests, and `executeReadSessionTranscript` (`transcript_test.go:2037`), which the expansion tests use. **Then delete** the branch, the reader and its argument parsing; `apilog_read_covtest_test.go`, `apilog_page_bench_test.go` and `apilog_envelope_size_test.go`; the API-log reader and argument cases in `transcript_test.go`, `transcript_lookup_test.go` and `session_tools_transcript_branches_test.go`; and `TestApiLogContextReader` in `retained_apilog_covtest_test.go`, which will not compile without the reader. Update three scenario cards: `transcript-read-jsonl-debug-hatch.md`, `ask-noninteractive-invisible.md` and `transcript-endpoint-url.md`.
- **Proof:** Drop each of `source`, `attempt_id` and `body` from `readTranscriptPublicRejectedParams`; `TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions`, extended to all three, must fail.
- **Registries:** `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-E1 | `agent-jobs-watch-transcript-2` 1 | -2,600 | `agent/`: transcript_lookup_test, session_tools_transcript.go, transcript_test, transcript_tools_test, apilog_read.go, session_tools_transcript_branches_test, apilog_read_covtest_test, apilog_page_bench_test, apilog_envelope_size_test, retained_apilog_covtest_test; `test/scenarios/`: the three cards above |

#### AP-F4. Delete the controller call-site inventory

Lane 4. Net -550 over 1 PR. Risk: medium. Gate: Decision: Small deletions. Depends on: AP-C1.

- **Steps:** Recipe D. It fails on any new call site and only ever gets its counts edited.
- **Proof:** No behavior is covered. Show that the controller's own tests fail when a call is dropped.
- **Registries:** The inventory's own count table goes with it. That is the only allowlist here.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-F4 | `agent-delegate-tree-rest-1` 3 | -550 | `agent/`: delegate_tree_controller_test, delegate_tree_controller_platform_darwin_test, delegate_tree_controller_platform_linux_test, delegate_tree_controller_platform_other_test |

### Wave 0, lane 5: Agent: execenv and sandbox

#### AS-03. Fix oracles and gaps in `execenv`

Lane 5. Net -35 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Reachable behavior with no test in the measured run; Tests whose checks cannot catch what they name; Cancellation tests that can pass early, and fixed waits.
- **Proof:** Delete the check after open in `rootFd`; check cancellation only on entry; leave the temporary file after a failed write.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzRgCapture`.
- **Shares test files with other lanes:** CI-11, AP-A4.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-03 | `agent-execenv-sandbox-1` 14, 16, 22; `agent-execenv-sandbox-2` 18, 4 | -35 | `agent/execenv/`: local_test, read_window.go, grep_rg_listing_bounds_unix_test, grep_cancel_unix_test, securepath_fdops_unix.go, read_window_err_test, grep_oversize_scan_test, detach_test (+13 more) |

#### AS-08. `execenv` edge and runtime programs, and `sandbox` assembly

Lane 5. Net -850 over 1 PR. Risk: medium-high. Gate: none. Depends on: AS-03, CV-03.

- **Steps:** Recipe D. Move first: **The quoted-include table**, `mapOpenErr` and `toFsErr` mapping, granted-parent refusals, atomic-write cleanup, assembly tables.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** The two Linux-only rows are appended by `run-fuzz.sh`, not listed in `fuzz-targets.txt`. Remove them there.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-08 | `agent-execenv-sandbox-2` 9 | -850 | `agent/sandbox/`: fuzz_policy_assembly_test, bwrap.go; `agent/execenv/`: runtime_edges_fuzz_test, securepath_edge_program_fuzz_test, local_probe.go, securepath_fdops_unix.go, securepath_linux.go, gitpath.go (+4 more) |

#### AS-09. Four more `execenv` programs

Lane 5. Net -1,000 over 1 PR. Risk: medium-high. Gate: none. Depends on: AS-08, CV-03.

- **Steps:** Recipe D. Move first: Exit codes 127 and 1, signal once, `DetachAfterStart`, submodule call order, virtualenv roots.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzGitPathResolutionProgram`, `FuzzLocalEdgeContractProgram`, `FuzzLocalFilesystemOperationProgram`, `FuzzProcessRuntimeProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-09 | `agent-execenv-sandbox-1` 8 | -1,000 | `scripts/fuzz/`: fuzz-targets.txt; `agent/execenv/`: process_runtime_program_fuzz_test, gitpath_program_fuzz_test, local_operations_program_fuzz_test, local_edge_program_fuzz_test, local_exec.go |

### Wave 0, lane 6: Agent: MCP, OAuth, code mode

#### AS-02. Fix oracles and gaps in MCP and code mode

Lane 6. Net +30 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: A reconnect test cannot detect the bug it names; The macOS worker memory probe has no test; Code-mode JavaScript helpers are checked only by searching for their names.
- **Proof:** Elect waiters one at a time; remove the waiter's cancel case; drop the 1024 multiplier; make `clearTimeout` do nothing. If mcp2-4 cannot be made to fail reliably, delete it (survivor `transport_challenge_test.go:1053`).
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-02 | `agent-mcp-1` 4, 5, 6, 13, 18, 19; `agent-mcp-2` 4 | +30 | `agent/internal/singlecall/`: complete_test, aux.go; `agent/internal/mcp/`: cov_reconnect_test; `agent/internal/codemode/`: bootstrap.js, rss_darwin.go, rss_linux_test; `agent/mcpauth/`: discovery_test; `agent/internal/mcphttp/`: mcphttp_test (+5 more) |

#### AS-15. Retire fixed-scenario programs: `mcpconfig`, `mcp`, `diagnostic`

Lane 6. Net -629 over 1 PR. Risk: medium. Gate: none. Depends on: AS-02, CV-03.

- **Steps:** Recipe D. Move first: Four-layer name precedence; closed and reconnecting gates; the full keyword and override tables. Largest pieces: diagnostic keeps coverage-wave files, and its keyword table runs only under the fuzz tag; FuzzMCPManagerProgram reruns fixed unit tests on every input; FuzzMCPConfigDiscoveryProgram fuzzes a value that cannot change the path taken.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzDiagnosticClassificationProgram`, `FuzzClassify`, `FuzzPackageUnion`, `FuzzMCPManagerProgram`, `FuzzMCPConfigDiscoveryProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-15 | `agent-mcp-1` 8; `agent-mcp-2` 12, 13; `agent-subpackages-1` 7 | -629 | `agent/mcpconfig/`: config_test, discovery_program_fuzz_test; `agent/internal/mcp/`: manager_program_fuzz_test, manager_test, dropped_conn_test; `scripts/fuzz/`: fuzz-targets.txt; `agent/diagnostic/`: cov_s5_diagnostic_test, diagnostic_test (+4 more) |

### Wave 0, lane 7: Agent: internal and other subpackages

#### AS-01. Fix oracles in `hooks`, `installid`, `delegatestore`, `contextmgr`, `tool`

Lane 7. Net -105 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Tests that cannot fail: a nudge check for a word the nudge never contains, and a test ending in _ = err; delegatestore recovery tests never reach the failure they name; Summary digest tests never inspect the digest.
- **Proof:** Run hooks in a serial loop; always report no lock contention; drop the 80k digest cap; always count a body as repeated (`TestBreakerDispatch_ChangingBodyIsNeverNudgedOrParked` fails).
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzManagerLifecycleProgram`, `FuzzStrategyContractProgram`.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-01 | `agent-internal-1` 1, 2, 9, 17, 22; `agent-internal-2` 4 | -105 | `agent/internal/delegatestore/`: store_covtest_test, store.go; `agent/internal/installid/`: lock_unix_covtest_test; `agent/internal/hooks/`: hooks_test, exitcode_test; `agent/internal/contextmgr/`: cov_w3sub_context_manager_test; `agent/internal/tool/`: breaker_repetition_hash_test, breaker.go (+7 more) |

#### AS-04. Fix oracles in `transcript`, `task`, `provenance`, `events`, `schema`

Lane 7. Net +12 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Provenance and failure-counter fuzzers never generate the states they are named for; No test proves a rolled-back transcript write leaves the failure count alone; The one-kind-per-payload guard misses SessionActivityChangedData.
- **Proof:** Count a failure before the write settles; run task updates on the live store; skip the cross-process lock.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzEventDataProgram`, `FuzzWvSelfInfluenceDepth`, `FuzzProvenance`, `FuzzTaskStore`, `FuzzFailureCounterAttribution`, `FuzzToolFailureRule`.
- **Shares test files with other lanes:** AP-F1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-04 | `agent-subpackages-1` 5; `agent-subpackages-2` 2, 3, 16, 21, 22 | +12 | `agent/provenance/`: provenance_test; `agent/task/`: store_crud_fuzz_test; `agent/transcript/`: cov_s4_transcript_fault_test, writer_boundaries_test, durability_test, record.go; `agent/schema/`: snapshot_revision_flock_unix_test; `agent/events/`: kind_of_test (+13 more) |

#### AS-10. Retire fixed-scenario programs: `jobstore` lifecycle and union, `tool` and `sessionlog` unions

Lane 7. Net -1,360 over 1 PR. Risk: medium-high. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. **Port first**, about 400 lines: `Tail`, `Head` and `Grep` read, seek and close faults not already in `output_fault_test.go` or `output_window2_covtest_test.go`; the prune-through-hook table; an unmarshalable event in `AppendBatch`; the short-write store; the unmarshalable tool state, into `registry_test.go`. Assert the injected error, not just that one came back. The four files hold 1,771 lines. After they go, inline the three seams only they vary (`registry.go:1621`, `output.go:1153`, `sessionlog.go:46`). Delete both jobstore files in one PR, since one uses four doubles from the other. Largest pieces: FuzzJobstoreLifecycleProgram is a 1,402-line unit test hidden from make test; package_union fuzz targets ignore their input, mostly discard results, and keep test-only seams in production.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzJobstoreLifecycleProgram`, `FuzzJobstorePackageUnion`, `FuzzSessionLogPackageUnion`, `FuzzToolPackageUnion`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-10 | `agent-internal-1` 3; `agent-internal-2` 3 | -1,360 | `agent/internal/tool/`: package_union_fuzz_test, registry.go; `agent/internal/jobstore/`: package_union_fuzz_test, jobstore_program_fuzz_test, cov_s4_jobstore_test, cov_w3sub_output_test; `scripts/fuzz/`: fuzz-targets.txt; `agent/internal/sessionlog/`: package_union_fuzz_test (+2 more) |

#### AS-11. Retire fixed-scenario programs: `contextmgr`

Lane 7. Net -1,050 over 1 PR. Risk: medium-high. Gate: none. Depends on: AS-01, CV-03.

- **Steps:** Recipe D. Move first: Blocked log path, best-effort append, no second route after an ordinary error, log persistence. Use sentinel tokens for prompt checks.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzGlobalContextmgrTails`, `FuzzManagerLifecycleProgram`, `FuzzStrategyContractProgram`, `FuzzTask8StrategyTransitions`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-11 | `agent-internal-1` 4 | -1,050 | `agent/internal/contextmgr/`: global_tails_fuzz_test, manager_lifecycle_program_fuzz_test, task8_strategy_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt |

#### AS-12. Retire fixed-scenario programs: `hooks`, `agenttest`, `goal`

Lane 7. Net -1,560 over 2 PRs. Risk: medium-high. Gate: none. Depends on: AS-01, CV-03.

- **Steps:** Recipe D. Move first: `UpdatedInput` merge across hooks, `terminalSequence` on three events, canceled hook, blank session-start kind. Largest pieces: Test doubles are tested method by method, twice; FuzzHookRunnerProgram repeats the hooks unit tests under a build tag; Goal lifecycle fuzz program repeats goal_test.go.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzGlobalAgenttestTails`, `FuzzAgenttestAdaptersProgram`, `FuzzDenyEnvProgram`, `FuzzFakeClockProgram`, `FuzzGoalLifecycleProgram`, `FuzzHookRunnerProgram`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-12a | `agent-internal-1` 5, 6 | -1,460 | `agent/internal/agenttest/`: program_fuzz_test, env_deny_test, global_tails_fuzz_test; `agent/internal/hooks/`: runner_program_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt |
| AS-12b | `agent-internal-1` 7 | -100 | `agent/internal/goal/`: goal_test, lifecycle_program_fuzz_test, goal_covtest_test; `scripts/fuzz/`: fuzz-targets.txt |

#### AS-13. Retire fixed-scenario programs: `plugin`, `skill`, `schema`, `task`, `provider`

Lane 7. Net -1,240 over 1 PR. Risk: medium-high. Gate: none. Depends on: AS-04, CV-03.

- **Steps:** Recipe D. Move first: The per-package lists in sub2-1; the `provider` nil guards and copy checks. Largest pieces: Fixed scenario matrices are packaged as fuzz targets; Provider coverage-wave files repeat the behavior tests, and one test can skip itself.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzPluginLoaderProgram`, `FuzzProfileOverrides`, `FuzzProviderProfilesProgram`, `FuzzSchemaPersistenceFaultProgram`, `FuzzSkillDiscoveryProgram`, `FuzzTaskStoreFaultProgram`; `make fuzz-gap-check` watch: every target in `agent/provider` is in these files, so a decoder package needs a kept or new real target; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/2026-03-10-prompt-composition-redesign.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.
- **Shares test files with other lanes:** AP-F1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-13 | `agent-subpackages-2` 1, 12 | -1,240 | `agent/provider/`: profile_overrides_test, cov_w2tail_profile_test, cov_w2tail_overrides_test, profile_test, profile_program_fuzz_test; `agent/plugin/`: loader_program_fuzz_test; `agent/task/`: store_fault_program_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt (+6 more) |

#### AS-14. Retire fixed-scenario programs: OS-against-memory differentials

Lane 7. Net -520 over 1 PR. Risk: medium. Gate: none. Depends on: AS-13, CV-03.

- **Steps:** Recipe D. Move first: Reload equals live state, torn tail, second save, no stray temporary file; one real-disk rename per package. The `jobstore` twin goes too, but x-fuzz-8 counts it.
- **Proof:** Coverage compared on both tracks (`make test` and seed replay). For each moved assertion, break the line it names once and see the new untagged test fail.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzSessionMetaPersistence`, `FuzzTaskStorePersistence`, `FuzzTranscriptWriterPersistence`; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-14 | `agent-subpackages-2` 14 | -520 | `scripts/fuzz/`: fuzz-targets.txt; `agent/schema/`: snapshot_persistence_fuzz_test; `agent/transcript/`: persistence_fuzz_test; `agent/task/`: store_persistence_fuzz_test |

#### FZ-01. Retire the jobstore differential fuzzer

Lane 7. Net -170 over 1 PR. Risk: medium. Gate: none. Depends on: AS-10, CV-03.

- **Steps:** Recipe D. This item covers `FuzzStorePersistence` only. AS-14 removes the `schema`, `task` and `transcript` fuzzers. Port first: a test that appends, reopens and compares the fold with the appended events. Move `progReader` and `drawEvent` into `store_fault_fuzz_test.go`, which uses them, or the build breaks. After AS-10. The net was -380 when the item also listed the `sessionlog` fuzzer; it is re-estimated for the one 302-line file.
- **Proof:** Drop the last record on save: an ordinary jobstore test fails. Strengthen it first if it passes.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzStorePersistence`. **Keep** `FuzzHubcorePersistFS` (HB-07) and `FuzzSessionLogPersistence`. No item has steps for the second; `x-fuzz-and-programs` 8 proposes `FuzzSessionLogLoad` as its survivor; `coverage-floors.txt`: lower the `agent` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| FZ-01 | `x-fuzz-and-programs` 8 | -170 | `agent/internal/jobstore/`: store_persistence_fuzz_test, store_fault_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt |

### Wave 0, lane 8: Hub root

#### HB-01. Relay checks that can see a leaked frame

Lane 8. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Relay "no notification" checks run before a leaked frame could arrive; 'Nothing arrived' is proved by a short window.
- **Proof:** Make `publishTarget` ignore `backgroundFenceError`: `TestHubAtomicRelayPublicationStopsAfterDeletionWins` must fail on every run, not sometimes. For the retired, remapped and reconnect sites and for `app-rpc-9`, send the forbidden frame from the hub in each test; it must fail every time.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-01 | `hub-app-threads-relay-auth-1` 1; `hub-app-rpc` 9 | 0 | `cmd/evener-hub/`: app_rpc_relay_recovery_test, app_relay_test, app_relay_alias_test, app_rpc_agents_doc_test, app_rpc_keybindings_test, app_rpc_transcript_display_test, app_relay_fanout.go; `internal/appserver/`: server.go |

#### HB-02. Codex logout test reads the key it wrote

Lane 8. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Codex logout test checks a credential key it never wrote.
- **Proof:** Delete the `clearCredential` call at `app_auth.go:690` and leave `removed = true`: the corrected test must fail. It passes today.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-02 | `hub-app-threads-relay-auth-1` 2 | 0 | `cmd/evener-hub/`: app_auth_test, app_auth.go |

#### HB-03. Provisioning shutdown runs the production worker

Lane 8. Net -100 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: The provisioning shutdown test runs a stub worker, so production interruption is untested; Provision timeouts are package globals, so one test waits out a real 10-second timeout.
- **Proof:** Change `StateInterrupted` to `StateFailed` at `app_host_provision_run_worker.go:163`: no test fails today, the moved lifetime test must. Move `s.work.release()` after the terminal write: `TestProvisionWorker_ReleasesHostGateBeforeCompletionRecord` must fail. Treat a reply timeout as a dropped channel: `skill:stall-2` stops being Added.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-03 | `hub-app-host-b` 1, 6 | -100 | `cmd/evener-hub/`: app_host_provision_run_test, app_host_provision_run_worker.go, app_host_provision_run.go |

#### HB-06. Hub tests whose oracle cannot catch the named bug

Lane 8. Net -238 over 3 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: The vanished-entry update test promises a cleanup it does not check and the code does not do; TestManagerHumanControlsParity's completeness check compares two hand-written lists; Two replay checks do not replay the original request.
- **Proof:** One mutation per test: `replayArm` returns nil for updates; `dropHostDerivedState` runs for update remnants; purge the token before the staged write; broadcast on an all-skipped deletion; `NextOffset` one too high; forward a wrong ref (must fail at once, not hang); count a retained binding lease as a subscriber.
- **Docs:** files that name these tests: `test/scenarios/web-goal-set-and-complete.md`, `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.
- **Shares test files with other lanes:** HB-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-06a (2 PRs, split by file) | `hub-app-host-a` 3, 4; `hub-app-host-b` 11; `hub-root-rest-2` 5; `hub-root-rest-3` 20, 24; `hub-app-rpc` 18 | -258 | `cmd/evener-hub/`: app_host_pipeline_test, app_host_manage_update_test, app_rpc_thread_read_test, app_rpc_test, app_host_remnants_test, session_reads_test, app_rpc_effort_resume_test, app_host_mutation_receipts_test (+8 more) |
| HB-06b | `hub-root-rest-1` 6 | +20 | `cmd/evener-hub/`: e2e_manager_session_test |

#### HB-10. Hub fuzz targets that ignore their input

Lane 8. Net -591 over 2 PRs. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: FuzzAuthInstancesFactories ignores its input and discards about 80 results; FuzzWebMutatingHandler reaches no mutating route; Four fuzz files are selector-driven unit tests, some with no assertions.
- **Proof:** Refresh window 5 min to 1 min: the moved status table's 3-minute row fails. Accept `compact` without the capability: the named row fails. A mutating AppWire handler that panics on its params: `FuzzAppWireDispatch` seeds fail. Remove rows 264, 535, 542, 544, 545, 547 and 548 of `fuzz-targets.txt` and fix `fuzzing.md:162`.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzAuthInstancesFactories`, `FuzzRPCThreadsHandlers`, `FuzzRPCThreadsHelpers`, `FuzzSessionLive`, `FuzzSpawnMainHelpers`, `FuzzThreadData`, `FuzzWebMutatingHandler`. **Keep** `FuzzAppWireDispatch`: it is the survivor named above; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/12-whole-codebase-fuzzing-coverage.md`, `docs/design/plans/13-structural-fuzz-leverage.md`, `docs/developing-evener/fuzzing.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-10 (2 PRs, split by file) | `hub-root-rest-1` 2; `hub-root-rest-3` 6, 7, 8 | -591 | `cmd/evener-hub/`: auth_instances_fuzz_test, web_mutating_fuzz_test, web.go, rpc_threads_fuzz_test, spawn_main_fuzz_test, web_workspace.go, thread_data_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt (+3 more) |

#### HB-11. Coverage-wave files at the hub root

Lane 8. Net -1,396 over 3 PRs. Risk: medium-high. Gate: none. Depends on: HB-01, HB-06, CV-03.

- **Steps:** Recipe D. Largest pieces: Daemon-log coverage and gaps files repeat the behavior file, with one permanently skipped test; web_covtest_test.go is a statement-coverage file of one-row clones; Coverage-labelled relay files, including one test that cannot fail.
- **Proof:** Split into spawn/web, project-delete/relay, and the rest. Survivors: project-delete 426, 507, 1096, 1657 and `web_api_delete_helpers_test.go:69,128`; daemon-log keep `coverage:401` (only `io.ErrUnexpectedEOF` case), drop `gaps:148`; relay backoff `TestRelayRetryBackoffCapsAtFiveSeconds`; new finish table must fail when the `once` is removed; image keys must fail when URL is preferred over SHA. Replace the `..` test with a direct handler call.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`, `test/scenarios/model-picker-recent-reflects-last-5-global.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-11a (2 PRs, split by file) | `hub-root-rest-2` 4; `hub-root-rest-3` 3, 4, 9, 5; `hub-app-threads-relay-auth-1` 3, 24; `hub-app-threads-relay-auth-2` 18; `hub-app-rest` 20 | -1,371 | `cmd/evener-hub/`: web_covtest_test, spawn_daemonlog_coverage_test, project_delete_gaps_test, app_credentials_coverage_test, spawn_daemonlog_gaps_test, app_relay_coverage_test, app_relay_test, project_delete_test (+18 more) |
| HB-11b | `hub-app-rpc` 20 | -25 | `cmd/evener-hub/`: app_rpc_gaps_test |

#### HB-13. Tests of test-only code

Lane 8. Net -1,915 over 3 PRs. Risk: medium. Gate: Decision for the marked PR only: Harness self-tests. Depends on: CV-03.

- **Steps:** Recipe D. HB-13b, in order: add the reap table; delete the cleanup tests, the barrier code and the Windows stub; then remove the helper's other hooks, which are the `-manager-cleanup-process-config` and `TestManagerReadinessCleanupProcessHelper` alternatives in the two awk identity checks (`app_host_deploy_e2e_test.go:951`, `:982`) with their rows in `TestHostHubKillRecognizesOnlyOwnedArgv`, and the `managerCleanupServeHelperEnv` constant and branch (`testmain_test.go:39`, `:418`). Keep that kill test and the two `TestHostHubProcessProbe*` tests. Largest pieces: 1,207 lines test cleanup helpers that exist only in test files; Eleven tests check only test harness code; Dead lock-trace diagnostic with 104 lines of its own tests.
- **Proof:** For root-rest-2-1, first add a stubbed reap table: loosen the config comparison to a prefix match in kill and in reap; the substring rows must fail. root-rest-2-10 moves literals first: drop one of `RollupLive`, `RollupAttn`, `Worktrees` from the merge. root-rest-1-7: confirm one consumer fails if `managerToolResult` skips a newer refusal, else keep that 14-line test. The harness self-tests question gates root-rest-2-1 and three of the root-rest-1-7 tests. Everything else has no product behavior; equal package coverage is the proof.
- **Registries:** `testing-budget.json` per-test ceilings and `HubIntegrationRun` if a listed test goes. `fuzzcov-ignore.txt`: none.
- **Docs:** files that name these tests: `test/scenarios/web-goal-set-and-complete.md`, `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.
- **Shares test files with other lanes:** CI-12, HB-45, GO-B11.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-13a **gated: Harness self-tests** | `hub-root-rest-1` 7 | -375 | `cmd/evener-hub/`: daemon_retirement_e2e_test, e2e_manager_stop_test, e2e_turn_control_test, device_pairing_e2e_test, e2e_manager_session_test, e2e_manager_roster_test, e2e_manager_completion_test, doc_worktree_integration_test (+2 more) |
| HB-13b **gated: Harness self-tests** | `hub-root-rest-2` 1 | -987 | `cmd/evener-hub/`: manager_readiness_cleanup_test, testmain_test, app_host_deploy_e2e_test, manager_readiness_cleanup_windows_test |
| HB-13c | `hub-app-host-b` 4, 16, 18; `hub-app-host-a` 19, 20; `hub-app-rpc` 11; `hub-root-rest-3` 19; `hub-root-rest-2` 10 | -553 | `cmd/evener-hub/`: testmain_test, app_rpc_test, navigation_projection_test, app_host_pipeline_endpoint_e2e_test, app_host_pipeline_container_e2e_test, app_host_deploy_e2e_test, app_host_disposable_e2e_test, app_host_remnants_test (+8 more) |

#### HB-14. Dead branches and unused code

Lane 8. Net -134 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe D. Largest pieces: Allocation-count test and a rendezvous test living in hubcore; SameRegistrationAndPresence has no production caller; Windows skips are dead code.
- **Proof:** Change the run-dir suffix in `rendezvous.DefaultDir`: `TestDefaultDir_RespectsHome` fails. Add a PresenceEpoch compare to `SameRegistration`: `TestSameRegistrationDistinguishesIncarnations` fails.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzLoadStore`; `make fuzz-gap-check` watch: every target in `cmd/evener-hub/internal/hostops` is in these files, so a decoder package needs a kept or new real target; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`.
- **Shares test files with other lanes:** HB-07, HB-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-14 | `hub-app-rest` 9, 21; `hub-internal-hubcore-appsource-2` 18, 16; `hub-internal-rest` 18, 19 | -134 | `cmd/evener-hub/`: app_archive_test, app_plugins_test, app_write_applied_test; `cmd/evener-hub/internal/hubcore/`: past_test, roster_test, past_skips_test; `cmd/evener-hub/internal/hostops/`: store_fuzz_test; `cmd/evener-hub/internal/hostreg/`: incarnation_test (+5 more) |

#### HB-46. Tutorial tests: one owner per journey

Lane 8. Net -448 over 2 PRs. Risk: low. Gate: Decision for the marked PR only: Harness self-tests. Depends on: CV-03.

- **Steps:** Recipe D. From `GAPS.md` 2.3. HB-46a: `TestTutorialConfigEffectiveLaunch` and `TestTutorialExtensionEffects` run the CLI journeys that `TestTutorialTours` already runs on pull requests through `docs.yml`. First confirm that the docs job is required for merge. If it is not, keep the default copies. Record the coverage change, because the docs job may not feed coverage. HB-46b: 13 default-suite tests, 442 lines, mostly check tutorial scaffolding. `testing.md` bars tests of test-only helpers, while `areas/hub-go.md` says to keep the tutorial oracles, so this waits for an answer. Name a survivor for each. Decide `TestTutorialConfigRunningIdentityBeforePromptSave` (79 lines) on its own, because it starts a real hub and daemon. Keep `TestTutorialProviderDiscoveryOwned` and `TestTutorialChildScratchOwnership`, which run the real registry and sandbox sweep, plus `TestTutorialHubTokenRotationRunbook` and `TestTutorialExtensionMCPFailures`.
- **Proof:** Ignore the configured round limit at launch, then drop the skill result: the docs job's configuration and extensions tours must each fail.
- **Shares test files with other lanes:** HB-45. If HB-46b goes ahead, HB-33d drops its fold of the three checkpoint-refusal tests.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-46a | none; `GAPS.md` 2.3 | -6 | `cmd/evener-hub/`: tutorial_config_test, tutorial_extensions_test |
| HB-46b **gated: Harness self-tests** | none; `GAPS.md` 2.3 | -442 | `cmd/evener-hub/`: tutorial_tours_test, tutorial_receipt_test, tutorial_driver_test, tutorial_daily_test, tutorial_extensions_test, tutorial_config_identity_test, tutorial_recovery_provider_test |

### Wave 0, lane 9: Hub internal packages

#### HB-04. Quarantine refusal rows fail for their own reason

Lane 9. Net -100 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Most quarantine refusal rows pass with their check deleted.
- **Proof:** Delete each `case` in `readQuarantineIntent` (`quarantine.go:810-843`) and each check in `assembleCustody` (`custody.go:197-306`) in turn; the row of that name must fail. An unmodified control row must be accepted. List rows a later check still refuses, and merge or drop them.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-04 | `hub-internal-rest` 1 | -100 | `cmd/evener-hub/internal/hostops/`: quarantine_intent_arms_test, quarantine_artifacts_test, quarantine.go, quarantine_custody_records_test, quarantine_evidence_epoch_test |

#### HB-05. sshconn restart and bootstrap refusals look for the real relaunch

Lane 9. Net -270 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: sshconn's fake host models commands production never runs, so 'no restart' checks cannot fail; Nothing proves AttachUnderGate(explicit=false) leaves a stopped hub alone; The current protocol version is hardcoded in sshconn fixtures.
- **Proof:** Repoint assertions at the nohup relaunch first. Issue the relaunch before the no-recorder refusal (`gate_test.go:649` must fail) and before the dirty-controller refusal. Hardcode `true` at `ensure.go:365`: the rewritten `attach_under_gate_test.go:512` must fail. Only then delete the dead op kinds; BINDIR survivor is `TestInstallerPreservesSymlinkedInstallLayout`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-05 | `hub-internal-rest` 2, 21, 3 | -270 | `cmd/evener-hub/internal/sshconn/`: deploy_test, fakes_test, gate_test, deploy_dirty_controller_test, version_test, operations_recovery_test, installer_embedded_test, manager.go (+5 more) |

#### HB-08. Run the hubedge, fspaths and hostlock checks as ordinary tests

Lane 9. Net -172 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: 76 behavior checks are hidden from make test inside fuzz selector targets; ValidateLaunchPath is tested again from the hub package.
- **Proof:** Make `AuthGuard` accept any cookie: `make test` must fail (it passes today). Return `Valid: true` on the `os.Stat` error: the renamed `TestValidateLaunchPath` must fail before the four hub copies go.
- **Registries:** Drop the three selector rows. Check the `testing-budget.json` rows of all three packages from CI.
- **Shares test files with other lanes:** HB-06.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-08 | `hub-internal-rest` 4; `hub-app-rpc` 15 | -172 | `cmd/evener-hub/`: app_rpc_thread_start_test; `cmd/evener-hub/internal/fspaths/`: app_paths_test, app_paths_program_fuzz_test, behavior_program_fuzz_test; `cmd/evener-hub/internal/hubedge/`: behavior_program_fuzz_test; `cmd/evener-hub/internal/hostlock/`: behavior_program_fuzz_test; `scripts/lib/`: gate-surface-lib.sh; `scripts/fuzz/`: fuzz-targets.txt (+2 more) |

#### HB-07. Run the hubcore and appsource scenarios as ordinary tests

Lane 9. Net -295 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: 309 deterministic tests are hidden behind two Fuzz wrappers and skip make test and the race lanes; 263 deterministic tests run only through one fuzz target keyed by list index; The fuzz gap gate accepts a scenario list, hiding that appsource's remote JSON decoders have no fuzz target.
- **Proof:** Two PRs, hubcore then appsource. Inventory diff maps all 265 hubcore and 46 appsource bodies to one `Test` each. Remove the copy-on-write in `PastIndex.UpdateMeta`: `TestUpdateMetaConcurrentWithRebuildIsRaceFree` must fail under `-race`. Keep `FuzzBuildTree` and `FuzzHubcorePersistFS`. Rebaseline `testing-budget.json`.
- **Registries:** Drop the hubcore and appsource selector rows. Add the row for the new appsource JSON decoder target in the same PR, or `make fuzz-gap-check` fails. Raise the `hubcore` and `appsource` rows in `testing-budget.json` from CI, since this work moves into `make test`.
- **Docs:** files that name these tests: `test/scenarios/status-vocabulary-roundtrip.md`.
- **Shares test files with other lanes:** HB-14.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-07 (2 PRs, split by file) | `hub-internal-hubcore-appsource-1` 1; `hub-internal-hubcore-appsource-2` 1; `x-fuzz-and-programs` 12 | -295 | `scripts/fuzz/`: fuzz-targets.txt; `cmd/evener-hub/internal/hubcore/`: tree_test, scenarios_fuzz_test, roster_test, past_test; `cmd/evener-hub/internal/appsource/`: appsource_program_fuzz_test, remote_hub_refs.go; `scripts/lib/`: gate-surface-lib.sh (+10 more) |

#### HB-09. hubcore gaps: needs-you exclusion, clone aliasing, rebuild race

Lane 9. Net -45 over 1 PR. Risk: low. Gate: none. Depends on: HB-07.

- **Steps:** Recipe R. Largest pieces: Four needs-you exclusion assertions look vacuous since plain awaiting left the tier; CloneLiveEntry promises no aliasing but has no exhaustive test; Rebuild/UpdateMeta race test has no assertion.
- **Proof:** Drop `roots.IsNested` from `tierEligible`, drop the session decision, drop the SessionID guard: each must fail its named test. Delete each clone line in `CloneLiveEntry` in turn: the exhaustive test names the field.
- **Shares test files with other lanes:** HB-14.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-09 | `hub-internal-hubcore-appsource-2` 2, 5, 15 | -45 | `cmd/evener-hub/internal/hubcore/`: tree_test, tree.go, root_index_test, roster.go, activity_test, pending_question_test, resting_failure_test, roster_test (+1 more) |

#### HB-12. Coverage-wave files in appsource

Lane 9. Net -870 over 1 PR. Risk: medium-high. Gate: none. Depends on: HB-07, CV-03.

- **Steps:** Recipe D. Largest pieces: Local daemon error mapping and thread helpers are tested several times over by coverage-wave files; Seven list-projection files are one table; relay_session_gaps pins guard arms already covered by behavior tests.
- **Proof:** After the scenario rename, so survivors run in `make test`. Drop `isTransportLoss` from `localDaemonDialError`; drop the CloseError arm; `CancelQueued` skips `entryForRef`; clear `Ref` before `InterruptTurn` forwards; drop each list-projection copy in turn.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/research/2026-09-10-skills-implementation-study.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-12 | `hub-internal-hubcore-appsource-1` 2, 3, 4, 14, 5, 18 | -870 | `cmd/evener-hub/internal/appsource/`: local_daemon_gaps_test, coverage_completion_test, local_daemon_test, relay_session_gaps_test, relay_session_test, registry_test, cov_rp_local_helpers_test, transport_loss_test (+15 more) |

### Wave 0, lane 10: AppWire and server

#### GO-A3. Queued sends and teardown

Lane 10. Net -51 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Queued-send tests can pass without the send ever queueing; Stall advisory test allows five extra advisories and sleeps 350 ms; Write-timeout teardown test cannot fail when the write timeout is gone.
- **Proof:** Delete the `ctx.Done` arms in `Send` and `acquireSendSlot`; drop the send loop's deferred cancel; turn the stall timer into a ticker.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A3 | `server-appwire-internalapp-1` 2; `server-appwire-internalapp-2` 1, 3 | -51 | `internal/appserver/`: websocket_worker_queue_test, websocket_worker_cap_test, server.go, websocket_send_test; `appwire/`: stream_transport_test, client_presend_test, stream_transport.go, client.go |

#### GO-A6. Delete the turn-rule fake

Lane 10. Net -360 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Tests assert turn rules that exist only in a test fake, two of them opposite to production.
- **Proof:** Drop the running-turn refusal in the Session accept path; `TestAcceptBehindProcessLocalTurnStillRefused` must fail. Other survivors: the two idle-wake tests, `TestInterruptIsRefusedOnASettledSession`, `TestAppWireMutationReplayTable`.
- **Docs:** files that name these tests: `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** DF-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A6 | `server-appwire-internalapp-3` 1 | -360 | `server/`: appwire_server_test, appwire_mutation_test_helpers_test, subscription_admission_resolution_test; `agent/`: session_client_mutation_input.go |

#### GO-A7. Dead cancel function

Lane 10. Net -200 over 1 PR. Risk: low. Gate: none. Depends on: GO-A6.

- **Steps:** Recipe R. Largest pieces: Capability tests restate one rule in nine places, one with an assertion that can pass vacuously; Server.cancelFunc and SetCancelFunc are written and never read in production.
- **Proof:** Derive Steer from the Queue callback; the steer-only row must fail.
- **Docs:** files that name these tests: `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** DF-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A7 | `server-appwire-internalapp-3` 3, 11 | -200 | `server/`: appwire_runtime_test, server.go, appwire_server_test; `cmd/evener/`: serve.go, serve_test |

#### GO-B2. appwire sweeps

Lane 10. Net -574 over 1 PR. Risk: medium. Gate: none. Depends on: GO-A3, CV-03.

- **Steps:** Recipe D. Largest pieces: Coverage-sweep seeds re-run ordinary tests inside fuzz replay and keep test-only production seams alive; Two fuzz targets test a fake transport; Orphan fuzz corpus and a misnamed paging test.
- **Proof:** Skip the graceful close on an abnormal `Recv` error; `TestWebSocketReceiveCloseModes` must fail. Deleting all of `ScriptedTransport` saves about 219 more, counted in x-go-test-kits-11. **Must land before every GO-D item**, because the sweeps call tests that those items delete.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzScriptedTransportEdges`, `FuzzScriptedTransportLifecycle`. **Keep** `FuzzProject`, `TestRouterSeqFuzz` and the other targets in these files: the findings remove only the sweeps those files call. `make fuzz-gap-check` watch: both targets in `appwire/appwiretest` go; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/fuzzing-toolkit-design.md`, `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/07-nightly-ci-automation.md`, `docs/design/plans/12-whole-codebase-fuzzing-coverage.md`, `docs/developing-evener/fuzzing.md`.
- **Shares test files with other lanes:** CI-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B2 | `server-appwire-internalapp-1` 1, 18, 20 | -574 | `appwire/`: registered_coverage_evenerfuzz_test, frame_fuzz_test, ws_transport.go, frame_recorder.go; `appwire/appwiretest/`: scripted_transport_fuzz_test; `internal/appprojector/`: project_fuzz_test; `internal/appserver/`: appstack_seqfuzz_test, router_seqfuzz_test (+6 more) |

### Wave 0, lane 11: llm

#### GO-A2. Strict-schema gate

Lane 11. Net -65 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Fifteen TestStrictExpressible rows are refused at the root instead of for the defect they name, and one is stale; The nested-anyOf refusal test never nests an anyOf, so the object-branch refusals are unpinned.
- **Proof:** Skip the check on object branches; return true for nil branches; allow properties on a typeless branch. Each must fail the nested table. Then one mutation per closed row.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzResponsesBuildBody`.
- **Docs:** files that name these tests: `docs/design/plans/10-raising-detection-power.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A2 | `llm-2` 1, 2 | -65 | `llm/providers/internal/openaichat/`: strict_expressible_test, strict.go; `llm/providers/responses/`: requestbuild_fuzz_test |

#### GO-A8. llm oracles

Lane 11. Net -160 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Seven copies of the tool-batch harness, and the unknown-tool test proves nothing; Credential sanitizer tests cannot see the loss of one secret variant; Nine tests panic under -count=2 because they register fixed ids.
- **Proof:** Return nil for the Authorization payload; treat unknown tools as read-only; run once with `-count=2`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A8 | `llm-1` 2, 5, 7 | -160 | `llm/`: client_applylive_test, api_attempt_sanitize_test, protocols_test, generate_tool_calls_test, api_attempt_test, generate.go, protocols.go, client_emitted_price_test |

#### GO-B1. llm replays

Lane 11. Net -785 over 2 PRs. Risk: medium-high. Gate: none. Depends on: GO-A8, CV-03.

- **Steps:** Recipe D. Largest pieces: Four fuzz targets ignore or barely use their input, and much of them asserts nothing; FuzzRootScenarioReplay runs 271 ordinary tests a second time and keeps them serial; FuzzRootScenarioReplay reruns 272 package tests and keeps them serial.
- **Proof:** The replay file: equal coverage and equal list of plain tests. `replayClientConfigEdges` goes with its own file. Others: move the asserted cases first, including the negative `MaxToolRounds` clamp and `StreamReadSSEOptions`. Drop the `FINISH` fallback; the moved test must fail. Add `t.Parallel()` only where no seam, env or default transport is touched.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzRootScenarioReplay`, `FuzzClientConfigEdges`, `FuzzCoreContracts`, `FuzzGenerateEdges`, `FuzzGenerateObjectResidual`, `FuzzRetry`, `FuzzRetryDelay`, `FuzzRetryStream`, `FuzzStreamGenerateCoverage`, `FuzzRetryStreamCore`; `coverage-floors.txt`: lower the `llm` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B1 (2 PRs, split by file) | `llm-1` 1, 22, 3; `llm-3` 1, 22, 2 | -785 | `scripts/fuzz/`: fuzz-targets.txt; `llm/`: client_config_edges_fuzz_test, all_tests_replay_fuzz_test, stream_generate_coverage_fuzz_test, stream_generate.go, classify_test; `scripts/coverage/`: coverage-floors.txt; `./`: testing-budget.json (+7 more) |

### Wave 0, lane 12: evener CLI and daemon

#### GO-A4. Delegate stop and EINTR

Lane 12. Net +12 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: The Linux EINTR cancellation test never polls; The second stop in the delegate-stop test waits on a file the first child already wrote.
- **Proof:** Delay the second child's prompt; compute `remaining` once before the loop.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A4 | `evener-cli-2` 13; `go-rest-3` 5 | +12 | `cmd/evener/`: serve_acp_delegation_stop_shutdown_test; `internal/daemonprocess/`: process_wait_linux_test, process_linux.go |

#### GO-B4. `cmd/evener` coverage files

Lane 12. Net -1,670 over 2 PRs. Risk: medium-high. Gate: none. Depends on: GO-A4, CV-03.

- **Steps:** Recipe D. Largest pieces: Nine fuzz targets replay fixed scenarios and exist only for coverage; Real behavior checks run only under the evenerfuzz tag, inside coverage-wave files.
- **Proof:** Convert first: exit-code table, dispatch, run seams, task aggregate, client closer, native cancel and drain, failed rendezvous registration. Mutations: swap two exit codes; pick the last in-progress task; swap Cancel and Drain. Delete both slices' files together, since they share `exactServe*`.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzLaunchCheckProgram`, `FuzzMainSeedCoverage`, `FuzzOpenAIAuthCommandCoverage`, `FuzzPluginCommandSeedCoverage`, `FuzzRunCoverage`, `FuzzRunServeExactCoverage`, `FuzzSandboxHelpers`, `FuzzRootCommandSeedCoverage` (+3 more). **Keep** `FuzzRegistrationSessionID`, which checks real input, and `FuzzRegistrationLifecycle`: `evener-cli-1` 7 would delete the second, but GO-F5 (`evener-cli-1` 23) uses it as a survivor and `areas/go-other.md` lists it to leave alone. `make fuzz-gap-check` watch: every target in `cmd/evener/internal/launchcheck` is in these files, so a decoder package needs a kept or new real target; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Shares test files with other lanes:** CI-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B4a | `evener-cli-1` 7 | -1,150 | `scripts/fuzz/`: fuzz-targets.txt; `cmd/evener/`: main_coverage_fuzz_test, run_coverage_fuzz_test, openai_auth_coverage_fuzz_test, plugincmd_coverage_fuzz_test, seed_coverage_fuzz_test, runserve_exact_fuzz_test, sandbox_fuzz_test (+2 more) |
| GO-B4b | `evener-cli-2` 6 | -520 | `cmd/evener/`: serve_residual_fuzz_test, serve_state_test, serve_coverage_fuzz_test, upgrade_seed_coverage_fuzz_test; `scripts/fuzz/`: fuzz-targets.txt |

### Wave 0, lane 13: Go tools, plugins, root scripts

#### GO-A1. Stop signalling group 9999

Lane 13. Net -20 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: A unit test sends SIGTERM to real process group 9999 on every run.
- **Proof:** Drop the `Terminate` call in `add`; a new test with a real child group must fail. No test covers this today.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A1 | `go-rest-1` 1 | -20 | `cmd/evener-dev/`: agentshards_coverage_test, agentshards.go, agentshards_gaps_test, agentshards_edges_test |

#### GO-A5. selfupdate locking

Lane 13. Net -40 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: selfupdate: concurrency, atomicity and cancellation tests do not prove their names; selfupdate: coverage-named file, with one subtest that can reach the network.
- **Proof:** Remove the lock call at `update.go:637`; the new held-lock test must fail. Survivors for the rest: `TestInstallRollsBackWhenTheEntrypointSwapFails`, `TestInstallStopsForACallerThatLeft`. Point the three Upgrade subtests at a closed local server so none can reach GitHub.
- **Registries:** `fuzz-targets.txt`, only if a target becomes a `Test` or goes. Registered in these files: `FuzzResolveTarget`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A5 | `go-rest-4` 3, 5 | -40 | `internal/selfupdate/`: install_lock_test, cov_rhub_selfupdate_test, upgrade_bounds_test, update_test |

#### GO-A9. Codeworker cap

Lane 13. Net -100 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Concurrency-cap tests wait on timers and still pass if concurrency drops to 1.
- **Proof:** Set the cap to 1, then to 17. Today 1 passes.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-A9 | `go-rest-2` 4 | -100 | `internal/codeworker/`: bootstrap_diagnostics_test; `agent/internal/codemode/`: bootstrap.js |

#### GO-B3. Small replay targets

Lane 13. Net -830 over 2 PRs. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: Five fuzz targets only re-run named unit tests; Registered fuzz targets that replay unit tests or finite selectors; FuzzPackageUnion replays ordinary tests.
- **Proof:** No Test may disappear except recorded ones; 60 scenario names appear. First move the oracle call counts, the `fieldsOf` cases and the asset roots, and add a case-folding check to credentials.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzAuthOpenAISeedReplay`, `FuzzDoctorCoverage`, `TestHarvestProgramScenarios`, `TestRegistryProgramScenarios`, `FuzzInternalCheckCoverage`, `FuzzLLMCallCoverage`, `FuzzCmdutilScenarioReplay` (+7 more). **Keep** `FuzzHarvestProgram`, `FuzzRegistryProgram`, `FuzzSchemaGeneration`, `FuzzFaultSequence` and `FuzzRegistrySemanticRoundTrip`, which take real input. GO-G6 owns `FuzzCmdutilCoverage`; `make fuzz-gap-check` watch: every target in `fuzz/fault`, `fuzz/oracle`, `fuzz/schemagen`, `fuzz/typegen`, `internal/appwiredoc` is in these files, so a decoder package needs a kept or new real target; `fuzzcov-ignore.txt`: review the entry for `cmd/evener-fuzz-harvest`, `fuzz/typegen`; `coverage-floors.txt`: lower the `.`, `auth`, `fuzz` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/05-unified-schema-registry.md`, `docs/internals/simplification-audit.md`, `test/scenarios/evener-doctor-forensics.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B3 (2 PRs, split by file) | `go-rest-1` 2, 22; `go-rest-4` 9; `go-rest-3` 17; `go-rest-2` 11 | -830 | `scripts/fuzz/`: fuzz-targets.txt; `internal/credentials/`: store_test; `auth/openai/`: seed_replay_fuzz_test; `cmdutil/`: coverage_program_fuzz_test; `cmd/evener-doctor/`: coverage_fuzz_test; `cmd/llmcall/`: coverage_fuzz_test; `cmd/evener-internalcheck/`: coverage_fuzz_test; `scripts/coverage/`: coverage-floor.sh (+14 more) |

#### GO-B5. launchconfig checks

Lane 13. Net -225 over 1 PR. Risk: medium. Gate: none. Depends on: CI-03.

- **Steps:** Recipe D. Largest pieces: 108 launchconfig checks are hidden behind one fuzz target and do not run in make test; launchconfig per-field merge tests repeat the reflective field suite.
- **Proof:** Break one merge line; `make test` must name a failing test. Remove the `LaunchConfigThreeStateRoundTrip` skip token or that test stays hidden.
- **Registries:** Drop the launchconfig selector row, keep `make fuzz-gap-check` green, and remove the `LaunchConfigThreeStateRoundTrip` skip token.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`, `docs/design/plans/12-whole-codebase-fuzzing-coverage.md`, `docs/developing-evener/coverage.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B5 | `go-rest-3` 1, 15 | -225 | `internal/launchconfig/`: merge_coverage_test, behavior_program_fuzz_test, io_fuzz_test, layer_fields_test, coverage_test; `scripts/fuzz/`: fuzz-targets.txt; `internal/devtool/gatesurface/`: gatesurface.go; `scripts/coverage/`: coverage-floors.txt (+3 more) |

#### GO-B6. plugins coverage files

Lane 13. Net -1,150 over 1 PR. Risk: medium-high. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: plugins coverage_* fuzz files and the production seams that exist only for them; Four plugins tests sleep to make sure a waiter is blocked.
- **Proof:** Port ten behaviors first. Remove the backoff cap, the seed recheck, the `List` sort and each error return in turn. Then use `lockSleep` as the "waiter is blocked" signal.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzAtomicGitCoverage`, `FuzzDoctorGCCoverage`, `FuzzPluginsInstallCoverage`, `FuzzPluginsMarketplacesCoverage`, `FuzzPluginsMiscCoverage`, `FuzzCoverageSourceManifestUnion`; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B6 | `go-rest-3` 4, 6 | -1,150 | `internal/plugins/`: locks.go, coverage_marketplaces_fuzz_test, coverage_install_fuzz_test, coverage_misc_fuzz_test, coverage_source_manifest_fuzz_test, coverage_doctor_gc_fuzz_test, coverage_atomic_git_fuzz_unix_test, doctor.go (+6 more) |

#### GO-B7. maketargetsdoc

Lane 13. Net -1,000 over 1 PR. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. **Port first**, into the existing test files:
  - `makefile/parse_test.go`: the `RuleShape` table (`main_gaps_test.go:1003`; `internal/devtool/repoaudit/makefiletargets.go:24` uses that function too); one source-to-sentinel table covering non-comment line, directive, target variable, no summary, unannotated, unattached, continuation and malformed line; a `HasFields` table with one row per field.
  - `render_test.go`: one `RewriteRegion` and region-marker sentinel table, plus the empty-body case.
  - `main_test.go`: rewrite error, read-only doc write failure, sorted `filesWithSuffix`, no-op rewrite, wrong-doc and malformed-marker sentinels, and a missing-doc test with an annotated fixture. Today's missing-doc test fails earlier, for another reason.

  Then delete the three files. Largest pieces: Three maketargetsdoc coverage files restate the real tests.
- **Proof:** Swap two sentinels; drop `Requires` from `HasFields`; drop the non-comment detach return; drop the empty-body guard; make `RuleShape` accept a comment line.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B7 | `go-rest-3` 3 | -1,000 | `internal/maketargetsdoc/`: main_gaps_test, main_edges_test, main_coverage_test, main_test, render_test; `internal/maketargetsdoc/makefile/`: parse_test, parse.go |

#### GO-B8. mergeq fixture checker

Lane 13. Net -1,110 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe D. Replace `fixtureExecDir(t)` with `t.TempDir()` in `gh_test.go` and `gh_drain_unix_test.go`, then delete the directory-trust helpers and `TestMergEQFixtureBaseIsTrustedAndExecutable`. Keep `writeExecutable` and `pidGone`. Largest pieces: mergeq tests its own fixture's directory-trust and ACL checker.
- **Proof:** No production code involved. Confirm each child is gone before returning, or `t.TempDir` cleanup can fail. State that a noexec `TMPDIR` is no longer supported for these tests.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B8 | `go-rest-3` 2 | -1,110 | `internal/devtool/mergeq/`: gh_test, gh_drain_unix_test |

#### GO-B9. Timing comparer

Lane 13. Net -700 over 1 PR. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: The timing comparer's verdicts are tested twice, the second time through bash.
- **Proof:** Commit 1 adds the missing in-process rows. Commit 2 deletes shell twins, one mutation per group. Use a 2x CPU case; the existing 10x case would miss a loosened threshold.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** CI-07.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B9 | `go-rest-4` 1 | -700 | `./`: timingbudget_test; `cmd/evener-dev/`: timingcompare_test; `scripts/gate/`: test-timing-budget.sh |

#### GO-B10. Fluency coverage target

Lane 13. Net -471 over 1 PR. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: FuzzFluencyCoverage asserts nothing; A parallel test swaps os.Stdout.
- **Proof:** Only panic detection on `runLiveKickLoop` is lost; say so in the PR.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzFluencyCoverage`; `fuzzcov-ignore.txt`: review the entry for `tools/tool-fluency/cmd/evener-fluency`; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B10 | `go-rest-4` 2, 19 | -471 | `tools/tool-fluency/cmd/evener-fluency/`: rank_test, coverage_program_fuzz_test, prose_stats_test; `scripts/fuzz/`: fuzz-targets.txt |

#### GO-B11. Tests of fakes and fixtures

Lane 13. Net -1,385 over 2 PRs. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: A 788-line file tests the cleanup of another test's fixture; Coverage-named tests of the e2e fakes; More tests whose subject is test-only code.
- **Proof:** Force an early fatal once in the tool-result fixture; its join deadline must report. Skip the scrub of one variable; the new `sandboxtest` test must fail.
- **Registries:** `fuzzcov-ignore.txt`: review the entry for `test/e2e/fake429`, `test/e2e/fakellm`, `test/e2e/fakellm/cmd`; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Shares test files with other lanes:** HB-13.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B11 (2 PRs, split by file) | `go-rest-4` 15; `evener-cli-2` 1, 12; `evener-cli-1` 17 | -1,385 | `cmd/evener/`: serve_tool_result_cleanup_unix_test, serve_retirement_process_test, testmain_scrub_test; `docs/developing-evener/`: testing.md; `test/e2e/fakellm/`: fakellm_coverage_test, fakellm_covtest_test; `test/e2e/fakellm/cmd/`: run_coverage_test; `test/e2e/fake429/`: main_coverage_test (+5 more) |

#### GO-B12. promoter and identifier

Lane 13. Net -325 over 1 PR. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: fuzz/promoter/coverage_fuzz_test.go is four switch tables that partly repeat unit tests; identifier has coverage-labelled test files with redundant cases; ID domain table exists three times and the untagged copies omit turn and round.
- **Proof:** Swallow each store error; remove each pointer check; give turn ids a wrong prefix.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzBucketStorePersistence`, `FuzzGoTestEmission`, `FuzzPersistPaths`, `FuzzPromoterOutcomes`, `FuzzIdentifierDomainIDs`, `FuzzJobIDBoundary`; `make fuzz-gap-check` watch: every target in `fuzz/promoter` is in these files, so a decoder package needs a kept or new real target; `fuzzcov-ignore.txt`: review the entry for `fuzz/promoter`; `coverage-floors.txt`: lower the `fuzz`, `identifier` row by hand if the after-report is below it.
- **Docs:** files that name these tests: `docs/design/plans/07-nightly-ci-automation.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B12 | `go-rest-2` 12, 13, 14 | -325 | `fuzz/promoter/`: coverage_fuzz_test, persist_test; `identifier/`: git_coverage_test, domains_test, identifier_covtest_test, project_coverage_test, git_test, project_test (+2 more) |

#### GO-B13. Installer tests

Lane 13. Net -495 over 2 PRs. Risk: medium. Gate: none. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: install_test.go repeats its preamble eight times and two download-failure cases; Installer platform and layout cases live only in a finite fuzz target; checksums.txt download failure is untested; Install test hashes the developer's node_modules twice, and the hasher has its own test.
- **Proof:** Remove each `install.sh` refusal in turn. Adds the missing `checksums.txt` failure and relative-prefix rows. Land before the root move.
- **Registries:** `fuzz-targets.txt`, remove only the rows of targets this item deletes. Registered in the cited files: `FuzzInstallScript`; `make fuzz-gap-check` watch: every target in `.` is in these files, so a decoder package needs a kept or new real target; `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Shares test files with other lanes:** CI-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-B13 (2 PRs, split by file) | `go-rest-2` 6, 7, 8 | -495 | `./`: install_test, install_fuzz_test, install.sh; `scripts/fuzz/`: fuzz-targets.txt |

### Wave 0, lane 15: Shared client (TypeScript)

#### CL-02. Client live-frame tests use `testHydrateV6`

Lane 15. Net -90 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Fold the two escalation cases. Delete 1843 (survivor: `reducer.history.test.ts:1454`). Correct the stale comments at `reducer.test.ts:4275` and `MN/liveImages.test.ts:153`.
- **Proof:** Clear `pendingEscalations`, then `askPending`, then item images in the merged path; each rebased test fails where today's passes.
- **Docs:** files that name these tests: `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-02 | `appwire-client-ts-2` 1 | -90 | `appwire-client/typescript/`: reducer.test.ts, transcriptHistory.ts, reducer.ts; `appwire-client/typescript/testing/`: reducerTestKit.ts |

#### CL-05. Trace the lost "live updates unavailable" warning

Lane 15. Net +40 over 1 PR. Risk: low. Gate: none. Depends on: CL-04.

- **Steps:** Recipe R. Trace, then decide the surface. **Covers the web, native and iOS clients**, because `applyWarning` in `ThreadReducer.swift:338` has the same rule. Trace the Swift side first: the comment on `applyWarning` says versioned models show warnings as overlay notices, and `ThreadStore.swift:224` records a warning itself only when no active turn is shown. The hub sends this warning directly (`cmd/evener-hub/app_rpc.go:1852`), so check whether any overlay carries it. If it is lost, `ThreadHistoryTests.swift:881` and the TypeScript case at `reducer.history.test.ts:1454` pin the bug and change with the fix. Add one client test for exposed state; delete or keep-as-legacy the two warning tests.
- **Proof:** A versioned model with an active turn exposes the warning, in TypeScript and in Swift.
- **Docs:** `docs/product/browser-data-flows.md` if the surface changes.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-05 | `appwire-client-ts-2` 19 | +40 | `appwire-client/typescript/`: reducer.ts, reducer.history.test.ts; `cmd/evener-hub/`: app_rpc.go; `mobile-native/src/conversation/state/`: conversation.ts; `ios/Packages/EvenerKit/Sources/EvenerCore/Thread/`: ThreadReducer.swift, ThreadStore.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Thread/`: ThreadHistoryTests.swift. The net leaves out any Swift fix |

#### CL-06. Small oracle repairs and missing tests

Lane 15. Net +34 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. ts1-6, ts3-14, rest2-6, rest3-1, rest3-22, x-oracles-10. ACP permission dock failure cases (conv2-22). Largest pieces: A failed or offline ACP permission choice has no test; A currentTranscript test passes when decoding fails; Mutation-outbox conformance tests pass without asserting when a host omits a hook.
- **Proof:** Seeds in each finding: drop `setSent(false)`; include unrelated asks in the row-cache key; make restart compare versions only.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/product/message-recovery.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-06 | `appwire-client-ts-1` 6; `appwire-client-ts-3` 14; `native-rest-2` 6; `native-rest-3` 1, 22; `native-session-conversation-2` 22; `x-oracles` 10 | +34 | `appwire-client/typescript/testing/`: mutationOutboxStorageConformance.ts; `mobile-native/src/`: projectedRows.test.ts, useNativeMutationRecovery.render.test.tsx; `appwire-client/typescript/`: currentTranscript.test.ts, activityData.test.ts, transcriptDisplayStore.test.ts; `mobile-native/src/outbox/`: outboxFlush.test.ts; `mobile-native/src/hub/`: HubHome.test.tsx (+4 more) |

#### CL-26. Reduce the chunk view to `pendingTextJoined`

Lane 15. Net -470 over 1 PR. Risk: medium. Gate: Decision: Small deletions. Depends on: CV-03.

- **Steps:** Recipe D. Keep `pendingTextJoined` as a plain join. Web, `transcriptItems.ts:5` and `scripts/qualify-package.mjs:161` use it (`mobile-native/` was removed in #9682). Delete `appendChunk`, the proxy view and `chunkViewBackingForTests`, then `chunkview.test.ts` and `testing/reducerHooks.ts`. In `web/panes/session/transcript/messages/reasoningFormat.test.ts`, remove the two live chunk-view proxy cases and their `@evener/appwire-client/testing/reducerHooks` (and unused `tokenFlood`) imports while keeping the plain-array `joinedReasoningParagraphs` cases. Feed plain arrays to `currentTranscript.test.ts:1978-2019` and keep its round-trip checks. Leave the `index.ts` export, the imports in `transcriptItems.ts` and `tokenFlood.bench.ts`, and the `tsconfig.build.json` entry in place, and fix the comments that name `appendChunk`. Largest pieces: The append machinery is tested but has no production caller.
- **Proof:** `make test-web` (typecheck and Vitest) passes without `testing/reducerHooks.ts`; `pendingTextJoined` drops the last chunk and `make test-api-package` fails at `appwire-client/typescript/scripts/qualify-package.mjs:161` (`pendingTextJoined(["a", "b"]) === "ab"`).

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-26 | `appwire-client-ts-1` 1 | -470 | `appwire-client/typescript/`: chunkview.ts, chunkview.test.ts, currentTranscript.test.ts, index.ts, transcriptItems.ts, tokenFlood.bench.ts, tsconfig.build.json, reducer.test.ts; `appwire-client/typescript/testing/`: reducerHooks.ts; `web/panes/session/transcript/messages/`: reasoningFormat.test.ts; `web/panes/session/transcript/`: StreamingText.tsx |

### Wave 0, lane 16: Web

#### WB-01. Slow and clock-bound tests

Lane 16. Net -256 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. **Effect:** 12 of these tests total about 37 s of the 597 s; most of that goes. Wall-clock effect is not measured. **Care:** switch to fake timers only after fake-indexeddb work settles, or fake just the named timers. Largest pieces: hubEndpointConfig.test.ts spends 22 of its 25 seconds testing its own probe; useTranscript retry tests sleep 1.5 s on the real clock to prove nothing happened; tokenFlood folds the same 10,000 deltas repeatedly and gates on wall clock.
- **Proof:** Default origin, `??` to `||`, and Origin rewrite each fail a surviving hubEndpoint test. Disable the setext gate: `pinnedProbes === 0` fails. Offer Copilot's unverified action: its test fails. Leave a withdrawn demand registered: the retry rows fail. Release the landing hold on typing: the Find test fails.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/design/onboarding/verification.md`, `docs/product/message-recovery.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-01a | `web-transcript-pane-2` 5, 12; `web-session-rest-composer-1` 21; `web-session-rest-composer-2` 3, 17, 20; `web-settings-spawn-panes-1` 4 | -114 | `web/panes/session/transcript/`: useTranscript.test.ts; `web/panes/session/find/`: useFindInSession.test.tsx; `web/panes/session/composer/attachments/`: useAttachments.test.ts; `web/panes/session/`: tokenFlood.test.tsx; `web/panes/session/composer/askDock/`: askDockStore.test.ts; `web/panes/session/composer/`: Composer.queuedMessages.test.tsx, Composer.recoveryRetarget.test.tsx; `web/panes/session/transcript/tools/`: shellTool.test.tsx (+7 more) |
| WB-01b | `web-widgets-dev-e2e-rest` 2, 9, 16 | -142 | `web/dev/`: hubEndpointConfig.test.ts, hubEndpointConfigProbe.mjs; `web/widgets/markdown/`: setextGate.test.ts; `web/widgets/internal/`: useOwnedDocument.test.tsx |

#### WB-02. Assertions that cannot fail, and gaps

Lane 16. Net -385 over 3 PRs. Risk: low. Gate: none. Depends on: WB-01.

- **Steps:** Recipe R. If a stronger draft assertion fails on current code, that is a product bug. Report it. Largest pieces: Five tests and eight assertions check that long-removed UI is absent and cannot fail; Nine tests assert the absence of menu items that no longer exist; 'A live demand can be re-issued' can pass without the re-issue.
- **Proof:** The mutation passes today and fails after. Return early from dispatch (S1-1). Skip the draft clear (C2-1). Remove each barrel import in turn, `jobWatch` included (T2-14). Dispose the background owner only on unmount (H1-7). Clamp instead of wrap (H2-14). Remove `loadOlder`'s `.catch` (T1-25).
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/design/onboarding/verification.md`, `docs/developing-evener/testing.md`, `docs/product/lifecycles.md`, `docs/product/message-recovery.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-02a | `web-transcript-pane-1` 10, 25; `web-transcript-pane-2` 14, 15, 20; `web-session-rest-composer-1` 2; `web-session-rest-composer-2` 1 | -103 | `web/panes/session/composer/`: Composer.controls.test.tsx, Composer.submit.test.tsx; `web/panes/session/transcript/tools/`: linkTools.test.tsx, index.test.ts; `web/panes/session/`: Session.transcript.test.tsx; `web/panes/session/transcript/`: TranscriptBody.test.tsx, transcriptRows.test.ts; `web/panes/session/transcript/flow/`: useTranscriptScroll.test.ts (+16 more) |
| WB-02b | `web-session-rest-composer-2` 2; `web-settings-spawn-panes-1` 9, 10, 11, 12; `web-settings-spawn-panes-2` 14; `web-stores-1` 1 | -123 | `web/stores/`: mutationDispatcher.test.ts; `web/panes/settings/sections/`: hosts.test.tsx; `web/panes/session/composer/`: Composer.submit.test.tsx, Composer.resume.test.tsx, sourceState.test.ts; `web/panes/settings/sections/credentials/`: ProviderConnection.test.tsx, CredentialsSection.test.tsx; `web/panes/spawn/`: Spawn.test.tsx (+7 more) |
| WB-02c | `web-stores-1` 11; `web-stores-2` 6; `web-shell-1` 2, 7; `web-shell-2` 7, 14, 16 | -159 | `web/shell/rail/`: RailRow.test.tsx, Rail.test.tsx; `web/shell/palette/`: CommandPalette.test.tsx; `web/shell/`: AppShell.liveNavigation.test.tsx, useBrowserConnection.test.tsx; `web/stores/`: threads.backgroundRecovery.test.ts, threads.backgroundSettle.test.ts, threads.backpressure.test.ts (+6 more) |

#### WB-03. Web dead code

Lane 16. Net -1,749 over 2 PRs. Risk: medium. Gate: Decision for the marked PR only: Small deletions. Depends on: CV-03.

- **Steps:** Recipe D. Largest pieces: The finished one-time import rewriter is still here with its tests; 255 lines of dead helpers in AppShell.clientLifecycle, kept quiet by underscore names; Dev page tests check page copy and counts.
- **Proof:** Grep shows no callers. A path-style import still fails `package-import-paths-check.sh`. Always start a new daemon refresh: the shared in-flight test fails.
- **Registries:** `coverage-floors.txt`: lower the `web` row by hand if the after-report is below it; `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/product/friction.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `test/scenarios/sidebar-expand-survives-live-resync.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-03a **gated: Small deletions** | `web-widgets-dev-e2e-rest` 3 | -931 | `cmd/evener-hub/frontend/scripts/`: rewrite-package-imports.test.mjs; `scripts/sdk/`: rewrite-package-imports.mjs |
| WB-03b | `web-session-rest-composer-2` 21; `web-stores-1` 15; `web-stores-2` 20; `web-shell-1` 6, 13; `web-shell-2` 23; `web-widgets-dev-e2e-rest` 12, 13 | -818 | `web/shell/`: AppShell.clientLifecycle.test.tsx; `web/shell/mobile/`: StackHost.test.tsx; `web/stores/`: daemonResidents.test.ts, threads.test.ts; `web/shell/rail/`: RailHost.test.tsx; `web/dev/`: TypeSpecimen.test.tsx; `web/dev/editorial-preview/`: boundary.test.ts; `web/panes/session/testing/`: mobileViewport.test.ts (+15 more) |

### Wave 0, lane 17: Native

#### CL-03. Native live-frame tests build versioned models

Lane 17. Net +25 over 1 PR. Risk: low. Gate: none. Depends on: CL-02.

- **Steps:** Recipe R. `versioned=true` at nine of the ten and the partly empty ones, each first asserting that the row landed. Leave `rereadScheduling:399` and `:653` for step 5.
- **Proof:** `applyThreadNotification` returns the old model for `history/updated`; every listed test fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-03 | `native-session-conversation-1` 1 | +25 | `mobile-native/src/conversation/state/`: conversationTestUtils.ts, conversation.rereadSnapshots.test.ts, conversation.notifications.test.ts, conversation.drainScheduling.test.ts, conversation.pageCaps.test.ts; `appwire-client/typescript/`: reducer.ts, transcriptHistory.ts, bootGeneration.ts (+1 more) |

#### CL-04. Stop fixtures dropping rows; versioned models by default

Lane 17. Net -150 over 2 PRs. Risk: medium-high. Gate: none. Depends on: CL-03.

- **Steps:** Recipe R. CL-04a: make `items` and `turns` exclusive, seed real rows in the two tests that claim a bound, and capture read counts before the switch. CL-04b: flip the versioned default (about 250 call sites) and name the legacy cases, including `rereadScheduling:399` and `:653`, which need an unversioned model and belong with CL-05. Largest pieces: Fixture rows silently dropped when turns and items are both given; "No reread happened" asserted after a fixed number of microtasks.
- **Proof:** `boundRetainedTurns` drops the retained turn; remove `isBindingCurrent` in `requestRehydrate`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-04a | `native-session-conversation-1` 2, 3 | -150 | `mobile-native/src/conversation/state/`: conversation.retainedPageTurns.test.ts, conversation.notifications.test.ts, conversation.drainScheduling.test.ts, conversation.rereadScheduling.test.ts, conversationTestUtils.ts, conversation.paging.test.ts, conversation.ts |
| CL-04b | no finding of its own; step 4 in `areas/clients.md` | 0 | `mobile-native/src/conversation/state/`: conversationTestUtils.ts and its callers. Net not estimated |

### Wave 0, lane 18: iOS

#### CL-07. iOS permission failures and tool-step coverage

Lane 18. Net +63 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. three failure tests for `AcpPermissionStore`; assert which steps fall to `.other`. Largest pieces: AcpPermissionStore lacks three failure tests that its twin ApprovalStore has; A test over every recorded step asserts nothing.
- **Proof:** Delete each `guard !disposed`; clear `unconfirmed` in the reread catch.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-07 | `ios-swift-1` 10; `ios-swift-2` 13 | +63 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Composer/`: QuestionAndApprovalStoreTests.swift, AcpPermissionStoreTests.swift; `ios/Packages/EvenerKit/Sources/EvenerCore/Composer/`: AcpPermissionStore.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Transcript/`: ToolSummaryTests.swift |

#### CL-08. Run the iPhone UI tests nightly

Lane 18. Net +43 over 2 PRs (`CL-08a` in Wave 0, `CL-08b` after `CL-44`). Risk: low. Gate: none. Depends on: nothing for `CL-08a` (green non-transcript UI classes); `CL-08a` and `CL-44` for `CL-08b` (split transcript classes).

- **Steps:** Recipe R. *(Note: the live-suite half of CL-08 already merged in PR #9419 / `9c444848ad`; see `stage1-log/client-fixes.md`.)* `CL-08a` (Wave 0): run `EvenerUITests` once by hand, record results and time per class, and land the nightly matrix of green non-transcript classes independently. `CL-08b` (follow-up after `CL-44`): once `CL-44` splits `TranscriptTests.swift` into bounded classes, add those green split transcript classes to the nightly matrix. Largest pieces: 317 of 344 UI tests run in no CI job; CI builds a disposable hub, then runs two of the eleven live tests.
- **Proof:** A deliberately failing test in a newly added class turns the job red.
- **Docs:** `docs` page on iOS builds, `ios/README.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-08a | `ios-swift-2` 1; `ios-swift-1` 3 | +35 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/`: AppModelLiveTests.swift; `.github/workflows/`: ios-swift.yml, ios-board-nightly.yml; `ios/Packages/EvenerKit/Tests/AppWireTests/`: LiveHubTests.swift; `ios/UITests/`: LiveObjectTapsTests.swift; `ios/scripts/`: test-live.sh |
| CL-08b (after CL-44) | `ios-swift-2` 1 | +8 | `.github/workflows/`: ios-board-nightly.yml; `ios/UITests/`: split `Transcript*Tests.swift` classes; `ios/README.md` |

### Wave 0, lane 19: Docs and scripts

#### GO-H1. docs-site tests

Lane 19. Net -117 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe R. Largest pieces: Doc-link tests match error copy, miss a claimed case, and should be two tables; prepare.test.mjs repeats parser setup and one-assert rejection tests; Tour tests launch a browser per test and carry leftover scaffolding.
- **Proof:** Failure codes land first (scripts-docs-python-9), then the validator dedup. Remove `env` from the git helper at `review.mjs:58`; drop the `last > lineCount` check. Both pass today. Skip the fixture-template work (scripts-docs-python-7) unless timing shows it matters.
- **Docs:** files that name these tests: `docs/developing-evener/tutorial-tours.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-H1a | `scripts-docs-python` 5, 14, 6, 7, 8, 9, 13 | -70 | `docs-site/scripts/tours/`: artifacts.test.mjs, review.test.mjs, web.test.mjs, artifacts.mjs, artifact-test-support.mjs, review.mjs; `docs-site/scripts/`: prepare.test.mjs, tutorial-artifacts.test.mjs (+1 more) |
| GO-H1b | `scripts-docs-python` 10, 11, 16 | -47 | `docs-site/scripts/`: doc-links.test.mjs, check.mjs; `docs-site/scripts/tours/`: diagnostics.test.mjs, diagnostics.mjs, web.mjs; `docs-site/`: package.json; `scripts/coverage/`: coverage-floor.sh |

#### PE-01. Retire or repair the prompt-arm harness

Lane 19. Net -2,200 over 2 PRs. Risk: medium. Gate: Decision: Prompt-arm harness. Depends on: nothing.

- **Steps:** Recipe D. 18 of 31 arms abort against today's system prompt while the tests pass. Ruling Q11 keeps gate tooling and `lint-prompt-eval` is in `LINT_TARGETS`, so retiring it needs that ruling reopened. Without a yes, re-anchor the arms and do findings 3 and 4 (-170). Largest pieces: 18 of 31 prompt-eval arms abort against the current system prompt, and the tests stay green; If prompt-eval is kept: summary tests repeat the same facts with 35 hand-built RunResult blocks; If prompt-eval is kept: its pass/fail oracle tests always skip in CI.
- **Proof:** If kept: an arm whose anchor is gone must fail its own test. If retired: `make lint` still runs every other target.
- **Registries:** `coverage-floors.txt`: lower the `.` row by hand if the after-report is below it.
- **Docs:** `linting.md` if the target goes.

| PR | Findings | Net | Files |
|---|---|--:|---|
| PE-01a | `scripts-docs-python` 2 | -2,042 | `tools/prompt-eval/`: run_all_experiments.py, test_run_all_experiments.py; `make/`: linting.mk; `.github/workflows/`: ci.yml; `./`: makelint_test |
| PE-01b | `scripts-docs-python` 3, 4 | -158 | `tools/prompt-eval/`: test_run_all_experiments.py, run_all_experiments.py |

#### PE-02. Hub deploy harness: port its decisions to Go

Lane 19. Net -100 over 1 PR. Risk: medium. Gate: Decision: Opt-in suites. Depends on: nothing.

- **Steps:** Recipe D. The shell harness runs in no gate and fakes its toolchain. Port first, then delete.
- **Proof:** Each of the 134 shell cases maps to a Go row, or to a line saying why it went.

| PR | Findings | Net | Files |
|---|---|--:|---|
| PE-02 | `scripts-docs-python` 1 | -100 | `scripts/ops/`: deploy-hub-endpoint-test.sh, deploy-hub.sh; `docs/internals/`: evener-hub-endpoints.md |

#### AU-01. Read-only follow-up: iOS, skipped tests, lint exemptions

Lane 19. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Read only: no source or test changes. The PR adds findings to this directory. (1) iOS: read the kit and UI test bodies that were only listed, starting with the files translated by hand from TypeScript tests, and say which rule tables could share recorded cases. (2) Skips: list the Go tests that skip in CI and why, from about 940 `t.Skip` calls. (3) Lint exemptions: sort the 434 `nolint` lines in Go tests, and count what the test-wide errcheck, bodyclose and noctx exemption in `.golangci.yml` hides.
- **Proof:** Each new finding cites a file and line, and a second reader checks it.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AU-01 | none; `GAPS.md` 1, 2.1 and 4 | 0 | This directory |

## Wave 1. Kits, adoption and folds

In each lane: kit, then folds. Fold before splitting any file.

### Wave 1, lane 3: Coverage

#### CV-06. Tests for uncovered behavior, once profiles are complete

Lane 3. Net +50 over 1 PR. Risk: low. Gate: none. Depends on: CV-03.

- **Steps:** Recipe R. Wait for the first complete nightly profile for files the Ubuntu Go jobs instrument (`.github/workflows/coverage.yml`), confirm those gaps there, and write the `mcpauth` reauthorization table. Drop any Ubuntu-instrumented gap the profile does not show. Do **not** drop the Darwin-only `agent/internal/codemode/rss_darwin.go` based on the Ubuntu nightly profile: it is already covered by `agent/internal/codemode/rss_darwin_test.go` (`TestParseDarwinPSOutput` and `TestMeasureSubtreeRSSOfThisProcess`, added in `#9457` / `aa5c077fc1`), and if its coverage still needs verification, run a targeted Darwin profile.
- **Proof:** Break each reauthorization transition: its row fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CV-06 | `x-coverage-tracking` 14 | +50 | `agent/internal/codemode/`: rss_darwin.go (covered on Darwin in `#9457`; verify only with a targeted Darwin profile); `agent/mcpauth/`: transport.go; `agent/mcpprobe/`: anchor.go; `agent/internal/jobstore/`: output.go; `agent/provenance/`: provenance.go; `agent/`: watch_send_rail.go |

### Wave 1, lane 4: Agent core

#### AP-H1. Shared kit

Lane 4. Net -665 over 2 PRs. Risk: low. Gate: none. Depends on: AP-C1.

- **Steps:** Recipe K. Move the helpers in the area report's kit table and add `restoreSession`. Land the move before the G folds that adopt a helper; convert the leftovers after them. Largest pieces: Existing session and event helpers are bypassed; At least eleven event collectors do the same job; Tests paste setup the kit already provides.
- **Proof:** Setup only. Seed one mutation per converted file; the same tests fail before and after.
- **Registries:** `fuzz-targets.txt`, only if a target's package changes. Registered in these files: `FuzzPersistentSessionInitRestoreProgram`, `FuzzResumeTurnQueueProgram`.
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/11-deeper-fuzzing.md`, `docs/developing-evener/system-prompting.md`, `docs/developing-evener/testing.md`, `docs/internals/llm-provider-config-and-launch.md`.
- **Shares test files with other lanes:** GO-G10, KT-01, KT-08, KT-04, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-H1a | `agent-session-goal-retirement-activity` 25; `agent-root-rest-1` 22, 20; `agent-session-rest-1` 14, 12; `agent-session-model-skill-memory-1` 23; `agent-session-rest-2` 23 | -448 | `agent/`: session_resume_hooks_test, session_resume_turn_program_fuzz_test, session_parity_test, notification_test, codemode_agents_test, session_document_rejection_test, session_dod_definition_test, session_model_test (+32 more) |
| AP-H1b | `agent-session-rest-1` 13; `agent-root-rest-1` 21; `agent-session-rest-2` 14 | -217 | `agent/`: session_envctx_test, session_environment_rollback_regression_test, session_parity_test, session_assistant_persistence_test, session_deferred_door_test, session_envctx_compaction_write_error_test, session_fold_publication_test, file_attachments_test (+14 more) |

#### AP-B1. Hot tests

Lane 4. Net -471 over 3 PRs. Risk: medium. Gate: none. Depends on: CI-08.

- **Steps:** Recipe F. Keep the budget test's child count above `activityMaxWorkUnits` and build its fixture with raw files. Largest pieces: Two close tests always wait out a fixed window on success; Manager policy matrices build far more sessions than they need; The ask-revision number matrix is crossed over five files and about 83 hook processes.
- **Proof:** Recompute the revision by a tree walk on resume (jw1-1); make the foreign sweep delete an occupied branch (goal-4); delete `disposeWG.Wait()` and `sweepWG.Wait()` separately (sr1-9). Record before and after times on a quiet host.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently`.
- **Docs:** files that name these tests: `docs/developing-evener/agentic-testing.md`, `docs/product/lifecycles.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `test/scenarios/job-delegate-result-schema.md`.
- **Shares test files with other lanes:** KT-04, AS-19, KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-B1a | `agent-session-tools-worktree` 14; `agent-session-tools-exec` 17; `agent-session-tools-rest` 14, 17; `agent-session-goal-retirement-activity` 4, 20; `agent-session-model-skill-memory-1` 6, 11, 12 | -196 | `agent/`: session_tools_codemode_nodefs_test, session_retirement_preservation_test, session_close_warning_test, session_tools_doctor_test, session_compaction_withheld_marker_test, session_memory_test, session_worktree_close_test, session_worktree_close.go (+14 more) |
| AP-B1b (2 PRs, split by file) | `agent-session-rest-1` 8, 9; `agent-delegate-resource-attention` 19; `agent-delegate-tree-rest-1` 22; `agent-jobs-watch-transcript-1` 1, 8; `agent-jobs-watch-transcript-2` 19; `agent-root-rest-1` 10 | -275 | `agent/`: retirement_timer_test, delegate_isolation_close_test, session_hub_test, jobs_activity_past_test, delegate_resource_runtime_test, codemode_agents_test, session_dispose_close_test, job_watch_hub_outage_test (+10 more) |

#### AP-B2. Sleeps and ceilings

Lane 4. Net -245 over 2 PRs. Risk: medium. Gate: none. Depends on: KT-01.

- **Steps:** Recipe F. Prefer the existing fake clock or `testing/synctest`. A goroutine blocked on a mutex is not durably blocked, so those cases need a signal. Largest pieces: Namer tests poll and clone; Near-identical finalize concurrency tests and a wall-clock close bound; Permission-failure tests check the uid instead of probing enforcement.
- **Proof:** Remove the pacing wait (rr2-18); skip the fallback digest retry (rr2-4); have Stop withdraw an inline waiter without resolving it (dra-15).
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/11-deeper-fuzzing.md`, `docs/developing-evener/agentic-testing.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `test/scenarios/attention-needs-you-end-to-end.md`.
- **Shares test files with other lanes:** KT-04, AS-22, AS-05, KT-08, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-B2a | `agent-session-tools-worktree` 22; `agent-session-tools-exec` 16, 24; `agent-session-client-attention-ask-1` 20; `agent-session-model-skill-memory-1` 13; `agent-session-model-skill-memory-2` 4, 22; `agent-session-rest-2` 6; `agent-delegate-resource-attention` 15 | -155 | `agent/`: session_attention_test, session_memory_test, session_namer_temperature_test, session_namer_quota_test, session_tools_shell_test, session_tools_codemode_test, session_awaiting_test, session_notes_committed_test (+19 more) |
| AP-B2b | `agent-delegate-tree-rest-2` 12; `agent-jobs-watch-transcript-2` 18; `agent-root-rest-1` 12; `agent-root-rest-2` 4, 18 | -90 | `agent/`: tool_output_fold_test, jobs_test, tree_counter_test, subagent_intent_report_test, subagents_test, delegate_activity_report.go, closegrace_norace_test, closegrace_race_test (+3 more) |

#### KT-05. Fold the agent source audits

Lane 4. Net -355 over 1 PR. Risk: low. Gate: none. Depends on: KT-01.

- **Steps:** Recipe K. Delete `agent/deadline_sweep_residue_test.go`, which reads two named files and goes blind when they split. Fold the 11 deadline-audit fixtures. Deleting the audit itself is a separate question. Largest pieces: The agent deadline audit enforces a comment rather than a wait; Two agent tests read the source of other tests; A source guard is pinned to two test file names and goes blind when they are split.
- **Proof:** Make the progress timer fire once: `TestProgressTimerFiresPeriodically` fails.
- **Registries:** Edit the audits' own marker lists only. No phrase ratchet exists any more.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-05 | `x-determinism` 10; `x-layout-naming` 7; `x-meta-tests-and-docs` 7, 19 | -355 | `agent/`: deadline_audit_test, deadline_sweep_residue_test, job_watch_events_test, job_watch_hub_outage_test, steering_kind_coverage_test, session_emit_lock_guard_test |

#### KT-06. Widen the scripted engine in place

Lane 4. Net -400 over 1 PR. Risk: low. Gate: none. Depends on: AS-11, AP-F3.

- **Steps:** Recipe K. Steps take a context and may return an error. Delete the `contextmgr` and session copies. Largest pieces: Three copies of the scripted engine inside agent, and steps that cannot block or return an error; Tests recognize the session-namer request in at least four different ways.
- **Proof:** Return nil in place of `ctx.Err()`: the shutdown tests fail.
- **Docs:** files that name these tests: `docs/design/2026-03-10-prompt-composition-redesign.md`, `docs/design/plans/03-offline-agent-harness.md`, `test/scenarios/meta-flush-on-completion.md`.
- **Shares test files with other lanes:** GO-F3, KT-08, KT-07, KT-03, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-06 | `x-go-test-kits` 2, 3 | -400 | `agent/`: session_dod_test, session_test, session_shutdown_preserve_test, subagents_test, session_stop_and_queued_work_test, session_namer_temperature_test; `agent/internal/agenttest/`: agenttest.go; `agent/internal/contextmgr/`: testhelpers_test (+4 more) |

#### AP-G1. Worktree folds

Lane 4. Net -1,830 over 5 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Create outside a repo (errors:46); zero-git-call checks; the livelock hold-then-release tests; `isolation_disposed` literal. Largest pieces: The errors file is a second, text-only copy of the create/switch/remove behavior tests; Prune sweep 2 and list pagination tests are clones, some cutting many real worktrees; Two scripted session harnesses and nine copies of the dispatch driver.
- **Proof:** Move the name check after the first git call; treat closed resumability as disposed; skip subagent recursion in the watch predicate.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`.
- **Shares test files with other lanes:** KT-08, GO-G10, KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G1a | `agent-session-tools-worktree` 1, 13 | -415 | `agent/`: session_tools_worktree_errors_test, session_tools_worktree_remove_test, session_tools_worktree_create_test, session_tools_worktree_prune_test, session_tools_worktree_switch_test, session_tools_worktree_scripted_test |
| AP-G1b | `agent-session-tools-worktree` 4, 6, 5, 11 | -425 | `agent/`: session_worktree_orphan_test, session_worktree_close_test, delegate_messaging_test_helpers_test, session_tools_worktree_remove_test, session_worktree_stranded_own_marker_test, worktree_scripted_failures_test |
| AP-G1c | `agent-session-tools-worktree` 7, 8, 9 | -420 | `agent/`: session_tools_worktree_covtest_test, session_tools_worktree_branches_test, session_tools_worktree_dispose_branches_test, session_tools_worktree_dispose_covtest2_test, session_queue_entrypoints_test, session_tools_worktree_test |
| AP-G1d | `agent-session-tools-worktree` 12, 15, 16, 21 | -390 | `agent/`: session_worktree_close_test, session_tools_worktree_prune_test, session_tools_worktree_branches_test, session_tools_worktree_remove_test, session_worktree_create_refusal_test, session_tools_worktree_switch_test, session_tools_worktree_unlock_test; `docs/developing-evener/`: testing.md (+2 more) |
| AP-G1e | `agent-session-tools-worktree` 17 | -180 | `agent/`: session_tools_worktree_scripted_test, session_tools_worktree_switch_test, session_tools_worktree_prune_test, worktree_scripted_lane_test, session_tools_worktree_create_test, session_tools_worktree_remove_test, session_tools_worktree_unlock_test, session_tools_worktree_adopt_test |

#### AP-G2. Delegate tree folds

Lane 4. Net -3,889 over 9 PRs. Risk: medium-high. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Add a reclaim `releasing` row and two sandbox floor rows; trace callers before removing any nil guard. Largest pieces: One test function per branch where a table belongs, with an untested releasing branch; Controller predicates are tested one row per function instead of in tables; Shell repair tests repeat hand-written journals and near-identical cases.
- **Proof:** Invert each predicate clause; allow `off` under a read-only parent; skip appending the pending notification.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzSubagentPolicyProgram`.
- **Docs:** files that name these tests: `docs/internals/subagent-runtime-contracts.md`, `docs/subagent-management/09-session-tree-history-assessment.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/recursion-coordinator-fanout.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G2a | `agent-delegate-tree-rest-1` 4, 5, 18 | -407 | `agent/`: delegate_shell_repair_finish_prefix_test, delegate_legacy_dormancy_test, delegate_shell_repair_durable_prefix_test, delegate_tree_finish_fold_test, delegate_tree_children_index_test |
| AP-G2b (2 PRs, split by file) | `agent-delegate-tree-rest-1` 6 | -937 | `agent/`: delegate_tree_attention_branches_test, delegate_tree_finish_branches_test, delegate_tree_reclaim_branches_test, delegate_tree_reclaim_covtest2_test, delegate_tree_controller_covtest2_test, delegate_tree_finish_covtest2_test, delegate_shell_repair_covtest_test, delegate_legacy_state_covtest_test (+1 more) |
| AP-G2c | `agent-delegate-tree-rest-1` 7, 8, 17 | -436 | `agent/`: delegate_runtime_covtest4_test, delegate_tree_attention_branches_test, delegate_name_label_test, delegate_tree_controller_covtest_test, delegate_runtime_covtest3_test, delegate_tree_reclaim_covtest_test, delegate_tree_attention_covtest_test, delegate_runtime_covtest2_test (+2 more) |
| AP-G2d | `agent-delegate-tree-rest-1` 10, 14, 25; `agent-delegate-tree-rest-2` 7 | -417 | `agent/`: delegate_tree_finish_test, delegate_tool_ceiling_reachability_test, delegate_lane_handoff_fence_test, retained_apilog_covtest_test, retained_output_read_test, retained_output_size_acc_test |
| AP-G2e | `agent-delegate-tree-rest-2` 2, 18 | -450 | `agent/`: subagents_covtest_test, subagents_branches_test, cov_s5_subagents_helpers_test, subagents_test, subagent_policy_program_fuzz_test, subagent_manager_covtest_test, subagents_cov_test, worktree_porcelain_cache_covtest_test (+1 more) |
| AP-G2f | `agent-delegate-tree-rest-2` 5, 19 | -441 | `agent/`: fork_test, delegate_tree_stop_branches_test, delegate_tree_watch_branches_test, delegate_tree_start_branches_test |
| AP-G2g | `agent-delegate-tree-rest-2` 6, 16, 8; `agent-root-rest-2` 15 | -445 | `agent/`: delegate_tree_steer_test, sandbox_delegate_floor_test, delegate_tree_stop_test, sandbox_delegate_covtest_test, delegate_tree_work_test, subagents_classify_run_end_test, subagents_covtest_test, delegate_tree_steer_covtest_test (+2 more) |
| AP-G2h | `agent-delegate-tree-rest-2` 9; `agent-cov-fuzz-files` 6 | -356 | `agent/`: subagents_branches_test, sandbox_delegate_covtest_test, sandbox_delegate_floor_test, delegate_tree_stop_branches_test, delegate_tree_start_branches_test, delegate_tree_watch_branches_test, delegate_tree_restore_branches_test, sandbox_delegate_covtest2_test |

#### AP-G3. Delegate resource folds

Lane 4. Net -3,220 over 8 PRs. Risk: medium-high. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: `warmDelegateUnservedRoot` sites; the raw-journal opener; the close races. Largest pieces: delegate_delivery_branches_test.go is a coverage-wave file under a behavioral name; Spawn-and-capture setup is repeated for single assertions; Close-drain topic scattered over 11 files with a hook fixture copied five times.
- **Proof:** Construct the child before the commit; sample the worktree before stopping shells; re-dispatch the hook on close retry.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently`.
- **Docs:** files that name these tests: `docs/developing-evener/system-prompting.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`, `test/scenarios/job-delegate-result-schema.md`, `test/scenarios/recursion-coordinator-fanout.md`.
- **Shares test files with other lanes:** KT-01, KT-08, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G3a | `agent-delegate-resource-attention` 5 | -519 | `agent/`: delegate_delivery_branches_test, delegate_shell_repair_covtest_test, delegate_tree_watch_covtest2_test, session_client_mutation_persist_covtest_test |
| AP-G3b | `agent-delegate-resource-attention` 6, 12, 8, 18, 9 | -442 | `agent/`: delegate_resource_supervision_test, delegate_resource_watch_test, delegate_resource_runtime_test, delegate_delivery_test, delegate_attention_drive_test, delegate_resource_supervision_stall_report_test |
| AP-G3c | `agent-delegate-resource-attention` 7, 10; `agent-delegate-tree-rest-2` 15 | -423 | `agent/`: delegate_resource_runtime_test, delegate_resource_supervision_test, delegate_resource_retention_stop_test, delegate_delivery_test, delegate_attention_consume_on_present_test, delegate_tree_start_test, delegate_tree_stop_test, delegate_resource_watch_test (+1 more) |
| AP-G3d | `agent-delegate-resource-attention` 11, 13 | -447 | `agent/`: delegate_resource_supervision_test, delegate_resource_create_test, delegate_close_drain_hookbound_test, delegate_resource_tools_test, delegate_resource_watch_test, delegate_legacy_state_covtest_test, delegate_close_drain_warning_test, delegate_close_drain_hookrecord_test (+3 more) |
| AP-G3e | `agent-delegate-tree-rest-1` 11, 13, 15, 16 | -418 | `agent/`: delegate_freshness_revision_test, delegate_tree_reclaim_test, delegate_tree_finish_test, delegate_freshness_request_bound_test, delegate_probe_single_flight_test, delegate_root_unknown_test, delegate_send_deferred_head_test, delegate_report_size_test (+8 more) |
| AP-G3f | `agent-delegate-tree-rest-1` 24; `agent-delegate-tree-rest-2` 11, 14, 20 | -423 | `agent/`: delegate_mcp_project_env_test, subagent_owned_job_drain_test, delegate_startup_plan_test, subagent_intent_report_test, subagent_teardown_unix_test, delegate_skill_append_projection_test, delegate_tree_retirement_test, subagent_start_hook_test (+1 more) |
| AP-G3g | `agent-root-rest-1` 15; `agent-root-rest-2` 16 | -336 | `agent/`: builtin_agents_test, plugin_agents_integration_test, sandbox_delegate_create_test, sandbox_delegate_degrade_test, sandbox_delegate_test, sandbox_delegate_role_floor_test |
| AP-G3h | `agent-root-rest-1` 16 | -211 | `agent/`: oneshot_ceremony_test |

#### AP-G4. Jobs and watch folds

Lane 4. Net -3,360 over 10 PRs. Risk: medium. Gate: none. Depends on: AP-H1, AP-D1.

- **Steps:** Recipe F. Keep separate or add first: Every clear topology; page-size check moves to :1345. Largest pieces: Eight coverage-labelled jobs, watch and render files repeat the topic files; Coverage-wave watch and delegate files need the Q2 pruning; Jobs panel tests rebuild journals by hand and repeat cases.
- **Proof:** Admit siblings in clear authority; always append the pending event; mint a page-relative resume index.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestSessionActivityWarmSummaryIssuesRespectResponseBudget`.
- **Docs:** files that name these tests: `docs/product/session-activity.md`, `test/scenarios/job-watch-caller-notification-delivery.md`, `test/scenarios/job-watch-caller-send-no-deadlock.md`, `test/scenarios/job-watch-output-match-catchup.md`, `test/scenarios/sidecar-approval-broker-communicate.md`.
- **Shares test files with other lanes:** KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G4a | `agent-session-tools-exec` 4, 5, 7; `agent-session-goal-retirement-activity` 22 | -403 | `agent/`: session_tools_jobs_covtest2_test, session_tools_jobs_watch_test, session_activity_test, session_tools_covtest_test, session_activity_warm_counts_test, session_activity_delegate_wait_test, session_tools_covtest2_test, session_tools_jobs_cov_test (+2 more) |
| AP-G4b | `agent-jobs-watch-transcript-1` 5, 18, 6 | -442 | `agent/`: job_watch_hub_roster_test, job_watch_hub_outage_test, job_notify_test, job_watch_hub_test, job_watch_hub_roster_rebind_test, job_watch_hub_transient_test, job_watch_hub_affordances_test, job_watch_hub_testhelpers_test |
| AP-G4c | `agent-jobs-watch-transcript-1` 7, 17; `agent-jobs-watch-transcript-2` 14 | -432 | `agent/`: jobs_activity_past_test, watch_projection_lock_scope_test, watch_status_projection_test, watch_projection.go, cov_s1_job_log_helpers_test, jobs_activity_incremental_fold_test |
| AP-G4d | `agent-jobs-watch-transcript-1` 10, 12 | -314 | `agent/`: job_stop_live_watches_test, job_watch_config_test, job_watch_branches_test |
| AP-G4e (2 PRs, split by file) | `agent-jobs-watch-transcript-1` 11 | -589 | `agent/`: job_watch_covtest2_test, job_watch_branches_test, job_watch_cov_test, job_delegate_covtest_test, job_delegate_resolve_test |
| AP-G4f | `agent-jobs-watch-transcript-1` 14 | -196 | `agent/`: jobs_activity_incremental_fold_test |
| AP-G4g (2 PRs, split by file) | `agent-jobs-watch-transcript-2` 11 | -688 | `agent/`: jobs_cov_test, jobs_covtest2_test, jobs_test, jobs_pure_covtest_test, watch_pure_covtest_test, transcript_render_covtest_test, transcript_render_test |
| AP-G4h | `agent-jobs-watch-transcript-2` 17 | -295 | `agent/`: jobs_panel_test, jobs_panel_covtest2_test, jobs_panel_owner_authoritative_test, jobs_panel_covtest_test, jobs_panel_page_test |

#### AP-G5. Transcript folds

Lane 4. Net -3,365 over 9 PRs. Risk: medium. Gate: none. Depends on: AP-H1, AP-E1 (if approved).

- **Steps:** Recipe F. Keep separate or add first: Entry points with their own symlink guard; `offset > total` in artifact search; one corrupt-line assertion. Largest pieces: 61 project-name tests hand-build the same buckets, sessions and git repos; 31 tests in session_tools_transcript_branches_test.go only read back a literal, constant or type; Lookup tests are cloned per entry point and symlink layout.
- **Proof:** Remove each layout guard; rename each JSON tag; drop `needProjectID` from the key.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-design.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G5a | `agent-session-tools-rest` 1 | -498 | `agent/`: session_tools_transcript_branches_test |
| AP-G5b | `agent-session-tools-rest` 2, 16 | -378 | `agent/`: session_tools_transcript_branches_test, session_tools_transcript_neutral_options_test, session_tools_transcript_covtest2_test, session_tools_transcript_null_args_test, session_tools_transcript_artifact_read_test |
| AP-G5c | `agent-session-tools-rest` 3; `agent-jobs-watch-transcript-2` 5 | -450 | `agent/`: session_tools_transcript_branches_test, transcript_tools_test, session_tools_transcript_artifact_read_test, session_tools_transcript_job_read_test, session_tools_transcript_null_args_test |
| AP-G5d | `agent-session-tools-rest` 4 | -383 | `agent/`: session_tools_transcript_branches_test |
| AP-G5e (2 PRs, split by file) | `agent-jobs-watch-transcript-2` 4 | -766 | `agent/`: transcript_tools_test, session_tools_find.go |
| AP-G5f | `agent-jobs-watch-transcript-2` 6 | -431 | `agent/`: transcript_lookup_test |
| AP-G5g | `agent-jobs-watch-transcript-2` 8, 16, 23 | -325 | `agent/`: transcript_lookup_covtest_test, transcript_render_test, transcript_lookup_test, transcript_test, transcript_range_user_test, transcript_tools_test, transcript_render_job_test |
| AP-G5h | `agent-root-rest-2` 9 | -134 | `agent/`: s4cov_transcript_read_test, transcript_test |

#### AP-G6. Tools folds

Lane 4. Net -2,450 over 7 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Rows pinning `offendingField`; the two `run_code` ordering tests. Largest pieces: Tool-call, decode and background-shell setup is repeated at every site; Transparent-results tests paste artifact, error and hook setup; Schema-repair explanation tests are spread over small files, one named for an issue.
- **Proof:** Skip publication when steer fails; swap repair branch order; report the window size as `total_bytes`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzJobtoolsLifecycleProgram`, `FuzzShellToolsBufferedProgram`.
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/11-deeper-fuzzing.md`, `docs/developing-evener/testing.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `test/scenarios/job-watch-caller-notification-delivery.md`.
- **Shares test files with other lanes:** AS-37, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G6a | `agent-session-tools-exec` 8 | -432 | `agent/`: session_tools_jobs_watch_test, session_tools_jobs_test, session_tools_shell_test, session_tools_jobs_list_test, session_tools_jobs_labels_test, session_tools_jobs_timer_test, session_tools_jobs_lifecycle_fuzz_test, session_tools_file_state_test |
| AP-G6b | `agent-session-tools-exec` 9, 19, 18, 14, 13 | -394 | `agent/`: session_tools_shell_test, session_tools_codemode_test, session_tools_codemode_nodefs_test, session_tools_shell_program_fuzz_test, cov_intg_hooks_test, tool_mode_test; `agent/internal/codemode/`: pool.go |
| AP-G6c | `agent-session-tools-exec` 11, 22; `agent-session-tools-rest` 11, 13, 15 | -432 | `agent/`: session_tools_task_test, session_tools_file_media_test, session_tools_hub_numbers_test, session_tools_test, session_tools_hub_read_contract_test, session_tools_hub_reads_test, session_tools_hub_question_test, session_tool_repair_test (+8 more) |
| AP-G6d | `agent-session-tools-rest` 12, 18 | -336 | `agent/`: session_tools_read_file_vision_schema_test, session_tool_repair_issue621_test, session_tool_repair_oneof_multimatch_test, session_tool_repair_nested_oneof_test; `agent/internal/tool/repair/`: explain_oneof_review_test |
| AP-G6e | `agent-session-tools-rest` 20; `agent-session-rest-1` 21 | -355 | `agent/`: session_codemode_nested_test, session_tool_repair_integration_test, session_tools_hub_delegate_schema_test, session_tools_goal_test, integration_smoke_test, tool_mode_test |
| AP-G6f | `agent-root-rest-1` 11 | -288 | `agent/`: codemode_transparent_results_test |
| AP-G6g | `agent-root-rest-2` 13 | -211 | `agent/`: task_store_test, wait_shaped_test |

#### AP-G7. Ask and attention folds

Lane 4. Net -2,155 over 6 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: The five persisted method names; the plain-error Conflict row; append `attn_1` first in the fold table. Largest pieces: session_client_mutation_queue_branches_test.go tests private helpers one by one; Steering-carrier failure matrix is tested twice, once for the tag and once for restore; Three fence tests characterize a design that has since landed.
- **Proof:** Always tag, then never tag, the carrier; drop the disposition check; settle idle with a pending ask.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G7a | `agent-session-client-attention-ask-1` 2, 9, 18 | -406 | `agent/`: session_client_mutation_queue_test, session_client_mutation_handlers_test, session_ask_fence_journal_test, session_ask_fence_empty_set_test, session_client_mutation_fence_receipt_test, session_client_mutation_fence_carry_test, session_client_mutation_input_test; `appwire/`: types_turn.go |
| AP-G7b | `agent-session-client-attention-ask-1` 5 | -420 | `agent/`: session_client_mutation_queue_branches_test |
| AP-G7c | `agent-session-client-attention-ask-1` 6, 7 | -430 | `agent/`: session_ask_test, session_attention_cov_test, session_attention_branches_test |
| AP-G7d | `agent-session-client-attention-ask-1` 8, 11, 14 | -406 | `agent/`: session_ask_test, session_attention_rearm_entries_test, session_ask_turn_admission_test, session_ask_durable_admission_test |
| AP-G7e | `agent-session-client-attention-ask-1` 10, 15, 17 | -425 | `agent/`: session_attention_test, session_ask_interrupt_boundary_test, session_attention_fold_cursor_test, session_environment_rollback_regression_test |
| AP-G7f | `agent-session-client-attention-ask-1` 16 | -68 | `agent/`: session_attention_livelock_test, session_attention_paused_test |

#### AP-G8. Queue and communicate folds

Lane 4. Net -2,143 over 6 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Restored-error half of await_answer :312; approve path for history. Largest pieces: client_mutation inlines the running-turn setup and pairs crash cases; Single-turn communicate tests are copies of one table; steering_held repeats neighbors as 'mutation' tests and re-inlines setup.
- **Proof:** Ignore `next`; drop `SteeringHeld` guards; count a waited attempt as a round.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G8a | `agent-session-client-attention-ask-2` 4, 5, 25 | -432 | `agent/`: session_communicate_test, session_communicate_issue831_test, session_communicate_issue627_test, session_steering_carrier_test, session_communicate_quiet_yield_test, session_communicate_atomic_test |
| AP-G8b | `agent-session-client-attention-ask-2` 7, 12, 11 | -410 | `agent/`: session_steering_held_test, session_drain_as_steer_turn_boundary_test, session_quota_wait_test, session_steering_wake_mid_turn_test |
| AP-G8c | `agent-session-client-attention-ask-2` 8, 14 | -376 | `agent/`: session_communicate_await_answer_test, session_client_mutation_test, session_interrupt_scope_test, session_control_is_session_scoped_test, session_communicate_quiet_yield_test |
| AP-G8d | `agent-session-client-attention-ask-2` 13, 15 | -386 | `agent/`: session_communicate_quiet_yield_test, session_drain_as_steer_turn_boundary_test, session_steering_held_test, session_steering_carrier_test, session_interrupt_scope_test, session_stop_and_queued_work_test |
| AP-G8e | `agent-session-client-attention-ask-2` 16, 18, 19 | -434 | `agent/`: session_queue_persist_test, session_escalation_e2e_test, session_queue_cancel_test, session_escalation_test, session_escalation_invariants_test, session_queue_cov_test, session_queue_interrupt_claim_test, session_queue_promote_test (+3 more) |
| AP-G8f | `agent-session-client-attention-ask-2` 21 | -106 | `agent/`: session_client_mutation_require_idle_test |

#### AP-G9. Goal and retirement folds

Lane 4. Net -2,390 over 6 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: All four RefusedRearms tests; exact joined output in lifecycle. Largest pieces: session_lifecycle_test.go is a grab bag with overlapping tests; Retirement evidence tests copy four large setup blocks; Goal gate, error blocking, persistence and compaction tested in several files.
- **Proof:** Credit a failed result as progress; key stop records by delegate only; skip each prepare load error.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `test/scenarios/attention-needs-you-end-to-end.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G9a | `agent-session-goal-retirement-activity` 5, 8, 7, 12 | -445 | `agent/`: session_retirement_evidence_test, session_retirement_preservation_test, session_goal_progress_test, session_retirement_parked_attention_test, session_retirement_scratch_lease_test, session_retirement_prepare_test |
| AP-G9b | `agent-session-goal-retirement-activity` 6, 10 | -430 | `agent/`: session_retirement_evidence_test, session_retirement_prepare_test, session_retirement_admission_test |
| AP-G9c | `agent-session-goal-retirement-activity` 11, 14 | -430 | `agent/`: session_goal_progress_classifier_test, session_goal_dependents_test, session_goal_test, session_goal_gate_test, session_goal_par_test, session_goal_handoff_test, session_goal_fix_test |
| AP-G9d | `agent-session-goal-retirement-activity` 13, 15 | -410 | `agent/`: session_jobtree_drain_test, session_goal_par_test, session_goal_test, session_goal_gate_test, session_jobtree_drain_stopped_delegate_test, session_goal_persist_test, session_goal_ask_test, session_jobtree_drain_stall_test (+3 more) |
| AP-G9e | `agent-session-goal-retirement-activity` 16, 18 | -395 | `agent/`: session_lifecycle_test, session_jobtree_drain_stopped_delegate_test, session_fail_closed_test |
| AP-G9f | `agent-session-goal-retirement-activity` 23, 24 | -280 | `agent/`: session_stop_and_queued_work_test, session_fail_closed_test, session_start_reinjection_test, session_resume_integrity_test, session_recovered_turn_start_test, session_resume_hooks_test |

#### AP-G10. Model and memory folds

Lane 4. Net -1,633 over 4 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: The panic-exit flush; both cancellation branches; the request-definition check. Largest pieces: Clone groups in the dod definition file fold into tables; Eight meta-flush tests are one table; Subset tests in the dod and model files.
- **Proof:** Drop the normal flush; change `>=` in the turn check; omit each boundary correction.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzSessionEngineCoverage`.
- **Docs:** files that name these tests: `docs/developing-evener/agentic-testing.md`, `docs/internals/llm-provider-config-and-launch.md`, `test/scenarios/compact-note-survives-resume.md`, `test/scenarios/compact-tool-pins-note-and-persists.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G10a | `agent-session-model-skill-memory-1` 2, 18, 16, 8, 10 | -413 | `agent/`: session_model_test, session_dod_definition_test, session_compaction_retained_test, session_dod_endturn_test, session_model_request_phases_test, session_memory_test |
| AP-G10b | `agent-session-model-skill-memory-1` 7, 14, 15; `agent-session-rest-1` 22 | -450 | `agent/`: session_model_test, session_compaction_withheld_marker_test, session_model_switch_queue_test, session_fold_publication_test, session_model_switch_images_test, session_frontier_producers_test |
| AP-G10c | `agent-session-model-skill-memory-1` 17 | -430 | `agent/`: session_dod_definition_test |
| AP-G10d | `agent-session-model-skill-memory-1` 19, 21; `agent-session-rest-2` 15 | -340 | `agent/`: session_namer_covtest_test, session_self_compact_test, cov_s2_trivia_test, session_model_call_phase8_test, session_engine_coverage_fuzz_test, session_model_call_unhealthy_test, communicate_preview_cleanup_test, session_model_test |

#### AP-G11. Notes, skills, vision folds

Lane 4. Net -2,185 over 6 PRs. Risk: medium. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Legacy persisted-note rows; ruling #6190 cases; `testRegistryWith` must not meet `ApplyLive`. Largest pieces: The opaque-skill fixture and two-step adapter are copied across the skill suites; The native-vision matrix is written as separate functions; Continuation tests inject a support table equal to the shipped default.
- **Proof:** Enqueue steering on replay; keep the old skill identity; ignore media type in fallback.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/research/2026-09-10-skills-implementation-study.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G11a | `agent-session-model-skill-memory-2` 1, 25, 8, 6 | -441 | `agent/`: session_notes_test, session_notes_provenance_test, session_notes_adversarial_test, session_notes_atomic_test, session_notes_legacy_test, session_notes_k1_test, session_notes_l1_retry_test, session_notes_roborev4_test (+5 more) |
| AP-G11b | `agent-session-model-skill-memory-2` 7, 9, 16, 11 | -416 | `agent/`: session_notes_self_echo_test, session_notes_committed_test, session_notes_test, session_notes_framing_test, session_notes_controls_test, session_openai_continuation_phase4d_test, session_openai_malformed_tool_call_test, session_skill_delivery_test (+6 more) |
| AP-G11c | `agent-session-model-skill-memory-2` 10, 12 | -382 | `agent/`: session_skill_reload_test, session_skill_delivery_test, session_skill_activation_test |
| AP-G11d | `agent-session-model-skill-memory-2` 13, 21, 19 | -411 | `agent/`: session_vision_model_test, session_skill_activation_test, session_skills_test, session_slash_command_test, session_skill_reconcile_test, session_vision_effort_test, session_vision_chat_document_test, session_skill_compaction_restore_test (+2 more) |
| AP-G11e | `agent-session-model-skill-memory-2` 15, 18 | -436 | `agent/`: session_vision_native_test, session_openai_continuation_phase9_test, session_openai_continuation_phase4d_test, session_openai_continuation_phase10_test, session_openai_continuation_phase5b_test, session_prefix_replay_http_test, session_skill_delivery_test, session_model_call.go (+1 more) |
| AP-G11f | `agent-session-model-skill-memory-2` 20 | -99 | `agent/`: session_vision_try_once_test, session_vision_native_test, session_namer_temperature_test, session_singlecall_test, session_tools_hub_provider_schema_test, profile_testhelpers_test |

#### AP-G12. Session core folds

Lane 4. Net -6,428 over 16 PRs. Risk: medium-high. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe F. Keep separate or add first: Mid-call effort change; failing resolver; the 577 api_log subtest; `TestArtifactsListOp`. Largest pieces: deferred_tools_test.go has giant tests, pasted setup and six satellite files; Guard micro-tests use one function per call and should be tables; Fallback and effort tests clone one harness.
- **Proof:** Treat 429 as permanent; count an empty response as a tool round; flip each replay keep/drop decision.
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/11-deeper-fuzzing.md`, `docs/developing-evener/linting.md`, `docs/internals/llm-provider-config-and-launch.md`, `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** KT-08, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-G12a | `agent-session-rest-1` 3, 4 | -425 | `agent/`: session_fallback_test, session_effort_clamp_test, session_fallback_effort_test, session_environment_rollback_regression_test, session_effort_default_test |
| AP-G12b | `agent-session-rest-1` 5, 11, 16 | -447 | `agent/`: session_empty_response_test, session_execution_resume_test, testkit_test, session_conversation_lifecycle_test, session_apps_skill_leak_test, session_environment_restore_test, session_budget_test, session_fold_publication_test |
| AP-G12c | `agent-session-rest-1` 6, 15 | -447 | `agent/`: session_config_test, session_document_rejection_test |
| AP-G12d | `agent-session-rest-1` 17, 18; `agent-session-rest-2` 8 | -427 | `agent/`: session_guide_disclosures_test, session_replay_provenance_test, session_conversation_lifecycle_test, session_conversation_provenance_test, session_conversation_restore_test, session_conversation_interrupted_test, session_conversation_storage_test |
| AP-G12e | `agent-session-rest-1` 23; `agent-session-rest-2` 9, 11 | -398 | `agent/`: session_early_compact_test, session_budget_test, session_surface_behavior_test, session_init_registry_test, session_hook_turn_test, session_replay_provenance_test, session_set_model_alternatives_test, session_resolve_profile_test (+1 more) |
| AP-G12f | `agent-session-rest-2` 10, 12 | -398 | `agent/`: session_perf_test, session_set_model_test, session_resolve_profile_test, session_set_model_live_roster_test, session_set_model_covtest_test, session_set_model_alternatives_test |
| AP-G12g | `agent-session-rest-2` 13, 16 | -407 | `agent/`: session_workmillis_test, session_root_bare_text_fallback_test, session_turn_ended_test, session_subagent_bare_text_fallback_test, session_state_test, session_last_message_test, session_origin_test |
| AP-G12h | `agent-session-rest-2` 17, 18; `agent-root-rest-2` 17 | -437 | `agent/`: session_turn_boundary_test, session_parity_test, session_steer_always_lands_test, session_running_turn_release_test, snapshot_test, post_tool_batch_hook_test, round_timings_test, tree_counter_test (+2 more) |
| AP-G12i | `agent-session-rest-2` 19, 20; `agent-cov-fuzz-files` 10 | -437 | `agent/`: session_voice_presentation_test, aside_covtest_test, session_steer_always_lands_test, session_task_effort_test, session_pending_user_input_test, session_orphaned_tool_repair_test, session_round_events_test, fork_at_test (+3 more) |
| AP-G12j | `agent-cov-fuzz-files` 11, 12 | -437 | `agent/`: events_queue_covtest_test, nil_guards_covtest_test, tree_counter_covtest_test, salvage_covtest_test, cov_s3_misc_test, session_tools_jobs_covtest2_test, salvage_test, cov_s3_filetools_test (+5 more) |
| AP-G12k | `agent-cov-fuzz-files` 13; `agent-root-rest-1` 14, 17, 18 | -437 | `agent/`: image_persist_test, notification_test, cov_task_updated_test, final_fix_warning_test, attachment_persist_test, cov_w2watch_clear_test, cov_w2watch_configure_test, cov_w2watch_detached_test (+4 more) |
| AP-G12l (2 PRs, split by file) | `agent-root-rest-1` 6 | -696 | `agent/`: deferred_tools_test, deferred_schema_version_test, deferred_schema_inbox_test, deferred_schema_queue_test, deferred_schema_batch_test, deferred_schema_partial_quote_test, deferred_schema_residency_test |
| AP-G12m | `agent-root-rest-1` 19; `agent-root-rest-2` 8 | -417 | `agent/`: apilog_session_attribution_test, provider_instance_1b_integration_test, provider_instance_integration_test |
| AP-G12n | `agent-root-rest-2` 10, 11 | -368 | `agent/`: task4_token_budget_test, responses_continuation_eligibility_test |
| AP-G12o | `agent-root-rest-2` 12 | -248 | `agent/`: tool_output_fold_test, sandbox_delegate_live_test, use_skill_doc_test |

#### AP-I1. Copy oracles

Lane 4. Net -788 over 3 PRs. Risk: medium. Gate: none. Depends on: the matching G item.

- **Steps:** Recipe F. Use an existing sentinel, wire code, steering kind or `WarningCode` first. Add a sentinel only where callers must tell refusals apart, as `errWorktreeLocalEnvRequired` already does. Keep checks on refs, paths, sizes and API tokens. Largest pieces: Prose and copy oracles; Prompt, steering and error wording is used as the oracle; Ask validation, compact refusal and pause tests match copy.
- **Proof:** Swap which refusal fires; the typed check must fail.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzLcyc_DiscardRestoredCandidate`, `FuzzLcyc_DrainAsSteer`, `FuzzLcyc_InitPlugins`, `FuzzLcyc_ReserveSlot`, `FuzzSessionLifecycleNotificationFaultCoverage`, `FuzzSessionLifecyclePhaseFaultCoverage`, `FuzzSessionLifecyclePromptHookCoverage`, `FuzzSessionLifecyclePureTailCoverage`, `FuzzSessionLifecycleTailCoverage`, `FuzzSessionLifecycleTeardownCoverage`; `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently`.
- **Docs:** files that name these tests: `docs/developing-evener/system-prompting.md`, `docs/product/friction.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `test/scenarios/job-delegate-result-schema.md`, `test/scenarios/job-watch-caller-notification-delivery.md`.
- **Shares test files with other lanes:** KT-08, KT-04, AS-37.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-I1a | `agent-session-tools-worktree` 10; `agent-session-tools-exec` 10; `agent-session-tools-rest` 19; `agent-session-client-attention-ask-1` 12, 13; `agent-session-rest-1` 7, 20; `agent-session-rest-2` 5; `agent-jobs-watch-transcript-1` 13 | -331 | `agent/`: session_ask_test, session_capabilities_test, session_tools_shell_test, session_fold_publication_test, job_notify_test, session_tools_worktree_test, session_worktree_relock_test, session_tools_jobs_watch_test (+36 more) |
| AP-I1b | `agent-session-client-attention-ask-2` 22; `agent-session-goal-retirement-activity` 17; `agent-session-model-skill-memory-2` 23; `agent-delegate-resource-attention` 16; `agent-delegate-tree-rest-2` 17 | -219 | `agent/`: session_close_warning_test, session_lifecycle_test, session_notes_controls_test, session_notes_test, delegate_resource_supervision_test, subagents_covtest_test, session_communicate_endturn_oneshot_test, session_openai_malformed_tool_call_test (+36 more) |
| AP-I1c | `agent-delegate-tree-rest-1` 20; `agent-cov-fuzz-files` 15; `agent-root-rest-1` 23; `agent-root-rest-2` 5 | -238 | `agent/`: failure_steering_test, settlement_salvage_test, delegate_shell_repair_covtest_test, delegate_lane_branch_disposal_test, delegate_task_list_test, delegate_name_arg_test, delegate_starter_disclosure_test, delegate_shared_workspace_test (+31 more) |

#### XL-02. Closed job output: one owner for rune alignment

Lane 4. Net -80 over 1 PR. Risk: medium. Gate: none. Depends on: AP-G4.

- **Steps:** Recipe F. Keep the snapshot suite and one wiring test for the closed reader.
- **Proof:** Cut one byte into a rune at head, then tail: the owner fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-02 | `x-cross-layer-duplication` 8 | -80 | `agent/`: jobs_output_head_align_test, jobs_output_tail_align_test; `agent/internal/jobstore/`: output_rune_align_test, output_snapshot.go, output_snapshot_fd.go, output.go |

### Wave 1, lane 5: Agent: execenv and sandbox

#### AS-06. FIFO guard into `internal/testfs`

Lane 5. Net -65 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Largest pieces: FIFO tripwires are copied, and one FIFO test has none.
- **Proof:** Open the FIFO without the nonblocking guard; each caller fails at its deadline.
- **Shares test files with other lanes:** AS-05, AS-42, AS-43.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-06 | `agent-subpackages-2` 17 | -65 | `agent/plugin/`: plugin_read_fifo_unix_test; `agent/memorypages/`: memory_migrate_unix_test, memory_page_unix_test; `internal/plugins/`: openblock_fifo_unix_test; `agent/skill/`: read_capped_unix_test |

#### AS-16. `execenv` grep

Lane 5. Net -1,075 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-09.

- **Steps:** Recipe F. Largest pieces: Native grep modes are tested in three files; Over-cap grep disclosure is pinned by two files; Ripgrep oversize-note tests overlap, and one pins wording against golden files.
- **Proof:** Add case, brace and binary rows first. Break each in the native reader; `TestGrepEmitsOneShapeWithOrWithoutRipgrep` fails.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzRgCapture`.
- **Shares test files with other lanes:** AS-07, AS-41, KT-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-16a | `agent-execenv-sandbox-1` 1 | -521 | `agent/execenv/`: local_test, cov_s4_local_test, local_execseam_test, local_grepnative_count_test, grep_shape_test, grep_arm_parity_unix_test |
| AS-16b | `agent-execenv-sandbox-1` 2, 9, 10 | -448 | `agent/execenv/`: grep_oversize_test, grep_rg_oversize_unix_test, grep_truncation_test, grep_readcap_test, grep_pseudofs_test, grep_shape_test, grep_oversize_scan_test, grep_pseudo_stream_unix_test (+7 more) |
| AS-16c | `agent-execenv-sandbox-1` 12 | -106 | `agent/execenv/`: glob_ignore_budget_test |

#### AS-17. `execenv` environment, resolver and small groups

Lane 5. Net -600 over 2 PRs. Risk: medium. Gate: none. Depends on: AS-08, AS-16.

- **Steps:** Recipe F. Largest pieces: Resolver and gitpath coverage tests repeat stronger tests; Environment policy is tested in process and again by spawning env; Small duplicate groups.
- **Proof:** Ignore `EnvPolicy` in `ExecCommand`; return unhandled from `localStructuralMainRoot`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzFc2BuildRipgrepArgs`, `FuzzFc2ResolveGrepDir`.
- **Shares test files with other lanes:** AS-41.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-17a | `agent-execenv-sandbox-1` 3, 23, 21 | -310 | `agent/execenv/`: local_test, cov_s4_local_test, local_covtest_test, fuzz_fc2_grepargs_test, local_root_containment_test, local_search.go |
| AS-17b | `agent-execenv-sandbox-1` 4 | -290 | `agent/execenv/`: project_resolver_covtest_test, project_resolver_misc_covtest_test, project_resolver_test, gitpath_cache_unix_test, gitpath_mainroot_test, cov_s4_local_test |

#### AS-18. `execenv` edit and read-window tables

Lane 5. Net -540 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Edit tests repeat one scaffold and one set of cases; Read-window tests repeat the 'both entries agree' block and number-line cases.
- **Proof:** Write before validating every edit; drop the BOM; number lines from zero.
- **Shares test files with other lanes:** AS-41.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-18a | `agent-execenv-sandbox-1` 5 | -450 | `agent/execenv/`: local_edit_batch_test, cov_s4_local_test, local_test, local_edit_match_test |
| AS-18b | `agent-execenv-sandbox-1` 13 | -90 | `agent/execenv/`: read_file_v2_test, number_lines_test, numberlines_bytes_test |

#### AS-19. `execenv` plain and sandboxed pairs, dead roots

Lane 5. Net -590 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Plain and sandboxed twins are written out twice, and one global seam exists for the plain half; dead_sandbox_root_test.go repeats its setup across 22 tests.
- **Proof:** Break each rule in one implementation; only that subtest fails.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** AP-B1, AS-07.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-19a | `agent-execenv-sandbox-1` 6 | -330 | `agent/execenv/`: list_dir_budget_test, glob_grep_scoping_test, listdir.go, securepath_fdops_unix.go |
| AS-19b | `agent-execenv-sandbox-1` 7 | -260 | `agent/execenv/`: dead_sandbox_root_test, dead_working_dir_test, file_op_arm_parity_test |

#### AS-21. `sandbox` cache floor

Lane 5. Net -280 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Sixteen npmrc cache-floor tests repeat one policy literal; Go cache-floor tests repeat one policy, and some repeat a scenario.
- **Proof:** Ignore each npmrc source in turn. Treat a relative `GOENV` as empty; today's two tests miss that.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-21 | `agent-execenv-sandbox-2` 1, 2 | -280 | `agent/sandbox/`: env_floor_test |

#### AS-22. `sandbox` content roots, grants, credential masks

Lane 5. Net -560 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Content-root tests rebuild the same home and config tree across 58 tests; Spawned-only read grants are tested three times over; State-root credential masks are pinned in three near-identical files.
- **Proof:** Return false from `maskOverlapsCarveOut`; append each grant to the file-tool roots; drop each credential child.
- **Shares test files with other lanes:** AP-B2, AS-05.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-22a | `agent-execenv-sandbox-2` 3, 6 | -410 | `agent/sandbox/`: content_roots_test, developer_tools_test, git_global_config_test, resolve_test, content_fixture_test; `agent/execenv/`: sandbox_content_roots_test |
| AS-22b | `agent-execenv-sandbox-2` 7 | -150 | `agent/sandbox/`: state_mask_test, state_root_mask_test, mcp_oauth_mask_test, config_mask_test |

#### AS-23. `sandbox` contract, coverage files, structural fixtures

Lane 5. Net -970 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-08, CI-02.

- **Steps:** Recipe F. Largest pieces: Tests whose subject is test code; Four coverage-labelled files need pruning and rehoming; Nested-package and refusal cases are tested at two layers.
- **Proof:** Return `/` as a write root; drop `O_NOFOLLOW`; drop the regular-file check.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzSandboxContractMaterializers`, `FuzzSandboxPublicContractHarness`, `FuzzSandboxStructuralContract`, `FuzzSandboxProbe`, `FuzzResolve`, `FuzzReRoot`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-23a | `agent-execenv-sandbox-2` 8, 12, 13, 17 | -420 | `agent/sandbox/`: bwrap_test, resolve_test, gitsurface_covtest_test, session_scratch_covtest_test, gitsurface_test, sandbox_covtest_test, session_scratch_test; `agent/execenv/`: securepath_covtest_test (+9 more) |
| AS-23b | `agent-execenv-sandbox-2` 14 | -60 | `agent/sandbox/`: resolve_test, bwrap_test, fuzz_contract_structural_test, argvtest_helpers_test, reroot_test; `agent/execenv/`: securepath_test, sandbox_escape_test |
| AS-23c | `agent-execenv-sandbox-2` 16 | -490 | `agent/sandbox/`: contract_test, fuzz_resolve_test, reroot_test, contract_harness_fuzz_test; `agent/sandbox/sandboxtest/`: contract_test, prober_test |

#### AS-24. `execenv` sandbox tools and ripgrep capture

Lane 5. Net -310 over 1 PR. Risk: medium. Gate: none. Depends on: AS-03.

- **Steps:** Recipe F. Largest pieces: ripgrep capture tests repeat scenarios and carry review history; sandbox_tools_test.go repeats the escape suite; Error and note wording used as the check.
- **Proof:** Follow symlinks in `openInRoot`; join a stream that has a cut slot.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzRgCapture`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-24 | `agent-execenv-sandbox-2` 5, 11, 10 | -310 | `agent/execenv/`: sandbox_tools_test, rg_capture_test, sandbox_escape_test, securepath_test; `agent/sandbox/`: denial_test, resolve_test |

#### AS-20. `execenv` close-out: names, comments, parallel

Lane 5. Net -150 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Small-file sprawl, history comments and dead Windows skips; Seven files are named for coverage work; Seven fakes of commandRuntime.
- **Proof:** Moves proven with `test-inventory.sh`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzProcessRuntimeProgram`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** AS-07, AS-41, KT-01, KT-09, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-20 | `agent-execenv-sandbox-1` 11, 15, 18, 20, 19 | -150 | `agent/execenv/`: local_test, local_edit_batch_test, cov_s4_local_test, project_resolver_covtest_test, gitignore_covtest_test, grep_partial_timeout_test, project_resolver_test; `scripts/fuzz/`: fuzz-targets.txt (+23 more) |

### Wave 1, lane 6: Agent: MCP, OAuth, code mode

#### AS-05. Move `testperm` to root `internal/`, delete its copies

Lane 6. Net -80 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. 25 importers. Update `testing.md:130`. Root, agent and hub packages can use it; `auth`, `llm`, `execsupport` and `identifier` cannot. Largest pieces: Permission-probe helper is copied four times because the shared one cannot be imported; Two permission tests skip the enforcement probe, and the probe helper is duplicated; Permission tests skip on uid 0 because agent code cannot import testperm.
- **Proof:** Helper move; its own tests cover it.
- **Shares test files with other lanes:** AS-43, AP-B2, AS-06, AS-22, AS-07, AS-42.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-05 | `agent-mcp-1` 15; `agent-mcp-2` 11; `agent-subpackages-2` 19 | -80 | `agent/mcpauth/`: logout_test, store_unix_test; `agent/plugin/`: evenerwide_covtest_test; `agent/internal/mcp/`: oauth_recovery_test; `agent/sandbox/`: mcp_oauth_mask_test; `cmd/evener-hub/internal/testperm/`: testperm.go; `agent/memorypages/`: memory_migrate_unix_test, memory_migrate_alternation_unix_test (+1 more) |

#### AS-25. OAuth manager fixture

Lane 6. Net -1,210 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: OAuth manager scenarios rebuild the same 40-line fixture; Held-call, blocked-dial and token-rotation harnesses are copied across OAuth tests; In-memory MCP servers are built by seven near-identical helpers and inline copies.
- **Proof:** No scenario removed. Skip observer fencing; the same tests fail before and after.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzMCPManagerProgram`.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`.
- **Shares test files with other lanes:** AS-07, KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-25a (2 PRs, split by file) | `agent-mcp-1` 1 | -762 | `agent/internal/mcp/`: oauth_recovery_test, manager_test, oauth_session_test |
| AS-25b | `agent-mcp-1` 9, 11, 10 | -448 | `agent/internal/mcp/`: oauth_session_test, oauth_recovery_test, cov_parallel_test, cov_reconnect_test, cov_rollback_test, breaker_iserror_test, manager_program_fuzz_test, manager_test (+1 more) |

#### AS-26. `mcp` close-out

Lane 6. Net -205 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Coverage-labelled files hold real tests under the wrong names, plus three true duplicates; Wall-clock timing decides several results; Non-loopback anonymous connect is proven in two layers with a copied server setup.
- **Proof:** Skip header injection; connect servers serially.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** AS-07, KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-26 | `agent-mcp-1` 12, 17, 14, 25, 24 | -205 | `agent/internal/codemode/`: bridge_test, errors_test; `agent/internal/mcp/`: cov_reconnect_test, cov_s5_headers_test, oauth_session_test, breaker_iserror_test; `agent/internal/mcphttp/`: mcphttp_test; `agent/internal/singlecall/`: complete_test (+11 more) |

#### AS-27. Login-flow helpers, then the small OAuth server kit

Lane 6. Net -810 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Login-flow tests repeat the script, resolver, challenge and complete steps; OAuth authorization servers are faked separately in several packages.
- **Proof:** Delete a newer cached client on a stale `invalid_client`.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** KT-08, AS-07, KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-27a (2 PRs, split by file) | `agent-mcp-1` 2 | -715 | `agent/mcpauth/`: flow_test |
| AS-27b | `agent-mcp-1` 16 | -95 | `agent/internal/mcphttp/`: mcphttp_test; `agent/internal/mcp/`: manager_test; `agent/mcpauth/`: oauth_helpers_test |

#### AS-28. `codemode` and `singlecall` helpers

Lane 6. Net -870 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Code-mode bridge tests hand-build pools, workers and frames; Single-call tests repeat adapters, sinks and query setup; Misnamed, stale and padded bridge tests.
- **Proof:** Drop a host response; drop the document-capability check.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-28a (2 PRs, split by file) | `agent-mcp-1` 3 | -550 | `agent/internal/codemode/`: bridge_test, errors_test, pool_test |
| AS-28b | `agent-mcp-1` 20, 21 | -320 | `agent/internal/codemode/`: bridge_test; `agent/internal/singlecall/`: caller_test, complete_test |

#### AS-29. `mcpauth` transport: duplicates, then the gate, then the split

Lane 6. Net -1,295 over 4 PRs. Risk: medium. Gate: none. Depends on: AS-02, AS-28.

- **Steps:** Recipe F. Largest pieces: Scripted OAuth server cannot hold a request, so concurrency tests hand-write whole servers; Four transport scenarios are proven twice; TestResolveClientPriorityAndCache is a table written longhand.
- **Proof:** Skip pre-send adoption at `transport.go:752`; clear `SignInID` on refresh. Move that assertion first.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-29a | `agent-mcp-2` 3, 5, 10 | -425 | `agent/mcpauth/`: transport_session_test, logout_test, transport_challenge_test, refresh_test, transport_test, transport.go, registration_test |
| AS-29b (2 PRs, split by file) | `agent-mcp-2` 1 | -650 | `agent/mcpauth/`: transport_session_test, store_unix_test, transport_challenge_test, logout_test, oauth_helpers_test, transport_test |
| AS-29c | `agent-mcp-2` 9, 16 | -220 | `agent/mcpauth/`: registration_test, store_unix_test, transport_session_test, transport_test, refresh_test; `agent/mcpconfig/`: config_test; `docs/developing-evener/`: testing.md |

#### AS-30. `mcpprobe`

Lane 6. Net -325 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: mcpprobe OAuth tests repeat the full probe harness in every subtest; Two probe scenarios repeat other probe tests.
- **Proof:** Tie refresh to the probe's context.
- **Shares test files with other lanes:** KT-01, KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-30 | `agent-mcp-2` 6, 2 | -325 | `agent/mcpprobe/`: mcpprobe_test |

#### AS-31. `mcpconfig`

Lane 6. Net -330 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: mcpconfig tests rebuild config-layer fixtures inline although helpers exist; Clone tests in config_test.go should be table rows; Serial tests with no process-wide reason.
- **Proof:** Use the trusted expander for project files.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-31 | `agent-mcp-2` 7, 8, 14, 15, 17 | -330 | `agent/mcpconfig/`: config_test, oauth_discovery_mode_test; `agent/mcpauth/`: refresh_test, transport_session_test |

### Wave 1, lane 7: Agent: internal and other subpackages

#### AS-07. Remove fixed waits and oversized fixtures

Lane 7. Net -14 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Workspace quota tests allocate far more than needed; One ACP stop test waits out a real 5-second budget; A package variable forces three MCP manager tests to run alone.
- **Proof:** Remove the cancel branch in `cancelAndSettleRun`; remove the cleanup timeout; skip the quota check.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `docs/product/lifecycles.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`.
- **Shares test files with other lanes:** AS-25, AS-26, AS-16, KT-08, AS-19, AS-20, AS-05, AS-27.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-07 | `agent-subpackages-1` 2, 10; `agent-mcp-1` 7, 22, 23; `agent-execenv-sandbox-1` 17 | -14 | `agent/internal/codemode/`: workspace_test; `agent/internal/mcp/`: oauth_recovery_test, oauth_session_test, manager_test; `agent/execenv/`: grep_arm_parity_unix_test; `agent/doctor/`: cancellation_test; `agent/transcript/`: transcript.go; `agent/acpdelegate/`: fence.go (+8 more) |

#### AS-32. `hooks` tables, then parallel

Lane 7. Net -530 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-12.

- **Steps:** Recipe F. Largest pieces: hooks_test.go has about 60 one-row runner tests and several duplicates; Four packages and hooks_test.go have no parallel tests.
- **Proof:** Route a PostToolUse exit 2 to the user.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.
- **Shares test files with other lanes:** XL-07, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-32a (2 PRs, split by file) | `agent-internal-1` 8 | -600 | `agent/internal/hooks/`: hooks_test, recursion_test, cov_s5_hooks_test, clientadapter_test |
| AS-32b | `agent-internal-1` 25 | +70 | `agent/internal/hooks/`: hooks_test; `agent/internal/atif/`: atif_test; `agent/internal/foldcache/`: foldcache_test; `agent/internal/installid/`: installation_id_covtest_test; `agent/internal/contextmgr/`: compaction_partner_messages_test |

#### AS-33. `delegatestore`

Lane 7. Net -600 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: store_covtest_test.go repeats one setup per injected fault; 28 fold rejection tests match error text and never check that state is unchanged; decodeLog's tolerance parameter is true only in tests.
- **Proof:** Remove one validation at a time; do not latch after a failed rollback.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-33a | `agent-internal-1` 10, 11, 14 | -391 | `agent/internal/delegatestore/`: store_covtest_test, store_test, store.go, envelope_kind_table_test, store_clone_covtest_test |
| AS-33b | `agent-internal-1` 13 | -209 | `agent/internal/delegatestore/`: fold_covtest2_test, fold_cov_test, fold_test |

#### AS-34. `contextmgr`

Lane 7. Net -760 over 2 PRs. Risk: medium. Gate: none. Depends on: AS-11.

- **Steps:** Recipe F. Largest pieces: Compaction tests hand-roll emit capture and split one ForceCompact run across six tests; Three rapid compaction models copy the same operations and invariants; Checkpoint duplicates, and a file-tracking test that skips one of its files.
- **Proof:** Always return true from `ForceCompact`; let a follow-up replace the original task.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `TestCompactionSeqFuzz`, `TestForceCompactDoubleLayerSeqFuzz`, `TestFc1MaybeCompactSeqFuzz`.
- **Docs:** files that name these tests: `docs/developing-evener/fuzzing.md`, `test/scenarios/compact-tool-pins-note-and-persists.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-34a | `agent-internal-1` 15, 16, 26 | -408 | `agent/internal/contextmgr/`: checkpoint_test, compact_test, unknown_window_default_test, compaction_kind_test, context_strategy_test, compaction_policy_test, context_manager_coverage_test, cov_s5_strategies_test (+4 more) |
| AS-34b | `agent-internal-1` 18, 27 | -352 | `agent/internal/contextmgr/`: compaction_partner_messages_test, compaction_seqfuzz_test, maybecompact_fc1_seqfuzz_test, forcecompact_doublelayer_seqfuzz_test |

#### AS-35. `atif`, `artifactstore`, `globpattern`, `frontmatter`, `foldcache`, `worktree`

Lane 7. Net -1,295 over 4 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: atif_test.go spends 1,898 lines on one conversion function; globpattern spreads one table over three files, and its fuzz comment contradicts a test; Worktree predicate and sidecar near-clones.
- **Proof:** Change one step mapping; skip remote candidates in `Merged`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzExpand`, `FuzzSidecarLifecycleProgram`, `FuzzWorktreePredicatesProgram`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-35a (2 PRs, split by file) | `agent-internal-1` 19 | -600 | `agent/internal/atif/`: atif_test, cov_s5_atif_test |
| AS-35b | `agent-internal-1` 20, 21 | -400 | `agent/internal/artifactstore/`: store_covtest_test, store_test; `agent/internal/globpattern/`: expand_classtest_test, expand_test, expand_covtest_test, expand_fuzz_test |
| AS-35c | `agent-internal-1` 28; `agent-internal-2` 14 | -295 | `agent/internal/frontmatter/`: frontmatter_test; `agent/internal/worktree/`: predicates_test, sidecar_test, program_fuzz_test; `agent/internal/foldcache/`: foldcache_test |

#### AS-36. `jobstore`

Lane 7. Net -872 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-10.

- **Steps:** Recipe F. Largest pieces: Output-store tests repeat setup, Head/Tail/Grep one-shots and pending-metadata recovery; store_incremental_test.go holds two topics and nine overlapping filesystem fakes; jobstore coverage-wave files overlap and use bare error checks.
- **Proof:** Return final metadata while a pending file exists; ignore the append's seek.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-36a | `agent-internal-1` 12, 23; `agent-internal-2` 13 | -224 | `agent/internal/jobstore/`: read_events_test, output.go, cov_s4_jobstore_test, cov_w2tail_output_test, read_events.go, watch.go, jobstore_covtest_test, cov_w3sub_output_test |
| AS-36b | `agent-internal-2` 11 | -278 | `agent/internal/jobstore/`: store_incremental_test |
| AS-36c | `agent-internal-2` 12 | -370 | `agent/internal/jobstore/`: output_test, cov_w2tail_output_test, cov_w3sub_output_test |

#### AS-37. `tool/repair` explanation tables

Lane 7. Net -2,030 over 5 PRs. Risk: medium. Gate: none. Depends on: AP-G6 (coordinate rows).

- **Steps:** Recipe F. Ruling Q18 leaves the `explain.go` production code alone. `package agent` keeps only rows that pin `offendingField` and `offendingKeywordLocation`. Largest pieces: 128 copy-paste oneOf explanation tests feed hand-written, often impossible validator locations; explain_covtest_test.go repeats golden explanation tests and pokes private helpers.
- **Proof:** Ignore sibling bounds in the enum check. List any row no real input can reach.
- **Shares test files with other lanes:** AP-G6, AP-I1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-37a (4 PRs, split by file) | `agent-internal-2` 1 | -1,700 | `agent/internal/tool/repair/`: explain_oneof_review_test, explain_oneof_test; `agent/`: session_tool_repair_issue621_test |
| AS-37b | `agent-internal-2` 6 | -330 | `agent/internal/tool/repair/`: explain_covtest_test, explain_test |

#### AS-38. `tool`

Lane 7. Net -1,690 over 5 PRs. Risk: medium. Gate: none. Depends on: AS-37, AS-10.

- **Steps:** Recipe F. Largest pieces: apply_patch success, mismatch and traversal cases are one table written many times; Schema-shape checks repeated per tool instead of one table over all definitions; Coverage-wave, task and review labels in test files and names, with stale line-number comments.
- **Proof:** Disable a matching tier; re-add a removed parameter; keep only head lines.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzTask8OutputRecovery`.
- **Docs:** files that name these tests: `docs/research/2026-09-10-skills-implementation-study.md`.
- **Shares test files with other lanes:** KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-38a | `agent-internal-2` 5, 7 | -396 | `agent/internal/tool/`: definitions_test, cov_s4_tool_test, cov_w3sub_apply_patch_test, cov_w2tail_apply_patch_test, tool_covtest_test, breaker_covtest_test; `agent/internal/sessionlog/`: cov_s5_sessionlog_test, sessionlog_test (+6 more) |
| AS-38b | `agent-internal-2` 8, 15 | -435 | `agent/internal/tool/`: definitions_test, breaker_semantic_test, breaker_dispatch_test |
| AS-38c (2 PRs, split by file) | `agent-internal-2` 9 | -628 | `agent/internal/tool/`: apply_patch_test, cov_w3sub_apply_patch_test, apply_patch_sandbox_test |
| AS-38d | `agent-internal-2` 10 | -232 | `agent/internal/tool/`: registry_test |

#### AS-39. `doctor` audit

Lane 7. Net -650 over 2 PRs. Risk: medium. Gate: none. Depends on: AS-07.

- **Steps:** Recipe F. Largest pieces: Audit reproducibility tests repeat the same fixtures and paths; Eight audit cap tests build 1,717 sessions to check four scenarios; Review-round labels and history in audit test names, comments and production code.
- **Proof:** Remove the `SessionRefs` truncation. No test catches that today.
- **Docs:** files that name these tests: `internal/bundled/skills/doctoring-evener/references/writing-runbooks.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-39a | `agent-subpackages-1` 1, 3, 14 | -417 | `agent/doctor/`: audit_test, audit.go, jobs_test, watches_test, turnids_test, apilog_test |
| AS-39b | `agent-subpackages-1` 4, 12 | -233 | `agent/doctor/`: audit_test, apilog_test, audit.go, turnids_test, transcript_test, sessions_test; `agent/command/`: expand_test |

#### AS-40. `doctor` remainder, `events`, `command`, `htmlapps`, `acpdelegate`

Lane 7. Net -265 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Many tests are serial with no stated reason; Smaller table folds and inlined assertions; Doctor report tests rebuild one fixture to check one field each.
- **Proof:** Pass a background context to each reader; swap two event kinds.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzDr2APILog`, `FuzzDr2BuildWatchReport`, `FuzzArRenderTranscript`, `FuzzEventDataProgram`.
- **Docs:** files that name these tests: `docs/product/session-activity.md`.
- **Shares test files with other lanes:** KT-08, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-40 | `agent-subpackages-1` 6, 8, 9, 13, 11, 15, 16 | -265 | `agent/doctor/`: sessions_test, cancellation_test, health_test, transcript_test, watches_test, locate_test; `agent/htmlapps/`: store_test; `agent/events/`: events_test (+16 more) |

#### AS-41. `transcript`

Lane 7. Net -700 over 2 PRs. Risk: medium. Gate: none. Depends on: AP-F1.

- **Steps:** Recipe F. Largest pieces: Transcript writer fault, sync and closed-writer tests are one setup copied many times; Resume and decode tests repeat rows of the corpus tables; Six transcript read-back helpers, and shared helpers living in topical files.
- **Proof:** Skip the rollback truncate; truncate before checking the header.
- **Shares test files with other lanes:** AS-16, AS-17, AS-18, AS-20.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-41a | `agent-subpackages-2` 4 | -400 | `agent/transcript/`: cov_s4_transcript_fault_test, durability_test, writer_boundaries_test, transcript_test, record_test |
| AS-41b | `agent-subpackages-2` 5, 6 | -300 | `agent/transcript/`: format_v2_test, resume_corpus_test, cov_s4_transcript_fault_test, transcript_test, durability_test, deferred_door_test, shared_file_test, writer_boundaries_test (+5 more) |

#### AS-42. `plugin` parsers and loader

Lane 7. Net -940 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-13, AP-F1.

- **Steps:** Recipe F. Largest pieces: Plugin agent, command and hook parser tests are clone walls; plugin_test, evenerwide and plugin FIFO tests repeat setup and ignore fixture errors.
- **Proof:** Drop comma splitting; let the file win over inline servers.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.
- **Shares test files with other lanes:** AS-06, AS-05.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-42a (2 PRs, split by file) | `agent-subpackages-2` 7 | -620 | `agent/plugin/`: agents_test, hooks_test, commands_test, plugin_test, discover_test |
| AS-42b | `agent-subpackages-2` 8 | -320 | `agent/plugin/`: plugin_test, evenerwide_test, plugin_read_fifo_unix_test |

#### AS-43. `schema`, `task`, `skill`, `memorypages`

Lane 7. Net -875 over 3 PRs. Risk: medium. Gate: none. Depends on: AS-13, AS-14.

- **Steps:** Recipe F. Largest pieces: SessionMeta and Turn round trips use one file per field; Task store rejection, fence and deep-copy tests are repeated; Schema metadata listing, id validation and symlink tests need shared tables.
- **Proof:** Rename one JSON tag; skip the fence in `ApplyBatch`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzWvSelfInfluenceDepth`, `FuzzApSkillFileParse`.
- **Shares test files with other lanes:** AS-05, AS-06.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AS-43a | `agent-subpackages-2` 9, 15, 20, 13 | -416 | `agent/skill/`: load_test, discovery_test, cov_s5_skills_test; `agent/transcript/`: cov_s4_transcript_fault_test; `agent/schema/`: cov_s5_snapshot_test, snapshot_worktree_test, snapshot_shared_notes_test, communicate_state_test (+27 more) |
| AS-43b | `agent-subpackages-2` 10, 11 | -362 | `agent/task/`: task_store_test, task_store_publication_regression_test, cov_s5_task_test; `agent/schema/`: snapshot_meta_errors_test, snapshot_id_validation_test, snapshot_meta_symlink_unix_test, snapshot_meta_wrapper_test, sessionmeta_revision_test (+1 more) |
| AS-43c | `agent-subpackages-2` 18 | -98 | `agent/memorypages/`: wrappers_test, memory_migrate_test, memory_migrate_alternation_unix_test, memory_migrate_unix_test |

### Wave 1, lane 8: Hub root

#### HB-15. Move shared helpers out of topical files

Lane 8. Net -220 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Largest pieces: The voice e2e kit lives in a topical file and its speech prologue is copied; Provision and plan helpers sit in topical files, plus small repeated stanzas; Three general scripted sources coexist and the handshake helper is under-used.
- **Proof:** Pure moves; empty inventory diff. root-rest-1-8 second commit adds `playReply`, which must keep the held second execution active. Temp-file fold: leave the temp file behind, `TestHubTOMLRewriteWritesBanner` fails.
- **Docs:** files that name these tests: `docs/product/voice.md`, `docs/web-ui/parity/parity-m8-periphery.md`.
- **Shares test files with other lanes:** KT-04, KT-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-15 (2 PRs, split by file) | `hub-app-threads-relay-auth-1` 20; `hub-root-rest-3` 17, 18; `hub-app-host-b` 19; `hub-root-rest-1` 8; `hub-app-threads-relay-auth-2` 4; `hub-app-rest` 18 | -220 | `cmd/evener-hub/`: schedule_adapter_test, e2e_voice_stop_recovery_test, app_threadread_test, app_auth_instance_test, app_jobs_test, app_force_stop_test, app_relay_test, rpc_test_helpers_test (+20 more) |

#### HB-16. One build-identity stamp and one package-variable swap

Lane 8. Net -438 over 2 PRs. Risk: low. Gate: none. Depends on: KT-09.

- **Steps:** Recipe K. Largest pieces: Package-variable swaps are hand-written 90 times; add one swapForTest helper; Hub-restart seam preamble copied across restart tests; Build identity is swapped through package globals by hand.
- **Proof:** Setup only, apart from `TestHubRestartOnlyUsesManagedInstallLock`: skip `AcquireInstallLockForVerify` at `app_update.go:655`, and both `HoldsManagedInstallLockAcrossExec` and `AbortsWhileAnotherInstallerHoldsTheLock` fail. `hubUpdateMu` resets stay out of the swap helper.
- **Shares test files with other lanes:** HB-39, KT-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-16 (2 PRs, split by file) | `hub-app-host-b` 13; `hub-internal-rest` 16; `hub-app-threads-relay-auth-2` 1, 2; `hub-root-rest-3` 10 | -438 | `cmd/evener-hub/`: app_host_restart_recovery_test, app_restart_test, restart_test, app_restart_unix_test; `cmd/evener-hub/internal/sshconn/`: installer_embedded_test, deploy_test, compatible_bootstrap_test, snapshot_pin_test (+1 more) |

#### HB-18. Relay fixture and recovery tests

Lane 8. Net -1,195 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-01, HB-15, KT-01.

- **Steps:** Recipe F. Largest pieces: Relay tests rebuild the same hub, lease and clients by hand; Relay tests copy the server bootstrap and first-subscribe handshake; 119 positive waits use a one or two second limit.
- **Proof:** No behavior removed except app-rpc-8 and app-threads-relay-auth-1-10 folds: suppress the recovery resync, both rows fail; substitute the closed set on an idle frame, a stamp row fails. Keep one strict and one skipping resync receive; keep the race files for `raceDetectorEnabled`.
- **Shares test files with other lanes:** KT-01, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-18a | `hub-app-threads-relay-auth-1` 7, 8 | -431 | `cmd/evener-hub/`: app_relay_test, app_relay_departure_test, rpc_test_helpers_test, app_relay_backstop_test, app_relay_identity_test |
| HB-18b | `hub-app-rpc` 7, 8 | -450 | `cmd/evener-hub/`: app_rpc_relay_recovery_test, app_rpc_relay_helpers_test, rpc_test_helpers_test, app_rpc_relay_stop_test |
| HB-18c | `hub-app-rpc` 10; `hub-app-threads-relay-auth-1` 10 | -314 | `cmd/evener-hub/`: app_relay_closed_capabilities_test, app_rpc_relay_recovery_test, app_rpc_relay_helpers_test, app_rpc_relay_stop_test, app_rpc_parity_test, relay_resync_race_test, relay_resync_norace_test, app_relay_status_json_test (+1 more) |

#### HB-19. Force-stop and stopped-session seeding

Lane 8. Net -950 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-15.

- **Steps:** Recipe F. Largest pieces: Recovery-lock setup sequence is copied about 62 times across the package; Force-stop fence tests repeat one scaffold about sixteen times; Resume-lock recovery staging and refusal tests have no shared helper.
- **Proof:** Remove the under-fence identity recheck: `TestForceStopFenceRefusalLeavesAdmissionEpochsUnchanged` fails. Blank each changed field in both `OwnershipFingerprint` and `daemonIdentity`: its row fails. Drop the under-reservation deletion recheck: reservation, fallback and sibling tests fail. Release ownership before the child is reaped: `resume_lifetime` 200, 716, 828 fail.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-19a | `hub-app-threads-relay-auth-1` 6, 4, 5 | -448 | `cmd/evener-hub/`: app_force_stop_test, app_force_stop_descendant_test, app_force_stop_exit_faults_test, app_fork_capabilities_test, app_force_stop_persist_refusal_test, app_relay_closed_capabilities_test |
| HB-19b | `hub-root-rest-1` 3; `hub-app-threads-relay-auth-2` 12 | -384 | `cmd/evener-hub/`: force_stop_deletion_ordering_test, app_resume_alias_test, force_stop_confirmed_stopped_cancellation_test, app_resume_recovery_escape_test, force_stop_deletion_fence_reservations_test, confirmed_stopped_shutdown_window_test, app_turn_start_resume_only_test |
| HB-19c | `hub-root-rest-3` 12 | -119 | `cmd/evener-hub/`: resume_lifetime_test |

#### HB-20. Resume, turn-start and RPC scenario tables

Lane 8. Net -1,955 over 5 PRs. Risk: medium. Gate: none. Depends on: HB-18.

- **Steps:** Recipe F. Largest pieces: turn_start_resume_retry copies one harness nine times; Resume-a-past-session setup is hand-built beside an existing fixture; thread_start and model_list tests are input permutations.
- **Proof:** Three PRs. `correlateRetryFailure` returns its input: the uncorrelated row fails. Receipt comparison always adopts: the foreign and differing-inside rows of `TestAdoptCallerMutationResultPreservesReceipt` fail. Drop resume retry or a capability check per method: its row fails. Drop the instance commit broadcast: all four subtests of `TestHubRPCInstanceBroadcastEchoesOriginClientId` fail.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `test/scenarios/web-goal-set-and-complete.md`, `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.
- **Shares test files with other lanes:** KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-20a | `hub-app-rpc` 3 | -430 | `cmd/evener-hub/`: app_rpc_turn_start_resume_retry_test |
| HB-20b | `hub-app-rpc` 4, 6, 12 | -445 | `cmd/evener-hub/`: app_rpc_turn_start_resume_retry_test, app_rpc_instance_broadcast_test, app_rpc_test, app_rpc.go |
| HB-20c | `hub-app-rpc` 5 | -360 | `cmd/evener-hub/`: app_rpc_parity_test, app_rpc_test, app_rpc_effort_resume_test, app_rpc_resume_test |
| HB-20d | `hub-app-rpc` 13, 14 | -360 | `cmd/evener-hub/`: app_rpc_thread_start_test, app_rpc_agents_doc_test, app_rpc_model_list_test, app_rpc_transcript_display_test, app_rpc_keybindings_test |
| HB-20e | `hub-app-rpc` 16, 17 | -360 | `cmd/evener-hub/`: app_rpc_settings_overview_test, app_rpc_item_paging_test, app_rpc_deletion_fence_test, app_rpc_helpers_test, app_rpc_session_image_test |

#### HB-21. Thread-read fixtures

Lane 8. Net -785 over 2 PRs. Risk: medium. Gate: none. Depends on: HB-15.

- **Steps:** Recipe F. Largest pieces: thread_read rebuilds the same hub operations about 35 times; Past-session seeding is re-written around existing kits; Reuse-read tests repeat daemon, rendezvous entry and relay setup.
- **Proof:** Setup only; unchanged inventory and coverage. Legacy entries stay unstamped.
- **Shares test files with other lanes:** KT-07, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-21a | `hub-app-rpc` 1; `hub-app-threads-relay-auth-2` 6, 15 | -440 | `cmd/evener-hub/`: app_rpc_thread_read_test, app_threadread_cold_replacement_test, app_threadread_test, rpc_test_helpers_test |
| HB-21b | `hub-app-threads-relay-auth-2` 5, 13, 21, 23 | -345 | `cmd/evener-hub/`: app_threadread_test, app_resume_reuse_read_test, app_threadread_repair_test, app_session_activity_relay_test, app_threadread_window_test, app_threadread_stable_turn_id_test, rpc_test_helpers_test, app_threadread_index_test |

#### HB-22. Thread list, start and totals tables

Lane 8. Net -575 over 2 PRs. Risk: medium. Gate: none. Depends on: HB-21.

- **Steps:** Recipe F. Largest pieces: Usage and failure totals are tested twice through one derivation; Idempotency tests rebuild the same daemon, remote hub and partial-error decode; Git-origin list tests are one table written five times.
- **Proof:** Ignore the divergence ordinal; return 0 for absent on a scan error; call the scan from the list projector: the table fails in both columns. Drop `sanitizeGitRemote` at `app_threadread.go:2160` only. Append registry plugin directories to `PluginDirs`: `explicit-local` fails. Keep `TestHubUpgradeClassifiesUncachedDaemonOwnership`.
- **Docs:** files that name these tests: `docs/product/friction.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-22a | `hub-app-threads-relay-auth-2` 7, 8, 9, 10, 20 | -435 | `cmd/evener-hub/`: app_threadstart_idempotency_test, app_threadread_usage_test, app_threadread_failures_test, app_threadlist_metadata_test, app_threadlifecycle_plugin_test, app_threadread.go, app_git_head_test; `identifier/`: repository_test |
| HB-22b | `hub-app-threads-relay-auth-2` 11, 19 | -140 | `cmd/evener-hub/`: app_restart_required_test, app_threadstart_source_test, app_threadstart_not_accepted_test, app_threadlifecycle.go, app_threadstart_source_dispatch_test; `cmd/evener-hub/internal/hubcore/`: prober.go, roster.go |

#### HB-23. Fork and page-fit tests

Lane 8. Net -475 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Fork tests repeat setup, overlap, and carry a dead branch and a reflection test; Page-fit tests to delete or fold; Page-fit fixtures are written out at each use.
- **Proof:** Remove the durable deletion check on the resolved session: the alias row fails. Change the item cap in the list wrapper only: `app_item_page_fit_test.go:2050` fails. Keep the reflection test at `app_fork_capabilities_test.go:708`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-23a | `hub-app-threads-relay-auth-1` 9, 17 | -340 | `cmd/evener-hub/`: app_item_page_fit_test, app_fork_capabilities_test |
| HB-23b | `hub-app-threads-relay-auth-1` 18 | -135 | `cmd/evener-hub/`: app_item_page_fit_test, app_item_page_fit_outline_test |

#### HB-17. Project and session delete fixture

Lane 8. Net -717 over 2 PRs. Risk: medium. Gate: none. Depends on: HB-11.

- **Steps:** Recipe F. Largest pieces: Project deletion tests copy one 20-35 line fixture about 22 times; Session-delete tests repeat project and index seeding; Five deletion failure tests share setup and outcome.
- **Proof:** Fixture first with an unchanged inventory. Scrub decisions before checking each stage's error: each of the five failure rows fails. Match reach by directory only, or skip subagents: the merged reach test fails. Remove each session-delete guard: its row fails. Cancellation returns a skip: `app_request_ownership_cancellation_test.go:192` fails.
- **Shares test files with other lanes:** KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-17a | `hub-root-rest-2` 2, 16 | -425 | `cmd/evener-hub/`: project_delete_test, project_delete_reach_test |
| HB-17b | `hub-root-rest-2` 3; `hub-app-threads-relay-auth-2` 14; `hub-app-rest` 10 | -292 | `cmd/evener-hub/`: app_session_delete_test, project_delete_test, app_request_ownership_cancellation_test |

#### HB-24. Auth and credential tests

Lane 8. Net -985 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-02, HB-15.

- **Steps:** Recipe F. Largest pieces: Auth tests to fold into tables or delete; credentials_test rebuilds one scripted host per test; OAuth login and device stubs are rewritten in each test.
- **Proof:** Record a rejection without the write-generation check: the `stale rejection` subtest fails. Implicit ignored, exact-case lookup, empty action mapped to Added, blank row dropped: each fails its push-credentials row. Every transition in the probe file keeps its case.
- **Shares test files with other lanes:** KT-04, KT-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-24a | `hub-app-threads-relay-auth-1` 12, 13, 16, 19 | -426 | `cmd/evener-hub/`: app_auth_conditional_set_test, app_auth_test, app_live_prefetch_test, app_auth_flow_endpoint_test, app_auth_instance_test, app_auth_gcpadc_test, app_auth_clear_stored_key_test |
| HB-24b | `hub-app-threads-relay-auth-1` 15; `hub-app-rest` 19 | -323 | `cmd/evener-hub/`: app_credential_probe_transitions_test, app_auth_gcpadc_test, app_auth_test, app_auth_credentials_test, app_auth_modes_test, app_auth_credential_rejection_test, app_auth_credentialjson_guard_test, app_auth_device_sweep_test (+1 more) |
| HB-24c | `hub-app-host-b` 7 | -235 | `cmd/evener-hub/`: app_host_credentials_test |

#### HB-25. MCP OAuth fixtures

Lane 8. Net -365 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: MCP OAuth tests ignore their own helpers; MCP OAuth tests bypass their own config and token helpers.
- **Proof:** Setup only. Token helper callers set `Expiry` themselves.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** XL-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-25 | `hub-app-rest` 6; `hub-root-rest-2` 13 | -365 | `cmd/evener-hub/`: app_mcp_oauth_test, mcp_overview_test, app_mcp_oauth.go |

#### HB-26. Instance, plugin and update tables

Lane 8. Net -1,276 over 4 PRs. Risk: medium. Gate: none. Depends on: HB-24.

- **Steps:** Recipe F. Largest pieces: Instance removal-failure matrix is about 22 hand-written tests; Twelve tests are contained in a stronger neighbor; Edit refusals, listing omissions, lock waits and alias toggles are rows of one table each.
- **Proof:** Order: containment deletes, then the matrix. Mutate `failedCleanup`, `failedWrite`, `failedReloadUnwritten`, `failedReloadWritten` one at a time. Allow several scheme words: the changed row (`Authorization=Bearer supersecret $PORTKEY_KEY`) fails; that row must land before 3954 is deleted. Flip each update-check condition. Since-walk starts at the newest turn: the since row fails.
- **Shares test files with other lanes:** KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-26a | `hub-app-rest` 3, 8, 13 | -411 | `cmd/evener-hub/`: app_plugins_test, app_instances_test, app_jobs_test, app_instances_keymode_test, app_write_applied_test, app_update_test, rpc_test_helpers_test, app_host_admin_test (+1 more) |
| HB-26b | `hub-app-rest` 1, 12 | -407 | `cmd/evener-hub/`: app_instances_test, app_write_applied_test, app_harness_admin_test, app_harness_launch_test, harness_launch_diagnostic_test |
| HB-26c | `hub-app-rest` 17, 7 | -325 | `cmd/evener-hub/`: app_instances_test, app_update_test, app_update_check_fields_test, app_instances_disabled_test, app_update.go |
| HB-26d | `hub-app-rest` 11 | -134 | `cmd/evener-hub/`: app_history_content_bounded_upstream_test |

#### HB-27. Host deploy and restart fixtures

Lane 8. Net -990 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-03, HB-15.

- **Steps:** Recipe F. Largest pieces: Hub-assisted restart and deploy-call scaffolding is copied throughout the deploy tests; The restart-attach family repeats one preamble and four gate wrappers; restart_recovery repeats one plan, deploy, wait, restart journey about a dozen times.
- **Proof:** Leave `restartHub` nil in `newHubHostManager`: hub-assisted tests fail (19 redundant assignments hide this today). Remove the running-version comparison: `app_host_deploy_test.go:615` fails. Write the terminal record before the gate release: every exits row fails. Target the PATH binary: the separate-PATH row fails.
- **Shares test files with other lanes:** KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-27a | `hub-app-host-a` 7; `hub-app-host-b` 3, 12 | -449 | `cmd/evener-hub/`: app_host_deploy_test, app_host_restart_recovery_test, app_host_config.go, app_host_probe_test, app_host_reconnect_test |
| HB-27b | `hub-app-host-a` 8, 9; `hub-app-host-b` 14 | -356 | `cmd/evener-hub/`: app_host_deploy_test, app_host_deploy_refusals_test, app_host_operation_worker_exits_test, app_host_operation_worker_gate_order_test |
| HB-27c | `hub-app-host-b` 2 | -185 | `cmd/evener-hub/`: app_host_restart_recovery_test |

#### HB-28. Host record, commit-order and boot-compensation fixtures

Lane 8. Net -640 over 2 PRs. Risk: medium. Gate: none. Depends on: HB-27.

- **Steps:** Recipe F. Largest pieces: The staged-then-file-put-back crash prologue is written out about 24 times; Fixtures are rebuilt inline instead of using the ones that exist; Plan tests repeat one preamble.
- **Proof:** Judge a staged removal by whole-file bytes: the `:961`/`:987` rows fail. Restore on a cleared intent, and treat undecodable content as absent: each fails its named row. Ignore the running launch path in the plan comparison: its row fails.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-28a | `hub-app-host-a` 5, 6; `hub-app-host-b` 10 | -380 | `cmd/evener-hub/`: app_host_record_commit_order_test, app_host_pipeline_test, app_host_record_migration_test, app_host_crash_matrix_test |
| HB-28b | `hub-app-host-a` 13, 23 | -260 | `cmd/evener-hub/`: app_host_remnants_test, app_host_manage_update_test, app_host_ops_test, app_host_deploy_test, app_host_manage_channel_generation_test |

#### HB-29. Host manage and admin overlaps

Lane 8. Net -835 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-28.

- **Steps:** Recipe F. Largest pieces: Host-removal cache tests overlap in the wiring file; Entry validation, update basics and late seeding are asserted more than once; Parked-mutation scaffolding exists in eight copies, one test unsafe.
- **Proof:** Add `evener/host/add` to the allow-list, or remove `evener/plugin/list`: `TestHostAdminAllowListMatchesCatalog` fails. Skip `forgetLastGoodThreads`; skip `RemoveSource`; pin the new generation in `newTeardownRemnant`; carry up only one counter; run the source mapping first. Repoint the production comments that cite deleted tests.
- **Shares test files with other lanes:** KT-03, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-29a | `hub-app-host-a` 10, 11, 12 | -370 | `cmd/evener-hub/`: app_host_manage_test, app_host_admin_test, app_host_remnants_test, app_host_manage_update_test |
| HB-29b | `hub-app-host-a` 14, 15 | -380 | `cmd/evener-hub/`: app_host_manage_wiring_test, app_host_manage_update_test, app_host_manage_test, app_host_manage_addr_test, app_host_records_test, app_host_manage_readd_race_test |
| HB-29c | `hub-app-host-b` 9 | -85 | `cmd/evener-hub/`: app_host_attach_test |

#### HB-30. Host mutation tests use the production record store

Lane 8. Net +100 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-28.

- **Steps:** Recipe F. Largest pieces: Most host-mutation tests run on a record backend production mutations never use.
- **Proof:** One file per PR, starting with `app_host_mutation_receipts_test.go`. Break the receipt write in `hostOpsRecordStore`: those tests stay green today and must fail after conversion.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-30 (3 PRs, split by file) | `hub-app-host-a` 1 | +100 | `cmd/evener-hub/`: hub_startup.go, app_host_record_boot.go, app_host_toml_store_test, app_host_manage_update_test, app_host_remnants_test, app_host_mutation_lock_balance_test, app_host_record_migration_test |

#### HB-31. Spawn and fake-daemon scripts

Lane 8. Net -450 over 2 PRs. Risk: medium. Gate: none. Depends on: HB-11.

- **Steps:** Recipe F. Largest pieces: Fake evener daemon scripts are pasted per test with the protocol version hard-coded; spawn_test.go clone families should be tables; Fake evener shell binary is hand-written across spawn tests.
- **Proof:** Drop `applyHubAPILogDefault` from Resume only: the resume rows fail. Skip redaction, ignore the protocol field, drop `reasoningEffortLevels`, stop setting `timed_out`: each fails its row. Keep `:1084` as the only test of `HubSpawner.ListLaunchModels`.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`, `test/scenarios/model-picker-recent-reflects-last-5-global.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-31 (2 PRs, split by file) | `hub-root-rest-1` 10; `hub-root-rest-3` 1, 2 | -450 | `cmd/evener-hub/`: spawn_test, child_provider_config_test, api_log_spawn_test, config_test, commit_provenance_spawn_test, spawn_daemonlog_test, spawn_gaps_test |

#### HB-32. Live-stack and retirement harness

Lane 8. Net -455 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Live-stack e2e tests inline helpers that already exist; daemon_retirement_e2e_test.go mixes a very large harness with its tests; In-process owner daemons are assembled inline.
- **Proof:** Treat zero as the default idle timeout: both launch rows fail. Accept a successor with another config identity: the unit row and one end-to-end row fail.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDaemonRetirementProcessAdmittedWorkResetsInterval`, `TestDaemonRetirementProcessDirectPositiveExits`, `TestDaemonRetirementProcessDirectZeroStaysResident`, `TestDaemonRetirementProcessHelperExitsWithItsFixture`, `TestDaemonRetirementProcessHubZeroStaysResident`, `TestDaemonRetirementProcessReadsDoNotResetInterval` (+3 more); `HubIntegrationRun` in `gatesurface.go`, if any of those are renamed.
- **Docs:** files that name these tests: `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-32a | `hub-root-rest-1` 9, 14, 16 | -445 | `cmd/evener-hub/`: daemon_retirement_e2e_test, e2e_control_without_turn_ids_test, e2e_resume_prompt_test, e2e_resume_prompt_midturn_test, e2e_model_switch_test, e2e_manager_stop_test, acp_archive_test, e2e_queue_prompt_exited_test (+3 more) |
| HB-32b | `hub-root-rest-3` 11 | -10 | `cmd/evener-hub/`: restart_test |

#### HB-33. Docs, config, endpoint and startup tests

Lane 8. Net -1,525 over 4 PRs. Risk: medium. Gate: none. Depends on: HB-11.

- **Steps:** Recipe F. Largest pieces: deploy_flags tests assert help copy and compile a Go program four times; doc_serve and doc_scratch tests hold near copies that fold into tables; Output image tests repeat PNG setup and one-row tool tests.
- **Proof:** Three or four PRs. Skip containment for the artifacts root only: that root's rows fail, raw and non-raw. Ignore `hubBuildDirty`: the dirty row fails. Skip the boot ID comparison: the reused-port test fails. Apply defaults after decoding: explicit-false fails. Map `apply_patch` to shell-path: its row fails. Drop `ExpectedEntryID` in either relay: its row fails.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestValidateDeployBinaryAcceptsAGenuineEvenerArtifact`; `HubIntegrationRun` in `gatesurface.go`, if any of those are renamed.
- **Docs:** files that name these tests: `docs/web-ui/parity/parity-m8-periphery.md`, `test/scenarios/evener-doctor-forensics.md`, `test/scenarios/read-image-tool-result-inline.md`, `test/scenarios/shell-generated-image-path-inline.md`, `test/scenarios/unsafe-image-path-ignored.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-33a | `hub-root-rest-1` 4, 15, 11 | -405 | `cmd/evener-hub/`: doc_serve_test, doc_scratch_serve_test, endpoint_test, attach_bridge_test, rpc_test_helpers_test, endpoint_overlap_test, attach_discovery_test |
| HB-33b | `hub-root-rest-1` 5, 12 | -444 | `cmd/evener-hub/`: deploy_flags_test, config_test, api_log_spawn_test |
| HB-33c | `hub-root-rest-1` 17; `hub-root-rest-2` 11, 12 | -419 | `cmd/evener-hub/`: output_images_test, archive_project_use_test, main_test, main_hublock_test, attention_roster_question_test, attention_roster_waiting_test, attention_roster_clear_identity_test, attention_subscriptions_test (+3 more) |
| HB-33d | `hub-root-rest-3` 16, 21 | -257 | `cmd/evener-hub/`: web_test, web_api_tree_divergence_test, web_promote_test, web_cancel_test, session_image_route_test, tutorial_receipt_test, webnext_test, web_settings_test (+1 more) |

#### HB-34. Session observation and remote-row fixtures

Lane 8. Net -480 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Manager-watch stack is rebuilt in each observation test; Remote-hub RPC tests repeat setup and ignore helpers in the same file; Seven small remote_* files hold one row-projection table.
- **Proof:** Drop `OlderCursor` from the subscribed read; skip the `TargetSessionToolsSupported` check; drop `CurrentModel`, `LastTurnEndedAt` or `Subagents` in `localDaemonEntriesFromRoster`. Root-side assertions land in `remote_tasks_test.go:25` before the per-field files go.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-34a | `hub-root-rest-3` 13, 14 | -390 | `cmd/evener-hub/`: remote_hub_source_rpc_test, session_observation_test, session_tools_test, session_reads_test, session_observation_rotation_gap_test, session_observation_rotation_test, session_observation_resync_test, session_observation_remote_admission_test |
| HB-34b | `hub-root-rest-3` 15 | -90 | `cmd/evener-hub/`: remote_tasks_test, remote_model_test, remote_turn_ended_test, remote_subagent_tally_test, remote_last_message_test, remote_failure_test, remote_question_test |

#### HB-35. Navigation tests

Lane 8. Net -465 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Near-clone navigation service scenarios; Navigation schema graph rules are listed in two tables; Clone-ownership tests are split one field at a time across seven files.
- **Proof:** Remove each graph rule from `validateNavigationResourceSnapshot`: the matching `KeepsOnlyAdditiveGraphRules` row fails. Skip the invalidated-during-build check: `navigation_service_test.go:193` fails. Drop each field copy from the clone functions: the merged test names it. Remove the context checks in `navigationMergeProjectContext`: the short replacement fails before `:1083` goes.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-35a | `hub-root-rest-2` 6, 7, 8, 17 | -395 | `cmd/evener-hub/`: navigation_service_test, navigation_schema_test, navigation_projection_test, navigation_seen_test, navigation_pacing_test, navigation_refresh_test, app_navigation_test, navigation_failure_test (+4 more) |
| HB-35b | `hub-root-rest-2` 18 | -70 | `cmd/evener-hub/`: navigation_projection_test, navigation_projection_bounds_test |

#### HB-40. Copy used as an oracle

Lane 8. Net -130 over 2 PRs. Risk: medium. Gate: none. Depends on: rides with HB-17 to HB-39.

- **Steps:** Recipe F. Largest pieces: Product and fixture copy used as a test oracle; Human-readable text used as a test oracle; Tests match message text, against the repo's own rule.
- **Proof:** Ride with the family PR that already edits the file; one leftover PR per module directory. Swap two refusals' return sites: the `errors.Is` or code check fails. Checks on supplied values (paths, keys, IDs, secrets that must be absent) stay.
- **Docs:** files that name these tests: `docs/research/2026-09-10-skills-implementation-study.md`, `docs/web-ui/parity/parity-m8-periphery.md`, `test/scenarios/evener-doctor-forensics.md`, `test/scenarios/web-notes-human-interrupts.md`, `test/scenarios/web-notes-url-add-remove.md`.
- **Shares test files with other lanes:** HB-39, HB-37, KT-04, HB-36, KT-09, KT-08, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-40a | `hub-app-host-a` 17; `hub-app-host-b` 8; `hub-app-rest` 14; `hub-app-threads-relay-auth-1` 11; `hub-app-threads-relay-auth-2` 22; `hub-root-rest-1` 13; `hub-app-rpc` 19; `hub-root-rest-2` 14; `hub-internal-hubcore-appsource-1` 21 | -110 | `cmd/evener-hub/`: app_instances_test, app_host_deploy_test, app_update_test, app_jobs_test, app_fork_capabilities_test, app_rpc_resume_test, main_test, app_threadstart_source_test (+33 more) |
| HB-40b | `hub-internal-hubcore-appsource-2` 13; `hub-internal-rest` 13 | -20 | `cmd/evener-hub/internal/hubcore/`: pin_section_source_test, registry_test, keybindings_store_test, transcript_display_store_test; `cmd/evener-hub/internal/sshconn/`: deploy_help_test; `cmd/evener-hub/internal/hostlock/`: hostlock_test; `cmd/evener-hub/internal/hubedge/`: auth_token_test; `cmd/evener-hub/internal/hostops/`: retention_test (+3 more) |

#### HB-41. Real-time waits

Lane 8. Net -712 over 4 PRs. Risk: medium. Gate: none. Depends on: KT-01.

- **Steps:** Recipe F. Largest pieces: Host-admin fan-out tests race the wall clock; Local timers and polls in place of testwait; Sleeps and short polls stand in for synchronization.
- **Proof:** Remove the lock at `app_host_running.go:107`; replace `flights.Do` with a direct call; remove the `remaining <= 0` break in `liveThreadRead`; read the scheme before the lock; remove `reloadMu`; set `busy_timeout` to 0; set the retry delay to zero. Each must fail on every run, not sometimes.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-10-skills-implementation-study.md`, `test/scenarios/model-picker-dated-snapshot-sorts-last.md`, `test/scenarios/model-picker-uncatalogued-model-still-renders.md`.
- **Shares test files with other lanes:** KT-04, HB-37, HB-36, KT-03, XL-01, KT-09, KT-08, KT-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-41a | `hub-app-host-b` 5, 15; `hub-app-rest` 5, 4, 15; `hub-app-threads-relay-auth-2` 17; `hub-root-rest-1` 1; `hub-app-threads-relay-auth-1` 14, 23 | -267 | `cmd/evener-hub/`: app_instances_test, app_host_credentials_test, app_auth_test, e2e_voice_stop_recovery_test, app_retained_subscription_test, app_relay_test, app_notices_test, app_threadread_live_retry_test (+22 more) |
| HB-41b (3 PRs, split by file) | `hub-app-threads-relay-auth-2` 16, 3; `hub-app-host-a` 2, 21; `hub-internal-hubcore-appsource-1` 13; `hub-internal-hubcore-appsource-2` 14; `hub-root-rest-2` 15; `hub-root-rest-3` 22 | -445 | `cmd/evener-hub/`: app_host_admin_test, app_restart_test, navigation_pacing_test, app_threadread_repair_test, app_threadread_cold_replacement_test, app_host_manage_test; `cmd/evener-hub/internal/appsource/`: remote_hub_subscription_test, remote_hub_admin_test (+19 more) |

#### XL-05. Hub end-to-end twins

Lane 8. Net -177 over 1 PR. Risk: medium. Gate: none. Depends on: HB-32.

- **Steps:** Recipe F. Delete the slower twin of each pair. Largest pieces: Full-stack hub e2e re-proves that an invalid watch selector creates no worker; Direct zero-timeout process e2e repeats the Hub zero-timeout e2e; Hub plugin refusal singles are dominated by wire-code tests.
- **Proof:** Create a worker on an invalid watch selector: `session_tools_hub_creation_test.go` fails. Treat zero timeout as default: the hub zero-timeout test fails.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDaemonRetirementProcessAdmittedWorkResetsInterval`, `TestDaemonRetirementProcessDirectPositiveExits`, `TestDaemonRetirementProcessDirectZeroStaysResident`, `TestDaemonRetirementProcessHelperExitsWithItsFixture`, `TestDaemonRetirementProcessHubZeroStaysResident`, `TestDaemonRetirementProcessReadsDoNotResetInterval` (+1 more); `HubIntegrationRun` in `gatesurface.go`, if any of those are renamed.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** GO-C4, GO-F5, GO-F7, GO-F8, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-05 | `x-cross-layer-duplication` 11, 12, 15 | -177 | `cmd/evener-hub/`: app_plugins_test, daemon_retirement_e2e_test, e2e_manager_session_test; `agent/`: session_tools_hub_creation_test; `cmd/evener/`: serve_retirement_test, plugincmd_test; `internal/launchconfig/`: args.go |

### Wave 1, lane 9: Hub internal packages

#### HB-36. hubcore tables and fixtures

Lane 9. Net -1,475 over 4 PRs. Risk: medium. Gate: none. Depends on: HB-07, HB-09.

- **Steps:** Recipe F. Largest pieces: Past-index fixture is retyped dozens of times beside six file-local kits; Roster fingerprint is pinned one field per test; replace with an exhaustive pair; Four copies of a wrapping database/sql driver with process-global state.
- **Proof:** Four PRs. Fingerprint: narrow a shown path, make `writeHashValue` skip maps, move `LastMessage` to not-shown; the exhaustive pair must catch each before any per-field test goes. Drop `AskPending` in `fieldsFor`; emit a Live row for a subagent; sort projects by last activity. SQL driver: the pin store gives up after one attempt. Writer: ignore the close error in `hostops/store_file.go`.
- **Docs:** files that name these tests: `docs/research/2026-09-10-skills-implementation-study.md`, `test/scenarios/status-vocabulary-roundtrip.md`.
- **Shares test files with other lanes:** HB-41, HB-40, XL-07, GO-G9, KT-08.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-36a | `hub-internal-hubcore-appsource-2` 3, 7, 6 | -445 | `cmd/evener-hub/internal/hubcore/`: past_test, tree_test, past_lookup_test, past_search_mirror_test, past_search_publish_test, past_rebuild_cache_test, past_admission_authority_test; `hubapi/`: attention_test (+2 more) |
| HB-36b | `hub-internal-hubcore-appsource-2` 4, 10, 8, 12 | -440 | `cmd/evener-hub/internal/hubcore/`: roster_test, registry_test, tree_test, tree_live_agreement_test, past_shown_fields_test, last_message_test, model_test, pending_question_test (+9 more) |
| HB-36c | `hub-internal-hubcore-appsource-2` 9, 11; `hub-internal-hubcore-appsource-1` 15 | -430 | `cmd/evener-hub/internal/hubcore/`: tree_test, tree_live_subagents_test, production_subagent_sidebar_regression_test, store_fault_helpers_test, deletion_store_write_test, tree_rollup_golden_test, store_handle_count_test, hub_identity_test (+3 more) |
| HB-36d | `hub-internal-hubcore-appsource-1` 16, 17 | -160 | `cmd/evener-hub/internal/hubcore/`: attention_test, external_edges_test, decision_store_failures_test |

#### HB-37. appsource tables and harness

Lane 9. Net -1,105 over 3 PRs. Risk: medium. Gate: none. Depends on: HB-12.

- **Steps:** Recipe F. Largest pieces: Eleven hand-built scripted remote-hub servers need one harness; The relay read-reply-commit sequence is written out 34 times; Four session-tools binding tests copy one scripted daemon.
- **Proof:** Three PRs. Return an empty filter from `remapRemoteSourceIDs`; map `ErrSSHStart` through unchanged; remove `io.ErrClosedPipe` from the loss classifier; match any unknown field instead of exactly `before`. Harness conversions rerun each test's own mutation, subscription replacement first.
- **Shares test files with other lanes:** HB-41, HB-40, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-37a | `hub-internal-hubcore-appsource-1` 6, 7, 12 | -425 | `cmd/evener-hub/internal/appsource/`: remote_hub_subscription_test, remote_hub_source_paging_test, remote_hub_admin_test, remote_hub_mutations_test, remote_hub_source_test, remote_hub_subscription_aliased_relay_test, transport_seams_test, wireerror_helpers_test (+2 more) |
| HB-37b | `hub-internal-hubcore-appsource-1` 8, 9, 19 | -420 | `cmd/evener-hub/internal/appsource/`: relay_session_test, session_tools_binding_negotiation_test, relay_session_outline_test, flag_day_item_only_test, paging_corrections_test, local_daemon_item_error_paths_test, bounded_complete_corrections_test |
| HB-37c | `hub-internal-hubcore-appsource-1` 10, 11 | -261 | `cmd/evener-hub/internal/appsource/`: remote_hub_source_test, remote_hub_mutations_test, remote_hub_admin_test, remote_hub_refs_test |

#### HB-38. hostops fixtures and tables

Lane 9. Net -335 over 1 PR. Risk: medium. Gate: none. Depends on: HB-04.

- **Steps:** Recipe F. Largest pieces: Quarantine crash tests repeat setup across many files; Host operation refusals are written longhand and some twice.
- **Proof:** Skip the re-run rename; drop the `priorImports` identity compare (keep the `custody_arms_test.go:300` alias row); consume the token before each refusal; drop each validation case in `Create`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-38 | `hub-internal-rest` 14, 15 | -335 | `cmd/evener-hub/internal/hostops/`: ops_test, quarantine_test, ops_guard_arms_test, store_test, custody_arms_test, quarantine_evidence_epoch_test |

#### HB-39. sshconn duplicates and deploy kit

Lane 9. Net -1,635 over 4 PRs. Risk: medium. Gate: none. Depends on: HB-05.

- **Steps:** Recipe F. Largest pieces: The push-deploy host is re-faked for almost every deploy test; Supervisor and event scaffolding is hand-rolled beside an existing kit; manager_test.go repeats whole tests.
- **Proof:** Four PRs. Skip deploy on protocol mismatch; drop the old-channel close; add `ErrSSHAuth` to `isTerminal`; drop generation and incarnation together from `SameRegistration` (either alone stays green); truncate the pushed stream; remove the post-deploy identity check; skip `setResolvedTarget`; return nil from each build refusal. The `remoteinstall` short-stream sh test lands before the sshconn copies go.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** HB-40, HB-16, GO-G11, KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-39a | `hub-internal-rest` 5, 6 | -405 | `cmd/evener-hub/internal/sshconn/`: manager_test, operations_recovery_test |
| HB-39b | `hub-internal-rest` 7, 10 | -410 | `cmd/evener-hub/internal/sshconn/`: remove_host_test, deploy_test, deploy_resolved_target_test, update_host_test, deploy_help_test, gate_test, deploy_own_executable_test, deploy_byte_count_test (+1 more) |
| HB-39c | `hub-internal-rest` 8, 11 | -429 | `cmd/evener-hub/internal/sshconn/`: manager_test, deploy_test, startup_reconnect_test, deploy_refusal_evidence_test, deploy_own_executable_test, attach_under_gate_test, ensure_publish_evidence_test, deploy_help_test (+2 more) |
| HB-39d | `hub-internal-rest` 9, 12 | -391 | `cmd/evener-hub/internal/sshconn/`: deploy_test, deploy_own_executable_test, gate_test, installer_defaults_test, operations_recovery_test, deploy_byte_count_test, installer_embedded_test; `internal/remoteinstall/`: remoteinstall_test |

### Wave 1, lane 10: AppWire and server

#### GO-D1. Catalog and struct pins

Lane 10. Net -1,110 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: About 20 per-method tests restate the method catalog; types_test.go mostly re-tests encoding/json on plain structs; Mutation-param validation is proven in several places.
- **Proof:** Scope `evener/search` to both; unlist one notification; rename one tag and drop one `omitempty` per folded type. Move notification pairs into `TestNotificationCatalogWellFormed` before deleting pins.
- **Docs:** files that name these tests: `docs/product/session-activity.md`, `test/scenarios/web-notes-url-add-remove.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D1a | `server-appwire-internalapp-1` 3 | -500 | `appwire/`: protocol_test, daemon_test, git_head_test, mobile_pairing_test, rename_test, search_test, spawn_slashcatalog_test, pinning_test (+7 more) |
| GO-D1b | `server-appwire-internalapp-1` 6 | -500 | `appwire/`: types_test, pinning_test, daemon_test |
| GO-D1c | `server-appwire-internalapp-1` 9 | -110 | `appwire/`: protocol_test, protocol_gaps_test, mutation_params_test; `internal/appserver/`: server_test |

#### GO-D2. Client table, seeds, refusals

Lane 10. Net -820 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Client round-trip and initialize tests bypass the existing table; Six coverage- or gaps-named files hold real behavior tests and some duplicates; Host refusal and operation-record wire shapes are asserted twice.
- **Proof:** Point `Client.Upgrade` at another method; drop the operation id from a busy refusal; remove the read limit. The value column lands before the single-refusal tests go.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzCodexItemDecode`, `FuzzMethodParams`, `FuzzWireTypes`, `FuzzProject`.
- **Docs:** files that name these tests: `docs/design/fuzzing-toolkit-design.md`, `docs/design/plans/02-codex-compat-and-config-targets.md`, `docs/design/plans/04-corpus-harvesting.md`, `docs/design/plans/05-unified-schema-registry.md`, `docs/web-ui/sidebar-watches/implementation-plan.md`.
- **Shares test files with other lanes:** GO-G9.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D2a | `server-appwire-internalapp-1` 4, 7, 19 | -425 | `appwire/`: client_test, protocol_test, search_test, cov_rhub_appwire_test, params_fuzz_test, item_fuzz_test, wiretypes_fuzz_test; `internal/appprojector/`: project_fuzz_test (+3 more) |
| GO-D2b | `server-appwire-internalapp-1` 8, 13, 15, 21 | -395 | `appwire/`: cov_rhub_appwire_test, stream_transport_test, host_deploy_test, client_gaps2_test, protocol_gaps_test, jsonrpc_coverage_test; `internal/appprojector/`: appwire_projection_coverage_test, appwire_projection_gaps2_test (+6 more) |

#### GO-D3. Capture, admission, dispatch

Lane 10. Net -562 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Admission tests re-inline backpressureFixture and clone its refusal checker and gate; server_test.go clones its capture/handoff harness and mixes many topics in 1,933 lines; Concurrent dispatch is proven once per method over real WebSockets.
- **Proof:** Abort before restoring the subscription; run concurrent methods inline; answer a notification at capacity; clear `recoveryRunning` after the send.
- **Shares test files with other lanes:** KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D3a | `server-appwire-internalapp-1` 5, 22, 14, 11, 10; `server-appwire-internalapp-2` 5 | -424 | `internal/appserver/`: server_test, admission_uniform_test, websocket_backpressure_test, websocket_worker_queue_test, websocket_dispatch_test; `appwire/`: stream_transport_test, client_keepalive_test; `appwire/appwiretest/`: scripted_transport_test (+5 more) |
| GO-D3b | `server-appwire-internalapp-1` 12, 23 | -138 | `internal/appserver/`: websocket_dispatch_test, session_tools_bind_lock_test, dispatch_test, session_tools_bind_exclusive_test |

#### GO-D4. Websocket kit and waits

Lane 10. Net -150 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Websocket tests rebuild the connection kit; Short real-time waits that miss regressions or can flake under load.
- **Proof:** Treat a normal close as an error; let slow reads occupy the serial worker.
- **Docs:** files that name these tests: `docs/web-ui/history/examples/_mockup-brief.md`.
- **Shares test files with other lanes:** KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D4 | `server-appwire-internalapp-2` 4, 21 | -150 | `internal/appserver/`: websocket_trace_test, websocket_test, websocket_worker_queue_test, websocket_send_test, websocket_worker_cap_test, websocket_worker_test; `server/`: appwire_cancel_test; `internal/transcriptindex/`: cache_test (+2 more) |

#### GO-D5. Projector

Lane 10. Net -240 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Projector tests repeat one construct/project/type-assert body, some fully contained in others; Comments narrate review rounds and tickets.
- **Proof:** Emit a second notification on job start; drop Intent on finish.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D5 | `server-appwire-internalapp-1` 16, 17 | -240 | `internal/appprojector/`: appwire_projection_test, appwire_projection_coverage_test, appwire_projection_notes_test; `appwire/`: client_presend_test, types_test; `internal/appserver/`: force_stop_enqueue_barrier_test, server_test; `appwire/appwiretest/`: scripted_transport_test |

#### GO-D6. Test-only projection and weak checks

Lane 10. Net -765 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: About 350 lines test itemTurnsFromEntries, which exists only in a test file; Small clone groups in user-facing text, projector turn id and textless echo; file_identity_test.go covers Windows shapes evener does not ship.
- **Proof:** Drop file-form stamping; split a legacy turn; pass the physical entry id to the projector; skip output promotion.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzProjectTurn`.
- **Docs:** files that name these tests: `docs/developing-evener/memory-efficiency.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D6a | `server-appwire-internalapp-2` 2, 26 | -382 | `internal/apptranscript/`: communicate_decode_test, apptranscript_test, turnsfromentries_work_avoided_test, turnsfromentries_parity_test, projectturn_fuzz_test, turnsfromfile_singlepass_test; `docs/developing-evener/`: memory-efficiency.md |
| GO-D6b | `server-appwire-internalapp-2` 17, 22, 23 | -382 | `internal/apptranscript/`: file_identity_test, user_facing_text_test, issue2432_projector_turnid_test, textless_echo_state_test, turnsfromfile_singlepass_test, scan_limits_test, turn_cache_test, apptranscript_test (+5 more) |

#### GO-D7. Projection tables

Lane 10. Net -1,035 over 3 PRs. Risk: medium. Gate: none. Depends on: GO-D6.

- **Steps:** Recipe F. Largest pieces: Tool-result and communicate projection tests are copied case by case; Three derived scans each retest the shared cache and copy the transcript writer; Outline clusters should be tables.
- **Proof:** Map a rejected call to completed; drop the ordinal from the scan key; drop the multi-select flag. Growth-value checks land before the per-scan cache tests go.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzEnvvarsSurface`.
- **Docs:** files that name these tests: `test/scenarios/shell-generated-image-path-inline.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D7a | `server-appwire-internalapp-2` 10, 14 | -450 | `internal/apptranscript/`: quiet_yield_test, failed_tool_calls_test, derived_totals_test, usage_total_test, turnsfromfile_singlepass_test, fixtures_test |
| GO-D7b | `server-appwire-internalapp-2` 13 | -385 | `internal/apptranscript/`: apptranscript_test; `envvars/`: envvars_fuzz_test |
| GO-D7c | `server-appwire-internalapp-2` 15 | -200 | `internal/apptranscript/`: outline_test |

#### GO-D8. Index parity

Lane 10. Net -404 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Near-identical index tests that should be one table or one test; Two ChangedSince sweeps at every cut of the full corpus, one subsumed; Fourteen copies of relabel the projection, reopen, expect one rebuild.
- **Proof:** Return a turn with its items filled; skip the projection check at `index.go:792`; flush from the last write. Every persisted-format row stays.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D8 | `server-appwire-internalapp-2` 6, 7, 8, 19, 25 | -404 | `internal/transcriptindex/`: append_test, written_source_test, outline_v9_test, sharing_test, indexreference_test, records_flush_test, window_test, projection_dirs_test (+13 more) |

#### GO-D9. Index fixtures

Lane 10. Net -870 over 3 PRs. Risk: medium. Gate: none. Depends on: GO-D8.

- **Steps:** Recipe F. Largest pieces: Index quiet-yield tests rebuild by hand what the fixture kit provides; refusing_test.go repeats three setups and holds cache tests, one of them a duplicate; Fourteen full-read tests repeat one find-turn-and-compare shape.
- **Proof:** Skip the demotion on extension only; remove the pending-entry wait in `Acquire`; treat a fold copy's call as the tail's own.
- **Docs:** files that name these tests: `docs/web-ui/history/examples/_mockup-brief.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D9a | `server-appwire-internalapp-2` 9, 20 | -410 | `internal/transcriptindex/`: kill_test, quiet_yield_test, catchup_leak_test, fixture_test, refusing_test, derived_totals_memo_test, window_test, append_test (+3 more) |
| GO-D9b | `server-appwire-internalapp-2` 11, 12 | -320 | `internal/transcriptindex/`: new_format_test, refusing_test, cache_test |
| GO-D9c | `server-appwire-internalapp-2` 18 | -140 | `internal/transcriptindex/`: snapshot_test |

#### GO-D10. History, wakes, waits

Lane 10. Net -580 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: history_boundary_test.go repeats scenarios the history-level tests already pin; thread_publication_separate_handle_test.go is a 173-line clone of thread_publication_provenance_test.go; Mutation response-loss one-offs belong in the replay table.
- **Proof:** Trust the index length instead of the published cut; append past the queue bound; submit twice per arm; skip the replay lookup.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** KT-04, KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D10a | `server-appwire-internalapp-3` 4, 5, 9, 8, 10 | -450 | `server/`: history_boundary_test, thread_history_test, appwire_server_test, appwire_clear_test, pending_user_input_wake_test, server_test, appwire_reasoning_replay_test, notification_wake_test (+13 more) |
| GO-D10b | `server-appwire-internalapp-3` 16 | -130 | `server/`: appwire_mutation_recovery_test |

#### GO-D11. Server helpers

Lane 10. Net -840 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: In-process connect, initialize, send and type-assert is written out 61 times beside six private helpers; Retry-safe handler fixtures and wire-error decoding are rebuilt per file; Fake providers and session setup are rewritten instead of using the package's scripted session.
- **Proof:** Skip the instance-id check in one handler; return an empty list on a source error; return InvalidParams for an unwired goal callback. Requests keep going through `HandleMessage`.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** KT-01, KT-07, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D11a | `server-appwire-internalapp-3` 6, 7, 19, 21 | -410 | `server/`: appwire_server_test, server_test, appwire_notes_test, thread_envelope_test, reasoning_effort_test, model_set_test, root_frontier_integration_test, appwire_mutation_recovery_test (+4 more) |
| GO-D11b | `server-appwire-internalapp-3` 12, 20, 13, 18 | -430 | `server/`: thread_envelope_test, bridge_test, appwire_retry_safe_handlers_test, appwire_rejoin_test, thread_envelope_notes_l3_test, appwire_clear_test, appwire_notes_gate_test, appwire_server_test (+10 more) |

#### GO-D12. Server tables and split

Lane 10. Net -364 over 1 PR. Risk: medium. Gate: none. Depends on: GO-D11.

- **Steps:** Recipe F. Largest pieces: Daemon ask-pending, cancel and ACP tests repeat one setup per case; Turn-settlement tests repeat a scenario and sit in a file named for reasoning replay; Failure-count tests: three files with three redundant unwired/unmeasured pairs.
- **Proof:** Publish an unmeasured non-zero count; map awaiting to idle. Keep the parity differ's self-tests. The split is a separate move-only PR.
- **Docs:** files that name these tests: `docs/web-ui/history/examples/_mockup-brief.md`, `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** KT-07, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-D12 | `server-appwire-internalapp-2` 16, 24; `server-appwire-internalapp-3` 14, 15, 17, 22, 23 | -364 | `server/`: appwire_askpending_status_test, appwire_cancel_test, appwire_acp_capabilities_test, appwire_reasoning_replay_test, transcript_parity_test, appwire_server_test; `internal/appserver/`: websocket_worker_cap_test, websocket_worker_test (+26 more) |

#### XL-03. Pending-ask status and page cap

Lane 10. Net -130 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Keep the recorded-frame test and delete the weaker tests under it. Largest pieces: Pending-ask status is proven by weaker tests beneath a recorded-frame test; Pending-ask page cap measured in server and hub, and the hub test compiles the server test binary.
- **Proof:** Always report no pending ask: the recorded-frame test fails. Raise the page cap: one test fails.
- **Docs:** files that name these tests: `docs/product/session-questions.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-03 | `x-cross-layer-duplication` 9, 10 | -130 | `server/`: appwire_askpending_status_test, appwire_runtime_test, awaiting_status_test, thread_envelope_question_test, pending_ask_page_measurement_test; `cmd/evener-hub/`: pending_ask_page_measurement_test |

### Wave 1, lane 11: llm

#### GO-C3. `registrytest`

Lane 11. Net -120 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Largest pieces: The offline registry load is written out in 27 llm test files; Hermetic registry loading is spelled out per test across llm.
- **Proof:** Setup only.
- **Docs:** files that name these tests: `docs/product/acp-harnesses.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-C3 | `llm-1` 11; `llm-2` 19 | -120 | `llm/providers/google/`: protocol_transport_test; `llm/`: generate_parameterless_budget_test, client_applylive_test, client_registry_test, generate_google_preflight_test, client_prepared_token_budget_test, alternatives_test, generate_tool_stamp_test (+1 more) |

#### GO-E1. Generate tests

Lane 11. Net -400 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: generate_test.go repeats its tool-call scaffolding in most tests; Real-clock waits in generate and stream tests.
- **Proof:** Ignore the per-step timeout, then the total.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E1 | `llm-1` 6, 12 | -400 | `llm/`: generate_test, chan_stream_test |

#### GO-E2. Classification, stamping, redirects, doubles

Lane 11. Net -710 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: classify tests are one table written as 18 functions; HTTP status to error kind is tabled in several places; About 27 provider adapter doubles across the llm tests.
- **Proof:** Make 404 retryable; map 413 elsewhere; drop the 60s cyber-policy default; skip stamping on stream errors.
- **Docs:** files that name these tests: `docs/product/acp-harnesses.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E2a | `llm-1` 10, 15, 13 | -430 | `llm/`: classify_test, client_test, classify_stream_test, client_prepared_token_budget_test, client_registry_test, generate_google_preflight_test |
| GO-E2b | `llm-1` 14, 16 | -280 | `llm/`: provider_wire_redirect_test, errors_test, provider_wire_wrapper_test, errorkind_test, declaredkind_test, provider_wire_testkit_test |

#### GO-E3. Pricing, token counts, live helpers

Lane 11. Net -675 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: copilot_live_test.go mostly tests its own helpers; Image-token family tests want one table; Parameterless-tool pricing is pinned more than once at the same level.
- **Proof:** Price the open schema on a strict route; consult protocol before surface; bill dropped thinking.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E3a | `llm-1` 17, 18, 25 | -445 | `llm/`: copilot_live_test, integration_smoke_test, client_emitted_price_test, client_prepared_token_budget_test, token_count.go, generate_parameterless_budget_test |
| GO-E3b | `llm-3` 15, 16 | -230 | `llm/`: token_count_test, shape_media_test |

#### GO-E4. apilog and attempts

Lane 11. Net -545 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: apilog *_coverage_test.go files repeat existing tables and mislabel branches; api_attempt_test.go near-clones and an unused builder; Forbidden file labels and 20-to-40-line micro-files.
- **Proof:** Drop the negative cache-write check; skip decoding of custom names; clear the sticky write error.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E4a | `llm-1` 4, 23, 21 | -430 | `llm/apilog/`: codec_coverage_test, codec_test, record_coverage_test, record_test, header_coverage_test; `llm/`: adapter_timeout_review_test, adapter_timeout_ownership_test; `llm/providers/anthropic/`: response_coverage_test (+5 more) |
| GO-E4b | `llm-1` 19, 24 | -115 | `llm/`: api_attempt_test, apilog_test, apilog_append_test |

#### GO-E5. Retry and streams

Lane 11. Net -735 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B1.

- **Steps:** Recipe F. Largest pieces: The rule that published content blocks a retry is tested in four places; Small single-function clones in the llm root package; Retry and RetryStream rate-limit suites are mirrored by hand.
- **Proof:** Remove the wall budget from each retry loop in turn; ignore `ContentBearing`; swap the reset headers.
- **Docs:** files that name these tests: `docs/formal/llm/README.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E5a | `llm-3` 17, 18 | -410 | `llm/`: retry_ratelimit_budget_test, stream_generate_test, retry_deadline_test, retry_after_floor_test, retry_util.go, stream_retry.go, stream_generate_formal_test, stream_generate_passthrough_commit_test |
| GO-E5b | `llm-3` 19, 21 | -325 | `llm/`: stream_generate_test, sse_test, ratelimit_test, responses_continuation_test, retry_util_test, reasoning_effort_test, types_test |

#### GO-E6. Strict-schema tables and split

Lane 11. Net -370 over 1 PR. Risk: medium. Gate: none. Depends on: GO-A2.

- **Steps:** Recipe F. Largest pieces: Ten derived-type tests rebuild the same envelope to ask one question; Two tests walk every schema position; one is a subset of the other; strict_expressible_test.go mixes four topics in 3,779 lines.
- **Proof:** Remove `patternProperties` from the walk; remove the encoder and typed-slice arms.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E6 | `llm-2` 3, 4, 5 | -370 | `llm/providers/internal/openaichat/`: strict_expressible_test |

#### GO-E7. Google and stream attempts

Lane 11. Net -348 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Google transport tests copy the legacy-signature request and whole StreamGenerate scenarios; The same two stream attempt tests are cloned in all four adapters; Google request-refusal tables accept any error.
- **Proof:** Make the pending-interaction error retryable; break stream setup in one adapter, and only that adapter's test may fail.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E7 | `llm-2` 8, 17, 9, 20 | -348 | `llm/providers/google/`: protocol_transport_test, transportedges_test, stream_attempts_test; `llm/providers/chatcompletions/`: rawargs_test, stream_attempts_test, request_test; `llm/providers/responses/`: stream_attempts_test; `llm/providers/anthropic/`: stream_attempts_test (+6 more) |

#### GO-C2. llm sinks, log readers, transports

Lane 11. Net -405 over 1 PR. Risk: low. Gate: none. Depends on: GO-E7.

- **Steps:** Recipe K. Largest pieces: http_attempts_test.go repeats redirect, durable-log and client-error scaffolding and a private capture sink; API-log file readers copied about ten times; Attempt-sink doubles bypass transporttest.CaptureSink.
- **Proof:** Drop each merge of redirect or cookie material; its row must fail. For llm-2-7, remove the redundant `FinishedAt` default at `api_attempt.go:158` in the same PR. After E7's stream runners.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-C2 | `llm-1` 8, 9; `llm-2` 6, 10, 16, 7 | -405 | `llm/providers/internal/transport/`: http_attempts_test, api_attempt_test, api_attempt_coverage_test; `llm/`: apilog_append_test; `llm/providers/google/`: protocol_transport_test, interactions_settlement_test; `llm/providers/anthropic/`: protocol_transport_test; `llm/providers/chatcompletions/`: stream_attempts_test (+16 more) |

#### GO-E8. Raw arguments and Anthropic errors

Lane 11. Net -420 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Raw tool-argument tests duplicate fixtures within and across adapters; Anthropic error, refusal and raw-argument tests repeat setups.
- **Proof:** Decode arguments through a Go string on one path; map `overloaded_error` to a permanent status.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E8 | `llm-1` 20; `llm-2` 11 | -420 | `llm/providers/chatcompletions/`: rawargs_test; `llm/providers/responses/`: rawargs_test; `llm/providers/anthropic/`: rawargs_test, inband_error_test, response_coverage_test, claude5_test |

#### GO-E9. Chat and responses

Lane 11. Net -555 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: request_port_test.go replays cases the package already covers and is named for a finished port; Chat model-listing tests re-prove the shared gateway and limit readers through a server; Strict-schema projection tests repeat build and validate boilerplate.
- **Proof:** Drop each call to the shared readers; mutate each cap; ignore `arguments.done`; rewrite on refusal.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E9a | `llm-2` 12, 13, 14; `llm-3` 20 | -410 | `llm/providers/chatcompletions/`: models_test, request_port_test, messages_test, strict_optional_test; `llm/providers/responses/`: strict_optional_test, models_test; `llm/providers/internal/requestutil/`: gateway_test, model_list_test (+2 more) |
| GO-E9b | `llm-2` 15, 18 | -145 | `llm/providers/responses/`: recompute_test; `llm/providers/chatcompletions/`: image_recovery_test, image_recovery_boundaries_test, image_repair_limits_test |

#### GO-E10. Registry credentials

Lane 11. Net -630 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: instances_test.go repeats its gw config, listing loop and command stub; Credential expansion is tested many times over beside a table that could hold it; AuthFingerprint cases are spread over four files with a private builder each.
- **Proof:** Keep a header whose variable is empty; drop one fingerprint input at a time; ignore `credential_headers`.
- **Docs:** files that name these tests: `docs/internals/llm-provider-config-and-launch.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E10a | `llm-3` 4, 5 | -390 | `llm/registry/`: instances_test |
| GO-E10b | `llm-3` 6, 7, 8 | -240 | `llm/registry/`: instances_test, launch_credential_command_test, auth_fingerprint_store_test, credential_header_expansion_test, disabled_test |

#### GO-E11. Registry gates and tables

Lane 11. Net -308 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Vertex location tests and the alias-shape function want tables; Single-shape disabled tests duplicate the pinned verdict table; Web-search gate case struct and assertion loop pasted five times.
- **Proof:** Consult an alias row's disabled flag; strip to nil instead of false; report a derived host for any matching URL. Four new pinned rows first.
- **Docs:** files that name these tests: `docs/internals/llm-provider-config-and-launch.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E11 | `llm-3` 3, 11, 12, 9, 10, 13 | -308 | `llm/registry/`: resolve_test, disabled_test, disabled_replay_test, instance_resolve_test, schema_test, instances_test, load_test; `llm/`: types_test |

#### GO-E13. Token-count replacement tables

Lane 11. Net -150 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. From `GAPS.md` 2.4. One rule is tested over four protocols in two files. Make two four-protocol tables: the option replaces the catalog (`token_count_replacement_test.go:130`, native `:93`), and the transport constant beats the option (`:217`, native `:166`). Share one catalog builder. **First tighten** the check at `:49`, which passes for any price but 9,999: compare with the size of the emitted list. Keep the Stream, `CountInputTokens` and catalog checks that only the OpenAI pair has.
- **Proof:** Make one protocol price the discarded catalog; only its row fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E13 | none; `GAPS.md` 2.4 | -150 | `llm/`: token_count_replacement_test, token_count_replacement_native_test |

### Wave 1, lane 12: evener CLI and daemon

#### GO-C4. Seam swaps in `cmd/evener`

Lane 12. Net -150 over 1 PR. Risk: low. Gate: none. Depends on: GO-B4, KT-09.

- **Steps:** Recipe K. Largest pieces: Package seams are saved and restored by hand 156 times.
- **Proof:** Setup only. After B4 and x-determinism-8.
- **Registries:** `fuzz-targets.txt`, only if a target's package changes. Registered in these files: `FuzzOpenAIAuthCommandCoverage`.
- **Shares test files with other lanes:** XL-05.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-C4 | `evener-cli-1` 8 | -150 | `cmd/evener/`: run_test, plugincmd_test, memory_launch_test, openai_auth_coverage_fuzz_test |

#### GO-F1. MCP logout and status

Lane 12. Net -1,050 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: evener mcp logout target resolution is about 20 copies of one test body; MCP status tests overlap; CLI trust and env matrix repeats internal/mcpresolve tests.
- **Proof:** Fall back to the global entry when the project file fails to parse. Rows keep the token and challenge checks, since `ErrKindConfiguration` alone is too broad. Set `ApproveProject` in `resolve_test.go:425` before removing CLI rows.
- **Shares test files with other lanes:** KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F1a (2 PRs, split by file) | `evener-cli-1` 1 | -850 | `cmd/evener/`: mcp_test, mcp_logout_discovery_test, mcp_logout_signin_fields_test, mcp_common.go |
| GO-F1b | `evener-cli-1` 2, 3 | -200 | `cmd/evener/`: mcp_test, mcp_status_dir_test, mcp_cli_behavior_test, mcp_status_store_test; `internal/mcpresolve/`: resolve_test |

#### XL-01. Give the MCP OAuth status decision its own table

Lane 12. Net -110 over 1 PR. Risk: medium. Gate: none. Depends on: GO-F1, HB-25 (coordinate).

- **Steps:** Recipe F. `internal/mcpstatus` is a 145-line decision function with no test file. Table first, then trim the CLI and hub TLS copies to one wiring test each.
- **Proof:** `insufficientScopeIssuerChanged` always false: the new table fails.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** HB-25, HB-41, KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-01 | `x-cross-layer-duplication` 6 | -110 | `cmd/evener/`: mcp_test, mcp_status.go; `cmd/evener-hub/`: app_mcp_oauth_test, app_mcp_oauth.go; `internal/mcpstatus/`: status.go |

#### GO-F2. MCP kit and split

Lane 12. Net -190 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: MCP OAuth servers and login flow are rebuilt by hand; Fixed waits and a copy oracle in MCP and codemode tests; mcp_test.go is 3,593 lines and doubles as the MCP test kit.
- **Proof:** Setup and moves.
- **Shares test files with other lanes:** KT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F2 | `evener-cli-1` 4, 5, 6 | -190 | `cmd/evener/`: mcp_test, mcp_status_interrupt_test, mcp_cli_behavior_test, mcp_oauth_store_root_test, codemode_flags_test, mcp_status_store_test |

#### GO-F3. Run, resume, codemode, drain

Lane 12. Net -750 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B4.

- **Steps:** Recipe F. Largest pieces: codemode flag tests repeat worker-session setup six times; Serve and run resume tests are written as twins; run_drain helpers are scattered and partly test themselves.
- **Proof:** Drop the context-strategy assignment (passes today); remove the delegate guard from `run` only; skip `runDrainJobTree`.
- **Shares test files with other lanes:** KT-06, KT-08, KT-07, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F3a | `evener-cli-1` 9, 11, 20 | -450 | `cmd/evener/`: resume_cross_bucket_test, run_test, resume_guard_test, run_drain_undisposed_test, run_drain_test, run_drain_prompt_literal_test, fresh_session_ownership_test, run_ask_responder_test (+4 more) |
| GO-F3b | `evener-cli-1` 10 | -300 | `cmd/evener/`: codemode_flags_test, scripted_provider_test |

#### GO-F4. Delegation kit

Lane 12. Net -410 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Delegation boot sequence is expanded by hand despite bootDelegationRoot; Copied setup inside the restart and workspace identity files; Delegation cursor and follow-up checks repeat, and the wait clamp runs on wall clock.
- **Proof:** Drop persisted run recovery; accept a cursor from another run.
- **Shares test files with other lanes:** KT-09, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F4 | `evener-cli-1` 12, 13, 15, 14; `evener-cli-2` 17 | -410 | `cmd/evener/`: serve_acp_delegation_lifecycle_test, serve_acp_delegation_reconcile_restart_test, serve_acp_delegation_helpers_test, serve_acp_delegation_activity_read_test, serve_workspace_identity_test, serve_acp_mcp_helper_test, serve_acp_mcp_descriptor_test; `internal/acpprofile/`: profile.go (+2 more) |

#### GO-F5. launchcheck, auth, plugin and small CLI

Lane 12. Net -460 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: launchcheck test-only wrappers pin behavior production does not have; plugincmd_test.go repeats fakes and marketplace fixtures; Table-fold provider probe, install rejection and launch-capture tests.
- **Proof:** Make `RunLaunchCheck` swallow a load error; hide a flag from help.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzLaunchCheckProgram`, `FuzzRegistrationLifecycle`, `FuzzRegistrationSessionID`. Keep the last two.
- **Docs:** files that name these tests: `test/scenarios/evener-doctor-forensics.md`.
- **Shares test files with other lanes:** XL-05, KT-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F5a | `evener-cli-1` 16, 18, 21, 23 | -350 | `cmd/evener/`: plugincmd_test, main_test, openai_instance_default_test, cov_rp_evener_helpers_test; `cmd/evener/internal/launchcheck/`: coverage_test, launchcheck_test, launchcheck.go; `cmd/evener/internal/rvreg/`: fuzz_test (+2 more) |
| GO-F5b | `evener-cli-1` 22 | -110 | `cmd/evener/`: providers_test, install_test, memory_launch_test |

#### GO-F6. ACP MCP tests

Lane 12. Net -475 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Other MCP surface tests repeat a step of a larger test; Two schema tests are subsumed by the typed-schema test, and each boots a daemon; ACP MCP tests boot a daemon, a wire peer and a helper to check one handler rule.
- **Proof:** Remove one idle-gated tool; make the notes write a no-op; add `vision_prompt` to `memory_read`; skip the audit attempt record.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F6a | `evener-cli-2` 2, 8, 9 | -379 | `cmd/evener/`: serve_acp_mcp_memory_test, serve_acp_mcp_schemas_test, serve_acp_mcp_helper_test, serve_acp_full_parity_test, serve_acp_mcp_gates_test, serve_acp_mcp_tasks_test, serve_acp_mcp_tools_test, serve_acp_mcp_task_steering_test |
| GO-F6b | `evener-cli-2` 5 | -96 | `cmd/evener/`: serve_acp_mcp_tools_test, serve_acp_delegation_stop_shutdown_test, serve_acp_mcp_gates_test, serve_acp_mcp_helper_test |

#### GO-F7. Daemon starter and flags

Lane 12. Net -773 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B4.

- **Steps:** Recipe F. Largest pieces: Native daemon start, dial and shutdown is hand-written in 18 functions, and some drop shutdown errors; The ACP serve harness exists in several parallel copies; Flag-to-session-config tests are seven hand-built captures.
- **Proof:** Make `thread/shutdown` fail; ported tests must fail. First fix the two starters that swallow that error. Write an empty `SpawnedBy`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `test/scenarios/ask-restart-rederive.md`, `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** XL-05, KT-09, KT-03, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F7a | `evener-cli-2` 3, 14 | -425 | `cmd/evener/`: serve_model_switch_test, serve_test, serve_ask_test, serve_state_test, serve_stop_parks_queued_message_test, serve_retirement_test |
| GO-F7b | `evener-cli-2` 4, 10, 11 | -348 | `cmd/evener/`: serve_test, serve_acp_integration_test, serve_acp_mcp_descriptor_test, serve_acp_input_integration_test, serve_acp_launch_config_root_test; `server/`: server.go; `agent/`: status.go |

#### GO-F8. Retirement and waits

Lane 12. Net -135 over 1 PR. Risk: medium. Gate: none. Depends on: GO-F7.

- **Steps:** Recipe F. Largest pieces: The retirement suite waits on fixed quiet windows and boots daemons for refusals; Fixed windows and hand-written poll loops instead of testwait.
- **Proof:** Cancel before the retire response is written. **Do not shorten the 500 ms hold** until something signals that startup leases ended.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `test/scenarios/ask-restart-rederive.md`, `test/scenarios/model-switch-providers-live.md`.
- **Shares test files with other lanes:** XL-05, KT-03, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F8 | `evener-cli-2` 7, 15 | -135 | `cmd/evener/`: serve_retirement_test, serve_ask_test, serve_acp_delegation_stop_shutdown_test, serve_model_switch_test, serve_retirement_rollback_test, serve_acp_delegation_reconcile_restart_test, serve_tool_result_test, serve_state_test |

#### XL-07. Goal daemon race and small CLI twins

Lane 12. Net -135 over 1 PR. Risk: medium. Gate: none. Depends on: GO-F8.

- **Steps:** Recipe F. Replace the poller race with the daemon's own event. Then delete the exact twins. Largest pieces: Small exact twins across layers; Goal daemon e2e races an RPC poller against a five-second wait.
- **Proof:** Never publish the goal state: the test fails with its wait named.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.
- **Shares test files with other lanes:** AS-32, HB-36, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-07 | `x-cross-layer-duplication` 16, 19 | -135 | `agent/internal/hooks/`: hooks_test; `cmd/evener/`: serve_goal_test, serve_test, serve_status.go; `appwire/`: cost_test; `cmd/evener-hub/internal/hubcore/`: roster_listing_test |

### Wave 1, lane 13: Go tools, plugins, root scripts

#### GO-C1. Adopt the moved `testperm` in root packages

Lane 13. Net -20 over 1 PR. Risk: low. Gate: none. Depends on: AS-05.

- **Steps:** Recipe K. Largest pieces: The permission probe is locked inside evener-hub, so other tests skip on uid; Permission skips are hand-written where testperm would serve; Permission tests run without an enforcement probe.
- **Proof:** Setup only. Coordinate with x-go-test-kits-14, which owns the move.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestMaterializeBundledPlugin_SweepsOnlyUnderTheBundledLock`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-C1 | `go-rest-2` 18; `go-rest-1` 21; `go-rest-4` 10 | -20 | `execsupport/fsatomic/`: fsatomic_unix_test; `identifier/`: git_coverage_test; `internal/acpbridge/`: store_test; `./`: gatescratchroot_test; `execsupport/proclive/`: proclive_unix_test; `cmd/evener-transcript-v2-upgrade/`: main_gaps_test; `cmd/evener-migrate/`: rewrite_gaps_test; `auth/openai/`: cov_au_fs_errors_test (+4 more) |

#### GO-G1. Plugins tables

Lane 13. Net -530 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B6.

- **Steps:** Recipe F. Largest pieces: Remove and Rename twins in the marketplace sweep guard; updates and migration clones, and a row that tests its own select; The 'names no path' error family is written out longhand.
- **Proof:** Remove the sweep guard from remove, then rename; return a raw error at each scrub site; invert each doctor check.
- **Shares test files with other lanes:** KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G1a | `go-rest-3` 10, 11, 14 | -380 | `internal/plugins/`: marketplaces_test, marketplaces_path_scrub_test, doctor_test, marketplace_migration_test |
| GO-G1b | `go-rest-4` 12 | -150 | `internal/plugins/`: updates_test, metadata_migration_test |

#### GO-G2. Plugins helpers and split

Lane 13. Net -670 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-G1.

- **Steps:** Recipe F. Largest pieces: marketplace_migration_test.go is 4,214 lines and skips the existing helpers; The bundled-plugin store tests need a split and shared setup; marketplaces_test.go is 3,410 lines covering five topics.
- **Proof:** No migration case is removed. Skip the digest check: resolve tests 1245 and 1653 must fail (1192 would not).
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestMaterializeBundledPlugin_SweepsOnlyUnderTheBundledLock`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G2a | `go-rest-3` 12, 13 | -350 | `internal/plugins/`: marketplace_migration_test, marketplaces_test, marketplaces_path_scrub_test |
| GO-G2b | `go-rest-4` 11 | -320 | `internal/plugins/`: resolve_test, resolve_unix_test |

#### GO-G3. selfupdate tables

Lane 13. Net -460 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-A5.

- **Steps:** Recipe F. Largest pieces: selfupdate: ten InstallDirs tests in three files are one table; selfupdate: release server and happy path copied; selfupdate: check and rollback tables.
- **Proof:** Survivors `upgrade_checksum_test.go:93` and `:110` for missing and ambiguous entries.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G3a | `go-rest-4` 4, 6, 7 | -370 | `internal/selfupdate/`: update_test, upgrade_checksum_test, tempdir_test, installdirs_test, installdirs_symlink_test, installdirs_custom_test, update.go, install_lock_unix.go (+1 more) |
| GO-G3b | `go-rest-4` 8 | -90 | `internal/selfupdate/`: check_test, install_rollback_test |

#### GO-G4. mergeq clients and cases

Lane 13. Net -700 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B8.

- **Steps:** Recipe F. Largest pieces: mergeq test comments tell review history, and some sit above the wrong test; 23 one-off fake clients in mergeq_test.go; Overlapping mergeq cases.
- **Proof:** Rerun each mutation named in the converted comments; drop `UNPROCESSABLE`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G4a | `go-rest-3` 7, 8 | -373 | `internal/devtool/mergeq/`: mergeq_test, gh_test, drop_cancel_unix_test |
| GO-G4b | `go-rest-3` 9 | -327 | `internal/devtool/mergeq/`: gh_test, mergeq_test |

#### GO-G5. Codeworker

Lane 13. Net -450 over 1 PR. Risk: medium. Gate: none. Depends on: GO-A9.

- **Steps:** Recipe F. Largest pieces: Codeworker tests have four frame pumps plus inline copies, and many ignore a refused init; Codeworker repeats settlement, microtask host-call and builtin-restore cases; Seven round-labelled worker tests bundle unrelated behaviors in a 2,465-line file.
- **Proof:** Drop one host response; return a ready frame with OK false; remove the settlement fence.
- **Docs:** files that name these tests: `docs/research/2026-11-28-code-mode-rlm-phase1.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G5 | `go-rest-2` 1, 3, 2 | -450 | `internal/codeworker/`: worker_test, bootstrap_diagnostics_test, bootstrap_node_modules_test, worker_host_call_sync_test, workspace_builtin_alias_test |

#### GO-G6. auth/openai

Lane 13. Net -435 over 1 PR. Risk: medium. Gate: none. Depends on: GO-B3.

- **Steps:** Recipe F. Largest pieces: auth/openai login, device, storage and config tests should be tables; auth/openai service tests subsumed by stronger tests; Fault-injection cases discard their results or assert only in the fuzz build.
- **Proof:** Force the permanent-refresh check both ways; swallow each I/O error; accept any source in the login watcher.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzAuthOpenAIFaultSeams`, `FuzzCmdutilCoverage`. GO-B3 owns `FuzzCmdutilScenarioReplay`.
- **Docs:** files that name these tests: `docs/developing-evener/conventions/go-workspace.md`, `docs/product/lifecycles.md`, `test/scenarios/auth-device-poll-concurrent.md`, `test/scenarios/cli-device-code-flow.md`.
- **Shares test files with other lanes:** KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G6 | `go-rest-1` 3, 9, 12, 11, 10, 13 | -435 | `auth/openai/`: service_test, cov_tt_auth_test, refresh_rejection_test, device_test, storage_test, fault_seams_fuzz_test; `cmdutil/`: cov_rhub_cmdutil_test, coverage_program_fuzz_test (+21 more) |

#### GO-G7. Command tools

Lane 13. Net -1,135 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: transcript-v2-upgrade coverage and gaps files restate main_test; evener-fuzzcov repeats one repository fixture six times; evener-doctor repeats selector, runbook and rejection scaffolding.
- **Proof:** Skip the backup; return moved after a failed rename; return 0 on a fuzzcov breach; raise a runbook threshold. Keep `TestUpgradeRootWithExistingBackupError`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzIsolateOpenAIAuth`, `FuzzSanitize`, `FuzzGapInputs`.
- **Docs:** files that name these tests: `docs/developing-evener/conventions/go-workspace.md`, `test/scenarios/evener-doctor-forensics.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G7a | `go-rest-1` 4, 5 | -386 | `cmd/evener-migrate/`: main_coverage_test, rewrite_gaps_test, rewrite_test, main.go; `cmd/evener-transcript-v2-upgrade/`: main_gaps_test, main_coverage_test, main_test |
| GO-G7b | `go-rest-1` 14, 15, 16 | -406 | `cmd/evener-fuzzcov/`: main_coverage_test, run_covtest_test; `cmd/llmcall/`: cov_rp_llmcall_test, coverage_test, main_test; `cmdutil/`: cov_rhub_cmdutil_test, cmdutil_test, userdirs_test (+2 more) |
| GO-G7c | `go-rest-1` 17, 20, 23 | -343 | `cmd/evener-doctor/`: main_test, study_runbooks_test, reconstruct_test, coverage_test; `cmd/evener-tomlcheck/`: main_test; `cmd/evener-dev/`: agentshards_coverage_test, agentshards_edges_test; `cmd/evener-migrate/`: migrate_coverage_test (+7 more) |

#### GO-G8. evener-dev and devtool

Lane 13. Net -425 over 1 PR. Risk: medium. Gate: none. Depends on: GO-A1.

- **Steps:** Recipe F. The `replaySurveyFailures` consolidation in `cmd/evener-dev/agentshards_coverage_test.go` is already complete under DT-01 (`#9784` / `d642aeae92`, `TestReplaySurveyFailuresTable`); do not re-fold it here. Scope GO-G8 to the remaining helper, refusal, and dispatcher cases. Largest pieces: agent-shards refusals and the dev dispatcher are tested several times; test files named for coverage rather than behavior.
- **Proof:** Accept a bad survey-parallel value; move the framework-line boundary; drop the prefix check.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`, `test/scenarios/evener-doctor-forensics.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G8 | `go-rest-1` 6, 7, 8; `go-rest-3` 16, 18 | -425 | `cmd/evener-dev/`: agentshards_coverage_test (remaining non-replay helpers/refusals/dispatcher only; replay fold completed under DT-01), agentshards_gaps_test, agentshards_e2e_test; `internal/plugins/`: marketplace_migration_test; `internal/devtool/scratch/`: scratch_gaps_test; `internal/devtool/covstmt/`: covstmt_test; `internal/launchconfig/`: coverage_test, io_test (+7 more) |

#### DT-01. Shard failure replay as one table

Lane 13. Net -350 over 1 PR. Risk: medium. Gate: none. Depends on: GO-A1.

- **Status (2026-12-26):** Complete (`#9784` / `d642aeae92`, consolidated into `TestReplaySurveyFailuresTable` in `cmd/evener-dev/agentshards_coverage_test.go`). Preserved here and cross-referenced by GO-G8.
- **Steps:** Recipe F. After GO-A1.
- **Proof:** Drop one replayed failure line: its row fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DT-01 | `x-meta-tests-and-docs` 6 | -350 | `cmd/evener-dev/`: agentshards_coverage_test |

#### DT-02. Small audit and tooling-test cleanups

Lane 13. Net -340 over 1 PR. Risk: medium. Gate: none. Depends on: GO-B7, GO-G8.

- **Steps:** Recipe F. No gate is deleted. This only removes repeated pins, Windows paths and audits that cannot fail. Largest pieces: Audit tests that cannot fail, copy production, or test Windows paths; Gate-surface constants are pinned several times; Workflow YAML readers are repeated across five test files.
- **Proof:** Break each audited rule once: the kept test fails.
- **Docs:** files that name these tests: `test/scenarios/evener-doctor-forensics.md`.
- **Shares test files with other lanes:** KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DT-02 | `x-meta-tests-and-docs` 13, 14, 15, 16, 18 | -340 | `./`: scripts_merge_enqueue_unix_test, ci_cache_save_order_test, timingbudget_classes_test, ci_failure_artifacts_test, release_workflow_test; `internal/devtool/gatesurface/`: drift_test; `scripts/ops/`: merge-enqueue.sh; `docs/developing-evener/`: testing.md (+14 more) |

#### GO-G9. Generators, ACP install, small packages

Lane 13. Net -513 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: appwirets has golden-test clones and a private Go constant parser; appwiredoc has eight near-identical one-type presence tests; Small folds in acpclient, acpprofile, acpbridge and valueexpr.
- **Proof:** Rename a JSON tag; add an unlisted event kind, including an untyped one; put the deadline check in the changed and absent paths.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzBucketStorePersistence`, `FuzzGoTestEmission`, `FuzzPersistPaths`, `FuzzPromoterOutcomes`, `FuzzFieldsOf`, `FuzzSiblingDir`; `.gitleaks.toml` path allowlist, only if renamed or split: `gitleaks_dist_allowlist_test.go`.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `docs/web-ui/sidebar-watches/implementation-plan.md`, `test/scenarios/evener-doctor-forensics.md`.
- **Shares test files with other lanes:** HB-36, GO-D2, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G9a | `go-rest-2` 15, 24, 16, 17, 21, 23, 20 | -423 | `internal/appwiredoc/`: main_test; `internal/appwirets/`: emit_test; `./`: gatemodulerunner_test; `internal/acpinstall/`: install_test, pi_claude_test; `internal/binresolve/`: sibling_test, sibling.go; `internal/acpprofile/`: managed_test (+15 more) |
| GO-G9b | `go-rest-2` 22 | -90 | `internal/acpclient/`: launch_error_test; `internal/acpprofile/`: managed_test; `internal/acpbridge/`: vendor_group_test; `execsupport/valueexpr/`: evaluate_test, timeout_hardbound_linux_test |

#### GO-G10. Root script tests

Lane 13. Net -495 over 2 PRs. Risk: medium. Gate: none. Depends on: GO-B13.

- **Steps:** Recipe F. Largest pieces: Cgroup tests in loadawareworkers are one table written several times; Root CI tests define three parsers for the same workflow file; merge-enqueue: hand-written polls and a redundant build.
- **Proof:** Drop `ios-deriveddata` from the cache filter; check install freshness before the symlink guard.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzSiblingDir`.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/internals/simplification-audit.md`.
- **Shares test files with other lanes:** KT-08, AP-H1, AP-G1, KT-09, KT-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G10a | `go-rest-1` 18, 19; `go-rest-2` 9, 10, 19, 5; `go-rest-4` 20, 24, 25 | -400 | `./`: gatemodulerunner_test, ci_cache_save_order_test, scripts_merge_enqueue_unix_test, buildscripts_test, golangcicachesweep_test, gatescratchroot_test, install_test, timingbudget_test (+14 more) |
| GO-G10b | `go-rest-4` 21 | -95 | `./`: loadawareworkers_test |

#### GO-G11. Schedule, fakellm, fluency, relay, rendezvous

Lane 13. Net -810 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: issue187_test.go; Other tool-fluency scaffolds; schedule: repeated edits, folds and a sleep poll.
- **Proof:** Require a matrix peak of exactly 2. Replace the bundled sweep's 2 s bound before removing it. Keep the short deadline at fakellm `main_test.go:788`.
- **Registries:** `fuzz-targets.txt`, only if a target goes. Registered in these files: `FuzzRendezvousPersistence`; `testing-budget.json` per-test ceilings, only if renamed or removed: `TestMaterializeBundledPlugin_SweepsOnlyUnderTheBundledLock`.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `test/scenarios/evener-doctor-forensics.md`, `tools/tool-fluency/probes-nbcf/README.md`.
- **Shares test files with other lanes:** HB-39, KT-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-G11a | `go-rest-4` 13, 14, 16, 17 | -445 | `test/e2e/fakellm/cmd/`: main_test; `internal/plugins/`: resolve_unix_test, updates_test; `internal/schedule/`: loop_test, cron_test, service_test; `tools/tool-fluency/cmd/evener-fluency/`: issue187_test, sandbox_live_test |
| GO-G11b | `go-rest-4` 18, 22, 23, 26 | -365 | `tools/tool-fluency/cmd/evener-fluency/`: sandbox_live_test, offline_coverage_test, review_test, matrix_test; `internal/remoteinstall/`: remoteinstall_test; `tools/commit-provenance/`: git_behavior_test; `internal/reviewmcp/`: relay_test, relay_progress_test (+4 more) |

#### FZ-02. Fuzz housekeeping

Lane 13. Net +42 over 1 PR. Risk: medium. Gate: none. Depends on: the fuzz deletions.

- **Steps:** Recipe F. Delete 54 corpus files whose six targets are gone. Correct the docs and registry comments. Largest pieces: Three of the five fuzz-oracle mutation proofs no longer apply; Fuzz docs and registry comments name the wrong source of truth; 54 committed corpus files belong to six targets that no longer exist.
- **Proof:** Each of the three re-derived patches turns its named target red.
- **Registries:** `fuzz-targets.txt` comments only, plus the orphan corpus directories and mutation patches.

| PR | Findings | Net | Files |
|---|---|--:|---|
| FZ-02 | `x-fuzz-and-programs` 9, 17, 18 | +42 | `docs/developing-evener/`: fuzzing.md; `fuzz/mutations/`: manifest.tsv, anthropic-maxtokens-budget.patch, frontmatter-determinism-naive.patch, jobstore-terminal-overwrite.patch; `scripts/fuzz/`: fuzz-oracle-audit.sh; `agent/internal/jobstore/`: fold.go; `llm/providers/anthropic/`: request.go (+1 more) |

### Wave 1, lane 14: Shared Go kits

#### KT-01. Add `testwait.Receive` and convert the short waits

Lane 14. Net -1,350 over 4 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. `Receive[T](t, what, ch) T`, bounded by `BudgetOrCeiling`, promoted from `awaitValue` in `agent/mcpauth/oauth_helpers_test.go:171`. First PR adds it with three callers. Then the 360 guards of two seconds or less, relay suites and `internal/appserver` first. Never call it from a provider goroutine. `llm` and `auth` cannot import it. Largest pieces: testwait has no receive, so 1,253 channel hang guards are written by hand; testwait has no channel receive, so 982 waits carry private deadlines; Tests of test helpers.
- **Proof:** Drop one send per package: the test fails and names its wait.
- **Docs:** `testing.md` (Waiting in Go tests).
- **Shares test files with other lanes:** AP-H1, AP-G1, AP-G3, AS-20, AS-27, AS-29, AS-30, HB-18.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-01a | `x-go-test-kits` 4; `x-determinism` 3, 11 | -272 | `cmd/evener-hub/`: app_rpc_relay_recovery_test; `agent/`: job_watch_test; `agent/mcpauth/`: oauth_helpers_test; `internal/appserver/`: websocket_dispatch_test, hydration_commit_race_test, after_write_test; `internal/acpclient/`: session_test; `agent/execenv/`: detach_test (+1 more) |
| KT-01b (3 PRs, split by file) | `x-determinism` 2 | -1,078 | `internal/testwait/`: testwait.go; `agent/`: delegate_messaging_test_helpers_test, job_watch_test; `agent/mcpauth/`: oauth_helpers_test; `agent/mcpprobe/`: mcpprobe_test; `cmd/evener/`: mcp_test; `cmd/evener-hub/`: app_host_provision_run_test; `server/`: thread_history_queue_test (+1 more) |

#### KT-09. One `Swap` for package variables

Lane 14. Net -800 over 3 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. `Swap(t, &v, x)` calls `t.Setenv` first. Convert hub, plugins and execenv here; HB-16 and GO-C4 convert their own files. Largest pieces: Package-variable swaps are written by hand and nothing stops a parallel test from racing; Ambient environment reads force CLI and hub tests to be serial.
- **Proof:** Call it from a parallel test: that test fails at once.
- **Registries:** `fuzz-targets.txt`, only if a target's package changes. Registered in these files: `FuzzLaunchCheckProgram`.
- **Docs:** `testing.md` (one line).
- **Shares test files with other lanes:** AS-16, AS-20, HB-15, HB-16, HB-24, HB-40, HB-41, GO-F4.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-09a (2 PRs, split by file) | `x-determinism` 8 | -816 | `agent/execenv/`: grep_truncation_test; `tools/tool-fluency/cmd/evener-fluency/`: rank_test, prose_stats_test; `agent/`: session_artifact_store_bases_test; `cmd/evener-hub/`: app_restart_test, app_update_prefix_test; `cmd/evener/internal/launchcheck/`: coverage_test |
| KT-09b | `x-determinism` 13 | +16 | `cmd/evener/`: serve_acp_mcp_descriptor_test; `cmd/evener-hub/`: acp_launch_test, app_auth_credentials_test, app_harness_admin.go, app_harness_probe.go, app_models.go, spawn.go, app_rpc.go (+1 more) |

#### KT-08. Small Go kits

Lane 14. Net -1,400 over 5 PRs. Risk: low. Gate: none. Depends on: GO-B2.

- **Steps:** Recipe K. One PR per kit: `testfs.WriteFile` and `CopyFile` (shared with MV-04); delete `appwiretest.ScriptedTransport`, which nothing uses; private git runners onto `gittest`; `FakeEnv` embeds; standard-library replacements. Keep the version that holds `syscall.ForkLock` across the write. Largest pieces: No shared helper writes a test file with its parent directories; appwiretest.ScriptedTransport has no users; Private git runners remain beside gittest.
- **Proof:** Break each client path: `appwire/client_test.go` fails. Other PRs are setup only, with the inventory unchanged.
- **Docs:** files that name these tests: `docs/design/2026-03-10-prompt-composition-redesign.md`, `docs/developing-evener/fuzzing.md`, `docs/developing-evener/testing.md`, `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** AP-G1, AP-I1, GO-G10, AS-26, AS-27, AS-07, AP-H1, AP-B1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-08a (3 PRs, split by file) | `x-go-test-kits` 9 | -841 | `internal/testfs/`: testfs.go; `agent/doctor/`: testhelpers_test; `agent/`: session_client_mutation_doctor_drift_test, session_tools_doctor_test, use_skill_doc_test; `cmd/evener-fuzz-harvest/`: harvest_test; `internal/plugins/`: managed_publication_test; `agent/execenv/`: project_files_test (+4 more) |
| KT-08b | `x-go-test-kits` 11, 13, 16 | -444 | `scripts/fuzz/`: fuzz-targets.txt; `agent/`: session_dod_test, project_docs_test, plugin_revision_preservation_test, sandbox_delegate_test, sandbox_infra_test; `appwire/appwiretest/`: scripted_transport.go; `agent/execenv/`: gitpath_test (+14 more) |
| KT-08c | `x-go-test-kits` 15 | -115 | `agent/`: session_tools_worktree_prune_test, session_tools_worktree_switch_test, session_tools_worktree_adopt_test, session_tools_worktree_create_test, session_tools_worktree_remove_test, session_tools_worktree_unlock_test; `agent/internal/mcp/`: manager_test; `agent/internal/mcphttp/`: mcphttp_test (+2 more) |

#### KT-07. Share the scripted engine with root packages

Lane 14. Net -450 over 1 PR. Risk: low. Gate: none. Depends on: KT-06.

- **Steps:** Recipe K. Move only the adapters and builders to `internal/llmscript`, then convert the CLI, server and hub fakes. Ruling Q13 sets the bar: do it only if more than ten copies remain after KT-06.
- **Proof:** Name the wrong tool in a scripted reply: the converted tests fail.
- **Registries:** `fuzz-targets.txt` for any `agenttest` target that moves.
- **Shares test files with other lanes:** KT-06, HB-21, GO-D11, GO-D12, GO-F3.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-07 | `x-go-test-kits` 1 | -450 | `agent/internal/agenttest/`: agenttest.go; `cmd/evener/`: scripted_provider_test; `cmd/evener-hub/`: app_session_activity_relay_test; `server/`: transcript_parity_test; `scripts/fuzz/`: fuzz-targets.txt |

#### KT-02. Convert the remaining channel waits, package by package

Lane 14. Net -3,250 over 8 PRs. Risk: medium-high. Gate: none. Depends on: KT-01 and the package's deletions.

- **Steps:** Recipe K. Rest of `x-determinism-2` (about 885 sites). One PR per row below. Convert a package only after its deletions land, so nothing is converted and then deleted, and only when no fold is open on the same file. Site counts come from a scan of this tree for guards longer than two seconds. It finds 951 against the 885 above, because the two scans match slightly different patterns. Recount before each PR. Nets are shared out by site count. `llm` and `auth` stay out.
- **Proof:** The same dropped send, once per package.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-02a | `x-determinism` 2 (rest) | -533 | `agent/`: `session_*` files (156 sites; after the Wave 0 deletions in lane 4) |
| KT-02b | `x-determinism` 2 (rest) | -513 | `agent/`: `delegate_*` and `subagent*` files (150 sites; after the Wave 0 deletions in lane 4) |
| KT-02c | `x-determinism` 2 (rest) | -294 | `agent/`: job, retirement and other files; then `agent/acpdelegate`, `agent/internal/jobstore`, `agent/memorypages` and other small agent packages (86 sites; after the Wave 0 deletions in lanes 4 and 7) |
| KT-02d | `x-determinism` 2 (rest) | -542 | `cmd/evener-hub/`: the root package (159 sites; after the Wave 0 deletions in lane 8) |
| KT-02e | `x-determinism` 2 (rest) | -373 | `cmd/evener-hub/internal/`: `sshconn`, `appsource`, `hubcore`, `hostops` (109 sites; after the Wave 0 deletions in lane 9) |
| KT-02f | `x-determinism` 2 (rest) | -328 | `agent/execenv`, `agent/sandbox`, `agent/internal/mcp`, `agent/internal/codemode`, `agent/internal/mcphttp` (96 sites; after the Wave 0 deletions in lanes 5 and 6) |
| KT-02g | `x-determinism` 2 (rest) | -407 | `cmd/evener`, `cmd/evener-dev`, `internal/plugins`, `internal/daemonprocess`, `internal/devtool/mergeq`, `internal/codeworker` and other small root packages (119 sites; after the Wave 0 deletions in lanes 12 and 13) |
| KT-02h | `x-determinism` 2 (rest) | -260 | `appwire`, `server`, `internal/appserver` (76 sites; after the Wave 0 deletions in lane 10) |

#### KT-03. Replace private poll loops

Lane 14. Net -450 over 1 PR. Risk: low. Gate: none. Depends on: KT-02 (same files).

- **Steps:** Recipe K. Do it in the same files as KT-02. Largest pieces: 108 private poll loops remain after testwait landed; 112 sleep-based poll loops remain despite the written rule.
- **Proof:** Hold the awaited state back: the test fails with its description.
- **Docs:** files that name these tests: `test/scenarios/ask-restart-rederive.md`.
- **Shares test files with other lanes:** HB-41, KT-06, AP-G3, AS-20, AS-40, HB-21, HB-27, HB-28.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-03 | `x-go-test-kits` 5; `x-determinism` 16 | -450 | `./`: scripts_merge_enqueue_unix_test; `agent/internal/hooks/`: command_runtime_ownership_unix_test; `cmd/evener/`: serve_ask_test; `agent/acpdelegate/`: fence_test; `agent/`: subagent_owned_job_drain_test; `cmd/evener-hub/`: app_host_deploy_test, app_host_manage_test, app_relay_alias_test (+4 more) |

#### KT-04. Take elapsed time out of pass and fail

Lane 14. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: KT-01, AS-01.

- **Steps:** Recipe K. The hook barrier lands in AS-01. This item covers cron, launch error, prober, close warning, clamp and device checks, then sleeps used as signals. Use `synctest` for "nothing happens". Largest pieces: Sleeps stand in for 'the goroutine has reached the wait'; Tests decide pass or fail by elapsed time, and one cannot detect what it claims; Go tests prove 'nothing happened' by waiting a fixed time.
- **Proof:** Run hooks in a serial loop: the barrier test fails every time. Move each check outside its lock: the test fails every run.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/internals/simplification-audit.md`, `docs/research/2026-11-28-code-mode-rlm-phase1.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/attention-needs-you-end-to-end.md`.
- **Shares test files with other lanes:** HB-41, AP-I1, HB-15, AP-B1, AP-B2, HB-24, HB-26, HB-40.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-04 | `x-determinism` 4, 7, 15 | 0 | `cmd/evener-hub/`: app_host_admin_test, app_instances_test, app_auth_test, e2e_voice_stop_recovery_test; `cmd/evener/`: serve_acp_delegation_lifecycle_test; `agent/`: session_awaiting_test, delegate_inline_test; `agent/internal/hooks/`: hooks_test (+15 more) |

#### KT-10. Convert hand-built sessions, dials and transcript seeds

Lane 14. Net -1,320 over 4 PRs. Risk: low. Gate: none. Depends on: AP-H1.

- **Steps:** Recipe K. 124 full `NewSession` blocks to `newSession` first. Then hub dial blocks, then one transcript seeder beside `schematest`. After AP-H1 and the folds in each family. Largest pieces: 788 direct NewSession calls bypass the agent test factory; Hub tests hand-write the dial, initialize and server-start steps; Transcript seeding has no shared writer outside package agent.
- **Proof:** Break the setting under test once per batch: the same tests fail before and after.
- **Docs:** files that name these tests: `docs/design/plans/03-offline-agent-harness.md`, `docs/design/plans/11-deeper-fuzzing.md`, `test/scenarios/meta-flush-on-completion.md`.
- **Shares test files with other lanes:** HB-20, AP-H1, AP-B2, KT-06, AP-G6, AP-G12, HB-18, HB-41.

| PR | Findings | Net | Files |
|---|---|--:|---|
| KT-10a (2 PRs, split by file) | `x-go-test-kits` 8 | -776 | `agent/`: testkit_test, session_test |
| KT-10b | `x-go-test-kits` 10 | -233 | `agent/`: testkit_test |
| KT-10c | `x-go-test-kits` 12 | -311 | `cmd/evener-hub/`: app_rpc_relay_recovery_test, app_launch_commit_test, app_rpc_agents_doc_test, app_rpc_keybindings_test, app_rpc_transcript_display_test |

### Wave 1, lane 15: Shared client (TypeScript)

#### CL-09. Capability constants and `threadModel` *(superseded by #9682)*

Lane 15. Net -465 over 1 PR (historical estimate; `mobile-native/` was removed in #9682 — surviving shared-client or web items below skip CL-09 and keep any needed capability or `ThreadModel` fixture changes scoped to `appwire-client/typescript` or `web/`). Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Then migrate client and native literals by directory. Existing `ALL_TRUE_CAPS` is not all true (`sharedNotes` false, `pageBefore` true): do not spread it blindly.
- **Proof:** Inventory unchanged; hydrated defaults that differ are passed explicitly.
- **Shares test files with other lanes:** CL-13, CL-32, CL-11, CL-31, CL-39, CL-46, CL-28.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-09 | `native-session-conversation-2` 7 | -465 | `mobile-native/src/conversation/state/`: conversationTestUtils.ts; `mobile-native/src/`: sessionControls.test.ts, sessionResume.test.ts; `mobile-native/src/session/`: nativeConversationSessions.test.tsx, useOlderHistory.test.tsx, SessionInfoSheet.test.tsx, ModelSheet.test.tsx; `mobile-native/src/reader/`: ReviewSheet.test.tsx (+6 more) |

#### CL-10. Socket, wait and deferred helpers

Lane 15. Net -240 over 1 PR. Risk: low. Gate: none. Depends on: nothing *(historical CL-09 prerequisite superseded by #9682; scope any shared-client fixture updates to `appwire-client/typescript`)*.

- **Steps:** Recipe K. The wait at `client.test.ts:1576` expects a condition that never holds, so give it a fixed drain. Never use `nextMacrotask` under fake timers. Largest pieces: client, reconnect and the web store tests each own a copy of the connection harness; Deferred promises and macrotask waits are rebuilt instead of imported; Counted microtask loops stand in for settling.
- **Proof:** Point one wait at a false condition; it fails by name.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `docs/product/session-questions.md`.
- **Shares test files with other lanes:** WB-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-10 | `appwire-client-ts-1` 2, 9; `appwire-client-ts-3` 6 | -240 | `appwire-client/typescript/`: client.test.ts, reconnect.test.ts, launchConfig.editor.test.ts, fileMention.test.ts, documentReadDemand.test.ts, hubOverview.test.ts, launchConfig.test.ts; `appwire-client/typescript/state/navigation/`: revalidator.test.ts (+6 more) |

#### XT-01. Navigation rows and store seeding

Lane 15. Net -400 over 1 PR. Risk: low. Gate: none. Depends on: nothing *(historical CL-09 prerequisite superseded by #9682; scope row/seeding helpers to `appwire-client/typescript` and `web/`)*.

- **Steps:** Recipe K. One typed row builder and one seeding helper in `appwire-client/typescript/testing/navigation.ts`. WB-14 and CL-33 adopt it. Largest pieces: The navigation store resource record is hand-seeded in about 12 places; 44 hand-written navigation session row builders.
- **Proof:** Break the component branch each fixture feeds: the same tests fail before and after.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/keybindings.md`, `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`, `test/scenarios/sidebar-expand-survives-live-resync.md`.
- **Shares test files with other lanes:** WB-09, WB-17, WB-14, WB-05, WB-07, WB-08, WB-12, WB-16.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XT-01 | `x-ts-swift-test-kits` 4, 5 | -400 | `web/panes/welcome/`: Welcome.test.tsx, welcome.overflow.test.tsx; `web/shell/mobile/`: TreeDrawer.test.tsx; `web/shell/`: needsYouTestUtils.ts, appShellTestUtils.tsx, keybindingsMigration.test.tsx; `appwire-client/typescript/testing/`: navigation.ts; `web/shell/rail/`: Rail.test.tsx (+4 more) |

#### CL-15. Reducer tables, then split by topic

Lane 15. Net -880 over 3 PRs. Risk: medium. Gate: none. Depends on: CL-02, CL-05 *(historical CL-09 prerequisite superseded by #9682; scope any capability/threadModel fixture changes to `appwire-client/typescript`)*.

- **Steps:** Recipe F. Largest pieces: About 40 warning tests go through the reducer to test foldWarningParams; reducer.test.ts carries residue of removed notifications; The delegate join ladder is tested through two consumers and never directly.
- **Proof:** Remove each text cap; flip `activityAfter`; flip each consumer's revision check; remove each method's thread guard. Keep every drain-hold test.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-15a | `appwire-client-ts-2` 2, 3, 5; `appwire-client-ts-3` 16 | -397 | `appwire-client/typescript/`: reducer.test.ts, warningFold.test.ts, warningFold.ts, reducer.ts; `mobile-native/src/conversation/state/`: transientWarnings.ts; `appwire-client/typescript/state/navigation/`: codec.test.ts |
| CL-15b | `appwire-client-ts-2` 4, 6, 7 | -430 | `appwire-client/typescript/`: reducer.test.ts, sessionActivityStore.frames.test.ts, stableDelegate.ts |
| CL-15c | `appwire-client-ts-2` 18 | -54 | `appwire-client/typescript/`: reducer.test.ts, sendQueueGate.test.ts, spawnSchema.test.ts; `appwire-client/typescript/state/mutation/`: pendingMessages.test.ts |

#### CL-16. Quota retry builder, item-field table, wire-turn builder; then split

Lane 15. Net -870 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing *(historical CL-09 prerequisite superseded by #9682; scope any capability/threadModel fixture changes to `appwire-client/typescript`)*.

- **Steps:** Recipe F. Largest pieces: turnHistoryMerge.test.ts hand-writes turns and pages that existing builders can make; Quota-wait tests spell out the same modelRetry frame 16 times while a builder sits unused in reducer.test.ts; Hydrate tests use one full turn literal per carried field.
- **Proof:** Drop each mapped field; drop the runtime-change guard; reverse one merge precedence per family.
- **Docs:** files that name these tests: `docs/research/2026-09-11-skills-lifecycle-evidence.md`.
- **Shares test files with other lanes:** WB-04, CL-27.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-16a | `appwire-client-ts-3` 1, 2, 7 | -440 | `appwire-client/typescript/`: transcriptHistory.test.ts, reducer.test.ts, currentTranscript.test.ts, turnHistoryMerge.test.ts; `appwire-client/typescript/state/navigation/`: store.test.ts |
| CL-16b | `appwire-client-ts-3` 3 | -430 | `appwire-client/typescript/`: turnHistoryMerge.test.ts; `appwire-client/typescript/testing/`: reducerTestKit.ts |

#### CL-17. Activity store builders; move release and hold tests

Lane 15. Net -520 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: sessionActivityStore.frames.test.ts repeats page stubs and the owner harness; sessionActivityStore.test.ts repeats its runtime client and escalation fixtures.
- **Proof:** Inventory shows only the two folded names.
- **Docs:** files that name these tests: `docs/product/session-activity.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-17a | `appwire-client-ts-2` 8 | -370 | `appwire-client/typescript/`: sessionActivityStore.frames.test.ts, sessionActivityStore.test.ts, sessionActivityTestUtils.ts |
| CL-17b | `appwire-client-ts-2` 9 | -150 | `appwire-client/typescript/`: sessionActivityStore.test.ts |

#### CL-18. Compact send-gate matrix, single-row suites to tables

Lane 15. Net -970 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: sendQueueGate.test.ts spends 1,399 lines on a 208-line module and repeats its own matrix; Small suites with one test per table row, or no package code under test.
- **Proof:** Unify browser and native `sendRequiresCapability`; `BASE_MATRIX` fails. `restartRequired` falls through; `TRANSITIONS` fails.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-18a (2 PRs, split by file) | `appwire-client-ts-2` 12 | -800 | `appwire-client/typescript/`: sendQueueGate.test.ts |
| CL-18b | `appwire-client-ts-2` 17 | -170 | `appwire-client/typescript/`: slashCompletion.test.ts, sendQueueAvailability.test.ts, skillInput.test.ts; `appwire-client/typescript/state/mutation/`: queuedMessages.test.ts |

#### CL-19. Pending messages, codec flags, extension lifecycle contract

Lane 15. Net -520 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: pendingMessages.test.ts writes every fixture out in full; Extension store suites repeat cases that belong in the shared lifecycle contract; codec.test.ts has a subset test, cloned flag tests, bare throws and a copied error phrase.
- **Proof:** Drop the consumed-entry check; allow depth 2 (survivor `codec:954`); bypass one store's revision check.
- **Shares test files with other lanes:** WB-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-19a | `appwire-client-ts-2` 10, 11 | -410 | `appwire-client/typescript/state/mutation/`: pendingMessages.test.ts; `appwire-client/typescript/state/navigation/`: codec.test.ts |
| CL-19b | `appwire-client-ts-2` 14 | -110 | `appwire-client/typescript/state/extensions/`: marketplaces.test.ts, plugins.test.ts, launchLayer.test.ts, storeLifecycle.test.ts |

#### CL-20. Handshake, budget and backoff tables; split `client.test.ts`

Lane 15. Net -353 over 1 PR. Risk: medium. Gate: none. Depends on: CL-10.

- **Steps:** Recipe F. Largest pieces: client.test.ts repeats scenarios that differ by one input and is past the file-size guide; reconnect.test.ts proves backoff bounds and cancel more than once.
- **Proof:** Skip one optional key; redial after a terminal handshake; fire backoff 1 ms early (survivor `reconnect:392`).
- **Docs:** files that name these tests: `docs/product/session-questions.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-20 | `appwire-client-ts-1` 3, 4 | -353 | `appwire-client/typescript/`: client.test.ts, reconnect.test.ts |

#### CL-21. Round-trip and reject tables

Lane 15. Net -490 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: activityData.test.ts has an exact duplicate and one-field clones under a coverage heading; currentTranscript.test.ts rewrites the checkpoint round trip about 25 times.
- **Proof:** Remove each field guard; raise the depth cap to 65 (survivor `activityData:1465`).

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-21a | `appwire-client-ts-1` 5 | -230 | `appwire-client/typescript/`: currentTranscript.test.ts |
| CL-21b | `appwire-client-ts-1` 7 | -260 | `appwire-client/typescript/`: activityData.test.ts |

#### CL-22. Contained client tests and tables

Lane 15. Net -1,041 over 3 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: threadSubscription.test.ts repeats its thread, status-frame and escalation fixtures; steeringNotifications.test.ts repeats scenarios already covered by stronger tests; Navigation store.test.ts holds selector tests, a local deferred and a contained reconnect test.
- **Proof:** Decode twice (970); snapshot overrides false (413); drop the reconnect fence (840); accept an old generation (500). Keep the fake client's unknown-method checks: nothing else covers them.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`, `docs/product/session-activity.md`.
- **Shares test files with other lanes:** WB-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-22a | `appwire-client-ts-3` 4, 17, 9, 12 | -405 | `appwire-client/typescript/`: steeringNotifications.test.ts, transcriptProjector.test.ts, threadSubscription.test.ts; `appwire-client/typescript/state/navigation/`: revalidator.test.ts |
| CL-22b | `appwire-client-ts-3` 8, 10 | -404 | `appwire-client/typescript/`: threadSubscription.test.ts; `appwire-client/typescript/testing/`: fakeClient.test.ts |
| CL-22c | `appwire-client-ts-3` 11, 13 | -232 | `appwire-client/typescript/state/navigation/`: store.test.ts; `appwire-client/typescript/`: transcriptDisplayStore.test.ts |

#### CL-23. Keybindings, draft port, export list, reset seam

Lane 15. Net -282 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: keybindingsStore.test.ts re-proves the draft port and repeats setups; draftCheckpointPort.test.ts tests the test helper; publicExports.test.ts guards names that are already gone.
- **Proof:** Unreadable draft always readable; test 1136 must fail, so keep it.
- **Docs:** files that name these tests: `docs/product/session-activity.md`.
- **Shares test files with other lanes:** WB-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-23 | `appwire-client-ts-1` 10, 11, 15; `appwire-client-ts-2` 20 | -282 | `appwire-client/typescript/`: keybindingsStore.test.ts, publicExports.test.ts, draftCheckpointPort.test.ts, sessionActivityStore.ts, sessionActivityStore.test.ts, sessionActivityStore.frames.test.ts; `appwire-client/typescript/state/credentials/`: instances.test.ts, instances.ts |

#### CL-24. Literal builders and small duplicates

Lane 15. Net -525 over 2 PRs. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Whole input literals are retyped in every case; Small duplicates across the mid-size files; Coverage headings, review rounds and issue numbers in test text.
- **Proof:** Case list unchanged; one mutation per file.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/product/lifecycles.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-24a | `appwire-client-ts-1` 13, 12 | -414 | `appwire-client/typescript/`: keybindingChord.test.ts, fileMention.test.ts, askShared.test.ts, entityView.test.ts, ansi.test.ts, keybindingDefaults.test.ts, fileReferences.test.ts, composerRecovery.test.ts (+7 more) |
| CL-24b | `appwire-client-ts-1` 14 | -111 | `appwire-client/typescript/`: reconcileBatches.test.ts, historyPaging.test.ts, documentReadDemand.test.ts, deriveAskQuestions.test.ts, keybindingDefaults.test.ts, attachmentLimits.test.ts, modelCatalogView.test.ts |

#### CL-25. Copy oracles

Lane 15. Net -250 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. No new production codes just for tests. Largest pieces: Copy is used as the test oracle across the slice; Titles and full sentences are used as the oracle; User-facing copy used as a test oracle.
- **Proof:** Swap two outcomes: fails. Change wording: passes.
- **Shares test files with other lanes:** WB-04, XL-04.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-25 | `appwire-client-ts-1` 8; `appwire-client-ts-2` 15; `appwire-client-ts-3` 5 | -250 | `appwire-client/typescript/state/navigation/`: liveAttention.test.ts; `appwire-client/typescript/`: hostMutations.test.ts, taskPanelState.test.ts, credentialLabels.test.ts, keybindingsStore.test.ts, hubUpdate.test.ts, delegateDetails.test.ts, launchSchema.test.ts (+12 more) |

#### XT-03. One activity kit, and no tests of helpers

Lane 15. Net -165 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Rename the three same-named activity kits by owner. Delete helper self-tests and the unused helper file. Largest pieces: Tests of test-only helpers and one unused helper file; Session activity test kit is written three times under one filename.
- **Proof:** Inventory shows only the helper self-tests going away.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XT-03 | `x-ts-swift-test-kits` 16, 22 | -165 | `appwire-client/typescript/`: sessionActivityTestUtils.ts; `web/stores/`: sessionActivityTestUtils.ts; `mobile-native/src/subagents/`: sessionActivityTestUtils.ts; `docs/developing-evener/`: testing.md; `web/panes/session/testing/`: mobileViewport.test.ts; `web/`: accessibleNameTestUtils.test.tsx; `web/widgets/tooltip/`: tooltipTestUtils.test.tsx; `web/panes/session/transcript/`: transcriptReadingGeometryTestUtils.test.ts (+1 more) |

### Wave 1, lane 16: Web

#### WB-04. Package boundary

Lane 16. Net -2,181 over 6 PRs. Risk: medium. Gate: none. Depends on: WB-02.

- **Steps:** Recipe F. **Order inside each PR:** add the missing package case, prove it with a mutation in the core, then delete the web copy. S1-3 needs the remove/refresh/edit params, catalog retirement and errored-catalog cases first. S1-4 needs the `restartTimedOut` clear. S1-7 needs its two package survivors extended first. S1-14 needs a refusal-while-connecting case in `fakeClient.test.ts`. Largest pieces: extensions.test.ts retests three package cores; hubUpdate.test.ts retests the package controller; Per-tool summary tests repeat the shared summary table.
- **Proof:** Drop one `connectionChanged` call in `extensions.ts`; a kept web test fails.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** CL-25, CL-19, CL-10, CL-22, CL-23, CL-36, CL-16.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-04a | `web-transcript-pane-2` 11, 13; `web-stores-1` 2, 10; `web-shell-2` 18 | -426 | `web/panes/session/transcript/tools/`: shellTool.test.tsx, fsTools.test.tsx; `web/stores/`: mutationOutbox.test.ts, mutationOutboxIndexedDB.cancel.test.ts; `appwire-client/typescript/`: toolSummaries.test.ts; `web/shell/palette/`: commands.edge.test.ts; `appwire-client/typescript/testing/`: mutationOutboxStorageConformance.ts; `mobile-native/src/`: mutationOutboxStorage.test.ts (+11 more) |
| WB-04b (2 PRs, split by file) | `web-stores-1` 3 | -620 | `web/stores/`: extensions.test.ts; `appwire-client/typescript/state/extensions/`: marketplaces.test.ts, plugins.test.ts, launchLayer.test.ts |
| WB-04c | `web-stores-1` 4, 6 | -440 | `web/stores/`: keybindings.test.ts, hubUpdate.test.ts, hubUpdate.ts; `appwire-client/typescript/`: hubUpdate.test.ts, keybindingsStore.test.ts |
| WB-04d | `web-stores-1` 7, 14; `appwire-client-ts-2` 13 | -390 | `web/stores/`: credentials.test.ts, threads.connection.test.ts, credentials.ts; `appwire-client/typescript/state/credentials/`: instances.test.ts; `appwire-client/typescript/state/connection/`: core.test.ts |
| WB-04e | `web-stores-2` 11; `web-widgets-dev-e2e-rest` 5 | -305 | `web/notifications/`: index.test.ts; `web/stores/`: transcriptDisplay.test.ts; `appwire-client/typescript/`: transcriptDisplayStore.test.ts; `appwire-client/typescript/state/navigation/`: store.test.ts; `web/stores/navigation/`: binding.test.ts |

#### WB-05. Duplicate scenarios: shell

Lane 16. Net -2,100 over 6 PRs. Risk: medium. Gate: none. Depends on: WB-02.

- **Steps:** Recipe F. **Survivors:** the controller suites, StackHost 1651, routing 944 and 2797, shortcuts 325, RailRow 3055 and 3076. **First add:** the opposite-press case on an unloaded page (H1-1); `next()` recovery in needsYouActions 155 and a `next()` press in 732 (H1-4); an ended state for the Delete omission rows (H2-10). Largest pieces: Live-navigation cancellation matrix runs at controller level and again through the full shell; Desktop/mobile, favorite/archive and grouping variants are cloned test bodies; keybindingsMigration.test.tsx is a drifted second copy of AppShell.shortcuts.
- **Proof:** Drop the `routeEpoch` comparison, the intent bump and the offset key in turn. Remove both route-cancellation paths together. Push the left pane on Back.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/keybindings.md`, `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`, `test/scenarios/sidebar-expand-survives-live-resync.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-05a | `web-shell-1` 1, 8 | -405 | `web/shell/`: AppShell.liveNavigation.test.tsx, AppShell.clientLifecycle.test.tsx, liveSessionController.test.ts, AppShell.tsx |
| WB-05b | `web-shell-1` 4, 5; `web-shell-2` 8 | -420 | `web/shell/`: AppShell.attentionNavigation.test.tsx, needsYouActions.test.ts; `web/shell/rail/`: RailRow.test.tsx, RailRow.tsx |
| WB-05c | `web-shell-1` 10, 11; `web-shell-2` 11 | -425 | `web/shell/mobile/`: StackHost.test.tsx; `web/shell/`: keybindingsMigration.test.tsx, AppShell.shortcuts.test.tsx; `web/shell/sessionMenu/`: SessionMenu.edge.test.tsx, SessionMenu.test.tsx; `web/shell/palette/`: CommandPalette.edge.test.tsx, commands.edge.test.ts |
| WB-05d | `web-shell-1` 15, 16; `web-shell-2` 6 | -385 | `web/shell/`: DockHost.test.tsx, AppShell.routing.test.tsx, paneRestore.test.ts, seatMappingLifecycle.test.ts; `web/`: testSetup.ts |
| WB-05e | `web-shell-2` 9 | -165 | `web/shell/rail/`: Rail.test.tsx, RailHost.test.tsx, actions.test.ts; `web/shell/`: workspace.test.ts; `web/shell/palette/`: commands.test.ts |
| WB-05f | `web-shell-2` 10 | -300 | `web/shell/rail/`: Rail.test.tsx, RailRow.test.tsx; `web/shell/`: workspace.test.ts |

#### WB-06. Duplicate scenarios: session, transcript, stores

Lane 16. Net -1,653 over 4 PRs. Risk: medium. Gate: none. Depends on: WB-02.

- **Steps:** Recipe F. **First tighten:** JobLog 330 asserts the third request right after the Refresh click (today the poll satisfies it). AskDock 1327 gains Escape on the radio. `scrollPredicates.test.ts` gains the undefined case. Largest pieces: Transcript.test.tsx repeats job-log tests that JobLog and jobLogReader already hold; ModelSwitch.test retests ModelSwitchTrigger's own contract; Session-action wire-param tests should be tables, and one Conflict test is an exact duplicate.
- **Proof:** Remove the Refresh handler, open failed rows by default, drop draft text from the drain input, strip `attachmentRefId`, drop the retire broadcast.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/design/onboarding/verification.md`, `docs/product/friction.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-06a | `web-transcript-pane-1` 3, 13; `web-transcript-pane-2` 4; `web-session-rest-composer-2` 12 | -443 | `web/panes/session/transcript/`: ToolCallItem.test.tsx, ToolCallItem.tsx; `web/panes/transcript/`: Transcript.test.tsx, JobLog.test.tsx, jobLogReader.test.ts; `web/panes/session/transcript/flow/`: useTranscriptScroll.test.ts, useTranscriptScroll.edge.test.ts, scrollPredicates.test.ts (+2 more) |
| WB-06b | `web-session-rest-composer-1` 1, 3, 11; `web-session-rest-composer-2` 11 | -420 | `web/panes/session/chrome/`: ModelSwitch.test.tsx, ModelSwitchTrigger.test.tsx; `web/panes/session/`: Session.recovery.test.tsx; `web/panes/session/composer/`: Composer.integration.test.tsx, Composer.submit.test.tsx, Composer.slash.test.tsx |
| WB-06c | `web-session-rest-composer-1` 12, 13, 15; `web-session-rest-composer-2` 13; `web-stores-2` 9, 16 | -425 | `web/panes/session/composer/askDock/`: AskDock.test.tsx; `web/panes/session/chrome/`: SessionChrome.test.tsx, TasksPanel.test.tsx, DetailsPanel.test.tsx, SessionAboutParts.test.tsx; `web/stores/`: threads.sessionActions.test.ts, threads.stopCancellation.test.ts, threads.notificationRouting.test.ts |
| WB-06d | `web-stores-2` 8, 15, 10 | -365 | `web/stores/`: threads.readOnlyRequests.test.ts, threads.sessionActions.test.ts, threads.stopDurability.test.ts, threads.stopRetry.test.ts |

#### WB-07. Duplicate scenarios: settings, spawn, widgets

Lane 16. Net -1,587 over 4 PRs. Risk: medium. Gate: none. Depends on: WB-02.

- **Steps:** Recipe F. **Do not delete** ProviderConnection 2127 until 2401 names the saved-access Close button. Do not claim the guard at `spawnDefaults.ts:161` as proved; no test can catch it. Largest pieces: usePluginPreview and useSpawnSlashCatalog suites re-test one shared read hook; Five ProviderConnection tests duplicate or are contained in a neighbor; MCP section tests replay their own add and remove flows.
- **Proof:** Attach on select, skip the provider check on remote `/model`, drop client or cwd from scope comparison, drop footer forwarding in Sheet, remove the refresh from each MCP save path.
- **Docs:** files that name these tests: `docs/design/onboarding/verification.md`, `docs/product/friction.md`, `test/scenarios/spawn-stale-model-cleared.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-07a | `web-settings-spawn-panes-1` 2, 7, 18, 19 | -402 | `web/panes/settings/sections/`: hosts.test.tsx, agentsDoc.test.tsx, agentsDocHostScope.test.tsx; `web/panes/settings/sections/credentials/`: ProviderConnection.test.tsx; `web/panes/settings/sections/launchShared/`: LaunchConfigForm.edge.test.tsx |
| WB-07b | `web-settings-spawn-panes-2` 4; `web-widgets-dev-e2e-rest` 7 | -430 | `web/widgets/sheet/`: sheet.test.tsx; `web/panes/spawn/`: usePluginPreview.test.tsx, useSpawnSlashCatalog.test.ts; `web/widgets/dialog/`: dialog.test.tsx; `appwire-client/typescript/`: scopedHostRead.test.ts |
| WB-07c | `web-settings-spawn-panes-2` 5, 6, 9 | -410 | `web/panes/settings/sections/`: mcp.test.tsx, mcpHostScope.test.tsx; `web/panes/spawn/`: Spawn.remoteHost.test.tsx, spawnDefaults.test.ts, Spawn.hostSwitch.test.tsx, Spawn.submit.test.tsx |
| WB-07d | `web-settings-spawn-panes-2` 12, 18; `web-widgets-dev-e2e-rest` 6 | -345 | `web/panes/spawn/`: AdvancedOptions.edge.test.tsx, AdvancedOptions.test.tsx; `web/panes/welcome/`: Welcome.test.tsx, welcome.overflow.test.tsx; `web/widgets/hovercard/`: hovercard.test.tsx, useFloatingLabel.test.tsx; `web/widgets/tooltip/`: tooltip.test.tsx |

#### WB-08. Model, thread and workspace fixtures

Lane 16. Net -1,100 over 4 PRs. Risk: low. Gate: none. Depends on: WB-04 *(historical CL-09 prerequisite superseded by #9682; scope `ThreadModel` and capability fixture unification to `web/`)*.

- **Steps:** Recipe K. Largest pieces: Full ThreadModel literals and the scroll harness are copied across files; The 37-line ThreadModel fixture is copied at least 12 times; Three byte-identical ThreadModel builders in palette tests, nine across the frontend.
- **Proof:** No test names change.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/component-reuse-unfixed-findings-2026-11.md`, `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-08a (2 PRs, split by file) | `web-transcript-pane-1` 4 | -600 | `web/panes/session/transcript/flow/`: useTranscriptScroll.collapse.test.ts, useSeenDivider.test.ts, useTranscriptScroll.edge.test.ts |
| WB-08b | `web-transcript-pane-2` 18; `web-session-rest-composer-2` 15; `web-session-rest-composer-1` 4; `web-shell-2` 4; `web-shell-1` 19, 20 | -360 | `web/`: threadTestUtils.ts; `web/panes/session/chrome/`: DetailsPanel.test.tsx, ModelSwitch.test.tsx, NotesPanel.test.tsx, StatusRow.test.tsx, TasksPanel.test.tsx; `web/panes/session/transcript/`: useTranscript.test.ts; `web/panes/session/transcript/tools/`: sandboxEscalation.test.tsx (+29 more) |
| WB-08c | `web-shell-2` 5 | -140 | `web/shell/`: workspace.test.ts, paneRestore.test.ts, seatMappingLifecycle.test.ts, paneActions.test.ts, sessionCycle.test.ts, paneRegistry.test.ts |

#### WB-09. Suite installers

Lane 16. Net -3,005 over 8 PRs. Risk: medium-high. Gate: none. Depends on: WB-05, WB-06, WB-08.

- **Steps:** Recipe K. Four PRs: Session, Composer, threads stores, AppShell. Add `renderSession`, `acceptTurnStart` and `emitHistoryUpdated` adoption with the matching suite. **Care:** converge drifted hooks on the full reset. Keep the membership release in `threads.test.ts` local. Convert `() => false` pumps before unifying `flushUntil`. Largest pieces: The same five-line Session render block is written out 163 times; Seven Session files and seven Composer files carry byte-identical lifecycle hooks, with drifted variants beside them; Session.resume redeclares its routed session nine times and its scripted hub four times.
- **Proof:** Seed one mutation per suite: the same tests fail before and after.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/product/friction.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-09a | `web-session-rest-composer-1` 5, 23; `web-session-rest-composer-2` 8; `web-stores-1` 9; `web-stores-2` 5 | -420 | `web/panes/session/composer/`: Composer.integration.test.tsx, Composer.submit.test.tsx, Composer.liveCapabilities.test.tsx, composerTestUtils.tsx, Composer.attachments.test.tsx; `web/stores/`: threads.test.ts; `web/panes/session/chrome/`: SessionChrome.test.tsx, SessionChrome.edge.test.tsx (+18 more) |
| WB-09b | `web-session-rest-composer-1` 6 | -420 | `web/panes/session/`: Session.states.test.tsx, Session.resume.test.tsx, Session.recovery.test.tsx, Session.transcript.test.tsx; `web/panes/session/composer/`: Composer.controls.test.tsx, Composer.submit.test.tsx, Composer.liveCapabilities.test.tsx |
| WB-09c | `web-session-rest-composer-1` 7 | -400 | `web/panes/session/`: Session.states.test.tsx, Session.transcript.test.tsx, Session.resume.test.tsx, Session.recovery.test.tsx |
| WB-09d | `web-session-rest-composer-1` 8; `web-shell-2` 20 | -440 | `web/panes/session/`: Session.resume.test.tsx; `web/shell/rail/`: Rail.test.tsx, RailHost.test.tsx; `web/panes/session/testing/`: mobileViewport.ts; `web/shell/`: appShellTestUtils.tsx |
| WB-09e | `web-session-rest-composer-1` 18; `web-shell-1` 12 | -405 | `web/shell/mobile/`: StackHost.test.tsx; `web/panes/session/`: Session.states.test.tsx; `web/`: threadTestUtils.ts |
| WB-09f | `web-stores-2` 4; `web-shell-1` 17 | -450 | `web/shell/`: AppShell.routing.test.tsx; `web/stores/`: threads.stopRetry.test.ts, threads.stopCancellation.test.ts, threads.sendResumes.test.ts, threads.resumeFences.test.ts, threads.sessionActions.test.ts, threads.stopDurability.test.ts, threads.test.ts (+6 more) |
| WB-09g | `web-shell-1` 9 | -360 | `web/shell/`: AppShell.clientLifecycle.test.tsx, AppShell.liveNavigation.test.tsx, AppShell.shortcuts.test.tsx, AppShell.attentionNavigation.test.tsx, appShellTestUtils.tsx |
| WB-09h | `web-shell-1` 18 | -110 | `web/panes/session/testing/`: mobileViewport.ts; `web/shell/`: appShellTestUtils.tsx, AppShell.shortcuts.test.tsx, DockHost.test.tsx; `web/shell/holdhints/`: HoldHints.test.tsx; `web/shell/cheatsheet/`: CheatsheetOverlay.test.tsx; `web/shell/mobile/`: StackHost.test.tsx |

#### WB-10. Store staging and tables

Lane 16. Net -2,150 over 6 PRs. Risk: medium. Gate: none. Depends on: WB-09.

- **Steps:** Recipe F. Largest pieces: About 100 hand-rolled deferred promises where a kit exists; The wedged-storage send ladder is pasted 36 times across stopRetry and stopDurability; Resume-retry tests in stopRetry repeat their staging and deserve their own file.
- **Proof:** Make Promote eligible for the fallback, then drop Drain from it; one named row fails each time. Swap the first two rejection-reason fallbacks.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/decisions.md`, `docs/web-ui/design-system.md`.
- **Shares test files with other lanes:** CL-36.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-10a | `web-session-rest-composer-1` 9; `web-session-rest-composer-2` 6, 7, 16; `web-settings-spawn-panes-2` 3 | -450 | `web/panes/session/composer/queue/`: pendingTurnsStore.test.ts, pendingTurnsStore.edge.test.ts; `web/panes/session/`: Session.resume.test.tsx; `web/panes/session/composer/`: composerTestUtils.tsx, sourceState.test.ts; `web/panes/session/composer/attachments/`: useAttachments.test.ts; `web/panes/spawn/`: Spawn.submit.test.tsx; `web/panes/session/testing/`: imageEncoding.ts (+2 more) |
| WB-10b | `web-session-rest-composer-2` 14; `web-stores-1` 5, 16, 17 | -380 | `web/stores/`: mutationDispatcher.test.ts, mutationOutboxIndexedDB.cancel.test.ts, mutationOutbox.test.ts, mutationOutboxIndexedDB.displayedRef.test.ts, mutationOutboxIndexedDB.promoteRetire.test.ts; `web/panes/session/composer/askDock/`: AskDock.test.tsx, askDockStore.test.ts, askDockTestUtils.ts (+3 more) |
| WB-10c | `web-stores-1` 8, 18 | -420 | `web/stores/`: prefs.test.ts, extensions.test.ts, hubUpdate.test.ts, daemonResidents.test.ts, keybindings.test.ts |
| WB-10d | `web-stores-2` 2, 14 | -370 | `web/stores/`: threads.stopRetry.test.ts, threads.stopDurability.test.ts |
| WB-10e | `web-stores-2` 3, 12, 13 | -410 | `web/stores/`: threads.sendResumes.test.ts, threads.resumeFences.test.ts, threads.stopRetry.test.ts, threadsStopDurabilityTestUtils.ts |
| WB-10f | `web-stores-2` 19 | -120 | `web/stores/`: threads.test.ts, threads.stopDurability.test.ts, threads.outlineCache.test.ts |

#### WB-11. Menu, virtual list and widget stubs

Lane 16. Net -2,675 over 7 PRs. Risk: medium-high. Gate: none. Depends on: WB-02.

- **Steps:** Recipe F. First PR converts menu tests in place and removes none. Second PR moves whole tests into rail/dismissal, viewport, popup layout, keyboard and popout files. Largest pieces: Copied browser geometry makes menu.test.tsx 7,315 lines; Seven virtual list tests rebuild the scene helper by hand; LoadOlderRow repeats its JSX, and callback-capturing ResizeObserver stubs are redefined per file.
- **Proof:** Seed "layout change never dismisses" and "every correction dismisses"; the same named tests fail before and after conversion. Leave virtual list 3048 and menu's per-element observer (3530) alone.
- **Docs:** files that name these tests: `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`, `test/scenarios/lazy-transcript-loading.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-11a | `web-transcript-pane-1` 18; `web-widgets-dev-e2e-rest` 10, 14, 15 | -355 | `web/panes/session/transcript/flow/`: LoadOlderRow.test.tsx, FlowOverlay.test.tsx, useTranscriptScroll.test.ts; `web/widgets/tooltip/`: tooltip.test.tsx; `web/widgets/focusscope/`: focusscope.test.tsx; `web/widgets/markdown/`: streaming.test.ts; `cmd/evener-hub/frontend/scripts/`: package-test-files.test.mjs; `web/`: testFlushScopeHygiene.test.ts (+9 more) |
| WB-11b (5 PRs, split by file) | `web-widgets-dev-e2e-rest` 1 | -1,900 | `web/widgets/menu/`: menu.test.tsx |
| WB-11c | `web-widgets-dev-e2e-rest` 4 | -420 | `web/widgets/virtuallist/`: virtuallist.test.tsx |

#### WB-12. Scroll hook and transcript body

Lane 16. Net -2,520 over 6 PRs. Risk: medium-high. Gate: none. Depends on: WB-06.

- **Steps:** Recipe F. Split `useTranscriptScroll`, `TranscriptBody` and `transcriptAnchors` by topic with moves only, then adopt the harness, then fold. These three split first because their `describe` blocks already match topics and little is deleted. Largest pieces: useTranscriptScroll.test.ts is 6,556 lines, about a fifth of it mount boilerplate; transcriptAnchors.test.tsx repeats its mount scaffold and exceeds the topic-file size guide; Reader-gesture tests are one matrix written long-hand.
- **Proof:** Flip each branch in `useReaderGestures.ts`; invert the rect comparison, then the range fallback; disable prepend correction per group kind.
- **Docs:** files that name these tests: `docs/web-ui/parity/contracts-transcript-scroll-liveness.md`, `test/scenarios/lazy-transcript-loading.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-12a | `web-transcript-pane-1` 1 | -500 | `web/panes/session/transcript/flow/`: useTranscriptScroll.test.ts |
| WB-12b | `web-transcript-pane-1` 2, 5, 6, 7, 9 | -440 | `web/panes/session/transcript/flow/`: useTranscriptScroll.test.ts, useTranscriptScroll.ts, viewAnchor.test.ts; `web/panes/session/transcript/`: TranscriptBody.test.tsx |
| WB-12c | `web-transcript-pane-1` 8, 11, 12, 14, 15, 22 | -380 | `web/panes/session/transcript/`: TranscriptBody.test.tsx, ToolCallItem.test.tsx; `web/panes/session/transcript/messages/`: ThinkBlock.test.tsx |
| WB-12d | `web-transcript-pane-1` 16, 20, 21 | -380 | `web/panes/session/transcript/messages/`: ThinkBlock.test.tsx, NotificationCard.test.tsx; `web/panes/session/transcript/`: TranscriptBody.hydration.test.tsx, TranscriptDelegateAuthority.test.tsx, EntityRef.test.tsx, entityView.testFixture.ts |
| WB-12e | `web-transcript-pane-1` 23; `web-transcript-pane-2` 6, 22 | -370 | `web/panes/session/transcript/`: useTranscript.test.ts, transcriptRows.test.ts; `web/panes/session/transcript/flow/`: scrollMetrics.test.ts, liveness.test.ts, useSeenDivider.test.ts; `web/panes/session/transcript/messages/`: PendingRowStack.test.tsx |
| WB-12f | `web-transcript-pane-2` 1 | -450 | `web/panes/session/transcript/`: transcriptAnchors.test.tsx |

#### WB-13. Tool rows

Lane 16. Net -2,320 over 6 PRs. Risk: medium. Gate: none. Depends on: WB-06.

- **Steps:** Recipe F. Add `toolTestUtils.tsx` first. Largest pieces: jobWatch.test.tsx is one long-hand test per review comment; taskCard.test.tsx is five tables written out as 72 tests, with class-name checks; toolRowGrammar.test.tsx writes a small state table as about 20 separate tests.
- **Proof:** Every input stays as a named row. Leak the raw end reason; compare stamps as strings; change `startsWith` to `includes`; map `command_killed` to unknown.
- **Docs:** files that name these tests: `docs/web-ui/decisions.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-13a (2 PRs, split by file) | `web-transcript-pane-2` 2 | -600 | `web/panes/session/transcript/tools/`: jobWatch.test.tsx |
| WB-13b | `web-transcript-pane-2` 3, 16 | -420 | `web/panes/session/transcript/`: toolRowGrammar.test.tsx; `web/panes/session/transcript/tools/`: displayHtml.test.tsx |
| WB-13c | `web-transcript-pane-2` 7, 9 | -420 | `web/panes/session/transcript/tools/`: subagentModule.test.tsx, jobTools.test.tsx, jobTools.edge.test.tsx, subagentModuleStore.edge.test.ts |
| WB-13d | `web-transcript-pane-2` 8, 23 | -450 | `web/panes/session/transcript/tools/`: taskCard.test.tsx, compactContext.test.tsx, editTools.test.tsx, webTools.test.tsx |
| WB-13e | `web-transcript-pane-2` 10, 17 | -430 | `web/panes/session/transcript/tools/`: sandboxEscalation.test.tsx, editTools.test.tsx, compactContext.test.tsx, notesTools.test.tsx, readTranscript.test.tsx |

#### WB-14. Rail, palette and shell tables

Lane 16. Net -1,470 over 4 PRs. Risk: medium. Gate: none. Depends on: WB-05, XT-01.

- **Steps:** Recipe F. **Care:** `locationResource` uses `rawResource`, while the hand-written literals use `resource()`, which attaches a graph. Change the builder before adopting it. Largest pieces: needsYouActions.test.ts re-scripts the navigation client 29 times and repeats held-Next cases; The palette mount block is pasted 96 times across three files; Rail tests hand-write navigation resource literals the file already has builders for.
- **Proof:** Drop each identity check in the needs-you controller, together with its paired cancel.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`, `test/scenarios/sidebar-expand-survives-live-resync.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-14a | `web-shell-1` 3 | -480 | `web/shell/`: needsYouActions.test.ts |
| WB-14b | `web-shell-1` 23; `web-shell-2` 2 | -370 | `web/shell/rail/`: Rail.test.tsx; `web/shell/activitybar/`: activityRows.test.tsx; `web/shell/`: PaneTab.test.tsx; `web/shell/mobile/`: StackHost.test.tsx |
| WB-14c | `web-shell-2` 3 | -420 | `web/shell/palette/`: paletteTestUtils.tsx, CommandPalette.test.tsx, CommandPalette.edge.test.tsx |
| WB-14d | `web-shell-2` 19, 21 | -200 | `web/shell/`: routing.test.ts, needsYouTestUtils.ts; `web/shell/rail/`: Rail.test.tsx, RailRow.test.tsx, Rail.liveBands.test.tsx, PinSectionPicker.test.tsx; `web/shell/sessionMenu/`: SessionMenu.edge.test.tsx; `web/shell/palette/`: CommandPalette.test.tsx (+3 more) |

#### WB-15. Session and Composer tables

Lane 16. Net -985 over 3 PRs. Risk: medium. Gate: none. Depends on: WB-09.

- **Steps:** Recipe F. Largest pieces: The real-renderer Find harness is copied into four files; Session.transcript live-edge families should be tables; NotesPanel save-queue tests hand-roll the same gate and edit steps ten times.
- **Proof:** Drop the read-only gate per status; arm no obligation for one status; let `/clear` bypass the fence.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-15a | `web-session-rest-composer-1` 10, 16, 17, 20 | -420 | `web/panes/session/`: Session.transcript.test.tsx, NextNeedsYou.test.tsx; `web/panes/session/composer/`: Composer.controls.test.tsx, Composer.integration.test.tsx; `web/panes/session/chrome/`: ActivityWatchDetail.test.tsx |
| WB-15b | `web-session-rest-composer-1` 19; `web-session-rest-composer-2` 4 | -375 | `web/panes/session/chrome/`: NotesPanel.test.tsx; `web/stores/`: threadsSessionActionsTestUtils.ts; `web/panes/session/find/`: findToolCalls.test.tsx, findThoughtsActions.test.tsx, findSystemNotices.test.tsx, findSteersMemory.test.tsx, findMarks.test.ts |
| WB-15c | `web-session-rest-composer-2` 9, 10 | -190 | `web/panes/session/composer/`: Composer.test.tsx, Composer.resume.test.tsx |

#### WB-16. Settings and Spawn kits

Lane 16. Net -2,207 over 5 PRs. Risk: medium. Gate: none. Depends on: WB-07.

- **Steps:** Recipe F. Largest pieces: The Spawn kit lacks the four steps its suites repeat most; Same-shape Spawn tests should be tables; hosts.test.tsx repeats its render and dialog-opening steps.
- **Proof:** Seed a wrong cwd and a dropped source in start params; send one remote write to the controller; omit the fingerprint per action.
- **Docs:** files that name these tests: `docs/design/onboarding/verification.md`, `docs/developing-evener/testing.md`, `docs/product/friction.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-16a | `web-settings-spawn-panes-1` 1, 5, 16, 20 | -450 | `web/panes/settings/sections/`: hosts.test.tsx, keybindings.test.tsx; `web/panes/settings/sections/credentials/`: ProviderConnection.test.tsx, credentialsTestUtils.ts; `web/stores/`: hostsTestUtils.ts; `web/panes/schedules/`: useSchedules.test.ts, JobRow.test.tsx, SchedulesPane.test.tsx (+3 more) |
| WB-16b | `web-settings-spawn-panes-1` 6, 13, 15, 21 | -442 | `web/panes/settings/sections/credentials/`: CredentialsSection.test.tsx, InstanceSheet.test.tsx, InstanceRow.test.tsx, InstanceSheet.wire.test.tsx; `web/panes/settings/sections/`: hosts.test.tsx; `appwire-client/typescript/`: hostDiagnostic.test.ts; `web/panes/doc/`: DocPane.test.tsx |
| WB-16c | `web-settings-spawn-panes-1` 17; `web-settings-spawn-panes-2` 2, 7, 20 | -450 | `web/panes/spawn/`: Spawn.hostSwitch.test.tsx, Spawn.instanceAvailability.test.tsx, Spawn.remoteHost.test.tsx, Spawn.modelDefaults.test.tsx, spawnTestUtils.tsx; `web/panes/settings/`: sections.test.ts, SettingsNav.test.tsx; `web/panes/settings/sections/`: transcript.test.tsx (+1 more) |
| WB-16d | `web-settings-spawn-panes-2` 1 | -440 | `web/panes/spawn/`: Spawn.remoteHost.test.tsx, spawnTestUtils.tsx, Spawn.instanceAvailability.test.tsx, Spawn.hostSwitch.test.tsx |
| WB-16e | `web-settings-spawn-panes-2` 8, 10, 11, 19, 21 | -425 | `web/panes/settings/sections/`: mcpOAuth.test.tsx, mcpHostScope.test.tsx; `web/panes/spawn/`: Spawn.connection.test.tsx; `web/panes/settings/sections/marketplacesPlugins/`: index.test.tsx, MarketplaceSheet.test.tsx; `web/panes/zoom/`: ActivityPeek.test.tsx, Zoom.test.tsx, actions.test.ts |

#### WB-17. Copy, class and DOM-shape oracles

Lane 16. Net -1,155 over 3 PRs. Risk: medium. Gate: Decision: State attributes on web components (only checks that need an attribute; pure styling deletions start now). Depends on: WB-05 to WB-07.

- **Steps:** Recipe F. Delete pure styling checks now. Checks that need an attribute wait for the state-attributes question, and formatter text waits for the formatter question. Largest pieces: Tests assert styling, DOM shape and absent past UI; Class-name checks stand in for behavior in about 30 widget tests; Assertions on CSS classes, DOM shape and component source text.
- **Proof:** Map `failed` to neutral in `stateFamily`; swap parent-scroll ownership; throw a plain `Error` from the stop fence.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/design/onboarding/verification.md`, `docs/developing-evener/testing.md`, `docs/product/friction.md`, `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-17a | `web-transcript-pane-1` 17, 19; `web-transcript-pane-2` 19, 21; `web-session-rest-composer-1` 14; `web-session-rest-composer-2` 19; `web-settings-spawn-panes-1` 8; `web-settings-spawn-panes-2` 15; `web-stores-2` 7 | -445 | `web/panes/settings/sections/`: hosts.test.tsx; `web/panes/session/transcript/messages/`: UserMessageItem.test.tsx, ThinkBlock.test.tsx; `web/panes/session/transcript/flow/`: LivenessLine.test.tsx; `web/panes/session/composer/`: Composer.controls.test.tsx; `web/panes/spawn/`: Spawn.hostSwitch.test.tsx; `web/panes/session/transcript/tools/`: taskCheck.test.tsx; `web/panes/session/chrome/`: ModelSwitchTrigger.test.tsx (+23 more) |
| WB-17b | `web-session-rest-composer-2` 18; `web-settings-spawn-panes-2` 13; `web-stores-1` 12; `web-shell-1` 21, 22; `web-shell-2` 13 | -410 | `web/panes/spawn/`: Spawn.test.tsx, MobileSettingRows.test.tsx, PluginSelectionPanel.test.tsx; `web/panes/session/composer/`: Composer.slash.test.tsx; `web/panes/welcome/`: Welcome.test.tsx; `web/stores/`: hostOps.test.ts; `web/shell/`: ConnectionBanner.test.tsx; `web/shell/mobile/`: StackHost.test.tsx (+17 more) |
| WB-17c | `web-shell-2` 12; `web-widgets-dev-e2e-rest` 8 | -300 | `web/shell/rail/`: Rail.test.tsx, RailHost.test.tsx, RailRow.test.tsx; `web/widgets/statusdot/`: statusdot.test.tsx; `web/shell/sessionMenu/`: SessionMenu.test.tsx; `web/widgets/card/`: card.test.tsx; `web/widgets/diffblock/`: diffblock.test.tsx; `web/widgets/segmentedcontrol/`: segmentedcontrol.test.tsx (+3 more) |

#### XL-04. Package tests for ask-dock rules

Lane 16. Net -60 over 1 PR. Risk: medium. Gate: none. Depends on: WB-10.

- **Steps:** Recipe F. Add the package tests first, then trim the web copies.
- **Proof:** Break auto-advance in the package: the new package test fails.
- **Shares test files with other lanes:** CL-25.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-04 | `x-cross-layer-duplication` 5 | -60 | `web/panes/session/composer/askDock/`: askDockStore.test.ts; `appwire-client/typescript/`: askDock.ts, askDock.test.ts |

#### XL-06. Web host settings and image markers

Lane 16. Net -195 over 1 PR. Risk: medium. Gate: none. Depends on: WB-16.

- **Steps:** Recipe F. The store keeps the matrix. The rendered section keeps one row per control. Largest pieces: Host settings section re-runs the hostOps store matrix through rendering; Image marker translation is repeated at both web send paths.
- **Proof:** Break one `hostOps` transition: the store test fails. Drop marker translation on one send path: its wiring test fails.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XL-06 | `x-cross-layer-duplication` 14, 18 | -195 | `web/panes/settings/sections/`: hosts.test.tsx; `web/stores/`: hostOps.test.ts, threads.sessionActions.test.ts; `appwire-client/typescript/`: attachmentMarkers.test.ts; `web/panes/spawn/`: startThread.test.ts |

#### XT-02. Generation echo, connection reset and storage installs

Lane 16. Net -290 over 1 PR. Risk: low. Gate: none. Depends on: WB-09.

- **Steps:** Recipe K. Pilot the storage change on five files before the other 88. Remove the stale instruction from `testing.md`. Largest pieces: 93 web files install MemoryStorage although each file already has its own window; Tests echo requestGeneration by hand although FakeClient stamps it, and the doc still requires it; Connection store is reset by hand and leaves features behind.
- **Proof:** Disable the stale-read discard: an overlapping-read test fails.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/keybindings.md`, `mobile-native/modules/evener-voice/README.md`.
- **Shares test files with other lanes:** XT-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| XT-02 | `x-ts-swift-test-kits` 8, 11, 9 | -290 | `docs/developing-evener/`: testing.md; `appwire-client/typescript/testing/`: fakeClient.ts; `web/stores/`: threadsSessionActionsTestUtils.ts, threads.backgroundOwners.test.ts; `web/panes/doc/`: DocPane.test.tsx; `web/`: storageTestUtils.ts, testSetup.ts; `web/panes/settings/sections/`: inrepoHostScope.test.tsx (+8 more) |

### Wave 1, lane 17: Native

#### CL-11. Native mock defaults

Lane 17. Net -470 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. First delete the 36 redundant safe-area mocks, then move the plain forms of the others. Largest pieces: Per-file module mocks repeat the vitest setup file; Native mocks the setup file and testkit already provide are written again; Small mocks and helpers copied across the slice.
- **Proof:** Full native run; suites with distinct mocks keep them.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/product/friction.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `test/scenarios/native-mermaid-on-device.md`.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-11a | `native-rest-1` 14; `native-rest-3` 20; `native-session-conversation-2` 5 | -339 | `mobile-native/src/`: vitestSetup.ts, TimelineItem.test.tsx, MarketplaceBrowser.removal.test.tsx, ProviderSignInSheet.test.tsx, ProjectsScreen.test.tsx, KeybindingPreferencesScreen.render.test.tsx; `mobile-native/src/subagents/`: ActivityScreen.test.tsx, activityHistory.test.tsx (+26 more) |
| CL-11b | `native-rest-2` 11 | -131 | `mobile-native/src/hub/`: ProvidersPage.recovery.test.tsx, ProvidersPage.test.tsx, PluginsPage.test.tsx, PluginsPage.installed.test.tsx, PluginsPage.connection.test.tsx, HubDetailsPage.test.tsx, MarketplacePage.test.tsx; `mobile-native/src/`: vitestSetup.ts (+7 more) |

#### CL-12. Native query and platform helpers

Lane 17. Net -145 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Largest pieces: Style and tree query helpers are copied between component suites; Platform.OS is reassigned by hand at six sites.
- **Proof:** Inventory unchanged.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-12 | `native-rest-1` 15, 24 | -145 | `mobile-native/src/board/`: BoardScreen.test.tsx, BoardRow.test.tsx, SearchResults.test.tsx, RowMenu.test.tsx, PinnedSections.test.tsx, BoardNotices.test.tsx, ProjectTreeRow.test.tsx; `mobile-native/src/`: TimelineItem.test.tsx (+2 more) |

#### CL-13. Native mutation kit; storage and deferred adoption

Lane 17. Net -580 over 2 PRs. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. Keep `readerPosition:551`, whose storage must throw. Largest pieces: Mutation-runtime suites have no shared fixture and stop runtimes by hand; Hand-written promise holders instead of Promise.withResolvers; deferred() and the launch-hook probe are redefined locally.
- **Proof:** Inventory unchanged; drop the resume-fence mapping, and the moved case fails.
- **Docs:** files that name these tests: `docs/product/friction.md`.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-13a | `native-rest-2` 4; `native-session-conversation-2` 6, 23; `native-rest-3` 18 | -440 | `mobile-native/src/`: nativeMutationRuntime.test.ts, nativeMutationPendingRecovery.test.ts, readerPosition.test.ts, nativeMutationDispatch.test.ts; `mobile-native/src/session/`: sendAction.recovery.test.ts, nativeConversationSessions.test.tsx, sendAction.test.ts; `mobile-native/src/reader/`: ReaderScreen.test.tsx (+14 more) |
| CL-13b | `native-session-conversation-1` 10 | -140 | `mobile-native/src/`: ConversationScreen.readingAndRetry.test.tsx, ConversationScreen.notesAndBottomBar.test.tsx, sessionControls.test.ts |

#### CL-27. Port the twelve merge tests to a package table, then delete them

Lane 17. Net -460 over 1 PR. Risk: medium. Gate: none. Depends on: CL-04, CL-16.

- **Steps:** Recipe F. No current package test covers this branch.
- **Proof:** Revert each per-field rule in `turnHistoryMerge.ts`; its new row fails first.
- **Shares test files with other lanes:** CL-16.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-27 | `native-session-conversation-1` 4 | -460 | `mobile-native/src/conversation/state/`: conversation.retainedPageTurns.test.ts; `appwire-client/typescript/`: turnHistoryMerge.ts, turnHistoryMerge.test.ts |

#### CL-28. Native scheduler, binding and ownership tables

Lane 17. Net -1,190 over 3 PRs. Risk: medium. Gate: none. Depends on: CL-04.

- **Steps:** Recipe F. Three PRs. Largest pieces: Orphan and history comments, and review labels in describe names; Mutation ownership told several times; Scheduler and stale-binding scenarios repeated across files.
- **Proof:** Drop coalescing, stale-binding suppression, draft restore, pending clear, one at a time.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-28a | `native-session-conversation-1` 5 | -533 | `mobile-native/src/conversation/state/`: conversation.retainedPageTurns.test.ts, conversation.pageCaps.test.ts; `mobile-native/src/conversation/services/`: conversation.test.ts |
| CL-28b | `native-session-conversation-1` 8, 12, 11 | -360 | `mobile-native/src/conversation/state/`: conversation.drainScheduling.test.ts, conversation.rereadSnapshots.test.ts, conversation.rereadScheduling.test.ts, conversation.notifications.test.ts, conversationTestUtils.ts; `mobile-native/src/conversation/services/`: conversation.test.ts |
| CL-28c | `native-session-conversation-1` 9, 13 | -298 | `mobile-native/src/conversation/state/`: conversation.mutations.test.ts, conversation.test.ts, conversation.displayAndRebind.test.ts, conversation.drainScheduling.test.ts, conversationTestUtils.ts; `mobile-native/src/`: ConversationScreen.notesAndBottomBar.test.tsx |

#### CL-29. Service tables

Lane 17. Net -510 over 2 PRs. Risk: medium. Gate: none. Depends on: CL-04.

- **Steps:** Recipe F. The fail-closed table must open thread A first in every row. Largest pieces: Service suite clones that should be tables; Native test reads Go source text and matches its formatting.
- **Proof:** Remove each operation's guard; its row fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-29a | `native-session-conversation-1` 7 | -500 | `mobile-native/src/conversation/services/`: conversation.test.ts |
| CL-29b | `native-session-conversation-1` 16 | -10 | `mobile-native/src/conversation/services/`: conversation.test.ts |

#### CL-30. Screen suites onto the platform kit

Lane 17. Net -495 over 2 PRs. Risk: medium. Gate: none. Depends on: CL-11, CL-12.

- **Steps:** Recipe F. Check that a local `react-native` mock can win before moving `sheets` and `memoization`. Largest pieces: Three screen suites carry their own copy of the shared harness; MarkdownResponse.test.tsx carries a whole-screen ConversationScreen test and its mocks; Topics scattered across the screen and store files.
- **Proof:** Remove the row memo wrapper; `memoization` still fails.
- **Docs:** files that name these tests: `docs/specs/2026-10-09-session-activity-push-updates-design.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-30a | `native-session-conversation-1` 6, 17 | -405 | `mobile-native/src/`: ConversationScreen.readingAndRetry.test.tsx, ConversationScreen.notesAndBottomBar.test.tsx, ConversationScreen.sheets.test.tsx, ConversationScreen.memoization.test.tsx, ConversationScreen.recovery.test.tsx, conversationPlatform.testkit.tsx, conversationScreenHarnessTestUtils.tsx, ConversationScreen.send.test.tsx |
| CL-30b | `native-rest-1` 20 | -90 | `mobile-native/src/`: MarkdownResponse.test.tsx |

#### CL-31. `controlsWith` helper, then tables

Lane 17. Net -420 over 1 PR. Risk: medium. Gate: none. Depends on: CL-09.

- **Steps:** Recipe F. Largest pieces: sessionControls.test.ts spells out six to eight positional constructor arguments 62 times; sessionControls.test.ts repeats the same scenarios per setting instead of using tables; sessionFacts retirement scenarios are proved again at the store level, one with an identical title.
- **Proof:** Retire during a running turn; drop the second write's fence.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-31 | `native-session-conversation-2` 1, 2, 3 | -420 | `mobile-native/src/`: sessionControls.test.ts; `mobile-native/src/session/`: nativeConversationSessions.test.tsx |

#### CL-32. Reader, voice, find, history and activity folds

Lane 17. Net -942 over 3 PRs. Risk: medium. Gate: none. Depends on: CL-11, CL-13.

- **Steps:** Recipe F. Two or three PRs. Largest pieces: VoiceControls.test.tsx builds the whole native voice port six times; ReaderScreen and ReaderComments carry the same 200-line harness; useFindInSession.test.tsx repeats its rows and its hook arguments.
- **Proof:** Seeds per finding; inventory unchanged for harness-only PRs.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `mobile-native/modules/evener-voice/README.md`.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-32a | `native-session-conversation-2` 4, 8, 11, 13, 16, 17, 12, 19 | -445 | `mobile-native/src/session/`: sessionNotes.test.ts, trayLine.test.ts; `mobile-native/src/subagents/`: ActivityScreen.test.tsx, activityHistory.test.tsx; `mobile-native/src/reader/`: markdownFileReferences.test.ts, ReaderScreen.test.tsx, ReaderComments.test.tsx; `mobile-native/src/`: readerPosition.test.ts (+17 more) |
| CL-32b | `native-session-conversation-2` 9, 10, 18, 21 | -422 | `mobile-native/src/session/`: useFindInSession.test.tsx, useOlderHistory.test.tsx, nativeConversationSessions.test.tsx; `mobile-native/src/voice/`: VoiceControls.test.tsx, voiceClient.test.ts; `mobile-native/src/`: conversationScreenTestUtils.tsx |
| CL-32c | `native-session-conversation-2` 20 | -75 | `mobile-native/src/session/`: StepEvidence.test.tsx, transcriptRows.test.ts |

#### CL-33. Board: `mountBoard`, clones, then split by topic

Lane 17. Net -779 over 2 PRs. Risk: medium. Gate: none. Depends on: CL-11, CL-12.

- **Steps:** Recipe F. `mountBoard`, redundant unmounts, clones; then split by topic. Largest pieces: Board mount steps are copied through three BoardScreen suites; 156 tests end with an unmount the kit already performs; boardData and boardSearch repeat the same controller setup in nearly every test.
- **Proof:** Remove the active-hub check per action; ignore scope on screen (the folded 823 fails).

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-33a | `native-rest-1` 1, 3, 4, 5, 6 | -449 | `mobile-native/src/board/`: BoardScreen.rowActions.test.tsx, BoardScreen.test.tsx, BoardScreen.projects.test.tsx, SearchResults.test.tsx, boardData.test.ts |
| CL-33b | `native-rest-1` 2, 16, 17, 23 | -330 | `mobile-native/src/board/`: boardData.test.ts, SwipeRow.test.tsx, boardScreenHarnessTestUtils.tsx, BoardScreen.test.tsx, BoardScreen.projects.test.tsx, BoardScreen.rowActions.test.tsx; `mobile-native/src/`: renderNative.testkit.tsx, KeybindingPreferencesScreen.render.test.tsx (+10 more) |

#### CL-34. Connection display, demo hub, recovery panel, settings

Lane 17. Net -1,024 over 3 PRs. Risk: medium. Gate: none. Depends on: CL-11.

- **Steps:** Recipe F. One PR per file group. Largest pieces: connectionDisplay.test.ts is 1,072 lines of accreted single-sequence tests; demo-hub.test.ts repeats connect, try and close by hand; Demo fixture tests pin mockup counts and repeat rejections.
- **Proof:** Delete the `everReady` reset, the pairing gate, the trusted check, the generation bump.
- **Docs:** files that name these tests: `docs/product/friction.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-34a | `native-rest-1` 7, 8, 18, 10, 21, 22 | -431 | `mobile-native/src/`: connectionDisplay.test.ts, KeybindingPreferencesScreen.render.test.tsx, demo-hub.test.ts, NativePreferencesProvider.test.tsx, calmCopy.test.ts, allowFontScaling.test.ts; `mobile-native/src/alerts/`: holdingModal.test.ts; `mobile-native/modules/evener-voice/tools/wake-word/`: test_prepare.py (+1 more) |
| CL-34b | `native-rest-1` 9, 11, 12 | -353 | `mobile-native/src/`: MutationRecoveryPanel.test.tsx, demo-hub.test.ts, MarketplaceBrowser.removal.test.tsx |
| CL-34c | `native-rest-1` 13; `native-session-conversation-1` 14 | -240 | `mobile-native/src/dev/`: demoFleet.test.ts, demoSetup.test.ts; `mobile-native/src/`: HubSettingsScreen.reconnect.test.tsx, HubSettingsScreen.details.test.tsx, HubSettingsScreen.mcp.test.tsx |

#### CL-35. Marketplace fence, page mounts, restart recovery, fake timers

Lane 17. Net -735 over 2 PRs. Risk: medium. Gate: none. Depends on: CL-11.

- **Steps:** Recipe F. Largest pieces: Marketplace-removal fence is retold about 30 times; eight tests have stricter survivors; Providers and Plugins page tests mount and script flaps by hand; Restart recovery is tested at two levels, each with real one-second sleeps.
- **Proof:** One shared baseline for all names (945); do not report the add's answer (1675); treat any reconnect as success (`hubUpdates:101`).

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-35a | `native-rest-2` 1 | -440 | `mobile-native/src/hub/`: PluginsPage.test.tsx, PluginsPage.connection.test.tsx, PluginsPage.tsx |
| CL-35b | `native-rest-2` 5, 7, 9 | -295 | `mobile-native/src/hub/`: ProvidersPage.test.tsx, PluginsPage.test.tsx, HubHome.test.tsx, hubUpdates.test.ts, PluginsPage.connection.test.tsx, hubUpdates.ts, PluginsPage.installed.test.tsx; `appwire-client/typescript/state/`: refetchDebounce.ts |

#### CL-36. Outbox storage and draft tables

Lane 17. Net -410 over 1 PR. Risk: medium. Gate: none. Depends on: CL-13, CL-06.

- **Steps:** Recipe F. Largest pieces: Ten native storage tests repeat the shared conformance suite; Clone groups that fold into tables with every case kept; Test comments carry review history and stale line references.
- **Proof:** Drop the `onlyAttempted` guard; ignore an earlier blocked row; skip setup unwinding. Every persisted-state era stays as a row.
- **Docs:** files that name these tests: `docs/product/friction.md`.
- **Shares test files with other lanes:** WB-04, WB-10.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-36 | `native-rest-2` 2, 13, 3, 14, 12 | -410 | `mobile-native/src/`: mutationOutboxStorage.test.ts, draftRepository.test.ts, goalCommand.test.ts, mutationOutboxStorage.conformance.test.ts, nativeMutationRuntime.test.ts; `web/stores/`: mutationOutbox.test.ts; `mobile-native/src/hub/`: ProvidersPage.test.tsx; `appwire-client/typescript/testing/`: mutationOutboxStorageConformance.ts (+4 more) |

#### CL-37. Rows, question threads and presentation

Lane 17. Net -636 over 2 PRs. Risk: medium. Gate: none. Depends on: CL-09.

- **Steps:** Recipe F. Largest pieces: A 186-line guard forbids importing a directory that no longer exists; Presentation suites repeat inputs and re-prove Chat filtering; questionAnswers writes the same wire thread five times.
- **Proof:** Attachments emitted after the first member (strengthened 653); display bound applied to refs (653 in `questionAnswers`).
- **Docs:** files that name these tests: `docs/specs/2026-10-09-session-activity-push-updates-design.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-37a | `native-rest-3` 3, 14, 12, 21 | -450 | `mobile-native/src/`: projectedRows.test.ts, transcriptPresentation.test.ts, questionAnswers.test.ts, notificationRows.test.tsx, systemEventRows.test.tsx, subagentRows.test.tsx, transcriptDisplayLevels.test.ts, toolStepRows.test.tsx (+1 more) |
| CL-37b | `native-rest-3` 13 | -186 | `mobile-native/src/`: projectedRows.reachability.test.ts; `mobile-native/`: tsconfig.check.json, package.json |

#### CL-38. New session, sign-in, queued messages, navigation, draft backend

Lane 17. Net -1,035 over 3 PRs. Risk: medium. Gate: none. Depends on: CL-13.

- **Steps:** Recipe F. One PR per suite. Largest pieces: A hand-written draft backend has its own test suite; navigationPages rebuilds its loaded scene and drains a fixed number of microtasks; Two provider sign-in suites cover the same flow.
- **Proof:** Remove the debounce; re-arm polling after expiry; drop the thread and instance checks. Teardown order: flush, runtime, database.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/product/message-recovery.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-38a | `native-rest-3` 2, 7, 10, 4, 5 | -420 | `mobile-native/src/`: queuedMessageControls.render.test.tsx, providerSignIn.test.ts, queuedMessageControls.test.ts; `mobile-native/src/newSession/`: NewSessionForm.test.tsx, PluginChecklist.test.tsx, sheetPlugins.test.tsx; `mobile-native/src/outbox/`: outboxFlush.test.ts; `appwire-client/typescript/`: scopedHostRead.ts (+2 more) |
| CL-38b | `native-rest-3` 6, 11, 17, 15 | -365 | `mobile-native/src/`: navigationPages.test.ts, newSession.test.ts, providerSurface.test.ts, navigationReveal.test.ts, providerSignInTestUtils.ts, pinNavigation.test.ts; `appwire-client/typescript/testing/`: fakeClient.ts |
| CL-38c | `native-rest-3` 16, 19 | -250 | `mobile-native/src/`: navigationActions.test.ts, nativePreferenceDrafts.test.ts, draftBackend.testkit.ts; `docs/developing-evener/`: testing.md |

#### CL-39. Copy oracles where structured state already exists

Lane 17. Net -80 over 1 PR. Risk: medium. Gate: none. Depends on: nothing.

- **Steps:** Recipe F. Largest pieces: Displayed wording used as the oracle; Tests pin product copy; Hex design values and human-readable copy are used as oracles.
- **Proof:** Wording change passes, outcome swap fails.
- **Docs:** files that name these tests: `docs/product/friction.md`, `mobile-native/modules/evener-voice/README.md`.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-39 | `native-session-conversation-2` 15; `native-rest-1` 19; `native-rest-2` 8; `native-rest-3` 8; `native-session-conversation-1` 15 | -80 | `mobile-native/src/voice/`: VoiceControls.test.tsx; `mobile-native/src/hub/`: ProvidersPage.test.tsx; `mobile-native/src/`: MarkdownResponse.test.tsx, demo-hub.test.ts, TimelineItem.test.tsx, navigationActions.test.ts; `mobile-native/src/conversation/services/`: conversation.test.ts; `mobile-native/src/session/`: SessionInfoSheet.test.tsx (+23 more) |

#### CL-46. Native pixel assertions

Lane 17. Net -235 over 1 PR. Risk: medium. Gate: Decision: Native pixel assertions. Depends on: nothing.

- **Steps:** Recipe F. Keep touch targets, Dynamic Type, wrap rules and contrast. Delete padding, font size and colour pins. Largest pieces: Sheet and ui suites pin padding, font sizes and colours; Pixel, font and spacing assertions.
- **Proof:** Shrink a touch target, break Dynamic Type, wrap and contrast: kept tests fail.
- **Docs:** files that name these tests: `docs/design/mobile/2026-10-19-native-apple-design-verification.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.
- **Shares test files with other lanes:** CL-09.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-46 | `native-session-conversation-2` 14; `native-rest-3` 9 | -235 | `mobile-native/src/sheet/`: Grouped.test.tsx; `mobile-native/src/session/`: NotesSheet.test.tsx, SessionInfoSheet.test.tsx, SessionHeader.test.tsx, Composer.test.tsx; `mobile-native/src/reader/`: ReaderScreen.test.tsx, ReaderComments.test.tsx, ReviewSheet.test.tsx (+5 more) |

### Wave 1, lane 18: iOS

#### CL-14. Swift kits: fixtures, clock, waits, persistence

Lane 18. Net -215 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe K. pure moves (ios1-11) as one PR, then clock, waits, persistence, scope and dependency helpers. Largest pieces: Eight persistence fakes each re-wrap InMemoryPersistence for one hook; SteppedClock duplicates ManualClock, and PairingTestClock's sleeper wait ignores cancellation; HubScope over a BoardHarness is written out at 29 sites.
- **Proof:** Turn each persistence hook into a no-op; its suite fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-14 | `ios-swift-1` 11, 14, 15, 6, 7, 2, 5, 12 | -215 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/`: AppModelTests.swift, SessionNotificationTests.swift, AppTestSupport.swift, OfflineConversationTests.swift, BackgroundRefreshTests.swift, ConversationRefresherTests.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Board/`: BoardStoreTests.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Mutation/`: MutationOutboxStoreTests.swift (+32 more) |

#### CL-45. Prune or delete `TestSupportTests.swift`

Lane 18. Net -145 over 1 PR under Decision 13's recommendation (-189 historical total if Decision 13 deletes the whole file). Risk: medium. Gate: Decision: Harness self-tests. Depends on: CL-14.

- **Steps:** Recipe D, conditional on Decision 13. Under Decision 13's recommended outcome, keep the two timeout-backstop tests in `TestSupportTests.swift` — `eventuallyGivesUpAtItsBackstopAndReportsTheWaitThatFailed` and `untilGivesUpAtItsBackstopAndReportsAtItsCaller` — and delete the remaining 12 `eventually`, `until`, and `ManualClock` helper tests (-145 lines). Delete the entire file (-189 lines) only if Decision 13 rejects the backstop exception. Largest pieces: TestSupportTests tests test-only helpers.
- **Proof:** Under the recommended outcome, remove the backstop failure report from `eventually` and then from `until`: `eventuallyGivesUpAtItsBackstopAndReportsTheWaitThatFailed` and `untilGivesUpAtItsBackstopAndReportsAtItsCaller` fail respectively. (If Decision 13 deletes the whole file, record that only test-helper code was covered.)

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-45 | `ios-swift-2` 12 | -145 (-189 full delete) | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Support/`: TestSupportTests.swift |

#### CL-40. Refresher tests on `ManualClock`

Lane 18. Net -10 over 1 PR. Risk: medium. Gate: none. Depends on: CL-14.

- **Steps:** Recipe F. `settle()` alone is too weak a drain for the cache actor.
- **Proof:** Drop the clear hold; retry a failed history read.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-40 | `ios-swift-1` 1 | -10 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/`: ConversationRefresherTests.swift, AppTestSupport.swift; `ios/Packages/EvenerKit/Sources/EvenerCore/App/`: ConversationRefresher.swift; `ios/scripts/`: test-kit.sh |

#### CL-41. Launch, presentation and mutation helpers

Lane 18. Net -165 over 1 PR. Risk: medium. Gate: none. Depends on: CL-14.

- **Steps:** Recipe F. Largest pieces: LaunchStoreTests repeats its connect, make-store and shut-down fixture 77 times in one 2,109-line file; Mutation runtime and transcript presentation tests inline their two standard setups; Refused and uncertain start diagnostics are one two-row table.
- **Proof:** Drop the diagnostic at `LaunchStore.swift:1305`; test 1554 fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-41 | `ios-swift-1` 8, 9, 13 | -165 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Launch/`: LaunchStoreTests.swift, LaunchHarness.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/`: TranscriptPresentationTests.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Mutation/`: MutationRuntimeTests.swift |

#### CL-42. Transcript duplicates and builders; one benchmark switch; empty file

Lane 18. Net -112 over 1 PR. Risk: medium. Gate: none. Depends on: CL-14.

- **Steps:** Recipe F. Largest pieces: Watch and job notification frames are written out by hand; A Chat failed-hook test repeats one arm of a parameterized test; The omitted-arguments patch test is nearly covered by the table below it.
- **Proof:** Stop counting a failed hook; patch-delete returns zero.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-42 | `ios-swift-2` 5, 6, 7, 8, 9, 10, 18; `ios-swift-1` 16 | -112 | `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Transcript/`: NotificationRowFactsTests.swift, TranscriptBlockTests.swift, ActionStretchDemoTests.swift, TranscriptRowsTests.swift, SystemNoticeTests.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/Thread/`: ThreadStoreTests.swift; `ios/Packages/EvenerKit/Tests/EvenerMarkdownTests/`: StreamingTests.swift; `ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/`: ConversationRefreshBenchmark.swift (+5 more) |

#### CL-43. View test fixtures

Lane 18. Net -70 over 1 PR. Risk: medium. Gate: none. Depends on: CL-14.

- **Steps:** Recipe F. Largest pieces: Demo app setup is copied 12 times in 10 view-test files; Hosted-window setup and fixed-count run-loop pumps are copied across view tests.
- **Proof:** Inventory unchanged.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-43 | `ios-swift-2` 3, 4 | -70 | `ios/Packages/EvenerUI/Tests/EvenerViewTests/`: NotificationFindPassageTests.swift, ApprovalInViewTests.swift, OpenedStepTextTests.swift, TranscriptEndRoomTests.swift, CardButtonLayoutTests.swift, CompletionStripTests.swift, ErrorEventRowTests.swift, InlineToolDetailsTests.swift (+7 more) |

## Wave 2. Moves, splits and docs

Items marked **Needs design discussion** change package structure and wait for a talk with Jesse.

### Wave 2, lane 2: CI and gates

#### CI-13. Rebaseline the timing budget

Lane 2. Net +85 over 1 PR. Risk: low. Gate: none. Depends on: all deletions and folds.

- **Steps:** Recipe M. Last. Take rows from recent green CI runs, never from this workstation (ruling Q11). 39 packages have no row and `sshconn` is budgeted at 53 s for about 2 s of work. Replace the per-test warning list with a ten-slowest list.
- **Proof:** `scripts/gate/test-timing-budget.sh` on a recorded CI run: no missing row, and a doubled CPU row still fails.
- **Registries:** `testing-budget.json`, both maps.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CI-13 | `x-runtime` 14 | +85 | `./`: testing-budget.json; `docs/developing-evener/`: testing.md; `scripts/gate/`: test-timing-budget.sh |

#### MV-06. Tooling tests on their own CI runner (experiment)

Lane 2. Net +60 over 1 PR. Risk: low. Gate: none. Depends on: MV-05.

- **Steps:** Recipe M. Finding `package-boundaries-root-5`. Compare `hub:build` and `hub:shards` before and after. Drop it if they do not move.
- **Proof:** The shell list and the lane catalog agree, and the parts cover every root package once.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-06 | `package-boundaries-root` 5 | +60 | `scripts/gate/`: run-module-tests.sh; `cmd/evener-cilanes/`: lanes.go; `.github/workflows/`: ci.yml |

### Wave 2, lane 4: Agent core

#### AP-J1. Moves, renames, splits

Lane 4. Net -450 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: AP-G1 to AP-G12, LY-02.

- **Steps:** Recipe M. Largest pieces: The owned-job drain test file is over the 2,500-line cap; Every file carries a wave or lane label, and shared helpers live in topical files; orphan_test.go is 3,404 lines and mixes four topics.
- **Proof:** Empty inventory diff for moves. Renames change names only.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently`.
- **Docs:** files that name these tests: `docs/developing-evener/agentic-testing.md`, `docs/developing-evener/testing.md`, `docs/internals/llm-provider-config-and-launch.md`, `docs/product/friction.md`, `docs/research/2026-11-28-code-mode-rlm-design.md`.
- **Shares test files with other lanes:** LY-03, LY-02, LY-04, DOC-01, LY-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-J1 | `agent-session-tools-worktree` 3, 18; `agent-session-tools-exec` 12; `agent-session-tools-rest` 21; `agent-session-client-attention-ask-1` 21; `agent-session-goal-retirement-activity` 9; `agent-session-model-skill-memory-1` 1; `agent-session-model-skill-memory-2` 5; `agent-session-rest-1` 19; `agent-session-rest-2` 22; `agent-delegate-resource-attention` 4, 20; `agent-delegate-tree-rest-1` 21; `agent-delegate-tree-rest-2` 13; `agent-jobs-watch-transcript-2` 20; `agent-cov-fuzz-files` 14; `agent-root-rest-2` 21 | -450 | `agent/`: session_worktree_orphan_test, session_retirement_evidence_test, session_tools_hub_exhausted_stop_test, delegate_resource_supervision_test, delegate_runtime_covtest4_test, session_dod_definition_test, session_envctx_test, delegate_resource_create_test (+72 more) |

#### AP-J2. History comments (rider)

Lane 4. Net -260 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: rides with any AP item.

- **Steps:** Recipe M. Largest pieces: Comments and names carry review rounds, issue ids and CI run history; Issue numbers and fix history in test comments; Review rounds, issue numbers and spike history in comments.
- **Proof:** Comments only.
- **Registries:** `fuzz-targets.txt`, only if a target moves. Registered in these files: `FuzzSessionQueueLifecycleProgram`.
- **Docs:** files that name these tests: `docs/product/friction.md`, `docs/research/2026-11-28-code-mode-rlm-design.md`, `test/scenarios/job-watch-caller-notification-delivery.md`, `test/scenarios/job-watch-caller-send-no-deadlock.md`, `test/scenarios/job-watch-output-match-catchup.md`.
- **Shares test files with other lanes:** LY-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-J2 | `agent-session-tools-exec` 25; `agent-session-client-attention-ask-1` 22; `agent-session-client-attention-ask-2` 24; `agent-session-goal-retirement-activity` 26; `agent-session-rest-1` 24; `agent-jobs-watch-transcript-2` 21; `agent-cov-fuzz-files` 17; `agent-root-rest-1` 25 | -260 | `agent/`: transcript_tools_test, session_tools_jobs_watch_test, transcript_lookup_test, session_tools_shell_test, session_ask_test, cov_mcp_warning_flush_test, session_ask_fence_restore_test, session_client_mutation_fence_carry_test (+32 more) |

#### MV-01. Send the remaining misplaced agent tests home

Lane 4. Net 0 over 5 PRs. Risk: low. Gate: none. Depends on: AP-F1.

- **Steps:** Recipe M. Finding `package-boundaries-agent-1`. 124 tests share no helper with tests that stay. AP-F1 removes the `task`, `provider`, `plugin` and `transcript` twins first, so recount. One PR per target package.
- **Proof:** Union of both packages' inventories is unchanged. The target package's coverage does not drop.
- **Docs:** files that name these tests: `docs/design/plans/02-codex-compat-and-config-targets.md`, `test/scenarios/model-picker-recent-reflects-last-5-global.md`.
- **Shares test files with other lanes:** MV-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-01 (5 PRs, split by file) | `package-boundaries-agent` 1; `x-layout-naming` 11 | 0 | `agent/`: task_store_test; `cmd/evener-hub/`: app_rpc_thread_start_test, web_api_tree_test, spawn_test |

#### MV-03. Project naming becomes `agent/internal/projectname` (needs design discussion)

Lane 4. Net 0 over 3 PRs. Risk: low. Gate: Decision: Agent package extractions. Depends on: AP-G5.

- **Steps:** Recipe M. Finding `package-boundaries-agent-5`, the best supported extraction. Three PRs: split the resolver in place; move the path guard into `bucketref` and the shared fixtures; move about 1,670 lines with their own `TestMain`. Two test files split.
- **Proof:** All 28 tests move whole. No back-edge to `agent` in `go list -deps`.
- **Docs:** `docs/product/subsystems.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-03 (3 PRs, split by file) | `package-boundaries-agent` 5 | 0 | `agent/`: session_tools_find.go |

#### MV-09. Narrow the tool-call and transcript seams in place (needs design discussion)

Lane 4. Net 0 over 3 PRs. Risk: low. Gate: Decision: Agent package extractions. Depends on: AP-G5, AP-G6.

- **Steps:** Recipe M. Findings `package-boundaries-agent-2` and `-6`, in-place steps only: inject the four per-tool rules, inject the transcript opener, give the transcript tools their own `Deps`. Then recount. Ruling W2-03 keeps the transcript package out until its surface shrinks to about 20 names.
- **Proof:** Existing suites stay green. Break one injected refusal: its test fails.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-09 (3 PRs, split by file) | `package-boundaries-agent` 2, 6 | 0 | `agent/`: session_tool_repair.go, session_tool_args.go, transcript_read.go |

#### AP-F5. Move the memory-eval harnesses out of the default suite

Lane 4. Net -30 over 1 PR. Risk: low. Gate: Decision: Memory-eval harnesses. Depends on: nothing.

- **Steps:** Recipe M. Write those ordinary tests first. Only then tag the agent harness `eval` and move the CLI one to a tool package. Largest pieces: The opt-in memory harness carries an always-run test suite for itself; Memory-eval harness tests run in the default suite to support one opt-in live test.
- **Proof:** Child sandbox denial, a cancelled join and a crossed child boundary each fail an ordinary test.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestMemoryEvalIsolation`.
- **Docs:** files that name these tests: `docs/developing-evener/performance-profiling.md`, `docs/developing-evener/testing.md`.
- **Shares test files with other lanes:** LY-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-F5 | `agent-root-rest-1` 4; `evener-cli-1` 19 | -30 | `agent/`: memory_eval_test, memory_eval_live_test, memory_eval_support_test, session_tools_worktree_create_test; `cmd/evener/`: memharness_verify_test; `docs/developing-evener/`: agentic-testing.md; `./`: testing-budget.json, timingbudget_classes_test (+3 more) |

#### AP-K1. `t.Parallel` for the costly serial files

Lane 4. Net +966 in several PRs, one per file or subject. Risk: medium-high. Gate: none. Depends on: AP-J1.

- **Steps:** Recipe M. Go in order of measured serial cost: `delegate_resource_supervision` (24.0 s, 78 tests), `delegate_tree_reclaim` (6.9 s, 29), `delegate_resource_worktree` (6.7 s, 14), `transcript_tools` (6.6 s, 61, after jw2-4 removes its `t.Setenv` calls), `delegate_resource_runtime` (6.1 s, 42), `delegate_isolation_close` (5.6 s, 8), `session_quota_wait` (5.4 s, 32), `session_worktree_swap_scratch_unix` (5.4 s, 16). Stop when a file no longer moves the prefix. For the rest, add the line or a `Not parallel:` reason when the file is open anyway. Keep serial: anything reaching `shortenCloseCascadeBudget`, `hermeticInfraEnv`, `setRetirementReleaseFault`, `scanJobJournal` or another package variable. `ParentCloseDoesNotWaitForFailedInlineResult` has a one-second bound; fix that first. Largest pieces: About 295 serial tests reach no process-wide state and should be t.Parallel; 179 of 583 tests lack t.Parallel, nearly all with no stated reason; About a third of the tests are serial, mostly with no stated reason.
- **Proof:** Repeated race runs in CI per batch. One green run proves nothing here.
- **Registries:** `testing-budget.json` per-test ceilings, only if renamed or removed: `TestDelegateIdleRelease_TeardownsSameDepthMembersConcurrently`, `TestSessionActivityReportCaptureBudgetPreservesPageContinuation`, `TestSessionActivityWarmSummaryIssuesRespectResponseBudget`.
- **Docs:** files that name these tests: `docs/developing-evener/linting.md`, `docs/developing-evener/testing.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-10-skills-implementation-study.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`.
- **Shares test files with other lanes:** LY-03, DOC-01, LY-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| AP-K1 | `agent-session-tools-worktree` 20; `agent-session-client-attention-ask-1` 19; `agent-session-client-attention-ask-2` 10; `agent-session-goal-retirement-activity` 21; `agent-session-model-skill-memory-2` 24; `agent-session-rest-1` 10; `agent-session-rest-2` 7; `agent-delegate-resource-attention` 1; `agent-delegate-tree-rest-1` 23; `agent-delegate-tree-rest-2` 10; `agent-jobs-watch-transcript-1` 9 | +966 | `agent/`: session_skill_reload_test, session_skill_delivery_test, session_skill_reconcile_test, session_slash_command_test, session_attention_test, session_quota_wait_test, delegate_tree_controller_test; `docs/developing-evener/`: testing.md (+72 more) |

### Wave 2, lane 8: Hub root

#### HB-42. Topical splits

Lane 8. Net +130 over 8 PRs. Risk: low. Gate: none. Depends on: HB-17 to HB-41.

- **Steps:** Recipe M. Largest pieces: app_instances_test.go holds at least eight topics in 6,103 lines; thread_read is 4,717 lines over five topics; File names, test numbering and comments record history.
- **Proof:** Moves only. The diff of `scripts/ops/test-inventory.sh go <dir>` before and after is empty and goes in the PR description.
- **Docs:** files that name these tests: `docs/product/lifecycles.md`.
- **Shares test files with other lanes:** LY-03, DOC-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-42 (8 PRs, split by file) | `hub-app-host-a` 16; `hub-app-rpc` 2; `hub-app-rest` 2; `hub-root-rest-2` 9; `hub-internal-hubcore-appsource-2` 17; `hub-internal-hubcore-appsource-1` 20; `hub-internal-rest` 17; `hub-app-threads-relay-auth-1` 21 | +130 | `cmd/evener-hub/`: app_rpc_thread_read_test, app_instances_test, app_host_deploy_test, navigation_service_test, navigation_pacing_test; `cmd/evener-hub/internal/appsource/`: remote_hub_subscription_test, remote_hub_admin_test; `cmd/evener-hub/internal/hubcore/`: roster_test (+14 more) |

#### HB-43. History in comments (rider)

Lane 8. Net -260 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe M. Largest pieces: Orphaned doc comments contradict the tests under them, and history fills the rest; Test comments carry review rounds, PR numbers and spec section numbers; Comments carry review rounds, ticket codes and spec sections.
- **Proof:** No separate sweep. Fix comments in files another PR already edits. The eight orphaned doc comments in app-host-a-18 can go in any host PR.
- **Shares test files with other lanes:** DOC-02.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-43 | `hub-app-host-a` 18; `hub-app-threads-relay-auth-1` 22; `hub-app-threads-relay-auth-2` 24; `hub-root-rest-1` 19; `hub-internal-rest` 20 | -260 | `cmd/evener-hub/`: app_host_manage_update_test, app_force_stop_test, app_host_manage_test, app_host_deploy_e2e_test, app_relay_test, force_stop_deletion_ordering_test, force_stop_confirmed_stopped_cancellation_test, config_test (+21 more) |

#### HB-44. Parallel by default, after measurement

Lane 8. Net 0 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: a wall-against-CPU measurement.

- **Steps:** Recipe M. Largest pieces: Almost every test in the slice runs serially; Only 6 of 444 tests run in parallel; Almost the whole slice runs serially.
- **Proof:** Not scheduled. Measure shard wall time against CPU on a CI-class host first, convert one file, measure again.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/web-ui/parity/parity-m8-periphery.md`, `test/scenarios/shell-generated-image-path-inline.md`, `test/scenarios/unsafe-image-path-ignored.md`, `test/scenarios/web-goal-set-and-complete.md`.
- **Shares test files with other lanes:** LY-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| HB-44 | `hub-app-host-a` 22; `hub-app-rest` 16; `hub-app-rpc` 21; `hub-root-rest-1` 18; `hub-root-rest-2` 19 | 0 | `cmd/evener-hub/`: app_instances_test, app_rpc_test, app_rpc_deletion_fence_test, doc_serve_test, navigation_projection_test, app_host_deploy_refusals_test, app_host_manage_save_failure_test; `./`: testing-budget.json (+11 more) |

#### MV-02. Hub and server misplaced tests

Lane 8. Net -50 over 1 PR. Risk: low. Gate: none. Depends on: HB-08, HB-11.

- **Steps:** Recipe M. Finding `package-boundaries-hub-5`. Eleven functions move; the four `TestValidateLaunchPath*` copies go in HB-08. Move the two seed directories with `replay_fuzz_test.go`. Delete `TestWriteDaemonLogSnapshotSeekError`, a bare `t.Skip`, and `project_identity_propagation_test.go`, which reads back fields it set.
- **Proof:** Union inventory unchanged apart from the two deleted tests.
- **Registries:** `fuzz-targets.txt` rows for the targets in `replay_fuzz_test.go`, plus their seed directories.
- **Docs:** files that name these tests: `docs/design/plans/01-persistence-roundtrip-targets.md`, `docs/design/plans/02-codex-compat-and-config-targets.md`, `test/scenarios/model-picker-recent-reflects-last-5-global.md`.
- **Shares test files with other lanes:** MV-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-02 | `package-boundaries-hub` 5 | -50 | `cmd/evener-hub/`: replay_fuzz_test, web_api_tree_test, navigation_projection_test, navigation_build_scaling_test, spawn_test, skill_input_test, session_input_test, project_identity_propagation_test (+1 more) |

#### MV-07. Hub providers become `internal/providers` (needs design discussion)

Lane 8. Net 0 over 5 PRs. Risk: medium-high. Gate: Decision: Hub providers package. Depends on: HB-24, HB-26, HB-42.

- **Steps:** Recipe M. Finding `package-boundaries-hub-1`. Five PRs: shared refusal helpers down to `hubcore`; one merge-and-apply method on Instances; constructor options in place of field pokes; split 12 mixed test files; move 7,685 production lines and 32 test files.
- **Proof:** Union inventory unchanged. Skip the rejected-credential write check: the same test fails after the move.
- **Registries:** `fuzz-targets.txt` for `FuzzAuthInstancesFactories`; new and lower rows in `testing-budget.json`.
- **Docs:** `docs/product/subsystems.md`, design record.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-07 (5 PRs, split by file) | `package-boundaries-hub` 1 | 0 | `cmd/evener-hub/`: app_auth.go, app_instances.go, app_write_applied.go, child_provider_config.go, app_rpc.go |

#### MV-08. Design record for a hub hosts package (needs design discussion)

Lane 8. Net 0 over 1 PR. Risk: low. Gate: Decision: Hub providers package. Depends on: MV-07.

- **Steps:** Recipe M. Finding `package-boundaries-hub-2`. Cover the interface, a drain method, `hubconfig` and the `internal/knobtable` path reader. Navigation (`package-boundaries-hub-3`) and the ACP server (`-6`) wait for what this one teaches.
- **Proof:** None. It is a document.
- **Docs:** design record.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-08 | `package-boundaries-hub` 2 | 0 | `cmd/evener-hub/`: app_host_manage.go, config.go; `internal/knobtable/`: rows.go |

### Wave 2, lane 11: llm

#### GO-E12. Registry split and names

Lane 11. Net -10 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: GO-E10, GO-E11.

- **Steps:** Recipe M. Largest pieces: Comments record review rounds and issue numbers; Split the three large registry files by topic; File names that hide their contents or carry a review label.
- **Proof:** Empty inventory diff.
- **Docs:** files that name these tests: `docs/internals/llm-provider-config-and-launch.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-E12 | `llm-3` 14, 23, 24 | -10 | `llm/registry/`: resolve_test, config_file_io_test, compaction_threshold_test, ollama_url_validation_test, instances_test, disabled_test; `llm/`: response_idle_review_test, types_test (+4 more) |

### Wave 2, lane 12: evener CLI and daemon

#### GO-F9. Split and names

Lane 12. Net -15 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: GO-F1 to GO-F8.

- **Steps:** Recipe M. Largest pieces: Comments narrate test history, review rounds and spec sections; testServeACPWireConversation is several tests behind an integer mode; Tests match human-readable error and output text.
- **Proof:** Empty inventory diff.
- **Docs:** files that name these tests: `docs/internals/simplification-audit.md`, `test/scenarios/ask-restart-rederive.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| GO-F9 | `evener-cli-2` 16, 18, 19, 20 | -15 | `cmd/evener/`: serve_test, serve_retirement_rollback_test, serve_acp_mcp_memory_test, serve_retirement_test, serve_acp_integration_test, serve_gaps_test, serve_profile_live_test, serve_acp_mcp_helper_test (+10 more) |

### Wave 2, lane 13: Go tools, plugins, root scripts

#### MV-04. Root script tests: shared writers and `scripts/gate`

Lane 13. Net 0 over 3 PRs. Risk: low. Gate: none. Depends on: GO-B9, KT-08.

- **Steps:** Recipe M. Findings `package-boundaries-root-1` and `-3`. First the writers and a run-at-root `TestMain` in `internal/testfs`. Then `gatesurface` and `covstmt` tests into their packages. Then the nine `scripts/gate` files. After GO-B9 folds the comparer tests.
- **Proof:** Sorted union of the new directories equals the old root list.
- **Registries:** `testing-budget.json`: new row for `scripts/gate`.
- **Docs:** files that name these tests: `docs/developing-evener/README.md`, `docs/internals/simplification-audit.md`, `docs/subagent-management/10-runtime-contracts.md`, `test/scenarios/hooks-toolsmith-subagent-start.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-04 (3 PRs, split by file) | `package-boundaries-root` 1 (part), 3; `x-meta-tests-and-docs` 12 | 0 | `docs/developing-evener/`: testing.md; `./`: ci_cache_save_order_test, gatemodulerunner_test, timingbudget_test, hooks_test, buildscripts_test, repofixture_test, gatesurface_test (+1 more) |

#### MV-05. Root script tests: the other eight homes (needs design discussion)

Lane 13. Net 0 over 3 PRs. Risk: medium-high. Gate: Decision: Homes for the root script tests. Depends on: MV-04, GO-B13, GO-G10.

- **Steps:** Recipe M. (nine new test-only packages). Rest of `package-boundaries-root-1`: `scripts/ops`, `scripts/fuzz`, `scripts/sdk`, `scripts/hooks`, `scripts/e2e`, `make`, `test/workflows`, `test/install`. The fuzz target must not use the chdir `TestMain`. `test/install` must stay a whole-tree reader. Rebase on PR 8911.
- **Proof:** Sorted union inventory unchanged. The four copied `install.sh` refusals still fail when removed.
- **Registries:** `testing-budget.json`: remove the root row, add one per new package. `fuzz-targets.txt`: none if GO-B13 has deleted `FuzzInstallScript`. If it was kept, its row becomes `native:.:./test/install:FuzzInstallScript`.
- **Docs:** `testing.md`, `docs/developing-evener/README.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| MV-05 (3 PRs, split by file) | `package-boundaries-root` 1 (rest) | 0 | `./`: buildscripts_test, install_test, install_fuzz_test, hooks_test, release_workflow_test, ios_workflow_test |

#### MV-10. Clear needless top-level files

Lane 13. Original estimate: net -158 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Disposition:** Retire the superseded root specs in `package-boundaries-root-7` after folding shipped behavior into the owning guides. Git keeps the originals. Untrack the two scratch reports and leave local scratch alone.
- **Proof:** Live references point to the guides. Historical links resolve at a pinned commit.

| PR | Findings | Original estimate | Original file list |
|---|---|--:|---|
| MV-10 | `package-boundaries-root` 7 | -158 | `./`: quota-wait-clean-spec.md, display-html.md |

### Wave 2, lane 16: Web

#### WB-18. File splits

Lane 16. Net +522 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: WB-10 to WB-17.

- **Steps:** Recipe M. Largest pieces: threads.outlineCache.test.ts is three times the file cap and mixes store and reader-UI tests; Four files over the 2,500-line guide mix unrelated topics; Rail.test.tsx is one 6,279-line file with seven topics; RailRow and CommandPalette tests are also past the size guide.
- **Proof:** Whole-test moves with an empty inventory diff.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/design/onboarding/verification.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`, `docs/web-ui/research/2026-11-06-ux-audit/REPORT.md`, `test/scenarios/sidebar-expand-survives-live-resync.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-18 | `web-session-rest-composer-1` 22; `web-session-rest-composer-2` 5; `web-settings-spawn-panes-1` 3; `web-settings-spawn-panes-2` 16; `web-stores-2` 1, 17, 18, 22; `web-shell-1` 14; `web-shell-2` 1, 15, 17 | +522 | `web/shell/rail/`: Rail.test.tsx; `web/stores/`: threads.outlineCache.test.ts, useThreadModel.test.tsx; `web/shell/palette/`: CommandPalette.test.tsx; `web/panes/session/composer/`: Composer.integration.test.tsx; `web/panes/session/find/`: useFindInSession.test.tsx; `web/panes/settings/sections/credentials/`: ProviderConnection.test.tsx; `web/panes/session/`: Session.resume.test.tsx (+13 more) |

#### LY-05. TypeScript line-number files and missing describes

Lane 16. Net -130 over 1 PR. Risk: low. Gate: none. Depends on: WB-18.

- **Steps:** Recipe M. Add a `describe` only where a group already shares a `beforeEach`.
- **Proof:** Each folded case keeps its row.

| PR | Findings | Net | Files |
|---|---|--:|---|
| LY-05 | `x-layout-naming` 12 | -130 | `web/shell/`: DockHost.slotGeometry.regression.test.tsx, popoutResizeRegression.test.tsx; `docs/developing-evener/`: testing.md |

#### WB-19. History labels (rider)

Lane 16. Net -400 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe M. Remove review rounds, issue ids and orphan comments whenever a step touches a file. Keep the invariant each comment states. Largest pieces: Test comments and titles carry review rounds, issue IDs and spec sections; Comments describe deleted tests, and names carry review history; Review, kata and issue labels in test names and comments.
- **Proof:** Comments and titles only.
- **Registries:** `.gitleaks.toml` path allowlist, only if renamed or split: `web/shell/rail/Rail.test.tsx`.
- **Docs:** files that name these tests: `docs/design/onboarding/verification.md`, `docs/developing-evener/testing.md`, `docs/product/lifecycles.md`, `docs/research/2026-09-11-skills-lifecycle-evidence.md`, `docs/web-ui/component-reuse-plan-2026-11.md`.

| PR | Findings | Net | Files |
|---|---|--:|---|
| WB-19 | `web-transcript-pane-1` 24; `web-transcript-pane-2` 24; `web-session-rest-composer-2` 22; `web-settings-spawn-panes-1` 22; `web-settings-spawn-panes-2` 17; `web-stores-1` 19; `web-stores-2` 21; `web-shell-2` 22; `web-widgets-dev-e2e-rest` 11 | -400 | `web/panes/session/transcript/flow/`: useTranscriptScroll.test.ts; `web/panes/settings/sections/`: keybindings.test.tsx; `web/panes/spawn/`: Spawn.modelDefaults.test.tsx, Spawn.test.tsx, spawnDefaults.test.ts, spawnTestUtils.tsx; `web/stores/`: keybindings.test.ts, credentials.test.ts (+30 more) |

### Wave 2, lane 18: iOS

#### CL-44. Split `TranscriptTests.swift`

Lane 18. Net +12 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: CL-08a (`CL-08b` adds the split transcript classes to nightly after this lands).

- **Steps:** Recipe M. Do this before giving it a nightly entry. Largest pieces: TranscriptTests.swift holds 13 marked sections in 4,017 lines; UI tests set transcript detail by driving the Settings sheet; The long-notice opening is copied into three UI tests.
- **Proof:** A preset that does not reach the transcript fails the long-session test.
- **Shares test files with other lanes:** LY-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| CL-44 | `ios-swift-2` 2, 14, 15 | +12 | `ios/UITests/`: TranscriptTests.swift, SettingsTests.swift; `ios/Packages/EvenerKit/Sources/EvenerCore/App/`: TranscriptDisplayStore.swift |

### Wave 2, lane 19: Docs and scripts

#### DOC-02. Dead citations

Lane 19. Net -40 over 1 PR. Risk: low. Gate: none. Depends on: nothing.

- **Steps:** Recipe M. 42 files cite a deleted token-contract test. Correct `design-system.md`, which says a palette check exists.
- **Proof:** No tracked file cites a missing test file.
- **Docs:** `design-system.md`.
- **Shares test files with other lanes:** HB-42, HB-43.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DOC-02 | `x-layout-naming` 13 | -40 | `docs/developing-evener/`: design-system.md; `web/widgets/chip/`: index.tsx; `agent/`: job_watch_test, session_tools_worktree_livework_test, session_tools_worktree_errors_test; `cmd/evener-hub/`: app_fork_capabilities_test; `cmd/evener-hub/internal/hubtest/`: ids.go |

#### DOC-01. Split `testing.md` into policy and reference

Lane 19. Net -650 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: CV-03, KT-01.

- **Steps:** Recipe M. Short policy page plus reference pages. Delete `agent-test-serial-prefix.md`, moving its one lasting lesson. Add: a target whose input only picks a case is a `Test`; the ownership table from SYNTHESIS section 4; the layout names. Note in DECISIONS.md that the phrase ratchet is gone. Largest pieces: testing.md is a 2,002-line reference that every contributor is told to read; agent-test-serial-prefix.md is a stale, dated measurement; The agent parallel rule has slipped and its reference doc is stale.
- **Proof:** Docs only. Links resolve, and the Post-Merge Gate section lists what the target runs.
- **Docs:** `testing.md`, `AGENTS.md`, `docs/developing-evener/README.md`.
- **Shares test files with other lanes:** AP-J1, AP-K1, LY-03.

| PR | Findings | Net | Files |
|---|---|--:|---|
| DOC-01 | `x-meta-tests-and-docs` 4, 11; `x-layout-naming` 14; `x-determinism` 17; `x-oracles` 4 | -650 | `docs/developing-evener/`: testing.md, agent-test-serial-prefix.md, README.md; `docs/superpowers/audits/2026-10-25-tech-debt/`: ROADMAP.md, DECISIONS.md; `./`: AGENTS.md; `internal/maketargetsdoc/`: main.go; `agent/`: session_attention_test |

### Wave 2, lane 20: Layout sweep

#### LY-02. Move helper groups and `TestMain` out of topical files

Lane 20. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: the family's folds.

- **Steps:** Recipe M. About 25 groups. AP-H1, HB-15 and WB-09 take their own; this item takes what is left. Largest pieces: Shared test helpers live in topical files, which blocks splits and package moves; agent's TestMain is hidden in the worktree create tests.
- **Proof:** Empty inventory diff.
- **Docs:** files that name these tests: `docs/developing-evener/testing.md`, `docs/web-ui/parity/parity-m8-periphery.md`, `test/scenarios/evener-doctor-forensics.md`.
- **Shares test files with other lanes:** AP-J1, AP-J2, AP-F5, AP-K1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| LY-02 | `x-layout-naming` 4, 8 | 0 | `agent/`: session_tools_worktree_create_test, delegate_tree_controller_test, session_queue_entrypoints_test; `docs/developing-evener/`: testing.md; `cmd/evener-hub/`: web_test, e2e_turn_control_test; `llm/`: main_test; `cmd/evener-cilanes/`: run_test |

#### LY-04. Fold one-scenario file families

Lane 20. Net -1,330 over 1 PR. Risk: low. Gate: none. Depends on: AP-G7, AP-G11, HB-21, GO-D10.

- **Steps:** Recipe M. `session_ask_fence`, `session_notes`, `app_threadread`, `thread_envelope` and similar. Skip real single topics.
- **Proof:** One mutation per folded row.
- **Shares test files with other lanes:** AP-J1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| LY-04 | `x-layout-naming` 6 | -1,330 | `agent/`: session_notes_k1_test, session_notes_roborev4_test; `cmd/evener-hub/`: app_threadread_test |

#### LY-01. Fold or rename what still carries a wave, phase or issue label

Lane 20. Net -1,800 in several PRs, one per file or subject. Risk: low. Gate: none. Depends on: all Wave 0 deletions.

- **Steps:** Recipe M. After every deletion wave. One PR per subject. `cov_intg_mcp` keeps its `!short` constraint until AP-F2 lands. The size shrinks as earlier items delete files. Largest pieces: 342 Go test files carry a coverage or wave label; 677 test and fuzz function names carry wave, coverage, phase or issue labels; Test files named for issues, phases, plan codes and review rounds.
- **Proof:** Folds: one mutation per table. Renames: only names change in the inventory.
- **Registries:** `fuzz-targets.txt`, only if a target moves. Registered in these files: `TestJobsFc2DescendantMergeSeqFuzz`.
- **Docs:** files that name these tests: `docs/developing-evener/fuzzing.md`, `docs/internals/llm-provider-config-and-launch.md`.
- **Shares test files with other lanes:** AP-J1.

| PR | Findings | Net | Files |
|---|---|--:|---|
| LY-01 | `x-layout-naming` 1, 2, 9, 10 | -1,800 | `agent/`: session_openai_continuation_phase12_live_test, cov_s2_fork_test, cov_s2_trivia_test, events_queue_covtest_test, watch_pure_covtest_test, steering_kind_coverage_test, session_communicate_issue831_test; `scripts/lib/`: gate-surface-lib.sh (+6 more) |

#### LY-03. Split files still over 2,500 lines

Lane 20. Net 0 over 1 PR. Risk: low. Gate: none. Depends on: LY-01, LY-02, LY-04.

- **Steps:** Recipe M. Recount after the folds. 49 Go, 37 TypeScript and one Swift file pass the guide today. No length lint (ruling W2-19).
- **Proof:** Empty inventory diff per PR.
- **Docs:** files that name these tests: `docs/internals/llm-provider-config-and-launch.md`.
- **Shares test files with other lanes:** AP-J1, AP-K1, HB-42, HB-44, CL-44, DOC-01.

| PR | Findings | Net | Files |
|---|---|--:|---|
| LY-03 | `x-layout-naming` 5 | 0 | `agent/`: delegate_resource_supervision_test, session_attention_test, session_dod_definition_test; `cmd/evener-hub/`: app_instances_test; `cmd/evener-hub/internal/appsource/`: remote_hub_subscription_test; `ios/UITests/`: TranscriptTests.swift |

## Decisions for Jesse

Most important first. Everything not listed here can start without you.

1. **Should we fold duplicate tests before splitting big files?** Ruling W2-19 says split first. The evidence points the other way: 86 Go and TypeScript test files are over 2,500 lines, folding will shrink some below it, and splitting first moves lines we then delete. *Recommend: yes, fold first.* Unblocks: every Wave 1 fold in an oversized file, and sets LY-03, HB-42, WB-18, CL-44, GO-E12 and GO-F9 last.
2. **Should CI run Go tests on macOS?** macOS ships, no Go job runs there, and tests fail there now. `testing.md` calls the Seatbelt suite manual. *Recommend: yes, only when sandbox, execenv, code mode or command paths change.* Unblocks: CI-11.
3. **Should we delete the unreachable API-log transcript reader?** The public tool refuses the parameters that would reach it. *Recommend: yes, -2,600 lines, about 800 of them production.* Unblocks: AP-E1, and makes AP-G5 smaller.
4. **Should we retire the prompt-arm harness?** 18 of its 31 arms abort against today's system prompt while its own tests pass. Ruling Q11 keeps gate tooling, and `make lint` runs this one. *Recommend: reopen the ruling for this tool and retire it, -2,200. This total includes those lines; the synthesis total does not.* Unblocks: PE-01. If no, it gets repaired.
5. **Should hub providers become their own package?** Ruling W2-10 said to look again after the host store work, which is done. *Recommend: yes for providers, and write a design record before touching hosts.* Unblocks: MV-07, MV-08.
6. **Should project naming become its own agent package, with the tool-call and transcript seams narrowed in place?** *Recommend: yes to both. Moving the transcript package still waits, per W2-03.* Unblocks: MV-03, MV-09.
7. **Should the root script tests move into packages beside the scripts they test?** This adds nine small test-only packages and lets CI skip more. *Recommend: yes, starting with `scripts/gate` (MV-04, no gate).* Unblocks: MV-05, then the MV-06 experiment.
8. *(Superseded by #9682, which removed `mobile-native/`.)* **Can the native app add `@vitest/coverage-v8` as a dev dependency?** There is no native coverage number without it. *Recommend: yes, report only.* Unblocks: CV-05.
9. **Can the root tooling package leave the race lane?** Its subjects are child processes the race detector cannot see. *Recommend: yes. It still runs without `-race`.* Unblocks: CI-07.
10. **Can web components carry about ten state attributes?** Tests could then stop reading CSS classes. Two of them change the Meter and Button widgets. *Recommend: yes for real states, no for visual variants.* Unblocks: the attribute part of WB-17.
11. **May tests keep exact text for pure formatters?** Watch summaries and two liveness tests do today, against the copy rule. *Recommend: yes, as a narrow written exception.* Unblocks: the rest of WB-17 and one paragraph in DOC-01.
12. **Can these small things go?** The finished import rewriter (-931, in WB-03), the chunk view except `pendingTextJoined` (-470, CL-26), the controller call-site inventory (-550, AP-F4), and the deadline audit once `testwait.Receive` is everywhere (after KT-02). *Recommend: yes to all.* The two scratch reports are covered by MV-10.
13. **Which tests of test harnesses stay?** *Recommend: delete the hub cleanup-helper tests (about -1,000) after the reap table lands; keep the two hub harness tests that protect this machine from stray kills and orphans, and delete the third; delete the Swift helper tests except the two backstops at lines 27 and 89. For the tutorial scaffolding tests (-442), apply the `testing.md` rule and delete them, unless you want the oracles as an exception.* Unblocks: the gated parts of HB-13 and HB-46, and CL-45.
14. **Does "no pixel assertions" cover the native app?** *Recommend: yes, but keep touch targets, Dynamic Type, wrap rules and contrast.* Unblocks: CL-46.
15. **Which opt-in suites get a schedule, and what happens to the hub deploy harness?** *Recommend: schedule the HTML viewer check, the first-provider tutorial and one container run of the SSH pipeline. Leave provider-key suites manual. Port the deploy harness to Go, then delete the shell version.* Unblocks: CI-12, HB-45, PE-02.
16. **Should the memory-eval harnesses leave the default suite?** *Recommend: yes, after ordinary tests cover child sandbox denial, cancelled joins and child boundaries.* Unblocks: AP-F5.
17. **Should `SetModel` accept another provider's model when no resolver is set?** I have no recommendation without a product view. Unblocks: one finding in the agent session folds (`agent-session-rest-2-3`).
18. **Should a hub without an operation store accept host mutations?** Production never runs that way. *Recommend: no.* HB-30 converts the tests either way. If you agree, that mode can be deleted afterwards.
19. **Is the editorial preview still used?** *Recommend: if not, delete it with its tests.* Affects: one finding in WB-03 (`web-widgets-dev-e2e-rest-13`).
20. **Should something check token palette drift again?** `design-system.md` says a check exists, and none does. *Recommend: correct the doc and add no check.* Affects: DOC-02.

Two more may come up later, depending on what the work finds: what a closed session should do with start, queue, promote, cancel and drain (only if DF-03 shows a client can get there), and where the hub's lost warning should appear (only if CL-05 confirms it).

### Rulings the evidence argues with

- **W2-19, split first.** See question 1.
- **Q11, delete no gate tooling.** It holds for everything except the prompt-arm harness. See question 4.
- **Q18, leave `explain.go` alone.** Review found bugs in its hand-written checker (`agent-internal-2-2`). This plan respects the ruling and leaves the production code alone. Reopen it only if you want to.
- **W2-03, no `envsnapshot` package.** The numbers support moving `ScanWorkspace` alone (`package-boundaries-agent-3`), which the design record left open for later. It is small, so I left it out.
- **Q12, second tier.** The error-phrase ratchet it describes no longer exists. DOC-01 records that. I do not propose rebuilding it.

## Leave alone

- Real fuzzers and rapid state machines: LLM stream differentials, patch and path targets, `FuzzBuildTree`, `FuzzWebHandler`, `FuzzSchemaGeneration`.
- Persisted-state migration tests, and every older-hub or older-daemon test.
- The hub crash matrix and operation-worker exit tables.
- Stop, resume, drain-hold and close race tests. Share setup, keep the tests.
- Recording, torn-write and crash filesystems, and real-git tests where git's answer is the subject.
- Both arms of the sandboxed and plain, ripgrep and native, and Retry and RetryStream suites.
- `flushIndexedDBUntil(() => false)`, `TestSignalStopProgressLockedFull`, the goleak check and the entry-kind audits.
- All gate tooling, including `CHECK=1`, `BLESS=1` and `run-module-tests.sh` as bash.
- The 13 Playwright tests and the demo hub fixture.
- Coverage-named tests that check unchanged state after a refusal. Rename them and keep them.
- Small files that hold one real topic.

Each area report has a longer list with the specific pairs that look alike.

## Findings with no item of their own

### Counted inside another item

| Finding | Done by |
|---|---|
| `x-fuzz-and-programs` 1; `x-never-run` 3; `x-layout-naming` 3; `x-coverage-tracking` 11 | HB-07, HB-08, GO-B5 |
| `x-fuzz-and-programs` 3, 19 | AP-D2, HB-10, GO-B1 to GO-B4 |
| `x-fuzz-and-programs` 4, 6, 7, 15 | AP-D3 to AP-D5, AS-08 to AS-13 |
| `x-fuzz-and-programs` 5; `x-oracles` 6 | AP-D1, GO-B10 |
| `x-fuzz-and-programs` 13 | AP-D5 |
| `x-fuzz-and-programs` 14 | AS-15 |
| `x-oracles` 1 | AP-C1 |
| `x-oracles` 2, 3 | AP-I1, HB-40, AS-37, AS-38 |
| `x-oracles` 5 | AP-A2, AP-G2, AP-G3, AP-G5 |
| `x-oracles` 7, 11 | WB-17, CL-25, CL-29, CL-39 |
| `x-oracles` 8; `x-meta-tests-and-docs` 8; `x-go-test-kits` 7; `x-determinism` 12 | GO-B11 |
| `x-oracles` 9 | GO-D1, CL-22 |
| `x-cross-layer-duplication` 1 | CL-36 |
| `x-cross-layer-duplication` 2, 3, 4 | WB-04 |
| `x-cross-layer-duplication` 7 | AS-37, AP-G6 |
| `x-cross-layer-duplication` 13 | AP-G12 |
| `x-meta-tests-and-docs` 1 | GO-B8 |
| `x-meta-tests-and-docs` 2 | GO-B9 |
| `x-meta-tests-and-docs` 3 | GO-B7 |
| `x-meta-tests-and-docs` 5 | GO-G4 |
| `x-meta-tests-and-docs` 9 | WB-03 |
| `x-determinism` 9 | AP-D5, GO-B2, GO-B4, GO-B6 |
| `x-determinism` 18; `x-runtime` 13 | WB-01 |
| `x-runtime` 11 | GO-D8 |
| `x-go-test-kits` 14 | AS-05, GO-C1 |
| `x-never-run` 5 | CL-08 |
| `x-never-run` 12 | AP-F3 |
| `x-ts-swift-test-kits` 1, 2, 3 | CL-09, WB-08 |
| `x-ts-swift-test-kits` 6 | CL-11 |
| `x-ts-swift-test-kits` 7 | CL-34, CL-38 |
| `x-ts-swift-test-kits` 10, 12 | WB-09 |
| `x-ts-swift-test-kits` 13, 14, 15 | CL-10, WB-09 |
| `x-ts-swift-test-kits` 18, 19, 21 | CL-14 |
| `x-ts-swift-test-kits` 20 | CL-43 |
| `x-meta-tests-and-docs` 20; `x-layout-naming` 15; `x-never-run` 13; `x-go-test-kits` 18 | rider: only in files a PR already opens |

### Not planned

| Finding | Reason |
|---|---|
| `agent-internal-2-2` | Ruling Q18 keeps the `explain.go` synthesis family. The evidence against it is noted under "Rulings". |
| `x-go-test-kits-6` | Hook filesystem kit. Its two users are deleted here, and ruling G7 phases `afero` out. |
| `x-go-test-kits-17` | Two different end-of-data rules, and most hosts are deleted. |
| `x-fuzz-and-programs-16` | Same reason. The parity helpers go with AS-14. |
| `x-determinism-1` | Rested on a stale budget row for `sshconn`. Revisit after CI-13. |
| `appwire-client-ts-2-16` | Time one large file under both environments first. `vmThreads` may make the gain nil. |
| `appwire-client-ts-3-15` | Same as above. |
| `ios-swift-2-11` | Time the ordering stress loops first. |
| `ios-swift-2-16` | The loops hunt launch-dependent faults. |
| `native-rest-2-10` | Both files drop under the guide after CL-35. |
| `web-stores-1-13` | The three registries do not share one lifecycle. |
| `agent-internal-1-24` | Refuted. It guards a removed cap. |
| `hub-root-rest-1-20` | Refuted. |
| `web-settings-spawn-panes-1-14` | Refuted. It is the only test that catches a dropped fingerprint. |
| `web-widgets-dev-e2e-rest-17` | Refuted. |

Package-boundary studies `package-boundaries-agent-3`, `-agent-4` (refuted), `-agent-7`, `package-boundaries-root-2`, `package-boundaries-hub-3` and `-hub-6` are not scheduled as items. Their reports explain what each waits for.

## Limits of this plan

- Nothing was run for this plan: no tests, mutations or CI experiments. Line counts are estimates, and proofs will cut some removals.
- I did not reopen the product code for each finding. Code claims rest on the slice verifiers, area leads and the synthesis, whose report lists what was opened.
- File lists come from the locations cited in the findings, so a PR may touch helpers they do not name.
- Nets for a split item are shared out in proportion to its findings. The item total is firmer than the row.
- Every one of the 1,734 findings appears exactly once: 1,658 in an item, 61 inside another item, 15 not planned. HB-46, GO-E13 and AU-01 come from `GAPS.md` and have no finding id.
