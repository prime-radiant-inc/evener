# Skills and commands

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

If two skills share a name, one replaces the other. The Skill
directories page shows the order. Plugin skills use `plugin:skill`.

### Find a missing skill

1. Check the folder on the machine running the session. A link
   such as `skills/change-summary` can point to a folder outside
   the project. That folder must contain `SKILL.md` directly. If
   the link broke, restore its target and start a new session.
   Removing the link leaves the target intact.
2. Read the startup warnings. Check the declared name and quote
   a description that contains a colon followed by a space, as
   in `description: "Review: summarize a change"`. Evener can
   recover some unquoted descriptions without editing the file.
   Write switches as `true` or `false` without quotes.
3. Check who can invoke it. A skill with `user-invocable: false`
   stays out of your slash menu. Some skills also need particular
   tools. For example, `gardening-memory` needs permission to
   save memory. A session that can only read memory omits it.

If a skill fails after you resume work, ask Evener which tools
the skill needs and whether the session offers them. An earlier
copy of the instructions can remain in history even when the new
activation fails.

## Create a command with arguments

Use a command when you want to choose the task and supply details
each time. For example, ask Evener to write a project command.

> Add a project command /summarize-change that summarizes whatever I name and says what's unverified.

Check the new file at `.evener/commands/summarize-change.md`.
The filename gives the command its name.

```markdown
---
description: Summarize a requested change.
argument-hint: change to summarize
---
Summarize this change: $ARGUMENTS
State the evidence and anything not verified. Do not edit files.
```

Start a new session. To pass arguments, type the whole message as
plain text. If the slash menu opens, press Escape to dismiss it.

```text
/summarize-change the current diff
```

Evener replaces `$ARGUMENTS` with `the current diff`. For individual
arguments use `$1` through `$9`. In `/summarize-change "login form" tests`,
`$1` gives `login form` and `$2` gives `tests`.

**Choosing a command in the slash menu leaves its arguments empty.**
The command appears as a chip. You can write more in the message,
but Evener keeps that text separate. Send a plain message without
skill or command chips when you want to fill the placeholders.

### Find the right command

- For a personal command, put the file in `~/.config/evener/commands/`
  or `$XDG_CONFIG_HOME/evener/commands/` if you set an absolute XDG
  config path. Start a new session after editing it.
- A project command takes priority over a personal one. Within a Git
  repository the closest definition on the path from the repository
  root to the working directory wins.
- Give commands names distinct from skills and built-in controls such
  as `/status` and `/model`.

The menu may show just `/hello` for several plugins. Select the row
and check the full name on the chip before sending. To pass arguments,
remove the chip and type that name with the arguments as plain text,
such as `/hello-plugin:hello Ada`. Check the spelling. A missing name
can match part of another plugin command's name.

## Before you run someone else's

Read the template first. Project and personal commands substitute
text. They leave shell and file directives as text, but the model
can still act on the instructions.

A [plugin](plugins.md) command can run shell commands and read files
during expansion, before the model responds. Check every `@file` in
the template. Expansion can include files that the model's file tool
cannot read. Keep secrets out of arguments, files, and command output.

<a id="bundled-skills"></a>

## Built-in skills

Evener includes guides to jobs, worktrees, transcripts, Code Mode,
memory, HTML previews, and troubleshooting. Evener can load a
guide automatically after a tool runs. A skill of yours with
the same name replaces the built-in one.

<a id="reload-selection-at-compaction"></a>

For file fields, the full search order and limits, see the [skill and command reference](../internal/bundled/skills/operating-evener/references/skills.md).
