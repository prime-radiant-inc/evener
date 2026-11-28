// Shared About building blocks: the hairline-divided section stack, the 2x2
// metric grid, and the State/Host/Model value recipes that the Overview About
// pane (DetailsPanelBody) and the sidebar session summary hover card compose.
//
// Presentational only: callers own their data and interactions, so the same
// layout cannot drift between the two surfaces.

import type { SessionHost } from "@evener/appwire-client";
import type { ReactNode } from "react";
import { type CadenceState, PropertyList, type PropertyListRow, StatusDot } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./sessionaboutparts.module.css";

const CLASS = {
  stack: requireClass(styles.stack, "sessionaboutparts.module.css", "stack"),
  compact: requireClass(styles.compact, "sessionaboutparts.module.css", "compact"),
  group: requireClass(styles.group, "sessionaboutparts.module.css", "group"),
  headerTitle: requireClass(styles.headerTitle, "sessionaboutparts.module.css", "headerTitle"),
  stateValue: requireClass(styles.stateValue, "sessionaboutparts.module.css", "stateValue"),
  stateDot: requireClass(styles.stateDot, "sessionaboutparts.module.css", "stateDot"),
  stateMuted: requireClass(styles.stateMuted, "sessionaboutparts.module.css", "stateMuted"),
  stateAttention: requireClass(styles.stateAttention, "sessionaboutparts.module.css", "stateAttention"),
  stateDanger: requireClass(styles.stateDanger, "sessionaboutparts.module.css", "stateDanger"),
  metricGrid: requireClass(styles.metricGrid, "sessionaboutparts.module.css", "metricGrid"),
  metricCell: requireClass(styles.metricCell, "sessionaboutparts.module.css", "metricCell"),
  metricLabel: requireClass(styles.metricLabel, "sessionaboutparts.module.css", "metricLabel"),
  metricLabelCapitalize: requireClass(
    styles.metricLabelCapitalize,
    "sessionaboutparts.module.css",
    "metricLabelCapitalize",
  ),
  metricValue: requireClass(styles.metricValue, "sessionaboutparts.module.css", "metricValue"),
  value: requireClass(styles.value, "sessionaboutparts.module.css", "value"),
  wrapValue: requireClass(styles.wrapValue, "sessionaboutparts.module.css", "wrapValue"),
  copyableValue: requireClass(styles.copyableValue, "sessionaboutparts.module.css", "copyableValue"),
  effortInline: requireClass(styles.effortInline, "sessionaboutparts.module.css", "effortInline"),
  hostOffline: requireClass(styles.hostOffline, "sessionaboutparts.module.css", "hostOffline"),
};

/** The shared `.group` recipe, for a caller-owned `<section>` that must sit in
 * the same hairline-divided stack as the composed groups (DetailsPanel's
 * interactive Goal section). */
export const SESSION_ABOUT_GROUP_CLASS = CLASS.group;

function present<T>(items: readonly (T | null | undefined | false)[]): T[] {
  return items.filter((item): item is T => Boolean(item));
}

function classes(...names: (string | false | undefined)[]): string {
  return names.filter(Boolean).join(" ");
}

/** The vertical stack every About surface shares: groups divided by hairlines,
 * in a card width when `compact`, and carrying the session state for callers
 * that style by it. */
export function SessionAboutStack({
  compact = false,
  dataState,
  children,
}: {
  compact?: boolean;
  dataState?: CadenceState;
  children: ReactNode;
}) {
  return (
    <div className={classes(CLASS.stack, compact && CLASS.compact)} data-state={dataState}>
      {children}
    </div>
  );
}

/** One labelled section of the stack. */
export function SessionAboutGroup({ label, children }: { label: string; children: ReactNode }) {
  return (
    <section className={CLASS.group} aria-label={label}>
      {children}
    </section>
  );
}

/** A group of read-only facts, rendered inline and omitted entirely when every
 * row is absent so a quiet session leaves no empty list or stray hairline. */
export function SessionAboutPropertyGroup({
  label,
  rows,
}: {
  label: string;
  rows: readonly (PropertyListRow | null | undefined | false)[];
}) {
  const presentRows = present(rows);
  if (presentRows.length === 0) return null;
  return (
    <SessionAboutGroup label={label}>
      <PropertyList layout="inline" rows={presentRows} />
    </SessionAboutGroup>
  );
}

export interface SessionMetricItem {
  key: string;
  label: string;
  value: ReactNode;
  testId?: string;
  scope?: string;
  capitalizeLabel?: boolean;
}

/** About's 2x2 metric grid; absent items are dropped and an all-absent list
 * renders nothing at all. */
export function SessionMetricGrid({ items }: { items: readonly (SessionMetricItem | null | undefined | false)[] }) {
  const presentItems = present(items);
  if (presentItems.length === 0) return null;
  return (
    <dl className={CLASS.metricGrid}>
      {presentItems.map((item) => (
        <div key={item.key} className={CLASS.metricCell}>
          <dt className={item.capitalizeLabel ? CLASS.metricLabelCapitalize : CLASS.metricLabel}>{item.label}</dt>
          <dd className={CLASS.metricValue} data-testid={item.testId} data-scope={item.scope}>
            {item.value}
          </dd>
        </div>
      ))}
    </dl>
  );
}

/** A property row whose value wears About's shared value recipe; a copy action
 * sits beside a wrapping value so the whole fact stays readable. */
export function sessionDetailRow(
  label: string,
  value: ReactNode,
  options: { testId?: string; mono?: boolean; wrap?: boolean; copyAction?: ReactNode; title?: string } = {},
): PropertyListRow {
  const { testId, mono = false, wrap = true, copyAction, title } = options;
  return {
    label,
    mono,
    wrap,
    value: copyAction ? (
      <span className={CLASS.copyableValue}>
        <span className={CLASS.wrapValue} data-testid={testId} title={title}>
          {value}
        </span>
        {copyAction}
      </span>
    ) : (
      <span className={CLASS.value} data-testid={testId} title={title}>
        {value}
      </span>
    ),
  };
}

/** One session state as About shows it: a single decorative dot and the
 * caller's status text, with the semantic tone carried on `data-hue` so the
 * caller's own words stay the only copy in the row. */
export function SessionStateValue({
  state,
  text,
  testId,
  statusKind,
  tone,
  muted = false,
}: {
  state: CadenceState;
  text: ReactNode;
  testId?: string;
  statusKind?: string;
  tone?: "attention" | "danger";
  muted?: boolean;
}) {
  const toneClass = tone === "attention" ? CLASS.stateAttention : tone === "danger" ? CLASS.stateDanger : undefined;
  return (
    <span
      className={classes(CLASS.stateValue, muted && CLASS.stateMuted, toneClass)}
      data-testid={testId}
      data-status-kind={statusKind}
      data-hue={tone}
    >
      <span className={CLASS.stateDot}>
        <StatusDot state={state} decorative />
      </span>
      <span>{text}</span>
    </span>
  );
}

/** A host as About shows it: its manifest label, with the danger `offline`
 * marker only when the host is known to be down (never for `null`). */
export function SessionHostValue({ host }: { host: SessionHost }) {
  return (
    <>
      <span>{host.label}</span>
      {host.online === false ? (
        <span className={CLASS.hostOffline} data-testid="session-details-host-state" data-online="false">
          offline
        </span>
      ) : null}
    </>
  );
}

/** A model label with its effort readout appended only when one is known. */
export function SessionModelValue({ label, effort }: { label: string; effort?: string | null }) {
  return (
    <>
      <span>{label}</span>
      {effort ? (
        <span className={CLASS.effortInline} data-testid="session-details-effort">
          {effort}
        </span>
      ) : null}
    </>
  );
}

/** The shared card header: the full session title leading, then the one live
 * status line. Both wrap across the card rather than truncating. */
export function SessionAboutHeader({
  title,
  state,
  statusText,
  statusKind,
  statusTestId,
  statusTone,
}: {
  title: string;
  state: CadenceState;
  statusText: ReactNode;
  statusKind?: string;
  statusTestId?: string;
  statusTone?: "attention" | "danger";
}) {
  return (
    <section className={CLASS.group} aria-label="Summary">
      <div className={CLASS.headerTitle}>{title}</div>
      <SessionStateValue
        state={state}
        text={statusText}
        testId={statusTestId}
        statusKind={statusKind}
        tone={statusTone}
      />
    </section>
  );
}
