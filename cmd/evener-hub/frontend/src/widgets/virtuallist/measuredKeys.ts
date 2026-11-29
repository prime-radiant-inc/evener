/**
 * Drop measurement records for keys the list no longer contains. A rolling
 * window (job output keeps the last 512 KiB, keyed by lifetime byte offset)
 * replaces keys without changing the count, so the set would otherwise grow
 * with the stream's lifetime. Keys that remain in the list keep their records
 * even when the rendered window has moved past them.
 */
export function pruneMeasuredKeys<Key>(measured: Set<Key>, keyAt: (index: number) => Key, count: number): void {
  if (measured.size === 0) return;
  const live = new Set<Key>();
  for (let index = 0; index < count; index += 1) live.add(keyAt(index));
  for (const key of measured) if (!live.has(key)) measured.delete(key);
}
