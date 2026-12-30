# Plugin catalogs and launch previews

Use [Plugins](../plugins.md) for the user workflow and the
[operating skill](../../internal/bundled/skills/operating-evener/references/plugins.md)
for commands. When debugging a discrepancy, first identify the host
and which question the client asked.

| Question | AppWire method | Identity |
| --- | --- | --- |
| Which sources are registered? | `evener/marketplace/list` | Registered marketplace name |
| What can I install? | `evener/marketplace/browse` | Catalog entries for that marketplace |
| What did I install? | `evener/plugin/list` | Plugin and marketplace |
| What loaded from disk? | `evener/plugin/components` | Installed pair or directory path |
| What would this launch use? | `evener/plugin/preview` | Working directory, launch overrides, and resolved manifest names |

An installation can outlive its source registration. A directory can
contribute a plugin without an installation. Launch selection uses a
bare manifest name. Keep both parts of an installed reference until
[resolution](../../internal/plugins/resolve.go). Otherwise two
marketplaces offering the same name can look like one installation.

## Port a Claude Code plugin

Evener reuses the Claude plugin layout so authors can share components.
Check each component before relying on it. A manifest can parse even
when Evener ignores a field. A successful install proves little about
what runs in a session.

1. Review the source with the user. Use the [catalog and installation
   workflow](../plugins.md) or pass a trusted root with `--plugin-dir`.
   Copying a folder into `.evener/plugins/` creates no registry entry.
   The [resolver](plugin-catalog-format.md#find-a-plugin-at-launch)
   considers explicit directories first. The first copy that loads
   wins by manifest name. Check the path, selection, and diagnostics.
2. Compare [the manifest](../../agent/plugin/plugin.go) with the
   installed files. Keep skills in `skills/`. Test commands and agent
   roles by their registered names. A custom `skills` path, the root
   `settings.json` agent default, and `bin/` additions to the shell
   search path require changes to the plugin or launch setup. Supply
   an explicit path for each helper. Arrange dependencies separately.
   The loader supplies no LSP server, channel, monitor, theme, or
   output style from these fields.
3. Check configuration at each consumer. Evener has no general
   `config.json` layer for Claude plugins. The loader ignores
   `userConfig`. It supplies no first-load prompt, secret store,
   `--plugin-option`, or `CLAUDE_PLUGIN_OPTION_*` values. Keep secrets
   out of manifests. Check [MCP discovery and porting](mcp.md#discovery-and-porting)
   for the supported transports, substitutions, and trust checks.
   Verify the server list and exercise a harmless tool.
4. Move hook declarations into a [supported plugin source](../hooks.md).
   Match the event and tool names Evener emits. Use Go regular
   expressions for regex matchers. Only `command` and `prompt` handlers
   run. Check [hook input, output, and exit codes](hooks.md) before
   relying on a block or an edit. Evener fires neither `PermissionRequest`
   nor `PermissionDenied`. Claude permission rules offer no protection
   here. Check the [session sandbox](../sandboxing.md) and review
   commands before loading the plugin.

For a regression test, start with a temporary plugin directory and
a fresh session. Trigger a known event and assert the hook's observable
effect. Repeat with a duplicate name, a broken component, and a missing
server. Check what still loads and where the diagnostic appears.
An inventory alone cannot establish that a handler ran.

## Find a plugin without losing the list

The [settings page](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.tsx)
binds both segments to one host. Load marketplaces and installations
in parallel. Either result can populate **Plugins**. Its count includes
all installed entries. **Directories** edits the host's extra launch
directories independently. Switching segments closes the sheets and
unmounts the filter and local disclosure state. The host store owns
the catalog cache.

The [grouped list](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.tsx)
puts the marketplace name, source kind, address, and **Manage** in
a heading. Installed rows stay visible above one catalog disclosure.
An installation without a registered source keeps its own group and
editor but has no **Manage** or disclosure. Space separates groups.
Use shared rows and sheets to avoid nested editors that push the
other plugins out of view. See the [collection page rules](../web-ui/design-system.md#10-collection-pages-segmented-workspaces-and-detail-sheets).

- Opening a disclosure with no cached answer requests the catalog
  immediately. A seeded source can require a clone. Show loading or a
  browse error within that group. Cache answers by marketplace. A
  refresh or marketplace change can invalidate them. An open disclosure
  asks again when its answer disappears.
- A nonblank filter opens disclosures visually. After 150 ms the
  filter requests missing catalogs and waits for outstanding reads.
  Keep unresolved groups visible. Use the same matches for the list
  and its empty state. Clearing the filter retires the pending search
  and leaves manual expansion to each mounted group.
- A marketplace name match keeps its whole group. Otherwise match
  plugin names, descriptions, and categories case-insensitively.
  Catalog metadata can match an installed row. Exclude installed
  pairs from the disclosure. Its count covers only the remaining
  visible entries. Distinguish no matches from an empty catalog.
  Filtering never selects an editor.
- The [catalog parser](../../internal/plugins/catalog.go) can skip
  individual entries, including unsupported sources. The hub's
  browse response omits them. Compare `evener plugin marketplace
  browse --json MARKETPLACE` and its `skippedPlugins` with what the
  browser shows.

## Edit a marketplace

[MarketplaceSheet](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx)
serves both **+ Add marketplace** beside the filter and **Manage** in
a group. Both forms share the Git URL, GitHub repository, and local
directory fields. Resolve a directory on the selected host. Add
accepts an optional name and, for Git, an optional branch or tag.
Enter in an input can submit Add. An edit requires **Save**.
Show the recorded install location, ref or pin, and timestamp below
the editor, then **Refresh** and **Remove** together.

The [draft helpers](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/marketplaceEdit.ts)
compare trimmed values against the entry that seeded the draft.
`evener/marketplace/edit` sends `name` and only the changes.
A blank name contributes no `newName`. A changed but incomplete source
blocks even a rename. A rename alone omits `source` and keeps its pins.
Changing the source drops `ref` and `sha`. An existing `git-subdir`
appears as a Git URL. Editing that URL retains the kind and subdirectory.
Choosing another source kind replaces the whole source.

Use an absolute host path for a local marketplace. The manager
stores the supplied path and can resolve a relative one against a
different working directory later.

The [manager](../../internal/plugins/marketplaces.go) takes the store
lock, checks names and collisions, and stages and parses a changed
source before replacing a clone. A directory source stays in place.
An explicit rename moves the owned clone where applicable and changes
the registry keys. Published plugin directories and their recorded
install paths stay put so sessions can still use them. A source edit
alone leaves installations intact. Future upgrades consult the new
catalog.

A rename saves `installed_plugins.json` before `known_marketplaces.json`.
If the second save fails, the manager attempts to restore the registry.
It also undoes directory changes on failure. If recovery fails, check
both files and the hub log before another edit. The controller maps
an occupied name to a conflict and a missing name to invalid parameters.
A later failure to read the result can follow a successful write.

### Handle concurrent changes

- Clean fields follow the store. An edited draft retains even incomplete
  input. If the stored source changes, **Reload latest** replaces the
  draft and **Keep my edits** moves its baseline to the current entry.
  Neither writes. Save waits for a valid change, a resolved conflict,
  an available writer, and a successful marketplace read.
- A missing entry closes its sheet after an authoritative read. Suppress
  that close during the editor's own rename. Follow a successful rename
  only while the same editor, store, and connection still own it. A
  late result must leave a different editor alone.
- Removal unregisters the marketplace before clone cleanup. A refusal
  keeps the confirmation open for retry. If the hub reports an applied
  removal with failed cleanup or a missing result list, close the
  confirmation. Reconcile from the supplied list or fetch it again.
  Guard against a second removal of the same name until a later list
  publication. Scope the guard to the page, host, and connection so it
  survives sheet dismissal without blocking a different hub.
- The [hub](../../cmd/evener-hub/app_rpc.go) broadcasts through
  [store change tracking](../../internal/plugins/store_changed.go).
  Writes can trigger notifications even if a later step fails or
  restores the previous contents. A rename writes both registries.
  A source-only edit normally writes only the marketplace file.
  Treat notifications as reasons to reload.

## Inspect, install, and select

[PluginDetailSheet](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.tsx)
reads the selected pair from the host store. The catalog supplies
description and author when available. The sheet and confirmation
show the registered marketplace source. The browse RPC omits the
entry's own source and components. For trust review inspect the
individual entry via `evener plugin marketplace browse --json` with
the registered name. Its repository or pin can differ from the
marketplace's.
A catalog row opens the sheet. Only the footer offers **Install**.
Use one non-destructive confirmation at segment level and recheck
installed membership before sending the request. A plugin list that
is absent, loading, or in error blocks plugin writes. Keep retry
reachable inside the sheet.

Once the pair appears in the installed list, switch the open sheet to
the installed editor. Read the description through the catalog cache.
Show status chips, contents, version, marketplace, and source as
available. The default and auto-upgrade switches write immediately.
Confirm **Remove**. Losing an installed pair closes its editor. For a
catalog entry, wait for evidence that the marketplace or plugin has
gone. A discarded cache entry alone calls for another browse.

### Where components come from

The [hub controller](../../cmd/evener-hub/app_plugins.go) validates
every target before loading any. Each must supply exactly one of
`plugin` or `path` as a nonempty string. Installed lookup uses
`marketplace` too, which can be empty for a legacy entry. An invalid
form rejects the batch. A load failure returns an error in that
target's slot. Results echo targets in request order.

[Inspect](../../internal/plugins/components.go) loads the recorded
install path or the requested directory. It can stage a missing
bundled plugin for the current build privately and remove the staged
copy afterward. `DescribeComponents` sorts bare names, counts hooks
by event, and reports MCP warnings, skipped files, and unsupported or
unknown hook events. These names omit invocation prefixes.

The [client store](../../appwire-client/typescript/state/extensions/plugins.ts)
batches missing installed inventories after a list read. Concurrent
readers share pending calls. Retire entries on a successful plugin
write, a plugin update notification, or a changed version, install path,
or broken flag for a listed pair. Check each key's generation before
publishing a late batch result. Retry a request failure by dropping and
reloading the entry. Show a target failure as a plugin error.

[Settings and the launcher](../../cmd/evener-hub/frontend/src/panes/plugins/PluginRow.tsx)
share [component rendering](../../cmd/evener-hub/frontend/src/panes/plugins/PluginContents.tsx).
The first eight names per kind precede an expansion control.
Hook totals count registrations across events. Preserve load warnings
beside healthy components. Reserve **Manifest only** for a successfully
loaded inventory with no components.

The [launcher](../../cmd/evener-hub/frontend/src/panes/spawn/PluginSelectionPanel.tsx)
reads components directly from the preview. Older replies can supply
counts alone. Keep names and warnings outside the switch's accessible
description. Switches and **All** or **None** affect the draft for one
session. In removal-only mode, allow deselection and retry. Keep
installation and host defaults in Settings.

### How a missing manifest can still yield components

[Install and upgrade](../../internal/plugins/install.go) validate a
staged plugin before publishing it. If either recognized manifest
exists, the catalog adds nothing to that manifest. Otherwise
[the fallback](../../internal/plugins/manifest_fallback.go) writes
`.claude-plugin/plugin.json` under the staged root. This keeps later
loads independent of the catalog. An in-place directory needs its own
manifest because Evener leaves the source alone.

The generated manifest takes the catalog name, description, commands,
agents, hooks, and MCP servers. The parser retains `strict` and `skills`
but neither controls synthesis. Conventional directories can contribute
components even when the entry has none.

When the entry omits MCP servers and there is no root `.mcp.json`,
`detectNPMBinServer` examines the package's `bin` map. It uses a
single entry or the entry named after the plugin. The target must
resolve to a regular file within the plugin. Evener registers the
script with `node` over stdio. It never builds a missing script.
An ambiguous map or an absent target can leave an install note and
no server. Test both the manifest and the loaded inventory.

The [loader](../../agent/plugin/plugin.go) can skip an agent or
command file while loading the rest. [Install validation](../../internal/plugins/validate.go)
rejects a revision that reports any skipped files. A malformed hook
file can fail the whole load. The installed list's broken flag can
therefore coexist with a usable component inventory or with a load
error. Test both outcomes.

## Distinguish checks from upgrades

After the two initial reads settle, the page starts
`evener/plugin/checkUpdates` if the plugin read has no error. On
success the same client reads the installed list again to pick up
the flags. There is no page timer. The [check](../../internal/plugins/updates.go)
can refresh catalogs but installs nothing.

- The hub budgets 100 seconds overall and up to 40 seconds for
  sequential marketplace refreshes. It skips directories, unfetched
  entries, and known pins. It rotates the starting point after a
  cutoff. A failed refresh can leave the local catalog in use.
- The check compares a remote revision, a declared SHA, or the tree
  of a relative plugin in the refreshed clone. It skips plugins
  used in place. It runs up to four lookups concurrently with a
  20-second timeout per remote. The client allows 120 seconds.
- Only the latest check generation can publish. A marketplace change
  retires those answers. Show **Upgrade** only for a different revision
  found against the recorded installation. A failed lookup can leave
  the flag absent. The explicit upgrade resolves its source again.
- A CLI upgrade reuses a fetched marketplace. Refresh it first to
  pick up changed relative sources. A successful call can leave the
  installed revision unchanged. Compare `gitCommitSha` before and
  after. Upgrade preserves the switches. Installing the same pair
  again resets both to the initial defaults.
- The [hub auto-upgrade pass](../../cmd/evener-hub/app_plugin_autoupgrade.go)
  and `evener/plugin/checkNow` refresh registered marketplaces, then
  attempt eligible installations. The CLI's `evener plugin check-now`
  runs the upgrade step directly. The manager rechecks consent under
  the lock for each plugin.

## Regression checks

Exercise first browse, an expired catalog under an open disclosure,
a cleared filter with outstanding reads, and the same plugin name
under two sources. Install from a second client while confirmation
is open. Try changing hosts during a rename and failing a list read
after removal. Check Escape and focus restoration after each dialog
and sheet. Test a mixed inventory batch, a missing manifest, a skipped
component, and an upgrade racing a late read. Start with
[the settings tests](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.test.tsx)
and the [component handler tests](../../cmd/evener-hub/app_plugin_components_test.go).
