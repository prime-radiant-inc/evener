# OpenAI Responses WebSocket Transport and Live `response.steer`

Status: Proposed design (2026-12-09).  
Subsystems: S05 Protocol, S09 Session execution, S10 History and transcript, S11 Input/queues, S15 Providers (`docs/product/subsystems.md`).  
Formal model: `docs/formal/llm/StreamSteer.tla`.

## 1. Goal and Problem Scope

When a user sends a steering message while an OpenAI Responses turn is mid-stream, Evener today queues it behind `popSteeringHead` (`agent/session_queue.go`) and injects it via `injectDrainedSteering` (`agent/session_queue.go`, called at the post-tool-round boundary in `agent/session_tool_round.go`) only at a step or tool-round boundary. Long prose or reasoning bursts delay steering until the model stops emitting tokens.

OpenAI's Responses WebSocket endpoint (`wss://.../responses`) adds session-pinned socket state and mid-stream `response.steer` frames. This specification defines a two-PR delivery plan for Evener, grounded in `origin/main` and compared against `codegraff` (`src/agent_ws.zig`, `src/agent_ws_steer.zig`, `ADR 0222`, `ADR 0321`) and `ADR 0217` (HTTP SSE cut-and-rebuild).

## 2. Two-PR Phased Delivery Plan

| Slice | Scope and key files | Est. size | User-visible behavior |
|---|---|---|---|
| **PR 1** | Session-pinned `wss://.../responses` transport in `llm/providers/responses`, `llm/providers/tokenauth`, and `llm/go.mod` | ~500 prod LOC | Identical steering semantics (step-boundary queue); lower round-trip latency and socket-local `previous_response_id` reuse |
| **PR 2** | `SteerableStream` handle in `llm/stream.go`, `response.steer` state machine in `agent/session_stream.go`, `agent/session_model_call.go`, `agent/session_client_mutation.go`, `agent/session_client_mutation_queue.go`, `agent/session_steering_reconcile.go`, and `internal/appoverlay/overlay.go` | ~850 to 1,100 prod LOC | Live mid-stream steering for eligible text steers with three-branch durable settlement |

### PR 1: Session-Pinned WebSocket Transport (~500 prod LOC)

1. **Socket dependency:** Promote `github.com/coder/websocket` (already pinned at `v1.8.14` in `go.mod` and `agent/go.mod`) into `llm/go.mod` as a direct dependency of `llm/providers/responses`.
2. **Auth and headers:** Reuse `tokenauth.Codex.Apply` and `tokenauth.Codex.PrepareRequest` (`llm/providers/tokenauth/codex.go`) on Codex WebSocket upgrades (`codexLiteHeader`, `ChatGPT-Account-ID`, `session-id`, `thread-id`, `x-client-request-id`), and standard bearer/org/project headers (`OpenAI-Organization`, `OpenAI-Project`) on `openai` routes.
3. **Wire socket protocol timeouts and rotation:**
   - **4m idle timeout:** Close idle pinned sockets after 4 minutes without an active request.
   - **24m max socket lifetime:** Proactively rotate sockets at 24 minutes (ahead of OpenAI's 25-minute server socket cutoff) between model rounds.
   - **30s first-frame head watchdog (reused sockets):** On any reused socket, cap the first Responses frame wait (`response.created` or any recognized `responsesAPIEventTypes` entry in `llm/providers/responses/stream.go`) at `min(30s, StreamRead)`. If it expires, tear down the socket and fall back immediately.
   - **Active-read idle timeout (`AdapterTimeout.StreamRead`):** Apply `Request.AdapterTimeout.StreamRead` (matching HTTP SSE in `llm/providers/internal/protocolhttp/stream.go` via `llm.ClientWithAdapterTimeout`) from the very first WebSocket read on every socket (fresh or reused) through terminal completion. On expiry, retire the socket and enter the HTTP SSE fallback or retry path, rolling back uncommitted steers under Branch C.
4. **Automatic HTTP SSE fallback:** Whenever WebSocket dial, upgrade, first-frame read timeout, or the 30s reused-socket watchdog fails on a request carrying a socket-local `previous_response_id` OR a delta that omitted a deferred Branch B steer (even on `openai_public` `store=true` anchors), the transport returns a typed continuation-invalidated error handled by `shouldRetryResponsesContinuationAsFullHistory` in `callModelWithFallback` (`agent/session_model_call.go`). `callModelWithFallback` invokes `responsesContinuationFullHistoryFallbackRequest` with the retained `fullHistory` (injecting any pending Branch B steer after `TurnToolResults`) before dispatching HTTP SSE (`protocolhttp` + `decodeStream` in `llm/providers/responses/stream.go`). Direct adapter fallback to HTTP SSE runs only when the WebSocket `input` already includes every required item.

### PR 2: `SteerableStream` and Live `response.steer` (~850 to 1,100 prod LOC)

1. **Provider handle (`llm/stream.go`, `llm/client.go`, `llm/providers/responses`):** Add an optional `SteerableStream` interface (`Steer(ctx context.Context, payload SteerInput) error`) implemented by the Responses WebSocket stream wrapper and emitting `response.steer.accepted`, `response.steer.pending`, `response.steer.failed`, and `response.incomplete` (`reason:"steered"`) events. Update `providerStampStream` (`llm/client.go`, returned by `Client.Stream`) and add an `AsSteerable(Stream) (SteerableStream, bool)` helper so `Client.Stream` forwards `SteerableStream` when the inner adapter stream implements it and leaves SSE fallback streams on step-boundary steering.
2. **Agent orchestration (`agent/session_stream.go`, `agent/session_model_call.go`):** While `consumeModelStream` drains a `SteerableStream`, an admitted text steer wakes the stream loop to send `response.steer` over the active socket and drives the three-branch settlement contract below.
3. **Overlay and transcript splicing (`internal/appoverlay/overlay.go`, `agent/session.go`):** Split multi-part steered rounds across distinct `RoundID`s so live previews and recorded transcript entries remain ordered and race-free.

```mermaid
flowchart TD
    Dial[Dial or reuse pinned WS socket] -->|30s head watchdog or dial error| SSE[Fallback to HTTP SSE with full input rebuild]
    Dial -->|24m max lifetime or 4m idle| Rotate[Close socket before next round]
    Dial -->|Active SteerableStream| Loop{Stream event or user steer}
    Loop -->|Prose stream + text steer| Steer[Send response.steer]
    Steer -->|Branch A: steer.accepted + incomplete steered| Part2[Continue response.created on same socket]
    Steer -->|Branch B: steer.accepted + steer.pending| Tools[Complete tool round, hold for Round N+1]
    Steer -->|Branch C: steer.failed, drop, or Stop| Rollback[Rollback to pending or SteeringHeld]
```

## 3. Eligibility, Exclusions, and Compaction Interaction

Live `response.steer` is gated at admission (`agent/session_stream.go` and `agent/session_model_call.go`) by four invariants:

1. **Route scope:** Root turns on `gpt-6*` models over `openai` and `openai-codex` routes (`llm/registry/data/providers_overlay.toml`) only. Delegate turns, non-Responses providers, and non-`gpt-6*` rows keep step-boundary steering.
2. **Text-only user steers:** Only plain-text human steering messages use `response.steer`. Steers carrying uploaded attachments (`$EVENER_SCRATCH_DIR/uploads/` via `stageClientMutationFiles` in `agent/session_client_mutation.go`) or slash commands / skill selections (`msg.CommandNames`, `msg.SkillNames` checked in `consumeSteeringMessage` in `agent/session_queue.go`) remain on the step-boundary `popSteeringHead` queue.
3. **Server compaction exclusion below 75%:** Omit server-side `context_management` parameters whenever local pressure is below `0.75` of the effective context window (matching `selfCompactNudgeAt = 0.75` in `agent/internal/contextmgr/manager.go`), preventing OpenAI from rejecting mid-stream steers with `steering_not_supported`.
4. **Protocol event recognition:** Add `response.steer.accepted`, `response.steer.pending`, and `response.steer.failed` to `responsesAPIEventTypes` (`llm/providers/responses/stream.go`) so steer acknowledgments satisfy the empty-stream sentinel cleanly while staying outside `responsesContentBearingPassthrough`.

## 4. Three-Branch Settlement Contract (S09, S10, S11)

Every admitted steer carries a durable `ClientMutationID` (`agent/session_client_mutation.go`, `schema.Turn.ClientMutationID` in `agent/schema/turn.go`). Settlement follows exactly one of three branches:

```mermaid
sequenceDiagram
    participant U as Client / S11 Store
    participant S as Session / Overlay
    participant WS as OpenAI WS Socket

    Note over S,WS: Branch A: Prose interruption
    WS-->>S: text deltas (RoundID r1)
    U->>S: Steer S1 (ClientMutationID)
    S->>WS: response.steer(S1)
    WS-->>S: response.steer.accepted
    WS-->>S: response.incomplete(reason: steered) + response.created (part 2)
    WS-->>S: part 2 deltas + response.completed
    S->>S: Commit TurnAssistant(part 1, r1) -> TurnSteering(S1) -> TurnAssistant(part 2, r2)
    S->>U: Finalize S1 incorporated; contextMeter = part2.usage

    Note over S,WS: Branch B: Tool-call round deferral
    WS-->>S: function_call items
    U->>S: Steer S2 (ClientMutationID)
    S->>WS: response.steer(S2)
    WS-->>S: response.steer.accepted + response.steer.pending
    WS-->>S: response.completed (tool_calls)
    S->>S: Commit TurnAssistant(tool_calls) -> TurnToolResults (keep S2 pending)
    alt Chained via owning previous_response_id on live WS socket
        S->>WS: previous_response_id + tool outputs (omit S2 from wire input)
    else Unchained full history (continuation off, ineligible, or SSE fallback)
        S->>WS: Full history replay (include S2 in wire input)
    end
    S->>S: On Round N+1 settle, commit TurnSteering(S2) -> TurnAssistant(N+1) and finalize S2
```

### Branch A: `response.steer.accepted` + `response.incomplete(reason:"steered")` -> Continuation

1. **Transcript commitment order:** When the continuation `response.completed` settles on the same socket, `Session` commits `[TurnAssistant(part 1)] -> [TurnSteering(clientMutationId)] -> [TurnAssistant(part 2)]` in durable transcript order (`appendAssistantTurnWithAcceptance` in `agent/session.go`, `consumeSteeringMessage` in `agent/session_queue.go`, `finalizeIncorporatedSteering` in `agent/session_client_mutation_queue.go`). Both `TurnAssistant` entries carry their respective `ResponseID`, `ResponseIDHash`, and `AttemptGroupID`.
2. **Usage and context-window occupancy (`recordResponseUsage`, `advanceRequestMeasurementLocked`):** Part 1's `llm.Usage` is billed once to cumulative usage (`contextmgr.Manager.AddUsage` in `agent/internal/contextmgr/manager.go`) and API attempt logs. Because Part 2's server `input_tokens` already covers `[TurnAssistant(part 1), TurnSteering(clientMutationId)]`, `Session` appends Part 1 and the steer, calls `advanceRequestMeasurementLocked(len(s.history))` under `s.mu` (`agent/session_model_call.go:1964`, preserving `measurementHoldsLocked` stale checks) to move `requestMeasurement.length` and `anchor` past `[TurnAssistant(part 1), TurnSteering]`, and only then appends `TurnAssistant(part 2)` and calls `recordResponseUsage` (`settleRequestMeasurementLocked` -> `RecordInputTokensFor`). Leaving Part 2's own output outside `measuredLen` keeps `estimateUsedTokensFor` (`agent/internal/contextmgr/pressure.go`) exact with zero Part 1 + steer double-counting.
3. **Live `appoverlay` splicing (`internal/appoverlay/overlay.go`):** In `Overlay.endRound` (`overlay.go:670-696`), ending an unrecorded round with non-empty `OverlayStream` text emits `interruptedAnnouncement()` and deletes the preview. To splice Part 1 -> Steer -> Part 2 live while keeping Part 1 uncommitted until Part 2 settles, add a dedicated continuation-boundary event to `Overlay.Event` (`ContinuationSteerBoundary`): when `incomplete(reason:"steered")` + `response.created` arrive, `Overlay` retains Part 1's `r1` `OverlayStream` slot and renders the provisional steer below it (skipping `endRound(r1)`), then calls `newAttempt(r2, 1)` to open `r2` for Part 2 deltas. Once Part 2 settles and commits `[TurnAssistant(part 1, r1), TurnSteering, TurnAssistant(part 2, r2)]`, `Overlay.Recorded` retires both `r1` and `r2` via `coverRound` and settles the provisional steer between them. If `SocketDrop` or `Stop` interrupts before Part 2 commits, `endRound` cleans up the uncommitted previews and Branch C parks/returns the steer.

### Branch B: `response.steer.accepted` + `response.steer.pending` with `function_call` items

1. **Single commit point across Round `N` and Round `N+1`:** When `function_call` items are already emitted in Round N, the server returns `response.steer.accepted` followed by `response.steer.pending` and retains the steer on the live socket to prepend onto the next `previous_response_id` request carrying `function_call_output` items. After executing tools, Evener commits `[TurnAssistant(tool_calls)] -> [TurnToolResults]` to `s.history` and the durable transcript while keeping the accepted mutation unmodified in the existing `PendingExecutions` / `SteeringOrder` journal. Socket ownership (`wsConnID`, owning anchor `ResponseID`, and pending `ClientMutationID` set) lives solely in memory on the live socket wrapper.
2. **Round `N+1` wire assembly and settlement:**
   - **Effective order `[ToolOutputs, TurnSteering]`:** On both chained WebSocket requests and full-history replays, the model perceives `[TurnAssistant(tool_calls)] -> [TurnToolResults] -> [TurnSteering(clientMutationId)] -> [TurnAssistant(N+1)]`.
   - **Chained from owning anchor on live WS socket (`previous_response_id`):** `responsesContinuationDeltaMessages` (`agent/session_model_call.go`) omits only the `ClientMutationID`s held by that exact owning socket and anchor from the wire delta, sending `function_call_output` items and any unheld steers. The server pairs the held steer immediately after those `function_call_output` items.
   - **Unchained dispatch (continuation `off`, ineligible anchor, or socket drop / HTTP SSE fallback):** Whenever the Round `N+1` request does not chain from that owning anchor on that socket, even if the WebSocket itself remains healthy, the request builder places the pending journaled steer in the wire input after `TurnToolResults` via `toResponsesInput` (`llm/providers/responses/input.go`) so the model sees `[ToolOutputs, TurnSteering]` in identical order.
   - **Settlement or `Stop`:** Once Round `N+1` settles, Evener records an ordinary `TurnSteering(clientMutationId)` followed by Round `N+1`'s `TurnAssistant` and calls `finalizeIncorporatedSteering` (`agent/session_client_mutation_queue.go`). If `Stop` arrives before Round `N+1` settles, `reconcileClientSteering` (`agent/session_steering_reconcile.go`) sees no recorded `TurnSteering` and parks the original mutation in `SteeringHeld`.

### Branch C: `response.steer.failed`, Socket Drop/Stall Before Continuation Commits, or `Stop`

Any steer in `sent` or `accepted` state whose continuation or `Round N+1` incorporation has not yet committed rolls back deterministically under its original `ClientMutationID`:
- On `response.steer.failed` or socket drop/stall before continuation commits: return the steer to `pending` (`PendingExecutions` / `SteeringOrder` in `agent/session_client_mutation.go`) so either fallback HTTP SSE or the next round delivers it.
- On user `Stop` (`turn/interrupt`): `reconcileClientSteering` (`agent/session_steering_reconcile.go`) parks every uncommitted steer in `SteeringHeld` (`clientMutationSnapshot.SteeringHeld` in `agent/session_client_mutation.go`), preserving causal provenance and preventing automatic restart until the user resumes.

## 5. `planResponsesContinuation` and Fingerprint Alignment

`planResponsesContinuation` (`agent/session_model_call.go`) and `planContinuation` (`llm/responses_continuation_plan.go`) compute:
- `ResponsesRequestFingerprint` (`cont-req-v3:`): hashes the normalized request body after stripping `excludedFingerprintFields` (`input`, `previous_response_id`, `conversation`, `stream`, and `store` on `openai_public`).
- `ContinuationMetadata` and `StorageScopeFingerprint`: anchored on `responseContextMarkerV2` (`cont-ctx-v2`) in `agent/responses_continuation_eligibility.go`.

Three alignment rules keep WebSocket pinning (`openai` and `openai-codex`), `steer.pending`, and HTTP SSE fallback consistent:
1. **Respect `OpenAIResponsesContinuation == off` and gate socket-local WebSocket eligibility ahead of HTTP storage gates:** `planResponsesContinuation` (`agent/session_model_call.go`) keeps `OpenAIResponsesContinuation == off` strictly on full history with no `previous_response_id` (even on a healthy WebSocket). When `OpenAIResponsesContinuation == auto` on an eligible active WebSocket (`wsConnID`), a socket-local check ahead of `continuationAvailable` (`llm/responses_continuation_plan.go`) computes `ResponsesRequestFingerprint` even on `openai-codex` (`llm/registry/data/providers_overlay.toml` keeps `previous_response_id = false` for HTTP) and `store=false` routes without flipping `store`, allowing `previous_response_id` on the owning socket's `response.create` frames. Any socket rotation (`24m` / `4m` / drop) invalidates the socket-local anchor and triggers full-history rebuild.
2. **Shared request fingerprint:** WebSocket `response.create` frames use the same `buildBody` + `ResponsesRequestFingerprint` normalization as HTTP SSE, so an `openai_public` `store=true` anchor created over WebSocket matches on SSE fallback and an anchor created over SSE matches when a socket reconnects.
3. **`TurnSteering` in `responsesContinuationDeltaTurns`:** `responsesContinuationDeltaIneligibleReason` (`agent/responses_continuation_eligibility.go`) currently rejects `TurnSteering` with `continuation_delta_unsupported_turn_kind` (line 138). PR 2 admits recorded `TurnSteering` entries in `delta` when `responsesContinuationMessageHasUnsafeDeltaContent(turn.Message)` is false, while uncommitted Branch B steers remain in `PendingExecutions` until Round `N+1` settles.

## 6. Comparison with `codegraff` and `ADR 0217`

| Dimension | This design (WS `response.steer`, 2 PRs) | `codegraff` (`src/agent_ws.zig`, `src/agent_ws_steer.zig`, `ADR 0222`, `ADR 0321`) | `ADR 0217` (HTTP SSE cut-and-rebuild) |
|---|---|---|---|
| **Estimated code size** | ~1,350 to 1,600 prod LOC across 2 PRs | Single-process Zig WS loop | ~250 prod LOC across all providers |
| **Mid-prose latency** | Immediate socket `response.steer`; zero reconnect or prefix re-tokenization | Immediate socket `response.steer` | Cancels HTTP stream and restarts full request |
| **Durable mutation identity** | `ClientMutationID` + `SteeringHeld` + `PendingExecutions` journal (S11) | Process-local queue | Same S11 journal, step-boundary drain |
| **Provider coverage** | `gpt-6*` on `openai` and `openai-codex` | OpenAI Responses WS | Every provider (Anthropic, Google, OpenAI) |
| **Main risk mitigated** | `steer.pending` duplication and disconnect loss (verified by `StreamSteer.tla`) | Socket drop rollback | Uncommitted prose re-billing on cut |

Choosing the 2-PR WebSocket path delivers sub-second mid-stream steering on `gpt-6*` while preserving `ADR 0217` compatibility for non-Responses providers and HTTP SSE fallback paths. Separating PR 1 (transport) from PR 2 (`SteerableStream` + splicing) keeps each review surface focused.

## 7. Machine-Checked Verification (`StreamSteer.tla`)

`docs/formal/llm/StreamSteer.tla` models bounded user steers (`S1`, `S2`) serialized one in-flight `response.steer` at a time across `streaming_prose`, `streaming_tool_calls`, `socket_drop`, `steer_failed`, and `user_stop` (queueing steers admitted during `streaming_part2` until Part 2 commits), followed by Round `N+1` (`chained_ws`, `unchained_ws`, or `full_replay_sse`), emitting `[ToolOutputs, Steer]` together on Round `N+1` settlement so `CausalOrderPreserved` and `LocalMatchesPerceived` verify exact ordered steer parity on both `modelPerceived` and `localHistory`. TLC `v1.7.4` checks five safety invariants and two negative controls:

| Config | Variant | Exit | Generated / distinct | Depth | Verified property |
|---|---|---:|---:|---:|---|
| `StreamSteer.cfg` | Correct protocol | 0 | 1294 / 442 | 11 | `NoLostSteer`, `AtMostOnceDelivery`, `CausalOrderPreserved`, `ContextMeterMatchesLatest`, `LocalMatchesPerceived` |
| `StreamSteerBugResendPending.cfg` | `BugResendPending = TRUE` | 12 | 675 / 319 | 8 | Catches `AtMostOnceDelivery` violation on chained WS Round `N+1` |
| `StreamSteerBugDropOnDisconnect.cfg` | `BugDropOnDisconnect = TRUE` | 12 | 32 / 23 | 4 | Catches `NoLostSteer` violation on mid-stream socket drop |
