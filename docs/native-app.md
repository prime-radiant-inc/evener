# Use Evener on an iPhone

The native Swift app connects your iPhone to an Evener hub. The agent still runs on the hub's selected host; the phone lets you start sessions, read conversations, inspect files and tool evidence, manage hub settings, and send instructions. It does not run the coding agent locally on the phone, and voice conversations are not part of the iPhone app.

**Distribution limitation:** this guide documents the source-build path and the repository's internal TestFlight tooling. It does not promise a public App Store listing or an open TestFlight invitation. The current delivery scope is iPhone. iPad work is paused, and Android delivery is deferred despite retained Android development sources. A separate Playdate C client lives in [evener-client-playdate](https://github.com/prime-radiant-inc/evener-client-playdate).

**Tutorial verification is deferred:** the executed tutorial matrix covers CLI
and web only. These iPhone instructions, simulator interaction, physical-device
behavior, and camera pairing have not been verified by those tours. Browser
screenshots are not native evidence. See the [coverage limits](developing-evener/tutorial-tours.md#active-coverage).

## Obtain a build

If your organization supplies a signed build or a TestFlight invitation, use that distribution channel and confirm which source version it contains. A hub snapshot and an older phone build may not implement the same protocol.

Evener runs on iPhones with iOS 27.1 or later. To build from source on a Mac,
follow the [Swift client build instructions](../ios/README.md#build-and-run).
The [distribution guide](design/mobile/ios-build-distribution.md) covers signing,
archiving the Swift app and its share extension, and submitting them to TestFlight.

## Prepare a reachable hub

First complete [browser setup and provider configuration](getting-started.md). Verify that the hub works from its own computer before adding a phone.

The Swift app uses AppWire v7. Evener v0.3.7 is the first release with that
protocol. Its project-page API distinguishes projects with the same key in
the active, archived, and test-run catalogs. When building a hub from source,
use a revision that supports catalog-scoped project pages.

Workspace-wide file search and `@` filename suggestions require Evener v0.3.31
or later. On earlier v7 hubs you can browse folders and type paths directly.
When the paired hub supports them, the iPhone app also uses outline-first
transcript sync, hub-synced transcript display preferences and keyboard
shortcuts, remote host provisioning, recent-activity project sorting,
idempotent session launch, durable send reconciliation, and thought previews.

A physical iPhone cannot reach your computer through `127.0.0.1`: that address means the phone itself. Give it a hub address reachable over your LAN or VPN. The default loopback-only hub listener must be configured appropriately; follow the [hub runbook](evener-hub.md) and [remote operations guide](evener-hub-remote-operations.md).

Keep authentication enabled. Use HTTPS where transport encryption is needed, or a suitably protected private network. The app permits user-entered HTTP hubs; that permission does not make plaintext transport safe on an untrusted network. Do not expose the hub publicly just to make a pairing code work.

## Pair the phone

On first run, choose **Explore without a hub** to try the app against its built-in demo hub (which speaks AppWire locally) before connecting a real computer.

To pair with your hub, keep the authenticated browser open on the computer. There are two pairing flows. The default QR code contains a reusable sign-in link. Choosing another hub address creates a short-lived invitation that requires browser approval instead.

### Scan the default code

1. On the computer, open **Settings → Clients** in the browser. Check that the hub address is reachable from the phone.
2. On the iPhone, choose **Scan pairing code**, grant camera access, and scan the browser's code.
3. The phone saves the connection and opens the Board for that hub.

Keep the code and **Copy link** output private. They contain access to the hub and remain usable until its authentication token is rotated. On an untrusted network, use encrypted transport before displaying or transferring them.

### Use another hub address

If the browser offers **Use another Hub address** or **Enter Hub address**, use that control to supply an address the phone can reach. Review the connection choice and select **Create invitation** to display a QR invitation. This does not change the hub's listener or network configuration.

1. Scan the invitation with **Scan pairing code** on the iPhone.
2. The iPhone displays **Reaching your hub** while registering its claim and switches to **Check this code** once the hub has received it. On the computer, the browser shows the device requesting access and its comparison code.
3. Compare the full code on both screens. If they match, use that code's approval button in the computer's browser. If they differ, do not approve; cancel pairing on the phone and start again with a new invitation.
4. After approval, the phone saves the connection and opens the Board.

Invitations expire after ten minutes. If the phone reports expiry or that another device was approved, create a new invitation and scan it again. A device name alone is not proof that the request came from your phone.

### Verify the connection or enter it manually

Open a known session and confirm that its recent conversation appears. Send a harmless follow-up to verify control as well as reading.

On the first pairing screen, you can also paste a pairing link, an `EVENER-INVITE1:` invitation string, or a bare `http(s)://` hub origin (pasting a bare address on the first screen requires `://`).

To type connection details manually, choose **Enter address**:

- **Address:** enter the hub's base address (its **origin**), with or without a scheme. Omitting the scheme (for example, `hub.example.com:9180`) probes HTTPS first and then falls back to HTTP.
- **Token:** enter the hub's **bearer token** (hub startup automatically loads or creates a token, so leaving this blank causes AppWire to refuse the connection on a standard hub). The hub operator can read the token from the `auth-token` file in the hub state root, `${XDG_STATE_HOME:-$HOME/.local/state}/evener/auth-token` by default (a `hub_state_root` override in `hub.toml` relocates it). Transfer it privately. The app stores credentials in the iOS Keychain.

Pairing grants access to the hub. It does not configure model credentials, make an unreachable address reachable, or start a stopped hub. The [device-pairing reference](device-pairing.md) defines invitation expiry, approval, and credential delivery for client authors.

## Work from the phone

Choose the hub, open a session, and use its composer to continue the conversation. New work runs in a directory on the selected host. Review that host and directory before submitting a task; the phone's storage is not the project's working directory.

The [daily-work guide](daily-work.md) explains the distinction between sending follow-up input, steering current work, and stopping it. Native controls need not occupy the same place as browser controls. Inspect the conversation toolbar menu when an action is not beside the composer.

Backgrounding the app is not a stop request to the agent. On returning, let it reconnect and recover the session before sending the same request again. A disconnected phone cannot tell you that an operation failed merely because it did not receive the reply.

For a code change, use the phone to inspect progress and ask questions, then review the actual diff and run the acceptance checks on the project host. A readable transcript is not proof that the change has been merged or deployed.

### The Board and Needs you

- **Needs you:** pending questions, sandbox approvals, warnings, and restart-needed states appear as rows under **Needs you**, while failed turns appear as cards with an inline **Retry** action.
- **Section navigation:** tap any section count under the hub name to jump straight to that band. At narrow widths or accessibility text sizes, the strip collapses into a **Sections** menu.
- **Search and projects:** Board search finds sessions and active projects by name or project directory. Use the menu beside **Projects** to view **Archived projects** or group projects by host on a multi-host hub. Expand a project to browse its archived sessions, or touch and hold a project for favorite, archive, and delete actions.
- **Triage inside conversations:** while you read a conversation, a floating **Needs you** button appears above the composer whenever another session needs attention. Tap it to jump to the next session that needs you, or touch and hold it to choose from the full list. It hides when nothing needs attention or while the open conversation has its own pending question or approval.

### Reading conversations

- **Folding heading and timestamps:** scrolling toward earlier messages folds the conversation title away so more transcript fits on screen, while keeping current activity visible; scrolling back toward the latest messages restores it. Pull the transcript left to reveal timestamps for messages, replies, and actions, then release to hide them.
- **Action groups and persistence:** consecutive agent steps between replies fold into an action group headed by a count line that also surfaces running spinners and failure counts. Every row you expand or collapse stays that way across leaving the conversation, reconnects, and relaunches.
- **Transcript verbosity:** open **Settings → Transcript verbosity** to set a per-iPhone override (Chat, Intent, Tools, Activity, Full, or Custom) or follow and edit the hub's separate mobile and desktop defaults.
- **Pending questions and approvals:** when a session waits on your answer or a sandbox approval, the decision card replaces the composer until the last pending item clears, keeping any unsent draft intact.
- **Quoting and text selection:** touch and hold a reply to choose **Quote in reply**, or choose **Select text…** to select a specific passage before quoting it into your draft.
- **Mermaid diagrams:** fenced `mermaid` blocks render inline with an offline sandboxed renderer, a toggle between rendered diagram and source, and full-screen pinch-to-zoom.
- **Find in conversation:** tap the search button (or press `⌘F` on a hardware keyboard) to search downloaded messages and tool output with accent highlighting on the current match. Tap the result count or choose **Search entire conversation** to search across older history pages, thoughts, collapsed tool output, and notifications.

### Evidence pages and workspace files

- **Unified evidence pages:** tap a tool step to read its recorded request, structured result, and output at reading width. Shell commands render with Bash syntax coloring above their terminal output, diffs and code wrap cleanly, and multi-file patches include a **Changed files** jump list.
- **Workspace file browser:** open the conversation's sections menu and choose **Session details → Files**, or tap **Working directory** in **Session info**. Browse directories, toggle hidden files, or search by filename and path across the workspace. Markdown files switch between rendered view and source, images support pinch-to-zoom, and **Share file** / **Save file** export the complete file even when a preview is truncated.

### Composing and starting sessions

- **Composer controls:** tap **+** in the composer to attach from **Photo Library**, **Camera**, or **Files**, or to **Paste** text or an image. While focused or holding a draft, the composer shows the context fullness ring along with inline model and reasoning effort pickers.
- **Mentions, skills, and commands:** type `@` to complete workspace `@file` references, or type `/` for skills, plugin commands, and built-in session commands (`/model`, `/effort`, `/goal`).
- **Queued messages:** open the waiting list above the composer to **Steer now** with queued messages, **Edit** an entry back into the draft, or **Remove** it.
- **New session:** tap the compose button on the Board to start a session. Choose the host, project, model, reasoning effort (when supported by the model), and use **Options** to pick a harness, enable plugins, start as a **Manager**, or configure **Options → Advanced options**.

### Session info and actions

Open **Session info** from the conversation's sections menu (or touch and hold a Board row and choose **Session info**):

- Edit the session's **name** or **goal** inline, switch its model, reasoning effort, or Board pin section, and check the context meter.
- Use **Session actions** to fork, compact, clear context, shut down, or archive an eligible stopped session. You can also touch and hold any sent message in the transcript to fork at that point.
- Open recognized GitHub, GitLab, and Bitbucket repositories directly from the **Repository** row, share the conversation URL with **Share web link**, or expand **Technical details** for token usage, estimated cost, and access settings.

### Notifications and Background App Refresh

Open **Settings → Notifications** to configure local alerts independently for **When a session needs you**, **When a session fails**, and **When a session stops** (with an unread reply), along with **Hold banners while reading or typing** and **Banner haptics**.

Evener raises local notifications directly on the iPhone using iOS Background App Refresh rather than a remote push server. While the app is open, in-app banners alert instead; when backgrounded, iOS periodically wakes the app to check each paired hub, notify once per new cause, update the app icon badge with the Needs-you count, and automatically withdraw notifications once their cause ends. When Background App Refresh is turned off or Low Power Mode is active, Settings explains that alerts arrive only while Evener is open.

### Offline history and Storage

Downloaded transcripts across all paired hubs share a 100 MB on-device cache. When a hub cannot be reached, open **On this iPhone** on the Board to read saved conversations and keep drafting messages.

Under **Settings → Storage**, **Clear downloaded history** removes cached transcript copies across paired hubs while preserving the conversation you currently have open, your unsent drafts, and your queued messages.

### Managing hubs, hosts, and pairing from iPhone

- **Hub and host administration:** open **Settings → Current hub → Manage hub** to manage **Hub updates**, **Hub details**, **Resident daemons**, and **Remote hosts → Manage hosts and updates** (including adding hosts, remote updates, and provisioning plans). Pick a machine under the host picker to edit its **Providers and credentials**, **Plugins**, **MCP servers**, **AGENTS.md**, and **Launch defaults**.
- **Pair another client:** open **Settings → Current hub → Pair another client** to issue short-lived QR, shareable text, or setup-sound invitations, compare codes, and approve another device, or expand **Direct sign-in link** for the reusable credential QR and share sheet.
- **Appearance and keyboard shortcuts:** use **Settings → Appearance** to choose System, Light, or Dark appearance, text size, code size, and compact or comfortable spacing, and **Settings → Keyboard shortcuts** to edit hub-synced bindings and hardware Return behavior.

## Inspect an agent

Tap an agent in a transcript to open its conversation. Starting or messaging a delegate also renders as a direct tappable link row in the transcript; touch and hold that row and choose **Full details** to open its recorded evidence page.

Tap the toolbar sections menu (`list.bullet`, accessible label **Session details**) to jump directly to **Session info**, **Agents**, **Jobs**, **Watches**, **Tasks**, **Saved links**, **Notes**, or **Session details** (the full inspector directory, including **Files**). In a subagent transcript, that menu belongs to the agent you are viewing, so **Tasks** opens its checklist and **Agents** opens its children. Back returns to the conversation or list you came from.

## Share into a session

Choose **Evener** in the iOS share sheet for text, links, photos or files.
When you open Evener, **Add to a draft** lets you choose a hub and destination.
Pick **New session** to start a draft, or search for an existing conversation.
The app appends the shared material to the draft so you can edit it before
sending. Choose **Later** to keep the item available from the **Shared items**
toolbar button on the Board.

## Update and recover

**Updating from the WebKit-based iPhone app (0.3.36 or earlier).** Before
installing the Swift update, send or copy any unsent drafts you want to keep,
check pending sends on the hub, and finish placing items waiting in the share
inbox. The Swift app starts with a fresh local workspace. Pair your hubs again
to open their existing conversations. Sessions and work already on the hub
remain available there.

Update the app through the channel that supplied it. For a source build, rebuild and reinstall from the desired source revision using the locked build procedure. Internal TestFlight tooling requires distribution credentials and an available build; its presence in the repository is not a public update service.

Updating hub binaries does not update the phone app. Nor does a successful upload prove a physical-device update preserved app data. Keep a trusted way to reach the hub from the browser in case the phone needs to reconnect or pair again.

If connection fails, check these in order:

1. On the computer, open the hub in the browser. If it fails there too, inspect the terminal or service running `evener hub` before changing the phone's setup.
2. On the phone, connect to the intended Wi-Fi or VPN. Compare the saved address with the reachable address shown in **Settings → Clients**. Remove any session path, and do not use `127.0.0.1` for another computer.
3. If the phone reports that an invitation expired or another device was approved, create a new invitation. The default reusable pairing link has no ten-minute expiry; if the hub token was rotated, obtain a new link instead of repeatedly scanning the old one.
4. If the app reports a protocol or version incompatibility, update through the app's distribution channel and the hub's supported update path. Run `evener --version` on the hub host and retain the app build identifier supplied by its distributor for a support report. Do not assume a connectivity error alone proves a version mismatch.

Use [troubleshooting](troubleshooting.md) for server-side diagnosis. Report versions, the action, and the visible error, but redact tokens and pairing links.
