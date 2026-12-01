// The one plugin row family: the installed list, the catalog list, and the
// launcher all render from these contextual compositions, so a plugin row's
// shape changes in one place. The rows are pure compositions - the caller
// owns the data (the components cache entry arrives as a prop) and the
// actions; a row never fetches.

import type {
  MarketplaceCatalogPlugin,
  PluginComponents,
  PluginEntry,
  PluginLaunchCandidate,
} from "@evener/appwire-client";
import type { PluginComponentsEntry } from "@evener/appwire-client/state/extensions";
import type { ReactElement } from "react";
import { Button, type CadenceState, Chip, InlineNotice, ListRow, StatusDot, Switch } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { PluginContentsList } from "./PluginContents";
import { countsSummary, hookTotal } from "./pluginCounts";
import styles from "./pluginRow.module.css";
import { handleRowEscape, pluginDetailBodyId } from "./pluginRowFocus";
import { pluginStatusChips } from "./pluginStatusChips";

const CLASS = {
  row: requireClass(styles.row, "pluginRow.module.css", "row"),
  metadata: requireClass(styles.metadata, "pluginRow.module.css", "metadata"),
  source: requireClass(styles.source, "pluginRow.module.css", "source"),
  counts: requireClass(styles.counts, "pluginRow.module.css", "counts"),
  description: requireClass(styles.description, "pluginRow.module.css", "description"),
  inlineBody: requireClass(styles.inlineBody, "pluginRow.module.css", "inlineBody"),
};

// StatusDot's CadenceState has no "warning" state, so broken maps onto
// "failed" (the only failure-family state) rather than inventing a state the
// shared widget doesn't have.
function pluginStatus(plugin: PluginEntry): CadenceState {
  if (plugin.broken) return "failed";
  if (!plugin.enabled) return "ended";
  return "idle";
}

// The counts segment of an installed row's meta: the loaded inventory's
// per-kind totals in the shared vocabulary.
function componentsCounts(components: PluginComponents): string {
  return countsSummary(
    components.skills?.length ?? 0,
    components.agents?.length ?? 0,
    components.commands?.length ?? 0,
    hookTotal(components),
    components.mcpServers?.length ?? 0,
  );
}

export function InstalledPluginRow({
  entry,
  components,
  expanded = false,
  onOpen,
}: {
  entry: PluginEntry;
  components?: PluginComponentsEntry;
  /** Whether this row's detail body is expanded under it. */
  expanded?: boolean;
  onOpen: () => void;
}): ReactElement {
  const chips = pluginStatusChips(entry);
  // Only a loaded cache entry widens the meta: absent, loading and error
  // entries keep the identity-only line - the list-triggered batch fills the
  // cache in, and the row does not fetch.
  const counts = components?.status === "loaded" ? componentsCounts(components.components) : undefined;
  return (
    <ListRow
      data-kind="plugin-row"
      data-mode="installed"
      aria-expanded={expanded}
      aria-controls={expanded ? pluginDetailBodyId(entry.plugin, entry.marketplace) : undefined}
      onKeyDown={(event) => handleRowEscape(event, expanded, onOpen)}
      leading={<StatusDot state={pluginStatus(entry)} />}
      label={entry.plugin}
      chips={chips.length > 0 ? chips : undefined}
      meta={
        <>
          {`@ ${entry.marketplace} · v${entry.version || "unknown"}`}
          {counts !== undefined && (
            <>
              {" "}
              · <span data-kind="plugin-counts">{counts}</span>
            </>
          )}
        </>
      }
      onSelect={onOpen}
    />
  );
}

export function CatalogPluginRow({
  plugin,
  detailBodyId,
  expanded = false,
  installed,
  onOpen,
  onInstall,
  installDisabled,
}: {
  plugin: MarketplaceCatalogPlugin;
  /** The id of this row's detail body when expanded (aria-controls); absent
   * for a caller that never expands the row. */
  detailBodyId?: string;
  /** Whether this row's detail body is expanded under it. */
  expanded?: boolean;
  installed: boolean;
  onOpen: () => void;
  onInstall: () => void;
  installDisabled: boolean;
}): ReactElement {
  return (
    <ListRow
      data-kind="plugin-row"
      data-mode="catalog"
      aria-expanded={expanded}
      aria-controls={expanded ? detailBodyId : undefined}
      onKeyDown={(event) => handleRowEscape(event, expanded, onOpen)}
      label={plugin.name}
      chips={installed ? <Chip kind="installed">Installed</Chip> : undefined}
      meta={<span data-kind="plugin-meta">{[plugin.description, plugin.category].filter(Boolean).join(" · ")}</span>}
      onSelect={onOpen}
      // An installed row has no trailing control, so it stays one whole-row
      // button; a not-installed row splits around the Install control.
      trailingAction={
        installed ? undefined : (
          <Button size="sm" disabled={installDisabled} onClick={onInstall}>
            Install
          </Button>
        )
      }
    />
  );
}

function launcherSource(candidate: PluginLaunchCandidate): string {
  if (candidate.source === "installed" && candidate.marketplace) return `installed from ${candidate.marketplace}`;
  if (candidate.path) return `${candidate.source}: ${candidate.path}`;
  return candidate.source;
}

function describesComponents(components: PluginComponents | undefined): boolean {
  if (components === undefined) return false;
  return (
    (components.skills?.length ?? 0) +
      (components.agents?.length ?? 0) +
      (components.commands?.length ?? 0) +
      (components.hooks?.length ?? 0) +
      (components.mcpServers?.length ?? 0) >
    0
  );
}

/** Launcher rows carry one per-session switch. Their contents and load
 * warnings render beneath it as plain blocks, outside the switch's
 * description, so assistive tech hears the switch's own metadata rather than
 * every component name. */
export function LauncherPluginRow({
  candidate,
  selected,
  removeOnly,
  onToggleSelected,
}: {
  candidate: PluginLaunchCandidate;
  selected: boolean;
  removeOnly: boolean;
  onToggleSelected: (next: boolean) => void;
}): ReactElement {
  const source = launcherSource(candidate);
  const components = candidate.components;
  const warnings = components?.warnings ?? [];
  // A hub that predates inline components omits the field and keeps its
  // counts; a hub that sends one describes a manifest-only plugin as
  // componentless rather than falling back to counts.
  const countsFallback =
    components === undefined
      ? countsSummary(
          candidate.skillCount,
          candidate.agentCount,
          candidate.commandCount,
          candidate.hookCount,
          candidate.mcpCount,
        )
      : describesComponents(components)
        ? undefined
        : "No components";
  return (
    <div className={CLASS.row} data-kind="plugin-row" data-mode="launcher" data-plugin={candidate.name}>
      <Switch
        checked={selected}
        label={candidate.name}
        disabled={removeOnly && !selected}
        onChange={(next) => {
          if (!removeOnly || !next) onToggleSelected(next);
        }}
        description={
          <span className={CLASS.metadata} data-testid="plugin-row-metadata">
            <span className={CLASS.source}>{`${source}${candidate.version ? ` · v${candidate.version}` : ""}`}</span>
            {countsFallback !== undefined && (
              <span className={CLASS.counts} data-kind="plugin-counts">
                {countsFallback}
              </span>
            )}
            {candidate.description && <span className={CLASS.description}>{candidate.description}</span>}
          </span>
        }
      />
      {(describesComponents(components) || warnings.length > 0) && (
        <div className={CLASS.inlineBody} data-kind="plugin-inline-contents">
          {describesComponents(components) && components !== undefined && (
            <PluginContentsList components={components} />
          )}
          {warnings.length > 0 && (
            <InlineNotice tone="danger" live="off" data-reason="load-warnings">
              {warnings.join(" · ")}
            </InlineNotice>
          )}
        </div>
      )}
    </div>
  );
}
