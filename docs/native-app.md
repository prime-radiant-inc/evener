# iPhone app

Connect your iPhone to your Evener hub to start sessions, follow them and answer questions while you're away from your computer. The agent runs on the hub's machine, never on the phone.

## Get the app

It isn't in the App Store and there's no open TestFlight invitation. Either:

- install the build or TestFlight invitation your organization gives you, or
- [build it from source](../ios/README.md#build-and-run) on a Mac.

It needs an iPhone with iOS 27.1 or later. There's no iPad or Android release and no voice conversations.

To look around first, open the app and choose **Explore without a hub**.

## Prepare your hub

1. [Set up the hub and a model provider](getting-started.md) and check that the browser works on that computer.
2. Run Evener v0.3.7 or later. File search and `@` filename suggestions need v0.3.31 or later.
3. Give the hub an address your phone can reach over your LAN or VPN. By default the hub listens only on `127.0.0.1`, which on your phone means the phone itself. See [remote access](evener-hub-remote-operations.md).

Keep authentication on. The app accepts an `http://` address, but plain HTTP is unsafe on a network you don't trust. Don't expose the hub to the public internet to make pairing work.

## Pair the phone

1. On the computer, open **Settings → Clients** in the browser and check that the hub address shown is reachable from your phone.
2. On the iPhone, choose **Scan pairing code**, allow camera access and scan it.

The phone saves the connection and opens the **Board**, its list of sessions. If it can't reach the hub yet, it connects once it can: a code nobody has used works for 30 days.

**Keep this code and its link private.** They give full access to your hub. Unused, they stop working after 30 days. Once your phone is paired, you can [sign it out](evener-hub.md#cut-off-a-lost-browser) from **Settings → Clients** in a browser.

Pairing again with a hub the phone already has keeps the history downloaded from that hub. Removing the hub from the phone clears it. If the hub refuses the phone, because you signed it out or [replaced the hub's token](evener-hub.md#rotate-a-leaked-token-or-revoke-a-lost-device) for example, the phone clears the history when the app next connects to that hub while it's open and the hub is the one in use. If you pair again before that, the phone keeps the history.

### Use a different address

If the browser offers **Use another Hub address** or **Enter Hub address**, enter the address your phone can reach and select **Create invitation**.

1. Scan it with **Scan pairing code**. The phone shows **Check this code**.
2. Compare the full code on both screens. If they match, approve it in the browser. **If they differ, don't approve**: cancel on the phone and make a new invitation.

Invitations expire after ten minutes.

### Type the address instead

Choose **Enter address** and give the hub's address and token. The token is in `auth-token` in the hub's state directory, `~/.local/state/evener/auth-token` by default. Transfer it privately. Without a scheme, the app tries HTTPS and then **falls back to HTTP**.

To pair another device from your phone, use **Settings → Current hub → Pair another client**. Its **Direct sign-in link** gives full access without approval, and stops working after 30 days if nobody uses it. Its code and its **Share sign-in link** are separate sign-ins, but everything that uses the same one shares it. For another device, leave the screen and open it again.

## Work from the phone

On the **Board**, start with **Needs you**. Answer a question, send a
reply, review an approval, or check a warning, restart, or failure.
If a failed turn offers **Retry**, check what it already did before
you try again.

A session under **Waiting** has finished its turn. A delegate, job, or
watch can wake it. You can leave it alone. **Idle** lists sessions
at rest and can include sessions whose host is offline.

Tap **Needs you**, **Working**, **Waiting**, or **Idle** to see just
those sessions. Tap **All** to bring back every group, including pins
and projects. A `+` after a count means it can grow as more sessions load.

### Read the activity meter

The small marks on a working row show the last seven minutes of
activity, newest on the right. A taller mark means more events.
One tool result can count several times if it arrives in pieces.
A shell command can print while it runs without moving the meter.
Dots mean the meter counted no events in those minutes. When the
Board next refreshes the row without a recent sample, it hides
the marks. If the phone disconnects, the last trace can stay visible.

**Quiet** can appear after three minutes without a conversation
update. At ten minutes, **May be stuck** moves the session near
the top of **Working**. Check the last message and any running
jobs before you intervene. The Board withholds these warnings
while a subagent runs.

### Work in a session

- Open a session and type to continue it. Tap the compose button on the Board to start one, and check the host and project first.
- Tap **+** to attach photos or files. Type `@` for workspace files or `/` for skills and commands.
- Tap a tool step to see its output. The sections menu (**Session details**) has files, agents, jobs, tasks and notes.
- Choose **Evener** in the iOS share sheet to add text, links, photos or files to a draft.
- **Settings → Current hub → Manage hub** covers providers, plugins, MCP servers, launch defaults and hub updates.

[Daily work](daily-work.md) covers follow-ups, steering and stopping.

Closing the app doesn't stop the agent. When you come back, let it reconnect before you send anything again: a missed reply doesn't mean your message failed.

## Read a job on iPhone

Open **Jobs** from the conversation's sections menu. Failures come
first, then running jobs, then other finished jobs. Search by
description, command, or job ID. If an agent ran the command in
its own conversation, open that conversation's **Jobs**.

Tap a row to read its log. Scroll up for earlier output. Use
**Jump to the end** to follow new output again. **Copy output**
copies only the text the phone has loaded. Check for gaps before
you share it, and remove any secrets.

## Save or share a file from a session

Tap a linked filename in the agent's reply, or open an edit or write
and tap **Open working file** when available. The reader opens the file
on the session's host. It may have changed since the agent wrote it.
For Markdown, switch between **Markdown source** and **Rendered Markdown**
to inspect the same preview.

Pull to refresh a preview. If a read fails, check whether the session
still has access to that file and tap **Try again**. After a worktree
switch, go back and open the link again to read a relative path from
the new checkout.

- To keep a copy, tap **Save file**, choose a folder, and confirm.
- To send a copy, tap **Share file** and choose an app or recipient in the
  iOS share sheet. For a binary file, **Open in another app** opens the same sheet.

Both actions fetch the whole file, even if the preview shows only the first
512 KiB. A working file can change after you preview it. To share the exact
copy you checked, save it first, inspect the saved copy, and share it from
Files. Dismiss the picker or share sheet to cancel before sending. If you
already chose a destination, check there before you retry.

If a download fails, check your connection. If the alert asks for an update,
update Evener on the machine it names, then retry. For a remote session you
may need to check both the paired hub and the session's host. If the contents
no longer match a staged attachment, obtain the original or attach the new
version again.

## Notifications

Turn them on under **Settings → Notifications**. There's no push server, so **background alerts can be late**: iOS decides when the app wakes to check. With Background App Refresh off or Low Power Mode on, alerts arrive only while Evener is open.

## Offline reading

When the hub is unreachable, open a saved conversation from its usual
row on the **Board** to read it or keep drafting. If you don't see it,
tap **All** and look under **Recent**. While the app reconnects, that
section lists saved conversations that don't appear elsewhere on the Board.

The app caches up to 100 MB of transcripts across all your hubs.
**Settings → Storage → Clear downloaded history** removes those copies
and keeps your drafts and queued messages.

## Update the app

Update through whatever supplied the app, or rebuild from source. Updating the hub doesn't update the phone. Keep browser access to the hub in case you need to pair again.

**Coming from the old app (0.3.36 or earlier):** before installing the new one, send or copy any unsent drafts, check pending sends on the hub and finish placing items in the share inbox. The new app starts empty, so pair your hubs again. Sessions on the hub are unaffected.

## If the phone won't connect

1. Open the hub in a browser on the computer. If that fails too, check `evener hub` itself.
2. Check the phone's Wi-Fi or VPN. The saved address should match **Settings → Clients**, without any session path, and can't be `127.0.0.1`.
3. If an invitation expired or another device was approved, make a new one.
4. If the app reports an incompatible version, update the app and the hub. In a report, include `evener --version` and the app's build number, and remove tokens and pairing links.

[Troubleshooting](troubleshooting.md) covers hub problems.
