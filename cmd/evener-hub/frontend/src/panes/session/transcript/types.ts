// The item-renderer registry: one component per ThreadItem.type (the wire
// vocabulary - "userMessage"/"agentMessage"/"reasoning"/"commandExecution"/
// "systemMessage", confirmed against internal/appprojector/
// appwire_projection.go). Wave 4 T1 ships the registry + the raw fallback;
// T2 registers the real message renderers (agentMessage/userMessage/
// steering/system/reasoning), T1 itself registers ONLY "commandExecution"
// (ToolCallItem, which dispatches into toolRenderers.ts).

import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import type { ComponentType } from "react";
import type { TranscriptRenderContextValue } from "../../../transcriptDisplay/renderContext";
import { RawItemView } from "./RawItemView";
import { toolRendererFor } from "./toolRenderers";

export interface ItemRenderProps {
  item: ItemModel;
  turn: TurnModel;
  live: boolean;
  // The owning session's ref, threaded from Session.tsx via TurnBlock so an
  // item renderer can scope a disclosure or action to the owning session.
  sessionRef?: string;
  // True on the first agentMessage item of an exchange, threaded from the
  // transcript exchange-openers set so renderers can show an eyebrow.
  opensExchange?: boolean;
  // True on the last text-bearing agentMessage item of an exchange,
  // threaded from the transcript exchange-closers set so the terminal
  // message can carry its own treatment. Settled only: a live tail never
  // closes, so the wash cannot flicker mid-stream.
  closesExchange?: boolean;
  // The session's short model/provider label, threaded from Session.tsx.
  agentLabel?: string;
  // Context is threaded for memoized/custom renderers that prefer props; the
  // built-in renderers consume the same value through TranscriptRenderContext.
  renderContext?: TranscriptRenderContextValue;
  // A projector-owned compact summary for a critical entry. When present,
  // renderers must not reconstruct a routine summary from raw tool fields.
  projectedSummary?: string;
  // The entry's stable row key (the projector's round display key when it has
  // one, otherwise the entry id) - the same value TurnBlock keys the row by.
  // A thinking row keys its DISCLOSURE by this, so a reader's open/closed
  // choice survives the stream -> recorded id change at round record.
  displayKey?: string;
  // True when the projector chose a content-free entry for this item (a
  // reasoning item while the reasoning content flag is off). The renderer
  // renders the compact grammar: the loader placeholder as the closed
  // summary, the thought's text only inside the unfoldable disclosure - and
  // at the chat preset, the plain placeholder with no disclosure at all. Set
  // for every entry kind by TurnBlock, so a memoized renderer can compare it
  // by value.
  contentFree?: boolean;
  // For a content-free entry, the projector's own live bit, stamped on the
  // "thinking" entry: the turn in progress, the item active, and tail
  // position on the SOURCE turn (a successor hidden by the level still
  // supersedes the thought). Absent on direct leaf renders, where the
  // renderer asks the same shared rule itself.
  contentFreeLive?: boolean;
  // True when a critical reasoning row renders through the neutral failure
  // summary. The summary stays the collapsed label (ruling 2026-11-01: the
  // label does not change); the thought's text sits behind the unfold.
  redacted?: boolean;
  /** Snapshot inputs relevant to this item; stable when an unrelated delta lands. */
  threadFingerprint?: string;
  thread?: ThreadModel;
}

const registry = new Map<string, ComponentType<ItemRenderProps>>();

export function registerItemRenderer(type: string, c: ComponentType<ItemRenderProps>): void {
  registry.set(type, c);
}

// itemRendererFor mirrors paneRegistry.ts's paneFor naming, but - unlike
// paneFor, which throws on a miss - always resolves to something
// renderable: an unregistered type is an everyday, expected case here (most
// item types have no dedicated renderer until T2/T3 land), not a bug.
export function itemRendererFor(type: string): ComponentType<ItemRenderProps> {
  return registry.get(type) ?? RawItemView;
}

// A React.memo comparator for an item renderer that reads nothing off
// ItemRenderProps.turn. Streaming deltas rebuild the enclosing TurnModel on
// every delta (reducer.ts's `item/agentMessage/delta` case spreads a new
// turn object), while an unchanged item keeps its exact object reference
// (reducer.ts's immutable-update discipline only replaces the item that
// actually changed) - so a renderer wrapped with `memo(Component,
// ignoringTurn)` skips re-rendering whenever `item` (by reference) and
// `live` (by value) are unchanged, even though `turn` is a fresh object
// every time. This is what stops an already-settled sibling item from
// re-rendering once per delta targeting a DIFFERENT, live item in the same
// turn (T5b's render-count probe: 500 deltas, 500 wasted re-renders).
//
// ONLY correct for a renderer that truly ignores `turn` - see each
// registerItemRenderer call site using this for why it qualifies (grepped:
// every registered renderer destructures `{ item, live }` and never reads
// `turn`, EXCEPT SystemNoticeItem, which reads turn.items for
// systemGrouping.ts's consecutive-run detection and deliberately does NOT
// use this comparator - see that file's own comment). A renderer that
// starts depending on a per-delta turn field would go stale silently if
// wrapped with this; don't add it to a new renderer without first checking
// what it reads off `turn`.
export function ignoringTurn(prev: ItemRenderProps, next: ItemRenderProps): boolean {
  return (
    prev.item === next.item &&
    prev.live === next.live &&
    prev.sessionRef === next.sessionRef &&
    prev.opensExchange === next.opensExchange &&
    prev.closesExchange === next.closesExchange &&
    prev.agentLabel === next.agentLabel &&
    prev.projectedSummary === next.projectedSummary &&
    prev.displayKey === next.displayKey &&
    prev.contentFree === next.contentFree &&
    prev.contentFreeLive === next.contentFreeLive &&
    prev.redacted === next.redacted &&
    prev.renderContext === next.renderContext &&
    prev.threadFingerprint === next.threadFingerprint
  );
}

// Command rows share an immutable thread snapshot, but can have different tool summaries.
const commandFingerprints = new WeakMap<ThreadModel, { summarySuffix?: string; value: string }>();

export function threadFingerprintForItem(
  item: ItemModel,
  thread: ThreadModel | undefined,
  summarySuffix?: string,
): string {
  if (item.type !== "commandExecution") return "";
  if (thread === undefined) return "";
  const cached = commandFingerprints.get(thread);
  if (cached && cached.summarySuffix === summarySuffix) return cached.value;
  // The delegate tuple must cover every field the memoized delegate row reads
  // (ToolCallItem's lifecycle line, SubagentCard, JobDetailSection):
  // exhaustion evidence, reason, usage, and run timing can all change while
  // status/terminal/outcome stay put. projectionRevision is the reducer's
  // catch-all (reducer.ts's mergeStableDelegate replaces a stable snapshot
  // only when it or latestActivityAt advances), so a snapshot field the row
  // starts consuming later cannot silently go stale. NeedsAttention and the
  // resumability fields no longer render (see delegateLifecycleLabel), so
  // they carry no entry.
  // cwd and both served roots are what the row's file actions bind against;
  // a read that starts or withdraws a root refreshes them in place.
  const value = JSON.stringify({
    cwd: thread.cwd,
    artifactsDir: thread.artifactsDir,
    scratchDir: thread.scratchDir,
    delegates: thread.delegates?.map((delegate) => [
      delegate.delegateId,
      delegate.projectionRevision,
      delegate.status,
      delegate.terminal,
      delegate.outcome,
      delegate.latestActivityAt,
      delegate.exhaustionBudget,
      delegate.exhaustionLimit,
      delegate.reason,
      delegate.usage,
      delegate.runStartedAt,
      delegate.runEndedAt,
    ]),
    summarySuffix,
  });
  commandFingerprints.set(thread, { summarySuffix, value });
  return value;
}

/** Snapshot fingerprint for a projected entry, skipping the descriptor lookup
 * for every non-tool entry. */
export function threadFingerprintForEntry(
  entry: { readonly item: ItemModel },
  thread: ThreadModel | undefined,
): string {
  if (entry.item.type !== "commandExecution") return "";
  return threadFingerprintForItem(
    entry.item,
    thread,
    toolRendererFor(entry.item.toolName ?? "").summarySuffix?.(entry.item, thread),
  );
}
