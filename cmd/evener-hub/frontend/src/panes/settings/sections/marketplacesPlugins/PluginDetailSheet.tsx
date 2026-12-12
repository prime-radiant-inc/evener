// PluginDetailSheet: the plugin's detail editor the collection-page law gives
// every plugin row - a right-side sheet on desktop, a bottom sheet on mobile.
// The mode derives from the installed list (the pair alone is the wire
// address), so a plugin that installs or is removed while its sheet is open
// re-modes in place; an editor whose subject vanished closes itself. The one
// catalog-mode Install lives in the footer and routes to the section's shared
// confirm; the row owns nothing but its target.

import { marketplaceSourceLabel } from "@evener/appwire-client";
import { pluginComponentsKey } from "@evener/appwire-client/state/extensions";
import { useEffect, useRef, useState } from "react";
import { useIsMobile } from "../../../../shell/useIsMobile";
import { Button, ConfirmDialog, InlineNotice, Sheet, Switch, useFocusRehome, useToasts } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { PluginContentsBlock } from "../../../plugins/PluginContents";
import { PluginDetail, pluginMetadataRows } from "../../../plugins/PluginDetail";
import { pluginStatusChips } from "../../../plugins/pluginStatusChips";
import { writeFailureText } from "../../../plugins/writeFailure";
import { selectPluginsUnavailable, useExtensionsHostState, useExtensionsHostStore } from "./hostStore";
import styles from "./marketplacesPlugins.module.css";

const CLASS = {
  switchRows: requireClass(styles.switchRows, "marketplacesPlugins.module.css", "switchRows"),
};

/** The plugin/marketplace pair that addresses a plugin on the wire. The sheet
 * derives its mode from the installed list, so the pair alone is the address. */
export interface PluginDetailTarget {
  plugin: string;
  marketplace: string;
}

export interface PluginDetailSheetProps {
  /** The plugin the page has selected; null when nothing is open. The sheet
   * stays mounted with no target so dismissal animates out. */
  target: PluginDetailTarget | null;
  open: boolean;
  onClose: () => void;
  /** Where the catalog-mode footer Install routes: the section's single
   * install confirm, so the sheet's Install is the only one on the flow. */
  onInstall?: () => void;
}

export function PluginDetailSheet({ target, open, onClose, onInstall }: PluginDetailSheetProps) {
  const store = useExtensionsHostStore();
  const plugins = useExtensionsHostState((s) => s.plugins);
  const marketplaces = useExtensionsHostState((s) => s.marketplaces);
  const browseCatalogs = useExtensionsHostState((s) => s.browseCatalogs);
  const pluginComponents = useExtensionsHostState((s) => s.pluginComponents);
  const hubWriteBusy = useExtensionsHostState((s) => s.hubWriteBusy);
  const pluginsError = useExtensionsHostState((s) => s.pluginsError);
  const pluginsLoading = useExtensionsHostState((s) => s.pluginsLoading);
  const pluginsUnavailable = useExtensionsHostState(selectPluginsUnavailable);
  const mutationDisabled = hubWriteBusy || pluginsUnavailable;
  const isMobile = useIsMobile();
  const toasts = useToasts();

  const [pendingRemove, setPendingRemove] = useState(false);

  const entry =
    plugins === null || target === null
      ? undefined
      : plugins.find((p) => p.plugin === target.plugin && p.marketplace === target.marketplace);
  const mode = entry !== undefined ? "installed" : "catalog";

  // The mode this sheet opened in decides what vanishing means: an installed
  // sheet closes when its entry disappears (its own remove completing, or
  // another client's), a catalog sheet when its catalog does. Re-derive on a
  // target switch - the page can replace the open pair without closing - and
  // adopt installed mode the moment the plugin is installed: a sheet that
  // re-modes in place (its own install landing, or another client's) is an
  // installed editor from then on, so its remove closes it and a retired
  // catalog refills instead of closing.
  const targetKey = target === null ? "" : `${target.marketplace}/${target.plugin}`;
  const opened = useRef<{ key: string; mode: "installed" | "catalog" } | null>(null);
  // Synced in an effect, not during render: a render can be thrown away or
  // replayed under concurrent rendering, so a ref written there can end up
  // holding a mode that was never committed. Declared above the vanish
  // effect, it runs first in the same commit the vanish effect reads it in.
  useEffect(() => {
    if (target === null) {
      // A closed sheet forgets the mode it opened in: the next open re-derives
      // it, so a removed plugin's catalog row reopens as the catalog editor
      // instead of vanishing on a stale installed-mode memory.
      opened.current = null;
      return;
    }
    if (mode === "installed") opened.current = { key: targetKey, mode: "installed" };
    else if (opened.current === null || opened.current.key !== targetKey) opened.current = { key: targetKey, mode };
  }, [target, mode, targetKey]);

  const marketplaceEntry =
    target === null ? undefined : (marketplaces ?? []).find((m) => m.name === target.marketplace);
  const cache = target === null ? undefined : browseCatalogs.get(target.marketplace);
  const catalogEntry = cache?.status === "loaded" ? cache.plugins.find((p) => p.name === target?.plugin) : undefined;
  const description = catalogEntry?.description;

  // A confirm that outlives its own subject must not haunt the next open:
  // closing the sheet or switching targets retires the pending remove.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the reset fires on the gate values changing, not on anything the body reads - the setter is stable, so the rule reads the deps as extra
  useEffect(() => {
    setPendingRemove(false);
  }, [targetKey, open]);

  useEffect(() => {
    if (!open || target === null) return;
    const openedMode = opened.current?.mode;
    if (openedMode === "installed") {
      // The installed list landing without the pair means the editor's
      // subject is gone.
      if (plugins !== null && entry === undefined) onClose();
    } else if (openedMode === "catalog") {
      // A catalog sheet's subject is its catalog entry: the marketplace
      // vanishing from the list, or the plugin leaving a loaded catalog,
      // takes the sheet down. A retired cache is an unconfirmed subject,
      // not a vanished one - the update check's refresh (or any client's
      // marketplace change) retires every cached catalog without naming
      // one, so the sheet stays open and the lazy browse below re-asks.
      if (marketplaces !== null && marketplaceEntry === undefined) onClose();
      else if (cache?.status === "loaded" && catalogEntry === undefined) onClose();
    }
  }, [open, target, plugins, entry, marketplaces, marketplaceEntry, cache, catalogEntry, onClose]);

  // Lazy catalog browse for the description. browseMarketplace no-ops when
  // the marketplace already has a cache entry (loaded, errored, or in
  // flight - see the store's own comment), so this fires once per
  // marketplace, not once per open - and once more whenever a third-party
  // marketplace change retires the cache under the open sheet.
  // biome-ignore lint/correctness/useExhaustiveDependencies: cache is the staleness key, not a body read - the retire the refill exists for is what the dep is for
  useEffect(() => {
    if (!open || target === null) return;
    if (!store.getState().browseCatalogs.has(target.marketplace)) {
      void store.getState().browseMarketplace(target.marketplace);
    }
  }, [open, target, store, cache]);

  // Lazy components read for the Contents block: installed mode only (a
  // catalog sheet shows no Contents - spec decision 2). fetchPluginComponents
  // no-ops for keys the cache already holds.
  useEffect(() => {
    if (open && target !== null && mode === "installed") {
      void store.getState().fetchPluginComponents([target]);
    }
  }, [open, mode, target, store]);

  const componentsEntry = target === null ? undefined : pluginComponents.get(pluginComponentsKey(target));

  // Any commit that takes away the control holding the keyboard - the
  // Upgrade button a successful upgrade unmounts, or the remove confirm's
  // buttons disabled while the remove runs - would drop focus to <body>; the
  // shared hook keeps it in the sheet (its first control), and leaves alone
  // focus the user had already moved.
  const focusRoot = useRef<HTMLDivElement>(null);
  useFocusRehome(focusRoot);

  function handleRetryComponents(): void {
    if (target === null) return;
    // The reload is the store's own drop-and-reread: fetchPluginComponents
    // never re-requests a key the cache already holds - a settled error
    // entry included - so only the store dropping the entry makes a fresh
    // read go out.
    void store.getState().reloadPluginComponents([target]);
  }

  async function handleToggleEnable(currentlyEnabled: boolean): Promise<void> {
    if (target === null || mutationDisabled) return;
    try {
      if (currentlyEnabled) await store.getState().disablePlugin(target.plugin, target.marketplace);
      else await store.getState().enablePlugin(target.plugin, target.marketplace);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Toggle enable failed"));
    }
  }

  async function handleToggleAutoUpgrade(currentlyAutoUpgrade: boolean): Promise<void> {
    if (target === null || mutationDisabled) return;
    try {
      await store.getState().setPluginAutoUpgrade(target.plugin, target.marketplace, !currentlyAutoUpgrade);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Toggle auto-upgrade failed"));
    }
  }

  async function handleUpgrade(): Promise<void> {
    if (target === null || mutationDisabled) return;
    try {
      await store.getState().upgradePlugin(target.plugin, target.marketplace);
      toasts.push("success", `Upgraded ${target.plugin}`);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Upgrade failed"));
    }
  }

  async function handleConfirmRemove(): Promise<void> {
    if (target === null || mutationDisabled) return;
    try {
      await store.getState().removePlugin(target.plugin, target.marketplace);
      toasts.push("success", `Removed ${target.plugin}`);
      setPendingRemove(false);
      // onClose fires via the entry-vanished effect above once the store's
      // updated plugin list lands - no explicit close here.
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Remove failed"));
    }
  }

  const chips = mode === "installed" && entry !== undefined ? pluginStatusChips(entry) : [];

  // Catalog metadata carries the author the browse catalog knows; an
  // installed entry's metadata stays today's rows.
  const metaRows = pluginMetadataRows({
    version: mode === "installed" && entry !== undefined ? `v${entry.version || "unknown"}` : undefined,
    marketplace: target?.marketplace ?? "",
    source: marketplaceEntry !== undefined ? marketplaceSourceLabel(marketplaceEntry.source) : undefined,
    author: mode === "catalog" ? catalogEntry?.author : undefined,
  });

  // Where the Contents block goes, between the description and the metadata.
  // Only a settled inventory renders - the block appears when the answer
  // lands, and a broken plugin's load failure or an unreadable inventory
  // takes its place, never "Manifest only" (that reading is reserved for a
  // loadable plugin that ships nothing).
  const contentsBlock =
    mode === "installed" ? <PluginContentsBlock entry={componentsEntry} onRetry={handleRetryComponents} /> : null;

  return (
    <div ref={focusRoot}>
      <Sheet
        open={open}
        onClose={onClose}
        title={target?.plugin ?? ""}
        side={isMobile ? "bottom" : "right"}
        size="standard"
        footer={
          mode === "catalog"
            ? onInstall !== undefined && (
                <Button variant="primary" disabled={mutationDisabled} onClick={onInstall}>
                  Install
                </Button>
              )
            : entry !== undefined && (
                <>
                  {/* Offered only when the hub's update check found one; an older hub
                    without the check offers none. */}
                  {entry.updateAvailable && (
                    <Button variant="primary" onClick={() => void handleUpgrade()} aria-disabled={mutationDisabled}>
                      Upgrade
                    </Button>
                  )}
                  <Button variant="danger" disabled={mutationDisabled} onClick={() => setPendingRemove(true)}>
                    Remove
                  </Button>
                </>
              )
        }
      >
        {/* The page's load notice sits behind this sheet's scrim and outside
            its focus trap, so a failed plugins read carries its own recovery
            here: the error, the retry, and the fenced writes stay reachable
            without dismissing the sheet. */}
        {pluginsError !== null && (
          <InlineNotice
            tone="danger"
            live="status"
            action={
              <Button
                type="button"
                size="sm"
                disabled={pluginsLoading}
                onClick={() => void store.getState().fetchPlugins()}
              >
                Retry plugins
              </Button>
            }
          >
            Could not refresh plugins: {pluginsError}. Writes wait until the list reloads.
          </InlineNotice>
        )}
        <PluginDetail
          mode={mode}
          description={description}
          chips={chips.length > 0 ? chips : undefined}
          contents={contentsBlock}
          metadata={metaRows}
        >
          {mode === "installed" && entry !== undefined && (
            <div className={CLASS.switchRows}>
              <Switch
                checked={entry.enabled}
                onChange={() => void handleToggleEnable(entry.enabled)}
                pending={mutationDisabled}
                label="Enabled by default"
                description="Used by new sessions with the default plugin selection. Custom launches and existing sessions keep their own selections."
              />
              <Switch
                checked={entry.autoUpgrade}
                onChange={() => void handleToggleAutoUpgrade(entry.autoUpgrade)}
                pending={mutationDisabled}
                label="Auto-upgrade"
              />
            </div>
          )}
        </PluginDetail>
      </Sheet>
      <ConfirmDialog
        open={pendingRemove && open}
        title="Remove plugin"
        confirmLabel="Remove"
        busy={mutationDisabled}
        onConfirm={() => void handleConfirmRemove()}
        onCancel={() => setPendingRemove(false)}
      >
        {target !== null ? `Remove plugin "${target.plugin}"?` : ""}
      </ConfirmDialog>
    </div>
  );
}
