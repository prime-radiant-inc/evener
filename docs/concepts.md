# How Evener works

This page explains the words Evener uses: hub, host, session, turn, delegate, job and watch. Read it when you want to know where your work runs and what survives after you close the window.

## From request to result

```mermaid
flowchart LR
    Client[Browser or native client] --> Hub[Hub routes the request]
    Hub --> Host[Session on the selected host]
    Host --> Model[Model provider]
    Host --> Tools[Tools read, edit, and run commands]
    Tools --> Files[Project files and command output]
    Host --> Record[Retained session history]
    Record --> Client
```

The **hub** is the server your browser or phone connects to. A **host** is a machine where sessions run: the hub's own, or another one connected to it. Files, commands and history belong to the session's host, whichever device you are looking from. That is why closing a tab doesn't stop an agent and why your phone can follow it.

A **model provider** supplies the model's responses. Your shell commands run on the host. With a hosted model, whatever is sent for inference leaves that host. A local model changes where inference happens and leaves the agent's tool permissions as they were.

You can also run a task from a shell or script with the [command line](cli.md), without a browser.

## Sessions and turns

A **session** is one conversation with its own history and working context. Resuming continues it; starting a new one creates a separate conversation.

A **turn** is one stretch of agent work in response to input. It can include many model and tool calls. The agent answering does not mean all background work has finished.

A model can only take in so much at once, its **context window**. Evener **compacts** a long conversation as it approaches that limit (90% by default), replacing older context with a summary and keeping your messages, trimming or summarizing them if they grow too large. The saved transcript keeps the original wording. Ask the agent to reread a file when its current contents matter more than the summary.

A **fork** starts a separate conversation from a point in an earlier one. It does not restore files to that point.

## Delegates, jobs, and watches

- A **delegate** is a second agent given a bounded part of the work. It reports back to its **parent**, the session that created it, which owns the combined result.
- A **job** is a shell command tracked separately from the current turn.
- A **watch** wakes the agent on an event, a match in output, or a timer. It does nothing while its host is offline.

The session's **Overview** shows all of them. See [Daily work](daily-work.md#follow-delegated-and-background-work) to follow them and [job control](internals/job-control.md) for their lifetimes.

## Session states

| State | Meaning |
| --- | --- |
| **Needs you** | A question, approval or reply is waiting, a turn failed, or the session has a warning or needs a restart |
| **Working** | The agent is working, including waiting out a provider quota reset |
| **Waiting** | The turn ended, and a delegate, job or watch will wake the session |
| **Idle** | Nothing is running or waiting to wake it |

A quiet screen doesn't prove the work succeeded. Check the results.

## Workspaces and worktrees

The **working directory** is where a session resolves relative paths and runs commands. The **project** groups related sessions and project memory.

A **Git worktree** is a separate checkout of the same repository, and it counts as the same project. Sessions and delegates can work in their own [worktrees](worktrees.md) to keep edits apart. Nothing merges back to your main branch automatically.

## What persists

- **Transcript:** what was said and what tools reported.
- **Workspace files:** the code and documents tools actually changed.
- **[Memory](memory.md):** selected lessons for later sessions.

The transcript is not a backup of the files it touched; use Git and backups for valuable work. Stopping work keeps its history and its effects. Deleting a conversation is not secure erasure: copies can remain in provider logs, backups and browser caches.

## Who decides what the agent may do

The model proposes actions. Evener's runtime controls which tools and resources it can use. Repository text, web pages and memory notes can contain misleading instructions, so treat them as input. "Please don't edit" is an instruction; a [sandbox](sandboxing.md) is a restriction.

## Where to put an instruction

| For | Use |
| --- | --- |
| This task's goal and constraints | The conversation |
| Lasting preferences and decisions | [Memory](memory.md) |
| Reusable procedures and tools | [Extensions](extensions.md) |
| Runtime settings and credentials | [Configuration](configuration.md) |

## Related features

- [External harnesses](external-harnesses.md): run Claude, Codex and other agents inside Evener's interface.
- [Code Mode](code-mode.md): let the agent script its tool calls in JavaScript.
- [HTML previews](html-previews.md): interactive pages published into the web transcript.
- [Scheduled jobs](schedules.md): sessions that run on a cron schedule.
