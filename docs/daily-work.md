# Daily work

Ask for a change, steer it, answer the agent, check the result and come back to it later. This assumes you've [connected a model](getting-started.md#connect-a-provider-in-new-session) and opened your hub.

## Start with a task you can check

Run `git status --short` in the project and commit anything you can't afford to lose. Then open **New session**, choose the directory, model and access, and select **Start** (or press Cmd+Enter on macOS or Ctrl+Enter). The directory is on the selected host, which may not be the computer you're typing on. The session works in that directory as it is, without making a separate checkout.

A good request names the outcome, what the agent may touch, what it must not do, and how you'll check it:

```text
Find why the invoice preview omits zero-value items. Reproduce the problem
with the existing preview tests, then repair the cause. Limit changes to
the preview component and its tests. Preserve item order. Do not commit or
deploy. Report the test command, its result, and anything not checked.
```

In unfamiliar code, ask for a plan before you authorize edits. Your wording guides the agent; a [sandbox](sandboxing.md) is what enforces a limit.

<a id="send-steer-or-stop"></a>

## Send, steer, queue, or stop

In a web session with Evener's own agent, use **Send** for a new task or
follow-up and **Steer** for a correction the agent needs now. Cmd+Enter on
macOS or Ctrl+Enter submits by default; **Enter sends** under
**Settings → Input & shortcuts** changes the composer to Enter. **Start**
in **New session** uses the same Cmd+Enter or Ctrl+Enter chord.

| You want to | Do this | What happens |
| --- | --- | --- |
| Start work in an idle session | **Send** | A turn starts |
| Add a task while the agent works | **Send** | The message waits for the next turn |
| Change course | **Steer** | The agent gets the queued messages in order, then your draft, together |
| Bring one queued message forward | **Steer now** on its row | Only that row becomes a correction |
| Interrupt the current turn | **Stop** | Work already done stays done |

Suppose you queued “Write the tests” and now want to say “Use the
existing fixtures.” **Steer** sends both instructions together.
To send just “Write the tests” now, use **Steer now** on that row.
A correction usually reaches the agent when the current step ends.
If the turn ends first, the correction can start another turn. Check
other waiting messages before pressing **Steer**. A request to start
a turn that hasn't run yet can join the queued messages too.

Look for waiting messages at the end of the conversation. **Edit
message** brings queued text back after your draft once Evener takes
it out of the queue. Send it when you're ready. If the session has
already accepted a queued file or image, Edit can't bring the attachment
back. To replace the message, keep the original file, use **Remove from
queue**, check that removal succeeded, and attach the file again.

**Delivery uncertain** means the browser lost track of the result.
Check the conversation before retrying. Use **Retry** if offered.
A changed message or a fresh copy can run alongside the original.
Removing the local copy can't recall a message already on its way.

While a turn runs, **Stop** replaces **Send** in an empty composer.
To keep a draft, choose **Stop** from **Session actions**. Stop
leaves file edits, finished commands, and outside effects in place.
Background jobs can keep running.

Stop holds the session's queue and pending corrections. Remove
unwanted tasks before restarting. A new **Send** starts work ahead
of the queue. Even **Steer now** on a single row releases the hold
on the other messages, which can then run without another press.

A failed turn offers **Retry** (or **Reconnect & retry**), which asks the agent to continue.

In the message box you can attach files and images, type `@` to mention a file, or `/` for commands and skills. [External harness](external-harnesses.md) sessions take text only.

## Find the session that needs you

In the web app, use **Needs you** above the message box to switch to
the next session that needs attention. To choose one, hold the
button for half a second or press the ellipsis beside it. Select a
session from the list. Use **Load more** to see more of the queue.
If a row says **Refreshing**, wait for it to become available. If it
says **Couldn't refresh**, try **Load more** again when available.

Use your browser's **Back** button in the same tab to return to your
draft and reading position while the original pane remains open. On a
phone, the app's own Back button can close a cascade first. Keep the
tab open if you need a staged attachment. Reloading can lose the file
even if the draft text returns.

The sidebar groups sessions into **Needs you**, **Working**, **Waiting** and **Idle**. Press `Cmd+J` (macOS) or `Ctrl+J` (Linux) to jump to the next one that needs you.

On a working row, **Quiet** means at least three minutes without a
conversation update. At ten minutes the row can say **May be stuck**.
Evener withholds both hints while a subagent runs. A long model
request can go silent. Open the conversation and check the latest
tool call and any jobs before stopping work.

### Find a conversation by what someone said

The web palette searches across the connected hub's own sessions.
For a session on an attached host, open it from the sidebar and use
**Find in session**.

Press `Cmd+K` on macOS or `Ctrl+K` on Linux. In the palette, type
a session name, ID, part of the opening prompt, or words from a reply.
For a directory, type a fragment such as `work/repo`. Avoid a leading
`/`. It starts a command, and pressing Enter on an unknown command
can send the text to the focused session.

| To find a message containing | Type |
| --- | --- |
| Both word beginnings, in either order, as in “the party kept searching” | `search party` |
| Two consecutive words, as in “search, party” | `"search party"` |
| That phrase and another word beginning with “met” | `"search party" met` |

A message match for `search` includes “searching” and skips “research”.
The palette shows the newest matching excerpt under the session title.
Check **Live** and **Past** as well as **Found in messages**.

In the palette, **In session** scans the open conversation as you type.
It ignores double quotes but keeps punctuation in the text. Choose
**Search older messages in this session** to look further back.

To search within a result, open the session and use **Find in session**.
Press Enter in the search field or click the up arrow to step through
older matches and search earlier history. Press Shift+Enter to move
forward. If punctuation breaks a phrase, try one distinctive word.

The hub can return up to 20 past session matches and 20 sessions with
matching messages. Use double quotes to narrow **Found in messages** to
consecutive whole words. **Live** and **Past** can still match the words
in either order in saved session details. For example, `"search party"`
can find a session named “Party planning and search notes.”

A new message can take time to appear, especially after a restart. If
you know the session, open it directly.

### Read earlier replies in the browser

Scroll up to read older messages. The conversation can keep
receiving replies while you read. If a pane opens beside it,
look for the same entry. The words can wrap onto different lines.

The floating arrow in the conversation jumps to a question, approval,
failed turn or the latest reply. A count can show new items. When it
points to a failure, read the error before retrying. Follow the arrow
again for the latest reply. The separate **Needs you** control switches
to another session.

When you switch sessions or close a pane in Evener, the browser
can remember the last finished turn, even if you were reading
earlier messages. **New since your last visit** marks what comes
after that turn. Closing or reloading the browser tab can leave
the marker out of date or missing.

A fresh tab usually opens at the end. Turn on **Open at unread
replies** to start at the marker if the turn there has finished.
A pending question or sandbox approval can still take you to
the end. Returning to a pane you left open can restore your
place higher up.

## Answer questions and approvals

In the browser, look for a question form at the end of the conversation.
Review any preselected answers. You can pick one option or, when you
see checkboxes, several.

- To qualify your choice, type in **note (optional)** before you
  choose. Picking an option can take you to the next question.
  You can return to a numbered tab to edit its note.
- To write your own answer, select **Something else…** first. Clear
  any unwanted note before switching. The form can send that note
  along with your answer even when you can no longer see it.
- For several questions, use the numbered tabs or **Next question**.
  Check each answer, then select **Send answers** on the last tab.
  For a single question, sending with no choice and only a note
  marks the question as skipped.

If you see **Waiting for you** with the message box open, read the
request and reply there. For example, the agent may need you to sign
in and confirm that it worked. Keep passwords and sign-in codes out
of the conversation.

While the agent waits for a free-form reply alone, a job can finish
and wake it. Read the latest messages before acting. The agent may
have finished the task or asked a different question.

An approval covers one action. When a sandboxed session's file read or edit reaches outside the sandbox, you may get **Allow** and **Deny**, and the call waits for you. Refused shell commands stay refused. See [sandbox denials](sandboxing.md#denials).

## Follow delegated and background work

An agent can start [delegates, background jobs and watches](concepts.md#delegates-jobs-and-watches).
In the browser, open **Overview** from the right edge or the phone
header. Type `/status` to go straight to **About** for the session's
notes, goal, context window and launch settings.

In **About**, leaving **Notes** schedules a save after ten seconds.
Saving a note can wake the agent. To change a goal, use its explicit
save action.

**Context window** shows tokens used against the model's
context window, or the configured auto-compact threshold when set, with
percentage and remaining headroom. A `~` marks an estimated window.
When the meter shows a compaction threshold instead, “window unknown”
means Evener knows when it will compact but not the model's capacity.
Ended sessions omit the meter.

- **Agents** keeps the original session’s tree in view when you open a
  child. You can switch directly to a sibling. Use the arrow to expand
  a branch. Select a row to open the conversation. Expand the
  inactive group for earlier results.
- **Jobs** and **Watches** belong to the selected session. To check
  a child's background jobs, open that child first and check the
  name above the tabs.
- **Tasks** counts completed and cancelled tasks together. Expand
  the history to tell them apart. A line through the title marks a
  cancellation. A session started with `--share-task-store` can
  share this list with its children.

A quiet build may still be running. Evener can remind the agent after
55 minutes without output and once more after another 55 minutes.
Fresh output resets that count. Silence alone never stops the job.
An active goal waiting on a job can prompt a check even if the
command keeps printing.

Open a delegate's conversation or a job's output when a summary leaves a gap. A task list is the agent's plan, and a ticked item proves nothing. To stop a whole effort, say whether that includes delegates and detached processes. A detached process can outlive the session. Agree how to stop it before you ask for one.

Expand important tool calls and check their exit status and output.

### Read a job log

In the browser, select **Jobs** in **Overview**. This list covers
the session you're reading. If a delegate ran the command, open that
delegate first. Expand the completed jobs count to find finished
work, including failures.

Select the job to open its log. Scroll up to read earlier output.
**Jump to latest** returns to the end. **Refresh** asks for the
latest bytes, and **Copy job ID** gives you the full identifier.

For a preview in the conversation, open the action count in
**Chat**. Expand the shell action if the command is hidden,
then expand the command summary. The arrow leaving a square
(**Open job log**) opens the log even if the job has yet to
produce output.

If you use **Chat**, switch to **Intent** or a more detailed
preset to see completion notices. If several quiet turns share a
row, expand the **quiet yields** count first. Expand the notice
for the reason and any recorded exit code. **Job cancelled** can
show `-1` after an intentional stop.
For **Job stopped**, check whether the command reached a runtime
limit or the session lost its runtime.

A long foreground command can move into **Jobs**. A short command
can leave a long log without appearing there. Look for an excerpt
and a `job:` reference in the tool call. Ask the agent to read
the rest with `read_transcript`. Detached processes have no job log.
See [Read a job on iPhone](native-app.md#read-a-job-on-iphone).

## Inspect and download a file

Expand a successful `write_file` call to see what the agent submitted at
that point. **Copy source** copies the recorded text even if the preview
cuts it short. An empty file has its own label. If the call has no recorded
source, you see only the result.

Click a filename in the agent's reply, such as `docs/skills.md`.
A line number after the name helps you find the passage yourself.
On a tool row, you can also click the **Open** icon when it appears
beside the file. A screen reader announces **Open beside** and the path.
In a phone browser, use **Back** to return to the conversation.

The file pane reads the current file on the session's host. If the
agent switched worktrees, a relative path in an old reply can now
open a different copy. Check the working directory in the desktop
session footer. For local sessions, the footer also shows the Git
branch when Evener can find it. To see a committed version, ask the
agent for the commit ID and run `git show <commit>:<path>` in the
repository. Use the path from the repository root.

After the agent saves changes or creates a missing file, choose
**Reload** on desktop. In a phone browser, go back and reopen the
link. For Markdown, **Raw** and **Rendered** show two views of the
same preview.

Choose **Download** to fetch the whole file, including anything beyond the
512 KiB text preview. Changing views has no effect on the download. If a
remote download fails, check the connection to the session's host and its
Evener version. On an iPhone, use [Save or share](native-app.md#save-or-share-a-file-from-a-session).

## Choose browser alerts

Open **Settings → Preferences → Notifications** in the browser
where you use Evener. Only **Title bar count** starts on. The number
in the tab title counts sessions that need you, including failures.
Opening a session leaves the count alone.

- Turn on **Browser tab indicator** for a dot on the tab icon.
  Red means a session failed. Otherwise amber means a session needs
  you, and blue means work is running.
- Turn on **Desktop notifications** and allow notifications for
  this site. If your browser blocked them, allow them in the site's
  browser settings and return to the tab. A saved choice resumes unless
  you chose **Keep off**. A desktop
  alert can show the session title. If clicking it fails to open
  the conversation, look for the title in the sidebar or session search.
  Pending requests also appear under **Sessions → Needs you**.
- Turn on **Sound** for a short tone. With either sound or desktop
  alerts on, use **Alert for** to choose what interrupts you.
  The default covers questions, reply requests, approvals, and errors.
  **Everything needing me** also covers warnings and required restarts.

Leave a hub tab open. Evener suppresses sound and desktop alerts
when the tab handling alerts has focus. To test alerts, close
other tabs for this hub and reload the remaining one. Watch one
session change state first. Then switch to another site and wait
for a new request. The first change after startup or reconnection
can pass silently. Changing settings won't replay missed alerts.

## Review before accepting

Where the work happened, inspect the result:

```bash
git status --short
git diff --stat
git diff
```

If it happened in a [worktree](worktrees.md), your original checkout won't show it. Ask where the result is if the report doesn't say.

Run the checks yourself. Confirm the tests still assert what you meant, and look for unrelated edits, generated files and credentials. Ask for missing evidence:

```text
Which test failed before the repair and passed after it? Separate checks you
ran from checks you only recommend. List changes outside the requested files.
```

If a tool shows only part of a result, ask the agent to recover the
missing lines before it repeats the action. A `Full output: artifact:…`
reference lets it read what the tool returned while the original
session is still running. Ask for a short, redacted extract if you
need to keep the evidence. A session can shut down or retire while
idle. Reopening the conversation won't restore that temporary copy.

Commit after review. If you want the agent to deploy, publish or merge, say so.

<a id="return-after-a-break"></a>

## Come back later

Reopen the session from the sidebar or search. Closing the tab doesn't stop work, and a stopped session resumes when you send it a message. Say what changed outside the conversation:

```text
Continue from the last result. I changed the fixture in the meantime.
Reread it and run the focused test before making another edit.
```

A saved conversation doesn't mean its processes still run, so check **Jobs**. **Force shutdown…** interrupts work; keep it for a session that won't respond. See [troubleshooting](troubleshooting.md) if a session won't resume.

### Check a shell command

In the browser's **Chat** view, open the action count first.
If you see only the agent's reason for running the command,
expand that action. Open the command summary to see the command
and any output.

A cross marks a tool failure. Open the output to check a command’s
exit code. A nonzero exit on its own adds no cross. For example,
`grep` returns 1 when it finds no matches.

- Use the copy icon at the top right of the command block
  (**Copy command**) for the recorded command. The browser can
  add line breaks and hide an initial `cd` to the session directory.
  The copy keeps the original spacing and directory change. Check
  the path and arguments before running it elsewhere.
- For a foreground command, **Show … earlier lines** reveals
  folded output. The copy icon at the top right of the output
  block (**Copy output**) includes folded lines within the
  retained excerpt and can include invisible terminal controls.
  It leaves out any exit line or truncation note the browser added.
  Review the copy as text before sharing it. Keep it out of a shell prompt.
- For a background command, choose the arrow leaving a square
  below the preview. Its tooltip says **Open**. A screen reader
  calls it **Open job log**.

### Recover a long log

If a background job produces a long test log, ask the agent to search the saved output
before running the test again. Give it the full `job_…` ID from the
background shell result or completion notice.

> Find the first retained line that contains FAIL. Show two lines on
> each side. Tell me if the beginning of the log is missing. Leave the
> job alone.

Evener keeps up to 8 MiB per shell job. A foreground call can
show just the last 8,000 characters of the output it received. An
earlier part may still be available through a `job:` reference.
Once Evener drops older bytes, it cannot
recover them from the job. Treat job IDs and logs as private. An agent
that knows the ID can read retained output across projects that share
the same local state home.

<a id="fork-to-try-another-direction"></a>

## Try another direction

**Fork from here** on one of your messages branches the conversation at that point.
For a tangent in a native Evener session, send `/aside` in an empty
message box without attachments or chips.
A fork leaves earlier edits on disk. Use a [worktree](worktrees.md) when you need two versions of the code.

## Use browser commands

Open the command palette with `Cmd+K` or `Ctrl+K` by default. Type
`settings` and choose **Open settings**, or type `/` to browse app
commands. **Start with prompt** opens a draft in **New session**.
Save any draft text you need first. The shortcut replaces the text in
the form and puts the new prompt in the URL. Keep private text out of
it. Check the host, folder, and attachments before starting. A file
from the old draft can go with the new prompt.

In a native Evener session, start with an empty message box. Leave
out attachments and skill or command chips. With any of those present,
or in an external harness, a built-in can go through as a message.
Type `/` to see available commands. Choose a built-in command with
Tab or Enter, check the draft, then send it. For example, `/status`
opens the session's details. `/find` searches its messages. To discuss
a command, put words before it, as in “What does /compact do?”

If the palette offers **Continue in the composer**, it puts what you
typed at the front of the draft. Check the whole draft before sending.
Use Escape to leave the palette if you don't recognize the highlighted
action. In the keyboard palette, pressing Enter on an unmatched slash
command can send it to the focused session.

You can also [write your own commands](skills.md) and use commands
from [plugins](plugins.md).

<a id="try-a-cli-continuation"></a>

## Continue a session from the command line

The command line answers one request and exits. The session is saved, so you can pick it up again from the same project:

```sh
evener --model provider/model 'Which tests cover the CSV export?'
evener --list-sessions
evener --resume SESSION_ID 'What do those tests miss?'
```

Replace `provider/model` with a model you've connected, and `SESSION_ID` with the ID from the list.

## Change how you read and send messages

Open **Settings** from the sidebar. On a phone, choose a page from the
list. Search for a control such as `font` or `Enter` to find its page.

- **Appearance** changes the theme, text size, and conversation width in
  this browser. You can choose a different session list style for each layout.
- **Conversation display** changes what other browsers on this hub show
  by default. Choose **Desktop** or **Mobile** and check the preview.
  Changes save as you make them. If this browser still shows a different
  view, choose **Use shared default** for that layout. **Open at
  unread replies** applies only to this browser.
- **Input & shortcuts** controls what Enter does in the message box.
  By default, Enter starts a line and Cmd+Enter or Ctrl+Enter submits
  the message. In **New session**, plain Enter starts a new line; select
  **Start** or press Cmd+Enter or Ctrl+Enter to launch. Turn on
  **Enter sends** to submit with Enter and start a line with Shift+Enter.
  This disables the Shift+Enter shortcut for steering. You can still use
  the steer button when available.
- **Notifications** controls alerts in this browser. Turn on **Sound**
  or **Desktop notifications** to choose which events trigger them
  under **Alert for**.

To change a keyboard shortcut, open **Input & shortcuts → Customize
shortcuts**, find the action, and select its shortcut. Press the new
combination, then Enter to save or Escape to cancel. **Reset** restores
the defaults for that action. These edits sync through the hub.

To turn off the built-in `?` shortcut in this browser, turn off
**Character-key shortcuts**. If a letter still triggers an action,
check **Customize shortcuts** for a shortcut bound to that letter.


## Next

- [Memory](memory.md) keeps decisions for later, and [extensions](extensions.md) hold reusable procedures.
- [Automation](automation.md) covers unattended runs and [Manager sessions](automation.md#manager-sessions), which supervise work in one project or across your hub.
