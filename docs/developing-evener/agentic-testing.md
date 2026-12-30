# Agentic end-to-end testing

Use this guide to run a [scenario](../../test/scenarios/README.md) against
a disposable hub and real Evener daemons. For browser and AppWire checks,
start at the [setup checklist](#setup-checklist). For a failed assertion,
see [Debug a session](debugging.md).

## Memory evidence: deterministic plumbing versus live behavior

Default memory tests supply fixture-owned memory/history/workspace roots and a
scripted provider only at the LLM boundary. `agent/session_memory_test.go`
drives real `ProcessInput`, native read/edit/search tools, persistence,
retention and artifact recovery. `TestMemoryGardeningSkill` proves real
`use_skill` activation and a focused correction, not that a live model chooses
to garden. `TestMemoryContextProjection` verifies persisted lower-trust
user-source context and existing CLI/AppWire display mapping.

`TestMemoryGenericDelivery` produces and compares
`agent/testdata/toolwire/memory.json` in the existing toolwire format. Regenerate
only that recording with:

```sh
GOPROXY=off GOMAXPROCS=4 go test -p 2 ./agent -run '^TestMemoryGenericDelivery$' -count=1 -v -update-wire
```

Check it without `-update-wire`. Its actual session-produced oversized
`memory_read`/`memory_search` results and `read_transcript` recovery pass through
existing shared hydration, browser generic tool bodies, native row/evidence
rendering and the shared transcript adapter. Normalize only nondeterministic
capability IDs and runtime times; keep output and reference relationships.
Renderer unit checks are not physical-device or browser end-to-end evidence.

Live recall/correction comparisons answer a different question: whether the
model uses memory effectively. They require explicit `EVENER_LIVE_TESTS=1`,
fixture-only memory/history/config/workspaces/auth, held-out verifier isolation
and predeclared model, effort, request/tool-round/time budgets. No credential
alone enables them. Enforce shared logical-call and HTTP-attempt admission
budgets across retries and descendants before paid requests. Report observed
usage and known-price cost honestly; do not imply a hard token or money cap
where the provider offers none. Stop on infrastructure failure rather than
adding arms or silent retries. Deterministic green checks do not establish a
live recall advantage, and an unrun evaluation has no result.

### Bounded memory fixture pairs

`TestMemoryEvalAdmission` and `TestMemoryEvalIsolation` exercise real sessions,
children, auxiliary naming, Responses retry/cancellation and Linux bwrap file
and shell confinement. Positive-controlled inotify observations cover ambient
memory/history/config decoys. Scripted tests forbid completion HTTP except for
their local scripted server. `TestMemoryEvalEpisodes` runs the real checker and
independent verifier-only Go tests through recall A/B and correction A/B/C,
enabled then disabled for each pair. Each fresh session retains its arm's actual
transcripts, with the same ordinary recall tools. These are plumbing checks,
not evidence that a live model learns, retrieves or corrects memory.

The evaluator captures and validates the compiling Go version before TestMain
isolates HOME/XDG. When a trimpath build has no runtime GOROOT, Go's own exact
version resolver selects an already installed/cached toolchain with GOPROXY=off,
not a download or a machine-specific path. That root is reused for restricted
read grants, fixture checkers and held-out tests. The ambient-read observer is
the already-built test binary re-executed as a watcher, so it compiles nothing.
Fixture execution keeps GOTOOLCHAIN=local and network access disabled.
Both ordinary `go test` and direct installed-Go launchers are qualified offline.

The verifier uses real `go test -json` run and terminal pass/fail events for
every expected held-out test, plus a matching package result and exit status.
Completed assertion failures remain behavioral task failures. Compiler/setup
errors, missing/skipped tests and incomplete output are infrastructure errors.
An initial verifier infrastructure error stops before session/model dispatch.
A final verifier infrastructure error stops before another stage or pair.
The shared terminal error also refuses further admission, with no retry.
Stage deadline exhaustion remains a planned budget limitation, not a pass.

The expensive checker, verifier and scripted episode self-tests require the
`eval` build tag. Session and child isolation, cancellation, credential
privacy, source discovery, route/model admission, redaction and spending
controls remain in the default suite. The tag does not enable live requests;
the live evaluation still requires its explicit opt-in.

Run offline with the repository's Go toolchain. Host-dependent isolation and
episode cases skip without working Linux bwrap, while source, route and pure
admission checks remain active. Opted-in live evaluation refuses an unsupported
host before source discovery or paid work, with no isolation fallback:

```sh
env -u EVENER_LIVE_TESTS GOPROXY=off GOMAXPROCS=4 go test -tags eval -p 2 ./agent -run '^TestMemoryEval' -count=1 -v
env -u EVENER_LIVE_TESTS GOPROXY=off GOMAXPROCS=4 go test -tags eval -race -p 2 ./agent -run '^TestMemoryEval' -count=1
env -u EVENER_LIVE_TESTS GOPROXY=off GOMAXPROCS=4 go test -p 2 ./agent -run '^TestMemoryEvalLivePairs$' -count=1 -v
```

The last command skips before provider-config/auth discovery. Only after offline
qualification, independent implementation review and controller authorization:

```sh
EVENER_LIVE_TESTS=1 go test ./agent -run '^TestMemoryEvalLivePairs$' -count=1 -timeout=26m -v
```

One serial test owns exactly two sequential pairs on
`codex-jesse-at-pr/gpt-6.1-sol`, effort `high`. Shared admission caps logical
calls and completion HTTP attempts separately at 96 across roots, children,
auxiliaries and provider retries. Stage request/HTTP/tool-round caps are recall
8/10 and correction 8/12/10, with nested stage/arm/run deadlines of 3/6/24
minutes. Root turn retries and model fallbacks are disabled. Naming retains its
own retry policy, but a shared terminal infrastructure failure cancels admitted
work and refuses subsequent logical/HTTP dispatch and stages. Planned budget
and context stops remain distinct. An expired or exhausted stage is not retried.
The outer 26-minute timeout adds no request time.

After that gate, the evaluator privately copies only the selected
`providers.toml` and `auth/codex-jesse-at-pr.json`, byte-for-byte, before offline
resolution. Opt-in source paths are captured before TestMain resets HOME/XDG,
without opening files. Ordinary startup selects no sources. Present-empty
`EVENER_PROVIDERS_CONFIG` refuses without fallback.
Private directories/files use 0700/0600 and are outside every agent grant.
Auth is call-scoped, never a mutation of `DefaultCodex.StateDir`; refreshed
copies are not synced back. Missing auth or an unexpected route fails without
a paid availability probe. All disposable fixture roots are inspected before
cleanup, after joined work. Credential-redacted evidence is retained in the
printed `memory-eval-evidence-*` directory outside agent grants.

Evidence separates executed task checks from capture, retrieval, application
and correction tool/file grades. Root tool observers retain specific memory
commit before/after bodies and checker bytes without replacing tool results.
Only relevant returned lesson text, supported standalone checker invocations
and rule-changing commits in the observed order earn positive grades. Arbitrary
Markdown remains legal. Other prose, command forms, repeated ambiguous calls
and unobserved descendant commits remain explicitly unproven with raw evidence.
Automatic index-only retrieval is not credited by the explicit-tool oracle.
Observed final-response usage includes auxiliary calls, but unfinished-response
usage and cost without a cited price remain unknown. Cancellation does not
prove billing stops. Two pairs cannot establish reliability or savings.
The retained repaired-harness comparison is a valid negative result: the opt-in
command exited 1 although all ten final stage checks actually executed and passed
18 held-out tests. All ten model sessions hit their logical-call caps without
normal completion. No native memory calls occurred, and every wiki snapshot was
empty. The run used 96 logical calls and, separately, 96 completion HTTP attempts,
accounted for by 86 root responses and ten naming auxiliaries.

Seven successful visible checker calls used export-style environment setup that
the narrow application oracle does not credit. Those checks prove execution,
not memory application or benefit. Recall, correction, reliability and savings
remain unproved. Initial verifier diagnostics and the exact live wire tool
advertisement were not retained. The retained run predates the collector
`completed` assignment, so its constant false values are not evidence.
`completed` records whether the latest observed session-input boundary was
successful; it is not task outcome evidence, and duration is timing, not
outcome. Actual terminal events and elapsed timings are used.
Infrastructure-stop diagnostic retention also remains limited. Historical invalid
attempts remain in retained reports, not evidence of a valid comparison. Any
later live run needs fresh controller authorization and valid executed held-out
checks, not an automatic retry or changed success threshold.

## Setup checklist

Use a fresh Bash shell with `jq` and `curl` at the repository root.
Use a separate fixture for each scenario unless they share a hub.
Keep the run directory and all startup output private. The scripts
print credentials that allow command execution. Disable shell tracing
and keep this output out of CI logs, chat, and screenshots.

`e2e_isolate_home` points `HOME` at the fixture and clears XDG roots,
state and run directory overrides, hub connection variables, and
provider and credential file overrides. It leaves provider API keys
in the environment. Use a clean environment without personal credentials.
For a scenario that needs a live account, obtain authorization and
configure only that account in an isolated fixture. Never switch to a
personal hub to get around missing credentials.

### Start a disposable hub

For a turn that stays active long enough to test Send, Steer, and Stop,
use the local scripted provider. From a private terminal, run

```bash
scripts/e2e/e2e-webui-turn-controls.sh --hold 5 --rounds 4
```

The script builds the web app, then embeds it in the Go executable.
It starts the provider and hub on separate loopback ports selected by
the OS. It also creates a project with `NOTES.md`. Select the
`fake/fake-test-model` model. Each model round pauses for five seconds
in this example. Use `--background-job` for a session that goes idle
with a job. The job waits for `release-the-job` in the session's working
directory. Use `touch "$tmpdir/release-the-job"` for the scratch directory
below. The script's printed command assumes you chose `$run/workspace`.

Both processes stay up after the script returns. Set a deadline for the
scenario and follow the [cleanup recipe](#cleanup-recipe) even on failure.

### Use another provider

The scripted fixture offers one model. For a model switch, use a
provider that lists two different model IDs, for example a local
[Ollama server](../ollama.md) with two tool-capable models. Check
`/v1/models` on that server first.

Run `make build` before changing homes. In a fresh Bash shell at the
repository root, follow the [disposable hub isolation rules](testing.md#a-disposable-hub-needs-its-own-home).
This version copies the executable into the run directory so cleanup
can check process ownership.

```bash
set -euo pipefail
SCRIPT_NAME=manual-hub
repo_root=$PWD
. scripts/lib/e2e-lib.sh
e2e_make_run_dir evener-manual .manual-hub
readonly owner_run="$run"
trap '(e2e_stop_run "$owner_run" .manual-hub "$owner_run/hub.pid")' EXIT
cp ./evener "$run/evener"
e2e_isolate_home "$run"
```

Configure the test provider in the new `$HOME` if needed. Keep this
shell open for the whole run. Start the hub, then go straight to
[Verify the running hub](#verify-the-running-hub).

```bash
"$run/evener" hub -addr 127.0.0.1:0 -evener "$run/evener" >"$run/hub.log" 2>&1 &
hub_pid=$!
printf '%s\n' "$hub_pid" >"$run/hub.pid"
e2e_wait_for_port "$run/hub.log" "$hub_pid" hub
TOKEN=$(cat "$HOME/.local/state/evener/auth-token")
```

### Handing this hub to a sibling card

The owner sets `EVENER_E2E_RUN` to the absolute run directory printed by
the fixture. Share that path only with trusted sibling scenarios. Each
sibling runs the following in Bash with `jq` and `curl` installed. The
owner of a scripted fixture does the same. Exit on any failed check.

```bash
set -euo pipefail
run=${EVENER_E2E_RUN:?set the fixture run directory}
. scripts/lib/e2e-lib.sh
e2e_isolate_home "$run"
kill -0 "$(cat "$run/hub.pid")"
TOKEN=$(cat "$HOME/.local/state/evener/auth-token")
```

### Verify the running hub

A PID alone cannot identify the server. Before sending credentials,
use the fixture's executable in the same shell to verify the endpoint
and match its boot ID to the health report.

```bash
endpoint=$("$run/evener" hub endpoint --json)
HUB=$(jq -er --argjson pid "$(cat "$run/hub.pid")" \
  'select(.state=="running" and .running.pid==$pid) | .running.local_url' <<<"$endpoint")
PORT=${HUB##*:}
curl -q --noproxy '*' -fsS --max-time 10 "$HUB/api/health" |
  jq -e --arg id "$(jq -er .running.boot_id <<<"$endpoint")" '.boot_id==$id'
```

For browser scenarios also check `web_app_built` on `/api/health`.
Repeat discovery after any restart.
The owner stops the hub once every sibling has finished.

## Testing against a rate-limited provider

To test retry and liveness behavior, start this fixture in place of the
turn controls fixture. Run `make build-web` first if the test needs the
browser. The rate-limit script compiles Go against the existing web build.

```bash
scripts/e2e/e2e-ratelimited-provider.sh --retry-after 5
```

Use the same endpoint check with this run's directory. Choose
`ratelimited/fake-model`. The local provider serves `/v1/models` and
returns HTTP 429 with `Retry-After` for completion requests. Drive the
session through AppWire even if the script suggests a REST call.

## Hermetic workdir per scenario

Give each scenario an empty work directory and state directory. In the
turn controls fixture, copy `"$run/workspace/NOTES.md"` into the work
directory if the scenario needs it. Write any project `AGENTS.md` before
starting the session.

```bash
tmpdir=$(mktemp -d "$run/work.XXXXXX")
state=$(mktemp -d "$run/state.XXXXXX")
```

Pass `tmpdir` as `cwd` and `state` as `launchOverrides.env.EVENER_STATE_DIR`.
The latter directs session state to the scratch directory. Daemon logs
remain under the hub's run directory. Keep the same `state` for doctor
commands on that session.

## Starting a session via AppWire

The shipped web UI starts sessions with the typed AppWire
`thread/start` method. For a browser-free scenario, build the method's
camelCase parameter object and send it over the authenticated AppWire socket
described in [Driving AppWire directly](#driving-appwire-directly-the-browser-free-lever).
Set `prompt` and `model` for the scenario. Leave `mutation` unset for
one attempt. To retry safely, set `mutation` to a unique nonempty ID
before the first request. Reuse that ID and the same request body for
every retry of this creation.

```bash
params=$(jq -n \
  --arg prompt "$prompt" \
  --arg model "$model" \
  --arg cwd "$tmpdir" \
  --arg state "$state" \
  --arg mutation "${mutation:-}" \
  '{
    harness:"evener",
    clientMutationId:$mutation,
    cwd:$cwd,
    input:(if $prompt == "" then [] else [{type:"text", text:$prompt}] end),
    model:$model,
    launchOverrides:{env:{EVENER_STATE_DIR:$state}}
  }')
```

Send the resulting object as `params` in a `thread/start` request
after `initialize`. Use a fresh RPC envelope `id` for each request.
Save `result.thread.evener.ref`, which takes the form `local:<SID>`
for a local session. If the initial input produced a turn, also save
`result.turn.id`. The hub uses a separate mutation ID to start that turn.

### Polling for state transitions

Poll `thread/read` with a deadline. Compare `result.thread.status.type`
to the [wire constants](../../appwire/types_protocol.go). The hub maps
some values to display states. For example, `systemError` becomes
`errored` and `closed` becomes `ended` in `hubcore.NormalizeState`.
A running turn reports `active`.

```json
{"id":3,"method":"thread/read",
 "params":{"ref":"local:<SID>","includeTurns":false}}
```

Use status to decide whether work continues. Across back-to-back
turns, `activeTurnId` can disappear between `turn/completed` and
`turn/started` while the status stays `active`.

For queue and mutation checks, inspect `result.thread.evener`. Look
for `mutationStateAuthoritative: true` on a live read. A missing
`queue.depth` there means zero. If `waitingInputUnknown` is true, the
reader could not determine which inputs still wait. Keep the uncertainty
until you can check a live snapshot.

### Session operations

For a follow-up turn, put the current `result.thread.evener.instanceId`
from `thread/read` in `expectedInstanceId`. A clear can replace the
instance behind the same `ref`. Use a fresh `clientMutationId` for a
new action. Preserve that ID and the exact payload on a retry.

```json
{"id":4,"method":"turn/start",
 "params":{"ref":"local:<SID>","expectedInstanceId":"<current instance>",
           "clientMutationId":"<new mutation ID>",
           "input":[{"type":"text","text":"Continue"}]}}
```

These IDs also apply to steering, interrupting, queueing, draining,
and clearing. For `turn/drainAsSteer`, supply `expectedQueueRevision`
from `result.thread.evener.queue.revision`. See
[`ValidateMutationParams`](../../appwire/protocol.go) for each method's
required fields. Recheck the state after a refused precondition.

| Operation | AppWire method |
|---|---|
| read status/details | `thread/read` |
| list tasks | `evener/tasks/list` |
| start a follow-up turn | `turn/start` |
| interrupt | `turn/interrupt` |
| compact | `thread/compact/start` |
| shutdown | `thread/shutdown` |
| clear | `thread/clear` |
| fork | `thread/fork` |
| change model | `thread/model/set` |
| change reasoning effort | `thread/reasoning-effort/set` |

Use `evener/thread/name/set` with `{"ref":"local:<SID>","name":"<new name>"}`
to rename a session. The web client deletes a session with
`evener/session/delete`. Check `skipped` for a live or reserved target.
The `/s/` page and image routes do not accept these session operations.

Steer, queue, and drain-as-steer likewise use `turn/steer`,
`turn/queue`, and `turn/drainAsSteer` (`appwire/types_protocol.go`).
Drive the composer to test user-visible behavior. Drive AppWire
directly to check protocol behavior.

### Driving AppWire directly (the browser-free lever)

Open `ws://127.0.0.1:$PORT/rpc` from a client that can send the
`Authorization: Bearer $TOKEN` header. Use the verified port and the
token from the isolated home.

Omit the `jsonrpc` field. `Message.UnmarshalJSON` rejects it and the
connection can close before you receive a reply. Initialize the socket
with the current protocol version.

```json
{"id": 1, "method": "initialize",
 "params": {"protocolVersion": "evener-appwire-v7",
            "clientInfo": {"name": "scenario", "version": "0"},
            "capabilities": {"experimentalApi": false}}}
```

`protocolVersion` is the hub's current `ProtocolVersion` in
[`appwire/types_protocol.go`](../../appwire/types_protocol.go). The hub refuses an
older announced protocol version.

Notifications for other threads arrive interleaved with your responses,
so match each reply to its request by `id`.

Navigation reads use the same socket and method catalog. The
[navigation capability and request types](../../appwire/types_session.go) use
representation version 3 independently of the connection protocol version.
Each line below is a separate `evener/navigation/read` parameter object.

```json
{"representationVersion":3,"resource":"manifest"}
{"representationVersion":3,"resource":"section","section":"live","offset":0,"limit":50}
{"representationVersion":3,"resource":"pin_catalog","offset":0,"limit":100}
{"representationVersion":3,"resource":"pin_section","sectionId":"<id>","offset":0,"limit":50}
{"representationVersion":3,"resource":"catalog","catalog":"projects","offset":0,"limit":100}
{"representationVersion":3,"resource":"project","projectKey":"<key>"}
{"representationVersion":3,"resource":"project_page","projectKey":"<key>","tier":"current","offset":0,"limit":50}
{"representationVersion":3,"resource":"location","ref":"local:<session-id>"}
```

The response has `status`, `generationId`, `revision`, and `etag`. For `ok`,
`representation` identifies the normalized `snapshot` or `delta` in `data`.
Supply the exact previous `{generationId,revision,etag}` as `base` to request
conditional revalidation. A delta names the base it extends. `not_modified`
and `gone` omit `data`. A missing retained delta base yields a fresh snapshot.
These rules are owned by the
[navigation service](../../cmd/evener-hub/navigation_service.go).

Navigation lists root sessions and carries compact own-session job/watch counts
and a bounded running-command description. It has no per-session `subagents`
resource or job/watch detail arrays. Use the explicit session activity methods
in the [AppWire catalog](../appwire-protocol.md) for those collections. A
`location` read answers navigation placement rather than activity ancestry.
There is no HTTP `/api/navigation` equivalent.

For a control that requires a new session before its first turn, use
`input: []`. This omits the initial turn. The local launch still checks
provider configuration and can require credentials. Use a scripted
provider for an offline test.

## Auditing sidecar scenarios

Compare the parent and observer records using the [watch inspection
steps](#inspecting-watch-sidecars). For a scenario that expects a
callback, check whether the parent polled with `job_list` or
`read_transcript` before the callback. Count those calls separately
from later investigation.

## Keep a turn active

Use the turn controls fixture's `--hold` and `--rounds` flags. Verify
`status.type` before and after acting. For a live model evaluation,
project instructions can ask the agent to pace its work, but they cannot
guarantee a time window. Record the actual timing and any missed action.

## Driving the web UI

Use the DOM for what the user can see and AppWire for what the daemon
reports. The React app has no public `window.EvenerRenderer` or
`window.EvenerAppwire` interface. A lookup against a missing global can
silently report an empty result.

### Coordinate browser ownership first

Use a separate browser process and disposable profile for the run, or
serialize access to the shared browser with one designated verifier.
Changing a shared server's profile can redirect other agents. Never
call `set_profile` there, clear shared state, or reuse someone else's
tab. See [agent fleets](conventions/agent-fleets.md).

Check the origin and decoded path before each action and measurement.
If someone else can type into the same window, read back the value
before submitting. Background tabs can delay rendering. If you lack
exclusive use of a test tab or cannot identify its session, report
which browser checks remain unverified. A component test can cover
the logic without establishing what happened in a live browser.

### Authenticated navigation

Use the fixture's private sign-in link in the test browser. The web
fixture prints a link that contains its hub token. Keep it out of
captured browser history, shared profiles, and test reports. For a
single-use link, run `"$run/evener" hub login-url` in the isolated home
and complete sign-in in that browser.

Open `$HUB/s/local:<SID>` with the session ID returned by AppWire.
A bare ID lacks the host prefix the client router expects. A successful
HTTP response can still be the app shell for an unknown route.
Compare `decodeURIComponent(location.pathname)` to the expected path
because `paneToURL` can encode the colon as `%3A`.

### The selector map

Use accessible roles to drive controls. Where several controls share a
role, scope the query to the session and use its `data-testid`. Check the
[frontend source](../../cmd/evener-hub/frontend/src) when adding a case.

| Area | Useful hooks | What to verify |
|---|---|---|
| Composer | `composer-input-card`, `composer-attach`, `composer-submit` | Inspect the draft and attachments. Send can start a turn or queue work, subject to capabilities and recovery state. |
| Turn controls | `composer-steer`, `composer-stop` | Check both the expanded composer and session menu. The inline control can be absent even on a connected session. |
| Goal | `current-work-goal`, `current-work-goal-value`, `current-work-goal-status` | Verify the current goal and its status separately. |
| Pending work | `pending-row-stack` | Inspect the visible `li[data-kind]` rows. Read `queue.depth` on the live thread for the daemon queue. A message can remain queued after the daemon acknowledged it. |
| Sessions | `[data-session-ref="local:<SID>"]`, `rail-row-title`, `rail-row-signal`, `rail-row-overflow` | Select by reference. A quiet session can have no signal. |
| Transcript | `transcript-row`, `user-message-item`, `agent-message-item`, `steering-item`, `turn-failure` | Several mounted rows can share a `data-turn-id`. Virtualization can leave other rows outside the DOM. |
| Tools | `tool-row`, `tool-call-item` | Check `data-tool-name` on the call item. Use doctor for a whole-session count. |
| History | `load-older-row`, `load-older-retry`, `new-content-pill`, `seen-divider` | Check which history window the browser loaded. |
| Attachments | `image-gallery-thumb`, `image-gallery-lightbox-img` | Open the image and verify the selected item. |
| Session settings | `session-chrome`, `status-row`, `model-switch-trigger`, `model-switch-value` | Confirm the affected pane and model. |
| New session | `spawn-prompt-card`, `spawn-controls`, `spawn-model-trigger`, `spawn-effort`, `spawn-submit` | Pick a model and effort before submission. |

Check `enterToSend` before testing the keyboard. With it on, Enter sends
and Shift+Enter inserts a newline. With it off, Enter inserts a newline
and Shift+Enter invokes the steer handler. Ctrl+Enter or Command+Enter
submits. Completion menus and input method composition can consume
Enter first. Type `/` for inline completion and use Ctrl+K or Command+K
for the command palette.

[`decideSteerRoute`](../../appwire-client/typescript/submitRouting.ts)
chooses the drain route for a nonempty queue or staged attachments.
Otherwise it selects steering for text or selected skills. An empty
composition with no queue needs no request. The action still depends
on active state, capabilities, and recovery checks.

### Seeding preferences before the first load

Seed preferences in the disposable browser on the test origin, then
reload. The [preference store](../../cmd/evener-hub/frontend/src/stores/prefs.ts)
reads these Boolean values as strings. Title notifications default to on.
Favicon, OS, and sound notifications default to off. Existing choices
override those defaults.

```javascript
localStorage.setItem("evener.prefs.notificationsTitle", "1")
localStorage.setItem("evener.prefs.notificationsFavicon", "1")
```

Rail expansion uses its own JSON value under `evener.rail.expanded.v1`.

### Check optimistic updates

To prove a pending row appears before acknowledgment, use a controlled
transport in a browser test. Hold the response and any notification
that could confirm the mutation. Trigger the action, wait for the
pending row, then release the acknowledgment and check the resulting
state. React can commit after the click handler returns. A synchronous
DOM sample can miss the row, and a fixed delay cannot prove ordering.

In a live scenario, compare the action, pending row, and `thread/read`
result for the same session. Check for queued, rejected, or uncertain
input before diagnosing a missing acknowledgment. If the action settles
too fast to see the transition, report only what you observed.

## Inspecting transcript and meta on disk

Set `SID` to the local session ID without the `local:` prefix. Use the
same isolated shell, executable, and state directory as the launch. For
a session started without an override, omit `--state-dir "$state"` and
let doctor search the fixture's project directories.

```bash
"$run/evener" doctor locate "$SID" --state-dir "$state"
"$run/evener" doctor transcript "$SID" --state-dir "$state" --format outline --range last:20
"$run/evener" doctor transcript "$SID" --state-dir "$state" --count delegate_send
"$run/evener" doctor mutations "$SID" --state-dir "$state" --json
```

`locate` gives paths. Check whether the requested record actually exists.
Use the typed outline to separate assistant drafts, tool calls, results,
and completion or failure markers. A saved draft can survive an interrupted
response. Check what the user received before counting an answer.

If the fixture recorded private API logs, run
`"$run/evener" doctor apilog "$SID" --state-dir "$state" --json`.
Inspect `calls[].finish_reason`, outcomes, and attempt groups.
Filtering for errors can hide a successful response cut short by a
token limit. A stream can report an error
after HTTP 200. A transcript can lose malformed arguments, and the
diagnostic view omits raw response bodies. State the limit when the
evidence cannot distinguish truncation from invalid output.

## Falsification debugging — when an assertion fails

Follow [Debug a session](debugging.md) to test one explanation, identify
the failing layer, and rebuild the code that ran. The hub logs to
`$run/hub.log`. Use the daemon launch entry there to locate the session's
own log. Keep both logs private.

## Inspecting watch sidecars

Read the parent and observer separately. Use the observer's transcript
reference from `tree` as `OBSERVER_REF`. These commands assume the
scenario used one isolated state directory for both.

```bash
"$run/evener" doctor watches "$SID" --state-dir "$state" --json
"$run/evener" doctor tree "$SID" --state-dir "$state" --observers
"$run/evener" doctor transcript "$SID" --state-dir "$state" --format outline --range last:80
"$run/evener" doctor transcript "$OBSERVER_REF" --state-dir "$state" --format outline --range last:80
"$run/evener" doctor transcript "$OBSERVER_REF" --state-dir "$state" --count delegate_send
```

Check the event selected, observer readiness, actual delivery, and
response in order. A delivered end notice can mean the watch ended
without a match. A callback can arrive before the parent's final
message. A scripted completion marker alone proves neither delivery
nor useful work. Record premature polling and unnecessary tool calls
separately from the scenario's pass condition.

## Cleanup recipe

Shut down each session you created with `thread/shutdown` over the
authenticated AppWire connection. Wait for the reply. Close the test
tab and preserve any required evidence privately.

For a **manual hub**, exit the owner's Bash shell. Its exit trap
checks the `.manual-hub` marker, stops the run's daemons and the hub
at the captured PID, and removes the directory. The scripted fixtures
use different markers.

For the **turn controls fixture**, run this in the original build shell
at the repository root.

```bash
scripts/e2e/e2e-webui-turn-controls.sh --stop "$run"
```

For the rate-limit fixture use `scripts/e2e/e2e-ratelimited-provider.sh --stop "$run"`.
Exit any shell whose `HOME` pointed into the fixture.

## Quick reference

- To find the current origin, check `"$run/evener" hub endpoint --json`
  with the isolated home. Use the verified port for `/rpc`.
- To follow up, send `turn/start` with the returned `ref`, the current
  `expectedInstanceId`, a fresh `clientMutationId`, and `input`.
- To cap recursive delegation at launch, set `launchOverrides.maxSubagentDepth`.
  The default is two levels. A cap of one makes every delegate a leaf.
- To inspect recorded work, use `doctor locate`, `transcript`, `jobs`,
  `watches`, and `mutations` against the same state directory.
