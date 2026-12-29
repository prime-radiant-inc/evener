// PluginsSection: the unified Plugins segment (Jesse 2026-12-07/08) - plugins
// organized by marketplace. Each marketplace is one group: the credentials
// picker's group-label shape (caption name, kind chip, mono source, closed by
// a rule) with the marketplace's management as one explicit quiet Manage
// control, so a marketplace never reads as a peer of its plugins. Installed
// plugins list flat under the header; the uninstalled catalog folds behind
// one row per marketplace, and a search query expands every fold. Installed
// plugins whose marketplace registration is gone keep their own group - the
// remove confirm promises they stay installed - with nothing to manage and no
// catalog behind it. The marketplaces segment is gone: adding lives here too
// - one quiet control at the top of the list opens the marketplace sheet's
// own add form - and the one shared install confirm sits behind the plugin
// sheet's footer Install.

import type { AppwireClientLike, MarketplaceEntry, PluginEntry } from "@evener/appwire-client";
import { marketplaceSourceLabel } from "@evener/appwire-client";
import { pluginComponentsKey } from "@evener/appwire-client/state/extensions";
import { useEffect, useRef, useState } from "react";
import type { MarketplaceCatalogEntry } from "../../../../stores/extensions";
import {
  Button,
  Chip,
  ConfirmDialog,
  Disclosure,
  EmptyState,
  InlineNotice,
  Input,
  Loader,
  useToasts,
} from "../../../../widgets";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { CatalogPluginRow, InstalledPluginRow } from "../../../plugins/PluginRow";
import { marketplaceMatchesQuery, pluginMatchesQuery } from "../../../plugins/pluginSearch";
import { writeFailureText } from "../../../plugins/writeFailure";
import { selectPluginsUnavailable, useExtensionsHostState, useExtensionsHostStore } from "./hostStore";
import { MarketplaceSheet } from "./MarketplaceSheet";
import styles from "./marketplacesPlugins.module.css";
import { PluginDetailSheet, type PluginDetailTarget } from "./PluginDetailSheet";

const CLASS = {
  section: requireClass(styles.section, "marketplacesPlugins.module.css", "section"),
  filterRow: requireClass(styles.filterRow, "marketplacesPlugins.module.css", "filterRow"),
  groups: requireClass(styles.groups, "marketplacesPlugins.module.css", "groups"),
  group: requireClass(styles.group, "marketplacesPlugins.module.css", "group"),
  groupHeaderLine: requireClass(styles.groupHeaderLine, "marketplacesPlugins.module.css", "groupHeaderLine"),
  groupHeaderName: requireClass(styles.groupHeaderName, "marketplacesPlugins.module.css", "groupHeaderName"),
  groupHeaderSource: requireClass(styles.groupHeaderSource, "marketplacesPlugins.module.css", "groupHeaderSource"),
  treeChildren: requireClass(styles.treeChildren, "marketplacesPlugins.module.css", "treeChildren"),
};

const FILTER_DEBOUNCE_MS = 150;

export interface PluginsSectionProps {
  /** The marketplace whose sheet is open, or null. */
  selectedMarketplace: string | null;
  /** The plugin whose sheet is open, or null. */
  selectedPlugin: PluginDetailTarget | null;
  onOpenMarketplace: (name: string) => void;
  onOpenPlugin: (target: PluginDetailTarget) => void;
  onCloseMarketplace: () => void;
  onClosePlugin: () => void;
  onRenamedMarketplace: (oldName: string, newName: string) => void;
  /** Applied removals survive sheet dismissal and failed reconciliation until
   * the owning connection publishes a fresh authoritative list. */
  appliedRemovalNames: ReadonlySet<string>;
  /** The client identity that owned this render's mutation. */
  connectionClient: AppwireClientLike | null;
  /** Records a completed registry removal for the owning connection only. */
  onAppliedRemoval: (name: string, owner: AppwireClientLike | null, publicationVersion: number) => void;
  /** True while the page holds the marketplace sheet's add form open. */
  adding?: boolean;
  /** Opens the marketplace sheet's add form: the one Add control, at the
   * top of this segment's list. */
  onOpenAdd: () => void;
}

/** One shared predicate the groups and the segment agree on, so the
 * not-found EmptyState never renders beside a match. A catalog that has not
 * settled cannot rule its group out. */
function groupMatchesQuery(
  name: string,
  installed: PluginEntry[],
  catalog: MarketplaceCatalogEntry | undefined,
  query: string,
): boolean {
  if (query === "") return true;
  if (marketplaceMatchesQuery(name, query)) return true;
  if (installed.some((p) => pluginMatchesQuery(p, query))) return true;
  if (catalog === undefined || catalog.status !== "loaded") return true;
  return catalog.plugins.some((p) => pluginMatchesQuery(p, query));
}

/** An orphan group's catalog answer: its marketplace registration is gone, so
 * nothing is pending behind it and its filter answer comes from its name and
 * its installed rows alone. */
const NO_CATALOG: MarketplaceCatalogEntry = { status: "loaded", plugins: [] };

/** The fold's summary names what remains to install: uncounted until the
 * catalog loads, the count with the group's name when installed rows sit
 * above it, the plain count otherwise. A query that hides every remaining
 * catalog plugin is a no-matches state, not an empty catalog. */
function foldSummaryText(
  name: string,
  installedAbove: number,
  folded: number,
  loaded: boolean,
  hiddenByFilter: boolean,
): string {
  if (!loaded) return "Catalog";
  if (hiddenByFilter) return "No matches";
  // A catalog that landed empty answers zero: the count stands on its own
  // instead of reading "0 more from <name>" under the rows above it.
  if (folded === 0) return `Catalog (0)`;
  return installedAbove > 0 ? `${folded} more from ${name}` : `Catalog (${folded})`;
}

/** One marketplace's group: the header line, its installed rows flat, and the
 * uninstalled catalog behind one fold. */
function PluginGroup({
  header,
  name,
  installed,
  query,
  selectedPlugin,
  sheetOpen,
  onOpenMarketplace,
  onOpenPlugin,
}: {
  /** The registered marketplace, or null for an orphan group - installed
   * plugins whose marketplace registration is gone. An orphan keeps the
   * group shape (header, flat rows, the sheet opener) but has nothing to
   * manage and no catalog to fold. */
  header: MarketplaceEntry | null;
  name: string;
  installed: PluginEntry[];
  query: string;
  selectedPlugin: PluginDetailTarget | null;
  sheetOpen: boolean;
  onOpenMarketplace: (name: string) => void;
  onOpenPlugin: (target: PluginDetailTarget) => void;
}) {
  const store = useExtensionsHostStore();
  const browseCatalogs = useExtensionsHostState((s) => s.browseCatalogs);
  const pluginComponents = useExtensionsHostState((s) => s.pluginComponents);
  const [userOpen, setUserOpen] = useState(false);
  const open = query !== "" || userOpen;
  const cache = browseCatalogs.get(name);

  // An explicit open fetches immediately. A query alone only forces the fold
  // VISUALLY open: the debounced settle below owns a query-driven catalog's
  // request - and its reread after a retirement - so one stray keystroke
  // cannot start a browse (a clone, for seeded sources) the user has not
  // committed to. An orphan group never asks: there is no marketplace
  // registration to browse.
  useEffect(() => {
    if (!userOpen || header === null) return;
    if (cache === undefined) void store.getState().browseMarketplace(name);
  }, [userOpen, header, cache, name, store]);

  const installedNames = new Set(installed.map((entry) => entry.plugin));
  const folded = cache?.status === "loaded" ? cache.plugins.filter((p) => !installedNames.has(p.name)) : [];
  // A query that names this marketplace keeps its whole group; any other
  // query narrows both lists to the matches, the way find-a-plugin expects.
  const narrow = query !== "" && !marketplaceMatchesQuery(name, query);
  // A catalog entry carries the description and category an installed plugin's
  // own fields lack, so a query that matches the catalog entry keeps the
  // installed row visible too: the fold excludes installed plugins, and the
  // group counts that entry as a match.
  const catalogEntryOf = (pluginName: string): { name: string; description?: string; category?: string } | undefined =>
    cache?.status === "loaded" ? cache.plugins.find((p) => p.name === pluginName) : undefined;
  const shownInstalled = narrow
    ? installed.filter((p) => {
        const entry = catalogEntryOf(p.plugin);
        return pluginMatchesQuery(p, query) || (entry !== undefined && pluginMatchesQuery(entry, query));
      })
    : installed;
  const shownFolded =
    narrow && cache?.status === "loaded" ? folded.filter((p) => pluginMatchesQuery(p, query)) : folded;
  // Filter-induced emptiness: the catalog still has installable plugins, but
  // the active query matches none of them.
  const hiddenByFilter = narrow && cache?.status === "loaded" && folded.length > 0 && shownFolded.length === 0;
  // A closed fold hides only under a narrowing query with nothing left to
  // show; at rest it keeps its place - a catalog that landed empty says so
  // under its fold ("Catalog (0)") instead of vanishing after the user has
  // looked inside, and a fold the user opened keeps its place under a
  // query too (the query's own visual forced-open does not).
  const showFold = header !== null && (cache?.status !== "loaded" || shownFolded.length > 0 || userOpen || !narrow);
  const summary = foldSummaryText(
    name,
    shownInstalled.length,
    shownFolded.length,
    cache?.status === "loaded",
    hiddenByFilter,
  );
  /** One pair-selection test for both row kinds: the open sheet names this
   * marketplace and this plugin. */
  const isSelected = (pluginName: string): boolean =>
    selectedPlugin !== null && selectedPlugin.plugin === pluginName && selectedPlugin.marketplace === name;

  return (
    // The tests' group handle: groups carry no other name-keyed locator (the
    // header, the fold, and the rows each carry their own accessible name).
    <div className={CLASS.group} data-marketplace={name}>
      <div className={CLASS.groupHeaderLine}>
        <span className={CLASS.groupHeaderName}>{name}</span>
        {header !== null && (
          <>
            <Chip>{header.source.kind}</Chip>
            <span className={CLASS.groupHeaderSource}>{marketplaceSourceLabel(header.source)}</span>
            <Button
              variant="quiet"
              size="sm"
              aria-current={sheetOpen ? "true" : undefined}
              aria-label={`Manage ${name}`}
              onClick={() => onOpenMarketplace(name)}
            >
              Manage
            </Button>
          </>
        )}
      </div>
      {shownInstalled.map((entry) => (
        <InstalledPluginRow
          key={`${entry.plugin}/${entry.marketplace}`}
          entry={entry}
          components={pluginComponents.get(pluginComponentsKey(entry))}
          selected={isSelected(entry.plugin)}
          onOpen={() => onOpenPlugin({ plugin: entry.plugin, marketplace: name })}
        />
      ))}
      {showFold && (
        <Disclosure open={open} onOpenChange={setUserOpen} summary={summary} summaryAriaLabel={() => `${name} catalog`}>
          <ul aria-label={`${name} catalog`} className={CLASS.treeChildren}>
            {!cache || cache.status === "loading" ? (
              <li>
                <Loader label="Loading" />
              </li>
            ) : cache.status === "error" ? (
              <li>
                <InlineNotice tone="danger">{`Failed to browse: ${cache.error}`}</InlineNotice>
              </li>
            ) : shownFolded.length === 0 ? (
              <li>
                {hiddenByFilter ? (
                  <EmptyState size="compact" title="No plugins match this filter." />
                ) : (
                  <EmptyState size="compact" reason="empty" title="This marketplace has no more plugins." />
                )}
              </li>
            ) : (
              shownFolded.map((p) => (
                <li key={p.name}>
                  <CatalogPluginRow
                    plugin={p}
                    installed={installedNames.has(p.name)}
                    selected={isSelected(p.name)}
                    onOpen={() => onOpenPlugin({ plugin: p.name, marketplace: name })}
                  />
                </li>
              ))
            )}
          </ul>
        </Disclosure>
      )}
    </div>
  );
}

export function PluginsSection({
  selectedMarketplace,
  selectedPlugin,
  onOpenMarketplace,
  onOpenPlugin,
  onCloseMarketplace,
  onClosePlugin,
  onRenamedMarketplace,
  appliedRemovalNames,
  connectionClient,
  onAppliedRemoval,
  adding = false,
  onOpenAdd,
}: PluginsSectionProps) {
  const store = useExtensionsHostStore();
  const marketplaces = useExtensionsHostState((s) => s.marketplaces) ?? [];
  const marketplacesAbsent = useExtensionsHostState((s) => s.marketplaces === null);
  const plugins = useExtensionsHostState((s) => s.plugins) ?? [];
  const browseCatalogs = useExtensionsHostState((s) => s.browseCatalogs);
  const hubWriteBusy = useExtensionsHostState((s) => s.hubWriteBusy);
  const pluginsUnavailable = useExtensionsHostState(selectPluginsUnavailable);
  const toasts = useToasts();

  const [filterQuery, setFilterQuery] = useState("");
  const [filterLoading, setFilterLoading] = useState(false);
  const [pendingInstall, setPendingInstall] = useState<{ plugin: string; marketplace: string } | null>(null);

  const trimmedQuery = filterQuery.trim();
  const query = trimmedQuery.toLowerCase();

  // Debounced filter-driven catalog settle: a non-empty query, 150ms after
  // the last keystroke, waits for every marketplace whose catalog is not
  // settled yet (loading the uncached ones itself - the Loader shows
  // tree-wide meanwhile). The query expands every fold on its own; this
  // settle only clears the tree-wide loading face once the catalogs the
  // matches depend on have answered. A query-driven fold's own request -
  // first load and reread after a retirement - belongs to this path too, so
  // browseCatalogs is the staleness key the re-ask reads through, not a body
  // read.
  const filterGeneration = useRef(0);
  // biome-ignore lint/correctness/useExhaustiveDependencies: browseCatalogs is the staleness key for a query-driven fold's reread, not a body read - the retire the re-ask exists for is what the dep is for
  useEffect(() => {
    if (trimmedQuery === "") {
      // A cleared query retires any settle still in flight, so a fresh query
      // never starts under the old settle's loading face.
      filterGeneration.current += 1;
      setFilterLoading(false);
      return;
    }
    const timer = setTimeout(() => {
      void (async () => {
        // The generation counter is the one staleness gate: a newer keystroke
        // bumps it, and only the newest settle may clear the loading face.
        const generation = ++filterGeneration.current;
        try {
          const current = store.getState().marketplaces ?? [];
          const unsettled = current.filter((m) => {
            const cache = store.getState().browseCatalogs.get(m.name);
            return cache === undefined || cache.status === "loading";
          });
          if (unsettled.length > 0) {
            setFilterLoading(true);
            await Promise.all(unsettled.map((m) => store.getState().browseMarketplace(m.name)));
          }
        } finally {
          if (filterGeneration.current === generation) setFilterLoading(false);
        }
      })();
    }, FILTER_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
    };
  }, [trimmedQuery, store, browseCatalogs]);

  function isInstalled(plugin: string, marketplace: string): boolean {
    return plugins.some((p) => p.plugin === plugin && p.marketplace === marketplace);
  }

  async function handleConfirmInstall() {
    const target = pendingInstall;
    if (target === null || pluginsUnavailable) return;
    // Installed since the confirm opened - here or from another client: the
    // confirm's work is already done, and a second install call is not.
    if (isInstalled(target.plugin, target.marketplace)) {
      setPendingInstall(null);
      return;
    }
    try {
      await store.getState().installPlugin(target.plugin, target.marketplace);
      toasts.push("success", `Installed ${target.plugin}`);
      setPendingInstall(null);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Install failed"));
    }
  }

  // Installed plugins whose marketplace registration is gone keep their own
  // group under the name they answer to: the remove confirm promises they
  // stay installed, and the segment's count already includes them. An orphan
  // group has nothing to manage and no catalog to fold.
  const registeredNames = new Set(marketplaces.map((m) => m.name));
  const orphanNames = [
    ...new Set(plugins.filter((p) => !registeredNames.has(p.marketplace)).map((p) => p.marketplace)),
  ];
  const groups: { header: MarketplaceEntry | null; name: string; installed: PluginEntry[] }[] = [
    ...marketplaces.map((m) => ({
      header: m,
      name: m.name,
      installed: plugins.filter((p) => p.marketplace === m.name),
    })),
    ...orphanNames.map((name) => ({ header: null, name, installed: plugins.filter((p) => p.marketplace === name) })),
  ];
  // One matching pass: the visible groups ARE the matches, so the not-found
  // EmptyState reads off the same filter the groups render from. An orphan
  // group answers from its name and its installed rows alone.
  const visibleGroups =
    trimmedQuery === ""
      ? groups
      : groups.filter((g) =>
          groupMatchesQuery(g.name, g.installed, g.header === null ? NO_CATALOG : browseCatalogs.get(g.name), query),
        );
  const anyMatch = trimmedQuery === "" || visibleGroups.length > 0;

  const pendingSource =
    pendingInstall !== null ? marketplaces.find((m) => m.name === pendingInstall.marketplace)?.source : undefined;

  return (
    <section className={CLASS.section}>
      <div className={CLASS.filterRow}>
        <Input
          fill
          value={filterQuery}
          onChange={(event) => setFilterQuery(event.target.value)}
          aria-label="Filter plugins and marketplaces"
          placeholder="Filter plugins and marketplaces…"
        />
        <Button variant="quiet" size="sm" onClick={onOpenAdd}>
          + Add marketplace
        </Button>
      </div>
      {trimmedQuery !== "" && filterLoading && <Loader label="Loading marketplaces" />}
      {groups.length > 0 ? (
        <div className={CLASS.groups}>
          {visibleGroups.map((g) => (
            <PluginGroup
              key={g.name}
              header={g.header}
              name={g.name}
              installed={g.installed}
              query={query}
              selectedPlugin={selectedPlugin}
              sheetOpen={selectedMarketplace === g.name}
              onOpenMarketplace={onOpenMarketplace}
              onOpenPlugin={onOpenPlugin}
            />
          ))}
        </div>
      ) : marketplacesAbsent ? null : (
        <EmptyState size="compact" reason="empty" title="No marketplaces yet. Add one at the top." />
      )}
      {trimmedQuery !== "" && groups.length > 0 && !anyMatch && (
        <EmptyState size="compact" title={`No plugins match "${trimmedQuery}".`} />
      )}
      <MarketplaceSheet
        marketplaceName={selectedMarketplace}
        adding={adding}
        open={selectedMarketplace !== null || adding}
        onClose={onCloseMarketplace}
        onRenamed={onRenamedMarketplace}
        appliedRemovalNames={appliedRemovalNames}
        connectionClient={connectionClient}
        onAppliedRemoval={onAppliedRemoval}
      />
      <PluginDetailSheet
        target={selectedPlugin}
        open={selectedPlugin !== null}
        onClose={onClosePlugin}
        onInstall={() => {
          if (selectedPlugin !== null) {
            setPendingInstall({ plugin: selectedPlugin.plugin, marketplace: selectedPlugin.marketplace });
          }
        }}
      />
      <ConfirmDialog
        open={pendingInstall !== null}
        title="Install plugin"
        confirmLabel="Install"
        destructive={false}
        busy={hubWriteBusy || pluginsUnavailable}
        onConfirm={() => void handleConfirmInstall()}
        onCancel={() => setPendingInstall(null)}
      >
        {pendingInstall !== null && (
          <>
            <p>{`Install "${pendingInstall.plugin}" from ${pendingInstall.marketplace}? This makes it available on this host. New sessions use their launch's plugin selection; existing sessions keep theirs.`}</p>
            {pendingSource !== undefined && <p>{`Source: ${marketplaceSourceLabel(pendingSource)}`}</p>}
          </>
        )}
      </ConfirmDialog>
    </section>
  );
}
