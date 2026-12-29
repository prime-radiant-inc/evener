// Settings -> Transcript's three system-status toggles, as a pure predicate
// over the item model: hook exits (all / normal-only) and the prompt-loaded
// disclosure. TurnBlock applies it to a turn's items BEFORE they reach the
// renderers, so a hidden item is absent from grouping too (SystemNoticeItem
// derives its consecutive-run count from turn.items - filtering at render
// time instead would leave a group announcing "5 system events" while
// showing 3).
//
// Classification is by the wire's typed ThreadItem.eventKind discriminator
// (appwire.ThreadItemEventKind*, carried onto ItemModel by reducer.ts's
// wireItemToModel), never by sniffing English out of the message text. The
// legacy renderer matched /\bhook\b.*\bexit\s+(-?\d+)\b/i and a "system
// prompt" title because it had no structured item type to dispatch on; this
// codebase does, so a change to the announcement wording cannot silently
// break these toggles.
import { type ItemModel, PROMPT_EVENT_KINDS, SYSTEM_PRELUDE_TURN_ID } from "@evener/appwire-client";

// The session's system prompt (apptranscript.go's PreludeTurn) arrives as a
// systemMessage item with this exact, static id - the narrow fallback signal
// for a system prompt projected by a daemon predating the typed system_prompt
// eventKind. The id has been stable across every version, so a
// heterogeneous-version relay still classifies it correctly.
// SystemNoticeItem.tsx reads it from here so both files agree by
// construction; it lives in this side-effect-free helper rather than in that
// component so importing it never triggers a renderer registration.
export const SYSTEM_PROMPT_ITEM_ID = "item_system_prompt";

// Startup normally contains only routine notices. A failed hook needs the
// real transcript even before a prompt arrives. Rendering, scroll mounting
// and seen-divider placement must all make the same decision.
export function isDormantTranscript(turns: readonly { id: string; items?: readonly ItemModel[] }[]): boolean {
  const first = turns[0];
  return !first || (turns.length === 1 && first.id === SYSTEM_PRELUDE_TURN_ID && !first.items?.some(isHookFailure));
}

// A hook's own process exit status arrives as ThreadItem.exitCode on the
// hook_completed item (populated by internal/appprojector from
// events.HookEndData.ExitCode). Absent - not zero - when the projecting
// daemon predates that field.
const HOOK_EXIT_EVENT_KIND = "hook_completed";

// "Round timings" reports one measurement on two surfaces: TurnSeparator's
// friendly per-turn annotation, and this raw projector line ("Round 2
// total=1.5s llm=1.2s context=25ms ..."). Both answer to the one setting, or
// turning it off would leave the rawer of the two on screen.
const ROUND_TIMINGS_EVENT_KIND = "round_timings";

export interface TranscriptVisibilityPrefs {
  roundTimings: boolean;
  hookExitsAll: boolean;
  hookExitsNormal: boolean;
  promptLoaded: boolean;
}

function isHookExitItem(item: ItemModel): boolean {
  return item.eventKind === HOOK_EXIT_EVENT_KIND;
}

// Exit detail controls ordinary hook notices. A failed hook always needs
// its own row, even when every successful exit is shown alongside it.
export function isHookFailure(item: ItemModel): boolean {
  return isHookExitItem(item) && typeof item.exitCode === "number" && item.exitCode !== 0;
}

function isPromptItem(item: ItemModel): boolean {
  if (item.eventKind !== undefined && item.eventKind !== "") return PROMPT_EVENT_KINDS.has(item.eventKind);
  return item.id === SYSTEM_PROMPT_ITEM_ID;
}

/**
 * Whether `item` survives the current transcript visibility preferences.
 * Anything no toggle governs is always visible - these settings hide
 * specific, named system events, never anything else.
 *
 * Nonzero exits are always visible. Normal adds successful exits, while
 * All also shows exits whose status is unknown.
 */
export function isItemVisible(item: ItemModel, prefs: TranscriptVisibilityPrefs): boolean {
  if (isHookExitItem(item)) {
    return isHookFailure(item) || prefs.hookExitsAll || (prefs.hookExitsNormal && item.exitCode === 0);
  }
  if (isPromptItem(item)) return prefs.promptLoaded;
  if (item.eventKind === ROUND_TIMINGS_EVENT_KIND) return prefs.roundTimings;
  return true;
}

/**
 * `items` filtered by isItemVisible, returning the input array itself when
 * every item survives - the common case, and the one where a fresh array
 * would defeat the memoized item renderers' identity checks.
 */
export function visibleItems(items: ItemModel[], prefs: TranscriptVisibilityPrefs): ItemModel[] {
  const kept = items.filter((item) => isItemVisible(item, prefs));
  return kept.length === items.length ? items : kept;
}
