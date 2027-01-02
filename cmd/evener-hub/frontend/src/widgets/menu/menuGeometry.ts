import { visibleViewportBounds } from "../internal/visibleViewport";

// The popup's own min-width in menu.module.css. Below this the stylesheet's
// floor would override the visible-viewport cap, so the floor yields instead
// and the labels wrap.
export const NARROW_POPUP_WIDTH = 180;

// `offsetWidth` reports whole pixels while the cap it is compared against can
// be fractional (a pinch zoom at 2.4x leaves 180.25). A popup within this
// distance of its cap is at the cap.
export const CAP_ROUNDING = 1;
// How far a browser's corrected offset may land from the whole-pixel endpoint
// `scrollHeight - clientHeight` describes and still be that correction. Layout
// endpoints can be fractional while those two properties report integers.
export const CLAMP_ROUNDING = 1;
// The same pixel, for the focused row's own metrics: `offsetTop` reports whole
// pixels while `scrollTop` does not, so the browser's fractional anchoring
// adjustment and the visible interval it leaves arrive a fraction apart. A
// difference within this distance is the reading, not the view.
export const CLIP_ROUNDING = 1;

/** The trigger's last anchored geometry, captured during placement so scroll
 * handling can tell a browser correction or restored pan from a user scroll. */
export interface AnchoredTrigger {
  left: number;
  top: number;
  documentTop: number;
  viewportTop: number;
  viewportHeight: number;
}

// The nearest ancestor that scrolls the trigger itself, if any: a rail list, a
// pane's scroller. That box is where content can be inserted above the trigger
// and slide it down without changing any box's size.
export function isScrollContainer(element: Element, ownerWindow: Window): boolean {
  const overflowY = ownerWindow.getComputedStyle(element).overflowY;
  return overflowY === "auto" || overflowY === "scroll";
}

export function scrollContainerOf(element: HTMLElement, ownerWindow: Window): HTMLElement | null {
  for (let ancestor = element.parentElement; ancestor !== null; ancestor = ancestor.parentElement) {
    if (isScrollContainer(ancestor, ownerWindow)) return ancestor;
  }
  return null;
}

/** The part of the page a reader can see, narrowed by every scroll container
 * above `element` that clips it. */
export interface VisibleRegion {
  left: number;
  top: number;
  right: number;
  bottom: number;
}

const intersectsRegion = (rect: DOMRect, region: VisibleRegion): boolean =>
  rect.left < region.right && rect.right > region.left && rect.top < region.bottom && rect.bottom > region.top;

/** Whether `element` is inside the part of the page a reader can actually see:
 * the VIEWPORT, and the visible scrollport of every scroll container above it
 * that clips it.
 *
 * The window alone answers a different question. A rail scrolled so that the
 * trigger sits above its own scrollport still has the trigger inside the
 * window - the rail's header covers it - so a menu that trusts the window
 * bounds follows a trigger no reader can see, with keyboard focus still in it.
 * The clipped case and the pan case need the same answer, and this is the
 * narrower one.
 *
 * The viewport is the VISUAL one where there is one, because that is the region
 * placement answers to: a pinch-zoomed or keyboard-shrunk page can leave the
 * trigger inside the layout viewport and outside the part the reader is looking
 * at, and a menu that stayed open there is attached to nothing. The two agree
 * when no visual viewport exists. */
export function triggerVisibleOnScreen(element: HTMLElement, ownerWindow: Window): boolean {
  const rect = element.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return false;
  return intersectsRegion(rect, visibleRegionAround(element, ownerWindow, rect));
}

function visibleRegionAround(element: HTMLElement, ownerWindow: Window, rect: DOMRect): VisibleRegion {
  if (rect.width <= 0 || rect.height <= 0) return { left: 0, top: 0, right: 0, bottom: 0 };
  const bounds = visibleViewportBounds(ownerWindow);
  let left = bounds.left;
  let top = bounds.top;
  let right = bounds.left + bounds.width;
  let bottom = bounds.top + bounds.height;
  for (let node: HTMLElement | null = element.parentElement; node !== null; node = node.parentElement) {
    if (!isScrollContainer(node, ownerWindow)) continue;
    const port = node.getBoundingClientRect();
    // A container that resolves no box - an unstubbed fixture, a display:none
    // ancestor - clips nothing this can measure, and inventing a zero port
    // there would hide every trigger.
    if (port.width <= 0 || port.height <= 0) continue;
    // The CLIENT area, not the border box: a classic horizontal scrollbar is
    // laid out inside the border box and is not content the reader can see
    // into. Counting it lets a trigger whose only overlap with its rail is the
    // scrollbar strip read as visible, and a menu stays open for a trigger
    // nothing is showing.
    const borderLeft = node.clientLeft;
    const borderTop = node.clientTop;
    const clientRight = port.left + borderLeft + node.clientWidth;
    const clientBottom = port.top + borderTop + node.clientHeight;
    left = Math.max(left, port.left + borderLeft);
    top = Math.max(top, port.top + borderTop);
    right = Math.min(right, node.clientWidth > 0 ? clientRight : port.right);
    bottom = Math.min(bottom, node.clientHeight > 0 ? clientBottom : port.bottom);
  }
  return { left, top, right, bottom };
}

/** Whether the trigger resolves a box AND that box lies entirely outside what
 * the reader can see.
 *
 * The difference from `triggerVisibleOnScreen` is the unmeasurable case, and it
 * matters wherever the question arrives without a scroll behind it. An
 * unstubbed fixture, or a trigger inside a `display: none` ancestor, resolves
 * no box at all - that says nothing about where it is, and dismissing on it
 * would close the menu wherever geometry cannot be read. Only a trigger that
 * HAS a box and sits outside every visible region is evidence that it is
 * hidden. */
export function triggerMeasurablyHidden(element: HTMLElement, ownerWindow: Window): boolean {
  const rect = element.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return false;
  return !intersectsRegion(rect, visibleRegionAround(element, ownerWindow, rect));
}

/** The region placement answers to, as one comparable value. A pinch zoom
 * changes it WITHOUT changing `innerHeight`, so the window's own height alone
 * cannot tell an observation "the reader moved the viewport" from "layout
 * changed while the viewport stood still". */
export function visibleViewportSignature(ownerWindow: Window): string {
  const { left, top, width, height } = visibleViewportBounds(ownerWindow);
  // Absent rather than null where the platform has no visual viewport: jsdom,
  // and any engine predating it. There the two viewports are one region.
  if (!ownerWindow.visualViewport) return `${width}x${height}`;
  return `${left},${top},${width}x${height}`;
}

// The outermost ancestor inside the body: everything in normal flow that could
// push the trigger down, and nothing in the body beside it (a portaled sibling
// subtree is not laid out against this trigger).
export function topLevelWrapperOf(element: HTMLElement, ownerDocument: Document): HTMLElement {
  let wrapper = element;
  while (wrapper.parentElement !== null && wrapper.parentElement !== ownerDocument.body) {
    wrapper = wrapper.parentElement;
  }
  return wrapper;
}
