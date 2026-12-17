# ACP harness launch diagnostics

Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start: one diagnostic, captured when a launch fails and rendered in every Evener surface.

Builds on [#9020](https://github.com/prime-radiant-inc/evener/issues/9020), which another agent is implementing: Evener launches only harnesses the operator installs, resolving a manual registry entry and then the built-in recipe on absolute `PATH` entries, with no private bundle. This design assumes that resolution, reuses the resolved command, adapter version and agent version #9020 adds to `HarnessEntry`, and adds no bundle-specific facts.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener ran, how far it got, what it said, and what it was shadowing. Today they get `Connection did not open.` or `Internal error` and fall back to `evener serve` plus `ps`. #9021 is the motivating case: a `pi-acp`/`pi` pair other than the operator's newer one ran, the operator's extensions failed to load, and the session died at `session/new` with no visible reason. Without bundles the same shape remains: two copies on `PATH`, an adapter newer than its agent, a dependency missing from the hub service's `PATH`. Two facts diagnose that class: which copy resolved and what it shadowed, and the harness's own stderr.

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why the evidence is missing today

A doctor subcommand added on top of today's code would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: stderr goes to the null device for every launch.
- `rpcError` (`session.go:83-89`) replaces every non-auth peer error with a fixed fallback.
- `acpprofile.Lookup` reports every unlaunchable profile (not installed, not enabled) as `os.ErrNotExist` (`profile.go:54`, `:171-181`), and `lookupACPProfile` flattens any other registry error to `errACPRegistryUnavailable` (`cmd/evener-hub/app_models.go:765-775`).
- Only an auth refusal (exit 80) or a process that never started (exit 81) counts as a refused start (`cmd/evener-hub/spawn.go:73-79`). Every other failure, including a crash before `initialize` and #9021's error reply to `session/new`, is marked uncertain and its draft is retry-blocked (`app_threadlifecycle.go:219-226`).

## Goals

- Every failed harness launch (session start or resume, delegated child, Settings check) produces a structured diagnostic: what ran, where it came from, what it shadowed, the step that failed, whether Evener ended the process, and the harness's own output.
- It renders in Settings, in New Session and Resume failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- A fresh start that provably created no session is refused, so the draft stays retryable.
- An agent on the host can run a fix → re-check loop from a terminal.

## Non-goals

- Changing which candidate resolution chooses, or the Settings action set (#9020's work).
- Recording or acting on advertised capabilities (#9023).
- Adapter/agent compatibility rules, companion-program resolution, version probes. The harness's own output reports skew; the `PATH` it received says where companions come from.
- `--fix` repairs. Every repair the issue lists disappears with #9020, and safe idempotent repairs belong in automatic recovery.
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

- **Refused versus uncertain for fresh session starts (Jesse, 2026-12-17).** A fresh start is refused when Evener provably created no session and the harness is confirmed exited: `session/new` was never sent (resolution failed, the process never started, or it exited, errored, timed out or mismatched the protocol before or during `initialize`), or `session/new` was answered (with an error, or without a session id). It is uncertain when `session/new` was sent and no answer arrived, or when the exit could not be confirmed. `*LaunchError` records `sessionNew` as `not_sent`, `pending` or `answered`, and one method, `Refused()`, applies the rule; it replaces the auth-only condition in `Open` (`session.go:110-113`) as the decision. The worker exits 80 for a refused auth requirement and 81 for any other refusal; the 81 constant is renamed from `ExitACPStartFailed` to `ExitACPStartRefused`, and `acpStartRefusalExitCode`'s comment becomes "provably created no session." A `session/resume` error keeps today's handling. Delegated children have no refused/uncertain distinction and use the class instead of `spawnReason` (`serve_acp_delegates.go:953`).
- `docs/product/acp-harnesses.md` ("distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics") is rewritten in phase 1.
- `rpcError`'s invariant holds for every error string; peer messages and data appear only in the diagnostic.
- `appwire/host_request.go`'s catalog rationale ("none exposes a secret the admin families above do not already carry") is amended for `evener/harness/diagnostic`.
- The 2026-12-05 harness-admin design's "Do not display arbitrary adapter output" is superseded for failed launches.
- Unchanged: `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`.

## The diagnostic

One Go type and one AppWire type, `HarnessDiagnostic`, in two tiers. The renderer takes a tier; each surface picks one, so a field added later lands in Detail and stays out of summary surfaces by default.

**Summary**
- `class`, its next step, `step`, `elapsed`.
- `exit`: code or signal, and `byEvener`, true when Evener initiated the kill (`Close`, the bind deadline, or cancellation of the launch context, which `exec.CommandContext` in `acpprofile/command.go` turns into a direct kill).
- Resolution: `source` (`manual` with the registry path, or `path` with the winning directory), `command`, `realPath` (symlinks resolved; Homebrew Cellar paths carry the version), and the other existing candidates, each `shadowed` or `not_executable`. A manual entry with an explicit command has one candidate. Built-in recipe `args` only; manual entries show their registry path.
- Adapter: `agentInfo` name and version from `initialize`, else #9020's recorded versions.
- `launcher` (`check`, `session`, `resume`, `delegate`), working directory, time.

**Detail**
- The `PATH` the harness received, the host account, and the profile's declared `env` names marked set or unset (never values).
- `peerError`: JSON-RPC code, message, data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.

**Classes.** A class names a distinct next step. First match wins:

| Order | Class | Derived from |
| --- | --- | --- |
| 1 | `sandbox_refused` | `admitACPLaunch` refusal (hub) |
| 2 | `registry_unreadable` | the registry failed to parse (path and parser position) |
| 3 | `not_enabled` | the profile resolves but is not enabled |
| 4 | `not_found` | no candidate exists |
| 5 | `not_executable` | candidates exist, none executable |
| 6 | `spawn_failed` | `ErrStartFailed` (exec error) |
| 7 | `login_required` | `ErrAuthenticationRequired` |
| 8 | `protocol_mismatch` | the `initialize` version check, typed |
| 9 | `adapter_error` | a `RequestError` at `step` |
| 10 | `timed_out` | a deadline fired with an RPC pending; `step` names it (`Open` has one 30 s bind deadline, `session.go:106`) |
| 11 | `exited` | the process ended without Evener's kill; `step` says before or after bind |
| 12 | `unknown` | anything else, such as `session/new` answered without an id |

A launch the caller cancelled (`errSpawnCancelled`, a hub operation's context) produces no diagnostic.

## Capture

Each diagnostic is built in one of two places, scrubbed there, and forwarded unchanged by every caller.

**Resolution (`internal/acpprofile`).** `Lookup` returns a typed `*ResolveError` carrying the candidates, the enabled state and any registry error, built in the single resolution function #9020 leaves, which also takes its choice from the same candidate list. `lookupACPProfile` stops flattening it. Every caller that resolves before launching (worker `serve_acp.go:158`, delegate driver `serve_acp_delegates.go:472`, hub fresh start `app_threadlifecycle.go:740` and `spawn.go:307`, hub resume `spawn.go:446`, child profiles `spawn.go:404`) forwards it; `admitACPLaunch` refusals become `sandbox_refused` the same way. No caller builds its own diagnostic.

**Launch (`internal/acpclient`).**
- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB byte-bounded tail buffer, so a chatty harness never blocks. The buffer is a shared mutex-guarded tail writer in `execsupport/` that also replaces `tailBuffer` (`cmd/evener-hub/spawn.go:1055`) and `boundedTailBuffer` (`agent/internal/codemode/pool.go:1195`).
- When a failure diagnostic is being built, finalizing waits for stderr EOF or a 500 ms grace after the reap, then closes the read end. A clean `Close` closes it immediately. A descendant that escaped the group kill and writes stderr afterwards gets `EPIPE`.
- `startHarness`, `bind`, `initialize` and `supervise` record step, elapsed time, exit, the peer `RequestError`, and `sessionNew` on a `*LaunchError` that wraps the existing sentinels; `Open` returns it instead of today's bare `errors.Join`.
- `LaunchError.Error()` is a fixed message from step and class, so every consumer printing `err.Error()` (`serve_acp.go:246,252`, `app_threadlifecycle.go:216,222`, `serve_acp_delegates.go:947`) carries no vendor text.

**Scrubbing** happens when the `*LaunchError` is built, so the type never holds unscrubbed text. `Open` takes the `mcpServers` env values itself and receives the rest from its caller as `Profile.Secrets(cmd)`: the values of the profile's declared `env` names and the command's arguments. Scrubbing strips ANSI escapes and control characters (keeping newline and tab), forces valid UTF-8, and replaces each secret value with a placeholder, skipping values shorter than 8 characters (so a built-in argument such as `acp` is never replaced). When the stderr tail has wrapped, it starts after the first newline, so a secret cut by the boundary never survives as a fragment. Value replacement is one shared function that the hub's `redactEnvSecrets` (`spawn.go:1585`) and launchcheck's `redactLaunchCheckDiagnostic` (`cmd/evener/internal/launchcheck/launchcheck.go:303`) also call; their key-name predicates are unchanged. Stderr and peer data remain untrusted text that may hold secrets the harness read itself.

## Where each diagnostic goes

**The failing launch's own error.** A failed fresh start or Resume carries its diagnostic (both tiers) in a typed error-data struct embedding `ErrorData` (the `appwire/errors.go` pattern), on whichever error `thread/start` or Resume returns, keyed or unkeyed (`app_threadlifecycle.go:216-226`). TypeScript and Swift clients are regenerated. A hub-side failure has the diagnostic in hand. For a worker failure, the hub picks a per-launch path beside the launch's daemon log (`spawn_daemonlog.go`) and passes it to the worker as `--acp-diagnostic-file`, which writes the diagnostic there (mode 0600) before exiting; the hub reads it, copies it into the profile history, and removes it with the pending log. A missing file leaves today's error text. The daemon log tail itself is unstructured and unscrubbed, so it cannot carry the diagnostic.

**The thread, when the failure changes the thread.** If a harness dies mid-session, or `session/resume` cannot restore and the thread becomes read-only, the worker stores the diagnostic in the thread's ACP owner store (`internal/acpbridge`); the thread's read serves it and the thread's deletion removes it. A Resume refused before any session exists (the harness no longer resolves, admission refused) leaves the thread resumable, so it rides the Resume error only, matching the product guide's "Restore the installation on the same host, then choose Resume harness again."

**The profile's latest failure.** `harness-diagnostics/<id>.json` under `userdirs.DefaultStateRoot()` (the registry's host root, independent of the project and `EVENER_STATE_DIR`), written whole with `fsatomic` (mode 0600), with no read-modify-write and no lock. Writers: the hub for Settings checks and for worker launches it spawned (copied from the per-launch file), and the worker for failures with no waiting hub request (a resume that fails after rendezvous, mid-session deaths, delegated children). Any successful launch or check deletes it. Hub-side refusals are not written: admission is project policy, and resolution is a current fact Settings and doctor compute live. Nothing reads this file to decide whether a harness may launch.

**Delegated children.** A failed child writes the profile file, and the parent's `delegate_start` refusal (`acpdelegate.Ending`) carries the Summary tier.

The hub log gets one line per failure: profile id, class, step, exit. No harness output.

## Surfaces and audience

Any authenticated hub client that can open Settings or New Session for a host can read its harness diagnostics, and anyone who can read a thread can read its diagnostic: the audience that already reads everything the harness says in the transcript.

| Surface | Tier |
| --- | --- |
| Settings row (`evener/harness/list`, polled every 2 s) | Summary of the profile file, read only when the file exists |
| Settings expand, Copy diagnostics (`evener/harness/diagnostic {id}`) | Detail, plus `text` |
| New Session and Resume failure | Detail, from the error |
| Thread whose harness died or could not resume | Detail, from the thread's read |
| Delegate refusal to the parent harness | Summary |
| `doctor_evener` tool | Summary, pointing at the CLI |
| `evener doctor harnesses` | Detail |

`doctor_evener` is registered for every session (`agent/session_tool_registry.go:578`), including remote-model and sandboxed sessions, so it gets Summary; the agent reads Detail through its own shell, where whatever sandbox applies decides.

**Settings → External harnesses (web).** Each row shows the current state from live resolution (including `not_enabled` and `registry_unreadable`), source, path, shadowed copies, adapter version, and the latest failure's class and next step. Expanding fetches Detail through `evener/harness/diagnostic`, which joins the host-request catalog (`appwire/host_request.go`), is classified as a read in `app_host_admin.go`, and is answered by a remote host from its own file. Existing widgets only (property list, disclosure, code block, copy button, shell command). `Connection` keeps meaning the last Check result.

```
Pi   Available in New Session                             Check connection
     Ran      /usr/local/bin/pi-acp (from PATH, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     Last failure 14:02, session in ~/work/widget:
       Adapter error at session/new after 0.8s; Evener stopped the adapter
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses --harness pi
```

**New Session, Resume, and threads (web and phone).** The class headline and next step, with Detail behind a disclosure. A refused start leaves the draft retryable.

**`evener doctor harnesses [--harness <id>] [--json]`.** Read-only and selectorless. Added to `DoctorEvenerCommands()` (`agent/internal/tool/definitions.go`), dispatched from `cmd/evener-doctor`, rendered by `doctor.RenderHarnesses` in `agent/doctor/`, the same renderer that produces `evener/harness/diagnostic`'s `text`. It resolves `userdirs.DefaultStateRoot()` itself and, like `lifecycle`, takes no `--state-dir`. It prints the records root it read ("no records at <root>" when empty), each registered profile's live resolution, and its latest failure, and reports when its own environment resolves a different command or `PATH` than the recorded failure used. Exits non-zero when a registered profile does not currently resolve to a launchable command. `doctor_evener` exposes it with an optional `harness` filter argument; its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Opens and closes an ACP session in a temporary directory from the terminal and prints the diagnostic; exit status says whether a session opened. It composes the same `acpprofile` and `acpclient` calls as the hub's Check without a shared helper (two callers; `AGENTS.md`). It skips the hub's sandbox admission, runs with the shell's environment, says both, and writes nothing. Doctor's environment comparison tells the agent whether a shell result represents the hub. Kept out of doctor so doctor stays read-only.

**doctoring-evener skill** gains a harness-failure section pointing at both commands.

## Phasing

All phases land on top of #9020's resolution change.

1. Launch failures reach the host and doctor: `*ResolveError`, `*LaunchError` with `Refused()`, capture and scrubbing (with the shared tail writer and value redactor), the worker's refused/uncertain exit codes, the per-launch file handoff and the profile file for start, resume, delegate and Check failures, `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite. An agent can debug with phase 1 alone.
2. Settings: inventory fields, `evener/harness/diagnostic`, rendering.
3. Diagnostics on the wire and on threads: the error-data struct on New Session and Resume errors, mid-session exit and failed-restore diagnostics in the thread's owner store, delegate refusals carrying the Summary tier, web and phone rendering.

## Testing

Behavior under test, using scripted stub harnesses in testdata:

- Each class: missing command, non-executable candidate, disabled profile, malformed registry, exec failure, exit before `initialize`, error at `initialize` and at `session/new`, `session/new` answered without an id, hang during `initialize` and at `session/new`, exit mid-session, auth required, protocol mismatch, sandbox refusal. A stub that answers an error and then exits is `adapter_error`.
- `Refused()`: every `not_sent` and `answered` case exits 81 (80 for auth) and leaves the draft retryable; `pending`, or an unconfirmed exit, stays uncertain.
- `byEvener`: true after an error reply Evener closes, after the bind deadline, and after context cancellation; false for a stub that exits on its own.
- Stderr: the last line written just before exit is in `stderrTail`; a grandchild holding stderr open does not delay `Close` beyond the grace; a clean `Close` does not wait.
- Scrubbing: declared env values, the MCP grant and a manual argument echoed to stderr come out as placeholders; a short value is left alone; a marker in stderr and the peer error never appears in any `err.Error()`, wire message, hub log line or delegate refusal.
- Delivery: two overlapping failing launches of the same profile each get their own diagnostic; a success deletes the profile file; a recorded failure never blocks a launch; hub-side refusals write no file; a harness removed from `PATH` refuses Resume with `not_found` and leaves the thread resumable.
- Tiers: `doctor_evener`, the Settings row and delegate refusals carry no Detail fields.
- The CLI check writes nothing.
- No test asserts on copy; the Copy test compares the copied value with the rendered `text`.

## Left to the builder

- Go and AppWire field names and the files' JSON layout.
- The thread owner-store field and its projection, within `docs/product/session-activity.md`.
- The package for the shared value redactor, chosen by import direction.
