# Upgrading

What you need to do when a new version changes how Evener works. For the upgrade itself, see [Upgrade the hub](docs/evener-hub.md#upgrade-the-hub).

## Removed and renamed commands

- `evener tui` is gone. Use the web app, the native app or `evener "<prompt>"`. Typing `evener tui` now runs "tui" as a prompt.
- `evener-hub`, `evener-doctor` and `evener-migrate` are now `evener hub`, `evener doctor` and `evener migrate`. Update scripts and service files, and delete the old binaries from your `PATH`.
- `evener-dev` is no longer installed. An old copy in `~/.local/bin` won't be updated.

## Hub settings

- `mobile_base_url` in `hub.toml` is now `public_url`.
- `EVENER_HUB_ADDR` is now `EVENER_HUB_LISTEN_ADDR` for the listen address, or `EVENER_HUB_URL` for a client.
- `codex_sources` and `codex_launches` must be removed from `hub.toml`.

The hub won't start while any of these old names are set.

## iPhone app 0.3.37 and later

The new app (iOS 27.1 or later) replaces the older one (0.3.36 and earlier). Saved hubs, drafts, unsent messages and pending shared items **don't carry over**.

Before you upgrade the phone:

1. Send or copy your drafts and check that pending messages arrived.
2. Save anything waiting from the Share extension.
3. Update your hub under **Settings → Hub**.
4. Install the app and [pair it again](docs/native-app.md) from **Settings → Clients** on the web.

## External harnesses

Evener no longer installs Claude, Codex, Pi or Node for you. Install the ones you use on the `PATH` of the user running the hub. Old bundled copies can be removed with **Remove** under **Settings → Agent setup → External harnesses**.

If your Pi connector is from `pi-acp` 0.0.35 or an old bundle, stop your Pi sessions, open Pi under **Settings → Agent setup → External harnesses**, choose **Remove**, then **Install connector**. Pi sessions won't start until you do. See [External harnesses](docs/external-harnesses.md).

## Tool argument names

Update your own prompts, hooks and Manager instructions if they name these:

- `job_status`, `job_stop`: `target` is now `job_id`.
- `memory_write`, `notes_agent_set`, `delegate_send`, `communicate`: the text argument is `content`.
- `ask_user` options: `detail` is now `description`.
- The tool-call reason `purpose` is now `intent`.

## On the web

The **Update hubs** tab is gone: open a host under **Settings → Hosts** and select **Deploy**. SSH repair actions are replaced by **Provision**. The SSH user is now part of the address, as `user@host`.

<a id="before-shutting-down-an-older-session"></a>

## Sessions from much older versions

**Sessions saved by much older versions resume without their old delegates.** History and files are restored, and the session shows a warning. A delegate that was still running is recorded as lost, and watches that went through old delegate jobs end.

Finish important delegate work on the old version first, then [back up](docs/evener-hub.md#back-up) and [check that the backup restores](docs/troubleshooting.md#check-that-a-backup-restores). `evener migrate` doesn't convert this. Don't delete job or watch files to silence the warning: they're the only record of what the old delegates did.
