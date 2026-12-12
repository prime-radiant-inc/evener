// Host-scoped plugin workspace: the Plugins segment organizes installed
// plugins and marketplace catalogs by marketplace - management lives behind
// each group header's Manage control - and Directories stays available
// independently of both reads.

import type { AppwireClientLike } from "@evener/appwire-client";
import { LOCAL_HOST } from "@evener/appwire-client";
import { useCallback, useEffect, useState } from "react";
import { connectionStore, useConnectionStore } from "../../../../stores/connection";
import { Button, InlineNotice, SegmentedControl, Skeleton } from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { HostScopedSurface } from "../hostScopedSurface";
import { PluginsDirsSection } from "../pluginsDirs";
import { useHostScopedLoad } from "../useConnectedEffect";
import { ExtensionsStoreProvider, useExtensionsHostState, useExtensionsHostStore } from "./hostStore";
import styles from "./marketplacesPlugins.module.css";
import type { PluginDetailTarget } from "./PluginDetailSheet";
import { PluginsSection } from "./PluginsSection";

const CLASS = {
  page: requireClass(styles.page, "marketplacesPlugins.module.css", "page"),
  help: requireClass(styles.help, "marketplacesPlugins.module.css", "help"),
};

/** One list's load-failure notice: its friendly error, noun, and Retry. */
type LoadErrorNoticeProps = { label: string; error: string; retrying: boolean; onRetry: () => void };

function LoadErrorNotice({ label, error, retrying, onRetry }: LoadErrorNoticeProps) {
  return (
    <InlineNotice
      tone="danger"
      live="status"
      data-reason="unavailable"
      action={
        <Button size="sm" onClick={onRetry} disabled={retrying}>
          Retry {label}
        </Button>
      }
    >
      Failed to load {label}: {error}
    </InlineNotice>
  );
}

type SegmentId = "plugins" | "directories";

type AppliedRemovalGuard = {
  host: string;
  client: AppwireClientLike | null;
  names: ReadonlyMap<string, number>;
};

const EMPTY_APPLIED_REMOVALS: ReadonlySet<string> = new Set();

/**
 * The settings section for #12. Every mutation across the segments goes
 * straight through stores/extensions.ts (each RPC response already carries
 * the updated list - see that store's own doc comment).
 */
function MarketplacesPluginsBody({ host }: { host: string }) {
  // The selected host's extensions store, supplied by MarketplacesPluginsSection
  // below (component 07b): the controller's own for the local hub, a per-host
  // instance over evener/host/request for a remote one.
  const store = useExtensionsHostStore();
  const marketplaces = useExtensionsHostState((s) => s.marketplaces);
  const marketplacesLoading = useExtensionsHostState((s) => s.marketplacesLoading);
  const marketplacesError = useExtensionsHostState((s) => s.marketplacesError);
  const plugins = useExtensionsHostState((s) => s.plugins);
  const pluginsLoading = useExtensionsHostState((s) => s.pluginsLoading);
  const pluginsError = useExtensionsHostState((s) => s.pluginsError);
  const marketplacesPublicationVersion = useExtensionsHostState((s) => s.marketplacesPublicationVersion);
  const connectionClient = useConnectionStore((s) => s.client);
  const [activeSegment, setActiveSegment] = useState<SegmentId>("plugins");
  // The one marketplace whose sheet is open, and the one plugin whose sheet is
  // open, across both selections: a row or Manage tap opens its sheet, and the
  // sheet's own Close, scrim, and Escape close it.
  const [selectedMarketplace, setSelectedMarketplace] = useState<string | null>(null);
  const [selectedPlugin, setSelectedPlugin] = useState<PluginDetailTarget | null>(null);
  // The marketplace sheet's add form is open: a page-level selection like
  // the two row selections, so it dies with the segment and its own close.
  const [addingMarketplace, setAddingMarketplace] = useState(false);
  // The registry removal can finish after its sheet closes. Keep its
  // no-repeat marker at the page lifecycle, and tie
  // it to the host that owns the catalog AND the client that owns the
  // connection: a new host or a new hub starts unblocked.
  const [appliedRemovalGuard, setAppliedRemovalGuard] = useState<AppliedRemovalGuard>(() => ({
    host,
    client: connectionClient,
    names: new Map(),
  }));
  const appliedRemovalNames =
    appliedRemovalGuard.client === connectionClient && appliedRemovalGuard.host === host
      ? new Set(appliedRemovalGuard.names.keys())
      : EMPTY_APPLIED_REMOVALS;

  // Keyed on BOTH the connection client and the selected host: a different
  // host owns a different catalog, so its same-named marketplace must not
  // inherit the marker a removal on the previous host left behind.
  useEffect(() => {
    setAppliedRemovalGuard((current) =>
      current.client === connectionClient && current.host === host
        ? current
        : { host, client: connectionClient, names: new Map() },
    );
  }, [connectionClient, host]);

  useEffect(() => {
    if (appliedRemovalGuard.client !== connectionClient || appliedRemovalGuard.host !== host) return;
    setAppliedRemovalGuard((current) => {
      if (current.client !== connectionClient || current.host !== host) return current;
      const next = new Map([...current.names].filter(([, baseline]) => baseline >= marketplacesPublicationVersion));
      return next.size === current.names.size ? current : { host: current.host, client: current.client, names: next };
    });
  }, [appliedRemovalGuard.client, appliedRemovalGuard.host, connectionClient, host, marketplacesPublicationVersion]);

  function markAppliedRemoval(name: string, owner: AppwireClientLike | null, publicationVersion: number): void {
    if (connectionStore.getState().client !== owner) return;
    setAppliedRemovalGuard((current) => {
      if (current.client !== owner || current.host !== host) return current;
      const names = new Map(current.names);
      names.set(name, publicationVersion);
      return { host: current.host, client: owner, names };
    });
  }

  // useHostScopedLoad, which is that mount shape (wait for the shared client to
  // actually be ready, since AppShell mounts the pane tree independently of the
  // connect() handshake completing) and re-issues this read when the selected
  // host changes - or comes BACK after being away, which is what would otherwise
  // leave this pane on the failure its away host answered with.
  //
  // Once the plugin list has loaded (and only then), the view asks the hub
  // once whether any plugin has an update; nothing polls. The check waits on
  // every plugin's remote, so it starts after the list is on screen and the
  // load does not wait for it.
  useHostScopedLoad(host, async () => {
    await Promise.all([store.getState().fetchMarketplaces(), store.getState().fetchPlugins()]);
    if (store.getState().pluginsError === null) void store.getState().checkPluginUpdates();
  }, [store]);

  // Each selection belongs to the segment whose row opened it, and both
  // selections die with the segment itself: navigating away closes the open
  // sheets rather than leaving them floating over an unrelated surface (the
  // 2026-09-07 rule).
  function handleSegmentChange(segment: SegmentId) {
    setActiveSegment(segment);
    setSelectedMarketplace(null);
    setSelectedPlugin(null);
    setAddingMarketplace(false);
  }

  // The Add control opens the marketplace sheet's own add form: one quiet
  // control at the top of the Plugins list, instead of a form at its bottom.
  // The add sheet belongs to the Plugins segment like every other selection
  // there, so opening it clears both row selections.
  const handleOpenAdd = useCallback(() => {
    setSelectedMarketplace(null);
    setSelectedPlugin(null);
    setAddingMarketplace(true);
  }, []);

  // A marketplace that vanishes takes any plugin sheet opened inside it too:
  // the group is the marketplace, so the page clears a selectedPlugin whose
  // marketplace is gone. The marketplace sheet itself owns the mirrored rule
  // for selectedMarketplace - it closes on its entry's vanish, except its own
  // rename landing - so the page must not prune that selection: between the
  // rename's store update and its onRenamed re-select, the old name is
  // genuinely absent, and a page-side prune would close the sheet mid-rename.
  useEffect(() => {
    if (marketplaces === null) return;
    const marketplaceNames = new Set(marketplaces.map((m) => m.name));
    setSelectedPlugin((current) => (current !== null && !marketplaceNames.has(current.marketplace) ? null : current));
  }, [marketplaces]);

  /** A rename moves the open selections with the renamed marketplace: the
   * sheet re-selects the new name so it stays open, and an open plugin pair
   * follows its marketplace. */
  function handleRenamedMarketplace(oldName: string, newName: string): void {
    setSelectedMarketplace((current) => (current === oldName ? newName : current));
    setSelectedPlugin((current) =>
      current !== null && current.marketplace === oldName ? { plugin: current.plugin, marketplace: newName } : current,
    );
  }

  // Stable closers: both sheets' vanish-close effects list onClose in their
  // deps, so a fresh closure per list publication would refire them on every
  // store change that touched nothing they watch.
  const closeMarketplace = useCallback(() => {
    setSelectedMarketplace(null);
    setAddingMarketplace(false);
  }, []);
  const closePlugin = useCallback(() => setSelectedPlugin(null), []);

  const pluginCount = plugins?.length ?? 0;

  return (
    <section className={CLASS.page}>
      <SegmentedControl
        label="View"
        value={activeSegment}
        onChange={(value) => handleSegmentChange(value as SegmentId)}
        options={[
          { value: "plugins", label: `Plugins (${pluginCount})` },
          { value: "directories", label: "Directories" },
        ]}
        fullWidth
      />
      <p className={CLASS.help}>
        Installation makes a plugin available on this host. Enabled defaults apply to new sessions using the default
        plugin selection; custom launches choose their own plugins. Existing sessions keep their selected plugins.
      </p>
      {pluginsError !== null && (
        <LoadErrorNotice
          label="plugins"
          error={pluginsError}
          retrying={pluginsLoading}
          onRetry={() => void store.getState().fetchPlugins()}
        />
      )}
      {marketplacesError !== null && (
        <LoadErrorNotice
          label="marketplaces"
          error={marketplacesError}
          retrying={marketplacesLoading}
          onRetry={() => void store.getState().fetchMarketplaces()}
        />
      )}
      {activeSegment === "directories" && <PluginsDirsSection host={host} />}
      {/* Either list landing is enough to render the segment: installed
          plugins still list while a failed marketplace read shows its own
          notice - the healthy half stays usable. */}
      {activeSegment === "plugins" &&
        (marketplaces === null && plugins === null ? (
          marketplacesError === null && <Skeleton />
        ) : (
          <PluginsSection
            selectedMarketplace={selectedMarketplace}
            selectedPlugin={selectedPlugin}
            onOpenMarketplace={setSelectedMarketplace}
            onOpenPlugin={setSelectedPlugin}
            onCloseMarketplace={closeMarketplace}
            onClosePlugin={closePlugin}
            onRenamedMarketplace={handleRenamedMarketplace}
            appliedRemovalNames={appliedRemovalNames}
            connectionClient={connectionClient}
            onAppliedRemoval={markAppliedRemoval}
            adding={addingMarketplace}
            onOpenAdd={handleOpenAdd}
          />
        ))}
    </section>
  );
}

export interface MarketplacesPluginsSectionProps {
  /** The host whose own marketplaces and plugins this section edits (component
   *  07b). Defaults to the local hub, so a direct render is today's section. */
  host?: string;
}

/** MarketplacesPluginsSection provides the selected host's extensions store to
 * the whole subtree, so a remote host's marketplaces and plugins are both shown
 * and changed from here - never this hub's. */
export function MarketplacesPluginsSection({ host = LOCAL_HOST }: MarketplacesPluginsSectionProps) {
  return (
    <ExtensionsStoreProvider host={host}>
      <MarketplacesPluginsBody host={host} />
    </ExtensionsStoreProvider>
  );
}

/** MarketplacesPluginsHostScope is the Plugins settings section
 * scoped to the settings route's selected host: the one shared HostPicker plus
 * MarketplacesPluginsSection. */
export function MarketplacesPluginsHostScope() {
  return <HostScopedSurface>{(host) => <MarketplacesPluginsSection host={host} />}</HostScopedSurface>;
}
