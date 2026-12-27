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

- A leading `/name args` in a plain user message can activate an
  available skill. Commands take precedence. Choose the skill row
  explicitly to request a skill with the same name.
- Use `use_skill` when the skill's description fits the task and
  the session allows model invocation.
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

Put `<name>.md` directly under `.evener/commands/` in the project
or `$XDG_CONFIG_HOME/evener/commands/` for the user. The latter
defaults to `~/.config/evener/commands/`. Use a nonempty name
without whitespace or a colon. The filename sets the name.
Optional YAML can supply `description` and `argument-hint`.
`model` and `allowed-tools` do not change the session's model or
permissions.

```markdown
---
description: Summarize a requested change.
argument-hint: change to summarize
---
Summarize this change: $ARGUMENTS
State the evidence and anything not verified. Do not edit files.
```

### Run a command

1. Check the source before invoking it. In a Git checkout the nearest
   valid project definition between the root and working directory
   wins. Outside Git, check the working directory. Next comes the user
   file. `EVENER_NO_USER_SKILLS=1` skips user commands but leaves
   project commands in place.
2. To pass arguments, send a new plain user message beginning with
   `/name args`. Omit structured skill and command selections. In the
   web composer, dismiss completion with Escape. A selected command
   gets empty arguments even if prose follows its chip.
3. Verify the exact `plugin:name` key before typing `/plugin:name`.
   If a typed name has no exact match, even a name with a colon can
   match a plugin command by suffix. Multiple matches produce an
   ambiguity error. A command chip requires an exact match.
   A typed command also takes
   priority over a skill. An unknown slash name can reach the model
   as ordinary text. A reply alone proves nothing about expansion.
4. Check the expanded input. In a one-shot run, `--verbose` writes
   event JSON to stderr. Inspect the `USER_INPUT` event locally.
   Protect the log like the prompt.

Start delegate assignments with prose. A leading slash in a new or
restarted delegate's brief can invoke a command in the child session.

`$ARGUMENTS` inserts the trimmed argument string, including quotes.
`$1` through `$9` use words split with simple shell quoting. Missing
positions become empty. For `/review "parser test" docs`, `$1` is
`parser test`. Position substitution happens after `$ARGUMENTS`, so
an argument containing `$1` can change when inserted there.

| Template source | `` !`cmd` `` | `@file` |
| --- | --- | --- |
| Project or user | Stays as text | Stays as text |
| Plugin | Runs in the session environment | Can include a file beneath the working directory |

Evener warns about complete shell spans in a project or user command.
Argument substitution cannot introduce an executable directive.
The model can still act on the resulting text. Check plugin commands
with `use_skill(skill_name="operating-evener", doc="references/plugins.md")`
before relying on their output. Keep secrets out of all inputs.

Use distinct names for built-ins, commands, and skills. The session
composer handles built-ins such as `/status` and `/model`. The launcher
reserves `/goal`, `/model`, and `/reasoning-effort`.

## Clients

Programs that drive Evener over AppWire send skill and command selections as input items. See [the AppWire protocol](https://evener.org/docs/reference/appwire.html).
