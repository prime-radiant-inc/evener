# Connector installation and recovery

A user can upgrade a vendor agent without waiting for an Evener
release. Keeping the connector under Evener's control gives the
worker a known ACP entry point. It also lets Settings check the
files the installer published. These responsibilities meet at the
[profile registry](../../internal/acpprofile/managed.go).

## Resolve the program before changing the installation

Use `evener/harness/list` for administration and
`evener/harnesses/list` for session choices. Keep the host, account,
and harness ID together. A manual profile shadows the same managed
ID even when its command is missing. A manual connector can pass an
executable lookup with no vendor agent behind it.

For a managed profile, check these facts separately.

| Fact | Meaning |
| --- | --- |
| `Registered` | The enabled set includes this ID. The ID stays enabled if a prerequisite disappears. |
| `Connector` | The command resolved in `harnesses/<id>/bin` under the host state root. The catalog version alone cannot tell you whether the file exists. |
| `Missing` | The first missing operator program, with an install pointer when known. Check the agent before Node. An absent connector has its own install action. |
| `Installed` | The command resolves and no operator program is missing. A launch block can still prevent use. |
| `LaunchBlocked` | The managed launch check failed. Inspect the receipt and files. A stale Pi launcher can have the right executable name. |
| `Leftover` | A receipt names a removed component, or a managed directory remains for a native ACP program. Removal deletes the directory. |

[Profile.Environment](../../internal/acpprofile/profile.go) keeps
absolute host `PATH` entries, filters host values, and strips
inherited `EVENER_*` keys. Managed connectors receive the resolved
agent in `CODEX_PATH`, `CLAUDE_CODE_EXECUTABLE`, or `PI_ACP_PI_BIN`.
Managed Pi sets `PI_ACP_SUBAGENTS=0`. A manual override must supply
its own configuration. Inspect the service environment if a shell
test and a hub launch disagree.

## Change a single host

[Settings](../../cmd/evener-hub/frontend/src/panes/settings/sections/externalHarnesses.tsx)
confirms installs, removals, and disabling. Verify the target again
when switching hosts. An older host that omits `agentSource` can
still install a bundle. Keep the warning and action label accurate.
[Remote routing](../../cmd/evener-hub/internal/hosts/admin.go) treats
`evener/harness/action` and `evener/harness/setMode` as mutations.

[The receiving hub](../../cmd/evener-hub/app_harness_admin.go)
reads its own inventory. An admitted action returns a queued operation.
The host schedules work after writing the response. While active, the
same action for the same ID returns the operation. A different action
conflicts. Poll inventory even after a lost response. An operation
can outlive the sheet. The in-memory map cannot establish what ran
after a hub restart.

- Install rechecks availability and uses the host's catalog. Enable
  and disable lock the registry and publish the managed selection
  atomically. The separate mode setter patches the manual TOML file.
- Check can verify a repair before registration. A connection check
  [applies launch admission](../../cmd/evener-hub/app_harness_probe.go)
  to a disposable directory, opens and closes an ACP session, and
  supplies no MCP servers. A probe failure before launch can leave
  no new diagnostic.
- Removal checks the live roster and refuses uncertain ownership.
  It serializes against file inspection. Keep enablement separate.
  After successful removal, a registered row can lack its connector.

A successful connection check clears the latest launch failure.
It cannot clear a [turn's sign-in marker](../../internal/acpprofile/observation.go).
The [worker](../../cmd/evener/serve_acp_worker.go) records that marker
on a login refusal and clears it on a completed turn. A changed
profile can have a different fingerprint. This key includes file
size and modification time for the command and resolved agent.
It cannot prove byte identity.

## Publish and inspect a connector

The [Claude and Pi](../../internal/acpinstall/pi_claude.go) and
[Codex](../../internal/acpinstall/open_codex.go) recipes cover macOS
and Linux on amd64 and arm64. Check the package and archive member
when changing a pin. Claude uses a platform binary, Pi a release ZIP,
and Codex an npm archive. Only Claude has a
[Linux loader check](../../internal/acpinstall/prerequisite.go).
Inventory can reuse the result for a minute. Install checks again.

1. The [installer](../../internal/acpinstall/install.go) inspects the
   destination first. A complete copy needs no download. An
   unrecognized installation needs attention before replacement.
2. Verify the download size and SHA-256, extract the chosen entry,
   snapshot the files, and write `receipt.json` in staging. Publish
   the directory by rename, then sync the parent. A failure after
   rename can leave a visible installation.
3. The first inventory request schedules [staging recovery](../../internal/acpinstall/staging_unix.go).
   Check the lease against the directory and take the lock before
   cleanup. Leave live work and unrecognized directories alone.
4. [Settings inspection](../../cmd/evener-hub/app_harness_recovery.go)
   checks recorded files in the background. A launch ordinarily checks
   executability and the recorded file metadata. A known failure can
   trigger another byte check. A missing receipt with no known damage
   can pass the launch check for an operator-provided executable.
   Never equate successful discovery with receipt verification.

## Regression checks

Use two hosts with the same ID. Change one selection and check the
other after a disconnect. Cover a broken manual override, an absent
agent with a valid connector, a stale Pi receipt, a disabled profile
with a leftover directory, and an active session during removal.
Check that a successful probe sends no prompt and preserves a prior
turn's sign-in request. Keep live installation separate from offline
tests.

```sh
go test -skip '^TestLiveInstall$' ./internal/acpinstall ./internal/acpprofile
go test -run '^TestHarness' ./cmd/evener-hub
```
