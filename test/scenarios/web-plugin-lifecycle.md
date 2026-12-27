# web-plugin-lifecycle

Check that the browser can install a catalog plugin, change the
default selection, upgrade a relative source, and remove the plugin
and its marketplace. Use the [catalog and installation contracts](../../docs/internals/plugin-catalog-format.md).
No model or external Git host is needed.

## Pre-state

Use a built web app, Git, and the isolated account from
[agentic testing](../../docs/developing-evener/agentic-testing.md).
Stop after `e2e_isolate_home "$run"`. This creates the temporary
home and sets `plugin_auto_upgrade = false` in its new `hub.toml`.
Use `"$run/evener"` for every `evener` command below. Run the fixture,
hub, and CLI in that environment. Stop if a plugin store already
exists.

Before starting the hub, run the following in Bash. The fixture
registers no default marketplaces, disables background upgrades,
and routes the test URL to one local repository. The protocol
restriction keeps Git offline even if the rewrite fails.

```bash
set -eu
umask 077
test "$HOME" = "$run/home"
test -z "${XDG_CONFIG_HOME:-}${XDG_STATE_HOME:-}"
mkdir "$HOME/.config/evener/plugins"
echo '{}' > "$HOME/.config/evener/plugins/known_marketplaces.json"
catalog=$(mktemp -d "$run/catalog.XXXXXX")
unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE
unset GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
unset GIT_CEILING_DIRECTORIES GIT_DISCOVERY_ACROSS_FILESYSTEM
unset GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_CONFIG_GLOBAL GIT_TEMPLATE_DIR
export GIT_CONFIG_NOSYSTEM=1
git -C "$catalog" init -q
mkdir -p "$catalog/.claude-plugin" "$catalog/kit/.claude-plugin"
echo '{"name":"docs","plugins":[{"name":"kit","source":"./kit"}]}' > "$catalog/.claude-plugin/marketplace.json"
write_kit_revision() {
  printf '{"name":"kit","version":"%s"}\n' "$1" > "$catalog/kit/.claude-plugin/plugin.json"
  git -C "$catalog" add .
  git -C "$catalog" -c user.name=Local -c user.email=docs@example.invalid commit -qm "$1"
}
write_kit_revision 1
export GIT_ALLOW_PROTOCOL=file GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0="url.file://$catalog.insteadOf"
export GIT_CONFIG_VALUE_0="https://docs.example.invalid/catalog"
```

Start the disposable hub on loopback with a free port. Use its
authenticated browser session. Keep the shell for the second commit.

## Steps

1. Open **Settings → Extensions → Plugins** on the local host. Choose
   **+ Add marketplace**. Use the **Git URL** field with
   `https://docs.example.invalid/catalog`. Leave name and ref blank.
   Choose **Add**. Expand `docs` and find `kit`. Check that
   `evener plugin list --json` still shows an empty array.
2. Open `kit`, choose **Install**, and confirm. Check the installed
   row and both switches. Record `installPath` and `gitCommitSha`
   from `evener plugin list --json`. Compare the latter with
   `git -C "$catalog" rev-parse HEAD:kit`.
3. Turn **Enabled by default** off. Check that `kit` leaves the
   default selection in `evener plugin list --effective --json`
   and stays in the ordinary list. Turn it back on and check again.
   Now leave **Enabled by default** off and turn **Auto-upgrade** on.
   Confirm `enabled: false` and `autoUpgrade: true` in the ordinary list.
4. Read `docs.installLocation` from `evener plugin marketplace list --json`.
   Set `clone` to that path. Run `write_kit_revision 2`. Confirm that
   `git -C "$clone" rev-parse HEAD:kit` still reports the old tree.
   Under **Manage** for `docs`, choose **Refresh** and wait for completion.
5. Before reloading or reopening settings, compare
   `git -C "$clone" rev-parse HEAD:kit` with
   `git -C "$catalog" rev-parse HEAD:kit`. Both must report the new
   tree. Verify that `evener plugin list --json` still reports the
   old `gitCommitSha` and `installPath`. Opening settings can refresh
   the clone independently and hide a failed manual refresh.
6. Reload the browser and reopen the plugin settings. Wait for
   `evener/plugin/checkUpdates` and the subsequent list read. Open the
   installed plugin. Check that the sheet still shows `v1`. Choose
   **Upgrade**. Reread both lists and inspect both manifests on disk.
7. Choose **Remove** on the plugin and confirm. Verify the ordinary
   list is empty and the catalog still offers `kit`. Remove the
   marketplace under **Manage** and confirm. Check that
   `evener plugin marketplace list --json` no longer includes `docs`.

## Expected

A new installation starts enabled with automatic upgrades off. The
default list follows each toggle. Refresh alone leaves the installation
at version `1`. The explicit upgrade advances the revision to the new
`HEAD:kit`. Check the browser label `v2`, **Enabled by default** off,
and **Auto-upgrade** on. The effective list must still omit `kit`.
The old manifest must still say `"version":"1"` and the one at
the new path must say `"version":"2"`. A success toast with an
unchanged revision fails the test. Removal must leave the original
fixture repository intact.

## Cleanup

Stop this hub and dispose of its temporary home and the fixture
directory. Close the test shell so its Git settings expire.

## Sharp edges

The [source resolver](../../internal/plugins/source.go) uses a local
catalog's directories in place. Registering the fixture as a local
path would bypass the revision check. The plugin has a manifest but
no components. Use its name and paths to identify it.
