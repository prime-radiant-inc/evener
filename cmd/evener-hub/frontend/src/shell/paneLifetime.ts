import { type ComposerSourceState, createComposerSourceState } from "../panes/session/composer/sourceState";
import type { TranscriptReadView } from "../panes/session/transcript/transcriptReadView";
import type { JobLogReader } from "../panes/transcript/jobLogReader";
import { cascadeSourceOf } from "../panes/zoom/intent";
import { refParam } from "./routing";
import { type OpenPaneRecord, onPaneRetype, workspaceStore } from "./workspace";

export interface PaneLifetime {
  readonly paneId: string;
  readonly serial: number;
  readonly sourceRef: string;
  readonly sourceType: "session" | "transcript";
  readonly compositionOwnerId: string;
  readonly composerSeatId: string;
  readonly alive: boolean;
  readonly composer: ComposerSourceState | null;
  readonly composers: Map<string, ComposerSourceState>;
  readonly readViews: Map<string, TranscriptReadView>;
  readonly jobOutputReads: Map<string, JobLogReader>;
  readonly resolvedSessions: Map<string, string>;
  /** A store-driven resume of the source conversation moves retained source
   * ownership (the Return target, the source read view's role, and the
   * source composer's ref) to the resumed identity. */
  adoptResumedSource(resumedRef: string): void;
  dispose(cause?: PaneDisposalCause): void;
}

/**
 * Why a pane's lifetime ended. A "primaryReplacement" is a navigation that
 * swaps the primary pane for another route (Settings, Spawn): the reader did
 * not close anything, so the place they were reading can be handed to the next
 * view for the same session. A close passes no cause and keeps opening at the
 * live end.
 */
export type PaneDisposalCause = "primaryReplacement";
let nextSerial = 0;
const lifetimes = new WeakMap<OpenPaneRecord, PaneLifetime>();

export function conversationPaneLifetime(pane: OpenPaneRecord): PaneLifetime {
  const existing = lifetimes.get(pane);
  if (existing) return existing;
  const source = cascadeSourceOf(pane);
  const initialSourceRef = refParam(source?.params ?? pane.params);
  if (initialSourceRef === null) throw new Error("Conversation pane requires a session ref");
  let sourceRef = initialSourceRef;
  const sourceType = source?.type ?? (pane.type === "session" ? "session" : "transcript");
  let alive = true;
  const lifetime: PaneLifetime = {
    paneId: pane.id,
    serial: ++nextSerial,
    // The composition owner is the durable composer seat: a recovery row
    // written by this pane carries it, so the pane that authored preserved
    // work can find its own row again after a reload. Resolved exactly as
    // the seat on the next line, on the same lifetime literal.
    compositionOwnerId: pane.composerSeatId ?? pane.id,
    composerSeatId: pane.composerSeatId ?? pane.id,
    get sourceRef() {
      return sourceRef;
    },
    sourceType,
    composers: new Map(),
    readViews: new Map(),
    jobOutputReads: new Map(),
    resolvedSessions: new Map(),
    get alive() {
      return alive;
    },
    get composer() {
      if (!alive || sourceType !== "session") return null;
      let state = lifetime.composers.get(sourceRef);
      if (state === undefined) {
        state = createComposerSourceState(sourceRef, lifetime.compositionOwnerId);
        lifetime.composers.set(sourceRef, state);
      }
      return state;
    },
    adoptResumedSource(resumedRef: string): void {
      if (sourceRef === resumedRef) return;
      // The retained state binds draft persistence, recovery and
      // submission to the ref it was created with: rekeying the entry
      // would keep writing under the superseded identity. Retire the old
      // state; a fresh one for the resumed identity loads the draft the
      // resume carried, and any state already created for the resumed ref
      // keeps its newer work.
      const retired = lifetime.composers.get(sourceRef);
      retired?.dispose();
      lifetime.composers.delete(sourceRef);
      sourceRef = resumedRef;
    },
    dispose(cause?: PaneDisposalCause) {
      if (!alive) return;
      alive = false;
      for (const reader of lifetime.jobOutputReads.values()) reader.dispose();
      lifetime.jobOutputReads.clear();
      for (const view of lifetime.readViews.values()) view.dispose(cause);
      lifetime.readViews.clear();
      lifetime.resolvedSessions.clear();
      for (const state of lifetime.composers.values()) state.dispose();
      lifetime.composers.clear();
    },
  };
  lifetimes.set(pane, lifetime);
  return lifetime;
}

/** The lifetime this pane already owns, without creating one: callers that only
 * read identity (a pending navigation's fence) must not mint lifetimes. */
export function existingConversationPaneLifetime(pane: OpenPaneRecord): PaneLifetime | null {
  return lifetimes.get(pane) ?? null;
}

export function disposeConversationPaneLifetime(pane: OpenPaneRecord, cause?: PaneDisposalCause): void {
  lifetimes.get(pane)?.dispose(cause);
}

onPaneRetype((previous, replacement) => {
  const lifetime = lifetimes.get(previous);
  if (!lifetime) return;
  lifetimes.delete(previous);
  lifetimes.set(replacement, lifetime);
});

// Observe the committed record list without making workspace import recovery
// stores. A reused ID is a different lifetime, focus is the same lifetime.
workspaceStore.subscribe((state, previous) => {
  if (state.panes === previous.panes) return;
  const incomingMain = state.mainPane();
  for (const pane of previous.panes) {
    if (state.panes.includes(pane)) continue;
    // Navigating to another primary route (Settings, Spawn) replaces the
    // reader's pane; anything else that drops one - closing it, promoting a
    // sibling - is not a navigation and must keep opening at the live end.
    const replacedPrimary =
      pane.slot === "main" &&
      incomingMain !== null &&
      incomingMain.type !== pane.type &&
      (incomingMain.type === "settings" || incomingMain.type === "spawn");
    disposeConversationPaneLifetime(pane, replacedPrimary ? "primaryReplacement" : undefined);
  }
});
