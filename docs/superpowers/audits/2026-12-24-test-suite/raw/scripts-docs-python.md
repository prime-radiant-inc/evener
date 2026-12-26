# Test audit slice scripts-docs-python

17 files, 3,183 lines: the docs-site node tests, the native discovery test, the prompt-eval pytest file, the hub deploy shell harness, and two hand-run disposable-hub scripts with one fixture.

No test, build or benchmark was run. Counts come from grep, reading, and two read-only Python scripts: one parsed the deploy harness case table, the other imported `run_all_experiments.py` and called `apply_arm` against two versions of the system prompt. Net line numbers are estimates. Every removal still needs the seeded-mutation proof from `docs/developing-evener/testing.md` at PR time.

## Health

The docs-site tests are real behavior tests over real git, files, Markdown and Chromium. They cost more than they should because the same validator is mutated in three files and every case builds a new repository plus 24 PNGs. The two largest files are the problem. The deploy harness runs in no gate and breaks the repository's own tooling-test policy. The prompt-eval tests stay green in CI while 18 of the harness's 31 arms abort against the current prompt.

## Read coverage

- **Read in full:** all 17 files in the slice. Also `artifact-test-support.mjs`, `artifacts.mjs`, `review.mjs`, `refresh.mjs`, `check.mjs`, `check-built.mjs`, `prepare.mjs`, `web.mjs`, `driver.mjs`, `diagnostics.mjs`, `transcript.mjs`, `deploy-hub.sh`, `e2e-lib.sh`, `docs.yml`. A few very long lines were cut at 170 to 330 characters on display.
- **Read in part:** `run_all_experiments.py` (everything except the arm text), `disposablehub_recipe_test.go`, `e2eprovidersconfig.go`, `ci.yml`.
- **Not opened:** `site.browser.mjs` and `mermaid.browser.mjs` (not in the slice), the Go tour tests.

## Inventory

| File | Lines | Runs in | State |
|---|---|---|---|
| tools/prompt-eval/test_run_all_experiments.py | 716 | `make lint-prompt-eval`, CI | tests a stale harness; 5 tests skip in CI |
| scripts/ops/deploy-hub-endpoint-test.sh | 587 | nothing | 134 cases, hand-run |
| docs-site prepare, doc-links, check-built, docs-audience, publication-build | 636 | `npm test` in docs.yml and `make docs-check` | healthy, foldable |
| docs-site tours/* and tutorial-artifacts | 771 | same | overlap across three files |
| scripts/e2e/*.sh and fake429/hub.toml | 391 | hand-run; text-audited by Go | one network leak |
| scripts/native/test-discovery.test.mjs | 82 | `npm test` in mobile-native | healthy, keep |

Leave alone: `test-discovery` (drives the real vitest binary and config), `publication-build` (the only full VitePress build from a space and Unicode path), `check-built`, `docs-audience`, `transcript`.

## Findings

### 1. The hub deploy harness runs in no gate and is built on a faked toolchain (high, never-runs)

`git grep deploy-hub-endpoint` finds only two docs and the script itself: no make target, workflow or Go test calls it. The table holds 134 cases (50 success, 84 refusal) steered by 92 fact flags. It fakes `launchctl`, `make`, `ps`, `lsof`, `curl` and `evener` on PATH (lines 58-259, 440-441).

`testing.md`, "Destructive Operations and the Tooling Test Estate", says faking the toolchain to test a script "is banned outright", that hand-run conveniences "need no automated suite", and that tooling with real logic belongs in Go. `deploy-hub.sh` is 469 lines, mostly a Node program inside a heredoc: launchd parsing, argv rewriting, inode identity, successor verification.

The harness has value. Commit 98e3c805da records that its `config_newline_link_collision` case caught a real macOS readlink bug. That is why simply deleting it is the worse option.

Plan: port the decisions to Go as pure functions over captured `launchctl`, `ps`, `lsof` and endpoint text, with table tests, and leave a thin shell launcher. Then delete the harness. Do not wire the current harness into CI: it runs serially on real 2, 5 and 8 second budgets. Until the port, delete `two_labels_shared_executable` (line 310), which has the same facts, arguments and expectation as `selected_endpoint` (line 263), and `ipv6` (line 318), whose only fact is the default listener. **Needs Jesse:** port, or accept the policy's other branch and delete.

### 2. The prompt-arm harness no longer matches the prompt (high, product-defect)

`apply_arm` splices text at literal anchors (`run_all_experiments.py:545-560`). Applying all 31 arms to `agent/prompts/system.md.tmpl` at 72921930a3 (2026-11-21) gives 0 failures. At HEAD it gives 18. None of the 14 anchors occurs in today's template; they left in f7452119f1 (2026-11-24) and 85e51c7802 (2026-11-30). `fail` raises SystemExit, so the first stale arm stops the whole matrix. The README's own example, `--arms baseline,a04-tool-warrant,k04-subtractive`, dies on both non-baseline arms with a freshly captured doctrine.

The tests cannot see this. `test_every_doctrine_arm_contributes_text` (264) checks that the arm's text is non-empty and never calls `apply_arm`.

Plan: retire it, following ruling G1, which deleted `memory-lab` as a one-off experiment. Remove `run_all_experiments.py` (1,398) and its test (716), its README section, `lint-prompt-eval` (make/linting.mk:262-277 and LINT_TARGETS), the pytest install (ci.yml:466-483), the `.tool-versions` pin, and the makelint_test.go:66 row. **Needs Jesse:** the ruling "no gate tooling is deleted" covers this target by its letter; the target has no other subject. If it stays, re-anchor the arms, add one test that runs `apply_arm` for every arm over the current template, and do findings 3 and 4.

### 3. If kept: the pass/fail oracle is skipped in CI (medium, never-runs)

`fixture_dir` (137) skips when `~/.cache/harbor/...` is absent. CI installs only pytest, and `run_quiet_lint` hides the skips. The five tests at 144, 174, 192, 210 and 231 are the only ones that reach `substitutions_legal` and the compile, byte-compare and substitution branches of `verify_final_state`. The target's help text says it proves the measurement tests pass. The first two also write to `/tmp` instead of `tmp_path`.

Plan: write a three-file fixture into `tmp_path` and point `rae.TASKS["overfull-hbox"]["fixture"]` at it. `substitutions_legal` is pure and then always runs. For the verdict tests, supply a prepared `main.log` through the `rae.subprocess.run` seam the `capture` fixture already uses. Mutations to catch: return True from `substitutions_legal`; drop the synonyms byte compare.

### 4. If kept: eleven summary tests repeat four facts (medium, duplicate-tests)

There are 35 hand-written `RunResult(...)` blocks. Reading each pair:

| Remove | Survivor | Behavior and mutation |
|---|---|---|
| baseline_summary_counts_every_rep (445), keeps_every_measured_rep_share (470) | baseline_header_accounts_for_every_rep (497) | drop a measured 0.0; count one rep |
| pass_column_and_share_denominator_agree (642) | timed_out_run_is_not_a_pass (602) and header_and_table_agree (570) | count a killed run as a pass; put its share in the list |
| unmeasured_pass_is_distinguishable (694) | pass_with_no_acceptance_point (666) | count every pass as unmeasured |
| first two asserts of measured_zero_is_data (549) | unmeasurable_tail_is_unknown (334); keep the `render_share` assert there | return 0.0 for unknown |

Put the rest in one `summarise` table with a `run(**kw)` builder.

### 5. The "hostile Git environment" review cases never run review under it (medium, weak-oracle)

`review.test.mjs:69` builds 8 cases, 4 changes times hostile or not. `reviewCandidate` runs at line 88. `process.env` turns hostile at line 107, only around the test's own `git apply` calls. So nothing covers `env:gitEnvironment(tree)` at `review.mjs:58`; deleting it leaves all 8 green.

Plan: run one case (`image`) with `review(f)` inside the hostile environment, and drop the other three hostile cases. Mutation: remove `env` at review.mjs:58.

### 6. One validator is mutated in three files (medium, duplicate-tests)

`validateCandidate` gets 21 mutations in `artifacts.test.mjs:169-191`, 17 through `checkTutorialAssets` in `tutorial-artifacts.test.mjs:44-66`, and 10 through the review CLI in `review.test.mjs:136-151`.

- Publication: seven are repeats (missing row, image and text, changed image and text bytes, failed evidence, empty evidence). Seven more are validator-only and have no copy elsewhere: wrong representation, native mislabeled, native deferral missing, invalid revision, invalid digest, array revision, array digest. Move those to `artifacts.test.mjs` and run the four provenance cases with `historicalProvenance:true`, because in strict mode the stale-source check would hide them. Keep the three `unlisted` cases and one propagation case.
- Review: the unique part is the error-code mapping and the absence of output. Keep `revision` (stale-source), `private-text` (private-data) and `failed` (invalid-candidate). Drop `source`, `incomplete`, `malformed`, `private-manifest`, `extra`, `traversal`, `image-symlink`; each has a named row in `artifacts.test.mjs`.

Mutations: per dropped row, disable the matching `insist` in `artifacts.mjs` and show the surviving row fails.

### 7. Every tour case rebuilds a repository and 24 PNGs (medium, slow)

`candidateFixture` (`artifact-test-support.mjs:48-100`) runs git init, add, commit and rev-parse, a source digest, and 24 image writes for each test. Validation then checksums and inflates 24 images of 1200x1800 or 1280x900, and review validates two trees. The PNG encoder is cached; the tree is not. Finding 6 removes most of the calls. For the rest, build one template per file and `cp` it per test; the copied repository keeps its commit id, so provenance still matches. Not timed here.

### 8. Three Git isolation modes test the fixture (medium, over-testing)

`artifacts.test.mjs:14-85` runs five modes in child processes. `signing`, `hooks` and `template` change what `git commit` and `git init` do. In `artifacts.mjs`, production runs only `rev-parse` and `ls-files`; the commits belong to `candidateFixture`. `selection` already sets the hooks path, the template and `commit.gpgsign` together with GIT_DIR. Keep `selection` and `read-chain`. Mutation: make `gitEnvironment` return `process.env`; both still fail.

### 9. Rejection tests pass for the wrong reason (medium, weak-oracle)

All 21 artifact mutations and the 11 `prepare` rejections use a bare `assert.rejects`.

- `traversal` sets `row.file='../escape.png'`, which fails the canonical-name check at `artifacts.mjs:137`. The path guard at 115-116 is never reached; every path given to `read` is a constant or already canonical. Delete the guard or the claim.
- `zero bytes` fails the hash compare at 138, the same branch as `wrong hash`. The PNG length check is not reached.
- `tutorial-artifacts.test.mjs:25,30` match `/Stale source/` though the error carries `code:'stale-source'`.

Plan: give `insist` failures a code (the class already has the field) and put the expected code in the table.

### 10. Doc-link tests match error text and miss half a case (medium, weak-oracle)

`doc-links.test.mjs` has 21 tests; 14 match message regexes, which "Copy Is Not a Test Oracle" bans. The test at 68 claims to reject a reversed range and a line past the end, but asserts only `L9-L1`. `checkDocLinks` joins every problem into one error, so dropping the past-the-end check keeps it green. Undecodable paths and fragments on directory targets (`check.mjs`) have no test.

Plan: attach `problems: [{file, kind, url}]` to the thrown error, then use one accept table and one reject table with exact problem lists. Add the two missing kinds. Mutation: drop `last > lineCount`.

### 11. The diagnostics round-trip reads the host's /tmp (medium, flaky-risk)

`diagnostics.test.mjs:62-73` calls `collectDiagnostics` with the default source, which is `/tmp` for the whole machine, then checks that some failure has phase `folder-confirm`. A leftover directory from another worktree satisfies it even if `recordWebFailure` writes elsewhere. Use a random letters-only phase per run (the sanitizer allows letters, spaces and hyphens up to 40). Mutation: change `recordWebFailure` to use `tmpdir()`.

### 12. The "no network" web hub clones two marketplaces from GitHub (medium, product-defect)

`e2e-webui-turn-controls.sh:10-12` promises "no credential and no network". It starts the hub with no config (line 175). `plugin_auto_upgrade` defaults to true (`config.go:229`), startup seeds two GitHub marketplaces (`seed.go:12-16`), and the upgrade daemon refreshes at once, which clones a never-fetched pointer (`marketplaces.go:1652-1657`). The rate-limit script avoids this only because it passes `fake429/hub.toml`; `webe2eserver.go:150` writes the same switch.

Plan: have `e2e_isolate_home` write `plugin_auto_upgrade = false` to the isolated `hub.toml`, then delete `test/e2e/fake429/hub.toml` and the `-config` argument. The documented hub recipe uses the same helper, so it is fixed too. Extend `disposablehub_recipe_test.go`.

### 13. prepare.test.mjs setup and single-case rejections (low, duplicate-tests)

Six one-assert rejection tests (135, 140, 164, 168, and the halves of 128) can join the loop at 102. `unified`, `remark-parse` and `visit` are imported dynamically in four tests, though `publication-build.test.mjs` imports them statically. One `linksIn(file)` helper replaces three copies.

### 14. web.test.mjs browser and leftover scaffolding (low, slow)

Five tests launch their own Chromium; one browser per file with a page per test is enough. Delete `typeof x === 'function'` asserts (web 72, 111, 131; artifacts 114, 142) and the `win32` branches (web 64, 78; artifacts 155), since Windows is unsupported. The 24-row matrix is written out in three files and the `hash` helper in four; export both from `artifact-test-support.mjs`. Keep the literal matrix there, independent of `fullMatrix`.

### 15. Rate-limit script help is cut off, and moved paths (low, docs)

`e2e-ratelimited-provider.sh:64` prints lines 2-29, so `--help` ends mid-sentence at "OUTPUT: fake429 and the hub keep running in the background after this" and drops the credential note. The web script fixed this with an `END-USAGE` sentinel and explains why. Comments still name `scripts/e2e-*.sh` without the `e2e/` directory in `hub.toml:1`, `fake429/main.go:19`, `fakellm/cmd/main.go:31,50`, `fakellm/cmd/main_test.go:21,250` and `e2e-lib.sh:3`.

### 16. No coverage number for docs-site scripts (low, coverage-tracking)

`docs-site/package.json:9` runs plain `node --test`, and nothing under `scripts/coverage` or `make/coverage.mk` names docs-site. Node 22 has `--experimental-test-coverage`. Add it as a separate npm script that prints a table; do not add a floor. The tours exercise `web.mjs` and `refresh.mjs` from Go, so their unit number will read low.

## Outside this slice

`test/e2e/fake429/main_coverage_test.go` (85 lines) repeats `TestFake429Smoke`; only the bad-address and closed-listener cases are new. The Go slice owner should fold it.

## Recommended sequence

1. Finding 12, then 15: small, and it stops a network call.
2. Findings 5, 9, 10 and 11: stronger oracles first, so later removals have trustworthy survivors.
3. Findings 6, 8, 7, 13 and 14, in that order.
4. Ask Jesse about retiring the prompt-arm harness (2). Only if it stays, do 3 and 4.
5. Ask Jesse about the deploy port (1). It is the largest piece and independent of the rest.
6. Finding 16 at any time.
