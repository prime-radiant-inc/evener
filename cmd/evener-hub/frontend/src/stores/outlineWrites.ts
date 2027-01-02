import type {
  AppwireClientLike,
  CacheFence,
  CacheSourceAuthority,
  CacheWriteOutcome,
  HistoryState,
  ItemModel,
  OutlineCacheWrite,
  ThreadModel,
  TurnModel,
} from "@evener/appwire-client";
import {
  comparePositions,
  historyFallback,
  isTranscriptChat,
  itemIsIdentityOnly,
  withDisplay,
} from "@evener/appwire-client";
import { hasCompleteBody, normalizeItemToOutline } from "./bodyHydrator";
import {
  authorityFromMeta,
  authorityOf,
  changedRowsOf,
  displayHeader,
  earliestPosition,
  hasIdentityOnlyRows,
  headerForSession,
  isEmptyDelta,
  metaFor,
  NO_CACHE_FENCE,
  OUTLINE_LIVE_WRITE_DEBOUNCE_MS,
  OUTLINE_REPAIR_RETRY_MAX_MS,
  OUTLINE_REPAIR_RETRY_MS,
  outlineItemsOfModel,
  outlineProtocolEnabled,
  outlineRowOf,
  overlaysEqual,
  transcriptCacheHubScope,
  turnScalarOf,
  validatedWindow,
} from "./outlineModel";
import {
  capturedOutlines,
  clearPendingLive,
  currentTranscriptCachePort,
  ensureSession,
  isOutlineWriteSuppressed,
  notifyOutlineRepairNeeded,
  type OutlineCommit,
  type OutlineCommitInput,
  type OutlineSession,
  olderPrefetchFor,
  outlineReadsDisabled,
  overlayHeaders,
  publishCommitted,
  putOutlineSafely,
  readOutlineArchived,
  readOutlineFenceNow,
  serializeRefWrite,
  sessions,
  stopOutlineRepair,
  trackClear,
  tryCurrentTranscriptCachePort,
  waitForInFlightClears,
} from "./outlineRuntime";

/**
 * Retires a ref's in-memory outline session once its last owner lets go. Any
 * queued live write finishes through the tracked writer so a quick reopen sees
 * the committed durable outline while resident bodies are released.
 */
export function closeOutlineSession(ref: string): void {
  const session = sessions.get(ref);
  if (session === undefined) return;
  sessions.delete(ref);
  olderPrefetchFor.delete(ref);
  session.prefetchedOlder.clear();
  stopOutlineRepair(session);
  void flushLiveWrite(session).catch(() => {
    // The durable row keeps the last committed outline either way.
  });
  session.hydrator.close();
}

/**
 * Reclaims evictable resident bodies when a session drops to background-only
 * ownership, flushing any debounced live write first so pinned write bodies
 * settle cleanly while the shared hydrator stays open.
 */
export function reclaimOutlineBodiesForBackground(ref: string): void {
  const session = sessions.get(ref);
  if (session === undefined) return;
  if (session.pending.timer !== undefined) {
    void flushLiveWrite(session).catch(() => {
      // The durable row keeps the last committed outline either way.
    });
  }
  session.hydrator.evictUnpinned();
}

export function scheduleLiveWrite(session: OutlineSession): void {
  if (session.pending.timer !== undefined) return;
  session.pending.timer = setTimeout(() => {
    session.pending.timer = undefined;
    void flushLiveWrite(session);
  }, OUTLINE_LIVE_WRITE_DEBOUNCE_MS);
}

export function pauseOutlineSession(
  session: OutlineSession,
  client: AppwireClientLike | undefined,
  outcome: CacheWriteOutcome,
): void {
  session.paused = true;
  if (outcome === "stale-fence") {
    // Clear or deletion retired both the fence and its predecessor. Only a
    // subsequent source read may capture a new fence and seed a full window.
    session.cacheWritten = false;
    session.fence = NO_CACHE_FENCE;
    return;
  }
  // No held cut reaches a copy that is gone, so the repair reads and writes a
  // full window. Displayed pages stay usable: only Clear and deletion retire them.
  if (outcome === "session-missing") session.cacheSnapshotLength = Number.POSITIVE_INFINITY;
  if (session.repairTimer === undefined) requestOutlineRepair(session, client, OUTLINE_REPAIR_RETRY_MS);
}

/** Asks for a repair now and again after each delay until a write lands. */
function requestOutlineRepair(session: OutlineSession, client: AppwireClientLike | undefined, delay: number): void {
  stopOutlineRepair(session);
  if (
    !session.paused ||
    client === undefined ||
    sessions.get(session.ref) !== session ||
    isOutlineWriteSuppressed(session.ref)
  )
    return;
  session.repairTimer = setTimeout(
    () => requestOutlineRepair(session, client, Math.min(2 * delay, OUTLINE_REPAIR_RETRY_MAX_MS)),
    delay,
  );
  notifyOutlineRepairNeeded(client, session.ref);
}

/**
 * Writes one coalesced live batch, or drops it when writes are suppressed. A
 * predecessor gap suspends later live writes until an authoritative read
 * repairs the cache, while live frames keep publishing in memory.
 */
export function flushLiveWrite(session: OutlineSession): Promise<CacheWriteOutcome> {
  const pending = session.pending;
  const items = [...pending.items.values()];
  const turns = [...pending.turns.values()];
  const headerDirty = pending.headerDirty;
  const pendingAuthority = { ...pending.authority };
  // Detach this batch at queue entry so a waiting flush never scoops up rows or
  // watermarks arriving after an intervening refresh read.
  clearPendingLive(session);
  return serializeRefWrite(session.ref, async (): Promise<CacheWriteOutcome> => {
    // Keep this batch in order until Clear commits or aborts. Dropping it
    // on an abort would let a later snapshot advance past missing rows.
    await waitForInFlightClears();
    if (isOutlineWriteSuppressed(session.ref) || !session.cacheWritten || session.paused) return "skipped";
    const headerOnly = items.length === 0 && turns.length === 0;
    if (headerOnly && !headerDirty) return "applied";
    if (!headerOnly) {
      if (pendingAuthority.incarnation !== session.incarnation) return "incarnation-mismatch";
      if (
        pendingAuthority.bootGeneration !== session.storedAuthority.bootGeneration ||
        pendingAuthority.epoch < session.storedAuthority.epoch ||
        (pendingAuthority.epoch === session.storedAuthority.epoch &&
          pendingAuthority.snapshotLength < session.cacheSnapshotLength)
      ) {
        return "source-authority";
      }
    }
    // A header-only write carries no rows, so it must not advance the stored
    // snapshot: the rows of a newer frame may still be in the debounce window.
    const authority = headerOnly ? session.storedAuthority : pendingAuthority;
    const write: OutlineCacheWrite = {
      hubScope: session.hubScope,
      cacheKey: session.cacheKey,
      mode: "delta",
      fence: session.fence,
      sourceAuthority: authority,
      baseSnapshotLength: headerOnly ? authority.snapshotLength : session.cacheSnapshotLength,
      meta: metaFor(session, authority, session.outlineComplete, session.oldest, readOutlineArchived(session.ref)),
      items: items.flatMap((item) => {
        const row = outlineRowOf(item);
        return row === undefined ? [] : [row];
      }),
      turns,
    };
    const outcome = await putOutlineSafely(write);
    if (outcome === "applied") {
      if (!headerOnly) {
        session.cacheSnapshotLength = authority.snapshotLength;
        session.storedAuthority = { ...authority };
        session.held = { incarnation: authority.incarnation, length: authority.snapshotLength };
        publishCommitted(session, write);
      }
      return outcome;
    }
    // A failed row write already cleared its pending batch, so later batches
    // must not advance the durable snapshot past those missing rows.
    if (!headerOnly || outcome === "predecessor-gap") {
      pauseOutlineSession(session, session.client, outcome);
    }
    return outcome;
  });
}

function sessionForCommit(
  input: OutlineCommitInput,
  authority: CacheSourceAuthority,
  fence: CacheFence | undefined,
): OutlineSession {
  const existing = sessions.get(input.ref);
  const sameIncarnation = existing !== undefined && existing.incarnation === authority.incarnation;
  const header =
    input.response.deltaOnly === true && sameIncarnation
      ? headerForSession(existing, input.model, Date.now())
      : displayHeader(input.model, input.ref, Date.now());
  if (sameIncarnation && existing.client === input.client) {
    // A new hydration can reuse the session and cursor without owning the previous read.
    existing.pendingOlder.clear();
    existing.header = header;
    return existing;
  }
  const cachedKey = existing === undefined || sameIncarnation ? input.cachedKey : undefined;
  return ensureSession({
    client: input.client,
    ref: input.ref,
    fence,
    authority,
    ...(cachedKey === undefined ? {} : { cacheKey: cachedKey }),
    ...(input.requestedRefs === undefined ? {} : { requestedRefs: input.requestedRefs }),
    threadId: input.model.threadId,
    cacheWritten: cachedKey !== undefined ? true : sameIncarnation ? existing.cacheWritten : false,
    cacheSnapshotLength: sameIncarnation ? existing.cacheSnapshotLength : 0,
    ...(sameIncarnation
      ? { outlineComplete: existing.outlineComplete, oldest: existing.oldest }
      : input.response.deltaOnly !== true
        ? { outlineComplete: input.response.olderCursor === undefined }
        : {}),
    header,
  });
}

/** Applies one accepted read to the cache; the caller may fire and forget. */
export function commitOutlineRead(input: OutlineCommitInput): Promise<OutlineCommit | undefined> {
  if (!outlineProtocolEnabled(input.client)) return Promise.resolve(undefined);
  if (outlineReadsDisabled(input.ref)) return Promise.resolve(undefined);
  const authority = authorityOf(input.response);
  if (authority === undefined || historyFallback(input.response)) return Promise.resolve(undefined);
  if (hasIdentityOnlyRows(input.model)) return Promise.resolve(undefined);
  // Authorize synchronously before queuing behind an earlier write: the read
  // can publish and retire its pending hydration before its queue turn runs.
  if (input.stillValid?.() === false) return Promise.resolve(undefined);
  const authorizedSession = input.readFreshFence === true ? undefined : sessionForCommit(input, authority, input.fence);
  return serializeRefWrite(input.ref, () => commitOutlineReadNow(input, authority, authorizedSession));
}

async function commitOutlineReadNow(
  input: OutlineCommitInput,
  authority: CacheSourceAuthority,
  authorizedSession: OutlineSession | undefined,
): Promise<OutlineCommit | undefined> {
  if (outlineReadsDisabled(input.ref) || isOutlineWriteSuppressed(input.ref)) return undefined;
  // The fence is read once, when the read attempt starts; a lookup still in
  // flight supplies it here without re-reading, so a Clear that landed in
  // between yields a stale fence and is rejected instead of being adopted.
  const deferredOpen = await input.pendingOpen;
  const fence =
    input.fence ??
    deferredOpen?.fence ??
    (input.readFreshFence === true ? await readOutlineFenceNow([input.ref]) : undefined);
  if (
    (deferredOpen !== undefined || input.readFreshFence === true) &&
    (input.stillValid?.() === false || isOutlineWriteSuppressed(input.ref))
  ) {
    return undefined;
  }
  const session = authorizedSession ?? sessionForCommit(input, authority, fence);
  // A read that outran its lookup still writes against the row the lookup
  // found: the delta patch needs that row's baseline length and paging state,
  // and a row that exists may be patched even when this attempt's own replace
  // never landed.
  const disk = deferredOpen?.cached;
  if (disk !== undefined && !session.cacheWritten && disk.meta.incarnation === authority.incarnation) {
    session.cacheWritten = true;
    session.cacheSnapshotLength = disk.meta.snapshotLength;
    session.outlineComplete = disk.meta.outlineComplete;
    session.oldest = disk.meta.oldestOutlinePosition;
    session.olderCursor = disk.meta.cachedHeader?.olderCursor;
    session.storedAuthority = authorityFromMeta(disk.meta);
  }
  if (fence !== undefined) session.fence = fence;
  session.authority = authority;
  session.held = { incarnation: authority.incarnation, length: authority.snapshotLength };
  const deltaOnly = input.response.deltaOnly === true;
  const changed = deltaOnly ? changedRowsOf(input.response.changes) : undefined;
  const items = changed?.items ?? outlineItemsOfModel(input.model);
  const windowOldest = earliestPosition(items.map((row) => row.item));
  // A full window merges only when the durable row holds this exact cut and
  // valid older pages below it; a stale or poisoned row, another incarnation,
  // a hub that replaced the held history, and the post-Clear re-seed replace.
  const mergesWindow =
    !deltaOnly &&
    input.readFreshFence !== true &&
    input.response.replacedHeldHistory !== true &&
    disk !== undefined &&
    disk.meta.bootGeneration === authority.bootGeneration &&
    disk.meta.epoch === authority.epoch &&
    disk.meta.incarnation === authority.incarnation &&
    disk.meta.snapshotLength === authority.snapshotLength &&
    disk.meta.oldestOutlinePosition !== undefined &&
    windowOldest !== undefined &&
    comparePositions(disk.meta.oldestOutlinePosition, windowOldest) < 0 &&
    (tryCurrentTranscriptCachePort()?.readOutlineWindow
      ? validatedWindow(disk)
      : !disk.items.some((row) => itemIsIdentityOnly(row.item)));
  // The durable range can reach below the rows the model holds, so a read that
  // only renews its cursor merges too.
  const renewsCursor =
    !deltaOnly &&
    input.renewsOlderCursor === true &&
    session.cacheWritten &&
    !session.paused &&
    session.storedAuthority.bootGeneration === authority.bootGeneration &&
    session.storedAuthority.epoch === authority.epoch &&
    session.storedAuthority.incarnation === authority.incarnation;
  const merge = deltaOnly || mergesWindow || renewsCursor;
  // A merged same-cut row already holds the history below this window, so it
  // keeps its own completeness and older cursor; any other read states its own.
  const keepsPaging = mergesWindow && input.response.olderCursor !== undefined;
  if (!deltaOnly && !keepsPaging) {
    // The write takes the model's rows, which can reach further back than the
    // response's window. Only the model's cursor borders them.
    session.outlineComplete = input.model.olderCursor === undefined;
    session.olderCursor = input.model.olderCursor;
  }
  // The durable header records the row's frontier, not the window's.
  if (!deltaOnly) session.header = headerForSession(session, input.model, Date.now());
  if (!merge || session.oldest === undefined) session.oldest = windowOldest;
  if (
    isEmptyDelta(input.response) &&
    !session.paused &&
    session.storedAuthority.bootGeneration === authority.bootGeneration &&
    session.storedAuthority.epoch === authority.epoch &&
    session.cacheSnapshotLength >= authority.snapshotLength
  ) {
    const archived = readOutlineArchived(session.ref);
    if (archived !== undefined) await markOutlineCacheArchived(session.requestedRefs, archived);
    return { session, outcome: "applied" };
  }
  const write: OutlineCacheWrite = {
    hubScope: session.hubScope,
    cacheKey: session.cacheKey,
    mode: merge ? "delta" : "replace",
    fence: session.fence,
    sourceAuthority: authority,
    ...(merge ? { baseSnapshotLength: deltaOnly ? input.heldSnapshotLength : session.cacheSnapshotLength } : {}),
    meta: metaFor(session, authority, session.outlineComplete, session.oldest, readOutlineArchived(session.ref)),
    items,
    turns: changed?.turns ?? (input.model.history?.turns ?? []).map(turnScalarOf),
  };
  // Without a captured fence there is no durable row this read may replace;
  // the in-memory session still serves the hydrator and the display.
  if (fence === undefined || (merge && !session.cacheWritten)) return { session, outcome: "session-missing" };
  const outcome = await putOutlineSafely(write);
  if (outcome === "applied") {
    session.cacheWritten = true;
    session.cacheSnapshotLength = authority.snapshotLength;
    session.storedAuthority = { ...authority };
    if (!merge) {
      session.incarnation = authority.incarnation;
      session.prefetchedOlder.clear();
    }
    session.paused = false;
    session.gapFilled = false;
    stopOutlineRepair(session);
    session.untrimmedReadLength = authority.snapshotLength;
    publishCommitted(session, write, keepsPaging ? input.response.olderCursor : undefined);
  } else if (outcome !== "source-authority" && outcome !== "ignored") {
    pauseOutlineSession(session, input.client, outcome);
  }
  return { session, outcome };
}

function itemKeepsBody(session: OutlineSession, item: ItemModel, outline: ItemModel): boolean {
  if (!isTranscriptChat(item) || outline.bodyOmitted === true) return true;
  const key = item.transcriptKey;
  if (key === undefined) return false;
  return session.hydrator.residentCovers(key, undefined) || session.hydrator.pinnedKey(key);
}

/**
 * Normalizes the recorded history an outline session holds and captures each
 * changed complete body in the hydrator. Display turns are normalized too, so
 * every consumer sees outline granularity until a body is layered back at render.
 */
export function captureOutlineHistory(
  ref: string,
  model: ThreadModel,
  previous?: ThreadModel,
  queueLiveWrites = false,
): ThreadModel {
  const session = sessions.get(ref);
  if (session === undefined || model.history === undefined) return model;
  const previousTurns = new Map<string, TurnModel>();
  for (const turn of previous?.history?.turns ?? []) {
    previousTurns.set(turn.id, turn);
  }
  const bodies: ItemModel[] = [];
  let changed = false;
  const turns = model.history.turns.map((turn) => {
    const priorTurn = previousTurns.get(turn.id);
    // Shared turns and unchanged item arrays need no row walk; a turn scalar
    // change still reaches the pending turn batch below.
    if (priorTurn === turn) return turn;
    let turnChanged = false;
    let items = turn.items;
    if (priorTurn === undefined || priorTurn.items !== turn.items) {
      const priorItems = new Map<string, ItemModel>();
      if (priorTurn !== undefined) {
        for (const priorItem of priorTurn.items) {
          if (priorItem.transcriptKey !== undefined) priorItems.set(priorItem.transcriptKey, priorItem);
        }
      }
      items = turn.items.map((item) => {
        const prior = item.transcriptKey === undefined ? undefined : priorItems.get(item.transcriptKey);
        if (prior === item) return item;
        // Only a complete item is a body. An outline skeleton captured from a
        // restored or pruned model carries no body of its own; admitting it
        // would pin an empty item as the authoritative body and suppress the
        // fetch that should fill it. Omitted text alone is not a skeleton: a
        // tool item routinely carries its output and arguments without text.
        const outline = capturedOutlines.has(item) ? item : normalizeItemToOutline(item);
        if (
          hasCompleteBody(item) &&
          item.transcriptKey !== undefined &&
          item.ephemeralFlush !== true &&
          itemKeepsBody(session, item, outline)
        ) {
          bodies.push(item);
        }
        if (outline !== item) {
          capturedOutlines.add(outline);
          turnChanged = true;
        }
        if (queueLiveWrites) {
          const row = outlineRowOf(item);
          if (row !== undefined) {
            session.pending.items.set(row.transcriptKey, row.item);
          }
        }
        return outline;
      });
    }
    if (turnChanged) changed = true;
    if (queueLiveWrites && (priorTurn === undefined || (priorTurn.version ?? 0) < (turn.version ?? 0))) {
      session.pending.turns.set(turn.id, turnScalarOf(turn));
    }
    return turnChanged ? { ...turn, items } : turn;
  });
  // Check all rows before admission can evict a later resident in this frame.
  session.hydrator.remember(bodies);
  const history: HistoryState = changed ? { ...model.history, turns } : model.history;
  if (queueLiveWrites && history.incarnation !== undefined) {
    session.pending.authority = {
      bootGeneration: history.bootGeneration,
      epoch: history.epoch,
      incarnation: history.incarnation,
      snapshotLength: history.length,
    };
    const header = headerForSession(session, model, Date.now());
    if (!overlaysEqual(session.header?.overlay, header.overlay)) session.pending.headerDirty = true;
    session.header = header;
  }
  if (
    queueLiveWrites &&
    (session.pending.items.size > 0 || session.pending.turns.size > 0 || session.pending.headerDirty)
  ) {
    scheduleLiveWrite(session);
  }
  // Compose the display from the normalized history and active overlay so a
  // running tool overlay keeps its streaming output, status, and images.
  return changed ? withDisplay(model, history, model.overlay ?? {}) : model;
}

export function captureOutlineOverlay(
  ref: string,
  model: ThreadModel,
  previous?: ThreadModel["overlay"],
  deltaKey?: string,
): void {
  const session = sessions.get(ref);
  if (session === undefined || !session.cacheWritten) return;
  const kind = deltaKey === undefined ? undefined : model.overlay?.[deltaKey]?.kind;
  const sameNotices =
    (kind === "stream" || kind === "preview" || kind === "tool") &&
    previous !== undefined &&
    session.header !== undefined &&
    overlayHeaders.get(previous) === session.header;
  const header = headerForSession(session, model, Date.now(), sameNotices ? session.header : undefined);
  const changed = !overlaysEqual(session.header?.overlay, header.overlay);
  session.header = header;
  if (model.overlay !== undefined) overlayHeaders.set(model.overlay, header);
  if (!changed) return;
  session.pending.headerDirty = true;
  scheduleLiveWrite(session);
}

/** Clears the whole cache, bumping the durable epoch. */
export function clearOutlineCache(): Promise<{ committed: boolean; epoch: number }> {
  return trackClear(commitOutlineClear());
}

async function commitOutlineClear(): Promise<{ committed: boolean; epoch: number }> {
  try {
    const result = await currentTranscriptCachePort().clear(transcriptCacheHubScope());
    if (result.committed) {
      for (const session of sessions.values()) {
        if (session.fence.clearEpoch >= result.epoch) continue;
        session.paused = true;
        session.cacheWritten = false;
        clearPendingLive(session);
      }
    }
    return result;
  } catch {
    // A runtime without IndexedDB has no durable clear to commit; the
    // settings row must report the uncertain outcome, never claim success.
    return { committed: false, epoch: 0 };
  }
}

/** Counts the sessions the cache stores. */
export async function countOutlineCache(): Promise<number | undefined> {
  try {
    return await currentTranscriptCachePort().count(transcriptCacheHubScope());
  } catch {
    // A runtime without IndexedDB cannot prove the store is empty.
    return undefined;
  }
}

/** Subscribes to cross-tab cache writes. */
export function subscribeOutlineCacheWrites(listener: () => void): () => void {
  try {
    return currentTranscriptCachePort().subscribeWrites(listener);
  } catch {
    // A runtime without IndexedDB has no durable outline cache to follow.
    return () => {};
  }
}

/** Deletes every stored incarnation of the given refs. */
export async function deleteOutlineCacheRefs(refs: readonly string[]): Promise<void> {
  for (const ref of refs) {
    const session = sessions.get(ref);
    if (session !== undefined) {
      session.paused = true;
      session.cacheWritten = false;
      clearPendingLive(session);
    }
  }
  try {
    await currentTranscriptCachePort().deleteSessionsByRefs(transcriptCacheHubScope(), refs);
  } catch {
    // A deletion fault surfaces as a later miss; it must not throw into callers.
  }
}

/** Marks cached outlines archived or unarchived; storage faults stay a miss. */
export async function markOutlineCacheArchived(refs: readonly string[], archived: boolean): Promise<void> {
  try {
    await tryCurrentTranscriptCachePort()?.setSessionArchived?.(transcriptCacheHubScope(), refs, archived);
  } catch {
    // Archive state is display metadata; a cache fault must not fail the action.
  }
}

/** Reconciles cached archive state from settled navigation; an unconfirmed unarchive never clears it. */
export async function syncOutlineCacheArchived(ref: string, requestedArchived: boolean): Promise<void> {
  const effective = readOutlineArchived(ref) ?? (requestedArchived ? true : undefined);
  if (effective !== undefined) await syncOutlineCacheArchivedValue(ref, effective);
}

export async function syncOutlineCacheArchivedValue(ref: string, archived: boolean): Promise<void> {
  const refs = ref.startsWith("local:") ? [ref, ref.slice(6)] : ref.includes(":") ? [ref] : [ref, `local:${ref}`];
  await markOutlineCacheArchived(refs, archived);
}
