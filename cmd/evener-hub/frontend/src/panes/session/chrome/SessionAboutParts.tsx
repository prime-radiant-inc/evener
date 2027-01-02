// Shared About building blocks: the hairline-divided section stack, the two-column
// metric grid, and the State/Host/Model value recipes that the Overview About
// pane (DetailsPanelBody) and the sidebar session summary hover card compose.
//
// Presentational only: callers own their data and interactions, so the same
// layout cannot drift between the two surfaces.

import {
  formatTokenCount,
  type NavigationTaskProgress,
  normalizeWireState,
  type SessionHost,
  type ThreadModel,
  taskSettledCount,
} from "@evener/appwire-client";
import { taskLine } from "@evener/appwire-client/state/navigation";
import { type ReactNode, useId } from "react";
import { type GitLocation, sessionGitIdentity } from "../../../shell/gitLocation";
import { type CadenceState, Meter, PropertyList, type PropertyListRow, StatusDot, Timestamp } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { formatTimestamp, sessionTokens, tokenUnitLabel } from "./detailsAccounting";
import styles from "./sessionaboutparts.module.css";
import {
  assumedWindowMark,
  contextTone,
  effectiveContextStatus,
  formatWorkDuration,
  totalWorkMillis,
} from "./statusFormat";

const CLASS = {
  stack: requireClass(styles.stack, "sessionaboutparts.module.css", "stack"),
  compact: requireClass(styles.compact, "sessionaboutparts.module.css", "compact"),
  group: requireClass(styles.group, "sessionaboutparts.module.css", "group"),
  headerTitle: requireClass(styles.headerTitle, "sessionaboutparts.module.css", "headerTitle"),
  headerDetail: requireClass(styles.headerDetail, "sessionaboutparts.module.css", "headerDetail"),
  goalHead: requireClass(styles.goalHead, "sessionaboutparts.module.css", "goalHead"),
  goalLabel: requireClass(styles.goalLabel, "sessionaboutparts.module.css", "goalLabel"),
  goalBlocked: requireClass(styles.goalBlocked, "sessionaboutparts.module.css", "goalBlocked"),
  goalNote: requireClass(styles.goalNote, "sessionaboutparts.module.css", "goalNote"),
  goalReadOnly: requireClass(styles.goalReadOnly, "sessionaboutparts.module.css", "goalReadOnly"),
  goalReadOnlyClamp: requireClass(styles.goalReadOnlyClamp, "sessionaboutparts.module.css", "goalReadOnlyClamp"),
  contextRow: requireClass(styles.contextRow, "sessionaboutparts.module.css", "contextRow"),
  contextLead: requireClass(styles.contextLead, "sessionaboutparts.module.css", "contextLead"),
  contextGauge: requireClass(styles.contextGauge, "sessionaboutparts.module.css", "contextGauge"),
  contextPercent: requireClass(styles.contextPercent, "sessionaboutparts.module.css", "contextPercent"),
  contextRemaining: requireClass(styles.contextRemaining, "sessionaboutparts.module.css", "contextRemaining"),
  dim: requireClass(styles.dim, "sessionaboutparts.module.css", "dim"),
  stateValue: requireClass(styles.stateValue, "sessionaboutparts.module.css", "stateValue"),
  stateDot: requireClass(styles.stateDot, "sessionaboutparts.module.css", "stateDot"),
  stateText: requireClass(styles.stateText, "sessionaboutparts.module.css", "stateText"),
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
  clampOneLine: requireClass(styles.clampOneLine, "sessionaboutparts.module.css", "clampOneLine"),
  clampTwoLines: requireClass(styles.clampTwoLines, "sessionaboutparts.module.css", "clampTwoLines"),
  copyableValue: requireClass(styles.copyableValue, "sessionaboutparts.module.css", "copyableValue"),
  modelLabelClamp: requireClass(styles.modelLabelClamp, "sessionaboutparts.module.css", "modelLabelClamp"),
  effortInline: requireClass(styles.effortInline, "sessionaboutparts.module.css", "effortInline"),
  hostOffline: requireClass(styles.hostOffline, "sessionaboutparts.module.css", "hostOffline"),
};

/** The shared `.group` recipe, for a caller-owned `<section>` that must sit in
 * the same hairline-divided stack as the composed groups (DetailsPanel's
 * interactive Goal section). */
export const SESSION_ABOUT_GROUP_CLASS = CLASS.group;

/** The shared `.dim` ink recipe, for a caller-owned value that qualifies a fact
 * without standing on its own (DetailsPanel's "None" plugin list). */
export const SESSION_ABOUT_DIM_CLASS = CLASS.dim;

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
type GroupOptions = { heading?: boolean; kind?: "timing" | "launch" };
export function SessionAboutGroup({
  label,
  children,
  heading,
  kind,
}: GroupOptions & { label: string; children: ReactNode }) {
  const headingId = useId();
  return (
    <section
      className={CLASS.group}
      data-about-group={kind}
      aria-label={heading ? undefined : label}
      aria-labelledby={heading ? headingId : undefined}
    >
      {heading && <h3 id={headingId}>{label}</h3>}
      {children}
    </section>
  );
}

/** A quiet caption line under a header or metric group: contextual detail,
 * current task text. Only a caller that needs the bounded two-line excerpt
 * asks for the clamp. */
export function SessionAboutCaption({
  children,
  testId,
  clamp = false,
}: {
  children: ReactNode;
  testId?: string;
  clamp?: boolean;
}) {
  return (
    <p className={classes(CLASS.headerDetail, clamp && CLASS.clampTwoLines)} data-testid={testId}>
      {children}
    </p>
  );
}

/** A goal's section head: its label plus one exception or terminal status.
 * "active" is suppressed because the session's own status line already says
 * the session is running. */
export function SessionGoalHeader({ status }: { status?: string }) {
  const statusText = status?.trim() ?? "";
  const statusKey = statusText.toLowerCase();
  const showExceptionStatus = statusKey !== "" && statusKey !== "active";
  return (
    <div className={CLASS.goalHead}>
      <span className={CLASS.goalLabel}>Goal</span>
      {showExceptionStatus ? (
        <span
          className={statusKey === "blocked" ? CLASS.goalBlocked : CLASS.goalNote}
          data-testid="session-details-goal-status"
          data-state={statusKey}
        >
          {statusText}
        </span>
      ) : null}
    </div>
  );
}

/** A goal rendered read-only: omitted entirely when there is no objective, so
 * a quiet session leaves no empty Goal section and no stray hairline. */
export function SessionGoalReadOnlyGroup({
  objective,
  status,
  clamp = false,
}: {
  objective: string;
  status?: string;
  clamp?: boolean;
}) {
  const text = objective.trim();
  if (text === "") return null;
  return (
    <SessionAboutGroup label="Goal">
      <SessionGoalHeader status={status} />
      <p className={classes(CLASS.goalReadOnly, clamp && CLASS.goalReadOnlyClamp)} data-testid="session-details-goal">
        {text}
      </p>
    </SessionAboutGroup>
  );
}

/** A group of read-only facts, rendered inline and omitted entirely when every
 * row is absent so a quiet session leaves no empty list or stray hairline. */
export function SessionAboutPropertyGroup({
  label,
  rows,
  heading,
  kind,
}: GroupOptions & {
  label: string;
  rows: readonly (PropertyListRow | null | undefined | false)[];
}) {
  const presentRows = present(rows);
  if (presentRows.length === 0) return null;
  return (
    <SessionAboutGroup label={label} heading={heading} kind={kind}>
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

/** About's two-column metric grid; absent items are dropped and an all-absent list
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

/** A project path identical to the cwd is the common case (a session in its
 * own project root); repeating it under a second label says nothing. */
export function distinctProjectPath(model: Pick<ThreadModel, "projectPath" | "cwd"> | undefined): string | undefined {
  return model?.projectPath && model.projectPath !== model.cwd ? model.projectPath : undefined;
}

export interface SessionProgress {
  agents?: { running: number; done: number };
  tasks?: NavigationTaskProgress;
  jobs?: number | null;
  watches?: string;
}

export function SessionProgressGroup({
  agents,
  tasks,
  jobs,
  watches,
  heading,
}: SessionProgress & { heading?: boolean }) {
  const tally = [agents?.running ? `${agents.running} running` : null, agents?.done ? `${agents.done} done` : null]
    .filter(Boolean)
    .join(", ");
  const rows = present([
    tally ? sessionDetailRow("Subagents", tally, { testId: "session-progress-subagents" }) : null,
    tasks
      ? sessionDetailRow("Tasks", `${taskSettledCount(tasks)} / ${tasks.total}`, { testId: "rail-context-tasks" })
      : null,
  ]);
  const other = present([
    jobs ? { key: "jobs", label: "Jobs", value: `${jobs} running`, testId: "rail-context-jobs" } : null,
    watches ? { key: "watches", label: "Watches", value: watches, testId: "rail-context-watches" } : null,
  ]);
  if (!rows.length && !other.length) return null;
  const currentTask = taskLine({ tasks });
  return (
    <SessionAboutGroup label="Activity" heading={heading}>
      {rows.length > 0 ? <PropertyList layout="inline" rows={rows} /> : null}
      {currentTask ? (
        <SessionAboutCaption testId="rail-context-current-task" clamp>
          {currentTask}
        </SessionAboutCaption>
      ) : null}
      <SessionMetricGrid items={other} />
    </SessionAboutGroup>
  );
}

export function SessionTimingGroup({
  createdAt,
  updatedAt,
  work,
  now,
}: {
  createdAt?: string;
  updatedAt?: string;
  work?: Pick<ThreadModel, "workMillis" | "activeTurnStartedAt">;
  now: number;
}) {
  const fullDate = formatTimestamp(createdAt);
  const started =
    fullDate && createdAt && Number.isFinite(Date.parse(createdAt))
      ? new Date(createdAt).toLocaleString(undefined, {
          month: "short",
          day: "numeric",
          hour: "numeric",
          minute: "2-digit",
          year: new Date(createdAt).getFullYear() === new Date(now).getFullYear() ? undefined : "numeric",
        })
      : fullDate;
  const updated = Date.parse(updatedAt ?? "");
  const workMs = work ? totalWorkMillis(work.workMillis, work.activeTurnStartedAt, now) : 0;
  return (
    <SessionAboutPropertyGroup
      label="Timing"
      kind="timing"
      rows={[
        started
          ? sessionDetailRow(
              "Started",
              <time title={fullDate ?? undefined} dateTime={createdAt}>
                {started}
              </time>,
              {
                testId: "session-details-created",
              },
            )
          : null,
        Number.isFinite(updated)
          ? sessionDetailRow("Updated", <Timestamp value={updated} now={now} />, { testId: "session-details-updated" })
          : null,
        workMs > 0
          ? sessionDetailRow("Work time", formatWorkDuration(workMs), { testId: "session-details-work-time" })
          : null,
      ]}
    />
  );
}

/** About's Usage section: the live context ring and readout above the
 * accounting grid, or nothing at all for a session with neither. `summaryOnly`
 * keeps only the context ring for tight non-scrollable surfaces such as a
 * hover card in a short viewport. */
export function SessionUsageGroup({
  model,
  summaryOnly = false,
  heading,
}: {
  model: ThreadModel;
  summaryOnly?: boolean;
  heading?: boolean;
}) {
  const status = effectiveContextStatus(model);
  // Finished sessions have no live context occupancy to report; the wire's
  // zeroes there mean "not measured", so omit the gauge row.
  const showContext = status.ceiling > 0 && normalizeWireState(model.status.type) !== "ended";
  const percent = Math.round(status.pressure * 100);
  const capacityMark = status.hasCustomThreshold ? "" : assumedWindowMark(model.contextAssumed);
  const customThresholdWindowNote = model.contextAssumed
    ? " (window unknown)"
    : ` (${formatTokenCount(model.contextWindow)} window)`;
  const windowSuffix = status.hasCustomThreshold ? customThresholdWindowNote : "";

  const tokens = sessionTokens(model);
  // A derived sum over a windowed transcript covers only the turns in hand
  // (thread/read's itemLimit), so its label says exactly that rather than
  // passing a partial figure off as the session's total (tokenUnitLabel,
  // shared with the native transcript footer).
  const tokensLabel = tokenUnitLabel(tokens?.scope);
  const queueDepth = model.queue?.depth ?? 0;

  const metrics = summaryOnly
    ? []
    : [
        model.cost
          ? {
              key: "cost",
              label: "Cost",
              testId: "session-details-cost",
              value: model.cost,
            }
          : null,
        tokens
          ? {
              key: "tokens",
              label: tokensLabel,
              testId: "session-details-tokens",
              scope: tokens.scope,
              capitalizeLabel: true,
              value: (
                <>
                  <span>↑{formatTokenCount(tokens.inputTokens)}</span>
                  <span>↓{formatTokenCount(tokens.outputTokens)}</span>
                </>
              ),
            }
          : null,
        queueDepth > 0
          ? {
              key: "queue",
              label: "Queue",
              testId: "session-details-queue",
              value: `${queueDepth} queued`,
            }
          : null,
      ];

  if (!showContext && !metrics.some(Boolean)) return null;

  return (
    <SessionAboutGroup label={heading && showContext ? "Context window" : "Usage"} heading={heading}>
      {showContext ? (
        <div className={CLASS.contextRow} data-testid="session-details-context">
          <div className={CLASS.contextLead}>
            <span className={CLASS.contextGauge}>
              <Meter
                variant="ring"
                label={`Context: ${formatTokenCount(model.contextUsed)} of ${capacityMark}${formatTokenCount(status.ceiling)} tokens used, ${percent} percent`}
                value={model.contextUsed}
                max={status.ceiling}
                tone={contextTone(status.pressure)}
              />
            </span>
            <span className={CLASS.contextPercent}>{percent}%</span>
            <span className={CLASS.dim}>
              {formatTokenCount(model.contextUsed)} / {capacityMark}
              {formatTokenCount(status.ceiling)}
              {windowSuffix}
            </span>
          </div>
          <span className={CLASS.contextRemaining}>
            {capacityMark}
            {formatTokenCount(status.remaining)} left
          </span>
        </div>
      ) : null}

      <SessionMetricGrid items={metrics} />
    </SessionAboutGroup>
  );
}

export type SessionManagerScope = "global" | "project";

/** The scope of a session's Manager role, or null when it has none. A lone
 * project modifier is not a role. */
export function sessionManagerScope(manager?: boolean, projectManager?: boolean): SessionManagerScope | null {
  if (manager !== true) return null;
  return projectManager === true ? "project" : "global";
}

export function sessionManagerLabel(scope: SessionManagerScope): string {
  return scope === "project" ? "Project Manager" : "Global Manager";
}

/** A property row whose value wears About's shared value recipe; a copy action
 * sits beside a wrapping value so the whole fact stays readable. */
export function sessionDetailRow(
  label: string,
  value: ReactNode,
  options: {
    testId?: string;
    field?: "id" | "tools" | "state";
    mono?: boolean;
    wrap?: boolean;
    copyAction?: ReactNode;
    title?: string;
    /** Bound a long machine-shaped value to one or two lines in a surface that
     * cannot scroll; ordinary values stay on their usual wrapping path. */
    clampLines?: 1 | 2;
  } = {},
): PropertyListRow {
  const { testId, mono = false, wrap = true, copyAction, title, clampLines } = options;
  const clamp = clampLines === 1 ? CLASS.clampOneLine : clampLines === 2 ? CLASS.clampTwoLines : undefined;
  return {
    label,
    rowProps: options.field ? { "data-field": options.field } : undefined,
    mono,
    wrap,
    value: copyAction ? (
      <span className={CLASS.copyableValue}>
        <span className={classes(CLASS.wrapValue, clamp)} data-testid={testId} title={title}>
          {value}
        </span>
        {copyAction}
      </span>
    ) : (
      <span className={classes(CLASS.value, clamp)} data-testid={testId} title={title}>
        {value}
      </span>
    ),
  };
}

export function sessionGitRows(
  branch: string | undefined,
  originUrl: string | undefined,
  local?: GitLocation,
  compact = false,
) {
  const { repo, head } = sessionGitIdentity(branch, originUrl, local);
  if (!repo && !head) return [];
  return [
    repo
      ? sessionDetailRow("Repo", repo, {
          testId: "session-details-repo",
          mono: !!repo,
          clampLines: compact ? 1 : undefined,
        })
      : null,
    head
      ? sessionDetailRow("Branch", head, {
          testId: "session-details-branch",
          mono: true,
          clampLines: compact ? 2 : undefined,
        })
      : null,
  ];
}

const TONE_CLASS = {
  attention: CLASS.stateAttention,
  danger: CLASS.stateDanger,
} as const;

/** One session state as About shows it: a single decorative dot and the
 * caller's status text, with the semantic tone carried on `data-hue` so the
 * caller's own words stay the only copy in the row. */
export function SessionStateValue({
  state,
  text,
  testId,
  statusKind,
  tone,
}: {
  state: CadenceState;
  text: ReactNode;
  testId?: string;
  statusKind?: string;
  tone?: "attention" | "danger";
}) {
  const toneClass = tone ? TONE_CLASS[tone] : undefined;
  return (
    <span
      className={classes(CLASS.stateValue, toneClass)}
      data-testid={testId}
      data-status-kind={statusKind}
      data-hue={tone}
    >
      <span className={CLASS.stateDot}>
        <StatusDot state={state} decorative />
      </span>
      <span className={CLASS.stateText}>{text}</span>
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

/** A model label with its effort readout appended only when one is known.
 * `clampLabel` bounds only the model identifier to two lines so the effort
 * readout stays visible beside it even on short viewports. */
export function SessionModelValue({
  label,
  effort,
  clampLabel = false,
}: {
  label: string;
  effort?: string | null;
  clampLabel?: boolean;
}) {
  return (
    <>
      <span className={clampLabel ? CLASS.modelLabelClamp : undefined}>{label}</span>
      {effort ? (
        <span className={CLASS.effortInline} data-testid="session-details-effort">
          {effort}
        </span>
      ) : null}
    </>
  );
}

/** The shared card header: the full session title leading, then the one live
 * status line, then an optional contextual detail excerpt. The title and
 * status wrap across the card rather than truncating; the detail is bounded to
 * two lines so a long question or failure summary cannot run away. */
export function SessionAboutHeader({
  title,
  state,
  statusText,
  statusKind,
  statusTestId,
  statusTone,
  detail,
  detailTestId,
}: {
  title: string;
  state: CadenceState;
  statusText: ReactNode;
  statusKind?: string;
  statusTestId?: string;
  statusTone?: "attention" | "danger";
  detail?: ReactNode;
  detailTestId?: string;
}) {
  return (
    <SessionAboutGroup label="Summary">
      <div className={CLASS.headerTitle}>{title}</div>
      <SessionStateValue
        state={state}
        text={statusText}
        testId={statusTestId}
        statusKind={statusKind}
        tone={statusTone}
      />
      {detail ? (
        <SessionAboutCaption testId={detailTestId} clamp>
          {detail}
        </SessionAboutCaption>
      ) : null}
    </SessionAboutGroup>
  );
}
