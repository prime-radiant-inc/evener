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
| `model` | No | `"inherit"` | Model for the delegate |
| `color` | No | `"blue"` | Display color |
| `tools` | No | | A list (`[Read, Grep]`), a comma-separated string, one tool name, or `all` |
| `skills` | No | | Skills to preload, as a list or comma-separated string; they stay in the delegate's prompt for its life |
| `tasks` | No | | Default workflow tasks: `title`, `prompt`, optional `reasoning_effort`, `type`, `insert` |

The body is the role's instructions. In `tools`, `all` works only on its own (not inside a list), a bare `*` is rejected, and Claude-style tool names map to Evener names. A role cannot give a delegate more than its parent may use. Delegates already created keep their role after an edit.

To check a role, start a new session and ask for a delegate with the `hello-plugin:reviewer` role. A reply that only describes a review is not evidence that the delegate ran.

## Loading a local plugin

Use a reviewed local plugin. Inspect it first. The second command
starts a session and may run hooks and incur charges. Confirm that
this is the user's intent and supply a configured model.

```sh
evener plugin list --effective --plugin-dir "$PWD/hello-plugin"
evener --model provider/model --sandbox read-only --plugin-dir "$PWD/hello-plugin" --enabled-plugins=hello-plugin "/hello-plugin:hello world"
```

Give `--plugin-dir` an absolute path. The CLI can save a relative path
as given. Resuming from a different working directory could then load
another plugin. Repeat `--plugin-dir` for additional roots. For hub launches,
`plugin_dirs` adds roots from approved launch settings. A directory
adds a candidate. To load just that plugin, also select its name.
Keep files needed by running and saved sessions.

## Choose plugins for one native session

Identify the plugins the user wants to run. A plugin can start hooks and
servers even if the user only asks for a skill. Keep a one-session
choice out of Settings and TOML.

1. Check the host and working directory. Use the manifest name,
   e.g. `hello-plugin`. A marketplace key such as `hello-plugin@demo`
   identifies an installation. It isn't a launch name.
2. For a direct command, inspect `evener plugin list --effective
   --json` with the same `--plugin-dir` arguments. This lists the
   default selection. Also read `evener plugin list --json` and the
   manifests under the reported `installPath` values. Even a disabled
   installation can take precedence over a requested bundle. For the
   hub, call `evener/plugin/preview` on the target host with the
   intended `cwd` and `launchOverrides`. Preview can write to the
   plugin store. Check the sources and diagnostics.
3. Leave the selection out for defaults. Otherwise supply every name
   to keep. The first loadable copy of each name wins. Check for an
   explicit directory shadowing an installed or bundled plugin.
   A selection never pins the source or version.
4. If preview returns `selectionErrors`, restore the missing plugin
   or agree on a revised list. Never silently drop a name, load all,
   or enable the plugin globally. Retry the preview after any change.
5. For a direct run, look for `[plugin] loaded` on stderr. With
   `--verbose`, check the `name` and `dir` in `PLUGIN_LOADED` events
   instead. Keep those logs private. For a hub session, check
   `thread.evener.diagnostics` from a live `thread/read`. Look at
   `plugins`, `commands`, and `skills`. A missing inventory leaves
   the result unverified. A plugin can load with one component
   missing. Check the session warnings.

| Intent | CLI | AppWire `launchOverrides` |
| --- | --- | --- |
| Use defaults | omit `--enabled-plugins` | omit `enabledPlugins` |
| No plugins | `--enabled-plugins=` | `"enabledPlugins":[]` |
| Only two named plugins | `--enabled-plugins=one,two` | `"enabledPlugins":["one","two"]` |

Repeat flags append names. An empty flag after a name leaves that
name in the list. Use lowercase ASCII letters and digits, with
single hyphens between words. Avoid spaces and duplicate names.
A named plugin can load even if disabled by default. These choices
leave independent skill directories, commands, and MCP servers alone.

On `--resume` or `--resume-last`, omit the flag. Evener reads the
saved plugin directories again. Warn the user if files moved or
changed. To choose again with earlier context, use `--resume-with`.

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
