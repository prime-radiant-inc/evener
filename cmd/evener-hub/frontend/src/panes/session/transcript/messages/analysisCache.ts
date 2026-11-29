import { type EntityIdMatch, findEntityIds } from "@evener/appwire-client";
import { type FileReferenceSpan, findFileReferences, type ServedRoots } from "@evener/appwire-client/docContent";
import { createRecencyMap, type RecencyMap } from "../../../../recencyMap";

// The two enhancement passes scan TEXT, not DOM: what a block of prose names is
// a pure function of that text and the roots it binds against. A streamed delta
// replaces the whole rendered subtree - React writes the sanitized HTML again,
// so every node is new and every reference must be wrapped again - but the scan
// that FINDS the references has nothing new to say about text that did not
// change. This memo keeps that answer, which is the per-delta scan over every
// settled block that issue #6455 names.
//
// Exactness: an entry is keyed on the exact text plus every other input of the
// scan (cwd and the served roots), so a hit returns what the scan would have
// returned. A delta that splits a token produces new text and therefore a miss,
// never a half-token answer derived from the previous frame.

// One message's own working set, in keys: the entity memo is keyed per TEXT
// NODE and the file memo per BLOCK, so inline code, emphasis and wrapped links
// split one paragraph into several keys. Measured by rendering real assistant
// answers from session transcripts: 150 answers of 2.5 KB or more peaked at
// 922 distinct entity keys and 431 file keys, and synthetic shapes peaked at
// 3,009 keys (a 500-row x 6-column table, one key per cell) and 1,205 (600
// formatted paragraphs). Below that working set the LRU evicts each key just
// before the next pass in document order asks for it again, so every lookup
// misses and the memo costs Map churn on top of the scans it exists to remove
// (issue #6602). This keeps a whole realistic message resident; the character
// budget below, not this count, is what bounds memory.
const MAX_ENTRIES = 4096;
const MAX_KEY_CHARACTERS = 128 * 1024;
const MAX_CONTEXTS = 8;

function entryCache<Value>(): RecencyMap<Value> {
  return createRecencyMap<Value>({ maxEntries: MAX_ENTRIES, maxKeyCharacters: MAX_KEY_CHARACTERS });
}

/** The analysis one enhancement pass reuses from the pass before it. */
export interface AnalysisCache {
  fileSpans(text: string, cwd: string, served: ServedRoots | undefined): FileReferenceSpan[];
  entityIds(text: string): EntityIdMatch[];
}

/** One cache per rendered prose root, so its entries live and die with the
 * message that produced them. */
export function createAnalysisCache(): AnalysisCache {
  const entities = entryCache<EntityIdMatch[]>();
  const byContext = new Map<string, RecencyMap<FileReferenceSpan[]>>();
  // A pass runs block by block under one context, so the last one is memoized
  // and the composite key is built only when the context actually changes.
  let lastCwd: string | undefined;
  let lastArtifacts: string | undefined;
  let lastScratch: string | undefined;
  let lastSpans: RecencyMap<FileReferenceSpan[]> | undefined;

  function spansFor(cwd: string, served: ServedRoots | undefined): RecencyMap<FileReferenceSpan[]> {
    const artifacts = served?.artifactsDir ?? "";
    const scratch = served?.scratchDir ?? "";
    if (lastSpans !== undefined && cwd === lastCwd && artifacts === lastArtifacts && scratch === lastScratch) {
      return lastSpans;
    }
    const context = JSON.stringify([cwd, artifacts, scratch]);
    let entries = byContext.get(context);
    if (entries === undefined) {
      entries = entryCache<FileReferenceSpan[]>();
      byContext.set(context, entries);
      if (byContext.size > MAX_CONTEXTS) {
        const oldest = byContext.keys().next().value;
        if (oldest !== undefined) byContext.delete(oldest);
      }
    }
    lastCwd = cwd;
    lastArtifacts = artifacts;
    lastScratch = scratch;
    lastSpans = entries;
    return entries;
  }

  return {
    fileSpans(text, cwd, served) {
      const entries = spansFor(cwd, served);
      const cached = entries.get(text);
      if (cached !== undefined) return cached;
      const computed = findFileReferences(text, cwd, served);
      entries.set(text, computed);
      return computed;
    },
    entityIds(text) {
      const cached = entities.get(text);
      if (cached !== undefined) return cached;
      const computed = findEntityIds(text);
      entities.set(text, computed);
      return computed;
    },
  };
}
