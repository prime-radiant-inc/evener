import {
  Children,
  type CSSProperties,
  cloneElement,
  createElement,
  isValidElement,
  type ReactElement,
  type ReactNode,
  useCallback,
  useId,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { ownerWindowOf } from "../internal/documentRealm";
import { type MotionPhase, usePresence } from "../internal/usePresence";
import { positionFromVisibleViewport, rectInVisibleViewport, visibleViewportBounds } from "../internal/visibleViewport";
import { computeTooltipPosition, type TooltipPosition, TRIGGER_GAP } from "../tooltip/computePosition";
import { computeSideAnchorPosition, type SideAnchor } from "./computePosition";
import { useFloatingLabel } from "./useFloatingLabel";

// The scaffold both floating labels sit on: the tooltip and the hover card
// share placement, the portal that carries them out of clipping ancestors, the
// pre-measure placeholder, and the aria association, differing only in the
// element and content they render.
//
// The bubble is portaled to the body of the document its trigger lives in (the
// opener's by default; a Dockview popout's when the card is mounted there) and
// positioned in that window's viewport coordinates (see computePosition.ts for
// the placement math). Two reasons, both measured live rather than assumed:
//
//   1. Collision. Centre-anchored with no shift, an edge-mounted bubble runs
//      off the viewport. The rail's search button sits 28px from the top of a
//      1440x900 window, and its bubble's top edge landed at y = -8 - clipped
//      by the viewport with a one-word label.
//   2. Clipping ancestors. A bubble laid out inside the trigger's own flow is
//      cut by any ancestor with overflow: hidden, and the panes are exactly
//      that. The composer's Send tooltip measured a right edge of 1439.27 in a
//      1440px window - two pixels of viewport margin, and so read as nearly
//      safe - while the pane clipping it ends at x = 1424, so 15.27px of the
//      bubble was already invisible: it rendered as "Send now - Cmd+Ente".
//      Shifting against the viewport alone would not have fixed that; only
//      leaving the clipping subtree does.

export interface FloatingBubble {
  visible: boolean;
  /** Render the bubble: while visible and for as long as it is leaving. */
  mounted: boolean;
  /** The bubble's data-motion: "closing" while it leaves. */
  phase: MotionPhase;
  wrapperRef: ReturnType<typeof useFloatingLabel>["wrapperRef"];
  triggerProps: ReturnType<typeof useFloatingLabel>["triggerProps"];
  /** Attach to the portaled bubble, whichever element type it uses. */
  setBubbleRef: (element: HTMLElement | null) => void;
  /** What the bubble renders with: the measured placement and the side it
   * grows from, or the placeholder. */
  bubbleStyle: CSSProperties;
  /** The body of the document the wrapper lives in: the bubble's portal target. */
  bubbleContainer: HTMLElement;
  /** The bubble's id, for as long as the bubble is on screen. */
  bubbleID: string;
  /** The trigger's aria-describedby value, undefined while nothing is shown. */
  describedBy: string | undefined;
  /** Shows a bubble immediately, without the pointer-hover delay. */
  showImmediately: () => void;
  /** Hides a bubble before its trigger performs another action. */
  dismiss: () => void;
}

/** The lifecycle, placement and association of one floating label. */
export function useFloatingBubble(
  focusTarget?: () => HTMLElement | null,
  sideAnchor?: () => SideAnchor | null,
  pointerCannotHover?: () => boolean,
): FloatingBubble {
  const bubbleRef = useRef<HTMLElement | null>(null);
  const [position, setPosition] = useState<(TooltipPosition & { transformOrigin: string }) | null>(null);
  const bubbleID = useId();

  // offsetWidth/offsetHeight, not getBoundingClientRect(), for the bubble's own
  // size: those report the untransformed layout box, so the placement stays
  // correct if the bubble ever gains a scale-in animation. Popover shipped that
  // exact bug - measured mid-animation at scale(0.96), it clamped a 376px panel
  // as though it were 361px and overran the viewport by 7px. The wrapper keeps
  // its rect: that one is wanted in viewport coordinates, which is what
  // position: fixed consumes.
  // biome-ignore lint/correctness/useExhaustiveDependencies: wrapperRef comes from the hook below and is stable for this component's lifetime
  const measure = useCallback(() => {
    const wrapperEl = wrapperRef.current;
    const bubbleEl = bubbleRef.current;
    if (!wrapperEl || !bubbleEl) return;
    const anchor = sideAnchor?.();
    const size = { width: bubbleEl.offsetWidth, height: bubbleEl.offsetHeight };
    // The wrapper's own window: a Dockview popout has its own viewport, and
    // the opener's window knows nothing about where that bubble can fit.
    const viewportWindow = ownerWindowOf(wrapperEl);
    const viewport = visibleViewportBounds(viewportWindow);
    if (anchor) {
      const placed = positionFromVisibleViewport(
        computeSideAnchorPosition(
          {
            rowRect: rectInVisibleViewport(anchor.rowRect, viewport),
            sideRight: anchor.sideRight - viewport.left,
          },
          size,
          viewport,
        ),
        viewport,
      );
      setPosition({ ...placed, transformOrigin: "left center" });
      return;
    }
    const wrapperRect = wrapperEl.getBoundingClientRect();
    const placed = positionFromVisibleViewport(
      computeTooltipPosition(rectInVisibleViewport(wrapperRect, viewport), size, viewport),
      viewport,
    );
    // The edge facing the trigger: below it the bubble grows down from its
    // top, flipped above it grows up from its bottom.
    setPosition({ ...placed, transformOrigin: placed.top < wrapperRect.top ? "center bottom" : "center top" });
  }, [sideAnchor]);

  const { visible, ownerDocument, wrapperRef, triggerProps, showImmediately, dismiss } = useFloatingLabel({
    measure,
    observe: bubbleRef,
    focusTarget,
    pointerCannotHover,
    // A side anchor follows its owning row as the sidebar is resized in place.
    observeAnchor: sideAnchor ? focusTarget : undefined,
  });
  const { mounted, phase } = usePresence(visible, bubbleRef);

  useLayoutEffect(() => {
    if (!visible) return;
    const target = focusTarget?.();
    if (!target) return;
    const tokens = new Set((target.getAttribute("aria-describedby") ?? "").split(/\s+/).filter(Boolean));
    tokens.add(bubbleID);
    target.setAttribute("aria-describedby", [...tokens].join(" "));
    return () => {
      const remaining = (target.getAttribute("aria-describedby") ?? "")
        .split(/\s+/)
        .filter((token) => token && token !== bubbleID);
      if (remaining.length > 0) target.setAttribute("aria-describedby", remaining.join(" "));
      else target.removeAttribute("aria-describedby");
    };
  }, [bubbleID, focusTarget, visible]);

  // Measure the trigger and the bubble and place the bubble. A layout effect,
  // so the measure and the re-render its setPosition causes both complete
  // before the browser's next paint, in the same commit that mounts the portal:
  // the bubble is never visibly painted at the pre-measure placeholder. A
  // leaving bubble keeps the placement it had; once gone, the next show
  // measures from the placeholder again.
  // biome-ignore lint/correctness/useExhaustiveDependencies: ownerDocument is the deliberate trigger - a document move has to re-measure against the new window
  useLayoutEffect(() => {
    if (!visible) return;
    measure();
  }, [measure, visible, ownerDocument]);

  useLayoutEffect(() => {
    if (!mounted) setPosition(null);
  }, [mounted]);

  const setBubbleRef = useCallback((element: HTMLElement | null) => {
    bubbleRef.current = element;
  }, []);

  return {
    visible,
    mounted,
    phase,
    wrapperRef,
    triggerProps,
    setBubbleRef,
    bubbleContainer: ownerDocument.body,
    // Before the measure lands, the bubble sits at the top-left corner one gap
    // in - off the trigger, but on-screen and laid out at its natural size,
    // which is what gives the layout effect above a real box to read. It is
    // never painted there: that effect's setPosition runs in the same commit.
    bubbleStyle: position ?? { top: TRIGGER_GAP, left: TRIGGER_GAP },
    bubbleID,
    describedBy: visible ? bubbleID : undefined,
    showImmediately,
    dismiss,
  };
}

export interface FloatingBubblePortalProps {
  /** The bubble's element: the tooltip's inline span, the card's block div. */
  as: "div" | "span";
  show: boolean;
  /** The bubble's data-motion; a closing bubble is inert. */
  phase: MotionPhase;
  id: string;
  className: string;
  style: CSSProperties;
  setRef: (element: HTMLElement | null) => void;
  /** The owning document's body. Defaults to the opener's, for callers that
   * have not resolved a realm (the tooltip). */
  container?: HTMLElement;
  longPressEnabled?: boolean;
  children: ReactNode;
}

/** The portaled, role="tooltip" element carrying one floating label. */
export function FloatingBubblePortal({
  as,
  show,
  phase,
  id,
  className,
  style,
  setRef,
  container,
  longPressEnabled,
  children,
}: FloatingBubblePortalProps) {
  if (!show) return null;
  return createPortal(
    createElement(
      as,
      {
        ref: setRef,
        role: "tooltip",
        id,
        className,
        style,
        "data-motion": phase,
        inert: phase === "closing",
        "data-long-press-enabled": longPressEnabled,
      },
      children,
    ),
    container ?? document.body,
  );
}

interface DescribableProps {
  "aria-describedby"?: string;
}

/**
 * Wires the aria association onto the trigger. It has to land on the trigger
 * element itself to be announced correctly, so it is applied by cloneElement
 * and only when children is exactly one element. This works for a native
 * element (<button>, <a>, ...) or any widget that forwards a ref and spreads
 * unrecognized props onto its own DOM node - Button and IconButton both do (see
 * their own index.tsx); a single-child trigger that does neither still gets the
 * visible show/hide behavior via the wrapper span, just not the association,
 * since cloneElement has nowhere for the extra prop to land.
 */
export function describeChild(child: ReactNode, describedBy: string | undefined): ReactNode {
  return Children.count(child) === 1 && isValidElement(child)
    ? cloneElement(child as ReactElement<DescribableProps>, { "aria-describedby": describedBy })
    : child;
}
