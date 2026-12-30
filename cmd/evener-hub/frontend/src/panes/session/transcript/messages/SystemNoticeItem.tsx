// The systemMessage item renderer: quiet lifecycle/skill notices (model
// switch, skill activation, plugin loads, hook completions, round timings,
// ...) plus the scaffolding blocks (the session system prompt and compaction
// summaries and shared-notes snapshots). Scaffolding is classified off the wire's typed
// ThreadItem.eventKind discriminator (carried onto ItemModel by reducer.ts's
// wireItemToModel) and rendered as a collapsed-by-default disclosure. One more
// kind earns an identity of its own: a persisted turn failure ("error"), which
// is the one system item a reader actively hunts for rather than scrolls past
// - see FailureLine below. Every other kind gets the SAME honest, quiet
// one-line/grouped treatment, without a separate visual identity per sub-kind.
// That already satisfies "system/skill notices: collapsed-by-default quiet
// groups" literally (a skill activation IS a systemMessage item, so it gets
// the quiet/grouped treatment). See the wave-4 T2 report for the uniform
// non-scaffold treatment as a deliberate scope simplification.
//
// Grouping (systemGrouping.ts's systemRunFor/shouldGroup) is recomputed
// fresh from turn.items on every render: a run of 3+ consecutive
// systemMessage items collapses into one disclosure, rendered only by the
// run's FIRST member (every other member of a grouped run renders nothing -
// its content already appears inside the first member's group). A run
// under 3 renders each item as its own standalone line, matching parity
// (contracts-transcript-scroll-liveness.md #12). A failure joins no run at
// all, so no disclosure can hold it behind a summary describing a different
// item.

import type { ItemModel, TurnModel } from "@evener/appwire-client";
import {
  APPROVAL_DECISION_EVENT_KIND,
  approvalDecisionOf,
  attentionWarningNotice,
  firstLine,
  formatCharCount,
  formatDurationMs,
  isErrorEvent,
  isQuietYield,
  MEMORY_CONTEXT_EVENT_KIND,
  scopedDisclosureId,
  systemEventWords,
} from "@evener/appwire-client";
import { type ReactNode, useEffect } from "react";
import {
  disclosureScopeForSession,
  expandDetailsByDefault,
  useTranscriptRenderContext,
} from "../../../../transcriptDisplay/renderContext";
import {
  Button,
  Chevron,
  Disclosure,
  disclosureDefault,
  FailureGlyph,
  isDisclosureOpen,
  Markdown,
} from "../../../../widgets";
import { toggleDisclosure } from "../../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../../widgets/internal/requireClass";
import { MissingBody, useBodyHydration, useBodyMissing, useHydratedItem } from "../bodyHydration";
import { stableItemKey } from "../stableEntryKey";
import type { MemberAnchorAttributes } from "../ToolRunGroup";
import { isHookFailure, SYSTEM_PROMPT_ITEM_ID } from "../transcriptVisibility";
import { FAILURE_FALLBACK_LABEL, failureText } from "../turnFailure";
import { type ItemRenderProps, registerItemRenderer } from "../types";
import { AgentMarkdown } from "./AgentMarkdown";
import { MemoryContextDisclosure } from "./MemoryContextItem";
import { MessageTimestamp } from "./MessageTimestamp";
import { pctLabel, roundTimingsHeadline, roundTimingsSummary } from "./roundTimingsView";
import {
  FALLBACK_LABEL,
  isRoundTimingsItem,
  isScaffoldItem,
  noticeText,
  type SystemRun,
  shortenedApprovalPath,
  shouldGroup,
  systemRunFor,
} from "./systemGrouping";
import styles from "./systemnoticeitem.module.css";
import { useTranscriptDisclosure } from "./useTranscriptDisclosure";
import { WarningBlock } from "./WarningItem";

const CLASS = {
  line: requireClass(styles.line, "systemnoticeitem.module.css", "line"),
  quietYield: requireClass(styles.quietYield, "systemnoticeitem.module.css", "quietYield"),
  quietYieldCommentary: requireClass(
    styles.quietYieldCommentary,
    "systemnoticeitem.module.css",
    "quietYieldCommentary",
  ),
  failure: requireClass(styles.failure, "systemnoticeitem.module.css", "failure"),
  failureIcon: requireClass(styles.failureIcon, "systemnoticeitem.module.css", "failureIcon"),
  failureText: requireClass(styles.failureText, "systemnoticeitem.module.css", "failureText"),
  groupBody: requireClass(styles.groupBody, "systemnoticeitem.module.css", "groupBody"),
  scaffoldBody: requireClass(styles.scaffoldBody, "systemnoticeitem.module.css", "scaffoldBody"),
  literalBody: requireClass(styles.literalBody, "systemnoticeitem.module.css", "literalBody"),
  approval: requireClass(styles.approval, "systemnoticeitem.module.css", "approval"),
};

// SYSTEM_PROMPT_ITEM_ID (imported above) is the narrow fallback signal for a
// system prompt projected by an older daemon that predates the typed
// system_prompt eventKind - see its definition in transcriptVisibility.ts,
// which classifies the same item for the "Prompt loaded" setting.

// The quiet one-liner itself. data-fallback marks a line whose event said
// nothing, so it reads the category label.
function NoticeLine({ text, fallback }: { text: ReactNode; fallback?: boolean }) {
  return (
    <div className={CLASS.line} data-testid="system-notice-line" data-fallback={fallback ? "true" : undefined}>
      {text}
    </div>
  );
}

// The system prompt, by its typed eventKind, or by the stable id for an older
// daemon that predates it.
function isSystemPromptItem(item: ItemModel): boolean {
  return item.eventKind === "system_prompt" || item.id === SYSTEM_PROMPT_ITEM_ID;
}

// scaffoldLabel names the disclosure's collapsed summary: the system
// prompt gets its own exact, honest label (never a snippet of its own
// content, which routinely opens with something less recognizable than
// "System prompt") - keyed off the typed system_prompt eventKind, or the
// stable id for an older daemon that predates it; any other scaffolding item
// falls back to the same first-line preview SystemGroup already uses for its
// own summary.
function scaffoldLabel(item: ItemModel): string {
  if (isSystemPromptItem(item)) return "System prompt";
  // A compaction's summary or checkpoint folds under the label the phone uses.
  return systemEventWords(item).label ?? (firstLine(noticeText(item), 60) || FALLBACK_LABEL);
}

// ScaffoldDisclosure is the collapsed-by-default treatment for the system
// prompt and any other long system-injected text (webui-ux-transcript C1):
// collapsed to one quiet line ("System prompt · 8.2K chars") by default;
// expanding renders the FULL text through the same Markdown pipeline every
// other message body uses. Shared-notes snapshots preserve their literal text
// and stay folded at every level until explicitly opened.
function ScaffoldDisclosure({ item, sessionRef }: { item: ItemModel; sessionRef?: string }) {
  const context = useTranscriptRenderContext();
  const disclosureScope = disclosureScopeForSession(context, sessionRef);
  // Open/closed state lives in the shared disclosureStore keyed by session ref
  // plus item id, so an expanded scaffold survives a remount without colliding
  // with the same item id in another session. Collapsed by default.
  const disclosureKey = scopedDisclosureId(disclosureScope, item.id);
  const isNotesSnapshot = item.eventKind === "notes-context";
  const disclosureFallback =
    !isNotesSnapshot && (expandDetailsByDefault(context.config) || disclosureDefault(disclosureScope, item.id, false));
  const expanded = isDisclosureOpen(
    disclosureKey,
    disclosureFallback,
    isNotesSnapshot ? { ignoreBaseline: true } : undefined,
  );
  // Opening an outlined scaffold is a demand for its body: pin it and ask
  // as a high-priority disclosure read, matching the tool and user rows.
  const hydrator = useBodyHydration();
  const hydratedItem = useHydratedItem(item, hydrator);
  const bodyMissing = useBodyMissing(hydratedItem, hydrator);
  const omittedBody = item.bodyOmitted === true;
  const transcriptKey = item.transcriptKey;
  useEffect(() => {
    if (hydrator === undefined || !expanded || transcriptKey === undefined) return;
    hydrator.pin("disclosure", transcriptKey);
    if (omittedBody) hydrator.requestItems([item], "disclosure", true);
    return () => hydrator.unpin("disclosure", transcriptKey);
  }, [hydrator, expanded, omittedBody, transcriptKey, item]);
  return (
    <Disclosure
      variant="quiet"
      id={disclosureKey}
      defaultOpen={disclosureFallback}
      ignoreBaseline={isNotesSnapshot}
      data-testid="system-notice-scaffold"
      summary={
        <span
          data-kind={isSystemPromptItem(item) ? "system-prompt" : item.eventKind}
          data-chars={hydratedItem.text.length}
        >
          {scaffoldLabel(hydratedItem)} · {formatCharCount(hydratedItem.text.length)}
        </span>
      }
    >
      <div className={CLASS.scaffoldBody} data-testid="system-notice-scaffold-body" data-message-body="">
        {bodyMissing ? (
          <MissingBody />
        ) : isNotesSnapshot ? (
          <pre className={CLASS.literalBody}>{hydratedItem.text}</pre>
        ) : (
          <Markdown source={hydratedItem.text} />
        )}
      </div>
    </Disclosure>
  );
}

// RoundTimingsLine is the round_timings systemMessage item's redesigned
// display (kata 7zkv): the raw dump ("Round 0 total=6.411312958s
// llm=4.935822084s context=8.625µs ...") answered "where did this round go"
// only if a reader did the arithmetic themselves. This reads the real
// per-phase numbers (roundTimingsSummary, from item.raw) and leads with the
// one phase that actually explains the round's length, at a precision a
// reader can act on (whole ms, not ns) - negligible (<1ms) phases dropped
// rather than rounded into a false "1ms".
//
// It is ONE quiet line with no disclosure (Jesse's review call on the
// tiered-density follow-up: the expanded breakdown - LLM/Tools/Overhead
// rows - was more furniture than the opt-in diagnostic is worth). The full
// per-phase breakdown stays reachable on the line's hover title; nothing
// else is lost, since the raw numbers remain on the wire item itself.
//
// Falls back to the plain prose line when raw is absent or malformed - a
// heterogeneous-version relay from a daemon predating this field still shows
// something rather than nothing.
function RoundTimingsLine({ item }: { item: ItemModel }) {
  const summary = roundTimingsSummary(item.raw);
  if (!summary) return <NoticeLine text={noticeText(item)} fallback={!systemEventWords(item).text} />;
  if (!summary.dominant) {
    // Every tracked phase rounded under 1ms - nothing to break down further.
    return <NoticeLine text={roundTimingsHeadline(summary)} />;
  }
  const headline = roundTimingsHeadline(summary);
  const breakdown = [
    ...summary.phases.map((phase) => `${phase.label} ${formatDurationMs(phase.ms)} (${pctLabel(phase.pct)})`),
    ...(summary.omittedCount > 0
      ? [`+ ${summary.omittedCount} phase${summary.omittedCount === 1 ? "" : "s"} under 1ms`]
      : []),
  ].join("\n");
  return (
    <div
      className={CLASS.line}
      data-testid="system-notice-line"
      data-round={summary.round}
      data-dominant-phase={summary.dominant.key}
      data-omitted-phases={summary.omittedCount}
      title={breakdown}
    >
      {headline}
    </div>
  );
}

// ApprovalDecisionLine is a human's Allow or Deny on a sandbox escalation, as
// history: "Allowed: write /path" and when. It is a decision the reader
// made, like a question's answer, so it reads at the quiet line's size but
// never folds into a run (systemGrouping's joinsRun).
function ApprovalDecisionLine({ item, sessionRef }: { item: ItemModel; sessionRef?: string }) {
  const decidedAt = Date.parse(item.startedAt ?? "");
  const decision = approvalDecisionOf(item);
  const text = noticeText(item);
  const path = decision?.deniedPath;
  const short = shortenedApprovalPath(item);
  const context = useTranscriptRenderContext();
  const disclosure = useTranscriptDisclosure({
    scope: disclosureScopeForSession(context, sessionRef),
    id: stableItemKey(item),
    defaultOpen: false,
  });
  const expanded = disclosure.open;
  return (
    <div
      className={CLASS.approval}
      data-testid="system-notice-approval"
      data-approved={decision ? String(decision.approved) : undefined}
    >
      <span data-testid="system-notice-approval-text" data-message-body="">
        {path && text.endsWith(path) ? (
          short ? (
            <Button
              variant="quiet"
              size="sm"
              wrap
              aria-label={text}
              aria-expanded={expanded}
              onClick={() => toggleDisclosure(disclosure.key, disclosure.fallback)}
            >
              <span>{short.prefix}</span>
              <bdi dir="ltr">
                <span hidden={!expanded}>{short.directory}</span>
                {short.leaf}
              </bdi>
              <Chevron open={expanded} />
            </Button>
          ) : (
            <>
              <span>{text.slice(0, -path.length)}</span>
              <bdi dir="ltr">{path}</bdi>
            </>
          )
        ) : (
          text
        )}
      </span>
      {Number.isFinite(decidedAt) && <MessageTimestamp value={decidedAt} />}
    </div>
  );
}

// FailureLine is a turn failure: the one systemMessage a reader is hunting for
// (three research personas named a failure first, unprompted), so it wears the
// same row grammar a failed tool call does - the --danger FailureGlyph widget
// plus full-contrast ink - rather than the quiet --ink-low one-liner every
// lifecycle notice shares. data-attention="error" is the same urgent anchor
// ToolCallItem tags a failed row with (parity §11).
function FailureLine({ item, turn }: { item: ItemModel; turn: TurnModel }) {
  const text = failureText(item, turn);
  return (
    <div
      className={CLASS.failure}
      data-testid="system-notice-failure"
      data-attention="error"
      data-fallback={text ? undefined : "true"}
    >
      <span className={CLASS.failureIcon}>
        <FailureGlyph />
      </span>
      <span className={CLASS.failureText} data-message-body="">
        {text ?? FAILURE_FALLBACK_LABEL}
      </span>
    </div>
  );
}

// QuietYieldLine is the quiet communicate({next:"log_quietly_and_end_turn"})
// note, and it is a chat message, not a disclosure: the full note renders
// as flat selectable prose, with any companion assistant prose demoted onto
// the item rendered flat beneath it.
function QuietYieldLine({ item }: { item: ItemModel }) {
  const words = systemEventWords(item);
  const commentary = words.commentary;
  return (
    <div className={CLASS.quietYield} data-testid="system-notice-line" data-message-body="">
      <AgentMarkdown source={words.text} />
      {commentary !== undefined && (
        <div className={CLASS.quietYieldCommentary} data-testid="system-notice-quiet-commentary" data-message-body="">
          <AgentMarkdown source={commentary} />
        </div>
      )}
    </div>
  );
}

function SystemLine({ item, turn, sessionRef }: { item: ItemModel; turn: TurnModel; sessionRef?: string }) {
  if (isErrorEvent(item) || isHookFailure(item)) return <FailureLine item={item} turn={turn} />;
  // A daemon warning a human should see (not an informational one) gets the
  // warning block a type:"warning" item gets, not the quiet line (#3387).
  const attention = attentionWarningNotice(item);
  if (attention)
    return (
      <WarningBlock
        item={item}
        sessionRef={sessionRef}
        title={attention.title}
        message={attention.message}
        hint={attention.hint}
      />
    );
  // A memory refresh is its own notification, never read as a generic system
  // line: the steering-style "Refreshed my memory" disclosure with a formatted
  // body and a folded literal source.
  if (item.eventKind === MEMORY_CONTEXT_EVENT_KIND) {
    return <MemoryContextDisclosure item={item} sessionRef={sessionRef} />;
  }
  if (isScaffoldItem(item)) return <ScaffoldDisclosure item={item} sessionRef={sessionRef} />;
  if (isRoundTimingsItem(item)) return <RoundTimingsLine item={item} />;
  if (item.eventKind === APPROVAL_DECISION_EVENT_KIND)
    return <ApprovalDecisionLine item={item} sessionRef={sessionRef} />;
  if (isQuietYield(item)) return <QuietYieldLine item={item} />;
  return <NoticeLine text={noticeText(item)} fallback={!systemEventWords(item).text} />;
}

function SystemGroup({
  run,
  turn,
  sessionRef,
  memberAnchorFor,
}: {
  run: SystemRun;
  turn: TurnModel;
  sessionRef?: string;
  memberAnchorFor?: (item: ItemModel) => MemberAnchorAttributes | undefined;
}) {
  const count = run.items.length;
  // Every SystemGroup caller already checked shouldGroup(run), i.e.
  // count >= MIN_GROUP_SIZE - so items[0] always exists. That guarantee
  // lives in the caller, not in SystemRun's own type, so check it for real
  // here rather than asserting past it.
  const firstItem = run.items[0];
  if (!firstItem) throw new Error("SystemGroup rendered with an empty run");
  const first = firstLine(noticeText(firstItem), 60);
  // Open/closed state lives in the shared disclosureStore keyed by session ref
  // plus the run's first item id - the run's stable identity across renders -
  // so an expanded group survives a remount without cross-session collision.
  const context = useTranscriptRenderContext();
  const disclosure = useTranscriptDisclosure({
    scope: disclosureScopeForSession(context, sessionRef),
    id: stableItemKey(firstItem),
    defaultOpen: expandDetailsByDefault(context.config),
  });
  return (
    <Disclosure
      variant="quiet"
      id={disclosure.key}
      defaultOpen={disclosure.fallback}
      data-testid="system-notice-group"
      summary={
        <span data-count={count}>
          {count} system events · <span data-slot="preview">{first}</span>
        </span>
      }
    >
      <div className={CLASS.groupBody} data-message-body="">
        {disclosure.open &&
          run.items.map((it) => {
            const anchor = memberAnchorFor?.(it);
            return anchor ? (
              <div key={it.id} {...anchor}>
                <SystemLine item={it} turn={turn} sessionRef={sessionRef} />
              </div>
            ) : (
              <SystemLine key={it.id} item={it} turn={turn} sessionRef={sessionRef} />
            );
          })}
      </div>
    </Disclosure>
  );
}

/** One coalesced run of notices, as the item-level row list renders it. The
 * caller already decided the run (transcriptRows.ts); the group's disclosure
 * is keyed by the leader's immutable recorded identity so Find, the Full
 * baseline, and the row itself all name it the same way. */
export function SystemNoticeGroup({
  items,
  turn,
  sessionRef,
  memberAnchorFor,
}: {
  items: readonly ItemModel[];
  turn: TurnModel;
  sessionRef?: string;
  memberAnchorFor?: (item: ItemModel) => MemberAnchorAttributes | undefined;
}) {
  return (
    <SystemGroup
      run={{ items: [...items], isFirst: true }}
      turn={turn}
      sessionRef={sessionRef}
      memberAnchorFor={memberAnchorFor}
    />
  );
}

// Deliberately NOT memoized with types.ts's ignoringTurn, unlike every
// other registered item renderer (wave-4 T5c): this component reads
// turn.items (systemRunFor, above) to compute its own consecutive-run
// grouping, so its correct output depends on turn identity - a sibling
// system item joining or leaving this item's run changes turn.items
// without changing THIS item's own reference or live status, and ignoring
// turn identity would leave an already-mounted run stale (still showing as
// standalone lines, or the wrong count) when that happens. The accepted
// cost: unmemoized, this component re-renders on EVERY delta whenever its
// turn is visible (its unmemoized ancestors re-invoke it regardless of
// props - React only bails out at a memo boundary). That is fine here
// because its render is cheap - one linear systemRunFor scan plus a few
// divs, no markdown/diff work - unlike the heavy renderers ignoringTurn
// exists to protect.
export function SystemNoticeItem({ item, turn, sessionRef }: ItemRenderProps) {
  const run = systemRunFor(turn.items, item.id);
  if (!run) return null; // defensive - the registry only dispatches systemMessage items here

  if (shouldGroup(run)) {
    if (!run.isFirst) return null; // absorbed into the run's first member
    return <SystemGroup run={run} turn={turn} sessionRef={sessionRef} />;
  }

  return <SystemLine item={item} turn={turn} sessionRef={sessionRef} />;
}

registerItemRenderer("systemMessage", SystemNoticeItem);
