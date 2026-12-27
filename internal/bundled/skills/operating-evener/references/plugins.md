# Plugin reference

Plugin layout, commands, and roles. [Plugins](https://evener.org/docs/plugins.html) is the short guide for people.

A plugin can run commands on the user's machine. Installing one, or turning on auto-upgrade, is the user's decision.

## Layout

```text
hello-plugin/
  .claude-plugin/plugin.json
  commands/hello.md
  skills/<directory>/SKILL.md
  hooks/hooks.json
  agents/reviewer.md
  .mcp.json
```

```json
{"name":"hello-plugin","version":"0.1.0","description":"A local extension example"}
```

| Component | Location and behavior |
| --- | --- |
| Manifest | `.claude-plugin/plugin.json`, falling back to `.codex-plugin/plugin.json` only when the first is absent. A malformed first manifest does not fall back |
| Name | Required: lowercase letters and digits, words separated by single hyphens |
| Descriptive fields | `version`, `description`, `author`, `homepage`, `repository`, `license`, `keywords` |
| Skills | `skills/<directory>/SKILL.md`, named `plugin:skill` |
| Commands | `commands/*.md`, named `plugin:command`. Manifest `commands` can add paths |
| Agent roles | `agents/*.md`, named `plugin:agent`. Manifest `agents` can add paths |
| Hooks | Manifest `hooks` (a path or an inline object), otherwise `hooks/hooks.json` |
| MCP servers | `.mcp.json` plus manifest `mcpServers`; manifest entries win. Named `plugin_<plugin>_<server>` |

`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` expand where a component supports them. Evener does not implement every manifest field, and behavior from another agent's plugin system may not carry over. A broken component or plugin produces a warning without blocking the others.

Formats for the parts: `use_skill(skill_name="operating-evener", doc="references/skills.md")`, `doc="references/hooks.md"`, and `doc="references/mcp.md"`.

## Commands in plugins

A plugin command differs from a project command: it substitutes arguments, runs `` !`cmd` `` spans in the session environment with the session's permissions (10 second timeout), and inlines `@file` references. An `@file` path is relative to the working directory and must resolve inside it.

Run one as `/plugin:name`. The bare `/name` works when no project or user command and no other plugin has that name.

## Delegate roles

`agents/reviewer.md`:

```markdown
---
name: reviewer
description: Review a change without editing it.
tools: [Read, Grep, Glob]
---
Inspect the requested change. Report defects with file locations and evidence.
Do not edit files. Report what you could not verify.
```

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `name` | Yes | | Role name |
| `description` | Yes | | When to delegate to it |
| `model` | No | `"inherit"` | Preferred delegate model. Can select another provider |
| `color` | No | `"blue"` | Display color |
| `tools` | No | | A list (`[Read, Grep]`), a comma-separated string, one tool name, or `all` |
| `skills` | No | | Skill names as a list or comma-separated string. The child checks availability |
| `tasks` | No | | List of templates with `title`, `prompt`, and optional `reasoning_effort`, `type`, or `insert` |

Use a unique name and a nonempty body. A later file can overwrite
a role of the same name. Put the instructions in the body.
`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` expand to the plugin
directory there. Name plugin roles as `plugin:role` except for
`coordinator-workflow`, which exposes bare role names. Use the names
offered by the session's `delegate` tool.

- `tools: all` requests the full set the child may use. A list
  containing `all` or `*` fails, as does scalar `*`. An empty list
  leaves the default policy in force. Use an explicit nonempty list
  to narrow the role. Claude names like `Read` map to Evener tools.
  A role can also receive tools to manage tasks, use skills, and
  watch its own jobs. Check the role summary under `agent_type`
  when available. The `tools` in a launch result give the initial
  ceiling. Parent policy, delegation allowance, and sandbox limits
  still apply.
- Use catalog names for `skills`. A parent can skip a missing skill.
  When building a new prompt, a leaf omits `using-worktrees` because
  it lacks `manage_worktree`. Delegates omit `gardening-memory`
  because they cannot save memory. On restore, check the actual
  prompt. It can retain old instructions even after the preload
  disappears from the inventory.
- In a private task store, `insert: parent_tasks` marks where to put
  the caller's `task_list`. Without a marker the tasks follow the
  role's templates. Give the marker a title and prompt of its own.
  It becomes an ordinary task when the caller supplies no tasks.
  A delegate sharing the parent's task store rejects a nonempty
  `task_list`.

### Check where the delegate will run

Read `model` before delegating sensitive work. Check the user's
permitted providers, accounts, and budget. A role can switch instances
even when it gives only a model ID. That instance can receive the
task and context. A caller's explicit model cannot force an override
of a usable role preference. Avoid the role if the destination is
uncertain and the task must stay on a particular provider.

1. A usable role model wins. For a bare ID the registry picks one
   candidate. It prefers the current instance and looks for a ranked
   alternative only if the current instance has no match. If the
   candidate fails its check, go to step 2. A qualified `instance/model`
   can select another instance. A slash can also
   belong to the current instance's own model ID. Don't assume
   `sonnet`, `opus`, or `haiku` maps to a particular model.
2. For `inherit`, a missing preference, or a rejected preference,
   Evener tries the caller's `model` if supplied. Resolution errors
   here stop the launch. Otherwise the delegate inherits the parent's
   model. `fork_context` requires the same instance and model as the
   parent.
3. Check the parent's `model_fallbacks` before launch, even with
   `inherit` or `fork_context`. A failure during a model call can send
   the request and history to another configured instance.
4. Check `model` and `warnings` in the `delegate` result when present.
   The model names the selected primary. The warning text identifies
   a rejected preference and its replacement. The separate diagnostic
   event has the title `plugin agent model unavailable`. Check the
   actual provider attempts if the destination matters.
5. A saved delegate records its model choice, role prompt, and
   prepared skills. Start a new delegate in a new session
   to test changes to the role file.

To check a role, start a new session and ask for a delegate with the `hello-plugin:reviewer` role. A reply that only describes a review is not evidence that the delegate ran.

## Loading a local plugin

```sh
evener plugin list --effective --plugin-dir ./hello-plugin
evener --model provider/model --plugin-dir ./hello-plugin "/hello-plugin:hello world"
```

`--plugin-dir` is repeatable, and the `plugin_dirs` setting does the same. Plugin changes reach new sessions only. Running sessions keep what they loaded, so they should end before the plugin's files are deleted.

## Marketplaces and installed plugins

Put options before positional arguments.

| Command | Purpose |
| --- | --- |
| `evener plugin marketplace add [--yes] [--ref REF] [--replace] SOURCE` | Register a marketplace. SOURCE is a repository URL, `owner/repo`, or a local path |
| `evener plugin marketplace list [--json]` | List marketplaces |
| `evener plugin marketplace browse [--json] MARKETPLACE` | Browse its catalog |
| `evener plugin marketplace refresh MARKETPLACE` | Refresh the catalog |
| `evener plugin marketplace remove MARKETPLACE` | Remove it |
| `evener plugin install [--yes] PLUGIN@MARKETPLACE` | Install; enabled by default, auto-upgrade off |
| `evener plugin list [--effective] [--json]` | Installed state, or what a launch would load |
| `evener plugin enable` / `disable PLUGIN@MARKETPLACE` | Change the default |
| `evener plugin upgrade PLUGIN@MARKETPLACE`, or `upgrade --all` | Upgrade one, or every installed plugin |
| `evener plugin auto-upgrade [--off] PLUGIN@MARKETPLACE` | Opt in or out of automatic upgrades |
| `evener plugin check-now [--json]` | Run one upgrade pass for opted-in plugins |
| `evener plugin remove PLUGIN@MARKETPLACE` | Uninstall |
| `evener plugin doctor [--json]` | Diagnose the plugin store without changing it |
| `evener plugin gc [--json]` | Remove leftover marketplace clones |

`--yes` skips the trust confirmation, so leave it off unless the user has reviewed the source. `--ref` takes a bare branch (followed on refresh) or tag (fixed) name; `refs/heads/main` is rejected.

A new plugin store starts with two marketplaces, `claude-plugins-official` (`anthropics/claude-plugins-official`) and `superpowers-marketplace` (`obra/superpowers-marketplace`), each cloned on first browse or install. A removed one is not added back.

`--enabled-plugins a,b` selects the plugins for one launch, including ones that are off by default; an empty value loads none. Explicit directories load before installed plugins, and when two share a name the first wins.

Upgrades keep old revisions on disk so existing sessions keep working. Nothing removes them automatically, and `gc` does not either. Removing a plugin or marketplace does delete it. The store is under `$XDG_CONFIG_HOME/evener/plugins/` (default `~/.config/evener/plugins/`); change it through the CLI.

## Bundled plugins

Both load only when named, for example `--enabled-plugins=evener-feedback`.

| Plugin | Purpose |
| --- | --- |
| `coordinator-workflow` | Coordinator and implementation delegate roles |
| `evener-feedback` | The `evener-feedback:reporting-feedback` skill, which reports problems to `prime-radiant-inc/evener`. Its Python 3 helper searches issues and recent merged PRs, adds a +1 to an open duplicate, checks for a newer build, and attaches build information to what it posts |
