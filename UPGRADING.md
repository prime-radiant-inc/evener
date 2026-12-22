# Upgrading

Breaking changes and migration notes for evener.

## Upgrading to the Swift iPhone client

The native Swift iPhone client (`0.3.37` and later, iOS 27.1+, AppWire v7) replaces the earlier WebKit-wrapped iPhone app (`0.3.36` and earlier). It does **not** open the hub's web workspace and starts with a **fresh local workspace** — saved hub connections, local drafts, pending sends, and share-inbox items from `0.3.36` or earlier do **not** carry over.

Before upgrading from `0.3.36` or earlier:

1. Finish or copy any unsent drafts and verify pending sends in the older app.
2. Place or save any pending Share extension items.
3. Update your hub in **Settings → Hub** (Updates) so it supports AppWire v7 and current iPhone features.
4. After installing the Swift app, pair your hub(s) again from **Settings → Clients** on the web (see [Native app](docs/native-app.md)).

## External harnesses (ACP): operator-installed agents and Pi connector upgrade

Earlier Evener builds installed vendor agents and a private Node runtime beside managed ACP connectors. Managed directories now hold **Evener's connector only**:

- Install vendor agents (`claude`, `codex`, `pi`, `opencode`, `agy`) and Node (for `codex` and `pi`) on the host service's `PATH`.
- Pre-upgrade bundled files appear as leftovers in **Settings → Agent setup → External harnesses**. Use **Remove** to clear them (reclaiming roughly 1 GB on hosts that had full bundles) while keeping your enabled selection, saved threads, and your own agent installations.
- **Pi upgrade from `pi-acp` 0.0.35 or a private-Node bundle:** New launches and resumes are blocked until you stop running Pi sessions on that host, choose **Remove** on the Pi row, and then choose **Install connector** (see [External harnesses](docs/external-harnesses.md)).

## Retired UI surfaces and host settings

- **Test runs retired:** The separate **Test runs** rail section and launch-origin grouping are removed across the hub, web, and native clients. Projects group strictly by active and archived status.
- **Web "Update hubs" tab removed:** On the web, **Settings → Hosts** no longer has a separate **Update hubs** tab; open the target host's sheet in **Settings → Hosts** and select **Deploy** instead. (On iPhone, **Settings → Current hub → Manage hub → Manage hosts and updates → Update hubs** remains available.)
- **Legacy SSH upgrade & host heal UI removed:** Ad-hoc SSH repair/heal actions are replaced by structured **Host provisioning** in **Settings → Hosts** and **Settings → Providers & credentials** (**Provision full config…**); see [Remote operations](docs/evener-hub-remote-operations.md).
- **Separate SSH user field retired:** Web and native host Add/Edit forms combine SSH user and host into one `user@host` address field. Existing hand-edited `hub.toml` entries still display as `user@host`, and setting both `user` and `user@...` in `ssh` is rejected.

## Tool argument renames (scripts, prompts, and Managers)

If you author custom prompts, hooks, or Manager workflows that name tool arguments explicitly:

- `job_status` and `job_stop`: `target` renamed to `job_id`.
- `memory_write`, `notes_agent_set`, `delegate_send`, and `communicate`: payload argument unified on `content`.
- `ask_user`: option `detail` renamed to `description`.

Legacy aliases are healed where supported, but update custom prompts and automation recipes to the current parameter names.

## Before shutting down an older session

**Saved sessions that hold legacy delegate lifecycle state, or watches addressed
through legacy delegate jobs, resume on the current runtime without that
state.** The retired rows stay in the job journal and are ignored; the session
reports a `legacy_delegate_state` warning when it starts. History, the workspace
and every other saved record restore normally. Delegates that ran under the
older runtime are not resumed: one that was still running is recorded as lost,
like any job that did not survive a restart, and watches addressed through them
end. Review their results in the transcript and start any remaining work as new
delegates. `evener migrate` moves supported layouts and provider
configuration; it does not convert this retired state.

Finish essential work on the old runtime before the
[maintenance shutdown](docs/evener-hub.md#upgrading-and-migrating-safely), make
a consistent private backup, and run the provider-free
[history restore rehearsal](docs/security.md#rehearse-history-restoration).
A hub restart does not replace a session daemon. Do not remove job or watch
journals to silence the warning: they are the only record of what the old
delegates did.

## Unreleased — the `evener tui` subcommand is removed

The interactive terminal dashboard (`evener tui`, `cmd/evener-tui`) is gone.
The non-interactive CLI and the web and native clients are unchanged. `evener
tui` is now an ordinary unknown first word: it is not a subcommand, so it runs
as a prompt (or, with no prompt on an interactive terminal, prints usage and
exits 1). Use the web UI served by `evener hub`, the native app, or the
non-interactive CLI (`evener "<prompt>"`, `evener serve`, `evener doctor`).

## Unreleased — `evener-dev` is no longer installed

`evener-dev` is repository dev and test tooling, not part of an install.
`install.sh`, `make install` and `evener upgrade` now install `evener`
alone. Build `evener-dev` from a checkout with `make build-dev` when you
need it.

Release archives no longer carry `evener-dev`: they hold `evener` alone.
No tagged evener release ever required `evener-dev` in the archive — `v0.2.0`,
the first evener-named release, already installs `evener` alone
(`installBinaries`) — so the only `evener upgrade` that still needs it is a
development/snapshot build from the transition window between the binary
consolidation and the evener-only `installBinaries`; those have aged out, and
such a build must reinstall with `install.sh` to move past them. An
`evener-dev` that an earlier install left in `~/.local/share/evener/bin` (and
its `~/.local/bin` link) is no longer updated. Remove it if you don't use it:

```sh
rm -f ~/.local/bin/evener-dev ~/.local/share/evener/bin/evener-dev
```

## Unreleased — Tool `purpose` param renamed to `intent`

The shared tool parameter that carries the agent's stated reason for a call
was renamed from `purpose` to `intent`. New tool calls carry `intent` only.
Readers fall back to `purpose` when `intent` is absent, so transcripts
recorded before 2026-08-29 still render their tool-intent line in the hub
and `evener doctor`.

## Unreleased — Binary consolidation

### Summary

All standalone `evener-<x>` binaries are consolidated into two binaries:

| Binary | Subcommands |
|--------|-------------|
| `evener` | `serve`, `hub`, `doctor`, `migrate`, `openai`, `upgrade`, `plugin`, `launch-check` |
| `evener-dev` | `dev`, `fuzz-harvest`, `fuzzcov`, `fuzzregistry`, `internalcheck`, `tomlcheck`, `transcript-v2-upgrade` |

The five old binaries (`evener-hub`, `evener-tui`, `evener-doctor`, `evener-migrate`,
and the dev/test tooling CLIs) are gone. Their functionality lives on as
subcommands.

### Migration

**Replace every old binary invocation with the subcommand form:**

```sh
# Before
evener-hub
evener-tui
evener-doctor locate <session-id>
evener-migrate

# After
evener hub
evener doctor locate <session-id>
evener migrate
```

(The `evener-tui` row of this historical migration became `evener tui`; that
subcommand was later removed — see the top of this file.)

Dev/test tooling:

```sh
# Before
evener-fuzz-harvest
evener-fuzzcov
evener-internalcheck

# After
evener-dev fuzz-harvest
evener-dev fuzzcov
evener-dev internalcheck
```

### Install

`make install` now installs `evener` alone instead of five binaries (see
"`evener-dev` is no longer installed" above). If you have old binaries on
your `PATH`, remove them:

```sh
rm ~/.local/bin/evener-hub ~/.local/bin/evener-tui \
   ~/.local/bin/evener-doctor ~/.local/bin/evener-migrate
```

The self-update (`evener upgrade`) path installs the new `evener`
automatically.

### Release archives

Release archives now contain one binary (`evener`) instead of five. The
archive name (`evener_<os>_<arch>.tar.gz`) and directory layout are unchanged.
`install.sh` installs `evener` from them.

### Go version

The Go toolchain requirement is bumped from **1.25.x** to **1.27**.
`go.work` and all `go.mod` files declare `go 1.27.0`, and `go.work` pins
`toolchain go1.27.4`: CI's `actions/setup-go` installs that release, and a
local `go` older than it switches to it automatically unless
`GOTOOLCHAIN=local` is set. `golang.org/x/tools` is v0.52.0: releases before
v0.50.0 cannot read the export data Go 1.27.4 writes.

### golangci-lint

golangci-lint is bumped from **v2.12.2** to **v2.15.0** (built with Go 1.27).
Run `make tools` to install the new version. The `govet` `inline` analyzer is
disabled in `.golangci.yml` — it produces false positives on test helper
functions that are deliberately not inlined.

### Makefile targets

Removed targets (functionality now in `make build` / `make build-dev`):
- `make build-tui`
- `make build-doctor`
- `make build-migrate`

(`make build-hub` is retained as an alias for `build-runtime`.)

New targets:
- `make build-dev` — builds the `evener-dev` dev/test infrastructure binary
- `make build-all` — builds both `evener` and `evener-dev`

### Scripts

All scripts under `scripts/` that invoked `evener-<x>` binaries now use
`evener <subcommand>` or `evener-dev <subcommand>`.

### Library packages

The `cmd/evener-<x>` directories are now library packages (not `package main`)
with a `Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int`
entry point. The dispatch binaries (`cmd/evener`, `cmd/evener-dev/bin`) call
these `Run` functions.

### Self-invocation

The TUI previously spawned `evener-hub` as a separate process. It now spawns
`evener hub` (the `evener` binary with the `hub` subcommand). Binary resolution
via `binresolve.Resolve` uses the `evener` binary name.
