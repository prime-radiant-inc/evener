import { createContext, type ReactNode, useCallback, useContext, useLayoutEffect, useMemo, useRef } from "react";
import type { ActivityTab } from "../statusbar/statusScope";
import { type ActivityScrollAnchor, activitySidebarStore } from "./activitySidebarStore";

interface ActivityViewportState {
  isCurrent(): boolean;
  contentChanged(ids: readonly string[], complete: boolean, hasMore: boolean): void;
  scrollToAnchor(anchor: ActivityScrollAnchor): void;
}
const ViewportContext = createContext<ActivityViewportState | null>(null);
const alwaysCurrent = () => true;
const noopScrollToAnchor = () => {};
const SCROLL_KEYS = new Set([
  "ArrowUp",
  "ArrowDown",
  "ArrowLeft",
  "ArrowRight",
  "Home",
  "End",
  "PageUp",
  "PageDown",
  " ",
]);

/** Tabs report the read they already own; this acquires no data or demand. */
export function useActivityScrollProgress(ids: readonly string[], complete: boolean, hasMore = false): void {
  const view = useContext(ViewportContext);
  useLayoutEffect(() => view?.contentChanged(ids, complete, hasMore), [view, ids, complete, hasMore]);
}

/** Exiting animation children can still receive old observer callbacks. */
export function useActivityViewCurrent(): () => boolean {
  return useContext(ViewportContext)?.isCurrent ?? alwaysCurrent;
}

/** Positions this mounted viewport on an explicit anchor row, re-arming its
 * observer so rows revealed inside a newly expanded disclosure still land. */
export function useActivityScrollToAnchor(): (anchor: ActivityScrollAnchor) => void {
  return useContext(ViewportContext)?.scrollToAnchor ?? noopScrollToAnchor;
}

export function ActivityViewport({
  sessionRef,
  inspectedRef = sessionRef,
  tab,
  className,
  panel,
  children,
}: {
  sessionRef: string;
  inspectedRef?: string;
  tab: ActivityTab;
  className: string;
  panel?: { id: string; labelledBy: string };
  children: ReactNode;
}) {
  const element = useRef<HTMLDivElement>(null);
  const saved = activitySidebarStore.getState().views.get(inspectedRef)?.categories[tab];
  const pending = useRef(saved?.anchor);
  // About and Links have no paged row anchors. Their content can grow
  // after the first paint, so keep the requested offset until it fits.
  const unanchored = tab === "about" || tab === "links";
  const pendingOffset = useRef(unanchored ? saved?.scrollTop : undefined);
  const programmaticTop = useRef<number | null>(null);
  const mutations = useRef<MutationObserver | null>(null);
  const progress = useRef<readonly [readonly string[], boolean, boolean] | null>(null);
  const isCurrent = useCallback(() => {
    const state = activitySidebarStore.getState();
    return state.open && state.ref === inspectedRef && state.tab === tab;
  }, [inspectedRef, tab]);

  const capture = useCallback(() => {
    const body = element.current;
    if (!body || body.clientHeight <= 0 || !isCurrent()) return;
    const top = body.getBoundingClientRect().top;
    let anchor: ActivityScrollAnchor | undefined;
    for (const row of body.querySelectorAll<HTMLElement>("[data-activity-anchor]")) {
      const rect = row.getBoundingClientRect();
      if (rect.bottom <= top) continue;
      const id = row.dataset.activityAnchor;
      if (id) anchor = { id, offset: rect.top - top };
      break;
    }
    activitySidebarStore
      .getState()
      .setCategoryView(inspectedRef, tab, unanchored ? { scrollTop: body.scrollTop } : { anchor });
  }, [isCurrent, inspectedRef, tab, unanchored]);

  // Agents keeps one viewport across sibling changes. An already visible
  // sibling does not emit a scroll event, so remember its inherited position
  // before a later close and reopen.
  const previousOwner = useRef(inspectedRef);
  useLayoutEffect(() => {
    const changed = previousOwner.current !== inspectedRef;
    previousOwner.current = inspectedRef;
    if (changed && tab === "agents" && !pending.current) capture();
  }, [capture, inspectedRef, tab]);

  const contentChanged = useCallback(
    (ids: readonly string[], complete: boolean, hasMore: boolean) => {
      progress.current = [ids, complete, hasMore];
      const body = element.current;
      const anchor = pending.current;
      if (!body || !anchor || body.clientHeight <= 0 || !isCurrent()) return;
      let row: HTMLElement | undefined;
      for (const candidate of body.querySelectorAll<HTMLElement>("[data-activity-anchor]")) {
        if (candidate.dataset.activityAnchor !== anchor.id) continue;
        row = candidate;
        break;
      }
      let nextTop: number;
      if (row) {
        nextTop = body.scrollTop + row.getBoundingClientRect().top - body.getBoundingClientRect().top - anchor.offset;
      } else if (ids.includes(anchor.id)) {
        // A retained fold can hydrate after its collection has arrived.
        // Wait for its DOM; never infer removal or open the fold ourselves.
        return;
      } else if (complete) {
        pending.current = undefined;
        mutations.current?.disconnect();
        activitySidebarStore.getState().setCategoryView(inspectedRef, tab, { anchor: undefined });
        return;
      } else if (hasMore) {
        // Put the existing page boundary in view. Its fresh visibility signal
        // admits each page; this helper never loads or retries a collection.
        nextTop = body.scrollHeight - body.clientHeight;
      } else return;
      if (body.scrollTop !== nextTop) {
        body.scrollTop = nextTop;
        programmaticTop.current = body.scrollTop;
      }
      // A short page can contain the row but clamp its requested offset.
      // Keep its intent until trailing extent arrives through existing demand.
      if (row && (Math.abs(body.scrollTop - nextTop) < 1 || complete)) {
        pending.current = undefined;
        mutations.current?.disconnect();
      }
    },
    [isCurrent, inspectedRef, tab],
  );

  const armObserver = useCallback(() => {
    const body = element.current;
    if (!body || !pending.current) return;
    mutations.current?.disconnect();
    const observer = new MutationObserver(() => {
      if (progress.current) contentChanged(...progress.current);
    });
    mutations.current = observer;
    observer.observe(body, { childList: true, subtree: true });
  }, [contentChanged]);

  const scrollToAnchor = useCallback(
    (anchor: ActivityScrollAnchor) => {
      pending.current = anchor;
      activitySidebarStore.getState().setCategoryView(inspectedRef, tab, { anchor });
      armObserver();
      if (progress.current) contentChanged(...progress.current);
    },
    [armObserver, contentChanged, inspectedRef, tab],
  );

  useLayoutEffect(() => {
    const body = element.current;
    if (body && pendingOffset.current !== undefined) {
      const restoreOffset = () => {
        const offset = pendingOffset.current;
        if (offset === undefined || !isCurrent()) return;
        body.scrollTop = offset;
        programmaticTop.current = body.scrollTop;
        if (Math.abs(body.scrollTop - offset) < 1) {
          pendingOffset.current = undefined;
          mutations.current?.disconnect();
        }
      };
      mutations.current = new MutationObserver(restoreOffset);
      mutations.current.observe(body, { childList: true, subtree: true });
      restoreOffset();
    }
    armObserver();
    // On a warm tree the children may report all rows before React has
    // attached this viewport's ref. There may be no later DOM mutation.
    if (progress.current) contentChanged(...progress.current);
    return () => {
      mutations.current?.disconnect();
      mutations.current = null;
    };
  }, [armObserver, contentChanged, isCurrent]);

  const cancel = () => {
    if (!isCurrent()) return;
    pending.current = undefined;
    pendingOffset.current = undefined;
    mutations.current?.disconnect();
    programmaticTop.current = null;
    capture();
  };
  const view = useMemo(
    () => ({ isCurrent, contentChanged, scrollToAnchor }),
    [isCurrent, contentChanged, scrollToAnchor],
  );
  const panelAttrs = panel ? { id: panel.id, role: "tabpanel" as const, "aria-labelledby": panel.labelledBy } : {};
  return (
    <ViewportContext.Provider value={view}>
      <div
        ref={element}
        className={className}
        {...panelAttrs}
        onWheelCapture={cancel}
        onTouchStartCapture={cancel}
        onPointerDownCapture={cancel}
        onKeyDownCapture={(event) => {
          if (SCROLL_KEYS.has(event.key)) cancel();
        }}
        onClickCapture={(event) => {
          // Keyboard and assistive activation have no preceding pointer-down.
          if (event.detail === 0) cancel();
        }}
        onScroll={() => {
          if (!isCurrent()) return;
          if (programmaticTop.current === element.current?.scrollTop) {
            programmaticTop.current = null;
            return;
          }
          cancel();
        }}
      >
        {children}
      </div>
    </ViewportContext.Provider>
  );
}
