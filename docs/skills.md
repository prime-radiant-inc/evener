# Skills and slash commands

Write a skill to have Evener follow your procedure, or a command to get a full prompt from a short name. Both are Markdown files.

## Create and use a skill

Ask Evener, in your project:

> Write a skill called change-summary: read the diff, then report what changed, what checks ran and what's still unverified. Don't edit files.

Evener writes `skills/change-summary/SKILL.md`, which looks like this:

```markdown
---
name: change-summary
description: Summarize a code change and its verification.
---
Read the diff relevant to the request. Report what changed, what checks ran,
and what remains unverified. Do not edit files.
```

Read it before you rely on it. The `description` is how the model decides when to use it.

Then start a new session, type `/` and choose `change-summary`. You should see the skill activate in the conversation (on the command line, `[skill] activated change-summary`). An answer that only mentions the name doesn't count.

A skill is advice. "Do not edit files" doesn't stop an edit; a [sandbox](sandboxing.md) does.

To remove a skill, delete its folder and start a new session.

## Where Evener looks for skills

| Put it in | It applies to |
| --- | --- |
| `skills/` or `.agents/skills/` in your project | that project |
| `~/.config/evener/skills/` or `~/.agents/skills/` | all your projects |
| Any folder added under **Settings → Extensions → Skill directories** | that host |

Each skill is its own folder with a `SKILL.md` directly inside. **Evener doesn't read `.claude/skills/`.** Copy or link those into one of the places above, or add that folder under **Skill directories**.

If two skills share a name, one replaces the other; the Skill directories page shows the order. Plugin skills are named `plugin:skill`.

If a skill is missing, start a new session and read the startup warnings, or ask Evener why it isn't listed.

## Create a command with arguments

Ask for a command when you want to decide when it runs and pass it details:

> Add a project command /summarize-change that summarizes whatever I name and says what's unverified.

It's saved as `.evener/commands/summarize-change.md`:

```markdown
---
description: Summarize a requested change.
argument-hint: change to summarize
---
Summarize this change: $ARGUMENTS
State the evidence and anything not verified. Do not edit files.
```

In a new session, type `/summarize-change the current diff`. The arguments only work when typed at the start of the message. A command picked from the `/` menu runs with none. Don't reuse built-in names such as `/status`, `/model` or `/help`.

For commands in every project, use `~/.config/evener/commands/`.

## Before you run someone else's

- A repository's skills and commands put its text in the model's context. Read them first.
- A [plugin](plugins.md) command can also run shell commands and read project files.
- Don't put secrets in a skill or command. The text goes to the model.

<a id="bundled-skills"></a>

## Built-in skills

Evener includes skills for its own tools, such as jobs, worktrees, memory, scheduled jobs, HTML previews and diagnosing a session. It loads them as needed. A skill of yours with the same name replaces the built-in one.

<a id="reload-selection-at-compaction"></a>

For file fields, the full search order and limits, see the [skill and command reference](../internal/bundled/skills/operating-evener/references/skills.md).
