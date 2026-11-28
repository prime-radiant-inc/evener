/** A bounded map whose insertion order is recency: a read or a write moves an
 * entry to the newest end, and a write evicts the oldest entries past the
 * limit. Several widget caches (row heights, image boxes, rendered diagram
 * sizes) keep a mount's measurements across virtualization through exactly
 * this rule. */
export interface RecencyMap<K, V> {
  get(key: K): V | undefined;
  set(key: K, value: V): void;
  readonly size: number;
  clear(): void;
}

export function createRecencyMap<K, V>(maxEntries: number): RecencyMap<K, V> {
  const entries = new Map<K, V>();
  return {
    get(key) {
      const value = entries.get(key);
      if (value === undefined) return undefined;
      entries.delete(key);
      entries.set(key, value);
      return value;
    },
    set(key, value) {
      entries.delete(key);
      entries.set(key, value);
      while (entries.size > maxEntries) {
        const oldest = entries.keys().next();
        if (oldest.done) break;
        entries.delete(oldest.value);
      }
    },
    get size() {
      return entries.size;
    },
    clear() {
      entries.clear();
    },
  };
}
