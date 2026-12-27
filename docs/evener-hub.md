# Run the hub

Run the hub, keep it running, reach it from your other devices, and upgrade it safely. The hub is the program behind the web app: it starts your sessions and keeps their history. If you're new, start with [Your first task](getting-started.md).

## Start the hub

Run it as the user who owns your code and your Evener settings:

```sh
evener hub
```

In a terminal it prints a private sign-in link. Open it, press **Sign in**, and that browser stays signed in, so `http://127.0.0.1:9180` works from then on. The link signs in one browser and lasts ten minutes. For another browser, or once it has expired, get a new one in another terminal:

```sh
evener hub login-url
```

The hub listens on `127.0.0.1:9180`, which only this machine can reach. `--addr HOST:PORT` changes that for one run. One hub runs per user; if you're told another one holds the lock, use it or stop it. Don't delete `hub.lock`.

To check that it's up:

```sh
curl -fsS http://127.0.0.1:9180/api/health
```

That doesn't test your model provider. To set one up, see [Connect a model](connecting-a-provider.md).

<a id="trust-boundary"></a>

## Trust boundary

Anyone signed in to the hub, or holding its token, can do anything the hub can, including running commands as you. There are no separate users or roles. A sign-in link lets in whoever opens it, so don't paste one into chats, tickets or logs.

The token is in `auth-token` in the state folder, normally `~/.local/state/evener/`. The **Pair a phone** code and the **This hub** link under **Settings → Clients** don't contain it, but they sign in whoever uses them, so don't share or screenshot them. Unused, they stop working after 30 days. Pairing by sound or by invitation is different: a device gets access only after you approve it.

## Reach it from another device

The hub speaks plain HTTP. Don't put it directly on a network you don't trust.

- **From a laptop, with SSH:** forward the port and open the sign-in link on the laptop.

  ```sh
  ssh -N -L 9180:127.0.0.1:9180 you@hubmachine
  ```

- **From a phone:** open **Settings → Clients** and pair it. See [Device pairing](device-pairing.md) and the [native app](native-app.md). The phone has to be able to reach the hub, for example over a VPN.
- **Over a VPN or private network:** firewall the port to the people who should have it, *then* change the listen address.
- **Behind an HTTPS proxy:** set `public_url` to the `https://` address. Have the proxy mark the cookie `Secure`, pass WebSockets, and keep `/auth/` paths out of its logs.

For machines the hub should run work on, see [Remote machines](evener-hub-remote-operations.md).

## Keep it running

Use your service manager. Give the service its own copy of any environment variables and XDG paths it needs, since it doesn't see what you export in a shell. Keep secrets out of the command line.

With systemd, set `KillMode=process` and `OOMPolicy=continue`:

```ini
[Service]
ExecStart=/usr/local/bin/evener hub --config /etc/evener/hub.toml
KillMode=process
OOMPolicy=continue
```

Without `KillMode=process`, `systemctl restart` kills every running session in the middle of its work. Without `OOMPolicy=continue`, systemd stops the hub itself when the machine runs out of memory and kills one of its sessions.

From a source checkout on macOS, `scripts/ops/deploy-hub.sh --help` explains rebuilding a launchd hub.

### Restarting the hub

Use:

```sh
evener hub restart
```

It restarts in place, and running sessions keep going. Pass the same `--config` and environment the service uses. The web app has **Restart hub** under **Settings → Hub**.

A session whose process crashes with waiting messages and no interrupted turn starts again by itself, even when the hub was down at the time. A session whose turn was cut off mid-run stays stopped unless `resume_killed_sessions_on_boot = true`, because re-running an interrupted turn unattended can repeat a command whose external effect already happened.

If the session can't start, the hub goes on trying. If it does start and crashes seven times before it finishes a message, the hub gives up. The messages that hadn't begun stay waiting, and any cut-off turn stays unfinished in the transcript. Send another message or resume the session to run them.

If a restart stops your other sessions, send a message to resume each one. With `resume_killed_sessions_on_boot = true`, the hub also resumes mid-turn crashes, sessions that were told to end (`SIGTERM`, which is what `systemctl restart` sends without `KillMode=process`), and sessions that died with the previous hub without waiting messages.

## Idle sessions

Each session runs in its own process. After an hour with nothing to do, that process exits to free memory. Nothing is deleted: send the session a message and it starts again with its transcript, jobs and memory.

A running turn, shell job, delegate or goal keeps the process alive, and so do an unanswered question and an active watch. Archiving a session retires its process after about a minute. Change the hour with `daemon_idle_timeout`; `"0s"` turns retirement off.

<a id="launch-configuration"></a>

## Settings

Change defaults for new sessions under **Settings → Agent setup**, or ask Evener to do it. See [Configuration](configuration.md).

The hub's own options live in `~/.config/evener/hub.toml`, which you only need to change a default. Every key is in the [hub settings reference](../internal/bundled/skills/operating-evener/references/hub.md). Restart the hub after editing it.

Leave `api_log` off unless you need to [diagnose a provider call](security.md#share-diagnostics-safely).
It can save your prompts, code, and the model's replies. The hub default
applies when it starts a new Evener process, including on resume. An explicit
launch setting takes precedence. Running processes keep their own setting.

To dictate prompts, open **Settings → Hub** and pick a provider and transcription model. Your audio goes to that provider and is billed to your account there.

### Automatic plugin upgrades

By default, the hub refreshes all registered marketplaces at startup
and then every 12 hours. This can contact Git hosts and download the
default catalogs even if you haven't installed a plugin. The hub then
tries to upgrade [plugins you opted in](plugins.md#control-automatic-upgrades).
It keeps earlier revisions for sessions that still use them.

To stop these background passes, set `plugin_auto_upgrade = false`
at the top level of `hub.toml` and restart the hub. To change the
interval instead, use a duration such as `plugin_auto_upgrade_interval = "24h"`.
Zero restores the 12-hour interval.

The switch leaves manual operations available. Opening plugin
settings can still contact Git hosts to check for updates.

<a id="cut-off-a-lost-browser"></a>

## Cut off a lost browser, phone or other device

Open **Settings → Clients** in another browser and find the lost one under **Signed-in browsers and devices**. **Sign out** disconnects it and anything that shares its sign-in, and cancels unused sign-in links and pairing codes it made. A device you approved is listed even before it first connects, so you can sign that out too.

Two phones that scan the same code share one sign-in. To give each its own, choose **New link** before the second one scans.

Signing out doesn't stop anything that holds the hub's token. A lost device may have it from any of these:

- pairing with an older version of Evener; such a phone isn't in the list
- a sign-in link from an older version of Evener, in its history or bookmarks (the address has the contents of `auth-token` after `/auth/`)
- an app installed from an older version of Evener

If it may have one, [replace the token](#rotate-a-leaked-token-or-revoke-a-lost-device) instead.

<a id="rotate-a-leaked-token-or-revoke-a-lost-device"></a>

## Replace a leaked token

Your scripts, and phones paired with an older version of Evener, share one token. Replacing it cuts them off and signs out every browser and paired device. Removing a profile from a phone doesn't revoke its access: [sign it out](#cut-off-a-lost-browser).

1. Stop the hub through your service manager and make sure it stays stopped. Running sessions continue; replacing the token doesn't stop them.
2. Move the old token out of the way. Use your `hub_state_root` if you've set one.

   ```sh
   mv ~/.local/state/evener/auth-token ~/evener-old-token
   chmod 600 ~/evener-old-token
   ```

3. Start the hub. It creates a new token.
4. In a browser that was signed in before, open `http://127.0.0.1:9180/api/debug/subscriptions`. You should be refused (401). If you get data, the old token still works: check that you stopped the right hub and moved the right file.
5. Sign your browsers in again, each with its own link from `evener hub login-url`. Pair your phones again and update scripts.
6. Delete `~/evener-old-token`.

Old backups and terminal scrollback may still hold the old token. That's harmless once step 4 refuses it.

<a id="upgrading-and-migrating-safely"></a>

## Upgrade the hub

Read [Upgrading](../UPGRADING.md) for changes that need action.

In the web app, open **Settings → Hub** and choose **Update and restart** under **Updates**. From a terminal, run `evener upgrade` and then `evener hub restart`.

**Sessions that are already running stay on the old version.** To move one, choose **Shut down** in its actions menu, then send it a message. **Stop** only interrupts the current turn.

If you're upgrading from a much older version:

1. Finish important work, shut down your sessions and [back up](#back-up).
2. Run `evener migrate --dry-run --verbose` and read what it would move.
3. Run `evener migrate`, restart the hub and check that your sessions are listed.

Keep the backup until you've checked. Don't assume an older Evener can read what a newer one wrote.

## Back up

Evener has no backup command. Make an offline copy on each host.

1. Check the service account's home, environment, and chosen hub config.
   Start with `~/.config/evener` and `~/.local/state/evener`. An absolute
   `XDG_CONFIG_HOME` or `XDG_STATE_HOME` replaces the corresponding base
   directory before Evener appends `evener`. Record any overrides.
2. Finish running jobs, shut down each session, and stop the hub.
   Prevent automatic restarts. A running session can still write after
   the hub stops.
3. Copy both directories and any files stored elsewhere. Include the
   selected config, the hub's `hub_state_root`, the project folders
   matched by `state_glob`, and the `past_index_db` database with its
   SQLite companions. Changing the hub root leaves the other paths alone.
4. Preserve permissions and encrypt the copy. Back up repositories
   separately and [check that you can read the
   history](troubleshooting.md#check-that-a-backup-restores).

**Settings → Storage → Technical details → Past index** shows a search
file the hub can rebuild. Keep the separate `past_index_db` database
(default `index.db`). It holds the hub's identity, archive decisions,
favorites, pins, and seen markers.

Restoring an old backup over newer data loses work. [Storage and backups](security.md#storage-and-backups) lists what is where.

## When something's wrong

**Refreshing or reopening a conversation can send a waiting message.**
The browser can deliver a message from its outbox when it reloads
that conversation, even if it stayed connected to the hub. Reconnecting
can also send it. The message can restart an idle agent.

If new replies appear but the session still looks closed, let the page
refresh the conversation. Check the latest reply and any waiting
messages before sending again. If the controls still look wrong,
save a copy of your draft before reopening the same session.

If only one session stays stuck, note the time and whether another tab
shows the same problem. Leave the session running while you investigate.
See [Troubleshooting](troubleshooting.md).

<a id="trace-browser-appwire-traffic"></a>

To capture the traffic between a browser and the hub, start it with `--appwire-trace NEWFILE`. The file can contain prompts and keys, so keep it private.
