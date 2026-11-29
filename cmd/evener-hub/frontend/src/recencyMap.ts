/** A bounded map whose insertion order is recency: a read or a write moves an
 * entry to the newest end, and the oldest entries are evicted past the entry
 * limit or the key-character budget. Widget measurement caches and the
 * transcript's text-scan memo both keep their working set this way across a
 * remount. */
export interface RecencyMap<V> {
  get(key: string): V | undefined;
  set(key: string, value: V): void;
  readonly size: number;
  clear(): void;
}

export interface RecencyMapOptions {
  maxEntries: number;
  /** Bounds the total size of the resident keys. Absent means the entry limit
   * is the only bound. */
  maxKeyCharacters?: number;
}

export function createRecencyMap<V>({ maxEntries, maxKeyCharacters }: RecencyMapOptions): RecencyMap<V> {
  const entries = new Map<string, V>();
  let characters = 0;

  return {
    get(key) {
      const value = entries.get(key);
      if (value === undefined) return undefined;
      entries.delete(key);
      entries.set(key, value);
      return value;
    },
    set(key, value) {
      if (entries.delete(key)) characters -= key.length;
      entries.set(key, value);
      characters += key.length;
      // Keep the entry just written even when it alone exceeds the budget:
      // dropping it would make a cache of one long key a no-op.
      while (
        entries.size > 1 &&
        (entries.size > maxEntries || (maxKeyCharacters !== undefined && characters > maxKeyCharacters))
      ) {
        const oldest = entries.keys().next().value;
        if (oldest === undefined) break;
        entries.delete(oldest);
        characters -= oldest.length;
      }
    },
    get size() {
      return entries.size;
    },
    clear() {
      entries.clear();
      characters = 0;
    },
  };
}
