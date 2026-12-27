# Plugin reference

Plugin layout, commands, and roles. [Plugins](https://evener.org/docs/plugins.html) is the short guide for people.

A plugin can run commands on the user's machine. Installing one, or turning on auto-upgrade, is the user's decision.

## Manage a plugin on the user's behalf

Work on the host that will load the plugin. Use the same account,
config root, and CLI as the hub. Identify the marketplace and plugin
separately. Evener keeps an installation registry. A folder named
after the plugin under `.evener/plugins` does not install it.

1. Run `evener plugin marketplace list --json` and
   `evener plugin list --json`. Check the registered sources
   and installed paths. For the default CLI selection, use
   `evener plugin list --effective --json`. Repeat any `--plugin-dir`
   flags there. Check session overrides separately. For a web
   launch, inspect the plugin selection in the new session form.
2. To register a missing marketplace, show the user the source.
   With their approval, run `evener plugin marketplace add --yes SOURCE`.
   Use `evener plugin marketplace browse --json MARKETPLACE` to
   find the entry. If it is missing, report what the catalog lists.
   For fetch failures, report the host and error without credentials.
3. Review the plugin's source and what can run on load. For a local
   project, a reviewed `--plugin-dir` can serve one launch. Check for an
   existing installation. Reinstalling can reset the user's switches.
   Once the user approves the installation, run
   `evener plugin install --yes PLUGIN@MARKETPLACE`. Leave credential
   setup to the user.
4. Before an upgrade, refresh the relevant catalog and review any
   change of source. Use `evener plugin upgrade PLUGIN@MARKETPLACE`
   for one target. Reserve `upgrade --all` for a request covering
   all upgradable installations, including those with automatic
   upgrades off.
5. Before removal, confirm the pair and check for sessions that
   still need its files. Consider disabling it for new sessions.
   Use `evener plugin remove PLUGIN@MARKETPLACE` for removal. Leave
   the registry and cache to Evener.
6. List again. Report the path, version, revision, enabled state,
   and automatic upgrade choice when available. Verify the intended
   selection in a new session. For load failures, run
   `evener plugin doctor` on the same host.

### Check an automatic upgrade

Check `enabled` and `autoUpgrade` independently. To stop unattended
upgrades for one plugin, use `evener plugin auto-upgrade --off
PLUGIN@MARKETPLACE`. Disabling its default selection does not stop
updates. Editing a source can redirect later upgrades.

The hub uses `plugin_auto_upgrade` and `plugin_auto_upgrade_interval`
in `hub.toml`. With the defaults it refreshes all marketplaces at
startup and every 12 hours, then upgrades eligible installations.
A plugin used in place already reflects changes to its files.

- To check for updates in the web app, open plugin settings.
  This can contact Git hosts. A missing update flag can mean a failed
  lookup.
- To run the CLI upgrade pass for all opted-in plugins, use
  `evener plugin check-now --json`. This can change installed code.
  It skips the hub's initial catalog refresh. Check both `updated`
  and `error` even on exit code zero.
- AppWire `evener/plugin/checkNow` includes the refresh. Check
  `updated` and `errors`, which can both be present. After a lost
  response, reread installations before retrying.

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
