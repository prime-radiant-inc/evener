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
- `acpprofile.Lookup` reports every unlaunchable profile (not installed, not enabled) as `os.ErrNotExist` (`profile.go:54`, `:171-181`), and `lookupACPProfile` replaces any other registry error, such as a TOML syntax error, with `errACPRegistryUnavailable` (`cmd/evener-hub/app_models.go:765-775`).
- `InventoryEntry` exposes only `Installed` and `PrivateExecutable` booleans; `appwire.HarnessEntry` carries no path, source or version.
- A worker's failed fresh start reaches the hub only as an exit code plus a 64 KiB tail of the worker's own output (`launchFailureError`, `cmd/evener-hub/spawn.go`).
- Only an auth refusal (exit 80) or a process that never started (exit 81) counts as a refused start (`spawn.go:73-79`). Every other worker failure, including a harness that crashes before `initialize` and #9021's error reply to `session/new`, is marked uncertain and its draft is retry-blocked (`app_threadlifecycle.go:219-226`).

## Goals

- Every failed harness launch (session start or resume, delegated child, Settings check) produces a structured diagnostic naming what ran, where it came from, what it shadowed, the step that failed, who ended the process, and the harness's own output.
- The diagnostic renders in Settings, in New Session start failures and Resume failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- A fresh start that provably created no session is refused, so the person's draft stays retryable.
- An agent on the host can run a fix → re-check loop from a terminal without a human pressing a button.

## Non-goals

- Changing resolution or the Settings action set. #9020's work owns both, including the resolved command, adapter version and agent version it adds to `HarnessEntry`. This design reuses those fields and runs no version probe of its own.
- Recording or acting on advertised capabilities (#9023).
- Adapter/agent compatibility rules and companion-program resolution. The harness's own output reports skew; the `PATH` the harness received says where companions come from.
- `--fix` repairs. Every repair the issue lists (restoring bundle modes, removing an inert bundle) disappears with #9020, and a repair that is safe and idempotent should happen automatically per the product guide.
- Health derived from past failures. A recorded failure is history: it never gates a launch and never by itself labels a harness broken.
- Detecting that a failure is stale because something changed. History carries its time; a Check or a launch records the next outcome.
- Diagnostics for the New Session option probe. Options are optional by contract ("Absent or stale options degrade to an empty list, never to a launch failure", `app_harness_options.go`).
- Capturing non-ACP stdout. The SDK owns the stdout stream and its parse diagnostics are deliberately discarded (`session.go:197-198`).

## Anti-goals

- Classification that matches vendor text. Each class derives from a fact Evener's own code produces.
- Leaking a secret Evener handed the harness (declared env values, the MCP grant, manual-entry arguments) into UIs, logs, records or agent transcripts. The `PATH`, working directory and account are diagnostic facts, not secrets, and are shown.
- Vendor text in error messages. Error strings travel to logs, wire messages and a delegating parent's transcript; vendor text travels only in the scrubbed diagnostic.
- A diagnostic path that can block or delay harness teardown.
- One launch's evidence attached to another launch's error.

## Approaches considered

1. **Doctor-only (the issue's proposal).** A doctor subcommand re-resolves profiles and, with `--check`, launches a probe. Cannot show past failures because their evidence was discarded; turns the read-only doctor into a process launcher; leaves Settings and New Session at `Connection did not open.`
2. **Capture, deliver, render everywhere (chosen).** The ACP client captures the evidence; each failure travels with its own launch's error, stays with an affected thread, and updates a per-profile history; one AppWire type renders it; doctor reads the history and stays read-only; a CLI check provides the active probe.
3. **Log-only.** Pipe harness stderr into the hub log. Cheapest, but the operator must find the right log on the right host, vendor output lands in hub logs, and no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics to appear in the UIs.

## Decisions and contracts this changes

- **Refused versus uncertain for fresh session starts (Jesse, 2026-12-17).** A fresh start is refused when Evener provably created no session and the harness is confirmed exited (the same clean-close condition the auth refusal requires today, `session.go:110-113`): `session/new` was never sent (resolution failed, the process never started, it exited, answered an error, timed out or mismatched the protocol before or during `initialize`), or `session/new` was answered, either with an error or without a session id. It stays uncertain when `session/new` was sent and no answer arrived (deadline, transport close), or when the harness's exit could not be confirmed. The rule keys on two facts `*LaunchError` records, whether `session/new` was sent and whether it was answered, never on `step` alone. The worker exits 81 for every refused case except auth, which keeps 80. The comment on `acpStartRefusalExitCode` changes from "never reached session/new" to "provably created no session." A `session/resume` error on an existing thread keeps today's handling. Delegated children have no refused/uncertain distinction (`spawnFailed`, `serve_acp_delegates.go:946-957`) and are unchanged by this rule.
- `docs/product/acp-harnesses.md`: "The Evener transport distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics." Rewritten in phase 1: vendor diagnostics reach the hub's clients, doctor, and the affected thread.
- `rpcError`'s invariant ("without returning the peer's error message or data"): kept for every error string. The peer's message and data move into the diagnostic only.
- `appwire/host_request.go`'s catalog rationale ("none exposes a secret the admin families above do not already carry"): amended for `evener/harness/diagnostic`, which carries harness output.
- 2026-12-05 harness-admin design: "Do not display arbitrary adapter output." Superseded for failed launches.
- Unchanged: exit code 80, and `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`.

## The diagnostic

One Go type (in `internal/acpprofile` or a small sibling package) and one AppWire type, `HarnessDiagnostic`:

**Resolution**
- `source`: `manual` (with the registry path) or `path` (with the winning `PATH` directory).
- `command` (absolute) and `realPath` (symlinks resolved; Homebrew Cellar paths carry the version).
- `candidates`: every location resolution considered, in order, each `missing`, `not_executable`, `chosen` or `shadowed`. A manual profile with an explicit command has one candidate. The single resolution function #9020 leaves behind reports what it visited, whether the profile is enabled, and any registry error with its file and message, even when nothing resolves; it takes its choice from that list, so the diagnostic and the launcher cannot disagree. Which candidate wins does not change.
- `args` for built-in recipes only (fixed, public). A manual entry shows its registry path, as Settings does today.

**Environment**
- The `PATH` the harness received. Companion programs such as `pi` resolve on it, so this is where an agent looks for adapter/agent skew.
- The working directory and the host account.
- The profile's declared `env` names, each marked set or unset. Never values.
- `launcher`: `check`, `session`, `resume`, or `delegate`, and whether the launch carried initial config options.

**Adapter**: `agentInfo` name and version from `initialize` when it answered, otherwise the versions #9020's work records, when known.

**Outcome**
- `step`: `resolve`, `admission`, `spawn`, `initialize`, `session_new`, `session_resume`, or `running`.
- `elapsed` at failure.
- `exit`: who ended the process, and the code or signal from `Wait`. Evener ended it when the launch's own context was done (`exec.CommandContext` in `acpprofile/command.go` kills the child directly on cancellation) or when `supervise`'s `life.Done()` fired (Evener's shutdown, the bind deadline, or `Close`); it is recorded with the step it followed. Otherwise the harness ended it. When both fire together, Evener wins.
- `peerError`: the JSON-RPC code, message, and data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.

**Evener's read**: a `class` and one next step. The first matching row wins:

| Order | Class | Derived from |
| --- | --- | --- |
| 1 | `sandbox_refused` | `admitACPLaunch` refusal (hub, before spawn) |
| 2 | `registry_unreadable` | the registry file failed to parse; carries its path and the parser's message |
| 3 | `not_enabled` | the profile resolves but is not enabled for this host |
| 4 | `not_found` | resolution found no candidate |
| 5 | `not_executable` | candidates exist, none executable |
| 6 | `spawn_failed` | `ErrStartFailed` (exec error from `cmd.Start`) |
| 7 | `login_required` | `ErrAuthenticationRequired` |
| 8 | `protocol_mismatch` | the version check in `initialize`, typed rather than a bare string |
| 9 | `adapter_error` | a `RequestError` at `step` |
| 10 | `timed_out` | a deadline fired while an RPC was pending; `step` names that RPC. `Open` has one 30 s deadline for the whole bind (`session.go:106`) |
| 11 | `exited` | the harness ended the process before bind completed |
| 12 | `exited_during_session` | the harness ended the process after bind |
| 13 | `unknown` | anything else, such as `session/new` answered without a session id |

A launch the caller cancelled (`errSpawnCancelled`, a hub operation's context) is not a harness failure and produces no diagnostic.

## Capture

**In `internal/acpclient`.**
- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB ring buffer, so a chatty harness never blocks.
- Finalizing waits for the stderr read to reach EOF or a 500 ms grace after the process is reaped, whichever comes first, then closes the read end. The last lines are kept, and the grace fits inside `closeLimit`. A descendant that escaped the group kill and writes stderr afterwards gets `EPIPE`; teardown already intends it gone.
- `startHarness`, `bind`, `initialize` and `supervise` record step, elapsed time, exit attribution, the peer `RequestError`, and whether `session/new` was sent and answered, on a `*LaunchError` that wraps the existing sentinels. `Open` returns it in place of today's bare `errors.Join`.
- `LaunchError.Error()` is a fixed message built from step and class only, for example `ACP harness failed at session/new (adapter error)`. Every existing consumer that prints `err.Error()` (`serve_acp.go:246,252`, `app_threadlifecycle.go:216,222`, `serve_acp_delegates.go:947`) therefore carries no vendor text.
- `ProbeConfigOptions` keeps today's behavior.

**Before `Open`.** The worker's and the delegate driver's `acpprofile.Lookup` calls (`serve_acp.go:158`, `serve_acp_delegates.go:472`) and the hub's `lookupACPProfile` and `admitACPLaunch` calls (fresh start `app_threadlifecycle.go:743-747`, resume `spawn.go:446-449` and `app_threadlifecycle.go:1311`) build a `resolve` or `admission` diagnostic from the resolution facts or the refusal, as a `*LaunchError` with the same fixed message.

**Scrubbing**, before a diagnostic leaves the process that captured it: strip ANSI escapes and control characters (keeping newline and tab), force valid UTF-8, and replace each value of the profile's declared `env` names, of the `mcpServers` env (the MCP grant and address from `evenerMCPServers`, `cmd/evener/serve_acp.go:68-76`), and of a manual entry's arguments with a placeholder (`$NAME`, or `<arg N>`). Values shorter than 8 characters are skipped so `1` or `C` never mangles the text. Stderr and peer data remain untrusted text that may hold secrets the harness read itself.

## Where each diagnostic goes

Each failure goes to the places that need it, and each place has one job. None of them is matched to a launch by time.

**1. The failing launch's own error.** A fresh start or a Resume that fails carries its full diagnostic on the wire error, in a typed error-data struct that embeds `ErrorData` (the pattern `TranscriptTurnNotFoundErrorData` uses, `appwire/errors.go`), on whichever error `thread/start` or Resume returns: `HubLaunchError(...).NotAccepted`, `MutationUnknown`, or the unkeyed `HubLaunchError` (`app_threadlifecycle.go:216-226`). Generated TypeScript and Swift clients are regenerated.
- A hub-side failure (resolution, admission) has the diagnostic in hand.
- For a worker failure, the hub chooses a per-launch file path in its run directory beside the launch's pending daemon log (`spawn_daemonlog.go`) and passes it to the worker. The worker writes the scrubbed diagnostic there, mode 0600, before exiting. The hub reads it after the worker fails and removes it with the pending log, so the file needs no retention of its own. A missing or unreadable file leaves today's error text.

**2. The thread, when the thread itself is affected.** When an existing session's harness exits mid-session, or a `session/resume` fails in a worker that holds the thread's ACP owner store (`internal/acpbridge`), the worker stores the diagnostic there. It is served with that thread's read (never in list or summary payloads) and deleted with the thread. A Resume refused in the hub (the harness no longer resolves, or admission refused) is not stored: the thread stays resumable, and the diagnostic rides the Resume error, matching the product guide's "Restore the installation on the same host, then choose Resume harness again."

**3. The profile's history, for Settings and doctor.** Under `userdirs.DefaultStateRoot()` (the host root the registry uses, independent of the project and `EVENER_STATE_DIR`), mode 0600:
- `harness-diagnostics/<id>.failure.json`: the latest launch failure, stamped with time, launcher and working directory.
- `harness-diagnostics/<id>.success`: the time of the latest successful launch or check.
- Each file is written whole and atomically with `fsatomic` by the process that ran the launch: the worker for sessions, resumes and delegates (it already writes the advertised-options cache and turn observations under this root, `cmd/evener/serve_acp.go`), the hub for Settings checks. No read-modify-write, so concurrent launches need no lock; the last writer wins. A failed write produces one diagnostic-output line and never changes the launch outcome.
- Hub-side refusals (sandbox admission, a profile that does not resolve) are not written: admission is project policy, and resolution is a current fact Settings and doctor compute live.
- Nothing reads these files to decide whether a harness may launch. Settings shows the latest failure only while it is newer than the latest success, so a success anywhere on the host hides it from Settings; the failing launch's own error and thread already showed it to the person affected, and doctor keeps printing it as recovered.

**Delegated children.** A failed child writes the profile history, and the parent's `delegate_start` refusal (`acpdelegate.Ending`) carries the class and next step beside today's reason, so the parent harness can say why.

The hub log gets one line per failure: profile id, class, step, exit. No harness output.

## Audience

The hub's clients are one audience: any authenticated client that can open Settings or New Session for a host can read that host's harness diagnostics, including harness output, and anyone who can read a thread can read its diagnostic. That is the audience that already reads everything the harness says in the transcript.

Two exceptions:
- `doctor_evener` is registered for every session (`agent/session_tool_registry.go:578`), including native sessions whose model is a remote provider and sessions under a sandbox. The tool returns the summary and resolution facts without `stderrTail` or `peerError`, and points at `evener doctor harnesses --harness <id>`. Reading the harness output then goes through the session's own shell, so whatever sandbox applies decides whether host files are readable.
- Doctor itself reads the host-local files as the host account.

## Surfaces

**Settings → External harnesses (web).** Every row shows source, path and adapter version when known, and its current state from live resolution, including `not_enabled` and `registry_unreadable`. A failure newer than the latest success shows as history with its class headline and next step; expanding fetches the full record through `evener/harness/diagnostic {id}`, which returns the history record plus `text`, the plain-text rendering produced by the same Go renderer doctor uses. That read joins the host-request catalog (`appwire/host_request.go`), is classified as a read in `cmd/evener-hub/app_host_admin.go`, and appears in the AppWire method catalog; a remote host answers from its own records through the existing host routing. Built from existing widgets (property list, disclosure, code block, copy button, shell command); no new widget or prop. `Connection` keeps meaning the last Check result.

```
Pi   Available in New Session                             Check connection
     Ran      /usr/local/bin/pi-acp (from PATH, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     Last failure 14:02, session in ~/work/widget:
       Adapter error at session/new after 0.8s; Evener stopped the adapter
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses --harness pi
```

**New Session and Resume (web and phone).** A failed start or Resume shows the class headline and next step, with the diagnostic from its error behind a disclosure. A refused start leaves the draft retryable.

**Thread whose harness died or could not resume (web and phone).** The thread's stored diagnostic renders with the existing explanation, following `docs/product/session-activity.md`.

**`evener doctor harnesses [--harness <id>] [--json]`.** Read-only and selectorless. Prints the records root it read (and "no records at <root>" when empty), then each registered profile's live resolution (with candidates) and its failure history. It resolves under the environment it runs in and reports when that resolves a different command or `PATH` than the recorded failure used, which covers both a terminal and an agent session whose environment differs from the hub's. Exits non-zero when a registered profile does not currently resolve to a launchable command; failure history alone does not change the exit status. The `doctor_evener` tool exposes it as a selectorless command that reads the host root, with an optional `harness` argument (a filter, not a session selector), and its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Opens an ACP session in a temporary directory from the terminal, closes it, and prints the diagnostic; its exit status says whether a session opened. It composes the same `acpprofile` and `acpclient` calls the hub's Check uses, without a shared helper (`AGENTS.md`: an abstraction needs three callers). It skips the hub's sandbox admission and says so, runs with the calling shell's environment and says so, and writes nothing. It is the agent's only active instrument: doctor's environment comparison tells the agent whether a shell result is representative of the hub. Kept out of doctor so doctor stays read-only.

**Copy diagnostics** copies the `text` field, or for an error-borne diagnostic the same renderer's output carried beside it.

**doctoring-evener skill** gains a section on harness failures pointing at the subcommand and the check.

## Phasing

All phases land on top of #9020's resolution change; the builder rebases onto it and reuses its `HarnessEntry` fields.

1. Capture (in `acpclient` and before `Open`), scrubbing, `*LaunchError` and its fixed message, the refused/uncertain rule in the worker, the history files, `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite. An agent can debug with phase 1 alone.
2. Settings: inventory fields, `evener/harness/diagnostic`, rendering.
3. Error-borne diagnostics for New Session and Resume (including the per-launch file), thread diagnostics, delegate refusals, web and phone.

## Testing

- Scripted stub harnesses in testdata cover each class: missing command, non-executable candidate, disabled profile, malformed registry, exec failure, exit before `initialize`, JSON-RPC error at `initialize` and at `session/new`, `session/new` answered without an id, hang during `initialize` and at `session/new`, exit mid-session, auth required, protocol version mismatch.
- Refused versus uncertain: every pre-`session/new` failure, an error reply at `session/new`, and an answer without an id exit 81 and leave the draft retryable; a hang at `session/new` stays uncertain; a harness whose exit cannot be confirmed stays uncertain.
- Class precedence: a stub that answers an error and then exits classifies as `adapter_error`.
- Exit attribution: a stub that exits 1 on its own reports `harness`; a stub that answers an error and stays alive reports `evener` after `session_new`; cancelling the launch context reports `evener`.
- Stderr completeness: a stub that writes its last line just before exiting has that line in `stderrTail`.
- Teardown: a stub whose grandchild holds stderr open does not delay `Close` beyond the grace.
- Scrubbing: stubs echo a declared env value, the MCP grant, and a manual argument to stderr; the record holds placeholders. A short value is left alone.
- Error hygiene: for a stub whose stderr and peer error carry a marker string, no `err.Error()`, wire message, hub log line, or delegate refusal contains the marker.
- Per-launch delivery: two overlapping failing launches of the same profile each receive their own diagnostic.
- History: a failure followed by a success no longer shows in Settings; doctor still prints it as recovered; a recorded failure never blocks a launch; hub-side refusals write no history.
- Resume: a harness removed from `PATH` refuses Resume with a `not_found` diagnostic and leaves the thread resumable.
- `doctor_evener` output contains no `stderrTail` or `peerError`.
- The CLI check writes nothing.
- No test asserts on copy; tests assert classes, steps, exit attribution and structured fields, and the copy test compares the copied value with the rendered `text`.

## Left to the builder

- Exact Go and AppWire field names and the records' JSON layout.
- How the per-launch path reaches the worker (flag or `EVENER_*` environment variable).
- The thread owner-store field and its projection, within the constraints of `docs/product/session-activity.md`.
