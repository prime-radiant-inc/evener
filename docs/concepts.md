# How Evener works

This page explains the words Evener uses, where your work runs and what survives when you close the window.

## Where work runs

```mermaid
flowchart LR
    Client[Browser or phone] --> Hub[Hub]
    Hub --> Host[Session on a host]
    Host --> Model[Model provider]
    Host --> Tools[Tools read, edit and run commands]
    Tools --> Files[Project files]
```

The **hub** is the server your browser or phone connects to. A **host** is a machine where sessions run: the hub's own, or another one connected to it. Files, commands and history stay on the session's host, whichever device you're looking from. That's why closing a tab doesn't stop an agent and your phone can follow it.

A **model provider** supplies the model's responses. With a hosted model, whatever is sent to it leaves your host. A local model keeps inference on your hardware but gives the agent the same tool permissions.

You can also run a task without a browser, from the [command line](cli.md).

## Sessions and turns

A **session** is one conversation with its own history. Resuming continues it; starting a new one is a separate conversation.

A **turn** is one stretch of agent work in response to your input. It can include many model and tool calls. An agent can finish its answer while background work is still running.

A model can only take in so much at once, its **context window**. As a long conversation approaches that limit (90% by default), Evener **compacts** it: older context becomes a summary, and your messages are kept, though very long ones may be trimmed or summarized. The saved transcript keeps the original wording. Ask the agent to reread a file when its current contents matter.

A **fork** starts a separate conversation from a point in an earlier one. It doesn't restore your files to that point.

## Delegates, jobs and watches

An agent can do more than one thing at once.

A **delegate** is a helper agent with its own conversation. Its **parent**
gives it a task, such as reviewing a change, and checks its report.
The parent can send more work to a finished delegate if it can resume.
Check the changes yourself before merging.

An idle delegate can wake when a timer watch fires. If it has nothing
new to report, it can finish quietly. You may see another run in
**Overview** without a second report. A delegate that still has a test
running can stay on its original run until it handles the result.

A **background job** runs a shell command, such as a test suite
or dev server, while the agent works on something else. When it
finishes, Evener normally tells the agent that started it. If
the agent already checked the final status, it can continue
without a second notice. Reading the output from another session
gives you a snapshot only.

A job can keep running after the agent answers or you press
**Stop**. Shutting down the session stops managed jobs.
A **detached** process can outlive the session. Evener can't
stop it for you.

A **watch** wakes the agent later, on an event, on matching output or on a timer. It does nothing while its host is offline.

You can follow all three in the session's **Overview**; see [daily work](daily-work.md#follow-delegated-and-background-work).

## Session states

| State | Meaning |
| --- | --- |
| **Needs you** | A question, approval or reply is waiting, a turn failed, or the session has a warning or needs a restart |
| **Working** | A turn is in progress, including a wait for quota. A warning can also appear here while background work continues |
| **Waiting** | The turn ended. A delegate, managed job, or watch can wake the agent without a reply from you |
| **Idle** | The session has nothing armed to wake it. The sidebar also puts unavailable sessions here |

For example, if the agent ends its turn while tests run in a background
job, look in **Waiting**. Check **Overview** for the job. When the agent
resumes, look in **Working**. Check the test result before assuming the
work succeeded.

## Directories and worktrees

The **working directory** is where a session reads paths and runs commands. The **project** groups related sessions and project memory.

A **Git worktree** is a separate checkout of the same repository, and it counts as the same project. Sessions and delegates can work in their own [worktrees](worktrees.md) to keep edits apart. Nothing merges back to your branch automatically.

## What persists

- **Transcript:** what was said and what tools reported.
- **Workspace files:** what tools actually changed.
- **[Memory](memory.md):** selected lessons for later sessions.

The transcript isn't a backup of your files; use Git and backups. Stopping work keeps its history and its effects. Deleting a conversation isn't secure erasure: copies can remain in provider logs, backups and browser caches.

## Who decides what the agent may do

The model proposes actions, and Evener controls which tools and resources it can use. Repository text, web pages and memory notes can contain misleading instructions. "Please don't edit" is an instruction; a [sandbox](sandboxing.md) is a restriction.

## Where to put an instruction

| For | Use |
| --- | --- |
| This task's goal and constraints | The conversation |
| Lasting preferences and decisions | [Memory](memory.md) |
| Reusable procedures and tools | [Extensions](extensions.md) |
| Runtime settings and credentials | [Configuration](configuration.md) |
