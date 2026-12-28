# One classification path for provider HTTP failures

**Decision:** Keep `llm.ClassifyHTTPError` as the entry point for non-2xx responses. Move the remaining typed error-envelope parsing out of Google into the shared HTTP path. Google supplies the meaning of its RPC names and keeps its instance and Vertex handling. Preserve each provider's current outcome for each input, including differences between providers.

## Inventory at `89b7482d48`

Paths below are relative to `llm/`. All four protocols already share status, body and delay handling. Only Google installs `Call.Reclassify` in production. Treat the other three as controls: moving their stream decoders would change the wrong path.

| Site | Inputs | Decision today |
| --- | --- | --- |
| `providers/internal/protocolhttp/exchange.go:107`, `providers/internal/protocolhttp/stream.go:44`, `providers/internal/protocolhttp/call.go:311` | Wire status, headers, body, operation, resolved instance and protocol | Both ordinary calls and failed stream opens call `Call.classify`, then the optional `Reclassify` hook runs on the shared result. Attempts retain the wire status. |
| `providers/anthropic/protocol_transport.go:23` | Anthropic call and resolution | Uses the shared result directly. No local non-2xx or `Retry-After` parser. |
| `providers/responses/complete.go:14`, `providers/responses/models.go:76`, `providers/responses/tokens.go:36` | Responses calls, model listing and token counting | Same shared result, no override. |
| `providers/chatcompletions/complete.go:28`, `providers/chatcompletions/models.go:191` | Chat Completions calls and model listing | Same shared result, no override. Image recovery in `providers/chatcompletions/image_recovery.go:76` consumes the result. |
| `providers/google/protocol_transport.go:21,225,243`, `providers/google/vertex_models.go:105` | Wire status/body, classified delay, resolved instance and host rule | `reclassifyGemini` refines the result, rewrites the provider to the instance, then may wrap a derived regional Vertex 404 in `ConfigurationError` with the original cause. |
| `providers/google/interactions_response.go:466` | 400/422 only, typed `error.{code,message,status}`, shared error and delay | `classifyGeminiError` maps `RESOURCE_EXHAUSTED` to 429, `DEADLINE_EXCEEDED` to 408, `UNAVAILABLE` or `INTERNAL` to 503. Re-decodes the raw map and calls `ErrorFromHTTPStatus`. All other cases keep the first result. |
| `classify_http.go:23,102,157`, `failuremessage.go:26`, `errors.go:351` | Operation, headers, body, status, resolution | Decode raw map, select provider message or bounded fallback, extract code then type, rejected parameter and field hint. Priority: 413 or context code, rejected-parameter code, recognized usage-limit code, then status. For 400/422 use message rules before ordinary invalid request. |
| `classify_http.go:117`, `errors.go:597`, `ratelimit.go:13,53` | Headers and current time | `ParseRetryAfter` accepts nonnegative seconds (saturating overflow of the duration) or HTTP-date (past means zero). Missing/invalid falls back to a future rate-limit reset, requests first, tokens if requests is blank. Otherwise nil. |
| `errors.go:422,436,505,518` | Provider, effective status, message, raw object, delay or existing `httpBaseError` | `ErrorFromHTTPStatus` builds a base; `errorFromHTTPStatus` maps statuses and distinguishes allowance exhaustion from throttling. `classifyByMessage` refines 400/422 for content filtering, context, quota, missing resource or authentication. |
| `usagelimit.go:54,119` | Nested code/type, message, quota details and reset fields | `parseUsageLimit` and `zeroQuotaFailure` decide whether an allowance is exhausted and when it resets. Reset time and retry delay are independent. |
| `errors.go:16,28,136,191,402`, `errorkind.go:83,185` | Typed HTTP error, optional wrapper, instance | `llm.Error` exposes `Retryable` and `RetryAfter`; `Kind(err)` walks types, `DeclaredKind(err)` checks only the outer declaration. `IsImageNormalizationError` recognizes a specific invalid request. `RewriteErrorProvider` copies supported types. |
| `classify.go:57`, `providers/internal/transport/api_attempt.go:178` | Completed error, attempt outcome and wire status | Downstream consumers: `Classify` assigns a retry class; `explicitAPIAttemptErrorClass` uses the declaration and status fallback for recording. Neither parses HTTP bodies. |

These **in-band** classifiers use synthetic statuses after a successful HTTP exchange. They share the taxonomy but have no failed HTTP response headers to parse. Leave them in place.

| Site | Inputs | Decision today |
| --- | --- | --- |
| `providers/anthropic/response.go:258,275` | SSE error type and message | `inbandStreamError` uses `inbandErrorStatus` (including 429 and 529, unknown 0). |
| `providers/responses/stream.go:651,696` | Nested response or event error | `responsesInbandError` normalizes the error and passes a synthetic status to `ErrorFromHTTPStatus`. |
| `providers/chatcompletions/stream.go:211,224`, `providers/internal/openaichat/openaichat.go:201` | Error chunk; shared OpenAI-style numeric or string code | Chat terminates the stream. Both OpenAI-style paths use `InbandError.StatusCode`: 400 through 599, otherwise 0. |
| `providers/google/interactions_response.go:591,616` | Step RPC number or interaction error name | `classifyStepRPCStatus` and `classifyInteractionError` map in-band failures, including resource exhaustion, separately from the 400/422 HTTP rule. |

## Target boundary

Retain the existing public entry point in `llm/classify_http.go` and `(*Call).classify` in `llm/providers/internal/protocolhttp/call.go`. Put the narrow refinement next to the latter, inside the internal package. No new public `llm` API, second taxonomy, provider registry or protocol-name switch.

```go
// llm/classify_http.go (unchanged)
func ClassifyHTTPError(operation string, status int, headers http.Header, body []byte, res registry.Resolved) error

// llm/providers/internal/protocolhttp/call.go
func RefineRPCError(provider string, wireStatus int, body []byte, classified error, statusFor func(string) int) error
```

```mermaid
flowchart TD
  A[Non-2xx exchange or stream open] --> B[Call.classify: llm.ClassifyHTTPError]
  B --> C{Google hook installed?}
  C -->|No| D[Return shared error]
  C -->|Yes| E{400 or 422 and typed envelope with mapped RPC name?}
  E -->|No| F[Keep shared error]
  E -->|Yes| G[ErrorFromHTTPStatus with synthetic status, raw map and original delay]
  F --> H[Rewrite instance, then apply Vertex remedy for wire 404]
  G --> H
```

Google's existing hook calls `protocolhttp.RefineRPCError("google", status, body, err, geminiHTTPStatus)` before rewriting the instance. `geminiHTTPStatus` owns only the four exact names above and returns 0 for an unknown name. Do not infer applicability from `res.Protocol` or a provider string. Calls to `llm.ClassifyHTTPError` alone must still report the original status.

1. In the helper, return `classified` unchanged outside 400/422. Preserve the existing typed `json.Unmarshal` gate: `error.code` is an `int`, `message` and `status` are strings. A missing code is allowed. A string code, malformed body, missing status or unmapped name must not trigger remapping. Looking up only `raw["error"]["status"]` would widen the gate.
2. For a match, reuse the original `llm.Error`'s `Raw()` and `RetryAfter()`; the first pass already built that map and parsed the headers. Pass those, the typed nested message, source provider and synthetic status to `llm.ErrorFromHTTPStatus`. Keep the typed decode distinct from generic map and display-message parsing. Do not rerun `ClassifyHTTPError` with the new status: that would reapply structured overrides, attach protocol/field hints absent today and recalculate time-dependent delays.
3. Preserve the existing provider rewrite and regional remedy order, including the wrapped cause. Leave provider hints, concrete type declarations and the attempt recorder's use of `DeclaredKind` intact. Never derive the kind from status alone: a 429 has two meanings.

## Characterize before moving code

**First commit: tests and fixtures only, across all four protocols.** Add `TestProviderHTTPErrorGolden` in `llm/providers/difftest`, using `resolvedFor` (`llm/providers/difftest/resolved_test.go:9`) and the real protocol implementations. Feed fixed non-2xx responses to both `Complete` and stream opening through an in-memory HTTP transport. Run inside `testing/synctest` for a fixed clock, with no sockets, sleeps, provider credentials or live requests. Start with a minimal valid text request to avoid unrelated recovery. Test image recognition on the returned error, separately from request replay.

- Record the baseline commit, protocol, distinct instance, relevant host/field configuration, operation, wire status, exact header values and synthetic body bytes. Include empty, plain text, malformed and structured bodies. Use the same input rows on all four, including Google-shaped bodies on the three controls.
- Capture actual pre-move results as reviewed, fixed Go table values per provider and operation. Compare `Kind`, `DeclaredKind`, `Retryable`, `RetryAfter` (presence and exact duration), effective status, provider, protocol, code, raw data, rejected parameter, hint presence, `UsageLimitResetAt`, image recognition and wrapper/cause shape. Verify the recorded attempt keeps the wire status even when the effective status differs. Do not assert on rendered prose or generate expected results by calling the classifier under test.
- Run the table against unchanged production code. Perturb one expected kind and one nil-versus-zero delay to prove the comparisons fail; restore and rerun. Review any surprising result against the baseline before committing. Freeze the table for all subsequent slices. A mismatch blocks the move; never regenerate goldens to make a refactor pass.

### Required cases and proof

Each row needs a named subcase of `TestProviderHTTPErrorGolden`. The last column identifies existing checks to keep alongside it. Unless specified, use no headers and expect nil delay. Repeat representative retryable and terminal rows with `Retry-After: 7` and assert the delay independently of retryability.

| Subcase and input | Invariant | Existing proof |
| --- | --- | --- |
| `throttle`: ordinary 429, `RESOURCE_EXHAUSTED` alone, vague quota advice, missing or mixed zero/nonzero quota values without other evidence | `KindRateLimit`, retryable. No allowance reset inferred. | `TestPlainRateLimit429StaysRetryable`, `TestGoogleQuotaFailureMixedQuotaValuesStaysRateLimit` |
| `allowance`: 429 with `usage_limit_reached`, `insufficient_quota`, precise spent-quota/usage-limit phrasing, or explicit zero allowance | `KindQuotaExceeded`, nonretryable. Hard zero has no reset. A rolling allowance keeps `resets_at` before relative `resets_in_seconds`, even with spent-quota wording. | `TestUsageLimit429IsQuotaExceededAndNotRetryable`, `TestUsageLimitReachedKeepsResetDespiteQuotaWording`, `TestGoogleZeroQuotaFailsFirstRetryStreamAttempt` |
| `server`: ordinary 500/502/503/504; compare 529 | `KindServer`, retryable for the four mapped statuses; 529 remains retryable `KindUnknown`. | `TestErrorFromHTTPStatus_MappingAndRetryable` |
| `access`: 402, ordinary 403, 403 with explicit usage-limit evidence, 403 with `cyber_policy_violation` | 402 and usage-limit 403 are terminal quota failures. Ordinary 403 is terminal `KindAccessDenied`; the policy code keeps that kind but retries with a 60-second default only when no delay was supplied. | `TestPaymentRequired402QuotaExceeded`, `TestUsageLimit403IsQuotaExceededAndNotRetryable`, `TestCyberPolicyViolation_403_RespectsServerRetryAfter` |
| `context`: 413 even with a parameter error; `context_length_exceeded` or `request_too_large` on other statuses; context message on 400/422 | `KindContextLength`, nonretryable. Preserve structured precedence over status. | `TestClassifyHTTPErrorTable` |
| `invalid`: plain 400/422, unknown or unsupported parameter with a configured field | `KindInvalidRequest`, nonretryable. Preserve rejected parameter and hint presence. | `TestClassifyHTTPErrorTable`, `TestRejectedParameter` |
| `image`: mixed-case image-normalization rejection in JSON or plain text on 400/422; contrast ordinary invalid, 413 and 5xx | Only definite image rejection is recognized, including through wrappers. It remains nonretryable `KindInvalidRequest` without a field-dropping hint. | `TestImageNormalizationRecognition`, `TestImageNormalizationDoesNotSuggestDroppingFields` |
| `delay`: absent, zero, positive, oversized seconds, future/past HTTP-date, invalid with valid or expired reset, competing request/token reset headers | Preserve exact duration or nil, including non-nil zero for past dates. A valid `Retry-After` wins. | `TestParseRetryAfter_Seconds`, `TestParseRetryAfter_HTTPDate` plus golden fallback rows |
| `rpc`: each mapped name on 400 and 422, with and without delay; resource exhaustion with explicit zero; `UNAVAILABLE` with `error.type=context_length_exceeded` | Only Google remaps. Effective 408 is retryable `KindTimeout`, 503 retryable `KindServer`, 429 follows both rows above. Synthetic construction wins over the first pass's context code. | `TestProtocolReclassifiesGRPCStatus`, `TestProtocolReclassifiesGRPCResourceExhaustedZeroQuota` |
| `fallback`: unknown name, wrong field types, malformed JSON, valid RPC name on 404/500; derived regional versus global or explicit Vertex host on 404 | Preserve the ordinary classification except for the targeted regional wrapper. Compare outer declaration and inner kind separately. | `TestProtocolRegionalVertexLocation404ResidencyRemedy`, `TestDoClassifiesFailuresAndReclassifies` plus golden negative rows |

**429 risk:** These rules describe repository code and fixtures, not verified behavior of live services. OpenAI-style allowance codes, Anthropic-compatible gateway wording and Google's `google.rpc.QuotaFailure` are evidence in the body, not guarantees attached to host names. A zero detail requires at least one explicit zero and no nonzero or invalid value; omitted values alone prove nothing. Quota wording with an explicit zero limit is separate evidence. A broader match can suppress legitimate retries; a narrower one can repeatedly retry a spent account. Changes to that policy need a separate decision.

## Migration and verification

After the baseline test commit, verify in this order. Run the gate below at baseline and after **each** slice. The first three are proof-only slices, with no new forwarding functions or edits just to manufacture a migration.

1. **Anthropic:** confirm ordinary status, precise usage-limit versus generic permission evidence, and the 529 fallback. Keep in-band type mapping unchanged.
2. **Responses:** confirm allowance resets, context and parameter precedence, and header fallback. Retain shared model-list and token-count routing.
3. **Chat Completions:** confirm image recognition, hint behavior and unchanged image recovery; keep in-band numeric/string status handling.
4. **Google:** move the typed gate and reuse the first result's raw map and delay in one buildable slice. Keep the mapping and remedy in Google. Run the RPC, quota, wrapper and attempt checks, then compare **all four** frozen tables.

From the repository root:

```sh
go test ./llm/providers/difftest -run '^TestProviderHTTPErrorGolden$' -count=1
go test ./llm/providers/{anthropic,responses,chatcompletions,google} -run '^TestStream(AppendsTheAttemptBeforeTheTerminalEvent|ClassifiesAnSSEReadTimeoutAsAProviderTimeout|CompressedWireProgressDoesNotRequireDecodedSSEBytes|DoneClosesOpenBodyWithoutIdleTimeout)$' -count=1
go test ./llm -run '^FuzzClassifyHTTPError$' -count=1
go test ./llm/...
```

Check that the selectors exercised the named tests. The second command covers the existing `stream_attempts_test.go` tests. The third replays the classifier fuzz corpus (`llm/classify_http_fuzz_test.go:10`); its direct classifier contract preserves wire status and stamps. The provider goldens separately cover Google's post-classification hook.

## DeepSeek implementer check

- [ ] Show the passing **pre-move** golden commit and its unchanged production tree before touching any classifier. Record the implementation base if it differs from the inventory revision, and recheck call sites there.
- [ ] Expect one shared internal refinement, a smaller Google hook and a provider-local name-to-status mapping, plus characterization tests. Remove the duplicate generic map decode. No parallel status table, new error classes, live fixtures or provider-wide rewrites.
- [ ] Leave retry loops, attempt boundaries, timeouts and recording in their current owners, including `llm/api_attempt.go`, `llm/adapter_timeout.go`, `llm/providers/internal/transport/http_attempts.go` and `llm/providers/internal/transport/api_attempt.go`. Leave SSE decoding, in-band classification, recovery decisions and wire shapes untouched.
- [ ] Report each slice's gate results and a zero diff against the frozen expectations. If any result changes, stop and explain the mismatch before proceeding.
