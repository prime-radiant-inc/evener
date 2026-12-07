# Manage ACP harnesses on a workspace host

Design for review. Jesse chose installation from Settings; vendor-owned sign-in is the proposed boundary.

## The screen

Add **External harnesses** to **Settings → Agent setup**, next to Agents. Reuse the Settings host picker, section rows, status text and action buttons. On a narrow screen actions wrap under the harness name. No separate dashboard. Desktop and phone New Session keep their existing host and harness choices.

```text
External harnesses                Host: magic-kingdom ▾
OpenCode      Available in New Session       Check connection
Pi            Installed, not offered         Enable
Antigravity   Not installed                  Install and enable
Claude        Sign-in required               Sign-in instructions · Check again
Codex         Available in New Session       Check connection
```

These are illustrative rows. The list always includes all five built-ins plus configured custom profiles. Inventory reads the same registry and executable search path as the launcher. Opening Settings runs no vendor process. Show version only when known. Keep installation, registration, and last connection result separate: a missing binary can still be registered. Only registered, resolvable profiles appear in New Session. A successful check says what worked (ACP session opened), never “account verified.”

## Approaches

Registry-only controls are simpler but still send an administrator to a terminal to install every missing adapter. Install plus vendor-owned login covers the chosen scope and reuses accounts on the workspace host. A credential vault or per-vendor OAuth could reduce terminal visits but would give Evener custody of another account and require five integration lifecycles. Recommend the middle option. Custom command editing, upgrades, uninstall and changing the default session harness are outside this version. Show custom entries and their configuration file location without exposing raw arguments or environment values.

## What each action does

- **Install and enable:** name the host, account, packages, versions and source before confirmation. The receiving host resolves a built-in ID to a shipped recipe; the browser supplies no command, arguments, URL or package. Install in a user-owned location with no sudo, then verify the actual executable and prerequisites under the launch account. Register only after verification. If installation succeeds but registration fails, offer Enable without reinstalling. Never replace an existing installation or a manual override. If a custom override is missing, point to its file instead of running the stock installer.
- **Enable:** store the selection in a separate host-owned registry beside `acp-harnesses.toml`. Settings never writes the manual file. Manual IDs take precedence even when their executable is missing; malformed manual data is reported, never silently bypassed. Serialize and atomically publish managed changes. **Stop offering** removes only the managed selection after warning that cold resume may need it again. Leave running sessions and history intact.
- **Check connection:** explicit, time-bounded ACP initialize and session creation in a disposable directory, then close and reap. Apply the same host isolation requirements as launch. Request no tools, approve no permissions, send no model prompt, and create no Evener conversation. Authentication can first fail at prompt time; show a typed refusal from a real launch as such, without automatic retries. The screen never promises model access or a free vendor account operation. No paid test turn.
- **Sign-in instructions:** on a typed login requirement show a reviewed vendor instruction for the selected host and account; otherwise distinguish failed setup from an unknown auth state. The admin completes login with the vendor on that host and presses Check again. Do not display arbitrary adapter output, open supplied URLs automatically, collect tokens or transfer credentials between hosts. Unknown/custom harnesses get generic guidance.

A successful probe never clears an ordinary turn’s authentication refusal. Keep that observation until a successful ordinary turn or a profile change.

## Ownership and recovery

Use the existing host-admin request path in `cmd/evener-hub/app_host_admin.go`. Inventory is a read; install, registry edits and checks that start a process require existing host configuration mutation authority, enforced on the receiving host. Bind all results to host identity and invalidate stale results after a profile change. An unavailable or older remote host shows its status; never substitute the local host. Installation progress belongs to the host, independent of the Settings view. Reopening the page reads current progress. Deduplicate concurrent requests per host and recipe. After interruption, inspect installed files and registry before offering a retry; do not replay an installer when its outcome is uncertain. Show the failed stage and next action without streaming raw installer logs.

For managed installations, use a per-recipe directory under the host state root (`harnesses/<id>/bin`), resolve the adapter there by absolute path, and include that directory in the managed child’s PATH for companion runtimes. Leave manual profiles and shell startup files unchanged. Verify using a service PATH without user bin directories.

Return a host operation ID before installation starts; reconnect reads its stage by host and recipe even if the initial reply was lost. After interruption enable only if all components verify. Offer installation of an individually missing component only when inspection proves that step safe. For ambiguous or modified files, identify the component requiring manual repair and offer a fresh check.

## Release evidence

Before implementing each recipe, identify the upstream distribution, integrity check, exact version, platform/architecture support, external runtime prerequisites and full launch command. Qualify both the adapter and vendor runtime when separate (notably Pi and Codex). Test the complete user-scope recipe for each of OpenCode, Pi, Antigravity, Claude and Codex on supported Linux and macOS targets. Unsupported combinations must be explicit; do not count a manual instruction as a passing installer. Do not use a moving shell installer as an implicit trust decision.

Exercise two hosts with the same profile name: install on B, verify A is untouched, then choose B's harness in New Session. Cover missing/existing/overridden executables, denied authority, disconnect during install, concurrent external edits, malformed registry, partial install followed by successful enable, login-required then recheck, and zero prompts during checks. Test desktop and phone Settings with the real host request path. Preserve native selection, active threads and cold history. Keep default tests offline; use explicit opt-in for real vendor installations. Update `docs/product/acp-harnesses.md` and the subsystem map when the behavior ships.
