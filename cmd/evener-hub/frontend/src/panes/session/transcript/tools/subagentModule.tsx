// The delegate descriptor and its Rail × Quote card. Each delegate tool call
// renders exactly one card in its own ToolCallItem body. Only the `delegate`
// spawn materializes a frozen pre-hydration row in the shared store; once the
// owning stable delegate projection exists, it supplies the hydrated state.

import {
  delegateEndingText,
  delegateSummary,
  delegateTiming,
  findEntityView,
  formatElapsed,
  type ItemModel,
  parseJSONObject,
  plainQuoteLine,
  SYSTEM_PRELUDE_TURN_ID,
  str,
} from "@evener/appwire-client";
import { useEffect, useEffectEvent, useMemo, useRef, useState } from "react";
import { usePaneDocument } from "../../../../shell/paneDocument";
import { usePaneVisible } from "../../../../shell/paneVisibility";
import { threadsStore, useThreadsStore } from "../../../../stores/threads";
import { useDelegateLookupDemand, useEntityOwnerRef, useEntityViews } from "../../../../transcriptDisplay/entityViews";
import { useTranscriptRenderContext } from "../../../../transcriptDisplay/renderContext";
import {
  Chevron,
  EmptyState,
  Eyebrow,
  IconButton,
  InlineNotice,
  Timestamp,
  Tooltip,
  VisuallyHidden,
} from "../../../../widgets";
import { isDisclosureOpen, toggleDisclosure } from "../../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { formatUsagePair } from "../../chrome/activityFormat";
import { useSessionNow } from "../../liveness";
import { statedIntentOf } from "../ToolRow";
import { registerToolRenderer, type ToolRenderProps, type ToolStatusLineProps } from "../toolRenderers";
import {
  currentDelegate,
  DELEGATE_STATUS,
  type DelegatePresentation,
  delegateStableState,
  delegateStatusKey,
  effectiveRowKind,
  resolveRowKey,
  type SubagentRow,
  type SubagentRowKind,
  turnScopeKey,
  useSubagentRow,
} from "./subagentModuleStore";
import styles from "./subagentmodule.module.css";
import { ToolMeta } from "./toolMeta";

// The expanded quote list shows the most recent quotes, not the full feed -
// "open transcript" exists for the full history (the same reasoning the old
// Activity feed's cap carried). Within the window the order is
// chronological, the live quote last.
const RECENT_QUOTES_CAP = 5;

const CLASS = {
  card: requireClass(styles.card, "subagentmodule.module.css", "card"),
  lifecycle: requireClass(styles.lifecycle, "subagentmodule.module.css", "lifecycle"),
  statusGlyph: requireClass(styles.statusGlyph, "subagentmodule.module.css", "statusGlyph"),
  statusWord: requireClass(styles.statusWord, "subagentmodule.module.css", "statusWord"),
  quote: requireClass(styles.quote, "subagentmodule.module.css", "quote"),
  quoteText: requireClass(styles.quoteText, "subagentmodule.module.css", "quoteText"),
  stats: requireClass(styles.stats, "subagentmodule.module.css", "stats"),
  statsSep: requireClass(styles.statsSep, "subagentmodule.module.css", "statsSep"),
  clock: requireClass(styles.clock, "subagentmodule.module.css", "clock"),
  quotes: requireClass(styles.quotes, "subagentmodule.module.css", "quotes"),
  quotesList: requireClass(styles.quotesList, "subagentmodule.module.css", "quotesList"),
  quoteItem: requireClass(styles.quoteItem, "subagentmodule.module.css", "quoteItem"),
  quoteLive: requireClass(styles.quoteLive, "subagentmodule.module.css", "quoteLive"),
  quoteMsg: requireClass(styles.quoteMsg, "subagentmodule.module.css", "quoteMsg"),
  quoteMeta: requireClass(styles.quoteMeta, "subagentmodule.module.css", "quoteMeta"),
  section: requireClass(styles.section, "subagentmodule.module.css", "section"),
  mandate: requireClass(styles.mandate, "subagentmodule.module.css", "mandate"),
};

// Keep stable projections and frozen tool output on the same classification.
export { classifyJobStatus, resolveRowKey } from "./subagentModuleStore";

// A Quote is one child-authored line. Folded hero quotes are always italic;
// `msg` preserves source-specific italics only in the expanded activity list.
interface Quote {
  id: string;
  text: string;
  msg: boolean;
  startedAt?: string;
  completedAt?: string;
}

// The status word both delegate status surfaces render, owning its own DOM
// identity (one testid plus kind state) so consumers find it with one
// selector wherever it renders: the standalone DelegateStatusLine, collapsed
// rows, and the card's merged first line, expanded rows.
function DelegateStatusWord({ kind, stable }: { kind: SubagentRowKind; stable: DelegatePresentation | undefined }) {
  return (
    <span className={CLASS.statusWord} data-testid="delegate-status-word" data-kind={kind}>
      {DELEGATE_STATUS[delegateStatusKey(kind, stable)].label}
    </span>
  );
}

// True when a delegate call's parsed output still yields a card row - the
// exact gate rowFromDelegateItem applies. An activation-only result (parsed
// JSON with no non-empty delegate_id) renders no card, so its caller keeps the
// standalone status line. Deriving the id here keeps the rule and its inputs
// in one place - no caller can pass an id from a different source. Truthiness,
// not presence: str() returns "" for an empty id, which counts as absent.
export function delegateOutputHasCard(parsed: Record<string, unknown> | undefined): boolean {
  return parsed === undefined || !!str(parsed, "delegate_id");
}

// deriveQuotes flattens the child's turns into its authored lines. Two
// exclusions, both deliberate:
// - round_timings items: a timing annotation is not an action, and a chatty
//   child's feed otherwise drowns real steps in them (every round produces
//   one). Excluded by eventKind - the stable typed discriminator, not by
//   matching the "Round timings" description text.
// - intent-less tool calls: a whitespace-only description is ABSENCE, not a
//   step - the same statedIntentOf rule the main transcript's tool row
//   applies, so a line is a quote on one surface iff it is on the other.
export function deriveQuotes(items: ItemModel[]): Quote[] {
  const out: Quote[] = [];
  for (const it of items) {
    if (it.eventKind === "round_timings") continue;
    if (it.type === "agentMessage") {
      // Messages quote as plain text: a final report's markdown structure
      // ("## Summary", "**Fixed**") is noise on a one-line glance.
      // An outlined message carries its one-line digest beside the stripped
      // body, so the quote survives until the full body is fetched.
      const text = plainQuoteLine(it.text) || plainQuoteLine(it.outlineMeta?.firstSubstantiveLine ?? "");
      if (text !== "") out.push({ id: it.id, text, msg: true, startedAt: it.startedAt, completedAt: it.completedAt });
      continue;
    }
    const intent = statedIntentOf(it);
    if (intent !== undefined) {
      out.push({ id: it.id, text: intent, msg: false, startedAt: it.startedAt, completedAt: it.completedAt });
    }
  }
  return out;
}

// Stable exhaustion evidence belongs in the expanded region.
function JobDetailSection({ row, stable }: { row: SubagentRow; stable: DelegatePresentation | undefined }) {
  const exhaustionBudget = stable ? stable.exhaustionBudget : row.exhaustionBudget;
  const exhaustionLimit = stable ? stable.exhaustionLimit : row.exhaustionLimit;
  if (exhaustionBudget === undefined && exhaustionLimit === undefined) {
    return null;
  }
  return (
    <section className={CLASS.section} data-testid="subagent-job-detail">
      <Eyebrow>Job</Eyebrow>
      <div className={CLASS.mandate}>
        Exhaustion budget: {exhaustionBudget ?? "?"} of {exhaustionLimit ?? "?"}
      </div>
    </section>
  );
}

// Overscan mounts cards before the reader sees them. Only the quote and
// counts need a child transcript; status stays live through the parent.
function useChildHistory(ref: string | undefined, preview: boolean) {
  const card = useRef<HTMLDivElement>(null);
  const doc = usePaneDocument();
  const visible = usePaneVisible() && !preview;
  const turns = useThreadsStore((s) =>
    ref === undefined || s.deletedRefs.has(ref) ? null : s.watchedThreads.get(ref)?.turns,
  );
  const detail = useMemo(() => {
    if (!turns) return;
    // A turn that was cut off before it recorded anything is in no page of history that is read anew.
    const realTurns = turns.filter((t) => t.id !== SYSTEM_PRELUDE_TURN_ID && t.items.length > 0);
    return {
      ref,
      quotes: deriveQuotes(turns.flatMap((t) => t.items)).slice(-RECENT_QUOTES_CAP),
      turnCount: realTurns.length,
      callCount: realTurns.flatMap((t) => t.items).filter((it) => it.type === "commandExecution").length,
    };
  }, [ref, turns]);
  // Keep the reader's place across tab switches without retaining the child model.
  const [paused, setPaused] = useState<typeof detail>();
  const release = useEffectEvent((watchedRef: string) => {
    if (detail?.ref === watchedRef) setPaused(detail);
    threadsStore.getState().releaseWatchedThread(watchedRef);
  });
  useEffect(() => {
    if (!visible || ref === undefined || !card.current) return;
    const Observer = doc.defaultView?.IntersectionObserver;
    let inView = !Observer;
    let watching = false;
    const sync = () => {
      const needed = inView && doc.visibilityState !== "hidden";
      if (needed === watching) return;
      watching = needed;
      if (needed)
        threadsStore
          .getState()
          .watchThread(ref, { includeTurns: true })
          .catch(() => {});
      else release(ref);
    };
    let disposed = false;
    const observer =
      Observer &&
      new Observer((entries) => {
        if (disposed) return;
        inView = entries.at(-1)?.isIntersecting ?? false;
        sync();
      });
    observer?.observe(card.current);
    doc.addEventListener("visibilitychange", sync);
    sync();
    return () => {
      disposed = true;
      observer?.disconnect();
      doc.removeEventListener("visibilitychange", sync);
      if (watching) release(ref);
    };
  }, [ref, doc, visible]);
  return { card, detail: detail ?? (turns !== null && paused?.ref === ref ? paused : undefined) };
}

function SubagentCard({
  row,
  turnId,
  sessionRef,
}: {
  row: SubagentRow;
  turnId: string;
  sessionRef: string | undefined;
}) {
  const scopeKey = turnScopeKey(sessionRef, turnId);
  const context = useTranscriptRenderContext();
  const entities = useEntityViews();
  const entityOwner = useEntityOwnerRef() ?? sessionRef;
  const transcriptRef = row.transcriptRef;
  const { card, detail } = useChildHistory(transcriptRef, context.surface === "preview");

  const storedStable = useThreadsStore((s) => {
    if (sessionRef === undefined || row.delegateId === undefined) return undefined;
    const owner = s.threads.get(sessionRef) ?? s.watchedThreads.get(sessionRef);
    return currentDelegate(row.delegateId, sessionRef, owner, undefined, transcriptRef);
  });
  const stable =
    currentDelegate(row.delegateId, entityOwner ?? context.thread?.ref, context.thread, entities, transcriptRef) ??
    (entities === undefined && context.thread === undefined ? storedStable : undefined);
  const lookupOwner = entityOwner ?? context.thread?.ref;
  useDelegateLookupDemand(
    Boolean(
      row.delegateId &&
        entities &&
        lookupOwner &&
        stable === undefined &&
        findEntityView(entities, "delegate", row.delegateId, lookupOwner) === undefined,
    ),
  );
  const displayKind = effectiveRowKind(row, stable);
  const childRunning = displayKind === "running";

  const { quotes = [], turnCount, callCount } = detail ?? {};
  // A stable delegate's reason is a code; its ending in words (#3327).
  const reason = stable ? delegateEndingText(stable) : row.resultPreview;
  // Failures lead with their reason; other cards use the child's latest words.
  const latestQuote = quotes.at(-1)?.text;
  const quoteText = displayKind === "failed" && reason ? `✕ ${reason}` : (latestQuote ?? (reason || undefined));

  const stableUsage = stable?.usage;
  // A half-present usage pair would be a guess, so omit it.
  const usage =
    stableUsage?.inputTokens !== undefined && stableUsage.outputTokens !== undefined
      ? formatUsagePair({ inputTokens: stableUsage.inputTokens, outputTokens: stableUsage.outputTokens })
      : null;
  const statsSegments: { key: "turns" | "calls" | "usage"; text: string }[] = [];
  if (turnCount !== undefined) {
    statsSegments.push({ key: "turns", text: `${turnCount} ${turnCount === 1 ? "turn" : "turns"}` });
  }
  if (callCount !== undefined) {
    statsSegments.push({ key: "calls", text: `${callCount} ${callCount === 1 ? "call" : "calls"}` });
  }
  if (usage) statsSegments.push({ key: "usage", text: usage });

  const nowMs = useSessionNow();
  // Only the stable projection supplies a child's run window: the launch
  // call's timestamps measure the invocation, not the child's runtime.
  const clockMs = stable === undefined ? undefined : delegateTiming(stable, nowMs).durationMs;

  // Deterministic scoping preserves disclosure state across virtualization.
  const disclosureId = `subagent-quotes-${encodeURIComponent(scopeKey)}-${encodeURIComponent(row.rowKey)}`;
  const open = isDisclosureOpen(disclosureId, false);

  return (
    <div ref={card} className={CLASS.card} data-testid="subagent-row" data-kind={displayKind}>
      <VisuallyHidden>{`Delegate ${row.delegateId ?? row.rowKey.replace(/^[^:]+:/, "")}`}</VisuallyHidden>
      <VisuallyHidden>{`Status: ${displayKind}`}</VisuallyHidden>
      {/* The card's FIRST line is the status line: the lifecycle word leads,
          and the turn/call counts and run clock ride WITH it on one line. The
          child's latest words (the quote) follow below, secondary. */}
      {/* The line's numbers ride as data too (turns, calls, the clock's
          milliseconds, the token pair), beside the words that show them. */}
      <ToolMeta
        className={CLASS.stats}
        data-testid="subagent-stats"
        data-status-line="delegate"
        data-kind={displayKind}
        data-turns={turnCount}
        data-calls={callCount}
        data-clock-ms={clockMs}
        data-input-tokens={usage ? stableUsage?.inputTokens : undefined}
        data-output-tokens={usage ? stableUsage?.outputTokens : undefined}
        segments={[
          {
            key: "status",
            content: (
              <>
                <span className={CLASS.statusGlyph} data-testid="subagent-status-glyph" aria-hidden="true">
                  {DELEGATE_STATUS[delegateStatusKey(displayKind, stable)].glyph}
                </span>
                <DelegateStatusWord kind={displayKind} stable={stable} />
              </>
            ),
          },
          ...statsSegments.map((segment) => ({
            key: segment.key,
            content: <span data-segment={segment.key}>{segment.text}</span>,
          })),
        ]}
        trailing={
          <>
            {clockMs !== undefined && (
              <span className={CLASS.clock} data-segment="clock">
                {formatElapsed(clockMs)}
              </span>
            )}
            <Tooltip label={open ? "Hide recent activity" : "Show recent activity"}>
              <IconButton
                label={open ? "Hide recent activity" : "Show recent activity"}
                icon={<Chevron direction={open ? "down" : "right"} />}
                variant="quiet"
                size="xs"
                aria-expanded={open}
                aria-controls={disclosureId}
                onClick={(event) => {
                  event.stopPropagation();
                  toggleDisclosure(disclosureId, false);
                }}
              />
            </Tooltip>
          </>
        }
      />
      {quoteText ? (
        <em className={CLASS.quote} data-testid="subagent-quote">
          {quoteText}
        </em>
      ) : detail ? (
        <div data-testid="subagent-quotes-empty">
          <EmptyState size="compact" title="No activity yet" reason="empty" />
        </div>
      ) : (
        <InlineNotice tone="neutral" live="off" data-testid="subagent-quotes-empty" data-reason="unavailable">
          Child activity unavailable
        </InlineNotice>
      )}
      {open && (
        <section
          id={disclosureId}
          aria-label={`Recent activity for ${row.delegateId ?? "delegate"}`}
          className={CLASS.quotes}
          data-testid="subagent-quotes"
        >
          {quotes.length > 0 ? (
            <ol className={CLASS.quotesList}>
              {quotes.map((q) => {
                // The chronologically last quote is live while the child runs.
                const live = childRunning && q === quotes.at(-1);
                // In-flight stamped work gets an ellipsis; missing stamps omit time.
                const runtime =
                  q.startedAt !== undefined && q.completedAt !== undefined
                    ? formatElapsed(Date.parse(q.completedAt) - Date.parse(q.startedAt))
                    : live && q.startedAt !== undefined
                      ? "…"
                      : undefined;
                // Relative start time (absolute on hover) replaces the
                // always-visible wall clock; an unparseable start omits it.
                const startMs = q.startedAt !== undefined ? Date.parse(q.startedAt) : Number.NaN;
                const hasStart = !Number.isNaN(startMs);
                return (
                  <li key={q.id} className={live ? `${CLASS.quoteItem} ${CLASS.quoteLive}` : CLASS.quoteItem}>
                    <span className={CLASS.quoteText}>
                      {q.msg ? <em className={CLASS.quoteMsg}>{q.text}</em> : q.text}
                    </span>
                    {(runtime !== undefined || hasStart) && (
                      <span className={CLASS.quoteMeta}>
                        {runtime !== undefined && <span>{runtime}</span>}
                        {runtime !== undefined && hasStart && <span className={CLASS.statsSep}>·</span>}
                        {hasStart && <Timestamp value={startMs} now={nowMs} />}
                      </span>
                    )}
                  </li>
                );
              })}
            </ol>
          ) : (
            <EmptyState
              size="compact"
              title={detail ? "No activity yet" : "Activity unavailable"}
              reason={detail ? "empty" : "unavailable"}
            />
          )}
          {row.receiptStatus !== undefined && (
            <div className={CLASS.mandate} data-testid="subagent-receipt">
              <div>Launch receipt: {row.receiptStatus}</div>
              {row.resultPreview && <div>{row.resultPreview}</div>}
            </div>
          )}
          <JobDetailSection row={row} stable={stable} />
        </section>
      )}
    </div>
  );
}

export function rowFromDelegateItem(
  item: ItemModel,
  live = false,
): {
  rowKey: string;
  migrateFromRowKey?: string;
  row: Omit<SubagentRow, "rowKey">;
} | null {
  const parsed = parseJSONObject(item.output);
  const outlined = item.outlineMeta?.delegate;
  const status = (parsed ? str(parsed, "status") : undefined) ?? outlined?.status;
  const delegateId = (parsed ? str(parsed, "delegate_id") : undefined) ?? outlined?.delegateId;
  // A settled activation-only result is historical data, not a stable
  // delegate control identity. Keep an in-flight call-keyed placeholder, but
  // never turn job_id into a delegate row.
  if (!delegateOutputHasCard(parsed) && outlined?.delegateId === undefined) return null;
  const transcriptRef = (parsed ? str(parsed, "transcript_ref") : undefined) ?? outlined?.transcriptRef;
  // The tool output's reason is a code; the card and its receipt say it in
  // words (#3327).
  const ending = parsed
    ? delegateEndingText({ outcome: status, reason: str(parsed, "reason"), error: str(parsed, "error") })
    : delegateEndingText({ outcome: outlined?.status, reason: outlined?.reason, error: outlined?.error });
  const exhaustionBudget = (parsed ? str(parsed, "exhaustion_budget") : undefined) ?? outlined?.exhaustionBudget;
  const exhaustionLimit =
    (parsed && typeof parsed.exhaustion_limit === "number" ? parsed.exhaustion_limit : undefined) ??
    outlined?.exhaustionLimit;
  const fallbackRowKey = resolveRowKey(undefined, item.callId ?? item.id);
  const rowKey = resolveRowKey(delegateId, item.callId ?? item.id);
  return {
    rowKey,
    migrateFromRowKey: rowKey === fallbackRowKey ? undefined : fallbackRowKey,
    row: {
      receiptStatus: status,
      launching: live || item.status === "inProgress",
      delegateId,
      transcriptRef,
      startedAt: item.startedAt,
      completedAt: item.completedAt,
      resultPreview: ending ?? "",
      exhaustionBudget,
      exhaustionLimit,
    },
  };
}

function DelegateBody({ item, live, sessionRef }: ToolRenderProps) {
  const scopeKey = turnScopeKey(sessionRef, item.turnId);
  const projected = rowFromDelegateItem(item, live);
  const storedRow = useSubagentRow(scopeKey, projected?.rowKey ?? "");

  if (!projected) return null;
  return (
    <SubagentCard
      row={storedRow ?? { rowKey: projected.rowKey, ...projected.row }}
      turnId={item.turnId}
      sessionRef={sessionRef}
    />
  );
}

// The standalone status line a collapsed (or card-less) delegate row shows
// below the intent line - the descriptor's statusLine hook (toolRenderers.ts)
// mounts it, so this module owns the surface end-to-end with the card's own
// first line: same word component, same state attributes, same
// data-status-line identity.
function DelegateStatusLine({ item, live, sessionRef, thread, expanded }: ToolStatusLineProps) {
  const entities = useEntityViews();
  const entityOwner = useEntityOwnerRef() ?? sessionRef;
  const { parsed, stable, kind } = delegateStableState(item, live, entityOwner, thread, entities);
  const hidden = expanded && delegateOutputHasCard(parsed);
  const delegateId = (parsed ? str(parsed, "delegate_id") : undefined) || item.outlineMeta?.delegate?.delegateId;
  useDelegateLookupDemand(
    !hidden &&
      Boolean(
        delegateId &&
          entities &&
          entityOwner &&
          stable === undefined &&
          findEntityView(entities, "delegate", delegateId, entityOwner) === undefined,
      ),
  );
  // While the expanded card renders, its own first line carries the lifecycle
  // word; a standalone div here would duplicate it on back-to-back lines.
  // Collapsed - or for an activation-only receipt whose card renders nothing -
  // this line is the row's only status surface.
  if (hidden) return null;
  return (
    <div className={CLASS.lifecycle} data-testid="delegate-lifecycle" data-status-line="delegate" data-kind={kind}>
      <DelegateStatusWord kind={kind} stable={stable} />
    </div>
  );
}

registerToolRenderer({
  match: "delegate",
  fold: "never", // a delegate card is never folded away into a run
  icon: "delegate",
  summary: delegateSummary,
  // open ⤢ rides the delegate row's trailing slot (visible folded or not) -
  // ToolCallItem owns the control; the descriptor declares WHAT it targets.
  openTranscriptRef(item: ItemModel) {
    const parsed = parseJSONObject(item.output);
    // Same stable-identity gate as rowFromDelegateItem: an activation-only
    // job_id result has no child transcript worth opening from here.
    if (!parsed || !str(parsed, "delegate_id")) {
      return item.outlineMeta?.delegate?.delegateId === undefined ? undefined : item.outlineMeta.delegate.transcriptRef;
    }
    return str(parsed, "transcript_ref");
  },
  body: DelegateBody,
  statusLine: DelegateStatusLine,
  // A delegate call is a status card, not a fold-to-open tool row: opening
  // at settle makes the card visible without a click. Child watching exists
  // only while the body is in view, for quotes and stats; the collapsed
  // lifecycle word comes from the stable owner projection. A manual collapse
  // afterward still sticks (ToolCallItem's own autoDefault vs. store-backed
  // toggle). This descriptor's own autoExpand is the delegate's posture -
  // task_list settles FOLDED instead (its folded line already carries the
  // news), so do not unify the two.
  autoExpand: () => true,
});
