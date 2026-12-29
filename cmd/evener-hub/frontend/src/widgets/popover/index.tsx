import { type ReactElement, type ReactNode, useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { LayerFocusScope } from "../focusscope";
import { requireClass } from "../internal/requireClass";
import { useDismissOnOutsidePress } from "../internal/useDismissOnOutsidePress";
import { useEscapeToClose } from "../internal/useEscapeToClose";
import { usePortalDocument } from "../internal/usePortalDocument";
import { usePresence, useShownWhileClosing } from "../internal/usePresence";
import { positionFromVisibleViewport, rectInVisibleViewport, visibleViewportBounds } from "../internal/visibleViewport";
import { computePopoverPosition, type PopoverPosition, TRIGGER_GAP, transformOriginFor } from "./computePosition";
import styles from "./popover.module.css";

const CLASS = {
  trigger: requireClass(styles.trigger, "popover.module.css", "trigger"),
  triggerStretch: requireClass(styles.triggerStretch, "popover.module.css", "triggerStretch"),
  panel: requireClass(styles.panel, "popover.module.css", "panel"),
};

export interface PopoverProps {
  open: boolean;
  /** Fired on outside click, Escape, and — unless closeOnScroll is false —
   * scroll or resize. The trigger's own toggle is the consumer's job; Popover
   * never fires onClose for a click on the trigger itself (it's inside the
   * trigger wrapper, see below). */
  onClose: () => void;
  /** Rendered in-flow inside a measuring wrapper; its rect anchors the panel. */
  trigger: ReactElement;
  /** The floating panel content, portaled to document.body when open. */
  children: ReactNode;
  /** When false, opening the panel does NOT move focus into it (combobox
   * pattern: the anchoring input keeps focus for continued typing). Tab
   * still cycles within the panel once focus moves there. Default true. */
  autoFocus?: boolean;
  /** When false, neither a window scroll (capture-phase) nor a viewport
   * resize closes the panel. For a panel whose own content scrolls and whose
   * interaction must survive a page scroll behind it — the model picker.
   * Trade-off: without the close, a page scroll can visually detach the
   * panel from its trigger, since placement is computed once per open.
   * Default true (Menu-shaped behavior). */
  closeOnScroll?: boolean;
  /** When true, the in-flow trigger wrapper fills its container's width
   * instead of hugging the trigger. For a popover whose trigger IS a form
   * control (the model picker) and so must line up with the Input/Select
   * fields beside it. Default false (hug — Menu, Tooltip, chrome triggers). */
  stretchTrigger?: boolean;
  preferAbove?: boolean;
  "data-testid"?: string;
}

/**
 * The shared floating-popover primitive (§3.4): a trigger rendered in-flow
 * plus a panel that, when open, portals to document.body at a position:fixed
 * coordinate computed off the trigger's own getBoundingClientRect() - so
 * opening it NEVER pushes page content down (no reflow), and a clipping
 * ancestor (a scrollable rail row, a pane hard against the viewport edge)
 * can't cut it off. The placement math (flip-then-clamp) lives in
 * computePosition.ts, shared verbatim with widgets/menu.
 *
 * Behavior mirrors Menu: reopening always re-measures rather than trusting a
 * stale position; a scroll anywhere (capture-phase, so a scrollable
 * ancestor's own scroll counts too) or a viewport resize closes it rather
 * than continuously repositioning; an outside click or Escape closes it.
 * Built on FocusScope with trap so Tab/Shift+Tab cycle within the panel while
 * open, matching Menu.
 */
export function Popover({
  open,
  onClose,
  trigger,
  children,
  autoFocus = true,
  closeOnScroll = true,
  stretchTrigger = false,
  preferAbove = false,
  ...rest
}: PopoverProps) {
  const triggerRef = useRef<HTMLSpanElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  const [position, setPosition] = useState<PopoverPosition | null>(null);
  const [origin, setOrigin] = useState<string | undefined>(undefined);
  const { mounted, phase } = usePresence(open, panelRef);
  // While the panel leaves it shows what it held when it closed.
  const shown = useShownWhileClosing(open, children);
  // The document the trigger lives in. A Dockview popout is a separate window:
  // portaling into the opener's body would put the panel in the wrong one, and
  // listeners on the opener's window never see the popout's scroll, resize, or
  // outside click. The shared portal seam supplies it once the trigger exists
  // and follows a move while open.
  const panelDocument = usePortalDocument(triggerRef, mounted);
  const panelWindow = panelDocument?.defaultView ?? null;

  // Measure the trigger and the panel's own natural size and set the actual
  // flipped/clamped position - see computePopoverPosition. This is a layout
  // effect, so the measure and the re-render its setPosition causes both
  // complete before the browser's next paint, in the same commit as the
  // portal's mount: the panel is never visibly painted at the pre-measure
  // placeholder (and never visibility:hidden, which would make it unreachable
  // to FocusScope's tabbable() scan - see Menu's own note). A leaving panel
  // keeps the placement it closed at; once it has gone the position clears so
  // the next open re-measures from scratch.
  useLayoutEffect(() => {
    if (!mounted) setPosition(null);
  }, [mounted]);

  useLayoutEffect(() => {
    if (!open) return;
    const triggerEl = triggerRef.current;
    const panelEl = panelRef.current;
    if (!triggerEl || !panelEl) return;

    function measure() {
      if (!triggerEl || !panelEl) return;
      // offsetWidth/offsetHeight, NOT getBoundingClientRect(), for the panel's
      // own size: a rect is the box AFTER transforms, and this measurement
      // happens in the same commit that mounts the panel - the frame where
      // popoverFadeScale is still at its `from` keyframe, scale(0.96). A 376px
      // panel therefore rects as 361px, computePopoverPosition clamps to the
      // 361px width, and the panel then grows to 376px in place and overruns
      // EDGE_MARGIN. Measured live at a 390px viewport: left 21.03 / right
      // 397.03, seven pixels past the viewport's right edge; with the
      // animation disabled the same panel landed at left 8 / right 384.
      // The offset* pair reports the untransformed layout box, so it reads the
      // settled size on the first frame with no wait and no reposition flash.
      // (The trigger keeps its rect: that one is wanted in viewport
      // coordinates, and the trigger is never mid-animation here.)
      const viewport = visibleViewportBounds(panelWindow ?? window);
      const triggerRect = triggerEl.getBoundingClientRect();
      const placed = computePopoverPosition(
        rectInVisibleViewport(triggerRect, viewport),
        {
          width: panelEl.offsetWidth,
          height: panelEl.offsetHeight,
        },
        viewport,
        preferAbove,
      );
      const position = positionFromVisibleViewport(placed, viewport);
      setPosition(position);
      setOrigin(transformOriginFor(triggerRect, position));
    }
    measure();

    // A panel whose content arrives asynchronously (the model picker's
    // catalog fetch: a narrow loading skeleton, then a full-width list) is a
    // DIFFERENT size than the one just measured, and a flipped placement
    // computed off the small size leaves the grown panel hanging off the
    // viewport edge - measured live: a 98px-wide skeleton right-aligned to
    // its trigger, then grown to 368px, pushed 6px past a 390px viewport.
    // Re-measure whenever the panel's own box changes so the placement always
    // describes the panel actually on screen. Feature-detected: jsdom (the
    // test environment) implements no ResizeObserver, and the open-time
    // measure above is the whole behavior without it.
    // The observer belongs to the panel's own window: a popout's element cannot
    // be observed through the opener's constructor.
    const Observer = panelWindow?.ResizeObserver;
    if (typeof Observer === "undefined") return;
    const observer = new Observer(measure);
    observer.observe(panelEl);
    // A queue menu can open while the editor below it loses focus and
    // shrinks. Follow its footer and the soft keyboard through that layout.
    const footer = preferAbove && triggerEl.closest("[data-composer-footer]");
    if (footer) observer.observe(footer);
    const viewport = preferAbove ? panelWindow?.visualViewport : undefined;
    viewport?.addEventListener("resize", measure);
    return () => {
      observer.disconnect();
      viewport?.removeEventListener("resize", measure);
    };
  }, [open, panelWindow, preferAbove]);

  // Outside press closes. A press on the trigger is inside triggerRef, so this
  // never fights the consumer's own trigger toggle; a press inside the panel
  // is inside panelRef, which the trigger wrapper alone can't see now that the
  // panel renders through a portal elsewhere in the DOM.
  useDismissOnOutsidePress({
    ownerDocument: panelDocument,
    enabled: open,
    isInside: (target) =>
      triggerRef.current?.contains(target as Node) === true || panelRef.current?.contains(target as Node) === true,
    onDismiss: onClose,
  });

  // A scroll anywhere (capture-phase) or a viewport resize closes the popover -
  // simpler than continuously repositioning, matching Menu. Consumers whose
  // panel content scrolls opt out with closeOnScroll={false}.
  useEffect(() => {
    if (!open || !closeOnScroll) return;
    if (!panelWindow) return;
    panelWindow.addEventListener("scroll", onClose, true);
    panelWindow.addEventListener("resize", onClose);
    return () => {
      panelWindow.removeEventListener("scroll", onClose, true);
      panelWindow.removeEventListener("resize", onClose);
    };
  }, [open, onClose, closeOnScroll, panelWindow]);

  const handlePanelKeyDown = useEscapeToClose(onClose);

  return (
    <span ref={triggerRef} className={`${CLASS.trigger} ${stretchTrigger ? CLASS.triggerStretch : ""}`}>
      {trigger}
      {mounted &&
        panelDocument !== null &&
        createPortal(
          <LayerFocusScope trap autoFocus={autoFocus} released={phase === "closing"}>
            {/* biome-ignore lint/a11y/noStaticElementInteractions: keydown only closes on Escape; the panel is a portaled overlay container, not itself interactive */}
            <div
              ref={panelRef}
              className={CLASS.panel}
              data-testid={rest["data-testid"]}
              data-motion={phase}
              inert={phase === "closing"}
              style={
                position
                  ? { top: position.top, left: position.left, transformOrigin: origin }
                  : { top: TRIGGER_GAP, left: 0 }
              }
              onKeyDown={handlePanelKeyDown}
            >
              {shown}
            </div>
          </LayerFocusScope>,
          panelDocument.body,
        )}
    </span>
  );
}
