# ACP harness launch diagnostics

Draft for review. Responds to [#9022](https://github.com/prime-radiant-inc/evener/issues/9022) (with companions #9020, #9021, #9023). The issue asks for an `evener doctor harnesses` check; this design treats it as a request for working instruments when a harness will not start, and answers it with one diagnostic record captured at every launch and rendered in every Evener surface.

## Intent

When an ACP harness fails, the operator (human or agent) needs to know which program Evener actually ran, in what environment, how far it got, what it said, and what changed since it last worked. Today the operator gets `Connection did not open.` or `Internal error` and falls back to `evener serve` plus `ps`. #9021 is the motivating case: a bundled `pi` 0.85.1 shadowed the operator's `pi` 1.10.0, the operator's extensions failed to load, and the session died at `session/new` with no visible reason.

Jesse's direction: surface a good error with diagnostic information in the Evener UIs and in doctor, so that an agent can debug it.

## Why a doctor subcommand alone cannot do this

The evidence is discarded at the source, so a reader added later would have nothing to print:

- `internal/acpclient/session.go:190` sets `cmd.Stderr = nil`: the harness's stderr goes to the null device for every launch.
- `rpcError` (`session.go:84-89`) keeps only the auth-required code and replaces every other peer error with a fixed fallback (`ACP new session failed`, `ACP initialization failed`).
- `probeResolvedHarness` (`cmd/evener-hub/app_harness_probe.go`) collapses every non-auth failure to the string `failed`, which `app_harness_admin.go:227` turns into `Connection did not open.`
- Resolution knows the winning executable and whether it is private (`registry()` in `internal/acpprofile/managed.go`), but `InventoryEntry` exposes only `Installed` and `PrivateExecutable` booleans; `appwire.HarnessEntry` carries no path, source or version.
- A worker's failed fresh start reaches the hub only as an exit code (`cmdutil.ExitACPStartFailed`/`ExitACPStartAuthRequired`) plus the worker's own stderr line (`launchFailureError` in `cmd/evener-hub/spawn.go`).

## Goals

- Every harness launch (session start and resume, delegated child, Settings check, option probe, CLI check) produces a structured diagnostic, success or failure.
- The diagnostic names what ran, where it came from, what it depends on, the environment it saw, the step that failed, the harness's own output, and what changed since the last successful launch.
- The same diagnostic renders in Settings, in New Session start failures (web and phone), on a thread whose harness died or could not resume, in `evener doctor`, and in the `doctor_evener` tool.
- An agent on the host can run a fix → re-check loop from a terminal without a human pressing a button.

## Non-goals

- Deciding whether Evener keeps bundling harnesses (#9020). The design reports whatever resolution produces; if bundles go, the "private install" source disappears from the candidate list and nothing else changes.
- Granting MCP tools from advertised capabilities (#9023). This design records the `initialize` capabilities; whether `serve_acp.go` acts on them is #9023's decision.
- Encoding adapter/agent compatibility rules (e.g. "pi-acp 0.0.36 needs pi ≥ 0.99"). The harness's own output reports skew.
- `--fix` repairs. A repair that is safe and idempotent should happen automatically per the product guide; the rest belong to Settings' existing repair path, and every repair the issue lists disappears if #9020 lands.
- Running vendor `--version` commands to learn companion versions.

## Anti-goals

- Classification that matches vendor text. Evener's read of a failure is computed from structured facts only; no per-vendor regexes.
- Leaking values Evener handed the harness (API keys in allowlisted env) into UIs, logs or records.
- A diagnostic path that can block or delay harness teardown.

## Approaches considered

1. **Doctor-only (the issue's proposal).** A doctor subcommand re-resolves profiles and, with `--check`, launches a probe. Cannot show past failures because their evidence was discarded; turns the read-only doctor into a process launcher; leaves Settings and New Session at `Connection did not open.`
2. **Capture, record, render everywhere (chosen).** The ACP client captures the evidence; every launch writes a host-local record; one AppWire type renders it in every surface; doctor reads records and stays read-only; a separate CLI check provides the active probe.
3. **Log-only.** Pipe harness stderr into the hub log. Cheapest, but the operator must find the right log on the right host, vendor output lands in hub logs, and no UI or agent tool can use it.

Jesse chose approach 2 and asked for the diagnostics to appear in the UIs, reversing the 2026-12-05 harness-admin design's "do not display arbitrary adapter output."

## The diagnostic

One Go type in `internal/acpprofile` (or a small sibling package) and one AppWire type, `HarnessDiagnostic`, with these groups:

**Resolution: what Evener ran**
- `source`: `manual` (with the registry path), `private` (the bundle under `<state root>/harnesses/<id>/bin`), or `path` (with the winning `PATH` directory).
- `command` (absolute), `realPath` (symlinks resolved; Homebrew Cellar paths carry the version), size and mtime.
- `args`, for built-in and manual profiles alike.
- `candidates`: every location considered in order, with its state (`missing`, `not_executable`, `chosen`, `shadowed`). Covers the issue's inert-bundle, PATH-shadowed and manual-profile rows without bundle-specific code.
- `interpreter`: when the command is a `#!` script, the interpreter it names and where it resolves on the harness's `PATH` (catches "no node under launchd").
- `companions`: the recipe's companion program (`pi` for `pi-acp`, `codex` for `codex-acp`, `claude` for `claude-agent-acp`) and where it resolves on the harness's `PATH`. Path only, no version probe.

**Environment: what the harness saw**
- The exact `PATH` passed to the child, `HOME`, the working directory, the host account.
- Allowlisted env names, each marked set or unset. Never values.
- `launcher`: `hub_check`, `options_probe`, `session`, `resume`, `delegate`, or `cli_check`.

**Adapter: what it said about itself** (from a successful `initialize`)
- `agentInfo` name and version, negotiated protocol version.
- Advertised capabilities: MCP transports, session resume, auth methods.

**Outcome: what happened**
- `step`: `resolve`, `spawn`, `initialize`, `session_new`, `session_resume`, `running`.
- `elapsed` at failure; exit code or signal, or `still_running` when Evener gave up waiting.
- The peer's JSON-RPC error: code, message, data (data capped at 4 KiB).
- `stderrTail`: last 16 KiB of stderr.
- `stdoutNoise`: the first 1 KiB of any stdout that was not ACP JSON (an adapter logging to stdout breaks framing).

**Change: what differs from the last successful launch**
- Field-level differences against the last success's resolution, adapter and environment snapshot: command, realPath, mtime, adapter version, companion paths, `PATH`. This is what would have made #9021 obvious.

**Evener's read**
- `class` and one next step, computed from the fields above: `not_found`, `not_executable`, `interpreter_missing`, `spawn_failed`, `exited_early`, `adapter_error` (at `step`), `login_required`, `timed_out`, `protocol_mismatch`, `sandbox_refused`, `exited_during_session`.

## Capture (`internal/acpclient`)

- `connectHarness` gives stderr its own `os.Pipe`, like stdout. A goroutine owned by the session drains it continuously into a 16 KiB ring buffer. The read end closes when `supervise` finishes, so a descendant that inherited the write end cannot delay teardown (the reason stdout already avoids `os/exec` copy goroutines).
- `startHarness`, `bind`, `initialize` and `supervise` record the failing step, elapsed time, exit status, and the peer's `RequestError`. `rpcError` keeps returning the same sentinels (`ErrAuthenticationRequired` etc.) so existing `errors.Is` callers do not change; the full facts ride a new `*LaunchError` that wraps them.
- A successful `bind` keeps the `InitializeResponse` agent info and capabilities on the session.
- `ProbeConfigOptions` gets the same capture.
- At capture time, Evener strips ANSI escapes and control characters (keeping newline and tab), forces valid UTF-8, and replaces every value of an allowlisted env variable it passed to the child with `$NAME`. No other secret pattern matching.

## Record (host state root)

- Every launch writes its diagnostic under `<state root>/harness-diagnostics/`, mode 0600, atomically (the existing `fsatomic` helper).
- Per profile: `lastSuccess` and `lastFailure`, each a full diagnostic stamped with the profile fingerprint (`Profile.Fingerprint`). A record whose fingerprint differs from the current resolution is shown as "from a previous installation."
- Per launch attempt: the worker writes the diagnostic keyed by the session id it was launched for, so the hub can attach the exact record to that session's start failure even when two launches of the same profile fail concurrently.
- For an existing session (resume failure, harness exited mid-session), the diagnostic is also kept with the session so a reloaded thread still shows it.
- The hub log gets one line per failure: profile id, class, step, exit status, record path. No harness output.

## Surfaces

**Settings → External harnesses (web).** Every row shows source, path and adapter version when known. A failed check shows the full diagnostic. Built from existing widgets (property list, disclosure, code block, copy button, shell command); no new widget or prop.

```
Pi   Not starting                                         Check again
     Exited during session/new after 0.8s (exit 1)
     Ran      <state>/harnesses/pi/bin/pi-acp (private install, 0.0.35)
     Shadows  /opt/homebrew/bin/pi-acp
     Changed  last worked Dec 15 with /opt/homebrew/bin/pi-acp 0.0.36
     ▸ Harness output (14 lines)
     [Copy diagnostics]   on buildbox: evener doctor harnesses pi
```

**New Session (web and phone).** A failed start shows the class's headline and next step, with the diagnostic behind a disclosure. The draft is preserved as today.

**Thread whose harness died or could not resume (web and phone).** The persisted diagnostic renders where the thread already explains a failed resume.

**`evener doctor harnesses [<id>] [--json]`.** Read-only. Prints current resolution and the recorded `lastSuccess`/`lastFailure`. When the calling shell's resolution differs from what the hub last ran, it says so ("works in my terminal"). Exits non-zero when a registered harness does not resolve or its latest record for the current fingerprint is a failure. The `doctor_evener` tool exposes the same subcommand.

**`evener harness check <id>`.** Runs the same probe as Settings' Check connection from the terminal (the probe moves out of `cmd/evener-hub` into shared code), prints the diagnostic, writes the record with `launcher: cli_check`. It runs with the calling shell's environment and says so. Kept out of doctor so doctor stays read-only and safe as an agent tool.

**Copy diagnostics** emits the same text `evener doctor harnesses <id>` prints, so a person can paste it into an agent session.

**doctoring-evener skill** gains a section on harness failures pointing at the subcommand and the check.

## Calls made (overrule as needed)

- Settings shows manual-entry arguments; the 2026-12-05 admin design hid them.
- Successful launches write records too, to support the change diff.
- The CLI check runs with the shell's environment rather than asking the hub to run it, because no CLI-to-hub client exists; the record labels the launcher and doctor flags environment differences.

## Phasing

1. Capture, records, `evener doctor harnesses`, `doctor_evener`, `evener harness check`. An agent can debug with phase 1 alone.
2. Settings rendering and the richer check result in `harness/list`.
3. New Session failures and dead-thread diagnostics, web and phone.

## Testing

- Scripted stub harness binaries (shell scripts in testdata) cover each class: missing command, non-executable file, missing `#!` interpreter, exit before `initialize`, JSON-RPC error at `session/new`, stdout noise, hang past the step budget, exit mid-session, auth required.
- Secret replacement: a stub that echoes an allowlisted env value to stderr; the record contains `$NAME`, never the value.
- Teardown: a stub whose grandchild holds stderr open does not delay `Close`.
- Change diff: success then failure with a different resolution reports the changed fields.
- No test asserts on copy; tests assert classes, steps and structured fields.

## Left to the builder

- Exact Go and AppWire field names, and the JSON layout of the record files.
- Retention of per-attempt records (count or age bound).
- Whether `evener harness check` gains `--json` in phase 1 or reuses doctor's renderer.
