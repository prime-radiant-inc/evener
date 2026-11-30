// useTranscriptScrollKeys: the session transcript's keyboard scroll seam
// (webui-keybindings-p3 Task 1). Every mounted Session pane registers its own
// handlers for the transcript.* actions against the shared keybindings
// registry, using the registry's multi-instance support (registry.ts's
// ActionRunner contract): a handler returns false - DECLINES - when its pane
// is not workspaceStore.focusedPaneId, so only the focused pane's transcript
// scrolls. This is the SelectionQuote clobber class from Phase 2a, pinned by
// this hook's own two-pane test.
//
// The scroll mechanisms are the ones the transcript's own flow stack already
// exposes - no new scroll math:
//   - line/page steps write the scroll element's scrollTop directly, the
//     same adjustment useTranscriptScroll's own anchor-restore paths use
//     (el.scrollTop += delta). The native scroll listener that hook attaches
//     keeps wasAtBottom/the new-content pill in step afterward. Every such
//     write goes through scrollPortBy, which reports whether it MOVED anything
//     so only a real scroll announces itself as a reader gesture.
//   - scrollTop uses the virtualizer's scrollToIndex(0, { align: "start" }).
//   - scrollBottom is the hook's own jumpToBottom (error-anchor aware, pill
//     clearing) - the exact action NewContentPill's click target runs.
//
// Mobile: nothing registers at all (rail.toggle's no-registration pattern);
// with no handler the bindings are inert there.

import { ACTIONS } from "@evener/appwire-client";
import { type RefObject, useEffect, useRef } from "react";
import { keybindingsRegistry } from "../../../../keybindings/appRegistry";
import { installKeybindings } from "../../../../shell/installKeybindings";
import { useIsMobile } from "../../../../shell/useIsMobile";
import { workspaceStore } from "../../../../shell/workspace";
import type { VirtualListHandle } from "../../../../widgets";

/** One line-scroll step in pixels (≈ one transcript row's text line). */
export const TRANSCRIPT_LINE_SCROLL_PX = 40;

/** One page-scroll step as a fraction of the scroll viewport's height. */
export const TRANSCRIPT_PAGE_SCROLL_RATIO = 0.9;

export interface UseTranscriptScrollKeysOptions {
  /** The workspace pane this Session instance is mounted as, or null when
   * this seat never owns keyboard scroll (the cascade's non-leaf columns:
   * same-action handlers run in registration order until one accepts, so a
   * second registration under the host pane's id would hand every scroll key
   * to whichever column mounted first). */
  paneId: string | null;
  listRef: RefObject<VirtualListHandle | null>;
  /** useTranscriptScroll's jumpToBottom (error-anchor aware, pill clearing). */
  jumpToBottom: () => void;
  /** useTranscriptScroll's markGesture. These chords scroll by writing the
   * element's scrollTop directly, and they are dispatched from `window`, so the
   * scroll port's own gesture listeners never see them - without this the
   * transcript's bottom-hold correction can read a keyboard scroll-up as a
   * measurement correction and pin the reader back. Called only when the write
   * actually moved the port, and in the same task as it, which is what the
   * classifier needs: the browser delivers the scroll event later, in the
   * frame's own scroll steps, never synchronously from the assignment. */
  markGesture: (readerIntent?: boolean, beforeOffset?: number) => void;
  /** useTranscriptScroll's markReaderScrolledUp. These chords are dispatched
   * from `window` and write scrollTop directly, so the transcript's own
   * listener never sees the movement that says the reader went up into
   * history. Called only for a chord that moves UP. */
  markReaderScrolledUp?: () => void;
  /** useTranscriptScroll's guarded older-page request (requestOlderAtTop).
   * An upward chord on a port already at its top cannot move it, so no scroll
   * event will carry the reader's demand for history; the chord forwards it
   * the same way wheel, touch, and native keys already do. */
  requestOlder?: () => void;
  onPositioningCommand?: () => void;
}

// Scrolls the port by `delta` and reports whether the offset actually changed.
// scrollTop assignments CLAMP, so a step aimed past an edge - Alt+ArrowDown at
// the bottom, Alt+ArrowUp at the top - writes nothing at all. Announcing a
// reader gesture for one of those is a false veto, and a false veto is not a
// lost frame: useTranscriptScroll's correction falls through to recording the
// reader as away from the bottom, so every later correction fails its at-bottom
// clause until the reader genuinely returns there.
//
// The browser's own clamp is the authority here rather than a recomputed
// scrollHeight - clientHeight target: it needs no second copy of the clamping
// rule, and it stays right for fractional and zoom-scaled offsets.
function scrollPortBy(el: HTMLElement, delta: number): boolean {
  const before = el.scrollTop;
  el.scrollTop = before + delta;
  return el.scrollTop !== before;
}

export function useTranscriptScrollKeys({
  paneId,
  listRef,
  jumpToBottom,
  markGesture,
  markReaderScrolledUp,
  requestOlder,
  onPositioningCommand,
}: UseTranscriptScrollKeysOptions): void {
  const isMobile = useIsMobile();
  // jumpToBottom's identity tracks useTranscriptScroll's renders; the ref
  // keeps the registered handler stable across them (SelectionQuote's
  // actionsRef idiom).
  const jumpToBottomRef = useRef(jumpToBottom);
  jumpToBottomRef.current = jumpToBottom;
  const markGestureRef = useRef(markGesture);
  markGestureRef.current = markGesture;
  const markReaderScrolledUpRef = useRef(markReaderScrolledUp);
  markReaderScrolledUpRef.current = markReaderScrolledUp;
  const requestOlderRef = useRef(requestOlder);
  requestOlderRef.current = requestOlder;
  const positioningCommandRef = useRef(onPositioningCommand);
  positioningCommandRef.current = onPositioningCommand;

  useEffect(() => {
    if (isMobile || paneId === null) return undefined;
    installKeybindings();
    const registry = keybindingsRegistry.getState();
    const focused = () => workspaceStore.getState().focusedPaneId === paneId;
    const scrollElement = () => listRef.current?.getScrollElement() ?? null;
    const unregister = [
      registry.registerAction(ACTIONS.transcriptLineUp, () => {
        if (!focused()) return false;
        const el = scrollElement();
        if (!el) return false;
        const beforeOffset = el.scrollTop;
        if (scrollPortBy(el, -TRANSCRIPT_LINE_SCROLL_PX)) {
          markGestureRef.current(true, beforeOffset);
          markReaderScrolledUpRef.current?.();
        } else if (beforeOffset <= 0) requestOlderRef.current?.();
        return true;
      }),
      registry.registerAction(ACTIONS.transcriptLineDown, () => {
        if (!focused()) return false;
        const el = scrollElement();
        if (!el) return false;
        const beforeOffset = el.scrollTop;
        if (scrollPortBy(el, TRANSCRIPT_LINE_SCROLL_PX)) markGestureRef.current(true, beforeOffset);
        return true;
      }),
      registry.registerAction(ACTIONS.transcriptPageUp, () => {
        if (!focused()) return false;
        const el = scrollElement();
        if (!el) return false;
        const beforeOffset = el.scrollTop;
        if (scrollPortBy(el, -el.clientHeight * TRANSCRIPT_PAGE_SCROLL_RATIO)) {
          markGestureRef.current(true, beforeOffset);
          markReaderScrolledUpRef.current?.();
        } else if (beforeOffset <= 0) requestOlderRef.current?.();
        return true;
      }),
      registry.registerAction(ACTIONS.transcriptPageDown, () => {
        if (!focused()) return false;
        const el = scrollElement();
        if (!el) return false;
        const beforeOffset = el.scrollTop;
        if (scrollPortBy(el, el.clientHeight * TRANSCRIPT_PAGE_SCROLL_RATIO))
          markGestureRef.current(true, beforeOffset);
        return true;
      }),
      registry.registerAction(ACTIONS.transcriptScrollTop, () => {
        if (!focused()) return false;
        const list = listRef.current;
        if (!list) return false;
        const el = scrollElement();
        const beforeOffset = el?.scrollTop ?? 0;
        positioningCommandRef.current?.();
        markReaderScrolledUpRef.current?.();
        list.scrollToIndex(0, { align: "start" });
        // Already at the top: the placement moves nothing, so the chord asks
        // for the older page itself.
        if (el !== null && beforeOffset <= 0) requestOlderRef.current?.();
        return true;
      }),
      registry.registerAction(ACTIONS.transcriptScrollBottom, () => {
        if (!focused()) return false;
        jumpToBottomRef.current();
        return true;
      }),
    ];
    return () => {
      for (const dispose of unregister) dispose();
    };
  }, [isMobile, paneId, listRef]);
}
