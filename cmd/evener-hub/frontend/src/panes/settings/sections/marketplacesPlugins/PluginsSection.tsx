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
// - the Add form below the groups - and the one shared install confirm sits
// behind the plugin sheet's footer Install.

import type { AppwireClientLike, MarketplaceEntry, MarketplaceSourceInput, PluginEntry } from "@evener/appwire-client";
import { marketplaceSourceLabel, marketplaceSourceTakesRef } from "@evener/appwire-client";
import { pluginComponentsKey } from "@evener/appwire-client/state/extensions";
import { type FormEvent, useEffect, useId, useRef, useState } from "react";
import type { MarketplaceCatalogEntry } from "../../../../stores/extensions";
import {
  Button,
  Card,
  Chip,
  ConfirmDialog,
  Disclosure,
  EmptyState,
  FormRow,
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
import { MarketplaceSourceFields, type MarketplaceSourceValue } from "./marketplaceSourceFields";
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
  addForm: requireClass(styles.addForm, "marketplacesPlugins.module.css", "addForm"),
  formActions: requireClass(styles.formActions, "marketplacesPlugins.module.css", "formActions"),
  addActionRow: requireClass(styles.addActionRow, "marketplacesPlugins.module.css", "addActionRow"),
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
 * above it, the plain count otherwise. */
function foldSummaryText(name: string, installedAbove: number, folded: number, loaded: boolean): string {
  if (!loaded) return "Catalog";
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
  // A closed fold with nothing left to show is skipped outright - it would
  // read "0 more" and expand to nothing; an OPEN one keeps its place, so a
  // catalog that lands empty says so under the fold instead of vanishing.
  // Under a narrowing query the same skip hides a fold with no match left.
  const showFold = header !== null && (cache?.status !== "loaded" || shownFolded.length > 0 || (open && !narrow));
  const summary = foldSummaryText(name, shownInstalled.length, shownFolded.length, cache?.status === "loaded");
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
                <EmptyState size="compact" reason="empty" title="This marketplace has no more plugins." />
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
}: PluginsSectionProps) {
  const store = useExtensionsHostStore();
  const marketplaces = useExtensionsHostState((s) => s.marketplaces) ?? [];
  const marketplacesAbsent = useExtensionsHostState((s) => s.marketplaces === null);
  const plugins = useExtensionsHostState((s) => s.plugins) ?? [];
  const browseCatalogs = useExtensionsHostState((s) => s.browseCatalogs);
  const hubWriteBusy = useExtensionsHostState((s) => s.hubWriteBusy);
  const pluginsUnavailable = useExtensionsHostState(selectPluginsUnavailable);
  const readUnavailable = useExtensionsHostState((s) => s.marketplacesError !== null || s.marketplacesLoading);
  const toasts = useToasts();

  const [filterQuery, setFilterQuery] = useState("");
  const [filterLoading, setFilterLoading] = useState(false);
  const [pendingInstall, setPendingInstall] = useState<{ plugin: string; marketplace: string } | null>(null);

  const [addOpen, setAddOpen] = useState(false);
  const [source, setSource] = useState<MarketplaceSourceValue>({ kind: "url", url: "", repo: "", path: "" });
  const [refValue, setRefValue] = useState("");
  const [nameValue, setNameValue] = useState("");

  const refId = useId();
  const nameId = useId();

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

  function resetAddForm() {
    setSource({ kind: "url", url: "", repo: "", path: "" });
    setRefValue("");
    setNameValue("");
  }

  function buildSource(): MarketplaceSourceInput {
    const ref = refValue.trim();
    if (source.kind === "github") return { kind: "github", repo: source.repo.trim(), ...(ref ? { ref } : {}) };
    if (source.kind === "directory") return { kind: "directory", path: source.path.trim() };
    return { kind: "url", url: source.url.trim(), ...(ref ? { ref } : {}) };
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (readUnavailable || hubWriteBusy) return;
    const trimmedName = nameValue.trim();
    try {
      await store.getState().addMarketplace({ name: trimmedName, source: buildSource() });
      setAddOpen(false);
      resetAddForm();
      toasts.push("success", `Added marketplace${trimmedName ? ` ${trimmedName}` : ""}`);
    } catch (err) {
      toasts.push("error", writeFailureText(err, "Add marketplace failed"));
    }
  }

  function handleCancelAdd() {
    setAddOpen(false);
    resetAddForm();
  }

  const pendingSource =
    pendingInstall !== null ? marketplaces.find((m) => m.name === pendingInstall.marketplace)?.source : undefined;

  return (
    <section className={CLASS.section}>
      <div className={CLASS.filterRow}>
        <Input
          value={filterQuery}
          onChange={(event) => setFilterQuery(event.target.value)}
          placeholder="Filter plugins and marketplaces…"
        />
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
        <EmptyState size="compact" reason="empty" title="No marketplaces yet. Add one below." />
      )}
      {trimmedQuery !== "" && groups.length > 0 && !anyMatch && (
        <EmptyState size="compact" title={`No plugins match "${trimmedQuery}".`} />
      )}
      {addOpen ? (
        <Card variant="outlined">
          <form className={CLASS.addForm} onSubmit={(event) => void handleSubmit(event)}>
            <MarketplaceSourceFields
              value={source}
              onChange={(patch) => setSource((current) => ({ ...current, ...patch }))}
            />
            {marketplaceSourceTakesRef(source.kind) && (
              <FormRow
                label="Branch or tag (optional)"
                htmlFor={refId}
                help="Defaults to the repository's default branch."
              >
                <Input
                  id={refId}
                  value={refValue}
                  onChange={(event) => setRefValue(event.target.value)}
                  placeholder="main"
                />
              </FormRow>
            )}
            <FormRow label="Name (optional)" htmlFor={nameId} help="Defaults to the marketplace's own name.">
              <Input
                id={nameId}
                value={nameValue}
                onChange={(event) => setNameValue(event.target.value)}
                placeholder="defaults to the marketplace's own name"
              />
            </FormRow>
            <div className={CLASS.formActions}>
              <Button type="submit" disabled={hubWriteBusy || readUnavailable}>
                Add
              </Button>
              <Button type="button" variant="quiet" onClick={handleCancelAdd} disabled={hubWriteBusy}>
                Cancel
              </Button>
            </div>
          </form>
        </Card>
      ) : (
        <div className={CLASS.addActionRow}>
          <Button variant="quiet" onClick={() => setAddOpen(true)}>
            + Add marketplace
          </Button>
        </div>
      )}
      <MarketplaceSheet
        marketplaceName={selectedMarketplace}
        open={selectedMarketplace !== null}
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
