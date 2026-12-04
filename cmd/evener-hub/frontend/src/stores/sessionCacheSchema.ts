// The one IndexedDB database the transcript cache owns. The v5 outline cache
// is its only schema: the v4 entry-cache stores are dropped on upgrade, never
// migrated, because every row is rebuilt from the source.
export const SESSION_CACHE_DATABASE_NAME = "evener-session-cache";

/**
 * The cache schema version. `indexedDBTranscriptCache.ts` exports it as
 * `TRANSCRIPT_CACHE_DATABASE_VERSION`; the version lives here because the
 * dev browser guard names the database and its version together, and a
 * second literal would let the two drift.
 */
export const SESSION_CACHE_DATABASE_VERSION = 5;
