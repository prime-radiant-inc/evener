# Daily work

A useful Evener session ends with a result you can inspect, not just a convincing answer. Give the agent a bounded task, intervene when the direction changes, and review the files and checks before accepting its work.

This guide assumes you have completed [provider setup](getting-started.md#connect-a-provider-in-new-session). The browser instructions use your hub, normally `http://127.0.0.1:9180`. The CLI runs one request at a time and resumes saved sessions explicitly. It does not offer the browser's interactive Send, Steer, and Stop controls.

A session started as a **Manager** can manage sessions reachable through its own hub, including connected hosts and other Managers. It sends text or typed input with `delegate_send` (using the unified `content` argument) and a source-qualified ref, input mode (`start`, `queue`, or `steer`), client mutation ID and target instance ID. The hub uses the same guarded send and retry path as your browser; a notification cannot answer a pending question. `session_control` takes one action and its typed `arguments`: approval, resume, fork, clear, model, vision model, reasoning effort, compact, drain queue, promote or cancel a queued message, rename, goal, human notes, remove URL, archive or unarchive, delete, pin, unpin, or mark seen or unread. `schedule` manages hub-owned [scheduled jobs](schedules.md) (`list`, `get`, `create`, `update`, `delete`, `run_now`, `runs`). New queued input still belongs to `delegate_send`, not queue editing. For Manager targets, `job_stop` uses its `hub` object (mutually exclusive with top-level `job_id`, which targets ordinary session-local jobs) with `mode` set to turn interruption, `delegate` (one `dlg_` run; children survive), `owned_delegate` (a `dlg_` subtree, including descendants), `job` (one `job_` shell job; `includeChildren` also stops its immediate shell children, not grandchildren), shutdown, or force-stop. A settled `owned_delegate` answers `already_stopped` without another stop. Ordinary human `job_stop` behavior remains unchanged. Deletion remains limited to ended or confirmed-crashed local sessions.

Start a Manager from the UI with **Start as Manager** in **New session → Advanced** (web) or **New session → Options** (iPhone), or by setting `manager: true` in AppWire `thread/start`. Anyone authorized to start a session may set it. This immutable bit lives in session metadata and survives resume, process restart, and Clear. Fresh roots and forks do not inherit it; a new Manager requires an explicit start parameter. An absent bit means false, and existing sessions stay ordinary without migration.

Web **Overview → About** (`Role: Manager`, plus Manager badges on sidebar rows and hover cards) and iPhone **Session info** / Board rows show a read-only Manager indication from `thread.evener.manager`, which the daemon owns and the hub reads. A remotely hosted Manager uses its own host's hub. Losing transport does not remove its Manager schemas: calls may report unavailable while healthy ordinary work continues. See [Manager sessions](automation.md#manager-sessions).

For an unattended worker on the local hub or any reachable remote host, have the Manager call `delegate` with `hub:{host,cwd,model,watch:{events:["question","approval","communicate"],completion:true}}` (omitting `host` defaults to the local host). It creates an independent worker, installs its watch before input, and reports creation, watch, and input separately. The Manager can inspect a worker's pending question or approval with `job_status` using `hub:{ref}`, answer via `delegate_send`, approve through `session_control`, and read accepted terminal history with `read_transcript`. For an existing remote worker, attach `job_watch` with its source-qualified ref before sending input. Question, answer, and completion routing uses the shared hub subscription path and needs no browser subscriber.

## Try a CLI continuation

Use a fresh directory so the two files below cannot overwrite existing work. Replace `provider/model` with an available model from your configured provider:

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

For contributors, the deterministic tutorial check runs this CLI path and the browser controls below against a local scripted provider. Run it from the Evener repository root after installing the [tour prerequisites](developing-evener/tutorial-tours.md#run-serially). It verifies files and persisted session identity, not a live model's ability to follow these prompts:

```sh
node docs-site/scripts/tours/refresh.mjs check --surfaces cli,web --scenario daily
```

These checks cover CLI and web only. They do not publish screenshots.

## Start with a task you can check

Before starting, run `git status --short` in the project. Commit or otherwise preserve work you cannot afford to lose. Evener may work alongside existing edits, but a mixed diff makes review harder.

Open **New session** at `/new`. Choose the working directory and model, then review the launch settings. The working directory is on the selected host, not necessarily the computer running your browser. Do not assume a new conversation creates an isolated checkout.

A good request names four things:

- **Outcome:** what should change for the user.
- **Scope:** files or components the agent may touch.
- **Constraints:** behavior to preserve and actions to avoid.
- **Check:** the command or observation that proves success.

For example, send this as an agent prompt, with paths and commands adapted to your project:

```text
Find why the invoice preview omits zero-value items. Reproduce the problem
with the existing preview tests, then repair the cause. Limit changes to
the preview component and its tests. Preserve item order. Do not commit or
deploy. Report the test command, its result, and anything not checked.
```

For an unfamiliar codebase, start with a question or request a plan before authorizing edits. A prompt constraint guides the agent; it is not a substitute for [sandbox controls](sandboxing.md).

## Follow the work without reading every line

Use the conversation to see the current result and expand tool calls when you need evidence. A tool call can contain a command, a file edit, or a read; the label alone does not tell you whether a test passed. Read the exit status and output of important checks. At the **Intent** detail level and above, model thinking can appear inside action groups alongside tool rows; [Code Mode](code-mode.md) cells include collapsible **`CODE_CALLS`** drawers, completed delegates show their answers inside their transcript cards, and [HTML previews](html-previews.md) render inline or in a document tab.

Open the session's **Overview** sidebar using the right-edge **Show Overview** toggle on desktop (or the header **Overview** icon on mobile; **Overview** also remains in the sidebar row menu) to inspect all six tabs: **About** (editable goal, progress, usage, workspace, session identity, active tools, and launch settings), **Links**, **Agents**, **Jobs**, **Watches**, and **Tasks**. The session remains the place to send instructions. A task list is the agent's plan, not proof that the listed work succeeded.

### Inspect documents beside the conversation

Clicking a file link in a reply, tool row, or **Overview → Links** opens a contextual document pane beside the conversation. Switch between **Rendered** and **Raw** views or use **Download** to download the whole file from the session's owning host.

### Navigate across sessions and triage Needs you

The sidebar organizes live sessions into four operational bands — **Needs you**, **Working**, **Waiting**, and **Idle** — with live pulse status lines (including **Quiet** / **May be stuck** indicators and latest tool intent) and ordering by **Newest created** or **Recent activity**. Older archived sessions fold by date (**Today**, **Yesterday**, **This week**, **This month**, **Last month**, **Older**), and session search queries both live and past transcripts.

When another session requires an answer, approval, or recovery, use the floating **Next needs you** button or press `Mod+J` (`Cmd+J` on macOS, `Ctrl+J` on Linux) to jump straight to it, with Back/Forward history preserved. Give parallel sessions distinct goals and use [worktrees](worktrees.md) instead of asking two agents to edit the same files in a shared checkout.

## Send, steer, or stop

Choose the action that matches your intent:

| Action | Use it when… | What to remember |
| --- | --- | --- |
| **Send** | You have another request for the session | While it is busy, ordinary input queues for later rather than serving as an immediate correction |
| **Steer** | New information should change the work already underway | The running agent receives your correction, but actions already completed remain |
| **Stop** | You want the current work interrupted | Completed edits and external side effects remain |

Busy sessions expose Stop and, when supported, Steer. On the web, an empty draft puts Stop in Send's slot at every width; adding text, images or selected skills or commands restores Send. Stop also remains in Session actions. Steer stays beside wide composers and moves to the menu in narrow ones. After Send changes to Stop, the inline Stop waits 500 ms before accepting input to prevent accidental double-taps; menu Stop remains available. Read the pending-message or queue state before resending text, especially after a connection loss.

With a draft, the submit button still says **Send** while the agent is busy; it does not become a separate Queue button. You can also attach files (**Attach files** → **Choose files**, **Choose images**, or **Take photo**; uploaded files stage under `$EVENER_SCRATCH_DIR/uploads/`), insert atomic `@` file-mention pills, or invoke slash commands and skills in the composer. (On [external ACP harnesses](external-harnesses.md), the composer is text-only and staged attachments must be removed before sending; on a retained child session owned by a parent, the composer displays a parent handoff notice instead.)

Messages waiting for a later turn or still in flight render as provisional rows at the trailing edge of the conversation (with captions such as **Queued for the next turn**, **Sending**, **Waiting to send**, **Retrying**, **Delivers when this step finishes**, **Canceled by Stop**, or **Delivery uncertain**), while the footer shows a compact queue-depth indicator. A **Sending** or **Retrying** indicator means delivery is still in progress, not that the agent has already acted on the message.

For a queued message, use **Remove from queue** to withdraw it before it runs, **Edit message** to bring it back for revision, or **Steer now** to send it into the current work. These controls appear only when the session supports them and may be disabled during recovery. Confirm that removal succeeded; an error means you must not assume the request was withdrawn. Removing a queued message cannot undo work the agent has already started. If a row says **Delivery uncertain**, **Remove from queue** clears it so later messages can move; a Retry asks the hub once more, and a resend under the same identity is safe, while typing the message again is not.

On a failed turn, **Retry** (or **Reconnect & retry** after a connection or hub interruption) sends a new `continue` message in the same conversation in both the browser and the iPhone app. The earlier prompt, attachments, transcript, and completed work stay in place. Retry leaves your current draft and staged files alone, including when delivery is refused. A refused continuation stays available through the existing message-recovery controls; it does not replace an empty draft. On iPhone, Retry appears on the conversation dock in the Chat preset and on the failed turn's end-cap in more detailed presets. Queued-message and delivery-uncertain retries keep their own recovery behavior.

Retry appears only on the newest failed turn. Once a newer turn starts, even
before it shows any item, the older failure keeps its message but loses the
action; a newer failure offers its own. The canonical session store owns the
newest-turn identity; the durable outbox owns unresolved submissions. Native
views of the same session share one binding. Unknown or failed canonical or
pending reads keep Retry inactive until fresh owner state is available.
Retry stays inactive while that client has an unresolved send or queue until
the outbox settles, including after a reload or remount. A repeated press
while it is inactive sends nothing. Pressing an older action after the
conversation has advanced does not submit either.

A useful steering message is specific:

```text
Keep the existing public API. The compatibility requirement applies to
all callers, not only the failing test. Stop the API rename and repair
the parser internally instead.
```

Steering cannot retract a command that already ran. If the agent is about to take an unsafe action, use Stop, then inspect what actually happened. Do not send a second copy of a destructive request because the first copy has not appeared in the transcript yet.

## Answer a question, or approve an action

An agent can pause and ask you something rather than guessing. A pending question
renders as the trailing row of the transcript as **Answer the agent's questions.**
(replacing the composer while pending), with up to four questions in one batch.
Each question offers its options; choose one, choose several where the question
allows it, or pick its free-text answer. Use **Next question** to move through a
batch. The button becomes **Send answers** once every question in the batch has
an answer, so a batch cannot be submitted past a question you never saw. When the
batch holds one question, **Send answers** is available at once, and an
unanswered question is sent as skipped.

Answers travel the same durable path as a normal message. If the connection
drops while you are answering, let the session recover before resending, and
check whether the answer already arrived rather than assuming it did not.
Scrolling the answer card out of view does not discard a partial answer, and
returning restores it.

An approval is different: it gates one specific action. Outside a sandbox,
`read_file`, `write_file`, and `edit_file` denials can be escalated to a card
with **Allow** and **Deny**, and the tool call waits until you answer. The model
cannot approve its own request or later see that decision. A Manager
session can act for it through `session_control`; that decision is attributed
to the Manager. Shell and kernel denials, patches, and browse calls stay final,
as they do without a UI. See [sandbox escalation](sandboxing.md) for exactly
which denials are eligible. [External ACP harnesses](external-harnesses.md)
surface their own vendor permission cards through the same attention path.

A pending question and a pending approval both raise the sidebar's attention
badge and appear in the session's own attention, so you can leave a session and
find it again when it wants you.

In a one-shot CLI run there is nobody to answer mid-run, so the agent is not
offered the question tool at all and proceeds on its instructions instead.
`--ask-responder` supplies a command that answers programmatically; see the
[CLI reference](cli.md#one-shot-options). Do not build an unattended workflow
that depends on an interactive answer path.

### Try the browser controls

In a fresh workspace, start a session with `Read the workspace and wait for my next instruction. Reference: d4a10f26`. While a turn is active:

1. Type `Record one receipt in steered.json for nonce e5b21a37` and choose **Steer**. This changes the current turn at a tool boundary.
2. Type `Next, record one receipt in queued.json for nonce f6c32b48` and choose **Send**. Confirm that one message is queued before sending anything else.
3. Let the first turn finish. The queued request starts a later turn. Inspect `steered.json` and `queued.json` for distinct nonces and one receipt each.
4. Choose **Stop** while work is active. Wait for the turn to stop, then send `Continue here. Record one receipt in continued.json for nonce a7d43c59`.
5. Inspect `continued.json` and the earlier files. Stop must not erase completed receipts, and continuation must not duplicate the queued receipt.

```mermaid
flowchart LR
    Active[Active turn] --> Steer[Steer at a tool boundary]
    Steer --> Complete[First turn finishes]
    Complete --> Queued[Queued request starts a later turn]
    Queued --> Stop[Stop interrupts active work]
    Stop --> Continue[Send continues the session]
```

A live model may finish before you press a control; asking it to wait does not keep a turn active. If the control disappears, inspect the files and delivery state first. Retry the exercise in a fresh workspace with another bounded task that takes time. Do not resend a message whose delivery is uncertain.

The automated tour holds real HTTP provider requests at these boundaries to verify queue depth, delivery order, cancellation, and file effects. It cancels a held request, then attempts to answer it and checks that `cancelled.json` is absent. This covers a cancelled held request, not a race with an already-delivered response. Stop cannot undo a command that has already executed.

After the control exercise, stop any remaining work and inspect **Jobs** for
processes still running. Keep the receipt files if you need them, then remove
only the disposable workspace you created. Closing the tab alone is not cleanup.

## Return after a break

Reopen the session from the sidebar or session search. If it has stopped, sending a new message resumes it. Read the last result first, then tell the agent what has changed outside the conversation.

```text
Continue from the last result. I changed the fixture in the meantime.
Reread it and run the focused test before making another edit.
```

A closed browser tab and a stopped session are different things. Work runs on the host; navigating away is not a request to stop it. Conversely, a saved conversation does not guarantee that every process it started is still running. Check jobs and the host connection when returning.

After a disconnection, wait for the interface to reconcile pending input before submitting it again. If the session shows a recovery or version-compatibility notice, follow that notice. Force shutdown interrupts work; it is not a routine refresh button. See [troubleshooting](troubleshooting.md) if you cannot resume the session.

## Fork to try another direction

Use **Fork from here** on a user message to branch the conversation at that point and revise the request. The original line of work remains available. Open the command palette with Cmd+K on macOS or Ctrl+K on Linux. Its **Aside: fork to side thread** command offers a separate thread for a tangent.

A conversation fork is not a Git rollback. Earlier edits may still be present on disk, and the new conversation must work with the filesystem it actually has. Ask it to inspect the current state rather than assuming the files match an older message. Use an explicit Git branch or worktree when you need separate code versions; see [concepts](concepts.md#workspaces-and-worktrees).

## Follow delegated and background work

An agent can split a task into **delegates**, run commands as **shell jobs**, and use **watches** to react to later events. You do not need to operate those tools manually to supervise the result.

```mermaid
flowchart TD
    Request[Your request] --> Parent[Main session]
    Parent --> Delegate[Delegate handles a bounded task]
    Parent --> Job[Shell job runs a command]
    Delegate --> Evidence[Findings and check results]
    Job --> Evidence
    Evidence --> Parent
    Parent --> Review[You review the combined result]
```

The main session should combine the findings and explain what was checked. A delegate's completion does not prove its changes were integrated. A shell's exit zero does not prove that the command tested what you intended.

In Overview, open the relevant agent conversation or job output when the summary leaves a gap. Ask the main session for exact paths, commands, and remaining work. If you want to stop a whole effort, say whether that includes child work and detached services; do not assume every kind of background process shares the same lifetime.

A **turn** is one stretch of agent work responding to input. A background shell job can keep running after the agent answers. Closing the browser does not shut down the session, and **Stop** interrupts the current turn rather than acting as a general shutdown command for all its jobs.

When Evener shuts down the owning session, its cleanup stops the session-owned shell processes. That shutdown is different from the agent answering or waiting for your next message. Check **Jobs** to see which commands are still running and ask the agent to stop a particular job when that is your intent.

A **detached process** is deliberately started outside that cleanup so it can survive the session. For a detached server, agree on how to find and stop it before asking the agent to leave it running. Watches notify an agent about selected events or timers; they do not make an offline host keep working. See [job-control vocabulary](job-control.md#vocabulary) and [shutdown and restart behavior](job-control.md#restart-behavior) for the exact rules.

## Review before accepting

In the actual working directory, inspect the result with Git:

```sh
git status --short
git diff --stat
git diff
```

If work happened in an isolated worktree, review that worktree or the resulting commit, not just your original checkout. Ask where the deliverable lives if the final report does not say.

Then run the project's relevant checks yourself. Confirm that the tests still assert the intended behavior and that the agent did not replace a failing check with a weaker one. Check for unrelated edits, generated files, credentials, and changes outside the requested scope.

Ask for missing evidence directly:

```text
Which test failed before the repair and passed after it? Give the exact
command and output summary. Separate checks you ran from checks you only
recommend. List any changes outside the requested files.
```

Commit only after review. Deploying, publishing, and merging are separate decisions; make them explicit in your request rather than leaving the agent to infer permission.

## Keep useful context, not a running diary

Tell Evener durable preferences and project decisions that should affect later work. Ask it to correct obsolete notes when those decisions change. [Memory](memory.md) explains what persists and where; a transcript is the record of this session, while memory is selected knowledge for future sessions.

For reusable procedures, use [extensions](extensions.md). For repeatable unattended runs, use [automation](automation.md) and the [CLI reference](cli.md). Those guides own the exact configuration and command contracts.

## Set your own viewing preferences

**Settings → Preferences** changes how the hub looks and behaves. These settings
are not session configuration: they do not change what the agent may do, and a
running session does not need to be restarted to pick them up.

| Screen | What it controls | Where it is saved |
| --- | --- | --- |
| **Appearance** | Light, dark, or system theme; phone density; font size; transcript width; **Session list style** (`Automatic`, `Three lines`, `Compact rows`); **Project session order**. | That browser |
| **Conversation display** | Transcript detail presets (**Chat**, **Intent**, **Tools**, **Activity**, **Full**, **Custom**) chosen separately for desktop and mobile: reasoning, tool calls, tool intent, informational rows, round timings, token counts, estimated cost, system prompt and prompt-loaded events, hook exits, **Expand visible details by default**, and **Thinking open by default**; plus **Open at unread replies**. | Detail presets save to the hub as the default for every client (a browser can keep its own local view); **Open at unread replies** saves per browser |
| **Input & shortcuts** | Whether Enter sends or inserts a newline, and the keyboard shortcut for each command. | Enter behavior is per browser; shortcuts save to the hub and sync to every browser paired with it |
| **Notifications** | Title-bar count, browser-tab indicator, desktop notifications, and sound. Title-bar count is on by default; the other three are opt-in. **Loud for** chooses whether only questions, reply requests, approvals, and errors are loud or everything needing you is. | That browser |

Desktop notifications also need the browser's permission. A browser that blocks
them keeps the preference but cannot deliver, and the screen says so instead of
silently appearing to work.

Because **Conversation display** edits a shared hub default, a change there
affects other browsers that have not chosen a local view. If the hub cannot
accept a change, the screen reports it inline and keeps the previous value.
Shortcut changes work the same way: a second browser shows them after it syncs.

For what to open when a session asks you something, see
[Answer a question, or approve an action](#answer-a-question-or-approve-an-action).

## Captured walkthrough

These checkpoints use a scripted fake provider, not live-provider authentication.
CLI images render recorded command output; web images are browser screenshots.
Owned temporary paths are masked. Native verification is deferred. See the
[capture provenance and review process](developing-evener/tutorial-tours.md#review-and-publication).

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
