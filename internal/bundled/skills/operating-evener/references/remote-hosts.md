# Remote hosts: reference

Exact facts for adding and troubleshooting machines that a hub manages over SSH. [Remote hubs](https://evener.org/docs/evener-hub-remote-operations.html) is the guide for people. Here the *controller* is the hub the user browses to and the *host* is the machine it manages.

## What needs the user's decision

Adding or removing a host, Deploy, Restart, Provision (which can copy stored API keys), trusting an SSH host key, and exposing a hub to a network are the user's decisions.

## Host entries

The user adds hosts in **Settings → Hosts**, or in the controller's `hub.toml`:

```toml
[[hosts]]
name = "buildbox"
ssh = "developer@buildbox.example"
roots = ["/srv/projects"]
```

| Key | Meaning |
| --- | --- |
| `name` | Required. Used in session refs and URLs. Fixed once created. |
| `ssh` | Required. SSH destination, `host` or `user@host`. |
| `user` | Only when `ssh` has no `user@`. Setting both is rejected. |
| `evener_path` | Absolute path of the binary when it is not on the host's `PATH`. Deploy requires the file to be named `evener`. |
| `config_path` | The host's `hub.toml` when it is not at the default location. |
| `addr` | Listen address used only when the controller starts a stopped hub. |
| `key_path` | SSH private-key file. A path, never the key itself. |
| `roots` | Project folders on the host. |

Editing `hub.toml` by hand needs a controller restart. Host identity and operation history live separately under the controller's state root.

## Connect

**Connect** keeps a compatible running hub as it is, whatever its build. It installs on a host with no Evener, upgrades an older one, and can start a stopped compatible hub. It refuses a host whose protocol is newer than the controller's: update the controller. SSH, authentication and malformed replies are connection errors and never trigger an install.

At startup the controller reconnects hosts that were connected last run. A host that has never connected waits for **Connect**.

On first Connect, a never-seen SSH host key is recorded in `known_hosts` only if the user's SSH config leaves `StrictHostKeyChecking` at `ask` and no loaded config file sets it. A changed key is always refused.

A host supervised by systemd or launchd should be started through its service manager.

## Where the installed binary comes from

| Controller start flags | Source | Notes |
| --- | --- | --- |
| none, same platform | The controller's own executable | A dirty build may use this. |
| none, different platform | Published build through `install.sh` | Dev, dirty and untagged builds refuse. |
| `--deploy-binary PATH` | That prebuilt `evener` | Wrong OS or architecture is refused. Refused on a dirty controller. |
| `--build-source PATH` | Cross-compiled from a checkout | Needs Go and a built web UI. A stamped controller needs the same commit, clean. Refused on a dirty controller. |
| `--no-deploy` | nothing | Never writes to a host. Wins over the others. |

`--deploy-binary` wins over `--build-source`. The target is `evener_path`, else the running hub's executable, else `command -v evener`, else `~/.local/bin/evener`. An install can succeed and the version check afterward fail, for example when the snapshot channel has moved, so a failed Deploy does not mean nothing was written.

Keep symlinks on the install path unchanged during a Deploy. Two controllers deploying to one host are unprotected: the last write wins. Restart a controller after replacing its binary.

## Failure codes

The host sheet shows a summary, with more under **Technical details**.

| Code | Meaning and next step |
| --- | --- |
| `ssh-auth`, `ssh-unreachable` | Fix the SSH address, key or network. |
| `ssh-host-key` | The user verifies the server key and updates the controller account's `known_hosts`. |
| `protocol-newer` | Update the controller. |
| `old-remote-binary` | The host's Evener is too old to manage. Upgrade it there (for example with `install.sh`) and restart any hub running on that host. |
| `deploy-disabled` | The controller runs with `--no-deploy`. |
| `controller-dirty` | The controller was built from uncommitted changes. Use a clean build. |
| `controller-restart-required` | The controller's binary changed on disk since it started. Restart the controller. |
| `cross-platform-no-source` | No build exists for the host's OS and architecture. Supply `--deploy-binary` or `--build-source`. |
| `evener-path-mismatch` | `evener_path` differs from the running hub's binary. Fix the setting or stop that hub. |
| `preflight-failed` | The host's binary would not run. Check permissions. |
| `deploy-failed` | The install failed. If the supplied artifact was unusable, check `--deploy-binary`. |
| `restart-failed` | The hub did not restart as expected. Check the host's log. |
| `snapshot-channel-moved` | The published snapshot is newer than planned. Use a push source. |

## Interrupted or unconfirmed operations

A lost reply does not prove a write failed. Check the operation in the host's details before starting another. The controller remembers an unfinished Deploy or Restart and finishes it on reconnect. If the host entry changed meanwhile, it stops: restore the entry and retry, or run a new Restart to accept the change. A new confirmed Deploy replaces the old one.

## Host operation store

If the log says a store file has group or other permissions, run `chmod 600` on the named file and restart the controller. A corrupt store is set aside and rebuilt when it can be, with a notice in **Settings → Hub**. A file too damaged for that is left in place; once it is repaired or removed, the next start opens the store. A store written by a newer build pauses host changes until that build runs.

## Provisioning

**Provision** copies a setup bundle to a connected host: provider entries, stored credentials, plugin marketplaces and plugins, `AGENTS.md`, global `launch.toml` defaults, global MCP servers, user skills and commands. The plan lists each item first. Conflicts stay unchecked until the user chooses to overwrite, as does a Google credential JSON. Local paths and directory marketplaces are skipped, and Codex sign-in is done again on the host. A host on an older build returns an empty plan: Deploy first. One run at a time per host.

## Log checks

Run these on the machine that has the problem. Keep logs private and share only build versions, host labels, times and the exact error.

```sh
evener --version
evener hub endpoint --json
EVENER_OFFLINE=1 evener providers list
```
