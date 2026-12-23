# Daily work

This page follows one working day in Evener: asking for a change, steering it, answering the agent, checking the result, and picking it up again later. It assumes you have [connected a provider](getting-started.md#connect-a-provider-in-new-session) and opened your hub, normally `http://127.0.0.1:9180`.

## Start with a task you can check

Run `git status --short` in the project first, and commit anything you can't afford to lose. Evener works alongside your uncommitted edits, but a mixed diff is hard to review.

Open **New session** at `/new`, choose the working directory and model, and check the launch settings. The directory is on the host you selected, which may be a different computer from the one running your browser. A new session works in that directory as it is; it does not create a separate checkout.

A good request names four things:

- **Outcome:** what should change for the user.
- **Scope:** which files or components the agent may touch.
- **Constraints:** behavior to keep and actions to avoid.
- **Check:** the command or observation that proves success.

For example:

```text
Find why the invoice preview omits zero-value items. Reproduce the problem
with the existing preview tests, then repair the cause. Limit changes to
the preview component and its tests. Preserve item order. Do not commit or
deploy. Report the test command, its result, and anything not checked.
```

In an unfamiliar codebase, ask a question or request a plan before you authorize edits. A constraint in your prompt guides the agent; [sandbox controls](sandboxing.md) are what enforce one.

<a id="send-steer-or-stop"></a>

## Send, steer, queue, or stop

| You want to | Do this | What happens |
| --- | --- | --- |
| Give an idle session work | **Send** | A turn starts now |
| Add the next request while it's busy | **Send** | The message is queued and runs after the current turn |
| Correct the work under way | **Steer** | The running agent gets your message when its current step finishes |
| Interrupt | **Stop** | The current turn stops |

**Stop does not undo anything.** File edits, commands that already ran, and external side effects stay. Shell jobs can keep running too; check **Jobs**.

Queueing has no separate button: **Send** queues while the agent is busy. While a turn runs and the composer is empty, **Stop** takes **Send**'s place; type something and **Send** returns. **Stop** is also in the **Session actions** menu.

A good steering message is specific:

```text
Keep the existing public API. The compatibility requirement applies to
all callers, not only the failing test. Stop the API rename and repair
the parser internally instead.
```

If the agent is about to do something unsafe, use **Stop** and then inspect what happened.

### Change or remove a queued message

A waiting message shows at the end of the conversation with its state, such as **Queued for the next turn** or **Sending**. Depending on the session, you can use:

- **Edit message** to take it back and revise it.
- **Remove from queue** to withdraw it. If removal reports an error, assume the message is still queued.
- **Steer now** to send it into the current work.

**Steer** sends queued messages too: while messages are queued, it delivers them along with anything in the composer.

After a **Stop**, queued messages stay where they are. Send a new message and it runs first, followed by the queued ones, or use **Steer now** to release one.

### Delivery uncertain

After a connection loss, check the pending rows before you type anything again. **Delivery uncertain** means Evener can't tell whether the message arrived. If the row offers **Retry**, use it. Typing the message again can run it twice. **Remove from queue** clears the row so later messages can move, but an attempt already on its way may still arrive.

### Retry a failed turn

The newest failed turn offers **Retry**, or **Reconnect & retry** after a connection failure. It sends a new message asking the agent to continue. Your earlier prompt, completed work and current draft stay in place.

### Attach files and use commands

Use **Attach files** to add files, images or a photo, type `@` to mention a file, or `/` for commands and skills. Sessions on an [external harness](external-harnesses.md) accept text only.

## See which session needs you

The sidebar groups live sessions into **Needs you**, **Working**, **Waiting** and **Idle**. **Needs you** holds failed sessions, pending questions and approvals, replies the agent is waiting for, and sessions with a warning or that need a restart. A working session that goes silent reads **Quiet**, then **May be stuck**. Within each group, sort by **Newest created** or **Recent activity**.

To jump to the next session that needs you, press `Cmd+J` (macOS) or `Ctrl+J` (Linux), or use the floating **Next needs you** button above the composer. Browser Back returns you to where you were.

## Answer a question, or approve an action

When the agent asks a question, **Answer the agent’s questions.** replaces the composer. A batch holds up to four questions. Choose an option (or several, where allowed) or write your own answer, move through with **Next question**, then choose **Send answers**. If there is only one question and you send without answering, it goes as skipped. A partial answer survives scrolling away. If the connection drops, check whether your answer arrived before sending it again.

An approval covers one specific action. When a sandboxed session's `read_file`, `write_file` or `edit_file` call is refused for reaching outside the sandbox, you may get a card with **Allow** and **Deny**, and the call waits for you. Shell and kernel denials, patches and browse calls stay refused. See [sandboxing](sandboxing.md#denials) for which denials qualify. [External harnesses](external-harnesses.md) show their own permission cards.

A one-shot CLI run has nobody to ask, so the agent isn't offered the question tool. `--ask-responder` supplies a command that answers for you; see the [CLI reference](cli.md#one-shot-options).

## Follow delegated and background work

An agent can hand part of a task to a **delegate**, run a command as a **shell job**, and set a **watch** that wakes it on a later event. You supervise these from the session.

Open **Overview** with the **Show Overview** button at the right edge (on a phone, the header's **Overview** icon). Its tabs are **About** (goal, progress, usage, workspace and settings), **Links**, **Agents**, **Jobs**, **Watches** and **Tasks**.

- Open a delegate's conversation or a job's output when a summary leaves a gap.
- A task list is the agent's plan. It doesn't show that any of it succeeded.
- A finished delegate may not have had its changes merged. A command that exits zero may not have tested what you meant.
- To stop a whole effort, say whether that includes delegates and detached processes.

A shell job can keep running after the agent answers, and after **Stop**. Shutting the session down stops its shell processes. A process deliberately started as **detached** survives that, so agree on how to find and stop it before you ask for one. See [job control](internals/job-control.md#restart-behavior) for the exact rules.

To read a file the agent mentions, click its link in a reply, a tool row or **Overview → Links**. It opens beside the conversation, with **Rendered**, **Raw** and **Download**.

Tool calls are your evidence. Expand the important checks and read their exit status and output.

## Review before accepting

In the directory where the work happened, inspect the result:

```bash
git status --short
git diff --stat
git diff
```

If the work happened in a [worktree](worktrees.md), review that worktree or its commit. Your original checkout won't show it. Ask where the deliverable is if the final report doesn't say.

Run the project's checks yourself. Confirm the tests still assert the intended behavior, and look for unrelated edits, generated files, credentials and out-of-scope changes. Ask for missing evidence directly:

```text
Which test failed before the repair and passed after it? Give the exact
command and output summary. Separate checks you ran from checks you only
recommend. List any changes outside the requested files.
```

Commit after review. If you want the agent to deploy, publish or merge, say so explicitly.

## Resume or fork

<a id="return-after-a-break"></a>

### Come back later

Reopen the session from the sidebar or search. Closing the tab doesn't stop work, which runs on the host. A stopped session resumes when you send it a message. Read the last result, then say what changed outside the conversation:

```text
Continue from the last result. I changed the fixture in the meantime.
Reread it and run the focused test before making another edit.
```

A saved conversation doesn't mean its processes are still running, so check **Jobs** and the host connection. After a disconnection, let pending messages settle before resending. **Force shutdown…** interrupts work; keep it for a session that won't respond. See [troubleshooting](troubleshooting.md) if a session won't resume.

<a id="fork-to-try-another-direction"></a>

### Try another direction

Use **Fork from here** on one of your messages to branch the conversation at that point. The original stays. For a tangent, open the command palette (`Cmd+K` or `Ctrl+K`) and run **Aside: fork to side thread**.

A fork copies the conversation, not your files. Earlier edits are still on disk, so ask the agent to inspect the current state. Use a branch or [worktree](worktrees.md) when you need two versions of the code.

<a id="try-a-cli-continuation"></a>

## Continue a session from the CLI

The CLI runs one request at a time and has no Send, Steer or Stop controls. You continue a saved session with `--resume`.

To try it, use a fresh directory so nothing is overwritten, and replace `provider/model` with a model you have configured:

```sh
(
  set -e
  mkdir daily-workspace
  cd daily-workspace
  git init
  evener --model provider/model 'Write initial.json with nonce b8e54d60 and a receipts array containing that nonce once.'
  evener --list-sessions
)
```

Wait for the first command to finish. Identify the session you just ran in the listing, using its creation time, then substitute its ID for `SESSION_ID`. Do not guess if another run started at the same time:

```sh
(
  set -e
  cd daily-workspace
  evener --resume SESSION_ID 'Continue by writing continued.json with nonce c9f65e71 and a receipts array containing that nonce once.'
  python3 -c 'import json; print(json.dumps({p:json.load(open(p)) for p in ["initial.json","continued.json"]},sort_keys=True))'
)
```

Check that each file has its requested nonce and exactly one matching receipt. This is sequential continuation of the same saved conversation, not a queued request to a running CLI process. Run this block from the same parent directory as the first; it enters `daily-workspace` without changing your shell's directory. Resuming a conversation does not undo file changes made since its last turn.

### Practice the browser controls

In a fresh workspace, start a session with `Read the workspace and wait for my next instruction. Reference: d4a10f26`. While a turn is active:

1. Type `Record one receipt in steered.json for nonce e5b21a37` and choose **Steer**. This changes the current turn.
2. Type `Next, record one receipt in queued.json for nonce f6c32b48` and choose **Send**. Confirm that one message is queued.
3. Let the first turn finish. The queued request starts a later turn. `steered.json` and `queued.json` should each hold their own nonce and one receipt.
4. Choose **Stop** while work is active. Wait for the turn to stop, then send `Continue here. Record one receipt in continued.json for nonce a7d43c59`.
5. Check `continued.json` and the earlier files. The completed receipts are still there, and the queued receipt appears once.

A fast model may finish before you press a control. If so, try again with a task that takes longer. When you're done, stop any remaining work, check **Jobs**, and remove the disposable workspace.

## Keep what matters for next time

Tell Evener the preferences and project decisions that should affect later work, and correct them when they change; see [memory](memory.md). For reusable procedures, use [extensions](extensions.md). For unattended runs, use [automation](automation.md). To let one session start and steer others, see [Manager sessions](automation.md#manager-sessions).

## Set your viewing preferences

**Settings → Preferences** changes how the hub looks and behaves. These settings
apply immediately and do not change what the agent may do.

| Screen | What it controls | Where it is saved |
| --- | --- | --- |
| **Appearance** | Light, dark, or system theme; phone density; font size; transcript width; **Session list style** (`Automatic`, `Three lines`, `Compact rows`); **Project session order**. | That browser |
| **Conversation display** | Transcript detail presets (**Chat**, **Intent**, **Tools**, **Activity**, **Full**, **Custom**) chosen separately for desktop and mobile: reasoning, tool calls, tool intent, informational rows, round timings, token counts, estimated cost, system prompt and prompt-loaded events, hook exits, **Expand visible details by default**, and **Thinking open by default**; plus **Open at unread replies**. | Detail presets save to the hub as the default for every client (a browser can keep its own local view); **Open at unread replies** saves per browser |
| **Input & shortcuts** | Whether Enter sends or inserts a newline, and the keyboard shortcut for each command. | Enter behavior is per browser; shortcuts save to the hub and sync to every browser paired with it |
| **Notifications** | Title-bar count, browser-tab indicator, desktop notifications, and sound. Title-bar count is on by default; the other three are opt-in. **Loud for** chooses whether only questions, reply requests, approvals, and errors are loud or everything needing you is. | That browser |

Desktop notifications also need the browser's permission. A browser that blocks
them keeps the preference but cannot deliver, and the screen says so.

Because **Conversation display** edits a shared hub default, a change there
affects other browsers that have not chosen a local view. If the hub cannot
accept a change, the screen reports it inline and keeps the previous value.
Shortcut changes work the same way: a second browser shows them after it syncs.

<a id="captured-walkthrough"></a>

<details>
<summary>Screenshots of these controls in use</summary>

These screenshots come from runs against a scripted test provider.

### CLI transcript checkpoints

**Entry.** `git status --short` lists an untracked `NOTES.md`.

![Daily CLI entry checkpoint](assets/tutorials/daily/cli/entry.png)

[Read the entry command transcript](assets/tutorials/daily/cli/entry.txt).

**Action.** The command reports writing `initial.json`, and `--list-sessions` lists the saved session.

![Daily CLI action checkpoint](assets/tutorials/daily/cli/action.png)

[Read the action command transcript](assets/tutorials/daily/cli/action.txt).

**Verified.** The `--resume` command uses the saved session ID; the final command prints both receipt files.

![Daily CLI verified checkpoint](assets/tutorials/daily/cli/verified.png)

[Read the verified command transcript](assets/tutorials/daily/cli/verified.txt).

### Web checkpoints

**Entry.** The session shows the request to read the workspace and wait, with Stop and Steer controls available.

![Daily web entry checkpoint](assets/tutorials/daily/web/entry.png)

**Action.** The conversation shows the steering request, its response, and the queued request with a tool row.

![Daily web action checkpoint](assets/tutorials/daily/web/action.png)

**Verified.** An interrupted marker precedes the continuation request and the report that `continued.json` was written.

![Daily web verified checkpoint](assets/tutorials/daily/web/verified.png)

</details>
