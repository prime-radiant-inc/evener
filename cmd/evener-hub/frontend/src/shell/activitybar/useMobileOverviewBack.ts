import { type RefObject, useEffect, useRef } from "react";
import { createSecureUUID } from "../../stores/secureUUID";
import { OVERVIEW_HISTORY_KEY } from "../routing";
import { jobLogOwnerRef, workspaceStore } from "../workspace";
import { activitySidebarStore } from "./activitySidebarStore";

// The phone presents Overview over the existing reader. One same-URL entry
// lets a native edge swipe dismiss it without visiting the previous session.
// An agent drill replaces this entry in navigate(), so Back from the new
// conversation returns directly to the invoking one.
export function useMobileOverviewBack(
  active: boolean,
  surface: RefObject<HTMLElement | null>,
  close: () => void,
  owner: string | null,
) {
  const generation = useRef(0);
  // A breadcrumb takes over the previous overlay entry. Arm a new Back
  // step above its new conversation even when the sheet stayed mounted.
  // biome-ignore lint/correctness/useExhaustiveDependencies: owner is the navigation identity
  useEffect(() => {
    const panel = surface.current;
    if (!active || !panel) return;
    const opened = ++generation.current;
    const url = window.location.href;
    // A job log borrowed the previous sheet's entry. Give a sheet opened
    // above that log its own entry so Back can dismiss one layer at a time.
    const previous = window.history.state?.[OVERVIEW_HISTORY_KEY];
    const overLog = typeof previous === "string" && previous.startsWith("job:");
    const marker = !previous || overLog ? createSecureUUID() : previous;
    if (marker !== previous) {
      window.history.pushState({ ...window.history.state, [OVERVIEW_HISTORY_KEY]: marker }, "", url);
    }
    const onBack = (event: PopStateEvent) => {
      if (window.history.state?.[OVERVIEW_HISTORY_KEY] === marker) return;
      if (window.location.href === url) event.stopImmediatePropagation();
      close();
    };
    window.addEventListener("popstate", onBack, true);

    // Also support a deliberate rightward swipe within the sheet. Leave
    // text selection, multi-touch and horizontally scrolling content alone.
    let start: { x: number; y: number } | undefined;
    const begin = (event: TouchEvent) => {
      start = undefined;
      if (event.touches.length !== 1 || !(event.target instanceof Element)) return;
      if (event.target.closest("textarea,input,[contenteditable=true]")) return;
      for (let el: Element | null = event.target; el && el !== panel; el = el.parentElement) {
        if (el.scrollWidth > el.clientWidth && /auto|scroll/.test(getComputedStyle(el).overflowX)) return;
      }
      const touch = event.touches[0];
      if (touch) start = { x: touch.clientX, y: touch.clientY };
    };
    const end = (event: TouchEvent) => {
      const from = start;
      start = undefined;
      const touch = event.changedTouches[0];
      if (!from || !touch || event.touches.length || window.getSelection()?.type === "Range") return;
      const dx = touch.clientX - from.x;
      if (dx > 72 && dx > Math.abs(touch.clientY - from.y) * 2) close();
    };
    panel.addEventListener("touchstart", begin, { passive: true });
    panel.addEventListener("touchend", end, { passive: true });
    return () => {
      window.removeEventListener("popstate", onBack, true);
      panel.removeEventListener("touchstart", begin);
      panel.removeEventListener("touchend", end);
      // Let the host publish any newly selected agent's route first. The
      // deferred check also avoids popping during a StrictMode remount.
      if (activitySidebarStore.getState().open) return;
      queueMicrotask(() => {
        if (
          generation.current === opened &&
          !activitySidebarStore.getState().open &&
          window.location.href === url &&
          window.history.state?.[OVERVIEW_HISTORY_KEY] === marker
        ) {
          // Logs opened from the transcript have no job marker. Consume
          // just the same-URL dismissal, as the native Back handler does.
          const { panes, focusedPaneId } = workspaceStore.getState();
          if (!overLog && jobLogOwnerRef(panes.find((p) => p.id === focusedPaneId))) {
            window.addEventListener(
              "popstate",
              (event) => {
                if (window.location.href === url && workspaceStore.getState().focusedPaneId === focusedPaneId)
                  event.stopImmediatePropagation();
              },
              { capture: true, once: true },
            );
          }
          window.history.back();
        }
      });
    };
  }, [active, surface, close, owner]);
}
