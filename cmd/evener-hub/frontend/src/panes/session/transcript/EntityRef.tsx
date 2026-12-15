import {
  activityDelegateState,
  compactDuration,
  delegateModel,
  delegateTiming,
  type EntityLinkTarget,
  type EntityView,
  entityKindOf,
  entityOpenTarget,
  findEntityView,
  formatByteCount,
  formatClockTime,
  formatElapsed,
  isActivityFailure,
  isValidActivityTimestamp,
  jobOwnerSessionId,
  parseConditionText,
  plainQuoteLine,
  sourceLabel,
  stableDelegateDisplayStatus,
  statedIntentOf,
  watchTriggerPhrases,
} from "@evener/appwire-client";
import { type MouseEvent as ReactMouseEvent, type ReactNode, useEffect, useId, useState } from "react";
import { activitySidebarStore } from "../../../shell/activitybar/activitySidebarStore";
import { publishFocusedPaneURL } from "../../../shell/attentionHistory";
import { paneToURL } from "../../../shell/routing";
import { isMobileViewport } from "../../../shell/useIsMobile";
import {
  useDelegateLookupDemand,
  useEntityOwnerRef,
  useEntityRoutingRef,
  useEntityViews,
} from "../../../transcriptDisplay/entityViews";
import {
  AnsiLineContent,
  Eyebrow,
  excerptShellCommand,
  HoverCard,
  OpenButton,
  PropertyList,
  ShellCommandBlock,
} from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { formatShellCommand } from "../../../widgets/shellcommand/shellCommand";
import {
  authoredIntentOf,
  compactJobHandle,
  firstCommandLine,
  formatUsagePair,
  jobStatusDisplay,
} from "../chrome/activityFormat";
import { EntityLinkLabel } from "./EntityLinkLabel";
import styles from "./entityref.module.css";
import { fetchLatestJobTail, type LatestJobTail } from "./jobTail";
import { openTranscript } from "./openTranscript";
import { classifyJobStatus } from "./tools/subagentModuleStore";

export interface EntityRefProps {
  view?: EntityView;
  id: string;
  ownerRef?: string;
  kind?: EntityView["kind"];
  display?: string;
  triggerOnly?: boolean;
  embedded?: boolean;
}

const CLASS = {
  group: requireClass(styles.group, "entityref.module.css", "group"),
  trigger: requireClass(styles.trigger, "entityref.module.css", "trigger"),
  card: requireClass(styles.card, "entityref.module.css", "card"),
  head: requireClass(styles.head, "entityref.module.css", "head"),
  status: requireClass(styles.status, "entityref.module.css", "status"),
  caption: requireClass(styles.caption, "entityref.module.css", "caption"),
  summary: requireClass(styles.summary, "entityref.module.css", "summary"),
  tailLine: requireClass(styles.tailLine, "entityref.module.css", "tailLine"),
  meta: requireClass(styles.meta, "entityref.module.css", "meta"),
};

// CardRows lists a card's facts, dropping each one the entity does not
// carry. Values wrap in full: a hover card is read, not scanned. Each value
// carries `data-field`, naming the fact it states independent of its label's
// wording.
//
// A job card's facts are wide multi-line reads (a pretty-printed command, a
// live tail): a left label column spends the card's width on the label
// instead of the fact, so the job card stacks each label over its value;
// delegate and watch facts are short one-liners, so they keep the compact
// side-by-side read.
function CardRows({
  rows,
  stacked,
}: {
  rows: { field: string; label: string; value: ReactNode; mono?: boolean }[];
  stacked?: boolean;
}) {
  const present = rows
    .filter((row) => row.value !== undefined && row.value !== null && row.value !== "")
    .map(({ field, label, value, mono }) => ({
      label,
      mono,
      // The inline read wraps every value in full; the stacked read ignores
      // the flag (its rows wrap by their own CSS) but keeps one row shape for
      // both layouts.
      wrap: true,
      value: <span data-field={field}>{value}</span>,
    }));
  if (stacked) return <PropertyList layout="stacked" rows={present} />;
  return <PropertyList rows={present} />;
}

function ViewCaptions({ view }: { view: EntityView }) {
  if (!view.stale && !view.ended) return null;
  return <span className={CLASS.caption}>{view.ended ? "ended" : "stale"}</span>;
}

// The full ID stays below the heading even when the summary or command
// takes more than a viewport to display.
function EntityCardShell({
  view,
  label,
  status,
  captions,
  summary,
  meta,
  rows,
  stacked,
}: {
  view: EntityView;
  label: string;
  status?: { text: ReactNode; state?: string };
  captions?: ReactNode;
  summary?: ReactNode;
  /** One caption-size line of the entity's small facts, under the summary —
   * the compact read where a stack of label rows would crowd a small card. */
  meta?: ReactNode;
  rows: { field: string; label: string; value: ReactNode; mono?: boolean }[];
  /** Stack each fact's label over its value instead of a label column: the
   * job card's wide multi-line facts read better with the full card width. */
  stacked?: boolean;
}) {
  return (
    <div className={CLASS.card} data-entity-kind={view.kind}>
      <div className={CLASS.head}>
        <Eyebrow as="span">{label}</Eyebrow>
        {status ? (
          <span className={CLASS.status} data-state={status.state}>
            {status.text}
          </span>
        ) : null}
        {captions}
      </div>
      <code className={styles.identity} data-field="id">
        {view.logicalId}
      </code>
      {summary ? <div className={CLASS.summary}>{summary}</div> : null}
      {meta ? (
        <div className={CLASS.meta} data-field="meta">
          {meta}
        </div>
      ) : null}
      <CardRows rows={rows} stacked={stacked} />
    </div>
  );
}

function usageText(usage: { inputTokens?: number; outputTokens?: number; cacheReadTokens?: number } | undefined) {
  return formatUsagePair(usage);
}

const COMMAND_EXCERPT_LINES = 8;

function JobCard({ view, live }: { view: Extract<EntityView, { kind: "job" }>; live: boolean }) {
  const { job } = view.row;
  // The tail read answers "what is it doing now?" in one bounded call and
  // carries the freshest owner-authoritative projection; the entity-view
  // row stands in until it lands and when it fails.
  const [read, setRead] = useState<LatestJobTail | undefined>(undefined);
  useEffect(() => {
    let cancelled = false;
    fetchLatestJobTail(job.jobId, job.ownerRef).then((result) => {
      // A failed read changes nothing the entity-view row was not already
      // showing, so it never re-renders the card.
      if (!cancelled && result !== null) setRead(result);
    });
    return () => {
      cancelled = true;
    };
  }, [job.jobId, job.ownerRef]);
  const meta = read?.job ?? job;
  // Identity and state both read the one resolved projection: a tail read
  // that saw settlement must not leave the card stating the entity row's
  // older status over the same facts. A description that merely repeats the
  // command is not authored intent — the first line names the work, and when
  // the command itself supplies the identity, its formatted block owns the
  // full text (a one-line chain the formatter splits into many lines renders
  // bounded, never as one raw summary line).
  const intent = authoredIntentOf(meta);
  const formatted = job.command === undefined ? undefined : formatShellCommand(job.command);
  const identityFromCommand = intent === undefined && (meta.task?.trim() || undefined) === undefined;
  // When the command supplies the identity, its first FORMATTED line names the
  // work: a long one-line chain never reappears whole as the summary above
  // its own bounded excerpt.
  const detail =
    intent ||
    meta.task ||
    (identityFromCommand ? (formatted?.[0]?.text ?? firstCommandLine(meta.command)) : undefined) ||
    firstCommandLine(meta.command) ||
    compactJobHandle(meta.jobId);
  const excerptSource =
    formatted === undefined ? undefined : identityFromCommand && formatted.length <= 1 ? undefined : job.command;
  // A raw string bounded to the excerpt, rejoining the kept lines exactly as
  // the formatter broke them so the block re-derives the same indents.
  const command = excerptSource;
  const excerpt = command === undefined ? undefined : excerptShellCommand(command, COMMAND_EXCERPT_LINES);
  const tail = read?.tail.length ? read.tail : undefined;
  // One caption line of the card's small facts, where a stack of label rows
  // would crowd a small card. Exit codes stay on the line only when they
  // name a failure — "exit 0" is the success the head's status word already
  // states.
  const ended = Date.parse(meta.endedAt ?? "");
  const started = Date.parse(meta.startedAt);
  const facts = [
    meta.type,
    formatClockTime(meta.startedAt),
    // A settled run states how long it took; an unknown or zero-sentinel
    // timestamp states no duration at all.
    meta.terminal && isValidActivityTimestamp(meta.startedAt) && isValidActivityTimestamp(meta.endedAt ?? "")
      ? formatElapsed(ended - started)
      : undefined,
    formatByteCount(meta.outputBytes),
    meta.exitCode !== undefined && meta.exitCode !== 0 ? `exit ${meta.exitCode}` : undefined,
  ]
    .filter((fact): fact is string => fact !== undefined && fact !== "")
    .join(" · ");
  const statusKind = classifyJobStatus(meta.status);
  const failed = isActivityFailure(meta.outcome, meta.status);
  // The card states the same display word every other surface uses, so a
  // command-outcome run reads "Command failed", never the collapsed or raw
  // machine status.
  const display = jobStatusDisplay(meta.status, meta.reason);
  const status =
    live || failed || statusKind === "done" || statusKind === "failed" || statusKind === "stopped"
      ? display
      : undefined;
  return (
    <EntityCardShell
      view={view}
      label="Job"
      status={status ? { text: status, state: failed ? "failed" : statusKind } : undefined}
      captions={<ViewCaptions view={view} />}
      summary={detail}
      meta={facts}
      stacked
      rows={[
        ...(excerpt !== undefined
          ? [{ field: "command", label: "Command", value: <ShellCommandBlock command={excerpt} chromeless /> }]
          : []),
        ...(tail
          ? [
              {
                field: "tail",
                label: "Output tail",
                value: (
                  <span>
                    {tail.map((line, index) => (
                      // biome-ignore lint/suspicious/noArrayIndexKey: parsed tail lines have no durable identity
                      <span key={index} className={CLASS.tailLine}>
                        <AnsiLineContent line={line} />
                      </span>
                    ))}
                  </span>
                ),
                mono: true,
              },
            ]
          : []),
      ]}
    />
  );
}

function DelegateCard({ view, live }: { view: Extract<EntityView, { kind: "delegate" }>; live: boolean }) {
  let status: string;
  let mandateSource: string | undefined;
  let agent: string | undefined;
  let model: string | undefined;
  let runningForMs: number | null | undefined;
  let quietForMs: number | null | undefined;
  const timingSource = view.row !== undefined ? view.row.delegate : view.stable;
  const timing = delegateTiming(timingSource, Number.NaN);
  const durationMs = timing.terminal ? timing.durationMs : timingSource.durationMs;
  if (view.row !== undefined) {
    const { delegate } = view.row;
    status = activityDelegateState(delegate).status;
    mandateSource = delegate.mandate ?? delegate.task ?? delegate.description;
    agent = delegate.agentType;
    model = delegateModel(delegate).model;
    runningForMs = delegate.runningForMs;
    quietForMs = delegate.quietForMs;
  } else {
    const { stable } = view;
    status = stableDelegateDisplayStatus(stable) ?? "unknown";
    mandateSource = stable.task ?? stable.description;
    agent = stable.agentType;
    model = delegateModel(stable).model;
    runningForMs = stable.runningForMs;
    quietForMs = stable.quietForMs;
  }
  const statusKind = classifyJobStatus(status);
  const displayedStatus =
    live || statusKind === "done" || statusKind === "failed" || statusKind === "stopped" ? status : undefined;
  const mandate = mandateSource ? plainQuoteLine(mandateSource) : undefined;
  const duration = durationMs == null ? undefined : formatElapsed(durationMs);
  const running =
    live && !timing.terminal && duration === undefined && runningForMs != null
      ? formatElapsed(runningForMs)
      : undefined;
  const quiet = live && !timing.terminal && quietForMs != null ? compactDuration(quietForMs) : undefined;
  return (
    <EntityCardShell
      view={view}
      label="Delegate"
      status={displayedStatus ? { text: displayedStatus, state: statusKind } : undefined}
      captions={<ViewCaptions view={view} />}
      summary={mandate}
      rows={[
        { field: "agent", label: "Agent", value: agent },
        { field: "model", label: "Model", value: model, mono: true },
        {
          field: duration ? "duration" : "running",
          label: duration ? "Duration" : "Running",
          value: duration ?? running,
        },
        { field: "quiet", label: "Quiet", value: quiet },
        { field: "usage", label: "Usage", value: usageText(view.row?.delegate.usage ?? view.stable?.usage) },
      ]}
    />
  );
}

interface WatchConditionContent {
  note?: string;
  summary?: string;
}

function watchConditionContent(condition: string | undefined, note: string | undefined): WatchConditionContent {
  if (!condition) return { note };
  const parsed = parseConditionText(condition, note);
  // The trigger wording comes from the shared composer, so this card and the
  // watch list word the same condition identically: a pattern reads as “ready”
  // here exactly as it does in a list row, and the wildcard as "any event".
  const { timer, bits } = watchTriggerPhrases(parsed);
  const clauses = timer ? [timer, ...bits] : bits;
  return {
    // Watch records from before 2026-09-09 can carry the note only inside the condition.
    note: note ?? parsed.note,
    summary: clauses.length > 0 ? clauses.join(" · ") : undefined,
  };
}

function entityTitle(view: EntityView | undefined): string | undefined {
  if (view?.kind === "job") return statedIntentOf(view.row.job)?.trim();
  if (view?.kind === "delegate") return view.name?.trim();
  if (view?.kind === "watch") return watchConditionContent(view.watch.condition, view.watch.note).note?.trim();
  return undefined;
}

function WatchCard({ view }: { view: Extract<EntityView, { kind: "watch" }> }) {
  const { watch } = view;
  const condition = watchConditionContent(watch.condition, watch.note);
  const source =
    watch.source !== undefined || watch.state === "watching" || watch.state === "pending"
      ? sourceLabel(watch.source)
      : undefined;
  return (
    <EntityCardShell
      view={view}
      label="Watch"
      status={{ text: watch.state }}
      captions={<span className={CLASS.caption}>last-known</span>}
      summary={condition.summary}
      rows={[
        { field: "note", label: "Note", value: condition.note },
        {
          field: "deliveries",
          label: "Deliveries",
          value:
            watch.deliveries === undefined
              ? undefined
              : `${watch.deliveries} ${watch.deliveries === 1 ? "delivery" : "deliveries"}`,
        },
        { field: "source", label: "Source", value: source, mono: true },
        { field: "ended", label: "Ended", value: watch.endReason },
      ]}
    />
  );
}

function EntityCard({ view }: { view: EntityView }) {
  const live = !view.stale && !view.ended;
  if (view.kind === "job") return <JobCard view={view} live={live} />;
  if (view.kind === "delegate") return <DelegateCard view={view} live={live} />;
  return <WatchCard view={view} />;
}

export interface EntityLinkProps {
  target: EntityLinkTarget;
  href: string;
  ownerRef?: string;
  bare?: boolean;
  sourcePaneId?: string;
  title?: string;
  longToken?: boolean;
  children?: ReactNode;
}

function routeParentRef(
  routingRef: string | undefined,
  contextRef: string | undefined,
  parentRef: string | undefined,
): string | undefined {
  return routingRef && contextRef && parentRef === contextRef ? routingRef : parentRef;
}

function jobOwnerRefFor(jobId: string, contextRef: string): string {
  const ownerSessionId = jobOwnerSessionId(jobId);
  const colon = contextRef.indexOf(":");
  if (!ownerSessionId || colon <= 0) return contextRef;
  const source = contextRef.slice(0, colon);
  const contextSessionId = contextRef.slice(colon + 1);
  return ownerSessionId === contextSessionId ? contextRef : `${source}:${ownerSessionId}`;
}

// A session:local:<id> link names a conversation on the host that wrote it.
// When a remote host's transcript is read through a controller, its local
// source is that host's source, not the controller's own local source.
function qualifySessionLinkRef(ref: string, scopeRef: string): string {
  if (!ref.startsWith("local:")) return ref;
  const colon = scopeRef.indexOf(":");
  if (colon <= 0) return ref;
  const source = scopeRef.slice(0, colon);
  return source === "local" ? ref : `${source}:${ref.slice("local:".length)}`;
}

function resolveEntityLink(
  entities: ReadonlyMap<string, EntityView> | undefined,
  target: EntityLinkTarget,
  ownerRef: string | undefined,
  bare: boolean,
): EntityView | undefined {
  if (!entities || !ownerRef) return undefined;
  if (target.kind === "job")
    return findEntityView(entities, "job", target.id, bare ? ownerRef : jobOwnerRefFor(target.id, ownerRef));
  if (target.kind === "watch") return findEntityView(entities, "watch", target.id, ownerRef);
  if (target.kind === "agent") return findEntityView(entities, "delegate", target.id, ownerRef);
  return undefined;
}

/** Explicit destinations navigate even before their metadata arrives. A bare
 * identifier becomes a link only once its owner verifies what it names. */
export function EntityLink({
  target,
  href,
  ownerRef,
  bare = false,
  sourcePaneId,
  title,
  longToken,
  children,
}: EntityLinkProps) {
  const labelId = useId();
  const entities = useEntityViews();
  const contextRef = useEntityOwnerRef();
  const routingRef = useEntityRoutingRef();
  const effectiveOwner = contextRef ?? ownerRef;
  const scopeRef = routingRef ?? ownerRef ?? contextRef;
  const resolved = resolveEntityLink(entities, target, effectiveOwner, bare);
  useDelegateLookupDemand(target.kind === "agent" && Boolean(entities && effectiveOwner) && resolved === undefined);
  const watch = resolved?.kind === "watch" ? resolved.watch : undefined;
  // Clear echoes unknown IDs. A matched clear has a source; the fold also retains earlier sources and end reasons.
  const unverified =
    !resolved || watch?.state === "missing" || (watch?.state === "cleared" && !watch.source && !watch.endReason);
  if (!effectiveOwner || !scopeRef || (bare && unverified)) {
    return <span>{children ?? (target.kind === "session" ? target.ref : target.id)}</span>;
  }
  const openTarget = resolved ? entityOpenTarget(resolved) : undefined;
  const activate = (event: ReactMouseEvent<HTMLAnchorElement>) => {
    if (target.kind === "task") {
      activitySidebarStore.getState().revealTask(scopeRef, target.id, event.currentTarget, sourcePaneId);
    } else if (target.kind === "session") {
      const ref = qualifySessionLinkRef(target.ref, scopeRef);
      openTranscript(ref, scopeRef);
      const url = paneToURL("session", { ref });
      if (url && isMobileViewport()) publishFocusedPaneURL(url);
    } else if (target.kind === "watch" || (target.kind === "agent" && !openTarget)) {
      const category = target.kind === "watch" ? "watches" : "agents";
      activitySidebarStore.getState().openFor(scopeRef, category, event.currentTarget, sourcePaneId);
    } else {
      const entity = openTarget ?? { ref: `job:${target.id}`, parentRef: jobOwnerRefFor(target.id, effectiveOwner) };
      openTranscript(entity.ref, routeParentRef(routingRef, contextRef, entity.parentRef));
    }
  };
  return (
    <HoverCard
      longPressEnabled
      label={resolved ? <EntityCard view={resolved} /> : <code className={styles.identity}>{href}</code>}
    >
      {({ describedBy }) => (
        <a
          href={href}
          title={title}
          className={styles.proseLink}
          data-entity-link={target.kind}
          data-long-token={longToken ? "" : undefined}
          aria-labelledby={`${labelId} ${labelId}-kind`}
          aria-describedby={describedBy}
          onClick={(event) => {
            event.preventDefault();
            event.stopPropagation();
            if (event.button === 0 && !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey) {
              activate(event);
            }
          }}
          onAuxClick={(event) => {
            if (event.button !== 1) return;
            event.preventDefault();
            event.stopPropagation();
          }}
        >
          <EntityLinkLabel id={labelId} target={target} scopeRef={scopeRef}>
            {children || entityTitle(resolved)}
          </EntityLinkLabel>
        </a>
      )}
    </HoverCard>
  );
}

export function EntityRef({ view, id, ownerRef, kind, display, triggerOnly, embedded }: EntityRefProps) {
  const entities = useEntityViews();
  const contextRef = useEntityOwnerRef();
  const routingRef = useEntityRoutingRef();
  const entityKind = kind ?? entityKindOf(id);
  const owner = ownerRef ?? contextRef;
  const resolved =
    view ?? (entities && owner && entityKind ? findEntityView(entities, entityKind, id, owner) : undefined);
  useDelegateLookupDemand(
    view === undefined && entityKind === "delegate" && Boolean(entities && owner) && resolved === undefined,
  );
  const text = display ?? id;
  if (!resolved) return <span>{text}</span>;

  const target = entityOpenTarget(resolved);
  const openParentRef = routeParentRef(routingRef, contextRef, target?.parentRef);
  return (
    <span className={CLASS.group}>
      <HoverCard label={<EntityCard view={resolved} />}>
        {({ describedBy }) => (
          <>
            <span
              data-testid="entity-trigger"
              tabIndex={embedded ? undefined : 0}
              className={CLASS.trigger}
              aria-describedby={describedBy}
            >
              {text}
            </span>
            {target && !triggerOnly ? (
              <OpenButton
                label={resolved.kind === "job" ? "Open job log" : "Open delegate transcript"}
                describedBy={describedBy}
                onClick={() => openTranscript(target.ref, openParentRef)}
              />
            ) : null}
          </>
        )}
      </HoverCard>
    </span>
  );
}
