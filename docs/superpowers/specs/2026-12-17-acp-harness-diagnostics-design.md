# ACP harness launch diagnostics

Draft for review. Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (with companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start, and answers it with one diagnostic captured when a launch fails and rendered in every Evener surface.

Builds on [#9020](https://github.com/prime-radiant-inc/evener/issues/9020), which another agent is implementing: Evener launches only harnesses the operator installs, resolving a manual registry entry and then the built-in recipe on absolute `PATH` entries, with no private bundle. This design assumes that resolution and adds no bundle-specific facts.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener actually ran, how far it got, what it said, and what it was shadowing. Today the operator gets `Connection did not open.` or `Internal error` and falls back to `evener serve` plus `ps`. #9021 is the motivating case: a bundled `pi-acp`/`pi` pair shadowed the operator's newer pair on `PATH`, the operator's extensions failed to load, and the session died at `session/new` with no visible reason. #9020 removes the bundle, but the same shape remains with operator installs: two copies on `PATH` (`/usr/local/bin` ahead of `/opt/homebrew/bin`), an adapter newer than its agent, extensions that need a newer agent, a dependency missing from the hub service's `PATH`. Two facts diagnose that whole class: which copy resolved and what it shadowed, and the harness's own stderr (`Failed to load extension ... toToolDeclaration is not a function`).

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why a doctor subcommand alone cannot do this

The evidence is discarded at the source, so a reader added later would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: the harness's stderr goes to the null device for every launch.
- `rpcError` (`session.go:83-89`) keeps only the auth-required code and replaces every other peer error with a fixed fallback. Its comment states the current invariant: "without returning the peer's error message or data."
- `probeResolvedHarness` (`cmd/evener-hub/app_harness_probe.go`) collapses every non-auth failure to the string `failed`, which `app_harness_admin.go:227` turns into `Connection did not open.`
- `InventoryEntry` exposes only `Installed` and `PrivateExecutable` booleans; `appwire.HarnessEntry` carries no path, source or version.
- A worker's failed fresh start reaches the hub only as an exit code plus a 64 KiB tail of the worker's own output (`launchFailureError`, `cmd/evener-hub/spawn.go`).
- Only an auth refusal (exit 80) or a process that never started (exit 81) counts as a refused start (`spawn.go:73-79`). Every other worker failure, including a harness that crashes before `initialize` and #9021's error reply to `session/new`, is marked uncertain and its draft is retry-blocked (`app_threadlifecycle.go:219-226`).

## Goals

- Every failed harness launch Evener depends on (session start or resume, delegated child, Settings check) produces a structured diagnostic naming what ran, where it came from, what it shadowed, the step that failed, who ended the process, and the harness's own output.
- The diagnostic renders in Settings, in New Session start failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- A start that provably created no session is refused, so the person's draft stays retryable.
- An agent on the host can run a fix → re-check loop from a terminal without a human pressing a button.

## Non-goals

- Changing resolution or the Settings action set. #9020's work owns both, including the resolved command, adapter version and agent version it adds to `HarnessEntry`. This design reuses those fields and runs no version probe of its own.
- Recording or acting on advertised capabilities (#9023).
- Adapter/agent compatibility rules and companion-program resolution. The harness's own output reports skew; the `PATH` the harness received says where companions come from.
- `--fix` repairs. Every repair the issue lists (restoring bundle modes, removing an inert bundle) disappears with #9020, and a repair that is safe and idempotent should happen automatically per the product guide.
- Health derived from past failures. A recorded failure is history: it never gates a launch and never by itself labels a harness broken.
- Diagnostics for the New Session option probe. Options are optional by contract ("Absent or stale options degrade to an empty list, never to a launch failure", `app_harness_options.go`).
- Capturing non-ACP stdout. The SDK owns the stdout stream and its parse diagnostics are deliberately discarded (`session.go:197-198`).

## Anti-goals

- Classification that matches vendor text. Each class derives from a fact Evener's own code produces.
- Leaking any value Evener handed the harness into UIs, logs, records or agent transcripts.
- A diagnostic path that can block or delay harness teardown.
- A stale failure that keeps a working harness looking broken, or one project's failure hiding a harness from another.

## Approaches considered

1. **Doctor-only (the issue's proposal).** A doctor subcommand re-resolves profiles and, with `--check`, launches a probe. Cannot show past failures because their evidence was discarded; turns the read-only doctor into a process launcher; leaves Settings and New Session at `Connection did not open.`
2. **Capture, record, render everywhere (chosen).** The ACP client captures the evidence; a failed launch keeps it on the host and with the affected thread; one AppWire type renders it; doctor reads it and stays read-only; a separate CLI check provides the active probe.
3. **Log-only.** Pipe harness stderr into the hub log. Cheapest, but the operator must find the right log on the right host, vendor output lands in hub logs, and no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics to appear in the UIs.

## Decisions and contracts this changes

- **Refused versus uncertain (Jesse decided the `session/new` case on 2026-12-17; the generalization below follows the same reasoning and needs his confirmation).** A fresh start is refused when Evener provably created no session: `session/new` was never sent (resolution failed, the process never started, it exited or answered an error before or during `initialize`, protocol mismatch), or `session/new` was answered with an error. It stays uncertain only when `session/new` was sent and no answer arrived (deadline, transport close). The worker reads the step from `*LaunchError` and exits 81 for every refused case except auth, which keeps 80. The comment on `acpStartRefusalExitCode` changes from "never reached session/new" to "provably created no session." This covers fresh session starts and delegated child starts; a `session/resume` error on an existing thread keeps today's handling.
- `docs/product/acp-harnesses.md`: "The Evener transport distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics." Rewritten in phase 1: vendor diagnostics reach the hub's clients, doctor, and the affected thread.
- `rpcError`'s invariant ("without returning the peer's error message or data"): the sentinel errors stay message-free; the peer's message and data move into the diagnostic.
- `appwire/host_request.go`'s catalog rationale ("none exposes a secret the admin families above do not already carry"): amended for `evener/harness/diagnostic`, which carries harness output.
- 2026-12-05 harness-admin design: "Do not display arbitrary adapter output." Superseded for failed launches.
- Unchanged: exit code 80, and `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`.

## The diagnostic

One Go type (in `internal/acpprofile` or a small sibling package) and one AppWire type, `HarnessDiagnostic`:

**Resolution**
- `source`: `manual` (with the registry path) or `path` (with the winning `PATH` directory).
- `command` (absolute) and `realPath` (symlinks resolved; Homebrew Cellar paths carry the version).
- `candidates`: every location resolution considered, in order, each `missing`, `not_executable`, `chosen` or `shadowed`. A manual profile with an explicit command has one candidate. The single resolution function #9020 leaves behind reports what it visited, including when nothing resolves, and takes its choice from that list, so the diagnostic and the launcher cannot disagree. Which candidate wins does not change.
- `args` for built-in recipes only (fixed, public). A manual entry shows its registry path, as Settings does today; its arguments may carry operator secrets.

**Environment**
- The `PATH` the harness received. Companion programs such as `pi` resolve on it, so this is where an agent looks for adapter/agent skew.
- The working directory and the host account.
- The profile's declared `env` names, each marked set or unset. Never values.
- `launcher`: `check`, `session`, `resume`, or `delegate`, and whether the launch carried initial config options.

**Adapter**: `agentInfo` name and version from `initialize` when it answered, otherwise the versions #9020's work records, when known.

**Outcome**
- `step`: `resolve`, `admission`, `spawn`, `initialize`, `session_new`, `session_resume`, or `running`.
- `elapsed` at failure.
- `exit`: who ended the process, and the code or signal from `Wait`. `supervise` already waits on two channels before killing: `conn.Done()` (the transport closed) and `life.Done()` (Evener's shutdown, the bind deadline, or `Close`). Whichever fired first decides: `life.Done()` first is `evener`, recorded with the step it followed; `conn.Done()` first is `harness`. `exit` is a recorded fact; the class comes from the table below.
- `peerError`: the JSON-RPC code, message, and data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.

**Evener's read**: a `class` and one next step. The first matching row wins:

| Order | Class | Derived from |
| --- | --- | --- |
| 1 | `sandbox_refused` | `admitACPLaunch` refusal (hub, before spawn) |
| 2 | `not_found` | resolution found no candidate |
| 3 | `not_executable` | candidates exist, none executable |
| 4 | `spawn_failed` | `ErrStartFailed` (exec error from `cmd.Start`) |
| 5 | `login_required` | `ErrAuthenticationRequired` |
| 6 | `protocol_mismatch` | the version check in `initialize`, typed rather than a bare string |
| 7 | `adapter_error` | a `RequestError` at `step` |
| 8 | `timed_out` | a deadline fired while an RPC was pending; `step` names that RPC. `Open` has one 30 s deadline for the whole bind (`session.go:106`) |
| 9 | `exited` | `exit.by = harness` before bind completed |
| 10 | `exited_during_session` | `exit.by = harness` after bind |
| 11 | `unknown` | anything else, such as an empty session id with no error |

A launch the caller cancelled (`errSpawnCancelled`, the person stopping a delegate) is not a harness failure and produces no diagnostic.

## Capture (`internal/acpclient`)

- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB ring buffer, so a chatty harness never blocks.
- Finalizing waits for the stderr read to reach EOF or a 500 ms grace after the process is reaped, whichever comes first, then closes the read end. The last lines are kept, and the grace fits inside `closeLimit`. A descendant that escaped the group kill and writes stderr afterwards gets `EPIPE`; teardown already intends it gone.
- `startHarness`, `bind`, `initialize` and `supervise` record step, elapsed time, exit attribution and the peer `RequestError` on a `*LaunchError` that wraps the existing sentinels. `Open` returns it in place of today's bare `errors.Join`.
- `ProbeConfigOptions` keeps today's behavior; option probes produce no diagnostic.
- **Scrubbing**, before the diagnostic leaves `acpclient`: strip ANSI escapes and control characters (keeping newline and tab), force valid UTF-8, and replace each value of the profile's declared `env` names and of the `mcpServers` env (the MCP grant and address from `evenerMCPServers`, `cmd/evener/serve_acp.go:68-76`) with `$NAME`. Values shorter than 8 characters are skipped so `1` or `C` never mangles the text. Stderr and peer data remain untrusted text that may hold secrets the harness read itself.

## Where diagnostics live

**Pre-spawn refusals are never stored.** Resolution failure (`lookupACPProfile`) and sandbox admission (`admitACPLaunch`) happen in the hub before any worker starts (`app_threadlifecycle.go:743-747`). The hub builds the diagnostic from the resolution facts or the refusal and returns it on that start's refusal. A resolution failure is also a current fact: Settings and doctor compute it live. Sandbox admission is project policy, so it never marks the harness.

**The profile's latest failure, as history.** Under `userdirs.DefaultStateRoot()` (the host root the registry uses, independent of the project and `EVENER_STATE_DIR`):
- `harness-diagnostics/<id>.failure.json`: the latest launch failure, a full diagnostic stamped with time, launcher, working directory and fingerprint.
- `harness-diagnostics/<id>.success`: the time of the latest successful launch or check.
- Each file is written whole and atomically with `fsatomic` by the process that ran the launch: the worker for sessions, resumes and delegates (it already writes the advertised-options cache and turn observations under this root, `cmd/evener/serve_acp.go`), the hub for Settings checks. No read-modify-write, so concurrent launches need no lock; the last writer wins. A failed write produces one diagnostic-output line and never changes the launch outcome.
- Nothing reads these files to decide whether a harness may launch. Settings and doctor show the failure, labelled with its time, launcher and working directory, when it is newer than the latest success, and note "the adapter has changed since" when its fingerprint differs from the current resolution.

**The thread's own failure.** When an existing session's harness exits or its resume fails, the worker that owns the session stores the full diagnostic in that thread's ACP owner store (`internal/acpbridge`). It belongs to the thread, survives later launches, is served with that thread's read (never in list or summary payloads), and is deleted with the thread.

The hub log gets one line per failure: profile id, class, step, exit, and where the diagnostic lives. No harness output.

## Delivery

**Fresh starts.** For a pre-spawn refusal the hub has the diagnostic in hand. For a worker failure, the hub reads `<id>.failure.json` and uses it when its time is at or after the spawn's start; otherwise the error carries only today's text and a pointer to `evener doctor harnesses --harness <id>`. The summary (class, next step, step, exit, source, command, adapter version) rides whichever wire error `thread/start` returns: `HubLaunchError(...).NotAccepted`, `MutationUnknown`, or the unkeyed `HubLaunchError` (`app_threadlifecycle.go:216-218`). The client fetches the full diagnostic through `evener/harness/diagnostic`.

**Threads.** The thread's stored diagnostic renders where the thread already explains a failed resume, following `docs/product/session-activity.md`.

**Delegated children.** A failed child writes the profile record and the parent's `delegate_start` refusal carries the class and next step, so the parent harness can say why.

**Settings.** `evener/harness/list` (the Settings inventory, `HarnessEntry`) already carries the resolved command and versions after #9020. This design adds the source, the shadowed candidates, and the latest failure's summary when it is newer than the latest success. `Connection` keeps meaning the last Check result; a failed check's details are its failure record.

**Full details.** `evener/harness/diagnostic {id}` returns the profile's failure record plus `text`, the plain-text rendering produced by the same Go renderer doctor uses for a record. It joins the host-request catalog (`appwire/host_request.go`), is classified as a read in `cmd/evener-hub/app_host_admin.go`, and appears in the AppWire method catalog. A remote host answers from its own records through the existing host routing.

## Audience

The hub's clients are one audience: any authenticated client that can open Settings or New Session for a host can read that host's harness diagnostics, including harness output, and anyone who can read a thread can read its diagnostic. That is the audience that already reads everything the harness says in the transcript. The summary/full split exists for payload size, not access.

Two exceptions:
- `doctor_evener` is registered for every session (`agent/session_tool_registry.go:578`), including native sessions whose model is a remote provider and sessions under a sandbox. The tool returns the summary and resolution facts without `stderrTail` or `peerError`, and points at `evener doctor harnesses --harness <id>`. Reading the harness output then goes through the session's own shell, so whatever sandbox applies decides whether host files are readable.
- Doctor itself reads the host-local files as the host account.

## Surfaces

**Settings → External harnesses (web).** Every row shows source, path and adapter version when known, and its current state from live resolution. A newer-than-success failure shows as history with its class headline and next step; expanding fetches the full diagnostic. Built from existing widgets (property list, disclosure, code block, copy button, shell command); no new widget or prop.

```
Pi   Available in New Session                             Check connection
     Ran      /usr/local/bin/pi-acp (from PATH, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     Last failure 14:02, session in ~/work/widget:
       Adapter error at session/new after 0.8s; Evener stopped the adapter
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses --harness pi
```

**New Session (web and phone).** A failed start shows the class headline and next step, with a details disclosure that fetches the full diagnostic. A refused start leaves the draft retryable.

**Thread whose harness died or could not resume (web and phone).** The thread's own diagnostic renders with the existing explanation.

**`evener doctor harnesses [--harness <id>] [--json]`.** Read-only and selectorless. Prints each registered profile's live resolution (with candidates) and its failure history. It resolves under the environment it runs in and reports when that resolves a different command or `PATH` than the recorded failure used, which covers both a terminal and an agent session whose environment differs from the hub's. Exits non-zero when a registered profile does not currently resolve to a launchable command; failure history alone does not change the exit status. The `doctor_evener` tool exposes it as a selectorless command that reads the host root, with an optional `harness` argument (a filter, not a session selector), and its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Runs the launch-and-capture core of Settings' Check connection from the terminal and prints the diagnostic; its exit status says whether a session opened. The core moves to shared code; the hub's sandbox admission stays in the hub, so the CLI check skips it and says so. It runs with the calling shell's environment, says so, and writes nothing. It is the agent's only active instrument: doctor's environment comparison tells the agent whether a shell result is representative of the hub. Kept out of doctor so doctor stays read-only.

**Copy diagnostics** copies the `text` field.

**doctoring-evener skill** gains a section on harness failures pointing at the subcommand and the check.

## Phasing

All phases land on top of #9020's resolution change; the builder rebases onto it and reuses its `HarnessEntry` fields.

1. Capture, scrubbing, `*LaunchError`, the refused/uncertain rule in the worker, the failure and success files, `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite. An agent can debug with phase 1 alone.
2. Settings: inventory fields, `evener/harness/diagnostic`, rendering.
3. New Session failure summaries (pre-spawn and worker), thread diagnostics, delegate refusals, web and phone.

## Testing

- Scripted stub harnesses in testdata cover each class: missing command, non-executable candidate, exec failure, exit before `initialize`, JSON-RPC error at `initialize` and at `session/new`, hang past the bind deadline, exit mid-session, auth required, protocol version mismatch.
- Refused versus uncertain: each pre-`session/new` failure and an error reply at `session/new` exit 81 and leave the draft retryable; a hang at `session/new` stays uncertain.
- Class precedence: a stub that answers an error and then exits classifies as `adapter_error`.
- Exit attribution: a stub that exits 1 on its own reports `harness`; a stub that answers an error and stays alive reports `evener` after `session_new`.
- Stderr completeness: a stub that writes its last line just before exiting has that line in `stderrTail`.
- Teardown: a stub whose grandchild holds stderr open does not delay `Close` beyond the grace.
- Scrubbing: stubs echo a declared env value and the MCP grant to stderr; the record holds `$NAME`. A short declared value is left alone.
- History: a failure followed by a success no longer shows in Settings; doctor still prints it as recovered; a recorded failure never blocks a launch.
- Pre-spawn: a missing command and a sandbox refusal each return a diagnostic on the refusal and write no failure file.
- Correlation: a failure file older than the spawn's start is not attached to that start's error.
- `doctor_evener` output contains no `stderrTail` or `peerError`.
- The CLI check writes nothing.
- No test asserts on copy; tests assert classes, steps, exit attribution and structured fields, and the copy test compares the copied value with the `text` field.

## Left to the builder

- Exact Go and AppWire field names and the records' JSON layout.
- The thread owner-store field and its projection, within the constraints of `docs/product/session-activity.md`.
