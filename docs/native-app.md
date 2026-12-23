# Use Evener on an iPhone

Connect your iPhone to an Evener hub to start sessions, follow conversations, inspect files and tool output, and send instructions while you're away from your computer. The agent runs on the hub's host, never on the phone.

There is no public App Store listing and no open TestFlight invitation. You need a signed build or TestFlight invitation from your organization, or you build the app from source on a Mac.

The app is for iPhones running iOS 27.1 or later. iPad work is paused, Android delivery is deferred, and there are no voice conversations. A separate Playdate client lives in [evener-client-playdate](https://github.com/prime-radiant-inc/evener-client-playdate).

## Get the app

**From your organization:** install the build they give you and ask which source version it contains. A newer hub and an older phone build may not speak the same protocol.

**From source:** follow [build and run](../ios/README.md#build-and-run). The [distribution guide](design/mobile/ios-build-distribution.md) covers signing, archiving and TestFlight submission.

## Prepare a reachable hub

1. Finish [browser setup and provider configuration](getting-started.md) and check that the hub works from its own computer.
2. Run Evener v0.3.7 or later on the hub. Workspace-wide file search and `@` filename suggestions need v0.3.31 or later.
3. Give the hub an address your phone can reach over your LAN or VPN. `127.0.0.1` on the phone means the phone itself, and the hub listens only on loopback by default. See the [hub runbook](evener-hub.md) and [remote operations](evener-hub-remote-operations.md).

Keep authentication on. Use HTTPS where you need encryption, or a suitably protected private network. The app lets you enter an HTTP hub, but that does not make plaintext safe on an untrusted network. Don't expose the hub to the public internet just to make pairing work.

## Pair the phone

To try the app first, choose **Explore without a hub** to use its built-in demo hub.

### Scan the default code

1. On the computer, open **Settings → Clients** in the browser and check that the hub address is reachable from the phone.
2. On the iPhone, choose **Scan pairing code**, allow camera access and scan the code.
3. The phone saves the connection and opens the Board for that hub.

Keep the code and **Copy link** output private. They give access to your hub and keep working until its authentication token is rotated. On an untrusted network, use encrypted transport before you display or send them.

### Use another hub address

If the browser offers **Use another Hub address** or **Enter Hub address**, use it to supply an address the phone can reach, then select **Create invitation**. This does not change how the hub listens or your network.

1. Scan the invitation with **Scan pairing code**.
2. The phone shows **Reaching your hub**, then **Check this code**. The browser shows the device asking for access and its comparison code.
3. Compare the full code on both screens. If they match, approve with that code's button in the browser. If they differ, do not approve: cancel on the phone and start again with a new invitation.
4. The phone saves the connection and opens the Board.

Invitations expire after ten minutes. If the phone says one expired or another device was approved, create a new one. A device name alone does not prove the request came from your phone.

### Enter the address by hand

On the first pairing screen you can paste a pairing link, an `EVENER-INVITE1:` invitation string or a bare `http(s)://` hub address (include the `://` there).

Or choose **Enter address**:

- **Address:** the hub's base address. You can leave out the scheme, for example `hub.example.com:9180`; the app tries HTTPS first and then falls back to HTTP.
- **Token:** the hub's bearer token. A standard hub refuses a blank one. The hub operator reads it from `auth-token` in the hub state root, `${XDG_STATE_HOME:-$HOME/.local/state}/evener/auth-token` by default (`hub_state_root` in `hub.toml` moves it). Transfer it privately. The app stores credentials in the iOS Keychain.

### Check the connection

Open a session you know and confirm its recent conversation appears. Send a harmless follow-up to check that you can control it too.

Pairing gives access to the hub. It does not set up model credentials, make an unreachable address reachable or start a stopped hub.

## Work from the phone

Open a session and type in its composer to continue the conversation. New work runs in a directory on the host you select, so check both before you send. [Daily work](daily-work.md) explains sending follow-ups, steering and stopping. If a control isn't beside the composer, look in the conversation's toolbar menu.

Putting the app in the background does not stop the agent. When you come back, let it reconnect before you send anything again: a missed reply does not mean the operation failed.

A readable transcript does not show that a change was merged or deployed. Review the diff and run your checks on the project host.

### The Board and Needs you

- **Needs you** lists pending questions, sandbox approvals, warnings and restarts needed. Failed turns appear as cards with **Retry**.
- Tap a section count under the hub name to jump to it. On narrow screens or large text sizes, use the **Sections** menu.
- Board search finds sessions and active projects by name or directory. The menu beside **Projects** shows **Archived projects** and, on a multi-host hub, groups by host. Touch and hold a project to favorite, archive or delete it.
- Inside a conversation, a floating **Needs you** button appears when another session needs you. Tap it to go to the next one, or touch and hold to pick.

### Read a conversation

- Pull the transcript left to see timestamps.
- Runs of agent steps fold into action groups with a count, running indicators and failure counts.
- **Settings → Transcript verbosity** overrides how much this iPhone shows (Chat, Intent, Tools, Activity, Full or Custom), or follows and edits the hub's mobile and desktop defaults.
- When a session is waiting on a question or sandbox approval, the decision card replaces the composer. Your draft is kept.
- Touch and hold a reply for **Quote in reply** or **Select text…**.
- Tap the search button (or `⌘F` on a hardware keyboard) to find text in downloaded messages and tool output. Choose **Search entire conversation** to include older pages, thoughts, collapsed output and notifications.
- `mermaid` code blocks render as diagrams, with a source toggle and full-screen zoom.

### Inspect tools, files and agents

- Tap a tool step to see its request, result and output. Multi-file patches have a **Changed files** list.
- To browse the workspace, open the conversation's sections menu and choose **Session details → Files**, or tap **Working directory** in **Session info**. You can search by name, show hidden files, and use **Share file** or **Save file** to export a whole file.
- Tap an agent in the transcript to open its conversation. On a delegate row, touch and hold and choose **Full details**.
- The toolbar sections menu (`list.bullet`, **Session details**) jumps to **Session info**, **Agents**, **Jobs**, **Watches**, **Tasks**, **Saved links** and **Notes**. In a subagent's transcript it shows that agent's.

### Compose and start sessions

- Tap **+** to attach from **Photo Library**, **Camera** or **Files**, or to **Paste**.
- Type `@` for workspace files, or `/` for skills, plugin commands and session commands such as `/model`, `/effort` and `/goal`.
- Open the waiting list above the composer to **Steer now**, **Edit** or **Remove** a queued message.
- Tap the compose button on the Board for a new session. Choose host, project, model and reasoning effort; **Options** covers harness, plugins, **Manager** and **Advanced options**.

### Session info and actions

Open **Session info** from the sections menu, or touch and hold a Board row. You can edit the name and goal, change model, reasoning effort or pin section, and check the context meter. **Session actions** forks, compacts, clears context, shuts down or archives a stopped session. Touch and hold a sent message to fork from that point. The page also opens the **Repository** (GitHub, GitLab, Bitbucket), offers **Share web link**, and shows usage, cost and access under **Technical details**.

## Notifications

**Settings → Notifications** turns on alerts for **When a session needs you**, **When a session fails** and **When a session stops** (with an unread reply), plus **Hold banners while reading or typing** and **Banner haptics**.

There is no push server. With the app open you get in-app banners. In the background, iOS wakes the app now and then through Background App Refresh to check each paired hub, so alerts can be late. With Background App Refresh off or Low Power Mode on, alerts arrive only while Evener is open.

## Offline history and storage

The app caches up to 100 MB of transcripts across your hubs. When a hub is unreachable, open **On this iPhone** on the Board to read them and keep drafting.

**Settings → Storage → Clear downloaded history** removes cached transcripts. It keeps the open conversation, unsent drafts and queued messages.

## Manage hubs and pair more devices

- **Settings → Current hub → Manage hub** covers hub updates, hub details, resident daemons and remote hosts. Pick a host to edit its providers and credentials, plugins, MCP servers, `AGENTS.md` and launch defaults.
- **Settings → Current hub → Pair another client** issues short-lived invitations. **Direct sign-in link** shows the reusable credential QR, so treat it like your hub token.
- **Settings → Appearance** and **Settings → Keyboard shortcuts** change the look and the hub-synced key bindings.

## Share into a session

Choose **Evener** in the iOS share sheet for text, links, photos or files. In Evener, **Add to a draft** lets you pick a hub and either **New session** or an existing conversation. The material is added to the draft for you to edit and send. **Later** keeps it under **Shared items** on the Board.

## Update the app

Update through whatever channel supplied the app. For a source build, rebuild and reinstall from the revision you want. Updating the hub does not update the phone, and you should keep browser access to the hub in case the phone needs to pair again.

**Coming from the old WebKit-based app (0.3.36 or earlier):** before you install the Swift app, send or copy any unsent drafts, check pending sends on the hub and finish placing items in the share inbox. The new app starts with an empty local workspace, so pair your hubs again. Sessions on the hub are unaffected.

## The phone won't connect

1. Open the hub in a browser on the computer. If that fails too, check the terminal or service running `evener hub` first.
2. Check that the phone is on the right Wi-Fi or VPN. Compare the saved address with the one in **Settings → Clients**. Remove any session path, and don't use `127.0.0.1` for another computer.
3. If an invitation expired or another device was approved, create a new one. The reusable pairing link has no ten-minute expiry, but it stops working when the hub token is rotated.
4. If the app reports an incompatible protocol or version, update the app and the hub. For a support report, give `evener --version` from the hub host and the app's build identifier. A connection error alone does not show a version mismatch.

See [troubleshooting](troubleshooting.md) for hub-side problems. Redact tokens and pairing links from anything you report.
