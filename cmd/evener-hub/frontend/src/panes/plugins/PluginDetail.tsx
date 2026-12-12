import type { ReactNode } from "react";
import { PropertyList, type PropertyListRow } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import styles from "./pluginDetail.module.css";

const CLASS = {
  description: requireClass(styles.description, "pluginDetail.module.css", "description"),
  chips: requireClass(styles.chips, "pluginDetail.module.css", "chips"),
  metadata: requireClass(styles.metadata, "pluginDetail.module.css", "metadata"),
  controls: requireClass(styles.controls, "pluginDetail.module.css", "controls"),
};

export interface PluginMetadataRow extends PropertyListRow {
  kind: "version" | "marketplace" | "source" | "author";
}

/** The metadata rows every plugin detail renders. Callers format the values
 * (the version prefix, the marketplace source label) and omit a fact they do
 * not have, so the one place that orders and types the rows stays shared. */
export function pluginMetadataRows({
  version,
  marketplace,
  source,
  author,
}: {
  version?: string;
  marketplace?: string;
  source?: string;
  author?: string;
}): PluginMetadataRow[] {
  const rows: PluginMetadataRow[] = [];
  if (version !== undefined) rows.push({ kind: "version", label: "Version", value: version, mono: true });
  if (marketplace !== undefined) rows.push({ kind: "marketplace", label: "Marketplace", value: marketplace });
  if (source !== undefined) rows.push({ kind: "source", label: "Source", value: source, mono: true });
  if (author !== undefined) rows.push({ kind: "author", label: "Author", value: author });
  return rows;
}

export interface PluginDetailProps {
  mode: "installed" | "catalog";
  description?: string;
  chips?: ReactNode;
  contents?: ReactNode;
  metadata: PluginMetadataRow[];
  children?: ReactNode;
}

/** Every plugin detail mode shares presentation: the content composition a
 * detail sheet renders. The caller owns reads and contextual actions, never
 * a second body. */
export function PluginDetail({ mode, description, chips, contents, metadata, children }: PluginDetailProps) {
  return (
    <div data-kind="plugin-detail" data-mode={mode}>
      {chips !== undefined && <div className={CLASS.chips}>{chips}</div>}
      {description !== undefined && <p className={CLASS.description}>{description}</p>}
      {contents}
      <div className={CLASS.metadata} data-kind="plugin-metadata">
        <PropertyList
          rows={metadata.map(({ kind, ...row }) => ({
            ...row,
            value: <span data-kind={`plugin-${kind}`}>{row.value}</span>,
          }))}
        />
      </div>
      {children !== undefined && <div className={CLASS.controls}>{children}</div>}
    </div>
  );
}
