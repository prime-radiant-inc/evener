# Plugins

Install a plugin to add someone's skills, commands, hooks, delegate roles and MCP servers in one step, or make one to share your own.

**A plugin can run commands on your machine. Installing it means trusting its author.** Read it first. A [sandbox](sandboxing.md) limits what it can reach, and you should still trust it.

## Install from a marketplace

A marketplace is a catalog of plugins. Adding one installs nothing. A new setup already lists `claude-plugins-official` and `superpowers-marketplace`.

In the web app, open **Settings → Extensions → Plugins** and pick the host. Use **+ Add marketplace** if yours isn't listed, select a plugin and choose **Install**.

From a terminal, with real names for `OWNER/REPOSITORY`, `MARKETPLACE` and `PLUGIN`:

```bash
evener plugin marketplace add OWNER/REPOSITORY
evener plugin marketplace browse MARKETPLACE
evener plugin install PLUGIN@MARKETPLACE
```

Evener asks you to confirm trust. `--yes` skips that, so use it only for a source you've reviewed.

## Check what's on

A new install is enabled. The plugin's page in Settings lists its skills, commands, agents, hooks and MCP servers. To see what a new session will load:

```bash
evener plugin list --effective
```

Changes reach new sessions only.

## Turn off, upgrade or remove

```bash
evener plugin disable PLUGIN@MARKETPLACE
evener plugin enable PLUGIN@MARKETPLACE
evener plugin upgrade PLUGIN@MARKETPLACE
evener plugin remove PLUGIN@MARKETPLACE
```

The same controls are on the plugin's page. Disabling or removing doesn't change running sessions, but removing deletes the files, so end sessions that use it first.

**Auto-upgrade** is off. Turning it on means new code from that author runs without your review.

Old versions stay on disk after an upgrade so existing sessions keep working. Nothing cleans them up, so they take space over time.

If installing or loading fails, run `evener plugin doctor` or ask Evener about the warning.

## Load a local plugin

To try a plugin from a folder, without installing it, pass `--plugin-dir`, or add the folder under **Plugins → Directories**. With the [example checkout](getting-started.md#optional-disposable-exercise), from the `evener-docs` directory (`git clone --depth 1 https://github.com/prime-radiant-inc/evener.git evener-docs` if you deleted it):

```bash
evener --model provider/model --sandbox read-only --plugin-dir ./docs/examples/extensions/hello-plugin "/hello-plugin:hello world"
```

Expect a `hello-plugin startup hook ran` warning and a greeting. This calls your model provider, which may cost money.

## Share your own

Ask Evener:

> Make a plugin from my release-check skill so I can share it with my team.

A plugin is a folder with `.claude-plugin/plugin.json` and the parts beside it. Share the folder or a repository, or list it in a marketplace. Leave secrets out of it. When Evener installs or updates a copy of a plugin, a link to a file in the same repository can become a copy of that file, and other links are kept only when they resolve inside the plugin. Evener skips the rest and names them in a warning, on the command line or in the hub's log. When a marketplace folder on your machine lists a plugin by its local folder, Evener uses that folder in place, links and all.

## Add a delegate role

A role gives a delegate its own instructions and tool list. Ask Evener to add a `reviewer` role to your plugin that can only read and search. Then, in a new session:

> Delegate a review of the current change using the hello-plugin:reviewer role. Return its findings and what it didn't check.

Check that a delegate actually starts. A reply that only describes a review isn't proof. A role can't have more access than the session that starts it.

To point the reviewer to a file in your plugin, use `${CLAUDE_PLUGIN_ROOT}/references/checklist.md` in the body of `agents/reviewer.md`. When Evener loads the role, it replaces `${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` with that plugin's directory. Other variables stay literal.

## Bundled plugins

Two ship with Evener and load only when you name them:

| Plugin | What it does |
| --- | --- |
| `coordinator-workflow` | Delegate roles for coordinating implementation work |
| `evener-feedback` | Reports problems to the Evener repository on GitHub, including your build information. Needs Python 3 |

```bash
evener --enabled-plugins=evener-feedback --model provider/model "..."
```

## Share a plugin through a marketplace

Use a marketplace when you want teammates to find a plugin by name
and upgrade it later. For a single folder, you can also
[load a local plugin](#load-a-local-plugin).

1. Put your plugin in `plugins/release-check` inside a new directory.
   Give it a `.claude-plugin/plugin.json` with the name `release-check`
   and a version. Include the files it needs, and leave out secrets.
2. Beside `plugins`, create a second folder called `.claude-plugin`.
   Save this catalog as `marketplace.json` inside it.

```json
{
  "name": "team-tools",
  "owner": { "name": "Release team" },
  "plugins": [
    {
      "name": "release-check",
      "description": "Review the release checklist",
      "source": "./plugins/release-check"
    }
  ]
}
```

Write the whole relative path from the catalog root. Evener ignores
`metadata.pluginRoot` when locating a plugin. Use the same unique
name in the catalog and the plugin manifest. Keep it stable across
releases. If the name disappears,
upgrades by the old name fail.

Test the catalog in a separate account with no marketplace named
`team-tools`. Run these commands from the new directory after reviewing
both the catalog and the plugin. The last command installs the plugin
and enables it by default for new sessions in that account.

```bash
evener plugin marketplace add --yes "$PWD/"
evener plugin marketplace browse --json team-tools
evener plugin install --yes release-check@team-tools
```

Check `evener plugin list --json`. The installed path should lead
to the folder you just created. A local catalog uses that folder in
place, so changes affect anyone using it. To distribute revisions,
share the directory as a Git repository. Give teammates its reviewed
URL and the name `release-check@team-tools`. Each person can then
[install the plugin](#install-from-a-marketplace) on their
own host. Keep your account's plugin registry out of the repository.

<a id="package-format-reference"></a>

Layout, fields and every command are in the [plugin reference](../internal/bundled/skills/operating-evener/references/plugins.md).
