import type { ItemModel, ThreadItemPosition, ThreadModel } from "@evener/appwire-client";
import { comparePositions } from "@evener/appwire-client";
import { useCallback, useEffect, useMemo, useState } from "react";
import { findableItemIds, isOverlay } from "../../panes/session/find/findHits";
import { useOlderSearchDemand } from "../../panes/session/find/useOlderSearchDemand";
import type { computeMode } from "./mode";
import { EMPTY_FINDABLE_IDS, type OlderSearchBoundary } from "./paletteTypes";
import { type InSessionMatch, withoutQuotes } from "./search";

// Distinguishes recorded history items from standalone overlay items (live
// notices, streams, previews, and unrecorded tools) in `thread.turns`, across
// both versioned v6 and unversioned older-page merges. Live notices and streams
// stay visible in `inSessionMatches` without shifting the older-history seek
// boundary or prematurely settling a seek.
function isRecordedDisplayItem(thread: ThreadModel, item: ItemModel): boolean {
  if (item.overlayKey !== undefined) {
    const overlay = thread.overlay?.[item.overlayKey];
    return overlay?.kind === "tool" && overlay.historyKey !== undefined && item.transcriptKey === overlay.historyKey;
  }
  return !isOverlay(item.id);
}

function captureOlderSearchBoundary(
  thread: ThreadModel | undefined,
  query: string,
  olderPageKey: string | null | undefined,
): OlderSearchBoundary {
  let boundaryPosition: ThreadItemPosition | null = null;
  let boundaryItemId: string | null = null;
  if (thread) {
    for (const turn of thread.turns) {
      for (const item of turn.items) {
        if (!isRecordedDisplayItem(thread, item)) continue;
        if (boundaryItemId === null) boundaryItemId = item.id;
        if (item.position && (boundaryPosition === null || comparePositions(item.position, boundaryPosition) < 0)) {
          boundaryPosition = item.position;
        }
      }
    }
  }
  return { query, boundaryPosition, boundaryItemId, initialOlderPageKey: olderPageKey };
}

function firstItemIdIn(thread: ThreadModel, ids: ReadonlySet<string>, recordedOnly = false): string | null {
  if (ids.size === 0) return null;
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (recordedOnly && !isRecordedDisplayItem(thread, item)) continue;
      if (ids.has(item.id)) return item.id;
    }
  }
  return null;
}

function isItemBefore(thread: ThreadModel, candidateId: string, referenceId: string): boolean {
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (item.id === candidateId) return true;
      if (item.id === referenceId) return false;
    }
  }
  return false;
}

function findMatchBeforeBoundary(
  thread: ThreadModel,
  candidateIds: ReadonlySet<string>,
  boundary: OlderSearchBoundary,
  olderPageKey: string | null | undefined,
): string | null {
  if (candidateIds.size === 0) return null;
  if (boundary.boundaryPosition === null && boundary.boundaryItemId === null) {
    return olderPageKey !== boundary.initialOlderPageKey ? firstItemIdIn(thread, candidateIds, true) : null;
  }
  let sawBoundaryItem = false;
  let firstBeforeBoundaryItem: string | null = null;
  for (const turn of thread.turns) {
    for (const item of turn.items) {
      if (!isRecordedDisplayItem(thread, item)) continue;
      if (item.id === boundary.boundaryItemId) {
        sawBoundaryItem = true;
        if (firstBeforeBoundaryItem !== null) return firstBeforeBoundaryItem;
      }
      if (!candidateIds.has(item.id)) continue;
      if (boundary.boundaryPosition !== null && item.position !== undefined) {
        if (comparePositions(item.position, boundary.boundaryPosition) < 0) return item.id;
      } else if (boundary.boundaryItemId !== null && !sawBoundaryItem && firstBeforeBoundaryItem === null) {
        firstBeforeBoundaryItem = item.id;
      }
    }
  }
  return null;
}

interface PaletteOlderSearchQuery {
  paletteOpen: boolean;
  mode: ReturnType<typeof computeMode>;
  trimmedQuery: string;
  onError: (message: string) => void;
}

interface PaletteOlderSearchMatches {
  activeThread: ThreadModel | undefined;
  displayConfig: Parameters<typeof findableItemIds>[1];
  mermaidVersion: number;
  inSessionMatches: readonly InSessionMatch[];
  inSessionItemIds: ReadonlySet<string>;
}

interface PaletteOlderSearchPaging {
  olderPageKey: string | null | undefined;
  olderLoading: boolean;
  olderPermanent: boolean;
  readerActive: boolean;
  retryError: string | null;
  findOlder: (() => void) | undefined;
  cancelFindOlder: (() => void) | undefined;
}

interface UsePaletteOlderSearchArgs {
  query: PaletteOlderSearchQuery;
  matches: PaletteOlderSearchMatches;
  paging: PaletteOlderSearchPaging;
}

export function usePaletteOlderSearch({ query, matches, paging }: UsePaletteOlderSearchArgs) {
  const { paletteOpen, mode, trimmedQuery, onError } = query;
  const { activeThread, displayConfig, mermaidVersion, inSessionMatches, inSessionItemIds } = matches;
  const { olderPageKey, olderLoading, olderPermanent, readerActive, retryError, findOlder, cancelFindOlder } = paging;
  const [olderSearch, setOlderSearch] = useState<OlderSearchBoundary | null>(null);
  const [rawOlderMatch, setRawOlderMatch] = useState<{ query: string; itemId: string } | null>(null);
  const historyEnded = olderPageKey === null;

  const seekingOlder = paletteOpen && mode === "search" && olderSearch !== null && olderSearch.query === trimmedQuery;
  const olderPreviewMatchId = useMemo(() => {
    if (!seekingOlder || !activeThread) return null;
    return findMatchBeforeBoundary(activeThread, inSessionItemIds, olderSearch, olderPageKey);
  }, [seekingOlder, activeThread, inSessionItemIds, olderSearch, olderPageKey]);
  // Scan findableItemIds when preview matching found nothing, or while
  // seekingOlder has not found an older preview match yet, so clipped
  // job-notification raw disclosures stay reachable even when a newer reply
  // already matches.
  // biome-ignore lint/correctness/useExhaustiveDependencies: mermaidVersion invalidates the body's imperative render-state read
  const findableOnlyIds = useMemo(() => {
    if (mode !== "search" || !trimmedQuery || !activeThread) return EMPTY_FINDABLE_IDS;
    if (inSessionMatches.length > 0 && !(seekingOlder && olderPreviewMatchId === null)) return EMPTY_FINDABLE_IDS;
    const ids = findableItemIds(activeThread, displayConfig, withoutQuotes(trimmedQuery));
    if (inSessionItemIds.size === 0 || ids.size === 0) return ids;
    const rawOnly = new Set<string>();
    for (const id of ids) {
      if (!inSessionItemIds.has(id)) rawOnly.add(id);
    }
    return rawOnly;
  }, [
    mode,
    trimmedQuery,
    activeThread,
    displayConfig,
    mermaidVersion,
    inSessionMatches.length,
    inSessionItemIds,
    seekingOlder,
    olderPreviewMatchId,
  ]);
  const olderRawMatchId = useMemo(() => {
    if (!seekingOlder || !activeThread || olderPreviewMatchId !== null) return null;
    return findMatchBeforeBoundary(activeThread, findableOnlyIds, olderSearch, olderPageKey);
  }, [seekingOlder, activeThread, olderPreviewMatchId, findableOnlyIds, olderSearch, olderPageKey]);
  const olderSearchMatched = olderPreviewMatchId !== null || olderRawMatchId !== null;
  const olderSearchSettled = !seekingOlder || olderSearchMatched || historyEnded || retryError !== null;

  const findInSessionItemId = useMemo(() => {
    if (mode !== "search" || !trimmedQuery || !activeThread) return null;
    if (rawOlderMatch !== null && rawOlderMatch.query === trimmedQuery) {
      const stillLoaded = activeThread.turns.some((turn) =>
        turn.items.some((item) => item.id === rawOlderMatch.itemId),
      );
      if (stillLoaded && !inSessionItemIds.has(rawOlderMatch.itemId)) return rawOlderMatch.itemId;
    }
    if (inSessionMatches.length === 0 && findableOnlyIds.size > 0) {
      return firstItemIdIn(activeThread, findableOnlyIds);
    }
    return null;
  }, [mode, trimmedQuery, activeThread, rawOlderMatch, inSessionMatches.length, inSessionItemIds, findableOnlyIds]);
  const findInSessionBeforePreviews = useMemo(() => {
    const firstPreview = inSessionMatches[0];
    if (findInSessionItemId === null || firstPreview === undefined || !activeThread) return false;
    return isItemBefore(activeThread, findInSessionItemId, firstPreview.itemId);
  }, [activeThread, findInSessionItemId, inSessionMatches]);

  useEffect(() => {
    if (rawOlderMatch !== null && (!paletteOpen || mode !== "search" || rawOlderMatch.query !== trimmedQuery)) {
      setRawOlderMatch(null);
    }
  }, [rawOlderMatch, paletteOpen, mode, trimmedQuery]);

  useEffect(() => {
    if (olderSearch === null) return;
    if (!seekingOlder) {
      setOlderSearch(null);
      return;
    }
    if (olderSearchMatched) {
      if (olderRawMatchId !== null) setRawOlderMatch({ query: trimmedQuery, itemId: olderRawMatchId });
      setOlderSearch(null);
      return;
    }
    if (historyEnded || retryError !== null) {
      if (retryError !== null) onError(retryError);
      setOlderSearch(null);
    }
  }, [olderSearch, seekingOlder, olderSearchMatched, olderRawMatchId, trimmedQuery, historyEnded, retryError, onError]);

  useOlderSearchDemand({
    active: seekingOlder,
    settled: olderSearchSettled,
    ready: readerActive,
    olderPageKey,
    olderLoading,
    olderPermanent,
    findOlder,
    cancelFindOlder,
  });

  const startOlderSearch = useCallback(() => {
    setOlderSearch(captureOlderSearchBoundary(activeThread, trimmedQuery, olderPageKey));
  }, [activeThread, trimmedQuery, olderPageKey]);

  return {
    seekingOlder,
    olderSearchMatched,
    findInSessionItemId,
    findInSessionBeforePreviews,
    startOlderSearch,
  };
}
