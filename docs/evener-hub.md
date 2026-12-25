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

Anyone signed in to the hub, or holding its token, can do anything the hub can, including running commands as you. There are no separate users or roles. A sign-in link works for whoever uses it first, so don't paste one into chats, tickets or logs.

The token is in `auth-token` in the state folder, normally `~/.local/state/evener/`. The **Pair a phone** code under **Settings → Clients** contains it too, so don't share or screenshot that code. Pairing by sound or by a ten-minute invitation is different: a device gets the token only after you approve it.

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

With systemd, set `KillMode=process`:

```ini
[Service]
ExecStart=/usr/local/bin/evener hub --config /etc/evener/hub.toml
KillMode=process
```

Without it, `systemctl restart` kills every running session in the middle of its work.

From a source checkout on macOS, `scripts/ops/deploy-hub.sh --help` explains rebuilding a launchd hub.

### Restarting the hub

Use:

```sh
evener hub restart
```

It restarts in place, and running sessions keep going. Pass the same `--config` and environment the service uses. The web app has **Restart hub** under **Settings → Hub**.

If a restart does stop your sessions, send a message to resume each one. The `resume_killed_sessions_on_boot` setting does it automatically, but it can repeat a command that already took effect, so it's off by default.

A session whose process crashes while it still has your messages to run starts again by itself, even when the hub was down at the time. If it keeps crashing, the hub gives up after seven tries and the messages stay waiting. Send another message or resume the session to try again. The turn that the crash cut off runs on, so a command in it can run twice.

## Idle sessions

Each session runs in its own process. After an hour with nothing to do, that process exits to free memory. Nothing is deleted: send the session a message and it starts again with its transcript, jobs and memory.

A running turn, shell job, delegate or goal keeps the process alive, and so do an unanswered question and an active watch. Archiving a session retires its process after about a minute. Change the hour with `daemon_idle_timeout`; `"0s"` turns retirement off.

<a id="launch-configuration"></a>

## Settings

Change defaults for new sessions under **Settings → Agent setup**, or ask Evener to do it. See [Configuration](configuration.md).

The hub's own options live in `~/.config/evener/hub.toml`, which you only need to change a default. Every key is in the [hub settings reference](../internal/bundled/skills/operating-evener/references/hub.md). Restart the hub after editing it.

`api_log` records every request to your model provider, including your code and prompts. It's off by default.

To dictate prompts, open **Settings → Hub** and pick a provider and transcription model. Your audio goes to that provider and is billed to your account there.

## Cut off a lost browser

Open **Settings → Clients** in another browser and find the lost one under **Signed-in browsers**. **Sign out** disconnects its open pages and any app that shares its sign-in, and cancels unused sign-in links it made.

Signing out doesn't stop anything that holds the hub's token. A lost device can sign straight back in with any of these:

- a phone pairing code, or the **This hub** link shown where **Pair a phone** is offered
- a sign-in link from an older version of Evener, in its history or bookmarks (the address has no `/auth/code/` in it)
- an app installed from an older version of Evener

If it may have one, [replace the token](#rotate-a-leaked-token-or-revoke-a-lost-device) instead.

<a id="rotate-a-leaked-token-or-revoke-a-lost-device"></a>

## Replace a leaked token or cut off a lost phone

Your phones and scripts share one token. Replacing it cuts them off and signs out every browser. Removing a profile from a phone, or canceling a pairing invitation, doesn't revoke it.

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

Evener has no backup command, and copying files while things are running can give you a broken copy. Shut down each session, stop the hub, then copy `~/.config/evener/` and `~/.local/state/evener/` with permissions preserved. Both hold secrets, so encrypt the copy. Back up your repositories separately, and [check that the backup restores](troubleshooting.md#check-that-a-backup-restores).

Restoring an old backup over newer data loses work. [Storage and backups](security.md#storage-and-backups) lists what is where.

## When something's wrong

See [Troubleshooting](troubleshooting.md).

<a id="trace-browser-appwire-traffic"></a>

To capture the traffic between a browser and the hub, start it with `--appwire-trace NEWFILE`. The file can contain prompts and keys, so keep it private.
