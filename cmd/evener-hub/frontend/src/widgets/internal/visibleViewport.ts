/** The part of a window a reader can see: the VISUAL viewport where there is
 * one, the layout viewport where there is not (jsdom, and engines predating
 * it). Placement answers to this region, so a pinch-zoomed or keyboard-shrunk
 * page does not place a floating layer against area nobody can see. */
export interface VisibleViewportBounds {
  left: number;
  top: number;
  width: number;
  height: number;
}

export function homeSafeInsets(ownerWindow: Window = window): { left: number; right: number } {
  const root = ownerWindow.document?.documentElement;
  if (!root) return { left: 0, right: 0 };
  const style = ownerWindow.getComputedStyle(root);
  return {
    left: Math.max(0, Number.parseFloat(style.getPropertyValue("--home-safe-left")) || 0),
    right: Math.max(0, Number.parseFloat(style.getPropertyValue("--home-safe-right")) || 0),
  };
}

export function visibleViewportBounds(ownerWindow: Window): VisibleViewportBounds {
  const viewport = ownerWindow.visualViewport;
  const base: VisibleViewportBounds = viewport
    ? { left: viewport.offsetLeft, top: viewport.offsetTop, width: viewport.width, height: viewport.height }
    : { left: 0, top: 0, width: ownerWindow.innerWidth, height: ownerWindow.innerHeight };
  const { left: safeLeft, right: safeRight } = homeSafeInsets(ownerWindow);
  if (safeLeft === 0 && safeRight === 0) return base;
  const left = Math.max(base.left, safeLeft);
  const right = Math.min(base.left + base.width, ownerWindow.innerWidth - safeRight);
  return { left, top: base.top, width: Math.max(0, right - left), height: base.height };
}

/** A layout-viewport rect moved into `bounds`' coordinates, the frame the
 * flip-then-clamp math works in when the visible viewport is a panned
 * sub-rect of the layout viewport. */
export function rectInVisibleViewport(rect: DOMRect, bounds: VisibleViewportBounds): DOMRect {
  const left = rect.left - bounds.left;
  const top = rect.top - bounds.top;
  const right = rect.right - bounds.left;
  const bottom = rect.bottom - bounds.top;
  return {
    x: left,
    y: top,
    width: rect.width ?? right - left,
    height: rect.height ?? bottom - top,
    left,
    right,
    top,
    bottom,
  } as DOMRect;
}

/** The inverse translation: a placement computed in `bounds`' coordinates,
 * back in the layout-viewport coordinates position:fixed uses. */
export function positionFromVisibleViewport(
  position: { left: number; top: number },
  bounds: VisibleViewportBounds,
): { left: number; top: number } {
  return { left: position.left + bounds.left, top: position.top + bounds.top };
}
