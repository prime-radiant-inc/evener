import type { ThreadItemPosition, TurnModel } from "@evener/appwire-client";
import type { PaneLifetime } from "../../../shell/paneLifetime";
import type { OutlineSession } from "../../../stores/outlineTranscriptSync";
import { type CapturedTranscriptView, captureTranscriptView } from "./flow/transcriptViewRegistry";

export type TranscriptReadRole = "session" | "transcript" | "cascade";
/** The bounded outline page a reader has walked away from the warm tail. */
export interface TranscriptReaderPage {
  readonly session: OutlineSession;
  readonly storedAuthority: OutlineSession["storedAuthority"];
  readonly oldestCached: OutlineSession["oldest"];
  readonly viewId: string;
  readonly turns: TurnModel[];
  readonly hasNewer: boolean;
  readonly requestedOlder?: "older" | "fill";
  readonly offEnd: boolean;
}
// A range is a bookmark, never a live session, transcript body or pane.
export interface ReaderRange {
  readonly cacheKey: string;
  readonly incarnation: string;
  readonly epoch: OutlineSession["storedAuthority"]["epoch"];
  readonly first: ThreadItemPosition;
  readonly last: ThreadItemPosition;
}
export interface TranscriptReadView {
  getRange(): ReaderRange | undefined;
  setRange(range: ReaderRange): void;
  readonly id: string;
  readonly reviewScope?: string;
  readonly paneId: string;
  readonly requestedRef: string;
  readonly role: TranscriptReadRole;
  readonly alive: boolean;
  readonly readable: boolean;
  readonly positioningRevision: number;
  supersedePositioning(): void;
  syncPositioningMovement(beforeOffset: number): void;
  subscribe(listener: (beforeOffset?: number) => void): () => void;
  getCapture(): CapturedTranscriptView | undefined;
  setCapture(value: CapturedTranscriptView): void;
  getReaderPage(): TranscriptReaderPage | undefined;
  setReaderPage(value: TranscriptReaderPage | undefined): void;
  setReadable(value: boolean): void;
  dispose(): void;
}

const recentPositions = new Map<string, { capture: CapturedTranscriptView; range?: ReaderRange }>();
export function resetRecentPositionsForTests(): void {
  recentPositions.clear();
}

export function retainedTranscriptReadView(
  lifetime: PaneLifetime,
  ref: string,
  role: TranscriptReadRole,
): TranscriptReadView {
  const key = JSON.stringify([ref, role]);
  const existing = lifetime.readViews.get(key);
  if (existing?.alive) return existing;
  let alive = lifetime.alive;
  let readable = false;
  const reviewScope =
    role === "session"
      ? JSON.stringify(["session-review", ref])
      : role === "cascade" && lifetime.sourceType === "session"
        ? JSON.stringify(["agent-review", lifetime.sourceRef, ref])
        : undefined;
  const saved = reviewScope ? recentPositions.get(reviewScope) : undefined;
  let capture = saved?.capture;
  let range = saved?.range;
  if (reviewScope) recentPositions.delete(reviewScope);
  let readerPage: TranscriptReaderPage | undefined;
  let positioningRevision = 0;
  const listeners = new Set<(beforeOffset?: number) => void>();
  const publish = (beforeOffset?: number) => {
    for (const listener of listeners) listener(beforeOffset);
  };
  const view: TranscriptReadView = {
    reviewScope,
    id: JSON.stringify(["read", lifetime.paneId, lifetime.serial, ref, role]),
    paneId: lifetime.paneId,
    requestedRef: ref,
    role,
    get alive() {
      return alive;
    },
    get readable() {
      return alive && readable;
    },
    get positioningRevision() {
      return positioningRevision;
    },
    supersedePositioning() {
      if (!alive) return;
      positioningRevision += 1;
      capture = undefined;
      publish();
    },
    syncPositioningMovement(beforeOffset) {
      if (!alive || !Number.isFinite(beforeOffset)) return;
      publish(beforeOffset);
    },
    subscribe(listener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    getRange: () => range,
    setRange(value) {
      if (alive) range = value;
    },
    getCapture: () => capture,
    setCapture: (value) => {
      if (alive && (value.positioningRevision === undefined || value.positioningRevision === positioningRevision))
        capture = value;
    },
    getReaderPage: () => (alive ? readerPage : undefined),
    setReaderPage: (value) => {
      if (alive) readerPage = value;
    },
    setReadable(value) {
      if (!alive || readable === value) return;
      if (!value) capture = captureTranscriptView(view.id) ?? capture;
      readable = value;
      publish();
    },
    dispose() {
      if (!alive) return;
      if (reviewScope) {
        const last = captureTranscriptView(view.id) ?? capture;
        recentPositions.delete(reviewScope);
        if (last && !last.followingBottom) {
          recentPositions.set(reviewScope, { capture: { ...last, positioningRevision: 0 }, range });
          if (recentPositions.size > 64) recentPositions.delete(recentPositions.keys().next().value ?? "");
        }
      }
      alive = false;
      readable = false;
      positioningRevision += 1;
      capture = undefined;
      readerPage = undefined;
      publish();
      listeners.clear();
      if (lifetime.readViews.get(key) === view) lifetime.readViews.delete(key);
    },
  };
  if (alive) lifetime.readViews.set(key, view);
  return view;
}
