// The one IndexedDB database the transcript cache owns. Every version is
// rebuilt from the source, so upgrades and schema resets discard derived rows
// instead of migrating them.
export const SESSION_CACHE_DATABASE_NAME = "evener-session-cache";

/**
 * The cache schema version. `indexedDBTranscriptCache.ts` exports it as
 * `TRANSCRIPT_CACHE_DATABASE_VERSION`; the version lives here because the
 * dev browser guard names the database and its version together, and a
 * second literal would let the two drift.
 */
export const SESSION_CACHE_DATABASE_VERSION = 6;
