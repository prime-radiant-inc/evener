# ACP harness launch diagnostics

Draft for review. Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (with companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start, and answers it with one diagnostic captured when a launch fails and rendered in every Evener surface.

Builds on [#9020](https://github.com/prime-radiant-inc/evener/issues/9020), which another agent is implementing: Evener launches only harnesses the operator installs, resolving a manual registry entry and then the built-in recipe on absolute `PATH` entries, with no private bundle. This design assumes that resolution and adds no bundle-specific facts.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener actually ran, how far it got, what it said, and what it was shadowing. Today the operator gets `Connection did not open.` or `Internal error` and falls back to `evener serve` plus `ps`. #9021 is the motivating case: a bundled `pi-acp`/`pi` pair shadowed the operator's newer pair on `PATH`, the operator's extensions failed to load, and the session died at `session/new` with no visible reason. #9020 removes the bundle, but the same shape remains with operator installs: two copies on `PATH` (`/usr/local/bin` ahead of `/opt/homebrew/bin`), an adapter newer than its agent, extensions that need a newer agent, a dependency missing from the hub service's `PATH`. Two facts diagnose that whole class: which copy resolved and what it shadowed, and the harness's own stderr (`Failed to load extension ... toToolDeclaration is not a function`).

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why a doctor subcommand alone cannot do this

The evidence is discarded at the source, so a reader added later would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: the harness's stderr goes to the null device for every launch.
- `rpcError` (`session.go:83-89`) keeps only the auth-required code and replaces every other peer error with a fixed fallback (`ACP new session failed`, `ACP initialization failed`). Its comment states the current invariant: "without returning the peer's error message or data."
- `probeResolvedHarness` (`cmd/evener-hub/app_harness_probe.go`) collapses every non-auth failure to the string `failed`, which `app_harness_admin.go:227` turns into `Connection did not open.`
- Resolution knows the winning executable and whether it is private (`registry()` in `internal/acpprofile/managed.go`), but `InventoryEntry` exposes only `Installed` and `PrivateExecutable` booleans; `appwire.HarnessEntry` carries no path, source or version.
- A worker's failed fresh start reaches the hub only as an exit code plus a 64 KiB tail of the worker's own output (`launchFailureError`, `cmd/evener-hub/spawn.go`). The worker mints the session id itself, so a failed fresh start never gives the hub one (`spawn.go:783-786`).
- Only an auth refusal (exit 80) or a process that never started (exit 81) counts as a refused start (`spawn.go:73-79`). Every other start failure, including #9021's error reply to `session/new`, is marked uncertain (`app_threadlifecycle.go:219-226`).

## Goals

- Every failed harness launch Evener depends on (session start or resume, delegated child, Settings check) produces a structured diagnostic naming what ran, where it came from, what it shadowed, the step that failed, who ended the process, and the harness's own output.
- The diagnostic renders in Settings, in New Session start failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- A harness that works again reads as working again, everywhere, without anyone clearing anything.
- An agent on the host can run a fix → re-check loop from a terminal without a human pressing a button.

## Non-goals

- Changing resolution or the Settings action set. #9020's work owns both, including the resolved command, adapter version and agent version it adds to `HarnessEntry`. This design reuses those fields rather than adding its own, and runs no version probe of its own.
- Recording or acting on advertised capabilities (#9023).
- Adapter/agent compatibility rules and companion-program resolution. The harness's own output reports skew; the `PATH` the harness received says where companions come from.
- `--fix` repairs. Every repair the issue lists (restoring bundle modes, removing an inert bundle) disappears with #9020, and a repair that is safe and idempotent should happen automatically per the product guide.
- Diffing against the last success. #9021 had no prior success to diff against; the candidate list, `PATH` facts and stderr carry the evidence.
- Diagnostics for the New Session option probe. Options are optional by contract ("Absent or stale options degrade to an empty list, never to a launch failure", `app_harness_options.go`), so a probe failure writes nothing.
- Capturing non-ACP stdout. The SDK owns the stdout stream and its parse diagnostics are deliberately discarded (`session.go:197-198`).

## Anti-goals

- Classification that matches vendor text. Each class derives from a fact Evener's own code produces (table below).
- Leaking any value Evener handed the harness into UIs, logs, records or agent transcripts.
- A diagnostic path that can block or delay harness teardown.
- A stale failure that keeps a working harness looking broken.

## Approaches considered

1. **Doctor-only (the issue's proposal).** A doctor subcommand re-resolves profiles and, with `--check`, launches a probe. Cannot show past failures because their evidence was discarded; turns the read-only doctor into a process launcher; leaves Settings and New Session at `Connection did not open.`
2. **Capture, record, render everywhere (chosen).** The ACP client captures the evidence; a failed launch writes a host-local record; one AppWire type renders it; doctor reads records and stays read-only; a separate CLI check provides the active probe.
3. **Log-only.** Pipe harness stderr into the hub log. Cheapest, but the operator must find the right log on the right host, vendor output lands in hub logs, and no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics to appear in the UIs.

## Contracts this changes

- `docs/product/acp-harnesses.md`: "The Evener transport distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics." Vendor diagnostics now reach the host's admin surfaces, New Session failures and doctor. Rewritten in the same change as phase 1.
- `rpcError`'s invariant ("without returning the peer's error message or data"): the sentinel errors stay message-free; the peer's message and data move into the diagnostic, which has the audience below.
- 2026-12-05 harness-admin design: "Do not display arbitrary adapter output." Superseded for failed launches.
- **Decided (Jesse, 2026-12-17):** an error reply to `session/new` is a refused start. The adapter answered definitively and returned no session id, so the worker never opened an owner store and there is no Evener thread to duplicate. The worker exits 81 for it, the person's draft stays retryable, and the comment on `acpStartRefusalExitCode` changes from "never reached session/new" to "provably created no session." A timeout or transport close at `session/new` stays uncertain. The rule covers fresh starts only, since only they send `session/new`: a session start, and a delegated child's start, whose `delegate_start` answers a refusal. A `session/resume` error on an existing thread keeps today's handling.
- Unchanged: exit code 80, `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`.

## The diagnostic

One Go type (in `internal/acpprofile` or a small sibling package) and one AppWire type, `HarnessDiagnostic`:

**Resolution**
- `source`: `manual` (with the registry path) or `path` (with the winning `PATH` directory).
- `command` (absolute) and `realPath` (symlinks resolved; Homebrew Cellar paths carry the version).
- `candidates`: every location resolution considered, in order, each `missing`, `not_executable`, `chosen` or `shadowed`. A manual profile with an explicit command has one candidate. The single resolution function #9020 leaves behind builds this list and takes its choice from it, so the diagnostic and the launcher cannot disagree. If that function does not already report what it visited, phase 1 extends it to; which candidate wins does not change.
- `args` for built-in recipes only (fixed, public). A manual entry shows its registry path, as Settings does today; its arguments may carry operator secrets.

**Environment**
- The `PATH` the harness received. Companion programs such as `pi` resolve on it, so this is where an agent looks for adapter/agent skew.
- The working directory and the host account.
- The profile's declared `env` names, each marked set or unset. Never values.
- `launcher`: `check`, `session`, `resume`, or `delegate`.

**Adapter**: `agentInfo` name and version from `initialize`, when it answered, plus the agent version #9020's work records, when known.

**Outcome**
- `step`: `resolve`, `spawn`, `initialize`, `session_new`, `session_resume`, or `running`.
- `elapsed` at failure.
- `exit`: who ended the process, and the code or signal from `Wait`. `supervise` already waits on two channels before killing: `conn.Done()` (the transport closed) and `life.Done()` (Evener's shutdown, a step deadline, or `Close`). Whichever fired first decides: `life.Done()` first is `evener`, recorded with the step it followed (`after session_new error`, `at the initialize deadline`); `conn.Done()` first is `harness`. `exit` is a recorded fact; the class comes from the table below, so a peer error classifies as `adapter_error` whichever side ended the process.
- `peerError`: the JSON-RPC code, message, and data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.

**Evener's read**: a `class` and one next step. The first matching row wins:

| Order | Class | Derived from |
| --- | --- | --- |
| 1 | `sandbox_refused` | `admitACPLaunch` refusal |
| 2 | `not_found` | resolution found no candidate |
| 3 | `not_executable` | candidates exist, none executable |
| 4 | `spawn_failed` | `ErrStartFailed` (exec error from `cmd.Start`) |
| 5 | `login_required` | `ErrAuthenticationRequired` |
| 6 | `protocol_mismatch` | the version check in `initialize`, typed rather than a bare string |
| 7 | `adapter_error` | a `RequestError` at `step` |
| 8 | `timed_out` | the step's context deadline fired |
| 9 | `exited` | `exit.by = harness` before bind completed |
| 10 | `exited_during_session` | `exit.by = harness` after bind |

## Capture (`internal/acpclient`)

- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB ring buffer, so a chatty harness never blocks.
- Finalizing waits for the stderr read to reach EOF or a 500 ms grace after the process is reaped, whichever comes first, then closes the read end. The last lines (usually the most useful) are kept, and the grace fits inside `closeLimit`. A descendant that escaped the group kill and writes stderr afterwards gets `EPIPE`; teardown already intends it gone.
- `startHarness`, `bind`, `initialize` and `supervise` record step, elapsed time, exit attribution and the peer `RequestError`. The facts ride a `*LaunchError` that wraps the existing sentinels.
- A successful `bind` keeps `agentInfo`. It is persisted in the existing advertised-options cache (`harness-options/<id>.json`, keyed by fingerprint), which a successful check and an unconfigured fresh launch already write.
- **Scrubbing**, before the diagnostic leaves `acpclient`: strip ANSI escapes and control characters (keeping newline and tab), force valid UTF-8, and replace each value of the profile's declared `env` names and of the `mcpServers` env (the MCP grant and address from `evenerMCPServers`, `cmd/evener/serve_acp.go:68-76`) with `$NAME`. Values shorter than 8 characters are skipped so `1` or `C` never mangles the text. Stderr and peer data remain untrusted text that may hold secrets the harness read itself; the audience rules assume that.

## Record

- Records live under `userdirs.DefaultStateRoot()`, the host root the registry already uses, independent of the project and `EVENER_STATE_DIR`.
- One file per profile, `harness-diagnostics/<id>.json`, mode 0600, written atomically with `fsatomic`. It holds `lastFailure` (a full diagnostic stamped with time and fingerprint) and `lastSuccessAt`.
- The process that ran the launch writes the record. A worker (session, resume, delegate) already resolves `userdirs.DefaultStateRoot()` and writes the advertised-options cache and turn observations there (`cmd/evener/serve_acp.go`); the hub writes it for Settings checks. A failed write produces one diagnostic-output line and never changes the launch outcome.
- A failed session, resume, delegate or Settings check writes `lastFailure`. A successful one writes `lastSuccessAt`, the same way a successful turn clears the login-required marker (`RecordLoginRequired(false)`, `observation.go`). The CLI check writes neither (below).
- The profile reads as failing when a registered profile currently does not resolve to a launchable command (computed live, so `not_found` and `not_executable` need no fingerprint), or when `lastFailure` is newer than `lastSuccessAt` and carries the current fingerprint. A failure from an older fingerprint shows as "from a previous installation." The failure detail stays readable after recovery, so an agent can still see what happened.
- The hub log gets one line per failure: profile id, class, step, exit, record path. No harness output.

## Delivery

**Fresh starts.** Before exiting on a failed start, the worker writes the diagnostic's summary (class, step, exit, source, command, adapter version, time) as one JSON line with a fixed prefix on its diagnostic output. The hub already keeps the last 64 KiB of that output for the start failure. It takes the last prefixed line, removes it from the human-readable text, and attaches the summary to whichever wire error it returns (`HubLaunchError(...).NotAccepted` or `MutationUnknown`). The JSON encoding escapes newlines, so harness text cannot forge a prefixed line. Full details come from the admin read below.

**Threads.** When an existing session's harness exits or its resume fails, the worker that owns the session observes it and persists the summary in that thread's ACP owner store (`internal/acpbridge`), so it belongs to the thread and survives later launches. The thread's ended or failed-resume state carries it, placed where the thread already explains a failed resume, following `docs/product/session-activity.md`. Full details come from the admin read, which returns the profile's latest failure; that may be a later launch, and it is shown with its time.

**Delegated children.** A failed child writes the profile record. The parent's `delegate_start` refusal carries the class, so the parent harness can say why.

**Settings.** `evener/harness/list` (the Settings inventory, `HarnessEntry`) already carries the resolved command and versions after #9020. This design adds the source, the shadowed candidates, and the failure summary when the profile reads as failing.

**Full details.** A new read, `evener/harness/diagnostic {id}`, returns the profile's record. It joins the host-request catalog in `appwire/host_request.go`, is classified as a read in `cmd/evener-hub/app_host_admin.go`, and appears in the AppWire method catalog. A remote host answers from its own records through the existing host routing.

## Audience

- `evener/harness/list` and `evener/harness/diagnostic` ride the host-admin call path, the same audience as Settings today.
- A New Session failure's summary goes to the client that started the launch. A thread's summary goes to whoever can read that thread. Neither carries `stderrTail` or `peerError`; those come only from the admin read, doctor, and Copy diagnostics.
- Doctor reads the host-local file as the host account.
- `doctor_evener` returns harness output inside a fenced block labelled as harness output, and its tool definition says that text is untrusted and may contain instructions to ignore.

## Surfaces

**Settings → External harnesses (web).** Every row shows source, path and adapter version when known. A failing profile shows the class headline and next step; expanding fetches the full diagnostic. Built from existing widgets (property list, disclosure, code block, copy button, shell command); no new widget or prop.

```
Pi   Not starting                                         Check again
     Adapter error at session/new after 0.8s; Evener stopped the adapter
     Ran      /usr/local/bin/pi-acp (from PATH, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses --harness pi
```

**New Session (web and phone).** A failed start shows the class headline and next step, with a details disclosure that fetches the full diagnostic. The draft is preserved as today.

**Thread whose harness died or could not resume (web and phone).** The summary renders with the existing explanation; details fetch the full diagnostic.

**`evener doctor harnesses [--harness <id>] [--json]`.** Read-only and selectorless. Prints current resolution (with candidates) and each profile's record. It resolves under the environment it runs in and reports when that resolves a different command or `PATH` than the recorded launch used, which covers both a terminal and an agent session whose environment differs from the hub's. Exits non-zero when a registered harness does not resolve or reads as failing. The `doctor_evener` tool runs in-process in the session's daemon as the host account, so it exposes the subcommand as a selectorless command that reads the host root directly rather than the session's state root (`agent/session_tools_doctor.go`), and its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Runs the launch-and-capture core of Settings' Check connection from the terminal and prints the diagnostic. The core moves to shared code; the hub's sandbox admission stays in the hub, so the CLI check skips it and says so. It runs with the calling shell's environment, says so, and writes no record, so a shell result can neither mask nor clear a failure under the hub's environment. Kept out of doctor so doctor stays read-only and safe as an agent tool. Doctor's environment comparison tells the agent whether a shell result is representative.

**Copy diagnostics** emits the same text `evener doctor harnesses --harness <id>` prints.

**doctoring-evener skill** gains a section on harness failures pointing at the subcommand and the check.

## Phasing

All phases land on top of #9020's resolution change; the builder rebases onto it and reuses its `HarnessEntry` fields.

1. Capture, scrubbing, the profile record, `agentInfo` in the advertised cache (unless #9020's work already records the adapter version), `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite. An agent can debug with phase 1 alone.
2. Settings: inventory fields, `evener/harness/diagnostic`, rendering.
3. New Session failure summaries (and the refusal change, if approved), thread summaries, delegate refusals, web and phone.

## Testing

- Scripted stub harnesses in testdata cover each class: missing command, non-executable candidate, exec failure, exit before `initialize`, JSON-RPC error at `session/new`, hang past the step deadline, exit mid-session, auth required, protocol version mismatch.
- Class precedence: a stub that answers an error and then exits classifies as `adapter_error`.
- Exit attribution: a stub that exits 1 on its own reports `harness`; a stub that answers an error and stays alive reports `evener` after `session_new`.
- Stderr completeness: a stub that writes its last line just before exiting has that line in `stderrTail`.
- Teardown: a stub whose grandchild holds stderr open does not delay `Close` beyond the grace.
- Scrubbing: stubs echo a declared env value and the MCP grant to stderr; the record holds `$NAME`. A short declared value is left alone.
- Recovery: a failure followed by a successful check reads as working, and the failure detail stays readable.
- Delivery: the hub extracts the summary line from a worker's output tail, and harness text containing the prefix inside the JSON does not produce a second line.
- The CLI check writes no record.
- No test asserts on copy; tests assert classes, steps, exit attribution and structured fields.

## Left to the builder

- Exact Go and AppWire field names, the record's JSON layout, and the summary line's prefix.
- The thread projection field for the summary, within the constraints of `docs/product/session-activity.md`.
