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

## Investigate a saved session

Use a trusted terminal on the session's host. If you lack access,
ask the operator to check. A sandbox can hide the registry and make
an installation list look empty.

1. Match the host account, `HOME`, and `XDG_CONFIG_HOME`.
   Check which store supplied the session. For the default store use
   `evener plugin doctor --json`. If `evener serve` used `--plugin-root`,
   use `evener doctor plugins --store-root PATH --json` with that absolute
   path. With sandboxing enabled, the config mask stays at the config
   root. Verify the session cannot read a custom store's private files.
   Even `read-only` allows reads outside the workspace on unmasked paths.
   Both commands probe writability with a temporary file in an
   existing store. Neither creates the store or runs its migrations.
   Read `level` and `check` on each finding.
   A successful command can return `FAIL` findings.
2. For a native session, use `evener doctor locate SESSION --json` and
   inspect only `config.plugin_dirs` in the file at `meta_path`.
   For a custom state root, use `evener doctor locate SESSION
   --state-dir PATH --json`. Keep paths private. A missing field or
   file gives no proof that a cached revision is safe to delete.
3. `evener plugin` targets the default store. Only if it matches,
   compare the saved directories with `installPath` in `evener plugin
   list --json`. Listing can finish a pending marketplace rename.
   Use the resulting marketplace name when referring to the plugin.
   Disabling a plugin changes its default for new sessions. It does
   not withdraw access from a session that already selected it.
4. If a plugin loads without its skills, check the launch environment
   for `EVENER_NO_USER_SKILLS=1`. It excludes plugin skills from the
   native session catalog even for `--plugin-dir`. The startup count
   can still include these skills. Check the session's skill list.
5. Check access to the exact directory, manifest, skill, and companion
   files. A missing source can produce both a skill diagnostic and a
   skipped-plugin warning. Keep the other plugins available. A fresh
   invocation of a known skill may find a replacement under the same
   cache key. Resuming a session does not search for a newer folder.
   A continuation that requires the old source cannot substitute one.

| Doctor check | What to do |
| --- | --- |
| `retained_cache_revision` | Leave it in place. A stopped session or delegate may need it. |
| `orphan_scan_skipped` | Read the lock error. Wait for a competing writer or check access and filesystem locking support, then rerun Doctor. |
| `marketplace_pending_rename` | For the default store, run `evener plugin marketplace list` when ready to migrate. Use the new name. |
| `install_path_inaccessible` or `install_path_not_directory` | Check mounts and permissions. Preserve anything at the path. Restore a missing local folder from its original source. |
| `version_mismatch` | Compare the manifest and registry. Local edits can explain the difference. An unchanged Git revision skips the upgrade even if the installed files changed. |
| `auto_upgrade_in_place` | Check the current catalog. A relative entry can switch from local files to Git. Review the new source before letting automatic upgrades run. |
| `component_invalid` | Inspect the named component. Disabling the plugin can help future launches. |

Before reinstalling, verify the CLI targets the correct store. Confirm
the catalog and plugin source with the user. A directory entry may have
moved or disappeared. Check that it still points to the intended files.
Record both switches. Reinstalling with `evener plugin install --yes
"PLUGIN@MARKETPLACE"` starts enabled with auto-upgrade off.
Check the new path and switches. Reinstallation may use another path.
Never promise it will repair a saved session.

`evener plugin gc --json` changes the store. The result lists removed
marketplace clones. An empty list can accompany cleanup of abandoned
staging or a store migration. Keep published revisions and the private
Git archive intact.
