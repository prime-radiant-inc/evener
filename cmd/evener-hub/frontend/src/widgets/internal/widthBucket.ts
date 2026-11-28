/** A cached layout stays tied to the reading column it was measured in. This
 * bucket is coarse enough that ordinary pane jitter reuses an entry, yet a
 * real resize lands in a new one. */
export const WIDTH_BUCKET_PX = 32;

export function widthBucketFor(width: number): number {
  return Math.max(0, Math.round(width / WIDTH_BUCKET_PX) * WIDTH_BUCKET_PX);
}
