# llm-2: provider wire tests

Slice: 127 files, 35,725 lines, 688 Test/Fuzz/Benchmark functions under `llm/providers/`.
Everything here comes from reading and grep. No test, build, benchmark or mutation was run, so
"this mutation would survive" is a prediction to prove at PR time.

## Inventory

| Package | Files | Lines | Funcs |
| --- | ---: | ---: | ---: |
| chatcompletions | 35 | 9,179 | 233 |
| google | 25 | 7,376 | 125 |
| responses | 20 | 4,694 | 114 |
| internal/openaichat | 7 | 4,625 | 61 |
| internal/transport | 8 | 4,332 | 76 |
| internal/protocolhttp | 15 | 2,711 | 44 |
| difftest | 7 | 1,516 | 7 |
| internal/requestutil | 6 | 848 | 21 |
| anthropic (2 of its files) | 2 | 356 | 6 |
| internal/providertest | 2 | 88 | 1 |

### Coverage of this audit

- Read in full or nearly so: `openaichat/{strict_expressible,strict}_test.go`, `transport/{http_attempts,api_attempt_coverage,attempt_edges}_test.go`, `google/{protocol_transport,protocol,transportedges,rawargs,image_media,inband_error}_test.go`, `chatcompletions/{rawargs,models,models_idle,strict_optional,rescue,request,request_port,uncached_tail,image_recovery,image_recovery_boundaries,image_repair_limits,image_media,recompute,emit_anyof}_test.go`, `responses/{rawargs,models,entrypoints,recompute}_test.go`, `requestutil/{gateway,model_list}_test.go`, `providertest/*`, `anthropic/transportedges_test.go`, and the three in-slice `stream_attempts_test.go`.
- Partly read: `openaichat/strict_edge_test.go`, `google/{interactions_settlement,interactions_hardening}_test.go`, `transport/{api_attempt,api_attempt_error_class,runner}_test.go`, `chatcompletions/{messages,messages_wire}_test.go`, `responses/transport_test.go`.
- Function names or grep only: the rest, including difftest, protocolhttp, most fuzz and benchmark files, and `responses/{request,response_format}_test.go`. The absence of findings there says nothing about them.
- `google/live_interactions_test.go` was checked for gating only: it requires `EVENER_LIVE_TESTS=1` (`:40`) before looking at credentials.

## Findings

### llm-2-1 (high, weak-oracle): the nested-anyOf refusal test never nests an anyOf

`TestNestedAnyOfWithAnObjectBranchIsStillRefused` (`internal/openaichat/strict_expressible_test.go:3593`) has eight cases. Seven put `anyOf` on the root and the eighth puts `oneOf` on the root. `StrictExpressible` refuses any root `anyOf` at `strict.go:515`, before `anyOfExpressible` (`strict.go:1379`) or `schemaBranches` (`:1405`) runs. The open-object, optional-property, typeless-object, unreadable and nil-branch refusals therefore have no case that reaches them.

What does reach the branch loop: the certifying cases (`:3163`, `:3457`, `:3571`), and one refusal through the builder, the `$ref` branch in `responses/strict_optional_test.go` ("draft-07 ref branch with sibling type"). That one pins `$ref`, not the object shapes. `responses/requestbuild_fuzz_test.go:440` computes its expectation by calling `StrictExpressible`, so it cannot notice a wrong verdict.

Consequence of a regression: a tool is certified strict with a branch the provider rejects, and the whole request fails.

Fix: move each union under a required property of a closed root. Keep one root `anyOf` row. Mutations: skip the branch check for branches of type object; return `true` for unreadable and nil branches in `schemaBranches`.

### llm-2-2 (medium, weak-oracle): 15 rows of `TestStrictExpressible` are refused at the root, not for the reason in their name

Same file, table at `:20`. Ten rows omit `additionalProperties` on the root, so `allKeysDeclared` refuses before children are walked: `:92`, `:107`, `:146`, `:184`, `:445`, `:484`, `:533`, `:597`, `:795`, `:828`. Five carry a root `anyOf`: `:606`, `:619`, `:641`, `:665`, `:854`.

`TestOmittedAdditionalPropertiesIsNotCertified` (`:1283`) states the trap in its own comment: "Leaving the root open would refuse the schema at the top before descending."

Row `:533`, "properties as a typed map is unreadable", is also stale. `inspectProperties` reads `map[string]map[string]any`, and `TestFullyRequiredSchemaIsCertifiedInEitherPropertyMapSpelling` (`:3028`) asserts the closed form is certified.

Some behaviors have other guards (the nested open object at `:1283`, for example). The table should still test what it names. Close the ten roots, delete `:533` in favour of `:3028`, and drop the five union rows once llm-2-1 supplies nested ones.

### llm-2-3 (medium, over-testing): derived-type tests repeat one envelope and one question

The file has 124 `"additionalProperties": false` literals and 23 `SupplyDerivedTypes(map[string]any{` wrappers. These tests all ask "which type does this closed value set state, and are the same arguments still accepted?": `:1490`, `:1865`, `:1905`, `:2113`, `:2265`, `:2471`, `:3074`, `:3114`, `:3720`, `:3753`. Fold them into one table over the enum/const value using a local `closedArg(name, schema)` helper.

Keep the typed-nil const subtests at `:2358` separate; their comment says the enum path normalises first and cannot reach that bug. The "const beside a type list" row at `:3757` should gain a type assertion or go.

### llm-2-4 (medium, duplicate-tests): two tests walk every schema position

`TestSupplyDerivedTypesReachesEverySchemaPosition` (`:1526`) covers a subset of the keywords in `TestSupplyDerivedTypesWalksEverySchemaBearingKeyword` (`:1727`, table `schemaBearingPositions`). Its only extra is validator accept/reject checks for `additionalProperties` and `patternProperties`. Move those two and delete the rest.

### llm-2-5 (low, organization): `strict_expressible_test.go` is 3,779 lines over four topics

The guide is about 2,500 lines. After findings 1-4, split into gate, projection, derived types, and cycles/raw JSON. Move only, no edits in the same commit.

### llm-2-6 (medium, duplicate-tests): `http_attempts_test.go` repeats its redirect, sink and client-error scaffolding (2,288 lines)

- `responseAssociationSink` (`:26-50`) is `transporttest.CaptureSink` with other method names.
- Three rejected-redirect tests (`:847`, `:1009`, `:1072`) share a skeleton and the same two decisions ("redirect rejected", "use last response"). They differ in where the secret comes from. One table over secret source keeps all six combinations.
- `:313` inlines the durable-log setup and decode that `durableAttemptContext` (`:107`), `readDurableAttempts` (`:125`) and `assertDurableAttemptExcludes` (`:148`) provide.
- `:2036` and `:2059` differ only in the transport's response.

Do not swap `responseAssociationRoundTripper` (`:52`) for `transporttest.RoundTripFunc`: the kit closes the request body and several tests here depend on when that happens. The trailer tests (`:1450`, `:1522`, `:1720`, `:1791`, `:1868`, `:1979`) learn the trailer at different moments and are not duplicates.

### llm-2-7 (medium, coverage-tracking): `api_attempt_coverage_test.go` is a coverage-wave file

Three tests name line ranges ("lines 55-56", "88-89", "139-140"; `:62`, `:70`, `:78`). Two assert nothing ("No panic."). `TestCompleteNowFinishedAtZero` (`:79`) says it checks `FinishedAt` and asserts only `Outcome`.

Keep the status table (`:15`) and move it, with `:44` and `:54`, to `api_attempt_error_class_test.go`. Delete the two nil-receiver tests. Make the `FinishedAt` test assert a non-zero finish time, renamed for behavior.

### llm-2-8 (medium, duplicate-helpers): Google transport tests copy whole scenarios

- The legacy-signature request is written out six times: `google/protocol_transport_test.go:257`, `:930`, `:991`, `:1101`, `:1244`, and `google/transportedges_test.go:134`.
- `protocol_transport_test.go:562-770` is one subtest with four copies of server, registry, client, `StreamGenerate` and drain. The variables are first body, `Store`, `fields.store`, expected POSTs and expected interaction id.
- The three 404 tests (`:398`, `:414`, `:435`) differ only in the resolved record.
- `callScopedStreamingPreparer` (`:1051`) repeats `providertest.StreamingRequiredAuth`, which works with `WithAuthenticatorOverride` as it stands.
- Error-draining loops: 15 `range st.Events()` loops in the file, most of which keep only the last error.

Add `legacySignedRequest()` and `streamError(t, st)` in a google helper file and make the two tables.

### llm-2-9 (medium, duplicate-tests): `stream_attempts_test.go` is cloned across four adapters

`TestStreamAppendsTheAttemptBeforeTheTerminalEvent` is 31 lines in each of anthropic, chatcompletions, google and responses, and differs from the responses copy by 3 lines per side. `TestStreamClassifiesAnSSEReadTimeoutAsAProviderTimeout` is 27 or 39 lines; the longer two inline the `stallingSSEClient` the other two define. `idleAttemptRoundTripper` is defined four times.

Each adapter needs the coverage. Put the two bodies in `providertest` as runners taking the stream opener, and leave a short call per adapter.

### llm-2-10 (low, duplicate-helpers): private RoundTripper and sink types beside the shared kit

Nine private function adapters duplicate `transporttest.RoundTripFunc`: `llm/models_timeout_test.go:36`, `google/protocol_transport_test.go:1071`, `google/stream_attempts_test.go:102`, `chatcompletions/models_idle_test.go:14`, `chatcompletions/stream_attempts_test.go:113`, `responses/stream_attempts_test.go:38`, `anthropic/stream_attempts_test.go:38`, `protocolhttp/provider_idle_test.go:17`, `transport/http_attempts_test.go:52` (leave this one).

Five wrappers embed `CaptureSink`: google `:24`, chatcompletions `stream_attempts_test.go:19`, responses `transport_test.go:21`, protocolhttp `protocolhttp_test.go:63`, anthropic `protocol_transport_test.go:21`. Each adds only a lower-case `records()`.

### llm-2-11 (medium, duplicate-helpers): raw-argument tests duplicate fixtures within and across packages

- `jsonStringToken` is identical in `chatcompletions/rawargs_test.go:115` and `responses/rawargs_test.go:63` (diffed). `countRawArgsBodyDecodes` and `assertRawArgsByIndex` are also copied.
- In both packages the single-call decoders are the many-call decoders plus a length check: chat `:152`/`:466`, `:309`/`:833`; responses `:99`/`:530`, `:267`/`:669`.
- `rawArgsBody` (chat `:21`, about 85 lines) and `rawArgsJSON` (responses `:18`, about 45) build with nested anonymous structs what `chatManyBody` (chat `:500`) writes in one string.
- Invalid-UTF-8 and non-canonical-JSON tests are the same test with another argument: chat `:180`/`:216`, `:342`/`:383`; responses `:124`/`:140`, `:323`/`:453`.
- `TestRawArgs_Stream_FallbackOnNull` (responses `:466`) checks only the call count. Its chat counterpart (`:396`) also checks the arguments.

### llm-2-12 (medium, duplicate-tests): chat model listing re-proves the shared gateway reader

`requestutil/gateway_test.go` tables ladders (`:90`), tools (`:63`), dialect (`:193`), effort-unsupported (`:241`), empty maps (`:332`), reasoning (`:379`) and modalities (`:10`). `requestutil/model_list_test.go:34` tables limit precedence. `chatcompletions/models_test.go` repeats these one server round trip at a time: `:145`, `:159`, `:171`, `:226`, `:237`, `:248`, `:264`, `:354`, `:364`, `:374`, `:403`, `:416`, `:434`.

Keep in chat: one full gateway row through the server, JSON `null` levels, and precedence over `supported_parameters` (`:183`, `:211`), which is chat-specific. `TestListModelsLoadsInklingMiniRow` is byte-identical in chat (`:655`) and responses (`:56`); each reader needs it, so share the fixture. The three `TestApplyThinkingFormat_*` tests at `:283-353` belong in `reasoning_format_test.go`.

### llm-2-13 (low, duplicate-tests): parameterless-budget test cloned for chat and responses

`chatcompletions/strict_optional_test.go:479-656` and `responses/strict_optional_test.go:1181-1345` differ in 73 diff lines across about 340. Share the server/probe loop in `providertest`; keep each adapter's expected prices explicit, because chat omits parameters on one non-strict path.

### llm-2-14 (medium, duplicate-tests): `request_port_test.go` replays cases already in the package

The file is named and commented for a finished port ("see the task report for the full skip list", `:18`).

| Test | Action | Survivor |
| --- | --- | --- |
| `TestDeveloperRole` `:54` | delete | `TestToChatMessages_RoleAndContentCaps` (`messages_test.go:48`); plain `system` in `request_test.go` response-format fallback |
| `TestRequireAssistantAfterToolResult` `:107` | delete | same `RoleAndContentCaps` test |
| `TestThinkingAsText` `:134` | delete | `TestToChatMessages_ReasoningReplay` (`messages_test.go:80`), `TestToChatMessages_ThinkingAsTextReasoningOnly` (`messages_wire_test.go:16`) |
| `TestMaxTokensFieldAndDefault` `:241` | delete | `TestBuildBody_CapsShapeStructure` in `request_test.go` |
| `TestStoreToolStreamAndStreamOptions` `:206` | keep only "no tools, no tool_stream" | `TestBuildBody_CapsShapeStructure` |
| `TestRequireToolResultName` `:77` | keep | unique: recovers the name from the call, and omits it without the cap |
| `TestAnthropicCacheControl` `:161` | merge with `TestBuildBody_AnthropicCacheControl` | placement and TTL both kept |
| Replay and merge tests `:258-374` | keep, move to `messages_test.go` | |

### llm-2-15 (medium, over-testing): `responses/recompute_test.go` branch tests

- `TestExtractResponsesFromSSE_SkipsUndecodableEvent` (`:375`) and `..._InvalidJSONPayload` (`:283`) are the same test.
- `..._FunctionCallArgumentsDone` (`:314`) names an event it does not test: the later `output_item.done` supplies the same arguments and only the call count is asserted. `TestExtractRecordedResponse_ResponsesSSE_ArgumentsDoneRawArguments` (`:161`) checks the bytes.
- Four `isChatCompletionsSSE` tests (`:230-266`) are one table.
- The SSE `write` closure appears four times (`:16`, `:36`, `:106`, `:317`).

### llm-2-16 (medium, flaky-risk): one- and two-second real-time deadlines

`internal/transport/api_attempt_test.go:320`, `:840`, `:848`, `:856`, `:867`, `:895` (1 s); `google/protocol_transport_test.go:971`, `:984` and `google/interactions_settlement_test.go:733`, `:794` (2 s). These fail if a loaded race run does not schedule a goroutine in time. No failure was observed; this is by inspection.

The transport cases use in-memory bodies, so `testing/synctest`, already used in this package, fits. For the ones with a real server, receive directly and let the test binary's timeout report a hang. Other sleeps in the slice were seen to be, or appear to be, inside synctest bubbles; the google gzip one (`stream_attempts_test.go:131`) was confirmed.

### llm-2-17 (low, weak-oracle): Google refusal tables accept any error

`google/transportedges_test.go:49-108` and the unsupported-mode table in `google/protocol_test.go` (`TestProtocolBuildBody_AnchorStoreAndExecutionModeGuards`) check only `err == nil`. A setup mistake that produces another error passes. Neighbouring tests already assert `*llm.ConfigurationError`. Do the same after confirming each path returns it.

### llm-2-18 (low, duplicate-helpers): image recovery tests hand-write their scripted server

Ten-plus tests in `image_recovery_test.go`, `image_recovery_boundaries_test.go` and `image_repair_limits_test.go` count calls and answer a list of statuses with `imageRejection` or `recoveryReply`. A local `recoveryServer(t, stream, statuses...)` that records bodies fits most of them. `TestImageRecoveryStageZeroSkipsMarshalWithoutImagePart` (`:33`) and `...SerializesWithImagePart` (`:48`) are rows of `TestImageRecoveryStageZeroWalksFinalBody` (`:70`) if it also checks `len(r.sent)`.

### llm-2-19 (low, missing-kit): hermetic registry loading is spelled out per test

`registry.WithNoUserLayer()` appears in 27 test files under `llm`. The full six-option load is repeated four times in one google subtest and already exists as `budgetTestRegistry` (`llm/generate_parameterless_budget_test.go:14`). A small package that imports only `registry` could serve the llm and provider tests without an import cycle. Leave `registry`'s own tests alone.

### llm-2-20 (low, docs): copy oracle and history in comments

- Copy oracle: `google/interactions_hardening_test.go:153` matches "exceeds" and "bytes" right after `errors.Is(err, llm.ErrSSEEventTooLarge)`. Delete the string check. The other two message checks (`transport/runner_test.go:182`, `google/inband_error_test.go:47`) look for text the fixture supplied, which is legitimate.
- Finished "RED until" notes: `chatcompletions/rawargs_test.go:179`, `:215`, `:341`, `:382`; "Mandate 1" at `:232`.
- Review and spec references: `chatcompletions/models_test.go:51`, `chatcompletions/request_test.go:358`, `:367`, `responses/request_test.go:445`, `responses/fingerprint_test.go:10`, `protocolhttp/protocolhttp_test.go:23`.
- Names of the removed openaicompat package: `chatcompletions/request_port_test.go`, `chatcompletions/stream_fuzz_test.go:19`, `difftest/conformance_golden_test.go:353`.

## Looked at and left alone

- Trailer and redirect-credential tests in `http_attempts_test.go` pin different moments of learning a secret.
- Chat and Google image-media tests exercise different accepted sets (GIF is accepted by chat and converted by Google).
- `rescue_test.go` is byte-level and dense, with little redundancy.
- Cyclic-schema and replaced-schema tests in chat and responses cover separate builders.

No product defect was found.

## Recommended sequence

1. llm-2-1 and llm-2-2: repair the strict gate's oracle, with mutations, before any restructuring.
2. llm-2-3, then llm-2-4, then the split in llm-2-5.
3. llm-2-7 and llm-2-16 in `internal/transport`, then llm-2-6.
4. llm-2-8 with llm-2-17 in google.
5. llm-2-12, llm-2-14, llm-2-18 in chatcompletions; llm-2-15 in responses.
6. Cross-package helpers: llm-2-9, llm-2-10, llm-2-11, llm-2-13, llm-2-19.
7. llm-2-20 alongside whichever PR touches each file.

Every deletion PR needs the seeded mutation against its named survivor, matching `go test -cover` before and after, and the `scripts/ops/test-inventory.sh` diff. Net estimate: about 2,300 fewer lines.
