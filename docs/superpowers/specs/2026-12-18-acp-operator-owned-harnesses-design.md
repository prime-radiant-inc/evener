# Design: operator-installed harnesses, Evener-managed ACP connectors

- Status: approved by Jesse, 2026-12-17 ("looks great. ship it.")
- Complaint: [#9020](https://github.com/prime-radiant-inc/evener/issues/9020). The complaint is accepted; the issue's own no-Evener-files proposal was declined.
- Base: `origin/main` `cf28843458565a6b1bc8c713f8f1480f33d88b14`

## Intent

Evener hosts external ACP harnesses as threads. Today the hub's **Install and enable**
action downloads a pinned bundle holding the vendor CLI, the ACP adapter, and a Node
runtime, and profile resolution prefers that bundle over the operator's own binaries.
Issue #9020 documents the consequences, all verified in the current code:

- A second ~1 GB copy of software the operator already has (`claude` 452 MB, `codex`
  400 MB, `opencode` 174 MB on the reporter's host).
- Silent version skew: the bundle's `claude` 2.1.331 beats the operator's 2.1.351
  because `registry()` resolves `<state root>/harnesses/<id>/bin` first and
  `Profile.Environment` prepends that dir to the child's `PATH`.
- Vendor CLIs and a pinned Node outside brew, npm, vendor updaters, and host
  vulnerability scanning; a vendor security fix reaches an Evener session only
  through an Evener release.
- No way to see what actually runs: `harness/list` reports neither the resolved
  path nor any version.

The approved split: **the agent is the operator's; the connector is Evener's.**

- The agent (claude, codex, pi, opencode, agy, and the Node that runs them) is
  operator-owned. Evener never downloads, pins, or shadows it. It upgrades with
  the operator's own tools and takes effect on the next session.
- The connector (the ACP adapter: `claude-agent-acp`, `codex-acp`, `pi-acp`) is
  installed and managed by Evener, pinned and hash-verified through the existing
  receipt and repair machinery. OpenCode and Antigravity speak ACP natively and
  have no connector.

## Goals

- The operator's installed agent always wins over anything Evener downloaded
  before this change.
- One-click setup survives for the connector layer.
- Harness inventory reports exactly what will run: connector command and version,
  agent path, version, and source.
- A missing agent is a typed, actionable fact naming the program and the vendor's
  install command, at inventory time and at spawn time.
- Enabled state and saved threads survive the migration.

## Non-goals

- No assisted "run the vendor's installer for me" action. If the friction of
  hand-installing agents bites, that is a separate proposal.
- No adapter/agent compatibility contract; #9023 owns it. We report both versions;
  we gate on neither.
- No doctor subcommand; #9022 owns it.
- No change to the manual registry, the built-in recipes' command lines, login
  commands, capability policy, or MCP opt-in.

## Approaches considered

1. **Status quo (keep bundles).** Rejected: it is the complaint.
2. **Pure discovery, no Evener files at all** (the issue's proposal). Declined by
   Jesse: Evener still needs to install or manage the ACP connectors. Adapters are
   the ACP protocol boundary Evener qualifies, and requiring operators to
   hand-install three community adapters removes the setup value Settings exists
   to provide.
3. **Two-layer split (chosen).** Agents resolve to the operator's copy; connectors
   stay pinned, receipted, and repairable under Evener's control.

Sub-decisions inside the chosen approach:

- **Connector precedence.** Built-in recipes resolve the connector from Evener's
  managed install only. An operator who wants to run their own adapter copy uses
  the manual registry, which already overrides everything. Tradeoff, recorded: an
  operator's newer adapter on `PATH` is deliberately unused for built-ins, and the
  reported connector version makes that visible.
- **Node.** The Node that runs the node-based connectors (`codex-acp`, `pi-acp`)
  comes from the operator's `PATH`. `claude-agent-acp` is a native binary and
  needs none. Tradeoff: a host with no Node can no longer run the pi or codex
  connector; the row reports the missing program and the install command. This is
  #9021's host, so the release note and the guide carry the commands.
- **Pre-upgrade bundles.** Reported, never auto-deleted. Settings offers an
  explicit Remove that clears the managed directory.
- **Agent versions.** Probed with a bounded `--version` run at Check time and
  cached on the entry; inventory replays the cache. Path resolution itself is
  stat-only and always fresh.

## Current state (verified at the base commit)

- Catalogs in `internal/acpinstall` pin adapter plus agent plus Node: pi
  (pi-acp 0.0.35 with 8 pinned npm runtime deps, pi 0.85.1, node 22.23.3),
  claude (claude-agent-acp 0.113.0, claude 2.1.331), codex (codex-acp 2.12.1,
  @openai/codex 0.172.0, node 22.23.3), opencode 1.19.6, antigravity (agy 1.5.24).
  The pi connector's launcher script execs the dir's own `node`.
- `registry()` in `internal/acpprofile/managed.go` resolves
  `<state root>/harnesses/<id>/bin` first, falls back to absolute `PATH` entries,
  and sets `p.binDir` when the bundle resolves. `LaunchBlocked` is receipt damage
  in that dir.
- `Profile.Environment` in `internal/acpprofile/profile.go` prepends `p.binDir`
  to the child `PATH` and, for codex, sets `CODEX_PATH` inside the bundle.
  `OwnerEnvironment` clears `binDir` to give the delegation owner a clean `PATH`.
- `InventoryEntry` reports `Installed` and `LaunchBlocked` but no resolved path,
  source, or version. `harnessEntry` in `cmd/evener-hub/app_harness_admin.go` adds
  recipe pins only.
- Settings actions: install (bundle download), enable, disable, check.
  `harnessActionAllowed` gates install on `!Installed && Recipe.Supported`.
- Login commands per id resolve against `binDir` first, then `PATH`.

## The design

### Resolution

Per harness id, precedence:

1. A manual registry entry (absolute command) wins, even if its executable is
   missing. Unchanged.
2. Built-in recipes resolve two independent facts:
   - **Connector** (claude, codex, pi): the adapter resolves from Evener's managed
     install dir, `<state root>/harnesses/<id>/bin`. `codex-acp` and `pi-acp` run
     on the operator's Node from `PATH`; the pi launcher no longer execs a
     private node.
   - **Agent** (claude, codex, pi, opencode, agy): resolved on absolute host
     `PATH` entries.
   - Native recipes (opencode, antigravity) have no connector; the agent is the
     command (`opencode acp`, `agy acp`).
3. Nothing ever resolves an agent from the managed dir.

`Installed` means "can actually launch": the command resolves and, for adapter
recipes, the agent resolves too. Enable requires `Installed`. A row whose
connector is installed but whose agent is missing is not installable and not
enableable; it carries the typed missing fact with the vendor install command.
`LaunchBlocked` stays scoped to managed-dir receipt damage. The manual-entry
precedence rules are untouched.

### Environment

- `Profile.Environment` loses the `binDir` `PATH` prepend. The child `PATH` is
  the operator's own absolute entries.
- `CODEX_PATH` is still set for the codex recipe, pointing at the resolved
  operator codex path. `pi-acp` and `claude-agent-acp` find their agent on
  `PATH`.
- `OwnerEnvironment` keeps its clean-`PATH` contract; the codex override applies
  to the vendor process only.
- Login command resolution: the login tool resolves from the managed dir when
  the tool is the connector (pi-acp), otherwise from `PATH`, with companions on
  `PATH`.

### Actions

- **install**: offered only for recipes with a connector catalog (claude, codex,
  pi); installs connector artifacts only. Native recipes never offer it.
- **enable**: requires `Installed` (connector plus agent). The refusal names the
  missing piece and its install command.
- **disable**: unchanged.
- **check**: opens an ACP session as today, and probes the agent version into the
  cached entry.
- **remove**: deletes `<state root>/harnesses/<id>` after an explicit confirm.
  Purely filesystem: the enabled flag persists, the row returns to
  connector-installable, and pre-upgrade leftovers go with it. Never run
  automatically.

### Observability

`InventoryEntry` and `HarnessEntry` gain optional fields:

- connector command and version (the catalog pin) for adapter recipes,
- resolved agent path, agent version (cached probe), and source (manual, path),
- a typed missing fact: program name plus the per-id vendor install command,
- a leftover fact when the managed dir holds files beyond the current connector
  receipt (pre-upgrade bundle), with the Remove action as the answer.

AppWire TS and Swift types regen; method-table pins update. Version probe flags
are verified per agent during implementation; an agent without a working
`--version` degrades to no version shown, never to an error.

### Migration

- Managed dirs stop resolving agents immediately; `PATH` and manual entries
  govern. Old receipts keep validating (their recorded files exist), so those
  installs keep serving the connector; stray pre-upgrade files are inert and
  reported until Remove clears them.
- Hosts with the agents on `PATH` keep working. A host without Node loses the pi
  and codex connectors until Node is installed; claude needs none. The guide and
  release note carry per-harness install commands.

### Docs

- `docs/product/acp-harnesses.md`: replace the bundle language with the
  two-layer story, per-harness agent install commands verified against vendor
  sources, the hub-service `PATH` visibility caveat, and the migration note.
- `docs/product/subsystems.md`: update the ACP row's responsibilities and
  recovery ownership.

## Staging (each stage lands red-first with focused suites)

- **Stage A** `internal/acpinstall`: catalogs keep connector artifacts only;
  opencode and antigravity catalogs deleted; the pi launcher uses Node from
  `PATH`; glibc prerequisite scoped to the remaining connector binaries;
  installer tests updated. Mechanical fallout in other packages' fixtures gets
  the minimal pin updates; anything semantic is reported for Stage B/C.
- **Stage B** `internal/acpprofile`: resolution split, `Environment` without the
  prepend, `CODEX_PATH` retarget, login resolution split, inventory fields and
  typed missing facts, `Installed` redefined as launchable.
- **Stage C** `cmd/evener-hub` + appwire: action set changes, entry fields,
  typed spawn errors, remove action, TS/Swift regen, hub tests.
- **Stage D** web Settings pane, shared widgets only: connector install copy,
  agent install command, remove action, version and source display.
- **Stage E** docs and migration note; `make docs-check`.

Estimate: 500-800 touched production lines, majority deletions, plus test churn.
Each stage's brief carries its own line budget; overages stop and get reported.

## Constraints

- Default tests stay deterministic; no network in default tests; live install
  tests stay opt-in.
- Linux and Darwin only.
- The Settings UI uses the existing shared widget library (product ruling: ACP
  uses shared Evener widgets).
- The AppWire change is additive-optional fields; both generated clients regen.

## Open items

- Exact per-harness agent install commands are verified against the pinned vendor
  sources in Stage E before they appear in the UI or guide; none are invented.
- #9023 owns the adapter/agent compatibility contract; #9022 owns the doctor
  check.
