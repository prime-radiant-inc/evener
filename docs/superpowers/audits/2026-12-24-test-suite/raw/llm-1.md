# Test audit slice llm-1

138 files, 35,957 lines in `llm`, `llm_test`, `llm/apilog`, `llm/effort`, `llm/internal/{imagerepair,transporttest}`, `llm/providers/{all,anthropic}`. Paths below are relative to `llm/` unless they start with `scripts/`.

No tests, builds or coverage runs were executed for this report. Every count comes from grep, wc and reading. Net line numbers are estimates. Every removal still needs the seeded-mutation proof that `docs/developing-evener/testing.md` asks for, at PR time.

## Health

The behavior coverage is broad and mostly real: tests drive the real client, registry and protocol builders against local HTTP servers, and 551 `t.Parallel()` calls show the parallel default was adopted. Three things drag. A fuzz wrapper reruns 272 package tests and forces them serial. Tests written to reach branches (`*_coverage_test.go`, the "edges" and "residual" fuzz files) execute code without checking results. Fixtures (attempt sinks, log readers, adapters, offline registry loads) are recopied per file although a small kit exists.

## Read coverage

- **Read in full:** all_tests_replay_fuzz, client_config_edges_fuzz, core_contracts_fuzz, generate_edges_fuzz, generate_object_residual_fuzz, classify, classify_stream, errors, context_errors, errorkind, generate, generate_tool_calls, chan_stream, apilog_test, adapter_timeout_ownership, adapter_timeout_review, copilot_live, provider_wire_{redirect,wrapper,testkit}, client_emitted_price, client_prepared_token_budget, client_override_priced_request, generate_parameterless_budget, generate_google_preflight, client_applylive; apilog/{record_coverage,codec_coverage,header_coverage,header,skip_record}; anthropic/{claude5,inband_error,response_coverage,rawargs}.
- **Read in large part:** apilog_append, api_attempt, api_attempt_sanitize, client, adapter_timeout, integration_smoke, provider_wire_client_timeout, client_registry, declaredkind, protocols, apilog/{codec,record,codec_metadata}, classify_fuzz.
- **Sampled:** provider_wire_outcomes, api_attempt_group, generate_apilog_group, provider_operations_apilog, generate_object, client_continuation, anthropic/{protocol_transport,emit}.
- **Function list and grep only:** everything else, including image_scale, media_utils, imagerepair/*, provider_idle*, provider_wall_timeout, models_timeout, copilot_models, classify_http, continuation_*, closed_schema, alternatives, generate_tool_stamp, client_token_budget, most anthropic protocol/document/image/request-surface tests, and the remaining fuzz files. No finding claims duplication inside those files.

## Inventory

| Area | Files | Notes |
|---|---|---|
| API log writer and attempts | apilog_append 1534, api_attempt 906, api_attempt_group 768, api_attempt_sanitize 760, apilog 363, apilog_ownership 225, apilog_release_lock_unix 219, apilog_lock 137 | strong behavior tests, copied readers |
| `llm/apilog` codec and records | codec 445, record 389, codec_coverage 279, record_coverage 217, codec_metadata 189 | coverage files overlap the tables |
| Generate and tools | generate 1463, generate_google_preflight 461, generate_tool_calls 453, generate_object 255 | verbose scaffolding |
| Client | client 1420, client_registry 632, client_prepared_token_budget 632, client_emitted_price 390, client_continuation 367, generate_parameterless_budget 356 | adapter and registry fixtures copied |
| Errors and retry class | errors 691, classify_http 370, errors_provider_copy 229, classify 199, context_errors 157, classify_stream 155, declaredkind 134, errorkind 132 | several status tables |
| Wire and timeouts | adapter_timeout 804, provider_wire_redirect 616, provider_wire_client_timeout 438, models_timeout 321, provider_wire_testkit 210 | local kit exists |
| Live | copilot_live 1094, integration_smoke 711 | opt-in |
| Anthropic | areq_targets_fuzz 601, claude5 546, rawargs 495, protocol 440, protocol_transport 401 | |
| Fuzz | 26 files with `fuzz` in the name | five ignore or barely use input |

## Findings

### llm-1-1. FuzzRootScenarioReplay reruns 272 tests and keeps them serial (high, slow)

`all_tests_replay_fuzz_test.go:10` takes `func(t *testing.T, _ uint8)`, ignores the input, and calls 272 `TestXxx(t)`/`t.Run` entries as plain functions. It has no build tag, so `go test ./llm` runs each callee normally and again through the seed. Callees must not call `t.Parallel()`: the resulting comment "Not parallel: FuzzRootScenarioReplay calls this test directly" is in 26 files, 273 times.

Sites: errors 23, client 29, generate 26, classify 18, stream_generate 17, adapter_timeout 14, responses_continuation 14, types 13, continuation_secret 13, stream_accumulator 12, retry_util 12, token_count 11, context_errors 10, sse 8, ratelimit 8, generate_tool_calls 7, stream_retry 7, pricing 6, reasoning_effort 6, generate_object 5, media_utils 4, chan_stream 3, headers 2, tool_validation 2, classify_stream 2, apilog_append 1.

`testing-budget.json:116` gives this package 8.95; its sibling packages sit at 2.0. The registry row is `scripts/fuzz/fuzz-targets.txt:500`, which also spends a search slot on an input nothing reads.

Fix: delete the file and its row, then replace the comments with `t.Parallel()`, except where a test swaps a package seam or uses `t.Setenv`. Every callee is an ordinary `Test`, so all stay in `go test`. About -287. Touches files in sibling llm slices.

### llm-1-2. Credential sanitizer tests cannot see one lost variant (high, weak oracle)

The sanitizer omits a whole field when any one secret matches. The tests put several secrets in the same field, so one match hides the loss of the others.

- `api_attempt_sanitize_test.go:110-131`: query, Authorization and Cookie secrets joined with " | ".
- `:84-98`: raw, QueryEscape and PathEscape forms joined. The leak loop after `got != ""` checks an empty string.
- `:149-174` and `:308-348`: header and query names together. Both names say "ButPreservesOrdinaryNames" while asserting the whole field is dropped.

Partial cover exists: `:625` (cookie values), `api_attempt_test.go:277` and `:319` (per-field), and FuzzAPILogCredentialAdmission. Fix: one subtest per secret variant, each alone in the field, and names that match the assertion. Proof: drop cookie extraction, then bearer extraction, in `APILogCredentialMaterialForRequest`; one named subtest must fail each time. About +20.

### llm-1-3. Four fuzz targets ignore their input, and much of them asserts nothing (medium, over-testing)

`client_config_edges_fuzz_test.go:226` and `generate_edges_fuzz_test.go:14` take `_ byte`. `core_contracts_fuzz_test.go:13` uses the seed to pick one of 10 statuses. `generate_object_residual_fuzz_test.go:9` uses `selector % 11`, and 10 of the 11 arms discard results. 662 lines; rows 499, 549, 550, 551. `client_config_edges_fuzz_test.go:168-219` is nearly all `_ = f(x)`.

Fix: move the parts with real assertions into ordinary tests: registry edge records (CanServe/Resolve agreement), nil-client contract, close and init error propagation, invalid-request errors, bad regex, schema-compile and add-resource errors, `streamGenerateObjectStart` injected error, middleware nil pass-through. Delete the rest and the four rows. About -400.

### llm-1-4. apilog `*_coverage_test.go` files repeat existing tables (medium, duplicate tests)

- `apilog/record_coverage_test.go` (217): kind, schema version, outcome and negative input/output/total tokens are already in `apilog/record_test.go:308` and `:347`. Add six rows (status code, text length, tool call count, cache read, cache write, cache write 1h), drop the second builder at `:161`.
- `apilog/codec_coverage_test.go`: `:101` has the same input as `:75`, and `:238` the same input as `:44`; both names claim a branch the input never reaches. `:225` is covered by `codec_test.go:298`, `:263` by `codec_test.go:233`, `:194` mostly by `codec_test.go:190`. `TestScanRecoverySurfacesReaderFailures` (`codec_test.go:428`) survives for reader failures.
- `apilog/header_coverage_test.go` (71): three error cases fold into a table in `header_test.go`; keep the null case.
- `apilog/codec_test.go:50/:144` and `:75/:126` are paired setups, one scraping "line 2" and "offset N" text, one using structured getters. Keep the getters.

Keep: maxLineBytes of zero, seek errors, final-byte read error, empty file, whole-file partial tail, unsupported record type, malformed second value. About -400.

### llm-1-5. Tool-batch tests are seven copies, and the unknown-tool one proves nothing (medium, weak oracle)

`generate_tool_calls_test.go:89-400` repeats one harness seven times. `TestExecuteToolCalls_UnknownToolDefaultsNonReadOnly` (`:351`) says an unknown tool must flush the read batch, then admits there is no timing record and checks result order, which is by index and always holds. The rule lives at `generate.go:600` (`if ok && t.ReadOnly`).

Fix: one table (specs, calls, must-overlap pairs, must-order pairs). The unknown-tool row uses read1, mystery, read2 and requires the reads not to overlap. Proof: change the condition to `!ok || t.ReadOnly`; that row must fail, and today's test would pass. About -180.

### llm-1-6. Real-clock waits in generate and stream tests (medium, flaky risk)

`generate_test.go:393-469` runs under a 500ms context while each start may wait 1s. `:471-600` uses 50ms timeouts with 500ms guards. `chan_stream_test.go:32` sleeps 20ms and assumes the sender is blocked. Convert these to `testing/synctest`, already used in `generate_tool_calls_test.go`. The socket tests with 30s guards (`provider_wire_redirect_test.go:135,149,390,404`) only wait on failure and can stay. About -20.

### llm-1-7. Nine tests panic under `-count=2` (medium, flaky risk)

`RegisterProtocol` and `RegisterAuthenticator` panic on a repeated id (`protocols.go:25`, `:48`) and have no unregister. These register fixed ids on every run: `client_applylive_test.go:64,107,128,150,181,201` and `protocols_test.go:44,56,64-65`. testing.md documents `-count=N` for repeats, and it reruns tests in one process. Found by reading; not run.

Two fixes already exist in the tree: `noDeriverRegistration` (`client_emitted_price_test.go:151-181`) and `RegisterStreamingRequiredAuth` (`providers/internal/providertest/providertest.go:42`). Give each registration a unique id per run through one small test helper with an atomic counter. The registry is mutex-guarded, so the "Not parallel: RegisterProtocol" comments can go too. About +5.

### llm-1-8. Attempt sinks bypass `transporttest.CaptureSink` (medium, duplicate helpers)

The kit exports `CaptureSink` and `RoundTripFunc`. Copies: `lockedAttemptSink` (`provider_wire_client_timeout_test.go:89-104`), `outcomeSink` (`provider_wire_outcomes_test.go:19-30`, unsynchronized), `responseAssociationSink` and its round tripper (`providers/internal/transport/http_attempts_test.go:26-58`), `captureSink` (`providers/wirecapture/wirecapture_test.go:279`). Rename-only wrappers: `provider_wire_wrapper_test.go:15-21`, `providers/anthropic/protocol_transport_test.go:20-27`. The google, responses, protocolhttp and chatcompletions tests embed it. Two copies sit in `agent/internal/singlecall` (`complete_test.go:695`, `caller_test.go:170`), which cannot import an `llm/internal` package. Keep `recordingAPIAttemptSink`, which injects failures. About -100.

### llm-1-9. API-log file readers copied about ten times (medium, missing kit)

Open, NewDecoder, loop: `apilog_append_test.go:1311,1361,1465,1488,1509`, `api_attempt_group_test.go:740`, `providers/internal/transport/http_attempts_test.go:132,393`. `readLogicalGroupRecords` (`generate_apilog_group_test.go:231`) and `readAPILogRecords` (`provider_operations_apilog_test.go:507`) are identical. Add `ReadAPILog(t, path)` to `transporttest`, which already imports only `apilog`. About -100.

### llm-1-10. About 27 provider adapter doubles (medium, duplicate helpers)

31 test types implement `Stream`; two are protocol stubs and two are examples. `client_test.go` alone declares seven. `recordingPriceAdapter` (`client_prepared_token_budget_test.go:542`) and `recordingAdapter` (`client_registry_test.go:84`) are the same type in two test packages. Fold same-package doubles onto `scriptedAdapter`/`scriptedStreamAdapter` first. The earlier ruling allows `llm/llmtest` only if more than ten copies remain after that. About -200, shared with the sibling llm slices.

### llm-1-11. The offline registry load is written out in 27 llm test files (medium, missing kit)

The same `registry.Load(WithOffline, WithoutCache, WithNoUserLayer, WithStateRoot, WithEnv(empty), WithInstances)` call appears 19 times across 11 files of this slice, 7 of them in `alternatives_test.go` (23, 117, 160, 202, 239, 266, 298). Local wrappers: `fixtureRegistry` (`client_registry_test.go:22`), `budgetTestRegistry` (`generate_parameterless_budget_test.go:14`), `applyLiveRegistry` (`client_applylive_test.go:26`), `loadGooglePreflightRegistry` (`generate_google_preflight_test.go:58`), plus inline in `client_prepared_token_budget_test.go:115`.

Missing one option makes a test read the developer's config, so this is a correctness helper as well as a shorter one. Add `HermeticRegistry(t, instances)` to `transporttest`, usable from `llm` and `llm_test`. Callers that need a config path or a live cache keep their own call. About -130.

### llm-1-12. generate_test.go scaffolding (medium, duplicate helpers)

The assistant tool-call `Response` literal and the "find the tool result in req.Messages" loop recur in most of 26 tests, and the `add` schema is written four times. StopWhen (`:926`) and ThreeRounds (`:1071`) each list three identical step closures. Near-clones to fold: `:471/:515`, `:1329/:1367`, `:744/:815` with `:272`. `:1431` overlaps `:131`. Add three file-local helpers (tool-call response, tool-result lookup, text step). About -450.

### llm-1-13. classify tests are one table written as 18 functions (medium, duplicate tests)

`classify_test.go:71` is a strict subset of `:164`: same status and message, and the later test includes "openai". `:174` is a subset of `:184`. Fold the rest into a table and keep `:84` with its Kind and Retryable checks. `classify_stream_test.go:14` and `:88` share a setup of about 70 lines (403 with one attempt, 429 with four). About -170.

### llm-1-14. HTTP status to error kind is tabled five times (medium, duplicate tests)

`errors_test.go:59,235,587,637`, `errorkind_test.go:17`, `declaredkind_test.go:68`, plus two fuzz targets. Use one table with status, message, code, type, kind, retryable. Keep DeclaredKind drift and no-unwrap tests. Fold the ErrorCode trio (`:134-170`), cyber-policy trio (`:277-323`) and unwrap/raw pairs (`:172-233`, `:483-519`). About -200.

### llm-1-15. Client provider stamping: six copies of one matrix (medium, duplicate tests)

`client_test.go:889-1052` is {Complete, Stream} by {response, error, empty provider}. Make it a table. `TestClient_GoogleProviderRoutes` (`:198`) carries ticket history and repeats explicit-provider routing. About -110.

### llm-1-16. Redirect tests copy the recording server seven times (medium, duplicate helpers)

`provider_wire_redirect_test.go:68,193,267,343,420,471,536`. Add one local `redirectServer(t, status, body, onTarget)`. `provider_wire_wrapper_test.go:28` and `:91` differ only in instance name versus curated id. These stay serial because `useWireHTTPClient` (`provider_wire_testkit_test.go:177`) swaps process singletons. About -130.

### llm-1-17. Parameterless-tool pricing is pinned at the same level more than once (medium, duplicate tests)

Four files, 1,502 lines. The admission tests are worth keeping; the pricing-function tests overlap.

- `client_emitted_price_test.go:197` (retargeted request) checks strict price > relaxed price for a nil-parameter tool. The table in `generate_parameterless_budget_test.go`, subtest "unprepared nil parameterless tool matches each built-in protocol emission", pins both numbers exactly (strict and non-strict openai-responses rows). Remove the inequality test.
- `:52` pins the open-object price, also in that table. Fold its distinct check (the estimate bills that count) into the table.
- `client_prepared_token_budget_test.go:192` (Responses, Complete) and `:258` (Anthropic and Google, Complete and Stream) run one scenario: a cap between the two readings must refuse with nothing on the wire. Add a Responses row. Carry over the budget error's Limit, Maximum and InputTokens checks.
- `client_emitted_price_test.go:99` and `client_prepared_token_budget_test.go:344` check that `req.ToolsJSONBytes` did not move. `EffectiveToolsJSONBytes` and `EstimateInputTokensForRoute` take `Request` by value (`token_count.go:152`, `:264`), so that int cannot move. Delete both checks.

Keep the raw-subschema pair, the no-deriver case, strict admission pair, wire-equals-deriver test, and both override admission tests. About -150.

### llm-1-18. copilot_live_test.go mostly tests itself (medium, over-testing)

`copilot_live_test.go:387,410,459,487,525,555,595` (about 250 lines) test `copilotProbeStateDir`, `copilotProbeCanReuseRecord` and `planCopilotLiveRuns`, all defined only in this file. testing.md lists a test whose subject is test-only code as a removal candidate. `TestGitHubCopilotLiveProbe` (`:158`) and `TestGitHubCopilotShippedLiveGate` (`:227`) run the same scenarios; the second uses the shipped client. The opt-in variable has no hit in docs (outside superpowers), scripts, Makefile or .github. Delete the planner tests, simplify the planner, document the gate. Retire the probe only after moving its raw-listing leg. About -250.

### llm-1-19. api_attempt_test.go near-clones (medium, duplicate tests)

`:170/:223` and `:277/:319` are plain versus encoded pairs. About eight inline `buildAPIAttemptRecord` literals ignore `validBuiltAPIAttemptRecord` (`:657`). Fold to two tables and use the builder. About -120.

### llm-1-20. Anthropic error, refusal and raw-argument tests (medium, duplicate tests)

- `inband_error_test.go:36,67,89,142` fold into one table with status, code, kind and retryable; the status table in `response_coverage_test.go` moves there. Two tests in that file assert only `err != nil`.
- `claude5_test.go` (546) covers refusal and fallback blocks. Rename it for that and share one final-response drain helper across its three stream sites.
- `rawargs_test.go`: JSON escaping is written twice (`:94-125`, `:438`), single versus many decoder pairs at `:32/:329` and `:135/:394`. FallbackOnNull (`:74`) and FallbackOnEmpty (`:195`) assert only a count.

Same-named rawargs files exist for chatcompletions, responses and google; not read here. About -260.

### llm-1-21. Error text used as an oracle (medium, weak oracle)

AGENTS.md bans matching hardcoded copy. Our own wording is matched at `apilog_append_test.go:337` ("exceeds"), `client_registry_test.go:341` (unknown instance), `apilog/codec_test.go:66,92`, `providers/anthropic/protocol_transport_test.go:371`, `classify_http_test.go:242` (the whole generic hint), and `api_attempt_test.go:546` (a whole sentence). Assert type, kind, field or bounded length.

These are fine: text the fake server, stub or test input supplied and the code must pass through (`errors_test.go:385,685`, `authenticators_test.go:37`, `inband_error_test.go:60,82`, `client_applylive_test.go:112,155`, `generate_apilog_group_test.go:131,173`, `provider_wire_outcomes_test.go:145`). About 0.

### llm-1-22. The llm coverage floor counts lines nobody checks (medium, coverage tracking)

`scripts/coverage/coverage-floors.txt:34` holds `llm 99.0`. The files in llm-1-3 and llm-1-4 help hold that number while discarding results. The replay target adds no lines, because its callees run anyway. Reset the floor in the same PR as each deletion, as the earlier ruling allows, and record the uncovered branches that surface instead of writing call-only tests for them. About 0.

### llm-1-23. File names and micro-files (low, organization)

Names the convention forbids: `adapter_timeout_review_test.go`, `response_coverage_test.go`, and the three apilog `*_coverage_test.go` files. Files of 20 to 41 lines that belong with their subject: `api_attempt_{pruned_fields,scope,response}`, `apilog/record_pruned_fields`, `provider_operation`, `provider_unhealthy`, `endpoint_url`, `client_disabled`, `image_detail`. `api_attempt_cache_write` (80) and `adapter_timeout_ownership` (79) can join their parents. About -40.

### llm-1-24. API-log fault tests (low, flaky risk)

`apilog_test.go:136` relies on `chmod 0o500`, ignores the ReserveSession error and never checks the permission took effect, so as root it skips its own case silently. Use the `apiLogOpenFile` seam, as `:54` does. `apilog_append_test.go:580` and `:619` (short write, write failure) are near-clones. About -40.

### llm-1-25. Live integration smoke file (low, duplicate helpers)

`integration_smoke_test.go:52` and `:65` are near-identical skip helpers, and 12 tests repeat the provider loop. `:326` accepts any `llm.Error`. `:360` fetches from httpbin.org, a third-party outage risk. Fold a per-provider runner and assert the error kind. About -90.

## Recommended sequence

1. Delete the replay target (llm-1-1) and add parallelism. Do this first: it touches 26 files and every later diff gets smaller.
2. Fix the weak oracles: credential sanitizer (llm-1-2), unknown tool (llm-1-5). Then the `-count=2` panics (llm-1-7) and synctest conversions (llm-1-6).
3. Delete input-ignoring fuzz targets and coverage files with their registry rows and floor reset (llm-1-3, 4, 22).
4. Extend `transporttest`: sinks, log reader, hermetic registry (llm-1-8, 9, 11).
5. Table folds, one PR per file group (llm-1-12 to 17, 19, 20), removing copy oracles as each file is touched (llm-1-21).
6. Copilot live planner (llm-1-18).
7. Adapter doubles together with the sibling llm slices (llm-1-10), then naming and small cleanups (llm-1-23 to 25).

The estimates sum to roughly 3,800 lines removed. No product defect was found.
