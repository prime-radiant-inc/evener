# ACP harness launch diagnostics

Draft for review. Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (with companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start, and answers it with one diagnostic captured when a launch fails and rendered in every Evener surface.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener actually ran, how far it got, what it said, and what it was shadowing. Today the operator gets `Connection did not open.` or `Internal error` and falls back to `evener serve` plus `ps`. #9021 is the motivating case: a bundled `pi-acp`/`pi` pair shadowed the operator's newer pair on `PATH`, the operator's extensions failed to load, and the session died at `session/new` with no visible reason. Two facts would have diagnosed it at once: the resolved adapter was the private copy, shadowing `/opt/homebrew/bin/pi-acp`; and the harness's stderr said `Failed to load extension ... toToolDeclaration is not a function`.

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why a doctor subcommand alone cannot do this

The evidence is discarded at the source, so a reader added later would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: the harness's stderr goes to the null device for every launch.
- `rpcError` (`session.go:83-89`) keeps only the auth-required code and replaces every other peer error with a fixed fallback (`ACP new session failed`, `ACP initialization failed`). Its comment states the current invariant: "without returning the peer's error message or data."
- `probeResolvedHarness` (`cmd/evener-hub/app_harness_probe.go`) collapses every non-auth failure to the string `failed`, which `app_harness_admin.go:227` turns into `Connection did not open.`
- Resolution knows the winning executable and whether it is private (`registry()` in `internal/acpprofile/managed.go`), but `InventoryEntry` exposes only `Installed` and `PrivateExecutable` booleans; `appwire.HarnessEntry` carries no path, source or version.
- A worker's failed fresh start reaches the hub only as an exit code (`cmdutil.ExitACPStartFailed`/`ExitACPStartAuthRequired`) plus a tail of the worker's own output (`launchFailureError`, `cmd/evener-hub/spawn.go`). The worker mints the session id itself, so a failed fresh start never gives the hub one (`spawn.go:783-786`).

## Goals

- Every failed harness launch (session start or resume, delegated child, Settings check, option probe) produces a structured diagnostic naming what ran, where it came from, what it shadowed, the step that failed, who ended the process, and the harness's own output.
- The diagnostic renders in Settings, in New Session start failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- An agent on the host can run a fix → re-check loop from a terminal without a human pressing a button.

## Non-goals

- Deciding whether Evener keeps bundling harnesses (#9020). The design reports whatever resolution produces; if bundles go, the private-install candidate disappears and nothing else changes.
- Granting MCP tools from advertised capabilities (#9023). This design records the `initialize` capabilities; whether `serve_acp.go` acts on them is #9023's decision.
- Adapter/agent compatibility rules, companion-program resolution, and vendor `--version` probes. The harness's own output reports skew.
- `--fix` repairs. A repair that is safe and idempotent should happen automatically per the product guide; the rest belong to Settings' existing repair path, and every repair the issue lists disappears if #9020 lands.
- Recording successful launches or diffing against the last success. #9021 had no prior success to diff against; the candidate list and stderr carry the evidence. Revisit if a real case needs it.
- Capturing non-ACP stdout. The SDK owns the stdout stream and its parse diagnostics are deliberately discarded (`session.go:197-198`); no case so far needs it.

## Anti-goals

- Classification that matches vendor text. Each class derives from a fact Evener's own code produces (table below).
- Leaking any value Evener handed the harness into UIs, logs, records or agent transcripts.
- A diagnostic path that can block or delay harness teardown.

## Approaches considered

1. **Doctor-only (the issue's proposal).** A doctor subcommand re-resolves profiles and, with `--check`, launches a probe. Cannot show past failures because their evidence was discarded; turns the read-only doctor into a process launcher; leaves Settings and New Session at `Connection did not open.`
2. **Capture, record, render everywhere (chosen).** The ACP client captures the evidence; a failed launch writes a host-local record; one AppWire type renders it in every surface; doctor reads records and stays read-only; a separate CLI check provides the active probe.
3. **Log-only.** Pipe harness stderr into the hub log. Cheapest, but the operator must find the right log on the right host, vendor output lands in hub logs, and no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics to appear in the UIs.

## Contracts this changes

- `docs/product/acp-harnesses.md`: "The Evener transport distinguishes a vendor's authentication requirement from other startup failures without exposing vendor diagnostics." Vendor diagnostics now reach the host's admin surfaces and the affected thread. Rewritten in the same change as phase 1.
- `rpcError`'s invariant ("without returning the peer's error message or data"): the sentinel errors stay message-free, and the peer's message and data move into the diagnostic, which has the audience below.
- 2026-12-05 harness-admin design: "Do not display arbitrary adapter output." Superseded for failed launches.
- Unchanged: worker exit codes 80/81 and the refused-versus-uncertain start contract (`spawn.go:73-79`); `errors.Is` on `ErrAuthenticationRequired`, `ErrStartAuthRequired` and `ErrStartFailed`.

## The diagnostic

One Go type (in `internal/acpprofile` or a small sibling package) and one AppWire type, `HarnessDiagnostic`:

**Resolution**
- `source`: `manual` (with the registry path), `private` (the bundle under `<state root>/harnesses/<id>/bin`), or `path` (with the winning `PATH` directory).
- `command` (absolute) and `realPath` (symlinks resolved; Homebrew Cellar paths carry the version).
- `candidates`: every location resolution considered, in order, each `missing`, `not_executable`, `chosen` or `shadowed`. Covers the issue's inert-bundle, `PATH`-shadowed and manual-profile rows without bundle-specific code.
- `args` for built-in recipes only (fixed, public). A manual entry shows its registry path, as Settings does today; its arguments may carry operator secrets.

**Environment**
- The `PATH` the harness received, the working directory, and the host account.
- Allowlisted env names, each marked set or unset. Never values.
- `launcher`: `check`, `options_probe`, `session`, `resume`, or `delegate`.

**Adapter** (when `initialize` answered)
- `agentInfo` name and version, negotiated protocol version, advertised capabilities (MCP transports, session resume, auth methods).

**Outcome**
- `step`: `resolve`, `spawn`, `initialize`, `session_new`, `session_resume`, or `running`.
- `elapsed` at failure.
- `exit`: who ended the process (`harness` or `evener`), its exit code or signal, and for an Evener kill the step it followed (`killed after session_new error`, `killed at the 30s initialize deadline`).
- `peerError`: the JSON-RPC code, message, and data (data capped at 4 KiB).
- `stderrTail`: the last 16 KiB of stderr.

**Evener's read**: a `class` and one next step.

| Class | Derived from |
| --- | --- |
| `not_found` | resolution found no candidate |
| `not_executable` | the only candidates exist but are not executable |
| `spawn_failed` | `ErrStartFailed` (exec error from `cmd.Start`) |
| `exited` | `exit.by = harness` before the step completed |
| `adapter_error` | a `RequestError` at `step` |
| `login_required` | `ErrAuthenticationRequired` |
| `timed_out` | the step's context deadline fired (`ctx.Err()` in `Open`) |
| `protocol_mismatch` | the version check in `initialize`, typed rather than a bare string |
| `sandbox_refused` | `admitACPLaunch` refusal |
| `exited_during_session` | `exit.by = harness` after a successful bind |

## Capture (`internal/acpclient`)

- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A session-owned goroutine drains it continuously into a 16 KiB ring buffer, so a chatty harness never blocks.
- Finalizing the diagnostic waits for the stderr read to reach EOF or a 500 ms grace after the process is reaped, whichever comes first, then closes the read end. The last lines (usually the most useful) are kept, and a descendant that inherited the write end cannot delay teardown beyond the grace, which fits inside `closeLimit`.
- `supervise` records whether the process exited before or after Evener's kill, so `exit.by` distinguishes a harness exit from Evener's teardown after a failed bind.
- `startHarness`, `bind`, and `initialize` record the step, elapsed time and peer `RequestError`. The facts ride a `*LaunchError` that wraps the existing sentinels; the sentinels themselves stay message-free.
- A successful `bind` keeps the `initialize` agent info and capabilities on the session. They are persisted in the existing advertised-options cache (`harness-options/<id>.json`, keyed by fingerprint), which a successful check and an unconfigured fresh launch already write.
- `ProbeConfigOptions` gets the same capture.
- **Scrubbing**, applied before the diagnostic leaves `acpclient`: strip ANSI escapes and control characters (keeping newline and tab), force valid UTF-8, and replace every value Evener handed the process with `$NAME`: the allowlisted env values and the `mcpServers` env values (the MCP grant and address from `evenerMCPServers`, `cmd/evener/serve_acp.go:68-76`). Stderr and peer data remain untrusted text that may hold other secrets the harness read itself; the audience rules below assume that.

## Record

- All records live under `userdirs.DefaultStateRoot()`, the host root the registry already uses, independent of the project and `EVENER_STATE_DIR`.
- One record per profile: `harness-diagnostics/<id>.json`, mode 0600, written atomically with `fsatomic`, holding the latest failure. Stamped with the profile fingerprint (shown as "from a previous installation" once the fingerprint changes) and the launch id below. No success records.
- **Fresh-start correlation.** The hub mints a launch id for each worker spawn and passes it to the worker (flag or environment, builder's choice). The worker stamps the failure record with it. After a refused or failed fresh start, the hub attaches the record only when the launch id matches; otherwise (the worker died before writing, or a concurrent launch of the same profile overwrote it) the start failure carries the summary it has plus a pointer to `evener doctor harnesses <id>`.
- **Thread-attached copy.** When an existing session's harness exits or its resume fails, the worker also stores the diagnostic in that session's ACP owner store (`internal/acpbridge`), so a reloaded thread still shows it. Failures only.
- The hub log gets one line per failure: profile id, class, step, exit, record path. No harness output.

## Audience

- `evener/harnesses/list` already rides the host-admin call path (`app_host_admin.go:40-48`). Each entry gains a summary: source, command, adapter version, and the latest failure's class, step and exit. The summary omits `stderrTail` and `peerError`, which keeps Settings' polling small.
- A new read, `evener/harness/diagnostic {id}`, returns the full record on the same admin path. Settings calls it when the person expands the failure.
- A thread's diagnostic is visible to whoever can read that thread, the same audience as its transcript.
- Doctor and the `doctor_evener` tool read the host-local file on the host, as the host account.

## Surfaces

**Settings → External harnesses (web).** Every row shows source, path and adapter version when known. A failed check or launch shows the class and next step; expanding fetches the full diagnostic. Built from existing widgets (property list, disclosure, code block, copy button, shell command); no new widget or prop.

```
Pi   Not starting                                         Check again
     Adapter error at session/new after 0.8s; Evener stopped the adapter
     Ran      <state>/harnesses/pi/bin/pi-acp (private install, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses pi
```

**New Session (web and phone).** A failed start shows the class's headline and next step, with the attached diagnostic behind a disclosure. The draft is preserved as today.

**Thread whose harness died or could not resume (web and phone).** The thread-attached diagnostic renders where the thread already explains a failed resume.

**`evener doctor harnesses [<id>] [--json]`.** Read-only. Prints current resolution (with candidates) and the recorded failure. Because the hub may run under a service environment, it also reports when the calling shell resolves a different command or `PATH` than the recorded launch used. Exits non-zero when a registered harness does not resolve or its record for the current fingerprint is a failure. The `doctor_evener` tool exposes the same subcommand; it reads the host root rather than the session's state root (registered alongside the existing no-state-root commands in `agent/session_tools_doctor.go`), and its definition text follows `docs/developing-evener/system-prompting.md`.

**`evener harness check <id> [--json]`.** Runs the same probe as Settings' Check connection from the terminal (the probe moves out of `cmd/evener-hub` into shared code) and prints the diagnostic. It runs with the calling shell's environment, says so, and writes no record, so a shell result never masks a failure under the hub's environment. Kept out of doctor so doctor stays read-only and safe as an agent tool.

**Copy diagnostics** emits the same text `evener doctor harnesses <id>` prints.

**doctoring-evener skill** gains a section on harness failures pointing at the subcommand and the check.

## Phasing

1. Capture, scrubbing, the per-profile record, the advertised-cache extension, `evener doctor harnesses`, `doctor_evener`, `evener harness check`, and the product-doc rewrite of the vendor-diagnostics statement. An agent can debug with phase 1 alone.
2. Settings: list summary, `evener/harness/diagnostic`, rendering.
3. Launch-id correlation for New Session failures and thread-attached diagnostics, web and phone.

## Testing

- Scripted stub harnesses in testdata cover each class: missing command, non-executable candidate, exec failure, exit before `initialize`, JSON-RPC error at `session/new`, hang past the step deadline, exit mid-session, auth required, protocol version mismatch.
- Exit attribution: a stub that exits 1 on its own reports `exit.by = harness`; a stub that answers an error and stays alive reports `exit.by = evener` after that step.
- Stderr completeness: a stub that writes its last line just before exiting has that line in `stderrTail`.
- Teardown: a stub whose grandchild holds stderr open does not delay `Close` beyond the grace.
- Scrubbing: stubs that echo an allowlisted env value, and the MCP grant from `session/new`, to stderr; the record holds `$NAME`, never the value.
- Correlation: a failure record with a different launch id is not attached to a start failure.
- No test asserts on copy; tests assert classes, steps, exit attribution and structured fields.

## Left to the builder

- Exact Go and AppWire field names and the record's JSON layout.
- How the launch id reaches the worker.
- Where in the ACP owner store the thread-attached diagnostic lives.
