# Daily work

Ask for a change, steer it, answer the agent, check the result and come back to it later. This assumes you've [connected a model](getting-started.md#connect-a-provider-in-new-session) and opened your hub.

## Start with a task you can check

Run `git status --short` in the project and commit anything you can't afford to lose. Then open **New session** and choose the directory, model and access. The directory is on the selected host, which may not be the computer you're typing on. The session works in that directory as it is, without making a separate checkout.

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

| You want to | Do this | What happens |
| --- | --- | --- |
| Give an idle session work | **Send** | A turn starts |
| Add a request while it's busy | **Send** | It's queued for after this turn |
| Correct the work under way | **Steer** | The agent gets it when its current step finishes |
| Interrupt | **Stop** | The current turn stops |

**Stop does not undo anything.** File edits, finished commands and outside effects stay, and background jobs can keep running.

While a turn runs and the message box is empty, **Stop** takes **Send**'s place. Type something and **Send** returns.

A waiting message shows at the end of the conversation. You can **Edit message**, **Remove from queue** or **Steer now**. Pressing **Steer** also delivers anything queued. After a **Stop**, queued messages stay put: a new message runs first, then the queued ones.

If a message says **Delivery uncertain** after a connection loss, Evener can't tell whether it arrived. Use **Retry** if it's offered. Typing it again can run it twice. **Remove from queue** clears the row, but a copy already on its way may still arrive.

A failed turn offers **Retry** (or **Reconnect & retry**), which asks the agent to continue.

In the message box you can attach files and images, type `@` to mention a file, or `/` for commands and skills. [External harness](external-harnesses.md) sessions take text only.

## Find the session that needs you

The sidebar groups sessions into **Needs you**, **Working**, **Waiting** and **Idle**. A working session that goes silent reads **Quiet**, then **May be stuck**. Press `Cmd+J` (macOS) or `Ctrl+J` (Linux) to jump to the next one that needs you.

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

## Answer questions and approvals

When the agent asks a question, a form replaces the message box. Choose an option or write your own answer, then **Send answers**.

An approval covers one action. When a sandboxed session's file read or edit reaches outside the sandbox, you may get **Allow** and **Deny**, and the call waits for you. Refused shell commands stay refused. See [sandbox denials](sandboxing.md#denials).

## Follow delegated and background work

An agent can start [delegates, background jobs and watches](concepts.md#delegates-jobs-and-watches). Open **Overview** from the right edge (on a phone, the header icon) to see them, along with the session's goal, usage, settings and task list.

Open a delegate's conversation or a job's output when a summary leaves a gap. A task list is the agent's plan, and a ticked item proves nothing. To stop a whole effort, say whether that includes delegates and detached processes. A detached process survives even a shutdown, so agree how to stop it before you ask for one.

Expand important tool calls and check their exit status and output.

## Inspect and download a file

Expand a successful `write_file` call to see what the agent submitted at
that point. **Copy source** copies the recorded text even if the preview
cuts it short. An empty file has its own label. If the call has no recorded
source, you see only the result.

Click a file link in the conversation. On a tool row, you can also click
the **Open** icon when it appears beside the file. A screen reader announces
**Open beside** and the path. The pane reads the current file on the
session's host. Later edits can make it differ from the transcript. For
Markdown, **Raw** and **Rendered** show two views of the same preview.

Choose **Download** to fetch the whole file, including anything beyond the
512 KiB text preview. Changing views has no effect on the download. If a
remote download fails, check the connection to the session's host and its
Evener version. On an iPhone, use [Save or share](native-app.md#save-or-share-a-file-from-a-session).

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

### Recover a long log

If a background job produces a long test log, ask the agent to search the saved output
before running the test again. Give it the full `job_…` ID from the
background shell result or completion notice.

> Find the first retained line that contains FAIL. Show two lines on
> each side. Tell me if the beginning of the log is missing. Leave the
> job alone.

Evener keeps up to 8 MiB per shell job. A short preview can hide lines
that are still available. Once Evener drops older bytes, it cannot
recover them from the job. Treat job IDs and logs as private. An agent
that knows the ID can read retained output across projects that share
the same local state home.

<a id="fork-to-try-another-direction"></a>

## Try another direction

**Fork from here** on one of your messages branches the conversation at that point. For a tangent, open the command palette (`Cmd+K` or `Ctrl+K`) and run **Aside: fork to side thread**. A fork doesn't copy or restore your files, so earlier edits are still on disk. Use a [worktree](worktrees.md) when you need two versions of the code.

<a id="try-a-cli-continuation"></a>

## Continue a session from the command line

The command line answers one request and exits. The session is saved, so you can pick it up again from the same project:

```sh
evener --model provider/model 'Which tests cover the CSV export?'
evener --list-sessions
evener --resume SESSION_ID 'What do those tests miss?'
```

Replace `provider/model` with a model you've connected, and `SESSION_ID` with the ID from the list.

## Next

- **Preferences:** **Settings → Preferences** changes appearance, conversation detail, shortcuts and notifications without changing what the agent may do. Conversation detail presets and shortcuts are shared with your other browsers through the hub.
- [Memory](memory.md) keeps decisions for later, and [extensions](extensions.md) hold reusable procedures.
- [Automation](automation.md) covers unattended runs and [Manager sessions](automation.md#manager-sessions), which start and steer other sessions.
