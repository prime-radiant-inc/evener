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
| `disable-model-invocation` | No | `false` | `true` hides it from the model catalog and blocks fresh model invocation |
| `user-invocable` | No | `true` | `false` blocks user invocation and hides it from the `/` menu |
| `allowed-tools` | No | | A string or list. Kept but not enforced: it neither grants nor restricts tools |

The two switches must be real YAML booleans. A quoted `"true"` or `yes` makes the skill unavailable, and Evener reports which field is wrong. Other behavioral fields such as `context: fork` are reported and ignored.

Use a quoted description when the value includes a colon and a
space. Evener can recover a single plain line after a YAML
failure if quoting that value repairs the whole mapping.
It leaves the source alone. It can also recover a missing
opening `---` when a leading mapping has a name, a description,
and a closing delimiter. A byte order mark and Windows line
endings are fine. Recovery leaves the invocation controls intact.

The body is delivered as written. Evener does no argument substitution, shell execution, or file inclusion in a skill.

## Where Evener looks

Later locations win over earlier ones when two skills share a name:

1. Skills bundled with Evener.
2. `~/.agents/skills/`.
3. `$XDG_CONFIG_HOME/evener/skills/` (default `~/.config/evener/skills/`).
4. Each directory from the repository root down to the working directory: `.agents/skills/`, then `skills/`. Outside a repository, only the working directory.
5. Directories in the `skills_dirs` setting or `--skills-dir`, in order.
6. Plugin skills, named `plugin:skill`. A bare suffix can resolve when there is no exact winner and one plugin matches. Use the full name for a selection.

`.claude/skills/` is not scanned. Only immediate subdirectories of each location are read. Symlinked directories and `SKILL.md` files work, including links that point outside the location. Evener reports a broken link to a skill directory and keeps scanning. If a `SKILL.md` link points to a missing file, Evener skips it silently.

If the winning file for a name is invalid, the name is unavailable; Evener does not fall back to a lower one. A collision is reported the first time the name is used. **Settings → Extensions → Skill directories** shows this order for a host and edits `skills_dirs`. In native sessions, `EVENER_NO_USER_SKILLS=1` skips locations 2, 3, and 6, including skills in `--plugin-dir`, and skips user-global commands. It keeps `--skills-dir`. Plugin hooks can still run.

A new or renamed skill appears in a new session. Edits to a body apply the next time the skill loads. Deleting a skill does not remove instructions already in a conversation.

## Checking a skill

- Check the session's startup warnings and the winning source on
  its host. Resolve a broken directory link before changing the
  skill. Recheck the exact declared name and start a new session.
  A readable link gives no extra access to companion files.
- For `disable-model-invocation: true`, inspect the file. A fresh
  model call cannot test it. If user invocation is allowed, ask
  the user to select the skill. Authorization from a previous
  user activation applies only to that name and source.
- Look for a new activation event. In ordinary CLI output it
  reads `[skill] activated <name>`. In a native session an
  unchanged repeat can succeed without a new event.
- After resume, use `read_transcript` with `format: "jsonl"`
  when available. For direct inspection on the session's host,
  read `<stateDir>/sessions/<sessionID>.transcript.jsonl`.
  In `entry` records, match `invocation_id` in
  `turn.skill_state.outcomes`. If its `error_code` is
  `policy_denied`, check which tools the session still offers.
  An older copy of the instructions can remain visible.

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

Check which tools the session actually serves. Some tools can
require a call through `run_code`. The table describes the
built-in winners and the model's initial catalog. The slash menu
also requires `user-invocable: true`.

| Skill | Session requirement | When the model can learn about it |
| --- | --- | --- |
| `building-html-apps` | `display_html` | Initial catalog |
| `building-js-workbenches` | No tool requirement | Initial catalog |
| `doctoring-evener` | No tool requirement | Initial catalog |
| `operating-evener` | No tool requirement | Initial catalog |
| `gardening-memory` | Memory enabled and bound, with read, write, edit, and delete tools | Initial catalog |
| `reading-transcripts` | `read_transcript` or `find_session_transcripts` | Selected truncations or artifact results when `read_transcript` is available |
| `running-jobs` | `delegate`, `job_watch`, or `job_list` | Starting a delegate or a background job |
| `using-code-mode` | `run_code` | A failed cell |
| `using-worktrees` | Full `manage_worktree` | A worktree call |
| `writing-code-workflows` | `run_code` | A cell with recorded agent calls |

The last five guides can load automatically after a native
tool round. You can request an available guide earlier with
`use_skill`. Full ACP's tools-only host skips automatic guides.
It reports each successful explicit activation, even on repeat.
A project, user, or extra-directory winner replaces the bundled
guide and follows ordinary discovery. The tool requirements above
still apply by name except for the two Code Mode guides.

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
