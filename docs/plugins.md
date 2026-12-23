# Plugins

Use a plugin to package skills, commands, hooks, delegate roles and MCP servers so you can load them together, share them or install them from a marketplace. A plugin can run commands on your machine, so review it as code before you load it. For a single reusable prompt, a [skill or command](skills.md) is enough.

## Load a local plugin

You need Evener with a [working provider](getting-started.md) and the [example checkout](getting-started.md#optional-disposable-exercise). From the `evener-docs` directory on the session host, replacing `provider/model` with a model you have:

```bash
evener plugin list --effective --plugin-dir ./docs/examples/extensions/hello-plugin
evener --model provider/model --sandbox read-only --plugin-dir ./docs/examples/extensions/hello-plugin "/hello-plugin:hello world"
```

The first command lists what a session would load. Check that `hello-plugin` is there before you run the second. The second starts a session and runs the plugin's command with `world`: expect the `hello-plugin startup hook ran` warning and a greeting to `world`. It makes a real provider call and may incur charges. The read-only sandbox does not remove the need to trust the plugin.

To write your own, create this layout. The [example files](examples/extensions/README.md) are copyable.

```text
hello-plugin/
  .claude-plugin/plugin.json
  commands/hello.md
  hooks/hooks.json
  agents/reviewer.md
```

The manifest needs a name:

```json
{"name":"hello-plugin","version":"0.1.0","description":"A local extension example"}
```

`commands/hello.md` contains:

```markdown
---
description: Greet the named person.
argument-hint: name
---
Greet $ARGUMENTS in one sentence. Do not use tools.
```

`--plugin-dir` is repeatable, and you can set `plugin_dirs` in configuration instead. Start a new session after you change a plugin. Running sessions keep what they loaded, so end them before deleting its files.

## Install from a marketplace

A marketplace is a catalog of plugins. Adding one installs nothing. A new plugin store starts with two, `claude-plugins-official` (`anthropics/claude-plugins-official`) and `superpowers-marketplace` (`obra/superpowers-marketplace`); each is cloned the first time you browse or install from it. Removing one is permanent: Evener does not add it back.

Replace `OWNER/REPOSITORY`, `MARKETPLACE` and `PLUGIN` with real values. Put options before positional arguments.

```bash
evener plugin marketplace add --yes OWNER/REPOSITORY
evener plugin marketplace browse MARKETPLACE
evener plugin install --yes PLUGIN@MARKETPLACE
evener plugin list
evener plugin list --effective
```

`--yes` confirms trust without asking. Do not use it for a source you have not reviewed.

A source can be a repository URL, `owner/repo` or a local path. For the first two, `--ref BRANCH_OR_TAG` picks a branch (followed on refresh) or a tag (fixed). Give the bare name; `refs/heads/main` is rejected. `--replace` changes the source of a marketplace that is already registered under the same name.

A plugin is enabled when installed, with auto-upgrade off. It can be installed but disabled, so check `plugin list --effective` to see what a launch will load.

```bash
evener plugin disable PLUGIN@MARKETPLACE
evener plugin enable PLUGIN@MARKETPLACE
evener plugin upgrade PLUGIN@MARKETPLACE
evener plugin remove PLUGIN@MARKETPLACE
```

Disabling changes the default; removing uninstalls. Neither changes running sessions. A launch can name the plugins it wants (`--enabled-plugins`), including ones that are off by default; naming none loads none.

Explicit directories load before installed plugins, and when two share a name the first wins. A broken plugin produces a warning without blocking the others. Run `evener plugin doctor` if installing or loading fails.

Upgrades keep the old revisions on disk so that existing sessions, including stopped ones, keep working. Nothing removes them automatically, so they take up space over time; `evener plugin gc` only removes leftover marketplace clones. Explicitly removing a plugin or marketplace does delete it. Plugin data lives under `$XDG_CONFIG_HOME/evener/plugins/` (default `~/.config/evener/plugins/`); change it through the CLI.

Installed marketplace plugins are copied without their `.git` directories. Your own skill and plugin directories are left as they are.

## Manage plugins in Settings

In the web app, open **Settings → Extensions → Plugins** and pick the host.

- **Plugins (N)** lists plugins by marketplace, with a search box. **+ Add marketplace** takes a repository URL, `owner/repo` or local path, plus an optional branch or tag. **Manage** on a marketplace header renames or edits it, and offers **Refresh** and **Remove**. Plugins you installed stay listed after their marketplace is removed.
- Select a plugin for its details. A catalog entry has **Install**. An installed plugin shows its skills, commands, agents, hooks and MCP servers, with **Enabled by default**, **Auto-upgrade**, **Upgrade** and **Remove**.
- **Directories** edits the host's `plugin_dirs`.

## Bundled plugins

Evener includes two optional plugins. They load only when you name them, for example `--enabled-plugins=evener-feedback`.

| Plugin | Purpose |
| --- | --- |
| `coordinator-workflow` | Coordinator-oriented orchestration and implementation delegate roles. |
| `evener-feedback` | The `evener-feedback:reporting-feedback` skill, for reporting problems to `prime-radiant-inc/evener`. Its Python 3 helper searches existing issues and recent merged PRs, adds a +1 to an open duplicate, checks for a newer build and attaches your build information to what it posts. |

```bash
evener --enabled-plugins=evener-feedback --model provider/model "..."
```

## Maintain installed plugins

| Command | Purpose |
| --- | --- |
| `evener plugin marketplace list [--json]` | List registered marketplaces (optionally as JSON). |
| `evener plugin marketplace browse [--json] MARKETPLACE` | Browse a marketplace catalog (optionally as JSON). |
| `evener plugin marketplace refresh MARKETPLACE` | Refresh the catalog before browsing new entries. |
| `evener plugin list [--effective] [--json]` | Inspect installed state or effective launch selection (optionally as JSON). |
| `evener plugin upgrade --all` | Explicitly upgrade all installed plugins, regardless of auto-upgrade opt-in. |
| `evener plugin auto-upgrade PLUGIN@MARKETPLACE` | Opt a plugin into automatic upgrades. Review the source before allowing future code updates. |
| `evener plugin auto-upgrade --off PLUGIN@MARKETPLACE` | Disable that opt-in. |
| `evener plugin check-now [--json]` | Run one upgrade pass for opted-in plugins (optionally as JSON). |
| `evener plugin doctor [--json]` | Diagnose the store without repairing it (optionally as JSON). |
| `evener plugin gc [--json]` | Remove leftover marketplace clones without deleting published plugin revisions (optionally as JSON). |

## Package format reference

| Component | Location and behavior |
| --- | --- |
| Manifest | `.claude-plugin/plugin.json`, falling back to `.codex-plugin/plugin.json` only when the first is absent. A malformed first manifest does not fall back. |
| Name | Required, lowercase alphanumeric words separated by single hyphens. No leading or trailing hyphen. |
| Descriptive metadata | `version`, `description`, `author`, `homepage`, `repository`, `license`, `keywords`. |
| Skills | `skills/<directory>/SKILL.md`, catalog name `plugin:skill`. See [skill format](skills.md#skills). |
| Commands | `commands/*.md`, catalog name `plugin:command`. Manifest `commands` can add configured paths. See [command expansion](skills.md#plugin-commands). |
| Agent roles | `agents/*.md`, catalog name `plugin:agent`. Manifest `agents` can add configured paths. |
| Hooks | Manifest path or inline `hooks`, otherwise `hooks/hooks.json`. See [hook discovery](hooks.md#how-evener-discovers-your-hooks). |
| MCP | `.mcp.json` plus inline manifest `mcpServers`, with inline entries overriding file entries. See [MCP](mcp.md). |

`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` are expanded where the component supports them. Evener does not implement every manifest field, and behaviour from another agent's plugin system may not carry over.

## Add a delegate role

Create `agents/reviewer.md` inside your plugin:

```markdown
---
name: reviewer
description: Review a change without editing it.
tools: [Read, Grep, Glob]
---
Inspect the requested change. Report defects with file locations and evidence.
Do not edit files. Report what you could not verify.
```

Load the plugin and start a new session. Ask the agent:

```text
Delegate a review of the current change using the hello-plugin:reviewer role.
Return the delegate's findings and what it did not check.
```

Send this to the agent in a session that can delegate. Check that a delegate starts with that role and returns a report; a reply that only describes a review is not proof. See [job control](internals/job-control.md).

Roles require `name` and `description`; the Markdown body supplies instructions.
Optional `model` (default `"inherit"`), `color` (default `"blue"`), `tools`,
`skills`, and `tasks` metadata describe the role. `tools` accepts a list of
strings (`[Read, Grep]`), a comma-separated string (`Read, Grep`), a single tool
name (`Read`), or the scalar `all`. Use `tools: all` for every tool available to
the child. A bare `*`, `all` or `*` inside a list, and non-string entries are rejected. Claude-style tool names map to
Evener names. Tool selection cannot expand the parent's effective policy.
`skills` accepts a list of strings or a comma-separated string naming skills to
preload; preloaded skills stay in the delegate's prompt for as long as it lives. `tasks` accepts a list of default workflow
task template objects (supporting `title`, `prompt`, and optional
`reasoning_effort`, `type`, and `insert` fields).

Edit or remove the role file and start a new session. Delegates already created keep their role.
