# Skill and slash command reference

Exact formats, discovery order, and limits for skills and slash commands. [Skills](https://evener.org/docs/skills.html) is the short guide for people.

## Skills

A skill is a directory holding a `SKILL.md`: YAML frontmatter, then the instructions.

```markdown
---
name: change-summary
description: Summarize a code change and its verification.
---
Read the diff relevant to the request. Report what changed, what checks ran,
and what remains unverified. Do not edit files.
```

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `name` | Yes | | The name used to invoke it |
| `description` | Yes | | Tells the model when to use the skill |
| `disable-model-invocation` | No | `false` | `true` hides it from the model; only the user can run it |
| `user-invocable` | No | `true` | `false` hides it from the user's `/` menu |
| `allowed-tools` | No | | A string or list. Kept but not enforced: it neither grants nor restricts tools |

The two switches must be real YAML booleans. A quoted `"true"` or `yes` makes the skill unavailable, and Evener reports which field is wrong. Other behavioral fields such as `context: fork` are reported and ignored.

Evener reads past three problems without rewriting the file: a missing opening `---` (when `name` and `description` are both present and the closing `---` exists), an unquoted one-line description containing a colon and a space, and a leading byte order mark or CRLF line endings.

The body is delivered as written. Evener does no argument substitution, shell execution, or file inclusion in a skill.

## Where Evener looks

Later locations win over earlier ones when two skills share a name:

1. Skills bundled with Evener.
2. `~/.agents/skills/`.
3. `$XDG_CONFIG_HOME/evener/skills/` (default `~/.config/evener/skills/`).
4. Each directory from the repository root down to the working directory: `.agents/skills/`, then `skills/`. Outside a repository, only the working directory.
5. Directories in the `skills_dirs` setting or `--skills-dir`, in order.
6. Plugin skills, named `plugin:skill`. A bare name works only when a single plugin has it.

`.claude/skills/` is not scanned. Only immediate subdirectories of each location are read. Symlinked directories and `SKILL.md` files work, including links that point outside the location. A broken link is reported without hiding the other skills.

If the winning file for a name is invalid, the name is unavailable; Evener does not fall back to a lower one. A collision is reported the first time the name is used. **Settings → Extensions → Skill directories** shows this order for a host and edits `skills_dirs`. In native sessions, `EVENER_NO_USER_SKILLS=1` skips locations 2, 3, and 6, including skills in `--plugin-dir`, and skips user-global commands. It keeps `--skills-dir`. Plugin hooks can still run.

A new or renamed skill appears in a new session. Edits to a body apply the next time the skill loads. Deleting a skill does not remove instructions already in a conversation.

## Checking a skill

- A run prints `[skill] activated <name>` on stderr, and the conversation shows the activation.
- A skill with `disable-model-invocation: true` is absent from the model's catalog and `use_skill` refuses it. Check it by reading the file, and ask the user to run `/name`.
- If it is missing: read the startup warnings, confirm `name` and `description` are filled in, and confirm `SKILL.md` sits directly in a folder under a location above.

## Invoking

- A leading `/name args` in typed input, or choosing the skill from the web app's `/` menu, always loads it.
- The model loads it with `use_skill` when the description fits the task.
- A `/name` mentioned in the middle of a sentence is ordinary text. The model may act on it, but nothing guarantees it.

## Companion files and size

Put scripts and reference material next to `SKILL.md` and refer to them by relative path. `use_skill(skill_name="<name>", doc="references/topic.md")` loads one. They are read only when needed, under the usual tool permissions. In `restricted` mode, check the sandbox's read roots.
The default plugin store's `cache` and `bundled` directories have
read-only exceptions subject to the mask checks. The user config
skills directory normally has the same exception. Setting
`EVENER_NO_USER_SKILLS=1` removes it for that directory.
Other locations such as `skills_dirs` or `~/.agents/skills/` need
a readable root that covers them.

A skill body is delivered whole or not at all. If it does not fit the model's context or a configured `use_skill` output limit, the load fails. Move detail that is only sometimes needed into companion files.

## Bundled skills

A project, user, or `skills_dirs` skill with the same name overrides a bundled one.

| Skill | Available when | Listed from the first turn |
| --- | --- | --- |
| `building-html-apps` | `display_html` is available | Yes |
| `building-js-workbenches` | Always | Yes |
| `doctoring-evener` | Always | Yes |
| `operating-evener` | Always | Yes |
| `gardening-memory` | Memory save tools are available | Yes |
| `reading-transcripts` | A transcript tool is available | On first use |
| `running-jobs` | `delegate`, `job_watch`, or `job_list` is available | On first use |
| `using-code-mode` | `run_code` is available | After a failed cell |
| `using-worktrees` | The full `manage_worktree` tool is available | On first use |
| `writing-code-workflows` | `run_code` is available | On first use |

## After compaction

Compaction can drop a loaded skill's instructions. `compact_context` takes an optional `reload_skills` array naming the skills to reload. An empty array reloads none; omitting it leaves a reminder that lists every loaded skill.

## Slash commands

A command is a Markdown file, frontmatter optional:

- `.evener/commands/<name>.md` in any directory from the repository root to the working directory (project commands)
- `$XDG_CONFIG_HOME/evener/commands/<name>.md`, default `~/.config/evener/commands/<name>.md` (user commands)

The filename is the command name. It cannot contain spaces or colons. Frontmatter may set `description` and `argument-hint`; `model` and `allowed-tools` are read but not enforced.

```markdown
---
description: Summarize a requested change.
argument-hint: change to summarize
---
Summarize this change: $ARGUMENTS
State the evidence and anything not verified. Do not edit files.
```

`$ARGUMENTS` and `$1` through `$9` are inserted as plain text. Arguments apply only when `/name args` is typed at the start of the prompt. A command chosen from the web app's `/` menu runs with empty arguments, and the surrounding text is not an argument. `--verbose` on a one-shot run shows the expanded text.

| Source | Arguments | `` !`cmd` `` | `@file` |
| --- | --- | --- | --- |
| Skill, including plugin skills | No | Never runs | Never read |
| Project or user command | Yes | Stays as text | Stays as text |
| Plugin command | Yes | Runs (10 second timeout, bounded output) | Inlines a file inside the working directory |

Argument text never becomes a shell command or a file include. Evener warns when a project or user command contains `` !` ``. A command that needs shell output has to ship in a plugin, which makes the trust decision explicit; see `use_skill(skill_name="operating-evener", doc="references/plugins.md")`.

**Precedence:** project over user over plugin, and among project commands the one closest to the working directory. A shadowed plugin command stays available as `/plugin:name`. If two plugins share a bare name, Evener lists both and runs neither.

The web app handles its own commands, including `/status`, `/model`, `/help`, `/steer`, and `/queue`, so give new commands different names.

Command and skill bodies are sent to the model verbatim, so keep secrets out of them.

## Clients

Programs that drive Evener over AppWire send skill and command selections as input items. See [the AppWire protocol](https://evener.org/docs/reference/appwire.html).
