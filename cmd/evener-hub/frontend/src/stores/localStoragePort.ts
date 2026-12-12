// The best-effort localStorage ceremony that ad-hoc persistence sites each
// re-rolled before this module existed: reads survive unavailable storage
// and malformed JSON by yielding the caller's empty answer; writes never
// let a full quota or a browser that blocks storage become fatal to the UI
// that owns the value. stores/prefs.ts keeps its own raw helpers because its
// adapter deliberately refuses to be a general localStorage wrapper; this
// module is that general wrapper's one home. Callers own their keys - no
// prefix, no migration: each adopting site keeps its own key names and
// per-value validation.

export function readStorageRaw(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null; // storage unavailable: behave as if the key were never set
  }
}

export function writeStorageRaw(key: string, value: string): void {
  try {
    localStorage.setItem(key, value);
  } catch {
    // Best-effort: a full quota or a browser that blocks storage entirely
    // must never be fatal; the caller's in-memory state still takes effect
    // for the rest of the session.
  }
}

export function removeStorageRaw(key: string): void {
  try {
    localStorage.removeItem(key);
  } catch {
    // Best-effort, same rationale as writeStorageRaw.
  }
}

/** Parses one stored string. An absent key (null) and malformed text both
 * yield undefined, so a caller that only checks the result's shape treats
 * "unreadable" the same as "never written". */
export function parseStorageJSON(raw: string | null): unknown {
  if (raw === null) return undefined;
  try {
    return JSON.parse(raw) as unknown;
  } catch {
    return undefined;
  }
}

/** Reads and parses one key's value; undefined when the key is absent, the
 * storage is unavailable, or the stored text is not JSON. */
export function readStorageJSON(key: string): unknown {
  return parseStorageJSON(readStorageRaw(key));
}

/** Encodes and stores the value, returning the encoded string so a caller
 * that caches the raw stored form (to skip re-parsing until it changes) can
 * memoize it, or null when the value cannot be encoded or the storage
 * refuses the write. */
export function writeStorageJSON(key: string, value: unknown): string | null {
  try {
    const encoded = JSON.stringify(value);
    if (typeof encoded !== "string") return null; // nothing JSON can store
    localStorage.setItem(key, encoded);
    return encoded;
  } catch {
    return null;
  }
}

/** Keeps the most recent `limit` entries of an insertion-ordered entry list
 * (the tail), the recency cap every persisted Map applies before writing. */
export function keepRecentEntries<T>(entries: readonly [string, T][], limit: number): [string, T][] {
  if (limit <= 0) return [];
  // At or under the limit every caller only reads the result, so hand back
  // the caller's own array rather than copying it.
  if (entries.length <= limit) return entries as [string, T][];
  return entries.slice(-limit);
}
