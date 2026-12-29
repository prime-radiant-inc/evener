import { htmlDisplayID } from "@evener/appwire-client";
import { useEntityOwnerRef, useEntityViews } from "../../../transcriptDisplay/entityViews";
import { DisplayBody } from "./tools/displayHtml";
// ToolCallItem is the item renderer for tool-call items - the wire's
// "commandExecution" ThreadItem.type (internal/appprojector/
// appwire_projection.go). It dispatches into the tool-renderer registry
// (toolRenderers.ts) by ItemModel.toolName, which pairs a raw-output default
// descriptor (toolRenderers.ts's DEFAULT_DESCRIPTOR) with the real per-tool
// descriptors registered under tools/.

import type { ItemModel, ThreadModel } from "@evener/appwire-client";
import {
  hasErrorText,
  isExitOnly,
  parseArgs,
  qualifySessionRef,
  scopedDisclosureId,
  str,
  toolExitCode,
} from "@evener/appwire-client";
import { memo, useEffect, useId, useLayoutEffect, useState } from "react";
import { useThreadsStore } from "../../../stores/threads";
import {
  disclosureScopeForSession,
  expandDetailsByDefault,
  summaryOpenByDefault,
  type TranscriptRenderContextValue,
  useTranscriptRenderContext,
} from "../../../transcriptDisplay/renderContext";
import { CodeBlock, StatusDot } from "../../../widgets";
import { disclosureDefault, isDisclosureOpen, toggleDisclosure } from "../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../widgets/internal/requireClass";
import { useFindReveal } from "../find/findReveal";
import {
  displayedSummaryOf,
  excerptAround,
  FIND_EXCERPT_MAX_CHARS,
  hidesToolIntent,
  holdsNeedle,
  toolCallTexts,
} from "../find/toolCallHits";
import { MissingBody, useBodyHydration, useBodyMissing, useHydratedItem } from "./bodyHydration";
import { clipCodePoints } from "./clipCodePoints";
import { fileCallOutcome } from "./fileCallOutcome";
import { FileOpenBesideButton, fileBesideReference } from "./fileOpenBeside";
import { ImageGallery } from "./flow/ImageGallery";
import { OpenTranscriptButton } from "./openTranscript";
import { navigablePeerSessionRef } from "./peerSessionRef";
import { statedIntentOf, ToolBodyPlaceholder, ToolRow } from "./ToolRow";
import styles from "./toolcallitem.module.css";
import { type ToolRendererDescriptor, toolCallFailed, toolRendererFor } from "./toolRenderers";
import { rowFromDelegateItem } from "./tools/subagentModule";
import {
  DELEGATE_STATUS,
  delegateStableState,
  removeSubagentRow,
  rowKeyForDelegateItem,
  type SubagentRowKind,
  turnScopeKey,
  upsertSubagentRow,
} from "./tools/subagentModuleStore";
import { type ItemRenderProps, ignoringTurn, registerItemRenderer } from "./types";

const CLASS = {
  call: requireClass(styles.call, "toolcallitem.module.css", "call"),
  body: requireClass(styles.body, "toolcallitem.module.css", "body"),
  error: requireClass(styles.error, "toolcallitem.module.css", "error"),
};

const DELEGATE_INTENT_PREVIEW_MAX = 120;

function delegateIntentOf(item: ItemModel): string | undefined {
  const statedIntent = statedIntentOf(item);
  if (statedIntent !== undefined) return statedIntent;

  const args = parseArgs(item.argumentsJSON);
  // Transcripts recorded before the rename carry the brief under `task`.
  const brief = (str(args, "prompt") ?? str(args, "task"))?.replace(/\s+/g, " ").trim();
  return brief === undefined || brief === "" ? undefined : clipCodePoints(brief, DELEGATE_INTENT_PREVIEW_MAX);
}

/** The words a row's intent line shows: the delegate's own brief (which the
 * projector never writes into `description`), else the stated intent - and the
 * projected neutral summary only where the call stated one for it to stand in
 * for. Find reads this same rule, so its hits are the text the row paints. */
export function displayedIntentOf(item: ItemModel, projectedSummary?: string): string | undefined {
  if (item.toolName === "delegate") return delegateIntentOf(item);
  const stated = statedIntentOf(item);
  if (projectedSummary !== undefined && stated !== undefined) return projectedSummary;
  return stated;
}

/** What Find is landed on in this row, when the row's own body folds or clips
 * the matching words away: the stretch of body text holding them, so the
 * words mount and can be painted. Nothing when they are already on the row's
 * visible lines - including when the opened body declares them through
 * `bodyTexts` - and nothing when Find is not landed here. */
function FindExcerpt({
  item,
  scope,
  intent,
  summary,
  cwd,
  bodyOpen,
}: {
  item: ItemModel;
  scope: string;
  /** The intent line as shown, always visible. */
  intent: string;
  /** The summary line as shown, empty while it is closed. */
  summary: string;
  /** The session's working directory, which the summary line reads at. */
  cwd: string | undefined;
  /** Whether the row's body is mounted. */
  bodyOpen: boolean;
}) {
  const needle = useFindReveal(scope, item.id);
  if (needle === "") return null;
  const texts = toolCallTexts(item, { intent, cwd });
  if (texts === null) return null;
  if (holdsNeedle(intent, needle) || (summary !== "" && holdsNeedle(summary, needle))) return null;
  // An open body needs no excerpt for a text it mounts: the second copy would
  // take Find's first range. A descriptor's `bodyPreviewTexts` names the
  // mounted subset; without it every `bodyTexts` entry mounts. A hit outside
  // that subset (a fold, a clip, a closed disclosure) keeps the excerpt.
  const descriptor = toolRendererFor(item.toolName ?? "");
  const shownBody = texts.visibleBody ?? texts.body;
  if (bodyOpen && descriptor.bodyTexts !== undefined && shownBody.some((text) => holdsNeedle(text, needle))) {
    return null;
  }
  for (const text of [...texts.body, texts.summary]) {
    const excerpt = excerptAround(text, needle, FIND_EXCERPT_MAX_CHARS);
    if (excerpt === null) continue;
    return (
      <div data-find-excerpt="">
        <CodeBlock text={excerpt} copyText={text} copyLabel="Copy matched text" fold={false} />
      </div>
    );
  }
  return null;
}

// summaryWhenExpanded resolves through one seam: a fixed string passes
// through, a per-item function (the task card's recap of THIS call) is
// applied to the item - so the render body below stays flat.
function callWhen(when: ToolRendererDescriptor["summaryWhenExpanded"], item: ItemModel): string | undefined {
  return typeof when === "function" ? when(item) : when;
}

// File rows use the same-turn structured approval decision. Only the
// derived state, never a streaming sibling's identity, affects the row.
type ToolProps = ItemRenderProps & { grouped?: boolean };

interface ToolCallItemBodyProps extends ToolProps {
  renderContext: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

// The entity map changes for other delegates too. Only the dot's kind belongs
// to the tool row; the status line and expanded card read their own details.
function ToolCallItemBody(props: ToolCallItemBodyProps) {
  const { item, live, sessionRef, thread } = props;
  const isDelegate = item.toolName === "delegate";
  const entities = useEntityViews(isDelegate);
  const entityOwner = useEntityOwnerRef() ?? sessionRef;
  const delegateKind = isDelegate ? delegateStableState(item, live, entityOwner, thread, entities).kind : undefined;
  const outcome = fileCallOutcome(item, props.turn, thread?.cwd, live);
  return <ToolCallContent {...props} delegateKind={delegateKind} outcome={outcome} />;
}

const ToolCallContent = memo(function ToolCallContent({
  item,
  live,
  sessionRef,
  projectedSummary,
  grouped,
  renderContext,
  thread,
  delegateKind,
  outcome,
}: ToolCallItemBodyProps & { delegateKind?: SubagentRowKind; outcome?: ReturnType<typeof fileCallOutcome> }) {
  const context = renderContext;
  const { config } = context;
  const disclosureScope = disclosureScopeForSession(context, sessionRef);
  const descriptor = toolRendererFor(item.toolName ?? "");
  const Body = descriptor.body;
  const isDelegate = delegateKind !== undefined;
  const delegateStatus =
    isDelegate && delegateKind !== "unknown" ? <StatusDot state={DELEGATE_STATUS[delegateKind].cadence} /> : undefined;
  const delegateScopeKey = turnScopeKey(sessionRef, item.turnId);

  useLayoutEffect(() => {
    if (!isDelegate) return;
    const projected = rowFromDelegateItem(item, live);
    if (!projected) {
      removeSubagentRow(delegateScopeKey, rowKeyForDelegateItem(item));
      return;
    }
    const { rowKey, migrateFromRowKey, row } = projected;
    upsertSubagentRow(delegateScopeKey, { rowKey, ...row }, migrateFromRowKey);
  }, [delegateScopeKey, isDelegate, item, live]);

  // Bind the referenced path once for both the row gate and the control, so
  // ToolRow never sees a trailing anchor for a control that renders nothing.
  const openBesidePath = outcome ? undefined : descriptor.openBesidePath?.(item);
  // Snapshot-only ThreadModel state; one by-ref subscription serves binding and summary().
  const cwd = thread?.cwd;
  const served = { artifactsDir: thread?.artifactsDir, scratchDir: thread?.scratchDir };
  const openBesideReference = fileBesideReference(openBesidePath, cwd, served);
  const openBesideButton =
    openBesideReference !== undefined && sessionRef !== undefined ? (
      <FileOpenBesideButton reference={openBesideReference} sessionRef={sessionRef} />
    ) : null;
  const canOpenBeside = openBesideButton !== null;
  // read_file (openBesideInline) quotes its path verbatim inside the summary,
  // so the control rides INLINE between the file name and the line range
  // rather than at the end of the line; openBesideInline hands ToolRow the
  // complete summary prefix through the anchor (not a bare path fragment -
  // ToolRow verifies it with startsWith, never searches, kata ledger #97).
  // ToolRow falls back to the end placement when the value isn't a literal
  // prefix of the summary.
  const trailingAfterBase = canOpenBeside ? descriptor.openBesideInline?.(item) : undefined;
  // A child-targeting tool (delegate_send today) exposes its target's
  // transcript ref via descriptor.openTranscriptRef; ToolCallItem turns that
  // into the same "open ⤢" control delegate rows use, riding the
  // row's trailing slot beside any file open-beside button. parentRef is the
  // enclosing session so the opened pane keeps its way back (kata 0pzz).
  const targetRef = descriptor.openTranscriptRef?.(item);
  const openTranscriptRef =
    targetRef === undefined
      ? undefined
      : descriptor.openTranscriptIsPeerSession?.(item)
        ? navigablePeerSessionRef(targetRef, sessionRef)
        : sessionRef !== undefined
          ? qualifySessionRef(targetRef, sessionRef)
          : targetRef;
  const openTranscriptButton =
    openTranscriptRef !== undefined ? (
      <OpenTranscriptButton
        transcriptRef={openTranscriptRef}
        parentRef={sessionRef}
        peer={descriptor.openTranscriptIsPeerSession?.(item)}
        delegateId={isDelegate ? rowFromDelegateItem(item, live)?.row.delegateId : undefined}
      />
    ) : null;
  // The summary quotes the delegate target verbatim before the status meta
  // ("Sent a message to delegate <id> · <status>"), so the control rides
  // INLINE between the delegate it opens and the running-state words via the
  // descriptor's openTranscriptInline anchor (the trailingAfter mechanism
  // read_file's openBesideInline uses) - never off after the status meta.
  // Gated on a defined ref like trailingAfterBase's own canOpenBeside gate:
  // ToolRow must never see a truthy trailingAfter for a button that will
  // render nothing.
  const trailingAfter =
    trailingAfterBase ?? (openTranscriptRef !== undefined ? descriptor.openTranscriptInline?.(item) : undefined);
  const trailingControls =
    openBesideButton !== null || openTranscriptButton !== null ? (
      <>
        {openBesideButton}
        {openTranscriptButton}
      </>
    ) : null;
  // outputImages is a generic ItemModel field any tool call can carry (the
  // wire's ToolCallEndData.OutputImages, agent/events/payloads.go), not
  // owned by any one descriptor - rendered here, once, so every tool gets
  // it for free. A descriptor may still set HOW large they render
  // (outputImageSize).
  const hasOutputImages = (item.outputImages?.length ?? 0) > 0;
  // The row is failed when the generic wire signal (non-blank error text, a
  // failed/interrupted status - protocol/itemFailure.ts) or the descriptor's
  // own failure signal says so. A nonzero exit is NOT a failure (Jesse,
  // 2026-10-16): exit alone reads as a small inline mark instead, below.
  const failed = outcome?.state !== "denied" && toolCallFailed(item);
  // The exit code, read through the SHARED resolver (typed field first, the
  // shell tool's own output footer as the old-daemon fallback) so the phone
  // draws the mark on exactly the same calls. Resolved only on a NON-failed row:
  // a failed row discards the mark, and on an old-daemon shell row the resolver
  // scans the whole output for the footer, so there is no reason to pay that on
  // a row whose failure already shows. The guard's second job is the descriptor
  // half of toolCallFailed (a future descriptor's own failed signal) - error
  // text and status are already negated by isExitOnly.
  const exitCode = failed ? undefined : toolExitCode(item);
  const exitOnly = !failed && isExitOnly({ error: item.error, status: item.status, exitCode });
  const showErrorText = hasErrorText(item);

  // summarySuffix (kata h70z) reads the FULL thread model, not just this
  // item - ask_user's "— answered: ..." recap lives in a separate, LATER
  // userMessage item. Subscribed reactively (not a one-off snapshot) so a
  // settled, already-collapsed row's summary updates the moment that later
  // reply lands, even though this memoized component would otherwise bail
  // on unchanged item/live/sessionRef props.
  const summarySuffix = descriptor.summarySuffix?.(item, thread);
  // cwd (subscribed once above) is threaded into summary() as
  // ToolSummaryContext so shell's own descriptor can strip a redundant
  // "cd <cwd> && " prefix from its summary.
  // The descriptor's own summary (read_file's "Read <path> · lines N-M", shell's
  // "Ran <cmd>", …) is the row's summary at every verbosity level. The projected
  // summary is only a fallback for a descriptor that renders nothing — never a
  // replacement for a real one. Overriding a real summary with the projected
  // neutral text is what showed "Action summary unavailable" for every
  // intent-less tool call, including read_file rows that clearly read a file.
  const descriptorSummary = outcome?.summary ?? descriptor.summary(item, { cwd }) + (summarySuffix ?? "");
  const useProjectedSummary = projectedSummary !== undefined && descriptorSummary.trim() === "";
  // kata xw3t: the URL, if any, embedded in this row's own summary text -
  // web_fetch's only descriptor with one today. Read directly off the item
  // (not the thread model): unlike summarySuffix, nothing about which URL a
  // call's own summary names can change after the call settles.
  const summaryLink = descriptor.summaryLink?.(item);

  // Every row with a body starts collapsed (parity-m4-transcript.md's own
  // Highlights: "every tool row, including diffs, starts collapsed" - the
  // only default-expanded states a descriptor can request are its own
  // autoExpand calls (a read_file image read whose picture IS its output; a
  // delegate card); a failure does NOT auto-open).
  // autoExpand only means anything once the call has actually finished (a
  // descriptor's own heuristic can't resolve mid-stream), so it is consulted
  // exactly once, at the live -> settled transition, and stashed as
  // autoDefault - never re-consulted on every render (both to honor that
  // "once" contract and so a settled row's later re-renders never re-fight
  // the reader's toggle).
  //
  // The open/closed state itself lives in the shared disclosureStore keyed by
  // session ref plus item id, so it survives the VirtualList/dockview remount
  // without colliding with identical item ids in another session.
  // autoDefault is only the store's FALLBACK: the moment the reader toggles,
  // the store holds an explicit entry that wins.
  const [autoDefault, setAutoDefault] = useState(false);

  // biome-ignore lint/correctness/useExhaustiveDependencies: deliberately edge-triggered on live only, see the comment inside
  useLayoutEffect(() => {
    if (live) return;
    setAutoDefault(descriptor.autoExpand?.(item) ?? false);
    // Edge-triggered on the live -> settled transition (and on an
    // already-settled initial mount) - deliberately NOT depending on
    // `item`/`descriptor` too, so a settled row's later re-renders
    // never re-run this and re-fight a manual toggle.
  }, [live]);

  const disclosureKey = scopedDisclosureId(disclosureScope, item.id);
  const bodyId = useId();
  // foldByDefault opts the body out of every open-by-default posture: the
  // level's expand-details default (activity/full force-expand every body
  // otherwise), the full preset's open baseline - the strongest form of
  // that default, which an ordinary fallback can never beat, so the read
  // below skips it for these rows - and the descriptor's own autoExpand
  // nudge, which is just another fallback. Otherwise the fallback stays
  // closed at every level, so only the reader's own toggle opens it - and
  // that explicit store entry still wins over everything afterward. A
  // failure earns the row's glyph and data-attention, not an open body: the
  // reader opens it to read the error like any other call.
  const disclosureFallback = descriptor.foldByDefault
    ? false
    : expandDetailsByDefault(config) || disclosureDefault(disclosureScope, item.id, false) || autoDefault;
  const expanded = isDisclosureOpen(
    disclosureKey,
    disclosureFallback,
    descriptor.foldByDefault ? { ignoreBaseline: true } : undefined,
  );
  // An outlined row has identity and collapsed-row metadata only. Opening its
  // disclosure is a demand for the body: pin it against eviction, ask as a
  // high-priority disclosure read, and render the house placeholder until the
  // body arrives. A collapsed row never asks.
  const hydrator = useBodyHydration();
  const hydratedItem = useHydratedItem(item, hydrator);
  const bodyMissing = useBodyMissing(hydratedItem, hydrator);
  const omittedBody = item.bodyOmitted === true;
  const hydrating = expanded && hydratedItem.bodyOmitted === true;
  // An outlined delegate already names its child, so the card can mount and
  // watch immediately; only the receipt text still needs the fetch.
  const outlinedDelegate = item.outlineMeta?.delegate?.delegateId !== undefined;
  const disclosureTranscriptKey = item.transcriptKey;
  useEffect(() => {
    if (hydrator === undefined || !expanded || disclosureTranscriptKey === undefined) return;
    hydrator.pin("disclosure", disclosureTranscriptKey);
    if (omittedBody) hydrator.requestItems([item], "disclosure", true);
    else if (!live && item.overlayKey === undefined && (item.argumentsJSON || item.output || item.raw !== undefined))
      hydrator.offerToCache([hydrator.bodyFor(item) ?? item]);
    return () => hydrator.unpin("disclosure", disclosureTranscriptKey);
  }, [hydrator, expanded, omittedBody, disclosureTranscriptKey, item, live]);

  // The descriptor's statusLine hook renders the row's standalone status
  // line in the slot below the summary; the delegate descriptor is the one
  // with one, and it owns whether the line renders at all (it returns null
  // while its expanded card carries the status).
  const StatusLine = descriptor.statusLine;
  const statusLine = StatusLine ? (
    <StatusLine item={item} live={live} sessionRef={sessionRef} cwd={cwd} expanded={expanded} thread={thread} />
  ) : null;

  // A descriptor whose summary duplicates what its expanded body shows
  // (shell: the raw one-line command vs the body's pretty-printed block)
  // swaps its summary text for a placeholder while the row is open - a
  // fixed string, or a per-item function when the open line recaps THIS call
  // (the task card's change sentence). The summary line itself stays -
  // hiding it lifted the disclosure chevron off the line it rides (onto the
  // intent line, or adrift on an intent-less row) - and the swap keeps the
  // call from appearing twice. The placeholder outranks the projected
  // fallback the same way the descriptor's own summary does: a real line
  // about the call beats a neutral "unavailable" one while the open body
  // below shows the command whole.
  const expandedSummary = expanded && !outcome ? callWhen(descriptor.summaryWhenExpanded, item) : undefined;
  const summary =
    expandedSummary !== undefined ? expandedSummary : useProjectedSummary ? projectedSummary : descriptorSummary;
  // The summary text the row would actually SHOW once its summary line is
  // open. A delegate row deliberately renders none (subagentModule owns its
  // presentation) even though its descriptor's own summary() returns the
  // description the intent line already carries. A row with no summary text
  // has no summary line to open, so hasSummaryText must never let the
  // two-level path open an EMPTY one (the regression: a delegate took the
  // two-level path with an empty summary and moved the body chevron onto a
  // stray empty line).
  const rowSummaryText = displayedSummaryOf(item, summary);
  const hasSummaryText = rowSummaryText.trim() !== "";
  // Summary-only calls still need a disclosure. Keep the sole identifying
  // line for cards such as delegates that have no separate summary.
  const callsOnly = hidesToolIntent(rowSummaryText, config);
  const intent = callsOnly ? undefined : displayedIntentOf(item, projectedSummary);
  const statedIntent = callsOnly ? undefined : statedIntentOf(item);

  // Two-level disclosure: the summary line has its own open/closed state,
  // independent of the body disclosure. At verbosity levels where toolCalls is
  // true (tools/activity/full) the summary defaults open; at chat/intent it
  // defaults closed, showing only the intent. An intent-less row has no
  // separate intent line to toggle, so its summary is forced open regardless
  // of the config default. An explicit user choice (open or close) persists
  // across verbosity level changes — the default only applies when there is
  // no explicit choice.
  const summaryDisclosureKey = scopedDisclosureId(disclosureScope, `summary:${item.id}`);
  // The summary line follows the level's own default (and any explicit reader
  // toggle) exactly like a clean call's: a failure does not carry it open, so a
  // failed row at chat/intent stays intent-only until the reader opens it.
  // Opening a folded run reveals intents first. Explicit detail presets,
  // custom settings and per-call disclosure choices retain precedence.
  const intentFirst = grouped && config.content.kind === "preset" && config.content.level === "tools";
  const summaryFallback = !intentFirst && summaryOpenByDefault(config);
  const summaryDisclosureOpen = isDisclosureOpen(summaryDisclosureKey, summaryFallback);
  const summaryOpen = statedIntent === undefined ? true : summaryDisclosureOpen;
  const bodyless = (!Body || descriptor.hasBody?.(item) === false) && !hasOutputImages && !failed;
  // The open affordances ride the tool-call summary line (ToolRow's grammar).
  // Withhold them when that line is hidden and no body is open - the row then
  // shows its stated intent alone, and the control must not trail the
  // rationale. An expanded body still counts as showing the tool, and a row
  // with no summary text at all (a delegate card) keeps the intent-line slot
  // its grammar gives it.
  const trailingVisible = summaryOpen || expanded || !hasSummaryText;
  // A descriptor may suppress its whole row (task_list `action:"view"` and
  // malformed non-mutations - the legacy "no card, no divider, no tool-call
  // row"). Checked AFTER the hooks above so the hook order stays stable across
  // renders; an errored call is never suppressed (its error still surfaces
  // below).
  if (descriptor.suppress?.(item)) return null;

  // A failed row is never a bare summary line even with no body/images: the
  // reader must be able to open it and read the error, so it is always an
  // expandable disclosure. A descriptor may also report per-item that its
  // body renders nothing (hasBody) — a summary-only rendering offers no
  // disclosure that would open to nothing.
  if (bodyless) {
    return (
      <div
        data-item-id={item.id}
        className={CLASS.call}
        data-testid="tool-call-item"
        data-tool-name={item.toolName ?? ""}
      >
        <ToolRow
          summary={rowSummaryText}
          summaryLink={summaryLink}
          intent={intent}
          icon={descriptor.icon}
          monoSummary={descriptor.monoSummary}
          failed={false}
          exitCode={exitOnly ? exitCode : undefined}
          status={delegateStatus}
          expandable={false}
          expanded={false}
          trailing={trailingControls}
          trailingAfter={trailingAfter}
        />
        {statusLine}
        <FindExcerpt
          item={item}
          scope={disclosureScope}
          intent={intent ?? ""}
          summary={summaryOpen ? rowSummaryText : ""}
          cwd={cwd}
          bodyOpen={false}
        />
      </div>
    );
  }

  return (
    // A <div>, not a native <details>: ToolRow's expandable branch is a real
    // button with aria-expanded, and the body below is a sibling div rendered
    // conditionally on `expanded`. The native <details>/<summary> pair was
    // replaced to stop Chrome's a11y console flagging the interactive elements
    // (linkified summary, "Open beside" / "Open transcript" buttons) that
    // previously rode inline inside the disclosure trigger. Open/closed state
    // is fully controlled from disclosureStore, so a plain div wrapper is all
    // the structure that remains.
    <div
      data-item-id={item.id}
      className={CLASS.call}
      data-testid="tool-call-item"
      data-tool-name={item.toolName ?? ""}
      // A failed row carries data-attention="error" for the same urgent-anchor
      // search the legacy shell tagged failed rows with (parity §11's
      // dataset.attention="error"); a clean row carries neither attribute so it
      // recedes (success is glyph-less).
      data-file-outcome={outcome?.state}
      data-failed={failed ? "true" : undefined}
      data-attention={failed ? "error" : undefined}
    >
      <ToolRow
        // The summary text is the descriptor's own - or its expanded
        // placeholder (expandedSummary above). The empty-string gate below
        // serves the remaining no-summary states: delegate rows
        // (subagentModule owns their presentation) and a two-level row whose
        // summary line the reader collapsed (summaryOpen=false).
        summary={!summaryOpen ? "" : rowSummaryText}
        summaryLink={summaryLink}
        intent={intent}
        icon={descriptor.icon}
        monoSummary={descriptor.monoSummary}
        failed={failed}
        intentLabelPrefix={outcome?.state === "denied" ? "Denied" : undefined}
        exitCode={exitOnly ? exitCode : undefined}
        status={delegateStatus}
        expandable
        expanded={expanded}
        // A delegate row renders no summary text (subagentModule owns its
        // presentation), so ToolRow must know there is nothing for the intent
        // button to disclose and keep the row single-level even at verbosity
        // levels that default the summary line open (#1253).
        hasSummaryText={hasSummaryText}
        // toggleDisclosure writes an explicit store entry against this
        // session-scoped item key, so the user's own choice wins over
        // autoDefault (the fallback) from here on and survives a remount.
        onToggle={() => toggleDisclosure(disclosureKey, disclosureFallback)}
        summaryOpen={summaryOpen}
        onToggleSummary={() => toggleDisclosure(summaryDisclosureKey, summaryFallback)}
        trailing={trailingVisible ? trailingControls : null}
        trailingAfter={trailingVisible ? trailingAfter : undefined}
        bodyId={bodyId}
      />
      {statusLine}
      <FindExcerpt
        item={item}
        scope={disclosureScope}
        intent={intent ?? ""}
        summary={summaryOpen ? rowSummaryText : ""}
        cwd={cwd}
        bodyOpen={expanded}
      />
      {/* The expanded content is one wrapper, so the open transition (A6) and
          the row-to-body spacing live in one rule rather than per-descriptor.
          Rendered only when open: an unmounted body can animate in on the next
          open, and a collapsed row costs nothing to render. */}
      {expanded && (
        <div id={bodyId} className={CLASS.body} data-testid="tool-call-body" data-tool-body={item.toolName ?? ""}>
          {hydrating && !outlinedDelegate ? (
            bodyMissing ? (
              <MissingBody />
            ) : (
              <ToolBodyPlaceholder />
            )
          ) : (
            <>
              {showErrorText && <div className={CLASS.error}>{hydratedItem.error}</div>}
              {Body && (
                <Body
                  item={hydratedItem}
                  live={live}
                  sessionRef={sessionRef}
                  cwd={cwd}
                  artifactsDir={thread?.artifactsDir}
                  scratchDir={thread?.scratchDir}
                  disclosureScope={disclosureScope}
                />
              )}
              <ImageGallery images={hydratedItem.outputImages} size={descriptor.outputImageSize} />
            </>
          )}
        </div>
      )}
    </div>
  );
});

function ProviderToolCallItem(props: ToolProps) {
  const context = props.renderContext;
  if (context === undefined) throw new Error("provider-backed ToolCallItem requires render context");
  return <ToolCallItemBody {...props} renderContext={context} thread={props.thread} />;
}

function LegacyToolCallItem(props: ToolProps) {
  const context = useTranscriptRenderContext();
  const thread = useThreadsStore((state) => state.threads.get(props.sessionRef ?? ""));
  return <ToolCallItemBody {...props} renderContext={context} thread={thread} />;
}

export const ToolCallItem = memo(
  function ToolCallItem(props: ToolProps) {
    if (htmlDisplayID(props.item)) return <DisplayBody {...props} />;
    return props.renderContext === undefined ? <LegacyToolCallItem {...props} /> : <ProviderToolCallItem {...props} />;
  },
  (before, after) =>
    before.grouped === after.grouped &&
    ignoringTurn(before, after) &&
    (before.turn === after.turn ||
      fileCallOutcome(before.item, before.turn, before.thread?.cwd)?.state ===
        fileCallOutcome(after.item, after.turn, after.thread?.cwd)?.state),
);

registerItemRenderer("commandExecution", ToolCallItem);
