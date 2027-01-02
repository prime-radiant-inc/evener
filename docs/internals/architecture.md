# Evener code architecture & module layout

How the Evener codebase is organized: which modules exist, what each is for, what
depends on what, and how to build it. This is the **canonical, living** layout
reference. The [product subsystem map](../product/subsystems.md) connects this
structure to user journeys, state ownership, and recovery responsibilities.

## Shape

Evener is a **multi-module Go monorepo** with browser, shared TypeScript, and native
clients. [go.work](../../go.work) is the workspace module inventory; each module's
`go.mod` records its declared dependencies.

| Module | Path | Responsibility |
| --- | --- | --- |
| Application | [root](../../go.mod) | Binaries, AppWire and HTTP contracts, hub, server, shared application services |
| Agent | [agent/](../../agent/go.mod) | Session engine, tools, jobs, delegates, persistence and schema |
| LLM | [llm/](../../llm/go.mod) | Provider registry, requests, streaming, retries and model metadata |
| Authentication | [auth/](../../auth/go.mod) | OAuth flows and token storage |
| Environment | [envvars/](../../envvars/go.mod) | Environment-variable definitions and user-directory resolution |
| Execution support | [execsupport/](../../execsupport/README.md) | Value expressions, process groups, pipe draining, shell quoting and durable atomic file writes |
| Identifiers | [identifier/](../../identifier/go.mod) | Session, job, mutation and other domain identities |
| Invariants | [invariant/](../../invariant/invariant.go) | Assertions enabled in fuzz builds; no-op assertions in normal builds |
| Fuzz tooling | [fuzz/](../../fuzz/README.md) | Portable generation, oracles and regression-promotion tooling |

Module separation does not by itself imply application independence. Production
`agent` code imports both AppWire and root `internal` packages, for example
[client mutations](../../agent/session_client_mutation.go) and
[skill source recovery](../../agent/internal/skillstate/source.go). `llm` uses `auth`,
`envvars`, `execsupport`, `identifier`, and `invariant`; `auth` uses `envvars`
and `execsupport`. Consult imports and `go.mod` when moving a responsibility
rather than assuming that a module name is an enforced architectural boundary.

## Application commands and process boundaries

The installed application is the `evener` binary. Its entry point imports the hub,
doctor, and migration command packages and dispatches subcommands. The hub
and session daemons run as separate processes and communicate over AppWire;
sharing an executable does not merge their runtime state.

| Command | `cmd/` | Role | Talks to | via |
| --- | --- | --- | --- | --- |
| `evener` | `cmd/evener` | **engine** — runs an `agent.Session` | agent, llm | direct |
| `evener hub` | `cmd/evener-hub` | **supervisor** — spawns `evener` subprocesses, serves clients | evener (spawn), agent (schema) | **AppWire** + schema |

The browser's control and event connection to the hub is **AppWire**, not HTTP. It
dials the hub's `/rpc` WebSocket, initializes an `appwire.Client`, and installs an
ordered-frame observer. The hub
is the AppWire **server** for the browser, an AppWire **client** to
each `evener serve` daemon it spawns, and — on a multi-host controller — an
AppWire **relay** that carries frames to a remote host's hub over `ssh <dest>
evener hub attach --stdio` (`appwire.StreamTransport`). Navigation and session
activity reads use AppWire. The [hub HTTP router](../../cmd/evener-hub/web.go) serves
the application, documents, assets, authentication, health and subscription
diagnostics; it has no parallel navigation read endpoint. The TypeScript clients
use the shared AppWire client package.

```
browser ─── AppWire /rpc (WS) ──▶ evener hub ──┬─ AppWire (WS) ──▶ evener serve daemon
                                                └─ HTTP /api/health ─▶ health probe

remote host:  evener hub ── ssh ──▶ evener hub attach --stdio ── AppWire (stdio) ──▶ remote hub
```

The two shared **contracts** are ordinary top-level packages in the app module:
`appwire/` (the JSON-RPC wire protocol over WebSocket or stdio, hop by hop between
browser, hub, and `evener serve` daemon) and `hubapi/` (hub health and
projection types, including navigation types carried by AppWire).
Command-specific private code lives under `cmd/<command>/internal/`.
`evener doctor` and `evener migrate` provide inspection and migration commands.
`evener-dev` is checkout development tooling and is not installed with the product.

[Session activity](../product/session-activity.md) follows the same process
boundaries: the agent projects existing delegate/job/watch authorities.
[`activityquery`](../../agent/internal/activityquery) reads retained journals,
tracks page membership and validates cursors. Daemon and hub handlers route
the typed reads, and the shared TypeScript store owns
observed demand and recovery. Navigation carries compact session summaries.
Rendering adapters do not own network requests or lifecycle state.

## Placing responsibilities

1. **Reusable outside this repo?** → a library module (`llm/`, `agent/`, `auth/`).
2. **A contract *between* processes (wire / HTTP)?** → a top-level package in the app
   module, named for what it is (`appwire/`, `hubapi/`).
3. **Private to exactly one command package?** → that command's `cmd/<command>/internal/…`.
4. **An executable entry point?** → its `cmd/<binary>/main.go`; command packages
   expose their own entry functions to the executable.
5. **Shared across modules?** → a clearly named owning module or shared contract.
   Document the dependency and update the subsystem map. Existing cross-module
   imports are part of the implementation; changing those boundaries is an
   architectural decision.

Build-version values such as `tokenauth.ClientVersion` and `agent.BuildVersion` are
injected by the binaries. Process boundaries use wire contracts; package and
module boundaries describe code dependencies within those processes.

## Building — the go.work workspace

The repo is a Go workspace (`go.work`, committed). Use `make build` for the
application executable; [building](../developing-evener/building.md) describes the
other development targets. Import paths use `primeradiant.com/evener/…`.

Workspace `use` entries and **versioned `replace` directives in `go.work`** resolve
sibling modules to checkout paths, including unpublished placeholder versions.
These replacements are local to the workspace and do not establish external
module consumability. `./...` resolves **per-module** in a workspace, so lint,
vet and test gates select their modules explicitly. `GO_MODULES` and
`FUZZ_GO_MODULES` in the [Makefile](../../Makefile) own those lists; the fuzz module
has its own gate family. A root-only `go test ./...` does not run sibling module
suites. See [testing](../developing-evener/testing.md) for the selected gate's scope.

## Package boundaries

- `cmd/<command>/internal/…` is visible within that command's import subtree.
- `appwire` / `hubapi` are ordinary packages → the application processes share them as the
  contract tier.
- Go's `internal` visibility follows import-path ancestry, not `go.mod` boundaries.
  The root `internal/` tree is reachable from sibling modules under the
  `primeradiant.com/evener` import prefix.
- External consumption needs verification from an external module with the
  intended versions. A successful workspace build is not that verification.

## The app module's `internal/`

The root `internal/` tree contains shared application services such as
`appserver`, `apptranscript`, `binresolve`, `credentials`, and `plugins`. Some are
also consumed by the agent module. Follow the [subsystem map](../product/subsystems.md)
and actual import sites to find each service's owners and consumers; the directory
alone does not establish whether a change affects just one binary or the agent
engine as well.

## Inside the `agent` module

`agent` is decomposed from a flat package into **layered sub-packages** — for
legibility, not to shrink the public API (which is unchanged: `Session`, `NewSession`,
and the `schema` persisted types). Dependencies point **down** the layers only; no
lower layer imports a higher one.

- **Foundation (Layer 0)** — `schema` (the canonical `Turn` plus the persisted types
  `SessionMeta` / `ConfigSnapshot` / `EnvironmentInfo`), `events`, `execenv`. No
  intra-`agent` dependencies.
- **Subsystems** — `agent/internal/tool` (tool registry + builtins), `provider` (model
  profiles), `transcript` (JSONL writer/reader), `mcpconfig`, `skill`, `task`,
  `hostresources` (cgroup-aware CPU and memory caps for the environment snapshot),
  `memorypages` (memory page parsing, generated index rendering, legacy index migration).
- **Engine internals** (`agent/internal/…`, off the public surface) — `contextmgr`
  (context-pressure management: compaction + the pluggable strategies + recall),
  [`workspace`](../../agent/internal/workspace) (environment and Git snapshots,
  including resource limits, directory tree and build hints, without a live session),
  [`filetool`](../../agent/internal/filetool) (file handlers that report reads and
  changes to the session’s file history),
  [`tasktool`](../../agent/internal/tasktool) (task arguments and results, with
  one decoder for native and ACP calls; the session applies store changes),
  `sessionlog` (the shared session-action-log substrate), `hooks` (the plugin/hook
  runner — see [`hooks.md`](../hooks.md) for authoring), `mcp` (MCP
  client manager), `atif` (trajectory export).
- **Facade** — `package agent` itself: `Session` composes all of the above and is the
  only public entry point. Engine sub-packages call *back* into the session through
  narrow **seam interfaces** (e.g. `contextmgr.Host`) satisfied by small **unexported
  adapters**, so the engine can live in sub-packages without widening `Session`'s
  public method set.

MCP reconnect recovery is connection history: the manager emits the session's
`mcp_reconnected` informational notice after restoring a dropped connection,
before the retried tool call returns. Web and native transcripts hide that notice
at normal detail and render it quietly at Full, whether it arrives as a direct
warning or an overlay system notice. The retry's actual result remains separate;
failed calls, interruptions and required sign-in remain visible.

```mermaid
flowchart TD
    Session["package agent — Session facade<br/>NewSession · ProcessInput · public API"]

    subgraph internals["engine internals · agent/internal/"]
      contextmgr["contextmgr"]
      hooks["hooks"]
      mcp["mcp"]
      atif["atif"]
      tool["tool"]
      sessionlog["sessionlog"]
    end
    subgraph mid["subsystems"]
      provider["provider"]
      transcript["transcript"]
      plugin["plugin"]
      mcpconfig["mcpconfig"]
      skill["skill"]
    end
    subgraph base["foundation · Layer 0"]
      schema["schema — Turn + persisted types"]
      events["events"]
      execenv["execenv"]
      task["task"]
    end

    Session --> contextmgr & hooks & mcp & atif & provider & transcript & plugin
    contextmgr --> sessionlog & tool & provider & schema & events
    atif --> transcript & schema
    mcp --> tool & mcpconfig
    hooks --> plugin
    plugin --> skill & task & mcpconfig
    provider --> tool
    transcript --> schema & task
    tool --> schema & execenv
```

### How a turn flows

`Session.ProcessInput` drives one user input through up to `MaxToolRoundsPerInput`
model/tool rounds, until the model delivers a result (via the `communicate` tool), the
round posts one or more `ask_user` questions, or the round budget runs out. Each round
(simplified):

```mermaid
flowchart TD
    PI["Session.ProcessInput"] --> AUI["acceptUserInput<br/>intake + drain queued steering"]
    AUI --> R{{"round loop<br/>round &lt; MaxToolRoundsPerInput"}}
    R --> PR["prepareModelRequestWithError<br/>(runs strategy.ManageContext = compaction)"]
    PR -->|preparedModelCall| MC["callModelWithFallback → consumeModelStream<br/>session_model_call.go · session_stream.go"]
    MC --> RU["recordResponseUsage + emitAssistantResponse"]
    RU --> TC{"tool calls?"}
    TC -->|no| HN["Rounds.DecideNoToolCalls<br/>nudge/retry, else finish"]
    HN --> R
    TC -->|yes| EX["execToolBatch → persistToolResults<br/>session_tool_round.go · session_tools_*.go"]
    EX --> AA["notifyStrategyAfterAction (strategy.AfterAction)<br/>+ injectPostToolSteering"]
    AA --> DL{"communicate delivered,<br/>or questions posted?"}
    DL -->|communicate| DONE(["return final text<br/>state: idle"])
    DL -->|ask_user| AWAIT(["return; no further round<br/>state: awaiting"])
    DL -->|no| R
```

The [round driver](../../agent/internal/turn/rounds.go) runs one input under
a single budget. The [session](../../agent/session_lifecycle.go) executes each
round and returns whether to finish, advance or retry the same round.
A goal continuation can impose a tighter cap. A server pause spends
the consecutive continuation budget but leaves the tool round available.
Tool calls reset consecutive empty and bare-text retries, while totals
still bound repeated bursts across the input.

Each [provider attempt](../../agent/turn_attempt.go) passes a
[prepared call](../../agent/session_model_switch.go) directly from request
assembly to dispatch. It carries the primary request and its priced route.
If a fallback runs, it can project the original messages for its own model,
including images the primary could not use.

The session copies the history it needs under its lock. After it releases
the lock, [the transcript reader](../../agent/internal/transcriptview)
restores missing payloads from recorded byte ranges. The resident turn
keeps its identity. Request preparation can reuse decoded bodies across
rounds of one turn. Metadata saves and manual compaction can read that
cache but never add to it.

[Conversation provenance](../../agent/internal/conversation/provenance.go)
captures which inputs each history summary covers alongside the copied
turns. Each provider attempt freezes the input IDs it presents. Later
steering or compaction cannot change which inputs that attempt saw.

[`contextmgr.RequestMeasurement`](../../agent/internal/contextmgr/measurement.go)
ties the answering model's input count to the history
prefix sent with the request. The session records which tool images that
count includes. When a new image displaces one of them, admission replaces
the old image's estimated cost with the cost of its omission note. Appended
turns count separately. Rewriting the prefix or changing the prompt or tool
list invalidates the measurement.

[Responses continuation](../../agent/internal/model/continuation.go)
can send only the turns after a [matching response](../../agent/internal/model/continuation_anchor.go).
If the provider reports that response missing or expired, the session
retries with the full history before trying a fallback model. It remembers
the rejection for that route.

For each attempt, [replay](../../agent/internal/model/replay) projects the
captured turns for that model and protocol. A model switch during a quota
wait can change which prior reasoning the provider can use. The opening
user turn still owns the same images.

Replay owns [media replay decisions](../../agent/internal/model/replay/media.go)
across calls; the session retains that state and applies omission and rollback
effects. A retry can omit a suspect document provisionally. Success confirms
the omission; an unrelated failure rolls it back. A tool-image
[byte retry](../../agent/internal/model/replay/image_budget.go) owns up to
three smaller requests in the same round, their cumulative omissions and
successful cutoff; the session reprices and sends each request and emits the
warning. Each request also captures one
[tool advertisement](../../agent/internal/toolcatalog/advertisement.go),
so the list sent to the model and the byte count used for admission agree.

`session_model_call.go` builds and dispatches the request and `session_stream.go`
routes stream events. Each [stream attempt](../../agent/internal/model/attempt.go)
owns its content-event window, phase and salvage observation. The
[preview decoder](../../agent/internal/model/preview.go) and
[partial response reader](../../agent/internal/model/salvage.go) share a
scanner for strings split across argument fragments.
The [model round](../../agent/internal/model/round.go)
keeps evidence from the primary, continuation recovery and fallbacks.
[Quota-wait delivery](../../agent/internal/delivery/quota_wait.go) owns the
wait's failure summary and paired retry announcements; the session owns its
lifecycle, switch, steering and emission effects. If
the round fails, [settlement](../../agent/internal/model/settlement.go) considers
all those attempts so a short fallback cannot displace a longer partial reply.
`session_tool_round.go` and `session_tools_*.go` execute tools. The native run
tracks [repeated calls](../../agent/internal/turn/tool_loops.go) in execution
order until the input ends.
`agent/internal/contextmgr` backs `ManageContext` compaction.

[Code Mode result history](../../agent/internal/codemode/result_history.go)
keeps up to 64 settled outer tool calls and 8 MiB of inline output. The
session checks access and reads artifacts when a caller requests a result.

Compaction changes what the model has seen in its current context. It
doesn't erase everything the session knows:

- [File history](../../agent/internal/readhistory) forgets repeat-read
  ranges but keeps read-before-write evidence and file stamps.
- The [memory view](../../agent/internal/memoryview) drops index baselines
  and rejects older refreshes. It keeps tracking pages the session read.
- [Shared notes](../../agent/internal/notes/state.go) forget the last projection so
  the next round can show the saved notes and links again. Readers keep
  seeing the last committed snapshot while a save is pending.

The [result tool](../product/session-replies.md) takes `content`,
`next`, and optional `output`. An update lets the agent continue. A
quiet wait ends the turn with a muted transcript note. A final reply
offers a result to the caller. A root that can take answers and will
outlive the turn can also request a free-form reply. The session can
then rest in `SessionAwaiting`, as it can for a pending `ask_user`
question. A new question takes precedence even when the same round
delivers a message. See [session questions](../product/session-questions.md).

The runtime checks for a possible wake before allowing an unanswered
turn to yield. The check differs for a served root, a one-shot run, and
a delegate. Keep [that check](../product/session-replies.md#check-what-can-wake-the-session)
separate from goal scheduling and the hub's display of waiting sessions.

### The repeated-call breaker

Steering a stuck agent has two layers. `injectPostToolSteering`
(`agent/session_tool_round.go`) watches a window of recent call signatures and, when
`detectLoop` fires, injects steering — the structural intervention when every call in
the window failed, today's tiered escalation otherwise. Underneath it,
`Registry.ExecuteCall` (`agent/internal/tool/registry.go`) consults a ledger
(`agent/internal/tool/breaker.go`) that every *dispatched* tool call passes through,
native and MCP alike — a call refused before dispatch — by pre-validation, an unknown tool
name, unparseable arguments, an argument normalizer, a schema violation, blocking middleware, or the
argument-size guard — never reaches the ledger. The ledger carries **two triggers,
keyed differently**. The **failure trigger** counts consecutive failures sharing an
error class, keyed on tool name + a hash of a **normalized** view of the arguments:
the top-level `intent` free text and the shell tool's presentation-only `description`
are dropped, and JSON key order, whitespace, and number spellings are canonicalized,
so a call that changes only those is the same failing operation; the tool's own
`RegisteredTool.NormalizeArgs`, when it has one, is applied too, so a value it
removes before dispatch fingerprints as the omitted call — while arguments
that are not a single well-formed JSON value fall back to the raw bytes. Its second
failure appends a nudge to the result, and the third is **not executed at
all** for a tool that can change state — the tool is resolved to compute the key,
and the call is refused before any validation or execution. A tool registered
`ReadOnly` is never refused this way: the state it reads may have changed, so
its repeat dispatches and only receives the nudge. The **repetition trigger**
counts consecutive byte-identical result bodies regardless of error status, keyed on
tool name + a hash of the raw argument bytes, and only ever nudges, from the second
onward; a tool observing mutable state may yet return
something new, and refusing `communicate` would take away the session's only exit
door. Repetition catches what error flags miss: a plugin that reports its failures with
`is_error: false` and the failure as plain body text still trips it, so evener needs no
knowledge of any tool's error conventions.

The ledger is per session and per signature — it lives on the session's own
`*tool.Registry`, and a `Clone` starts empty. Calls to other signatures never disturb a
signature's counters. A success or a failure of a different error class resets the
failure counter; a different result body resets the repetition counter. A parked call
is recorded as an ordinary error tool result whose output begins
`evener did not execute this call:` — no new turn kind, no new event type — and the park
itself is not recorded, so the refusal's own body cannot release the next identical
call.

One consequence worth knowing before you meet it: a parked result carries **no typed
error**, only text. Sandbox denial escalation (`agent/session_escalation.go`) keys off
`sandbox.AsDenied(res.Err)`, so a third identical file-tool call that the breaker parks
never raises the human approval card a live denial would have raised. Changing the
arguments or the approach is what clears it.

### Ownership and mailboxes

A `Session` runs no persistent goroutine; it is driven by `ProcessInput` and woken by
its server. Background machinery — the shell-only `jobManager`, stable
delegate-tree controller, job-output pumps, and event emitters — observes a
session's activity and needs to feed work back to it. The rule that keeps this
safe is one invariant:

> **Event observation records durable intent and wakes the owner. Only a session's own
> loop mutates that session.**

An observer (anything reacting to an emitted event or a job-output append) may match
watches, persist durable state, append to a queue, and kick a wake — nothing more. It
may **not** append turns, steer a session, resume a delegate, or otherwise deliver a
message. Delivery is the owning loop's job, done at a named boundary.

**Stop and claim settlement.** Native and headless owners sample live work
outside the mutation store's serializer. Inside it, admission reserves
[turn starts](../../agent/internal/admission/start.go) and applies
[queue and steering commands](../../agent/internal/admission/commands.go).
When a user stops a turn, [admission](../../agent/internal/admission/stop.go)
selects the interrupted turn, fences new input and parks the queue and pending
steering. The owner cancels the runner outside the serializer. In a second
durable update, admission uses the owner's transcript evidence to return
unrecorded claims to the held queue and retire recorded claims, even if the
incorporation mark failed. It settles steering and clears the fence in that
same update.

**The three queues.** A session has three durable/in-memory mailboxes. Each has many
appenders and exactly one drainer:

- **Steering queue.** Tools, `Steer`, and the warning hook append guidance to the
  [session inbox](../../agent/internal/admission/inbox.go) under `mu`. The loop calls `drainSteering`
  at round boundaries.
- **Job notifications.** The `jobManager` calls `enqueueJobNotificationAndNotify`.
  Under `pendingJobNotifsMu`, the [job inbox](../../agent/internal/delivery/inbox.go)
  coalesces watch ticks and tracks retries. The [session loop](../../agent/session_notifications.go)
  drains the inbox and normally records a completion as delivered when the model
  client sends a request carrying its reminder. [Session](../../agent/session.go)
  schedules retries. If two admitted turns end without dispatch, the session
  [stops retrying](job-control.md#choose-a-lifetime) that completion and leaves
  its reminder in the transcript.
- **Watch outbox** — the durable pending watch sends (jobstore `watch_send_pending`
  records). Appended by the `jobManager`'s observation paths (`onSessionEvent`,
  `feedJobOutputWithProvenance`, `fireProgressTick`, `armFinalizedJob`) taking only leaf locks;
  drained by `drainPendingWatchSends` (`agent/session_watch_drain.go`), the **sole** executor
  of watch-send delivery.

Each queue decides when to retry and schedules its own wake. The shared
[retry timer](../../agent/internal/backoff/backoff.go) tracks the delay and
generation under the lock that protects the pending work. Resetting the timer
invalidates an outstanding wake. Resetting only the delay keeps that wake armed.

Stable child-delegate attention is a durable queue in the root delegate journal
(`delegatestore.Aggregate.PendingAttention`). The same journal `Apply` that
queues or resolves a row also derives `NeedsAttention`, so no second pass can
leave a resolved row arming a wake or a lowered flag hiding a row. Delegate,
quiet, observer, and shell attention is still appended to the receiver
transcript as the rendered message history a request presents. The queue rows
decide what is pending. [Attention coverage](../../agent/internal/delivery/attention.go)
tracks which messages reached the model on the successful attempt of each round.
A leased delegate resolves those rows at turn exit even if a later step failed.
Restore re-arms pending rows from the journal without constructing a provider
runtime. Root receivers have no delegate aggregate and write consumed markers
to the transcript only when the turn succeeds.

**Who drains where.** `drainPendingWatchSends` runs only from loop-owned boundaries:
between tool rounds (`injectPostToolSteering`, `agent/session_tool_round.go`), at the
processing-finish boundary (`finishProcessingAtBoundary`, `agent/session_state.go`),
in the notification-accept path (`acceptNotificationInput`), and after restore /
history-repair (`agent/session_compaction.go`). Caller-targeted sends ride the
notification queue as wake tokens keyed by watch ID; the accept path deduplicates them
against current pending state and settles delivery in that turn. Stable
delegate-source deliveries bind the typed `dlg_...` source/receiver through the
controller and append durable attention to the receiver transcript; they do not
resolve an activation job.

**The wake path.** `jm.wake` (wired to `Session.notify` at construction,
`agent/session_init.go`) → `Session.notify` (`agent/session.go`) → the server's
input channel → an `EntryNotification` (`agent/session_lifecycle.go`) that runs the
accept path. The same entry kind consumes transcript-backed root delegate
attention after a successful turn and durable resolution append. An empty
accept is otherwise a no-op that still calls
`finishProcessingAtBoundary` → `drainPendingWatchSends` (`agent/session_lifecycle.go`),
so a wake carrying only already-settled shell/watch bookkeeping can finish with
zero model turns; model-bound transcript attention always runs the owner turn.

**Session lock contract.** `Session.mu` guards the session's mutable state; the full
list and the ordered lock pairs live in the `Session` struct comment
(`agent/session.go`). Ordered pairs, outermost first: `responseSideEffectsMu > mu`,
`delegateDeliveryMu > mu`, `metaSaveMu > mu`, `goal.Runtime.mu > mu`,
`notes.Runtime.mu > mu`. `delegateDrain` and `childCommittedSendMu` are leaves.

**The forbidden re-entry.** `responseSideEffectsMu` is held across event emits
(`emitAssistantResponse`, the tool-call-end emit). Observation paths and the `jobManager`'s
retained upcalls (`emit`, `enqueue`, `wake`, `forward`) may take **only** leaf locks
(`s.mu`, `eventsMu`, `pendingJobNotifsMu`) — never `responseSideEffectsMu`. The documented
lock order is `responseSideEffectsMu > mu` (`agent/session.go`), so a leaf-lock upcall
from an emit context is order-consistent; re-taking `responseSideEffectsMu` on the emitting
goroutine would self-deadlock (Go mutexes are not re-entrant). The enforcement is
structural, not by discipline: `jobManager` has **no** `send` closure back into `Session`,
so an observation path *cannot* deliver — only queue and kick.

This rule exists because an event observer that delivered synchronously once wedged a live
session (`docs/specs/2026-06-12-job-control-watch-deadlock-design.md`): a caller-targeted
watch fired while the session emitted an assistant event under `responseSideEffectsMu`, and
the delivery path re-acquired the same mutex on the same goroutine. If you add a new event
observer, it records intent and wakes — it does not mutate the session.

### Drive-down: how a subagent's mailbox gets drained

The wake path above drains the **root** — its server submits the `EntryNotification`. A
subagent session has no server of its own, so the same question recurs one level down: who
wakes a child that has undelivered attention sitting in its own mailboxes? The answer is
**drive-down**: a parent drives its direct children at its own loop boundaries, the same way
its server drives it.

> **A parent drives its children; the root is driven by `serve.go`; the tree is therefore
> eventually-driven, level by level. The mailbox invariant holds at every depth.**

A parent drains its own watch outbox in `drainPendingWatchSends`, and at the tail of that
same boundary it calls `driveChildrenWithUndeliveredAttention` (`agent/session_watch_drain.go`).
That scan reads each direct child's mailboxes as **signal only** — a queued owner
notification (`peekNotifications`) or pending watch sends (`hasPendingWatchSends`) — and, for
any child with undelivered attention, calls `driveSubagentNotificationTurn`
(`agent/subagents.go`). The drive launches **one** notification turn on the *child's own*
loop (`ProcessInputKind(..., EntryNotification)`), so the child's own `acceptNotificationInput`
drains the child's own mailboxes. The parent never appends to, steers, or mutates the child;
it only **runs** the child, and the child's loop delivers. A child's terminal notification
firing also kicks its parent directly — `SetNotifyFunc(func() { s.driveChildIfNotStopGated(sub) })`
(`agent/subagents.go`) — so a child wake propagates up to the parent's boundary the same
way the root's `jm.wake` propagates to its server. The drive mints no job record and arms
nothing new; it is the child processing its own durable attention, using the
separately bounded tree-wide drive counter for the turn's duration.

So the invariant — *observation records durable intent and wakes the owner; only a session's
own loop mutates that session* — holds unchanged at every depth. At depth 0 the server is the
driver; at depth N the parent is. A deep idle tree is woken level by level: the root drives the
coordinator, the coordinator (now running) drives its worker at *its* next boundary, and so on.

**The notification rule, stated plainly: every shell job notifies only its OWNER,
and every delegate notifies only its direct owner.** A subagent's shell jobs
notify the subagent, never its ancestors. A forwarded copy of a child-owned terminal that
lands in an ancestor's store is a **drive signal**, not a render target: the ancestor is *not*
interrupted about a job a descendant created — it drives the descendant so the descendant
renders its own notification (`forwardEvent` returns before `enqueue` when
`rec.OwnerSessionID != jm.sessionID`, `agent/jobs_nested.go`; the restore path filters
the same way at `agent/jobs.go`, so there is no restart wake-storm). A parent still
**renders** its own shell terminals and stable `<delegate-notification
delegate_id="dlg_...">` attention for direct delegates. Delegate notifications
never masquerade as `JOB_FINISHED` or `<job-notification>`. Ancestors retain on-demand visibility
into the whole subtree through `job_list(include_descendants=true)`, which walks the live tree
at read time rather than pushing notifications upward. This realizes the durable principle that
an agent is never interrupted about a *subagent's* children: attention escalates only one honest
level (the `child unreachable:` fallback when a child cannot be driven,
`renderUnreachableChildPendings`, `agent/session_watch_drain.go`).

**Shell events travel one hop.** A child's `jm.forward` calls its direct
parent's `forwardEvent` in [jobs_nested.go](../../agent/jobs_nested.go).
The parent keeps a journal copy. It does not forward that event to the
grandparent. For deeper discovery `job_list(include_descendants=true)`
walks live sessions. Stable delegate identities and state come from
the root delegate journal and controller.

A [shell output read](job-control.md#reading-job-output) takes a different
path. Given the full job ID, `read_transcript` looks up the owner's
journal and retained bytes even after the process exits. A forwarded
record alone cannot recover missing output.

## Keeping architecture current

Update this reference and the [subsystem map](../product/subsystems.md) when module,
process, contract, or recovery ownership changes. Keep the workspace inventory in
`go.work`, module dependencies in `go.mod`, and gate membership in the Makefile
consistent. Use [development gates](../developing-evener/README.md) for validation;
this guide describes structure and does not certify a particular build or release.
