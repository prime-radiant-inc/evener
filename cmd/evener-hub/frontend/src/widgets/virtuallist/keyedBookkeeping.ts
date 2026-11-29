/** Per-row bookkeeping: the estimate a row was last checked against, and
 * whether its present element has ever been measured. */
export interface KeyedBookkeeping<Key> {
  estimates: Map<Key, number>;
  measured: Set<Key>;
}

/**
 * Drop bookkeeping for keys the list no longer contains. A rolling window
 * (job output keeps the last 512 KiB, keyed by lifetime byte offset) replaces
 * keys without changing the count, so both collections would otherwise grow
 * with the stream's lifetime. Keys that remain in the list keep their
 * entries even when the rendered window has moved past them.
 */
export function pruneKeyedBookkeeping<Key>(
  bookkeeping: KeyedBookkeeping<Key>,
  keyAt: (index: number) => Key,
  count: number,
): void {
  if (bookkeeping.estimates.size === 0 && bookkeeping.measured.size === 0) return;
  const live = new Set<Key>();
  for (let index = 0; index < count; index += 1) live.add(keyAt(index));
  for (const key of bookkeeping.estimates.keys()) if (!live.has(key)) bookkeeping.estimates.delete(key);
  for (const key of bookkeeping.measured) if (!live.has(key)) bookkeeping.measured.delete(key);
}
