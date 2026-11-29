/** A cached layout stays tied to the reading column it was measured in. This
 * bucket is coarse enough that ordinary pane jitter reuses an entry, yet a
 * real resize lands in a new one. */
export const WIDTH_BUCKET_PX = 32;

export function widthBucketFor(width: number): number {
  return Math.max(0, Math.round(width / WIDTH_BUCKET_PX) * WIDTH_BUCKET_PX);
}

/** The inline size available to `element`'s layout: the reading column that
 * contains it, or its own box outside one. A fit-content bubble sizes to its
 * content, so its width cannot say how wide the column around it is. */
export function readingColumnWidth(element: Element): number {
  const column = element.closest("[data-reading-scroll-host]");
  return (column ?? element).getBoundingClientRect().width;
}
