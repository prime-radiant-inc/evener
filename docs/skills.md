# Skills and slash commands

Write a skill when you want the agent to follow your instructions or checklist, and a command when you want to type a short name, with arguments, and get a full prompt. Both are Markdown files you keep with your project.

Every field and edge case is in the [skills and commands reference](skills-reference.md).

## Create and use a skill

You need Evener with a [working provider](getting-started.md). Run these on the host where the session runs.

1. In your project root, create `skills/change-summary/SKILL.md`:

   ```markdown
   ---
   name: change-summary
   description: Summarize a code change and its verification.
   ---
   Read the diff relevant to the request. Report what changed, what checks ran,
   and what remains unverified. Do not edit files.
   ```

2. Run it from the same directory, replacing `provider/model` with a model you have:

   ```bash
   evener --model provider/model "/change-summary Summarize the current diff."
   ```

   In the web app, start a new session, type `/` and choose `change-summary`.

3. Look for `[skill] activated change-summary` on stderr, or the skill's activation in the conversation. An answer that only mentions the name does not show that the skill ran.

This makes a real provider call and may incur charges. A skill is advice to the model: “Do not edit files” does not stop it editing files. Use a [sandbox](sandboxing.md) when you need that enforced.

The same file is in [`examples/extensions/skills/change-summary/SKILL.md`](examples/extensions/skills/change-summary/SKILL.md).

If the skill is missing, check for startup warnings, that `name` and `description` are both filled in, and that `SKILL.md` sits directly in a folder under a [discovery location](#skills).

Edits to the body apply the next time the skill loads. A new skill name shows up in a new session. To remove a skill, delete the file and start a new session; instructions already in a conversation stay there.

## Create a command with arguments

Create `.evener/commands/summarize-change.md` in your project:

```markdown
---
description: Summarize a requested change.
argument-hint: change to summarize
---
Summarize this change: $ARGUMENTS
State the evidence and anything not verified. Do not edit files.
```

Start a new session in that project and send `/summarize-change the current diff`. The model receives the file's body with `$ARGUMENTS` replaced by `the current diff`. Add `--verbose` to a one-shot run if you want to see the expanded text.

Arguments only work when you type `/name args` at the start of the prompt. If you pick the command from the web app's `/` menu, it runs with empty arguments, and the text around it is not an argument. Edit or delete the file and start a new session to update or remove the command.

## Trust before invocation

Read extensions before you load them. Skills and project commands put untrusted text in the model's context. **Plugin commands can run shell commands and read files**, so installing a plugin is a decision to trust its code.

| Source | `$ARGUMENTS` | `` !`cmd` `` | `@file` |
| --- | --- | --- | --- |
| Skill, including plugin skills | no | never | never |
| Project or user command | yes | stays as literal text | stays as literal text |
| Plugin command | yes | runs (10s timeout, bounded output) | inlines files at working-directory-relative paths, following symlinks |

`$ARGUMENTS` and `$1` through `$9` are always inserted as plain text, in plugin commands too. Argument text can never become a shell command or file include.

## Skills

A skill is a directory with a `SKILL.md` file: YAML frontmatter, then the instructions.

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | The name you invoke. |
| `description` | yes | Tells the model when to use the skill. |
| `disable-model-invocation` | no, default `false` | `true` hides the skill from the model; only you can run it. |
| `user-invocable` | no, default `true` | `false` hides the skill from your `/` menu. |
| `allowed-tools` | no | A string or list. Kept but not enforced: it neither grants nor restricts tools. |

The two switches must be real YAML booleans. A quoted `"true"` or `yes` makes the skill unavailable, and Evener reports which field is wrong. Other fields that Evener does not act on, such as `context: fork`, are reported and ignored.

Evener forgives two common mistakes: a missing opening `---` (when `name` and `description` are both present and the closing `---` is there), and an unquoted one-line description containing a colon and a space. It never rewrites your file.

### Where Evener finds skills

Later locations win over earlier ones when two skills share a name:

1. Skills bundled with Evener.
2. `~/.agents/skills/`.
3. `$XDG_CONFIG_HOME/evener/skills/` (default `~/.config/evener/skills/`).
4. Each directory from the repository root down to the working directory: `.agents/skills/`, then `skills/`. Outside a repository, only the working directory.
5. Directories in your `skills_dirs` setting or `--skills-dir`, in order.
6. Plugin skills, named `plugin:skill`. A bare name works only if a single plugin has it.

Only immediate subdirectories of each location are scanned. Symlinked directories and `SKILL.md` files work, including links that point outside the location. A broken link is reported without hiding the other skills. Evener does not scan `.claude/skills/`.

**Settings → Extensions → Skill directories** shows this order for a host and edits `skills_dirs`. Project or launch settings can change what a particular session sees.

A collision is reported the first time you or the model use the name. If the winning file is invalid, the name is unavailable; Evener does not fall back to the lower one.

### Companion files and sandbox access

Put scripts and reference material next to `SKILL.md` and refer to them by relative path. The model reads them only when it needs them, under the usual tool permissions.

In the `restricted` sandbox mode, the Evener plugin store and user skills directory stay readable. Skills in other places, such as `skills_dirs` or `~/.agents/skills/`, need a readable root that covers them. See [sandboxing](sandboxing.md#the-denylist-secrets-and-pseudo-filesystems).

### Size limits

A skill body is delivered whole or not at all. If it does not fit the model's context, or exceeds a configured `use_skill` output limit, you get an error. Move detail that is only sometimes needed into companion files.

### More about skills

The [reference](skills-reference.md) covers the rest:

- <a id="bundled-skills"></a>[Bundled skills](skills-reference.md#bundled-skills)
- <a id="explicit-selection-versus-typed-inline-mentions"></a>[Explicit selection versus typed inline mentions](skills-reference.md#explicit-selection-versus-typed-inline-mentions)
- <a id="canonical-skill-input-on-appwire"></a>[Canonical skill input on AppWire](skills-reference.md#canonical-skill-input-on-appwire)
- <a id="reload-selection-at-compaction"></a>[Reload selection at compaction](skills-reference.md#reload-selection-at-compaction)

## Evener-wide slash commands

A command is a Markdown file, frontmatter optional, in either place:

- `.evener/commands/name.md` in any directory from the repository root to the working directory (project commands)
- `$XDG_CONFIG_HOME/evener/commands/name.md`, default `~/.config/evener/commands/name.md` (user commands)

The filename is the command name. It cannot contain spaces or colons. Frontmatter may set `description` and `argument-hint`; `model` and `allowed-tools` are read but not enforced.

Expansion replaces `$ARGUMENTS` and `$1` through `$9`. `` !`cmd` `` and `@file` stay in the text and nothing runs or gets read; Evener warns when a command contains `` !` ``. To run shell commands during expansion, use a [plugin command](#plugin-commands).

Project commands override user commands, which override plugin commands of the same name. Among project commands, the one closest to your working directory wins. A shadowed plugin command is still available as `/plugin:name`.

### Built-in names

The web app handles its own commands, such as `/status`, `/model`, `/help`, `/steer` and `/queue`, before your input reaches the session. Give your commands different names.

## Plugin commands

[Plugins](plugins.md) ship commands as `commands/*.md`. They substitute arguments, run `` !`cmd` `` spans in the session environment with the session's permissions, and inline `@file` references. The path must be written relative to the working directory, though symlinks are followed. Only install plugins you trust.

Run one as `/plugin:name`. The bare `/name` works when no project or user command shadows it. If two plugins share the name, Evener lists both and asks for the qualified form. `model` and `allowed-tools` frontmatter is read but not enforced.

## Security checklist for command authors

- Read any `.evener/commands/` file in a repository you did not write before you run it. It cannot execute anything, but its text goes to the model.
- Keep secrets out of command and skill bodies. They are sent to the model verbatim.
- If a prompt needs shell output, use a plugin command, which makes the trust decision explicit.
