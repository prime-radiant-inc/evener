# Plugins

Install a plugin to add someone's skills, commands, hooks, delegate roles and MCP servers in one step, or make one to share your own.

**A plugin can run commands on your machine. Review its code before you install it.**
Check its commands, hooks, and server settings even when you plan
to use a [sandbox](sandboxing.md).

## Install from a marketplace

A marketplace lists plugins. A new store includes
`claude-plugins-official` and `superpowers-marketplace`. Adding a
marketplace installs nothing. The hub's startup refresh, a manual
refresh, browsing, filtering, or installing can fetch a catalog
on the selected host.

1. Open **Settings → Extensions → Plugins**. Choose the host where
   you'll run the session. The number beside **Plugins** counts
   installed plugins, including ones you've turned off.
2. If you need another source, choose **+ Add marketplace** above
   the list. Enter a Git URL, GitHub `owner/repo`, or an absolute
   path to a marketplace on that host. For Git, you can specify a branch or
   tag. Leave the name blank to use the catalog's name. Choose **Add**.
3. Expand the catalog under the marketplace or filter by name,
   description, or category. Installed plugins appear above the
   catalog. Open the entry. **Source** identifies the marketplace.
   A plugin can come from a different repository. Check the entry
   and its code [before you install](#review-the-plugin-source).
4. Choose **Install** and confirm the plugin and marketplace. The same
   panel now shows the installed plugin's controls. [Verify the
   installed revision](#verify-the-installed-revision) before starting
   a session.

## Review the plugin source

For a web install, run these checks on the selected host under the
account that runs its hub. Match the hub's `HOME` and `XDG_CONFIG_HOME`.
Two accounts can register different catalogs under the same name.
If you cannot access that store, ask its operator to verify the source
before you install.

For a new marketplace, replace `OWNER/REPOSITORY` with a
repository you've reviewed. Skip the first command for a registered
marketplace. For a local marketplace, use an absolute path. If
the folder sits directly under `/`, add a trailing slash, as in
`/plugins/`. This keeps the CLI from reading it as GitHub shorthand.
Use the registered name from the list for `MARKETPLACE`.

```bash
evener plugin marketplace add --yes OWNER/REPOSITORY
evener plugin marketplace list --json
```

For a web install, compare the marketplace heading with the list's
`source`. Match the address, subdirectory, and any branch, tag, or
commit pin. Open **Manage** to check **Install location** after a
fetch. Stop if the entries differ. Keep the output private since URLs
may include credentials.

```bash
evener plugin marketplace browse --json MARKETPLACE
evener plugin marketplace list --json
evener plugin list --json
```

Find the first exact name match under `plugins` in the browse result.
Evener uses it even if another row has the same name. Inspect its
`source`, including any repository, subdirectory, branch, tag, or
commit. Review the files and any commands, hooks, or servers declared
in the entry itself. For a separate Git repository, record the full
commit ID you inspected. A branch can advance before Evener fetches it.

If `source.rel` is true, use the marketplace list **after** browsing.
The first browse can fetch the checkout. Start at that marketplace's
`installLocation`. For a `git-subdir` marketplace, append the
marketplace's `source.path` first. That gives you the catalog root.
Read the plugin's `source.path` from there, even when it begins with
`/`. An omitted path means the root itself. For a catalog in `tools`
and a plugin at `./format`, inspect `tools/format` in that checkout.
For a Git checkout, save the plugin directory's tree ID during review.
For this example, run `git rev-parse HEAD:tools/format` at the root of
the reviewed checkout. An automatic refresh can change that checkout
before installation. Check where links and `..` lead. A local catalog
can point outside its directory.

Keep a private copy of the files you reviewed, including linked files
and the catalog declarations that supply a missing manifest. A change
outside the plugin directory can leave its tree ID unchanged.

For a `directory` source without `rel: true`, insist on an absolute
path. The hub and CLI can resolve a relative path to different folders.
Use an absolute path for a local marketplace registration too.

For an installed copy in the cache, [upgrade it](#turn-off-upgrade-or-remove)
to keep your switches. If the catalog now points to a local folder,
compare that folder with `installPath` in the plugin list. An upgrade
can report success and leave the path unchanged. To switch to the
new folder, record your settings, reinstall, check `installPath`, and
restore your settings. Reinstalling enables the plugin and turns off
automatic upgrades.

To install, replace `PLUGIN` with the catalog name of the plugin.
Both `add` and `install` require `--yes`. Without it, the command
prints a warning and stops.

```bash
evener plugin install --yes PLUGIN@MARKETPLACE
```

### Verify the installed revision

After installing or upgrading, run `evener plugin list --json` on the
same host. Find the plugin and marketplace together. Compare the
installed files at `installPath` with the code you reviewed.

| Source | What to compare with `gitCommitSha` |
| --- | --- |
| Separate Git repository, including a subdirectory | The full commit ID you reviewed |
| Relative path in a fetched marketplace | The tree ID you saved during review |
| Local folder used in place | This field is empty. Check the path and current files |

Even on a match, check the selected source and load warnings. The
web preview shows the marketplace or directory. Evener resolves
the selection again at launch. If an upgrade could have intervened,
check `installPath`, `gitCommitSha`, and the files again on the target
host. The displayed version can stay the same.

For CLI defaults, run
`evener plugin list --effective --json` with the same `--plugin-dir`
flags and check any session overrides. The first copy that loads
wins by manifest name. Evener tries explicit directories first. If
one overrides the installation, review it or remove the override
before launching.

If you lack the original files or find a difference, review the
installed copy directly before using it. To keep it out of a new
session, disable it by default and
exclude it from **New session** and `--enabled-plugins` selections.
Remove any launch setting or `--plugin-dir` flag that points to the
same copy. Disabling the plugin leaves
[automatic upgrades](#control-automatic-upgrades) unchanged.

## Check what's on

Open an installed plugin to see its skills, commands, agents, hooks,
and MCP servers. Expand **+N more** for a long list. Read any warnings.
If a session skips a command file, other parts can still work.
Installing or upgrading to a copy with a skipped command fails.

A new install starts with **Enabled by default** on and **Auto-upgrade**
off. Changing either switch takes effect immediately. A running session
keeps its selection. To choose plugins for just one new native session,
open **Plugins** in **New session**. Check the source, switches, and
preview warnings. In a mobile browser, choose **Done** to keep the selection.

To compare all installations with the plugins a direct command would
load by default, run both commands on the same host. Supply any
`--plugin-dir` options to the second command. It doesn't read the
web app's launch settings.

```bash
evener plugin list
evener plugin list --effective
```

## Turn off, upgrade or remove

Choose the action you need in the installed plugin's panel. From
the terminal, you can change the default for new sessions with
`evener plugin disable PLUGIN@MARKETPLACE` or
`evener plugin enable PLUGIN@MARKETPLACE`.

Before upgrading from a Git marketplace, refresh it and check the
plugin's source again. The catalog and any plugins stored in the
marketplace repository can otherwise come from an old checkout.

```bash
evener plugin marketplace refresh MARKETPLACE
evener plugin marketplace browse --json MARKETPLACE
evener plugin list --json
```

After review, run `evener plugin upgrade PLUGIN@MARKETPLACE`. Check
`evener plugin list --json` again. Compare `gitCommitSha` to see
whether the revision changed. The command can print “Upgraded” even
when you already have that revision.

- Opening the settings page can contact Git remotes to check for
  updates. **Upgrade** appears when the check finds a different
  revision. A missing button can also mean the check failed. Check
  the source again before upgrading. [**Auto-upgrade**](#control-automatic-upgrades)
  lets the marketplace redirect future updates to another repository
  without your review.
- Upgrades keep old copies on disk for sessions that still need them.
  **Remove** or `evener plugin remove PLUGIN@MARKETPLACE` uninstalls
  the plugin and can delete the current copy.
  Finish sessions that depend on it first. A plugin loaded in place
  from a local folder keeps its files.

If a list fails to load, retry that list. If installation or loading
fails, run `evener plugin doctor` on the same host.

## Change a marketplace

Choose **Manage** beside its name. **Refresh** reads the source again.
To rename it or change its source, edit the fields and choose **Save**.
Renaming keeps the branch or tag. Changing the source drops the old
pin and can change where future upgrades come from. Review any
automatic upgrades before you switch.

If another client changes the source, **Reload latest** discards your
draft. **Keep my edits** preserves the draft for a new save. Compare
the sources first. Closing the panel discards unsaved edits.

Removing a marketplace leaves its installed plugins in the list.
They lose the catalog and **Manage** button. You can still turn them
off or remove them. Upgrades need a registered source.

## Load a local plugin

For one command, use `--plugin-dir` with the plugin root. To save
a directory for new hub launches on a host, add it under **Settings
→ Extensions → Plugins → Directories**. Use the folder containing
the manifest directory. Use an absolute path. If you resume from a
different directory, a relative path can lead to the wrong copy.

From the `evener-docs` directory in the
[example checkout](getting-started.md#optional-disposable-exercise),
inspect the example before calling a model.

```bash
evener plugin list --effective --plugin-dir "$PWD/docs/examples/extensions/hello-plugin"
```

In the `hello-plugin` row, check for `1` under `AGENTS`, `COMMANDS`,
and `HOOKS`. For a script, add `--json` before `--plugin-dir` and
check `agentCount`, `commandCount`, and `hookCount` under `plugins`.
Substitute a configured model for `provider/model` to run it. This
request may cost money. It needs a working [read-only sandbox](sandboxing.md).

```bash
evener --model provider/model --sandbox read-only --plugin-dir "$PWD/docs/examples/extensions/hello-plugin" --enabled-plugins=hello-plugin "/hello-plugin:hello world"
```

Expect a `hello-plugin startup hook ran` warning and a greeting.

## Share your own

Ask Evener:

> Make a plugin from my release-check skill so I can share it with my team.

Put `.claude-plugin/plugin.json` in the plugin folder alongside the
directories for the parts you ship. Share the folder or a repository,
or list it in a marketplace. Leave secrets out.

Include a manifest even if the marketplace lists all the parts.
Evener can generate one for a copy it installs in its cache. It
won't write one into a local plugin it uses in place. Check the
installed contents. An installation can succeed with no components.

When Evener installs or updates a copy of a plugin, a link to a file in the same repository can become a copy of that file, and other links are kept only when they resolve inside the plugin. Evener skips the rest and names them in a warning, on the command line or in the hub's log. When a marketplace folder on your machine lists a plugin by its local folder, Evener uses that folder in place, links and all.

## Add a delegate role

A role gives a delegate its own instructions and a choice of tools.
For example, put this in `agents/reviewer.md` under the plugin root.

```markdown
---
name: reviewer
description: Check a change for regressions.
model: inherit
tools: [Read, Grep, Glob]
---
Review the change. Report defects with file names and line numbers.
List any files you could not check.
```

Load the plugin in a new session where delegation is available.
For a plugin named `hello-plugin`, try this request.

> Delegate a review of the current change using the hello-plugin:reviewer
> role. Tell me which model Evener selected and what the reviewer found.

Check that the delegate started. The role requests tools within the
parent's limits. Evener can also give the child tools to report results,
use skills, and manage its own tasks and jobs. Check the
[sandbox](sandboxing.md) before relying on a read-only role.

**Check the destination before sharing sensitive work.** A plugin
can select another configured provider, even if the role gives only
a model name. This can change which account pays and where your code
goes. A usable role preference takes priority over the model in the
delegation request.

For a portable role, use `model: inherit` or omit `model`. Evener
then uses the requested model if supplied. Otherwise it uses the
parent's. An unavailable preference can trigger the same fallback
order with a warning. An invalid explicit fallback can stop the launch.

Also check **Model fallbacks** in the session's launch settings.
Even with `inherit`, Evener can retry a failed request with another
provider and send it the conversation. The model shown at launch
identifies the first choice.

To point the reviewer to a file in your plugin, use `${CLAUDE_PLUGIN_ROOT}/references/checklist.md` in the body of `agents/reviewer.md`. When Evener loads the role, it replaces `${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` with that plugin's directory. Other variables stay literal.

## When a saved session can't find a plugin

A saved session can still need the exact folder it used before an
upgrade. It may read a skill, run a hook, or open a file beside the
skill hours later. Keep the whole folder, even for a stopped session.
Disable it to leave it out by default. You can still load it by
selecting it for a session or supplying its directory.

Run `evener plugin doctor` from a trusted terminal on the session's
host with the same account and configuration. A sandbox can hide
the registry. If the host uses a custom plugin store,
ask its operator to check that store. A **retained** revision is
normal. Evener keeps older copies even after a marketplace
rename. `evener plugin gc` can remove leftover marketplace clones and
abandoned downloads. It keeps published revisions, so disk use can grow.

- If a local folder moved or its volume went offline, restore access
  at the original path. Check permissions before reinstalling anything.
- If an installed copy disappeared, check the source before reinstalling.
  Reinstalling enables it and turns off automatic upgrades. Try a new
  session. Upgrading to the same revision leaves the folder missing.
- A running session can sometimes find a missing skill in a newer copy.
  That lookup cannot restore the old files, repair hooks, or replace
  a particular skill version the session still needs to continue.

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

See the [plugin reference](../internal/bundled/skills/operating-evener/references/plugins.md)
for the layout, fields, and commands.

## Control automatic upgrades

Check the installed name and marketplace, then inspect the source
in the catalog. Replace `MARKETPLACE` with the marketplace name.

```sh
evener plugin list --json
evener plugin marketplace browse --json MARKETPLACE
```

An upgrade uses the current catalog entry. The marketplace can
redirect a plugin to a different repository without asking again.
Only if you trust both the plugin and the marketplace's future
source choices, run `evener plugin auto-upgrade PLUGIN@MARKETPLACE`
with the installed name and marketplace.

To stop automatic upgrades for that plugin, run
`evener plugin auto-upgrade --off PLUGIN@MARKETPLACE`.
Check `autoUpgrade` in the list again. Disabling a plugin for new
sessions leaves this choice unchanged. A disabled plugin can still
receive updates.

By default, a running hub [refreshes marketplaces](evener-hub.md#automatic-plugin-upgrades)
at startup and every 12 hours. **`evener plugin check-now` can install
updates** for every plugin you've opted in. The command uses existing
catalogs without refreshing them all first. Refresh a Git marketplace
before running it if you want the latest catalog.
