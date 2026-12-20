# ACP harness launch diagnostics

Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start: one diagnostic, captured when a launch fails and rendered in every Evener surface.

Builds on #9020 as implemented in #9037 (`docs/superpowers/specs/2026-12-18-acp-operator-owned-harnesses-design.md`). Evener installs and pins only the ACP connectors (`claude-agent-acp`, `codex-acp`, `pi-acp`) under `<state root>/harnesses/<id>/bin`. The agent, and the Node a node-based connector runs on, are the operator's and resolve on the hub process's absolute `PATH` entries. OpenCode and Antigravity speak ACP natively and resolve their one command on `PATH`; a manual entry resolves its own command. #9037 already reports what will run (`InventoryEntry`: connector path and pinned version, agent path, source and version, a missing operator program with its install pointer, a blocked publication, leftovers) and carries a missing program on hub launch refusals (`acpprofile.MissingError`, `appwire.HarnessMissingErrorData`). This design reuses those facts and adds what is still absent: why a harness that resolved failed to start or keep running.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener ran, how far it got, what it said, and what it was shadowing. Today they get `Connection did not open.` or `Internal error` and fall back to `evener serve` plus `ps`. #9021 is the motivating case: a bundled `pi` other than the operator's newer one ran, the operator's extensions failed to load, and the session died at `session/new` with no visible reason. #9037 removed that cause, and the same shape remains: two copies of an agent or Node on the hub service's `PATH`, a connector newer than its agent, an agent installed for an interactive shell only and invisible to the hub service, an agent that rejects the operator's configuration. Two facts diagnose that class: which copy resolved and what it shadowed, and the harness's own stderr.

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why the evidence is missing today

A doctor subcommand added on top of today's code would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: stderr goes to the null device for every launch.
- `rpcError` (`session.go:83-89`) replaces every non-auth peer error with a fixed fallback.
- `acpprofile.Lookup` names a missing agent or Node (`*MissingError`), but a disabled profile, an absent or blocked connector and an unknown id all return the same `os.ErrNotExist` (`profile.go:174-198`), and the hub's `lookupACPProfile` flattens a registry error to `errACPRegistryUnavailable` (`cmd/evener-hub/app_models.go:765-775`).
- Only an auth refusal (exit 80) or a process that never started (exit 81) counts as a refused start (`cmd/evener-hub/spawn.go:73-79`). Every other failure, including a crash before `initialize` and #9021's error reply to `session/new`, is marked uncertain and its draft is retry-blocked (`app_threadlifecycle.go:219-226`).

## Goals

- Every failed harness launch (session start or resume, delegated child, Settings check) produces a structured diagnostic: what ran, where it came from, what it shadowed, the step that failed, whether Evener ended the process, and the harness's own output.
- It renders in Settings, in New Session and Resume failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- A fresh start that provably created no session is refused, so the draft stays retryable.
- An agent on the host can run a fix → re-check loop from a terminal.

## Non-goals

- Changing what resolution chooses, the missing-program fact, or the Settings action set (#9037's work).
- Recording or acting on advertised capabilities (#9023).
- Connector/agent compatibility rules (#9023). The diagnostic reports both versions and the harness's own output; it gates on neither.
- `--fix` repairs. Settings owns the connector's Install, Repair and Remove (#9037), safe idempotent repairs belong in automatic recovery, and doctor names the action without taking it.
- Health derived from past failures, or detecting that a failure went stale. A recorded failure never gates a launch; the next launch or Check records the next outcome.
- Diagnostics for the New Session option probe, which is optional by contract (`app_harness_options.go`).
- Capturing non-ACP stdout (the SDK owns stdout; `session.go:197-198`).

## Anti-goals

- Classification that matches vendor text.
- Leaking a secret Evener handed the harness (declared env values, the MCP grant, manual-entry arguments). The `PATH`, working directory and account are diagnostic facts and are shown.
- Vendor text in error strings, which reach logs, wire messages and a delegating parent's transcript.
- A diagnostic path that can block or delay teardown.
- One launch's evidence attached to another launch's error.

## Approaches considered

1. **Doctor-only (the issue's proposal):** cannot show past failures because their evidence was discarded, turns read-only doctor into a launcher, and leaves the UIs at `Connection did not open.`
2. **Capture once, deliver to each consumer (chosen).**
3. **Log-only:** vendor output in the hub log; no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics in the UIs.

## Decisions and contracts this changes

- **Refused versus uncertain for fresh session starts (Jesse, 2026-12-17).** A fresh start is refused when Evener provably created no session and the harness is confirmed exited: `session/new` was never sent (resolution failed, the process never started, it exited, errored, timed out or mismatched the protocol before or during `initialize`, or the `session/new` write failed before the whole request reached the harness), or `session/new` was answered (with an error, or without a session id). It is uncertain when `session/new` was sent and no answer arrived, when an answer follows a stdout line Evener cannot read a line longer than it reads, or a reply carrying a session id that Evener's ACP library would drop (that line may have been the answer), or when the exit could not be confirmed. `*LaunchError` records `sessionNew` as `not_sent`, `pending` or `answered`, and one method, `Refused()`, applies the rule; it replaces the auth-only condition in `Open` (`session.go:110-113`) as the decision. The worker exits 80 for a refused auth requirement and 81 for any other refusal; the 81 constant is renamed from `ExitACPStartFailed` to `ExitACPStartRefused`, and `acpStartRefusalExitCode`'s comment becomes "provably created no session." A `session/resume` error keeps today's handling. Delegated children have no refused/uncertain distinction and use the class instead of `spawnReason` (`serve_acp_delegates.go:953`).
- `docs/product/acp-harnesses.md` ("distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics") is rewritten in phase 1.
- `rpcError`'s invariant holds for every error string; peer messages and data appear only in the diagnostic.
- `appwire/host_request.go`'s catalog rationale ("none exposes a secret the admin families above do not already carry") is amended for `evener/harness/diagnostic`.
- The 2026-12-05 harness-admin design's "Do not display arbitrary adapter output" is superseded for failed launches.
- Unchanged: `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`; `Lookup`'s errors, including `*MissingError`; the hub's `HarnessMissingErrorData` refusals.

## The diagnostic

One Go type and one AppWire type, `HarnessDiagnostic`, in two tiers. `Summary()` builds a new value from an allowlist of the Summary fields, and the renderer renders whatever it is given, so a summary surface renders `Summary()` and a field added later stays out of summary surfaces by default.

**Summary**
- `class`, its next step, `step`, `elapsed`.
- `exit`: code or signal, and `byEvener`, true when Evener initiated the kill (`Close`, the bind deadline, or cancellation of the launch context, which `exec.CommandContext` in `acpprofile/command.go` turns into a direct kill).
- Resolution, from #9037's inventory facts for the profile: `source` (`manual` with the registry path, or `path`), the connector (managed path and pinned version) when the recipe has one, the agent (name, path, `realPath` with symlinks resolved, where a Homebrew Cellar path carries the version), Node when the connector needs it, the missing operator program with its install pointer, and whether the connector publication is blocked. Added by this design: `shadowed`, the other existing copies of the agent and of Node on the same `PATH` entries, each `shadowed` or `not_executable`. Built-in recipe `args` only; manual entries show their registry path.
- Versions: the connector's name and version from `initialize`'s `agentInfo` (ACP's "agent" is whatever speaks ACP: the connector, or a native harness), else the pinned connector version; the agent's version from #9037's bounded `Profile.Version` probe, run after teardown while the failure diagnostic is built.
- `launcher` (`check`, `session`, `resume`, `delegate`), working directory, time.

**Detail**
- The `PATH` the harness received, the host account, and the profile's declared `env` names marked set or unset (never values).
- `peerError`: JSON-RPC code, message, data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.
- `registryError`: the registry's read error, which can quote a mistyped value from a manual entry.

**Classes.** A class names a distinct next step. First match wins:

| Order | Class | Derived from |
| --- | --- | --- |
| 1 | `sandbox_refused` | `admitACPLaunch` refusal (hub) |
| 2 | `registry_unreadable` | the registry could not be read: a parse or validation error, reported with the file's path |
| 3 | `not_enabled` | no manual entry and no enabled built-in has this id |
| 4 | `program_missing` | the inventory names a missing operator program (agent, Node, or a native command); `shadowed` shows any non-executable copy |
| 5 | `connector_unavailable` | a connector recipe whose managed connector is absent or blocked; the next step is the connector action Settings offers (Install connector, Repair, Remove) |
| 6 | `spawn_failed` | `ErrStartFailed` (exec error, such as a manual entry's missing executable) |
| 7 | `login_required` | `ErrAuthenticationRequired` |
| 8 | `protocol_mismatch` | the `initialize` version check, typed |
| 9 | `harness_error` | a `RequestError` at `step` |
| 10 | `timed_out` | a deadline fired with an RPC pending; `step` names it (`Open` has one 30 s bind deadline, `session.go:106`) |
| 11 | `exited` | the process ended without Evener's kill; `step` says before or after bind |
| 12 | `unknown` | anything else, such as `session/new` answered without an id |

Classes 2 to 5 come from the inventory facts when `Lookup` fails, so they agree with what Settings shows for the row.

A launch the caller cancelled (`errSpawnCancelled`, a hub operation's context) produces no diagnostic. A worker the hub stops at its rendezvous deadline is not a caller cancellation: a worker with a hub-named launch file saves its diagnostic even when cancelled, and the hub records it with class `timed_out`, keeping the worker's step, elapsed time, exit and stderr. When the caller's own context is done, the hub removes the launch file without recording. A worker with no hub-named launch file (standalone `serve`, resume, delegates) records nothing on cancellation.

## Capture

The facts come from two places, the profile's inventory facts and the launch's `*LaunchError` (scrubbed where it is built). `internal/acpdiag` owns the diagnostic's types, tiers, rendering and record files, and imports neither `internal/acpclient` nor the ACP SDK, so read-only consumers such as `agent/doctor` build without the SDK. `internal/acplaunch` builds the diagnostic from a launch error and the inventory facts, and every caller forwards it unchanged.

**Resolution (`internal/acpprofile`).** #9037's `registry()` is the single resolution function, and `InventoryEntry` already reports its choices. This design adds two facts there: the resolved Node path, and `Shadowed`, the other existing copies of the agent and Node on the same absolute `PATH` entries, found by the same walk and executable test `resolveCommand` uses, so the copy reported as chosen is always the one launched. `Lookup` keeps its errors. When a launch's `Lookup` fails, the diagnostic builder reads the profile's facts through `Inspect(root, id)` and classifies from them, so the class agrees with the Settings row. The callers that resolve before launching in the worker (`serve_acp.go`'s `open`, the delegate driver's spawn) build the diagnostic this way. No caller builds its own classification. Hub-side resolution and admission refusals (`app_threadlifecycle.go:745`, `spawn.go:307`, `:404`, `:446`) keep #9037's typed refusal and gain a diagnostic only in phase 3.

**Launch (`internal/acpclient`).**
- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB byte-bounded tail buffer, so a chatty harness never blocks. The buffer is a shared mutex-guarded tail writer in `execsupport/` that also replaces `tailBuffer` (`cmd/evener-hub/spawn.go:1055`) and `boundedTailBuffer` (`agent/internal/codemode/pool.go:1195`).
- When a failure diagnostic is being built, finalizing waits for stderr EOF or a 500 ms grace after the reap, then closes the read end. A `Close` after the harness ended on its own waits the same way; a `Close` that ends a running harness closes it immediately. A descendant that escaped the group kill and writes stderr afterwards gets `EPIPE`.
- `startHarness`, `bind`, `initialize` and `supervise` record step, elapsed time, exit, the peer `RequestError`, and `sessionNew` on a `*LaunchError` that wraps the existing sentinels; `Open` returns it instead of today's bare `errors.Join`.
- `LaunchError.Error()` is a fixed message from step and class, so every consumer printing `err.Error()` (`serve_acp.go:246,252`, `app_threadlifecycle.go:216,222`, `serve_acp_delegates.go:947`) carries no vendor text.

**Scrubbing** happens when the `*LaunchError` is built, so the type never holds unscrubbed text. `Open` takes the `mcpServers` env values itself and receives the rest from its caller as `Profile.Secrets(cmd)`: the values of the profile's declared `env` names and the command's arguments. Scrubbing strips ANSI escapes and control characters (keeping newline and tab), forces valid UTF-8, and replaces each secret value with a placeholder, skipping values shorter than 8 characters (so a built-in argument such as `acp` is never replaced). When the stderr tail has wrapped, it starts after the first newline, so a secret cut by the boundary never survives as a fragment. The hub's `redactEnvSecrets` (`spawn.go:1585`) and launchcheck's `redactLaunchCheckDiagnostic` are eight-line loops; sharing a redactor with them would add more lines than it deletes (`AGENTS.md`), so scrubbing keeps its own replacement and only the 8-byte floor matches theirs. Stderr and peer data remain untrusted text that may hold secrets the harness read itself.

## Where each diagnostic goes

**The failing launch's own error.** A failed fresh start or Resume carries its diagnostic (both tiers) as an optional field on #9037's `HarnessMissingErrorData` (`appwire/errors.go`), which keeps `program` and `install` and becomes the one error-data struct for harness launch failures, on whichever error `thread/start` or Resume returns, keyed or unkeyed (`app_threadlifecycle.go:214-230`). TypeScript and Swift clients are regenerated. A hub-side failure has the diagnostic in hand. For a worker failure, the hub picks a per-launch path beside the launch's daemon log (`spawn_daemonlog.go`) and passes it to a fresh-start worker in the `EVENER_ACP_DIAGNOSTIC_FILE` environment variable (an earlier release's worker ignores it, where an unknown flag would stop it; resume and native spawns never get it), and the worker writes the diagnostic there (mode 0600) before exiting; the hub reads it, copies it into the profile history, and removes it with the pending log. A missing file leaves today's error text. The daemon log tail itself is unstructured and unscrubbed, so it cannot carry the diagnostic.

**The thread, when the failure changes the thread.** If a harness dies mid-session, or `session/resume` cannot restore and the thread becomes read-only, the worker stores the diagnostic in the thread's ACP owner store (`internal/acpbridge`); the thread's read serves it and the thread's deletion removes it. A Resume refused before any session exists (the harness no longer resolves, admission refused) leaves the thread resumable, so it rides the Resume error only, matching the product guide's "Restore the installation on the same host, then choose Resume harness again."

**The profile's latest failure.** `harness-diagnostics/<id>.json` under `userdirs.DefaultStateRoot()` (the registry's host root, independent of the project and `EVENER_STATE_DIR`), written whole with `fsatomic` (mode 0600), with no read-modify-write and no lock. Writers: the hub for Settings checks and for worker launches it spawned (copied from the per-launch file), and the worker for failures with no waiting hub request (a resume that fails after rendezvous, mid-session deaths, delegated children). Any successful launch or check deletes it, and so does a successful Settings Disable or Remove. Hub-side refusals are not written: admission is project policy, and resolution is a current fact Settings and doctor compute live. Nothing reads this file to decide whether a harness may launch.

**Delegated children.** A failed child writes the profile file, and the parent's `delegate_start` refusal (`acpdelegate.Ending`) carries the Summary tier.

The hub log gets one line per failure: profile id, class, step, exit. No harness output.

## Surfaces and audience

Any authenticated hub client that can open Settings or New Session for a host can read its harness diagnostics, and anyone who can read a thread can read its diagnostic: the audience that already reads everything the harness says in the transcript.

| Surface | Tier |
| --- | --- |
| Settings row (`evener/harness/list`, polled every 2 s) | Summary of the profile file, read only when the file exists |
| Settings harness output on expand, with its Copy diagnostics control (`evener/harness/diagnostic {id}`) | Detail, plus `text` |
| New Session and Resume failure | Detail, from the error |
| Thread whose harness died or could not resume | Detail, from the thread's read |
| Delegate refusal to the parent harness | Summary |
| `doctor_evener` tool | Summary, pointing at the CLI |
| `evener doctor harnesses` | Detail |

`doctor_evener` is registered for every session (`agent/session_tool_registry.go:578`), including remote-model and sandboxed sessions, so it gets Summary; the agent reads Detail through its own shell, where whatever sandbox applies decides.

**Settings → External harnesses (web).** Each row already shows #9037's connector, agent, version, source and missing-program facts. This design adds the shadowed copies and the latest failure's class and next step. Expanding fetches Detail through `evener/harness/diagnostic`, which joins the host-request catalog (`appwire/host_request.go`), is classified as a read in `app_host_admin.go`, and is answered by a remote host from its own file. The text arrives only on expand, so the copy control sits inside the expanded harness output, on its code block. Existing widgets only (property list, disclosure, code block, copy button, shell command). `Connection` keeps meaning the last Check result.

```
Pi   Available in New Session                             Check connection
     Connector  pi-acp 0.0.35 (managed by Evener)
     Agent      pi 0.30.1 /usr/local/bin/pi (path)
     Shadows    /opt/homebrew/bin/pi
     Last failure 14:02, session in ~/work/widget:
       Harness error at session/new after 0.8s; Evener stopped the harness
     on buildbox: evener doctor harnesses --harness pi
     ▸ Harness output   (expanded: the diagnostic text, with [Copy diagnostics])
```

**New Session, Resume, and threads (web and phone).** The class headline and next step, with Detail behind a disclosure. A refused start leaves the draft retryable.

**`evener doctor harnesses [--harness <id>] [--json]`.** Read-only and selectorless. Added to `DoctorEvenerCommands()` (`agent/internal/tool/definitions.go`), dispatched from `cmd/evener-doctor`, rendered by `doctor.RenderHarnesses`, which embeds `acpdiag.Render` (`internal/acpdiag/`) in its latest-failure block; `evener/harness/diagnostic`'s `text` is `acpdiag.Render`. It resolves `userdirs.DefaultStateRoot()` itself and, like `lifecycle`, takes no `--state-dir`. It prints the records root it read ("no records at <root>" when empty), each registered profile's inventory facts with shadowed copies, and its latest failure, and reports when its own environment resolves a different connector, agent or `PATH` than the recorded failure used (the hub inherits its service's `PATH`, which can differ from the shell's). Exits non-zero when a registered profile is not launchable (inventory `Installed` false or `LaunchBlocked` true). `doctor_evener` exposes it with an optional `harness` filter argument; its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Opens and closes an ACP session in a temporary directory from the terminal and prints the diagnostic; exit status says whether a session opened. It composes `acpprofile.Lookup`, `acpclient.Open` and `acplaunch.Diagnose`, as the worker, the delegate driver and the hub's Check do. A shared launch entry point would add more lines than it removes: the worker starts its MCP service between resolution and open, the hub's Check resolves before admission and records nothing when resolution fails, and the delegate driver keeps a failed open's handle for its stop (`AGENTS.md`). It skips the hub's sandbox admission, runs with the shell's environment, says both, and writes nothing. Doctor's environment comparison tells the agent whether a shell result represents the hub. Kept out of doctor so doctor stays read-only.

**doctoring-evener skill** gains a harness-failure section pointing at both commands.

## Phasing

All phases build on #9037, which is on `main`.

1. Launch failures reach the host and doctor: the Node path and shadowed copies in inventory, `*LaunchError` with `Refused()`, capture and scrubbing (with the shared tail writer), the worker's refused/uncertain exit codes, the per-launch file handoff and the profile file for start, resume, delegate and Check failures, `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite. An agent can debug with phase 1 alone.
2. Settings: shadowed copies and the latest failure on `HarnessEntry`, `evener/harness/diagnostic`, rendering.
3. Diagnostics on the wire and on threads: the diagnostic field on `HarnessMissingErrorData` for New Session and Resume errors, including hub-side refusals, mid-session exit and failed-restore diagnostics in the thread's owner store, delegate refusals carrying the Summary tier, web and phone rendering.

## Testing

Behavior under test, using scripted stub harnesses in testdata:

- Each class: missing agent, missing Node, a non-executable agent copy, an absent connector, a blocked connector publication, disabled profile, malformed registry, a manual entry whose executable is missing (exec failure), exit before `initialize`, error at `initialize` and at `session/new`, `session/new` answered without an id, hang during `initialize` and at `session/new`, exit mid-session, auth required, protocol mismatch, sandbox refusal. A stub that answers an error and then exits is `harness_error`. A resolution class matches the Settings row for the same state.
- `Refused()`: every `not_sent` and `answered` case exits 81 (80 for auth) and leaves the draft retryable; `pending`, or an unconfirmed exit, stays uncertain.
- `byEvener`: true after an error reply Evener closes, after the bind deadline, and after context cancellation; false for a stub that exits on its own.
- Stderr: the last line written just before exit is in `stderrTail`; a grandchild holding stderr open does not delay `Close` beyond the grace; a clean `Close` does not wait.
- Scrubbing: declared env values, the MCP grant and a manual argument echoed to stderr come out as placeholders; a short value is left alone; a marker in stderr and the peer error never appears in any `err.Error()`, wire message, hub log line or delegate refusal.
- Delivery: two overlapping failing launches of the same profile each get their own diagnostic; a success deletes the profile file; a recorded failure never blocks a launch; hub-side refusals write no file; an agent removed from `PATH` refuses Resume with `program_missing` and leaves the thread resumable.
- Tiers: `doctor_evener`, the Settings row and delegate refusals carry no Detail fields.
- The CLI check writes nothing.
- No test asserts on copy; the Copy test compares the copied value with the rendered `text`.

## Left to the builder

- Go and AppWire field names and the files' JSON layout.
- The thread owner-store field and its projection, within `docs/product/session-activity.md`.