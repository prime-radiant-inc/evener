/** A cached layout stays tied to the reading column it was measured in. This
 * bucket is coarse enough that ordinary pane jitter reuses an entry, yet a
 * real resize lands in a new one. */
export const WIDTH_BUCKET_PX = 32;

export function widthBucketFor(width: number): number {
  return Math.max(0, Math.round(width / WIDTH_BUCKET_PX) * WIDTH_BUCKET_PX);
}

/** The box that caps the layout of `element`: the reading host around it, or
 * the element itself outside one. A transcript row inside the host is bounded
 * by the reading measure, not by the full-width scroller that contains it. */
export function readingColumnElement(element: Element): Element {
  return element.closest("[data-reading-scroll-host]") ?? element;
}

/** The reading column that contains `element`, or its own box outside one. A
 * fit-content bubble sizes to its content, so its width cannot say how wide
 * the column around it is. The scroller is full width; the measure on the body
 * is what caps the column inside it. */
export function readingColumnWidth(element: Element): number {
  const host = element.closest("[data-reading-scroll-host]");
  if (host === null) return element.getBoundingClientRect().width;
  return Math.min(host.getBoundingClientRect().width, readingMeasurePx(host));
}

/** The reading measure in px, resolved from the same custom property the rows
 * are capped by. A document without the property (jsdom in tests) still names
 * the measure on the body, so the two preferences fall back to their widths. */
function readingMeasurePx(element: Element): number {
  const doc = element.ownerDocument;
  const view = doc.defaultView;
  const rootFontPx = view ? Number.parseFloat(view.getComputedStyle(doc.documentElement).fontSize) || 16 : 16;
  const raw = view ? view.getComputedStyle(element).getPropertyValue("--session-measure").trim() : "";
  const value = Number.parseFloat(raw);
  if (Number.isFinite(value)) {
    if (raw.endsWith("rem")) return value * rootFontPx;
    if (raw.endsWith("px")) return value;
  }
  return doc.body?.dataset.transcriptMeasure === "wide" ? 64 * rootFontPx : 44 * rootFontPx;
}
