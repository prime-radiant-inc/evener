import type {
  AppwireClientLike,
  CachedSessionOutline,
  CacheFence,
  CacheWriteOutcome,
  ItemModel,
  OutlineCacheWrite,
  ThreadItemPosition,
  ThreadModel,
  ThreadTurnsListParams,
  ThreadTurnsListResponse,
  TurnModel,
} from "@evener/appwire-client";
import { comparePositions, historyFallback, mergeHistory } from "@evener/appwire-client";
import {
  authorityFromMeta,
  authorityOf,
  cachedModel,
  earliestPosition,
  fencesEqual,
  limitOutlineTurns,
  metaFor,
  NO_CACHE_FENCE,
  OUTLINE_ITEM_LIMIT,
  OUTLINE_OPEN_LOOKUP_MS,
  outlineBounds,
  outlineProtocolEnabled,
  outlineRowsOfWire,
  shouldPrefetchOlderOutline,
  TRANSCRIPT_ITEM_PAGE_SIZE,
  transcriptCacheHubScope,
  validatedWindow,
  wireTurnScalarOf,
  withTimeout,
} from "./outlineModel";
import {
  ensureSession,
  isOutlineWriteSuppressed,
  localOutlineSession,
  notifyOutlineCommitted,
  type OlderPage,
  type OutlineOpen,
  type OutlineSession,
  olderPrefetchFor,
  outlineReadsDisabled,
  type PendingOlderPage,
  putOutlineSafely,
  readOutlineArchived,
  readOutlineFenceNow,
  serializeRefWrite,
  sessions,
  trackWrite,
  tryCurrentTranscriptCachePort,
  uncachedOlderReads,
} from "./outlineRuntime";
import { pauseOutlineSession, scheduleLiveWrite } from "./outlineWrites";
import { transcriptCacheKey } from "./transcriptCachePort";

/** Bound the whole connected decision, including validation, without cancelling persistence. */
export function waitForOutlineBase(
  open: Promise<OutlineOpen | undefined>,
): Promise<OutlineOpen | undefined | "timeout"> {
  return withTimeout<OutlineOpen | undefined | "timeout">(
    open.catch(() => undefined),
    50,
    "timeout",
  );
}

export async function outlineWriteFence(ref: string): Promise<OutlineOpen | undefined> {
  const session = sessions.get(ref);
  const fence =
    session && session.fence !== NO_CACHE_FENCE
      ? session.fence
      : await readOutlineFenceNow(session?.requestedRefs ?? [ref]);
  return fence === undefined ? undefined : { fence };
}

/**
 * Reads the cached outline a first paint may use. When a live client is
 * supplied, gates on the peer's outline protocol feature; when omitted
 * (pre-ready preview), opens an offline session whose hydrator serves cached
 * bodies locally and upgrades cleanly once an outline-capable client connects.
 * The fence is captured with the rows and re-read before the rows are returned,
 * so a Clear or a deletion that committed during the lookup discards the open
 * instead of painting rows the cache no longer authorizes. A stalled lookup
 * yields no open and lets the network read proceed.
 */
export async function openCachedOutline(
  client: AppwireClientLike | undefined,
  ref: string,
  options: {
    now?: number;
    readerOpened?: boolean;
    stillValid?: () => boolean;
    threadId?: string;
    preview?: Promise<OutlineOpen | undefined>;
    windowLimit?: number;
  } = {},
): Promise<OutlineOpen | undefined> {
  if (client !== undefined && !outlineProtocolEnabled(client)) return undefined;
  if (outlineReadsDisabled(ref)) return undefined;
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  const hubScope = transcriptCacheHubScope();
  const preview = options.preview && (await options.preview);
  const captured = options.preview
    ? preview && { fence: preview.fence, session: preview.cached }
    : await withTimeout(
        (port.readOutlineWindow
          ? port
              .readOutlineWindow(
                hubScope,
                ref,
                options.windowLimit ?? TRANSCRIPT_ITEM_PAGE_SIZE,
                undefined,
                options.readerOpened,
              )
              .then(({ fence, window }) => ({ fence, session: window }))
          : port.getSessionByRef(hubScope, ref, options.readerOpened === true)
        ).catch(() => undefined),
        OUTLINE_OPEN_LOOKUP_MS,
        undefined as { fence: CacheFence; session?: CachedSessionOutline } | undefined,
      );
  if (captured === undefined) return undefined;
  const cached = captured.session;
  if (cached === undefined || cached.meta.cachedHeader === undefined) return { fence: captured.fence };
  const { meta } = cached;
  const identity = meta.resolvedIdentity;
  if (
    meta.hubScope !== hubScope ||
    identity.hubScope !== hubScope ||
    identity.hostId !== meta.hostId ||
    identity.sessionId !== meta.sessionId ||
    identity.incarnation !== meta.incarnation ||
    !meta.requestedRefs.includes(ref) ||
    !meta.requestedRefs.includes(cached.meta.cachedHeader.ref) ||
    meta.cacheKey !== transcriptCacheKey(hubScope, identity.hostId, identity.sessionId, identity.incarnation)
  )
    return { fence: captured.fence };
  const liveFence = await withTimeout(
    port.readFence(hubScope, meta.requestedRefs).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
  if (liveFence === undefined || !fencesEqual(captured.fence, liveFence)) return undefined;
  // A caller that lost its claim still learns the fence the rows were read
  // under, so a later authoritative read can replace the row; it must not
  // install a session or a model for rows the caller already retired.
  if (options.stillValid?.() === false) return { fence: captured.fence, cached: captured.session };
  const authority = authorityFromMeta(cached.meta);
  const session = ensureSession({
    client,
    ref,
    preview: preview?.heldSnapshot && preview.session,
    fence: captured.fence,
    authority,
    cacheKey: cached.meta.cacheKey,
    requestedRefs: cached.meta.requestedRefs,
    threadId: options.threadId ?? cached.meta.cachedHeader.threadId,
    cacheWritten: true,
    cacheSnapshotLength: cached.meta.snapshotLength,
    header: cached.meta.cachedHeader,
    outlineComplete: cached.meta.outlineComplete,
    ...(cached.meta.oldestOutlinePosition === undefined ? {} : { oldest: cached.meta.oldestOutlinePosition }),
  });
  session.authority = authority;
  session.held = { incarnation: cached.meta.incarnation, length: cached.meta.snapshotLength };
  const model = cachedModel(cached, options.now ?? Date.now());
  session.oldest = meta.oldestOutlinePosition ?? cached.items[0]?.position;
  return {
    fence: captured.fence,
    cached,
    ...(!port.readOutlineWindow || validatedWindow(cached) ? { heldSnapshot: session.held } : {}),
    model,
    session,
  };
}

// Clear or a refused write retires the local page, but its lower bound still
// proves which rows the display trimmed. The server cursor (or end) borders
// that wider range. A delta from a restarted daemon keeps the held rows, so
// the boot generation may differ from the stored one.
export function hubOutlineGap(ref: string, model: ThreadModel) {
  if (!model.capabilities?.pageBefore) return;
  const session = sessions.get(ref);
  if (!session?.paused && !isOutlineWriteSuppressed(ref, "display")) return;
  const history = model.history;
  if (
    !session?.oldest ||
    session.gapFilled ||
    !history ||
    history.incarnation !== session.storedAuthority.incarnation ||
    history.epoch !== session.storedAuthority.epoch
  )
    return;
  // A saved prefix precedes the trimmed range and cannot prove its middle is loaded.
  const before = outlineBounds(history.turns, session.oldest).first;
  if (before && comparePositions(session.oldest, before) < 0) return { session, before };
}

export async function readLocalOutlinePage(
  session: OutlineSession,
  edge: { before: ThreadItemPosition } | { after: ThreadItemPosition },
  limit = session.readerPageSize,
) {
  const { ref, storedAuthority } = session;
  const read = () => readFencedOutlinePage(session, edge, limit);
  const page = await read();
  if (localOutlineSession(ref) !== session) return;
  // A live write can advance the cut between the range and fence reads.
  // Give that request one turn between writes, even on a busy thread.
  return session.storedAuthority === storedAuthority ? page : serializeRefWrite(ref, read);
}

/** A pane may outlive the last owner. Reload its range because even the same cut can have replacement rows. */
export async function restoreOutlinePage(
  previous: OutlineSession,
  session: OutlineSession,
  turns: TurnModel[],
  oldest: ThreadItemPosition | undefined,
) {
  const cut = previous.storedAuthority;
  if (
    previous.cacheKey !== session.cacheKey ||
    !fencesEqual(previous.fence, session.fence) ||
    cut.bootGeneration !== session.storedAuthority.bootGeneration ||
    cut.epoch !== session.storedAuthority.epoch ||
    cut.snapshotLength !== session.storedAuthority.snapshotLength
  )
    return;
  const { first, last } = outlineBounds(turns);
  if (!first || !last) return;
  // The storage edge is exclusive. Include the last visible sub-item.
  const before = { ...last, sub: (last.sub ?? 0) + 1 };
  const limit = turns.reduce((count, turn) => count + turn.items.length, 0);
  const result = await readLocalOutlinePage(session, { before }, limit);
  if (!result) return;
  // A background replacement can move the same session's boundary while the pane is away.
  const saved = oldest && comparePositions(first, oldest) < 0 && comparePositions(oldest, session.oldest) === 0;
  const held = saved ? outlineBounds(turns, oldest) : { first, last };
  const bounds = outlineBounds(result.turns);
  if (comparePositions(held.first, bounds.first) !== 0 || comparePositions(held.last, bounds.last) !== 0) return;
  if (!saved) return result.turns;
  const prefix = limitOutlineTurns(turns, 0, "newest", oldest);
  const items = result.turns.flatMap((turn) => turn.items);
  return mergeHistory(prefix, { items, turns: result.turns }, false, false);
}

async function readFencedOutlinePage(
  session: OutlineSession,
  edge: { before: ThreadItemPosition } | { after: ThreadItemPosition },
  limit: number,
) {
  const port = tryCurrentTranscriptCachePort();
  if (!port?.readOutlineWindow) return;
  const { ref, hubScope, storedAuthority } = session;
  const result = await port.readOutlineWindow(hubScope, ref, limit, edge);
  const cached = result.window;
  // Storage can evict a copy without a write to report it.
  if (!cached && localOutlineSession(ref) === session && session.storedAuthority === storedAuthority) {
    const outcome = fencesEqual(result.fence, session.fence) ? "session-missing" : "stale-fence";
    pauseOutlineSession(session, session.client, outcome);
    return;
  }
  if (
    !cached?.meta.cachedHeader ||
    cached.meta.cacheKey !== session.cacheKey ||
    !cached.meta.requestedRefs.includes(ref) ||
    cached.meta.incarnation !== session.incarnation ||
    cached.meta.bootGeneration !== storedAuthority.bootGeneration ||
    cached.meta.epoch !== storedAuthority.epoch ||
    cached.meta.snapshotLength !== storedAuthority.snapshotLength ||
    !fencesEqual(result.fence, session.fence)
  )
    return;
  const fence = await port.readFence(hubScope, cached.meta.requestedRefs);
  if (
    localOutlineSession(ref) !== session ||
    session.storedAuthority !== storedAuthority ||
    hubScope !== transcriptCacheHubScope() ||
    !fencesEqual(result.fence, fence)
  )
    return;
  return { turns: cachedModel(cached, Date.now()).history?.turns ?? [], more: result.more };
}

/** Takes a prefetched older page for this cursor when one is already held. */
export function takePrefetchedOlderPage(ref: string, cursor: string): ThreadTurnsListResponse | undefined {
  const pages = sessions.get(ref)?.prefetchedOlder;
  if (pages === undefined) return undefined;
  const page = pages.get(cursor);
  if (page === undefined) return undefined;
  pages.delete(cursor);
  return page.response;
}

/**
 * Prepends one older chunk already read from the source to the ref's outline
 * rows. The scroll-back page and the idle prefetch both land here, so a reopen
 * paints either chunk without another read.
 */
async function writeOlderOutlinePage(
  session: OutlineSession,
  page: ThreadTurnsListResponse,
  cursor: string,
): Promise<CacheWriteOutcome | undefined> {
  const authority = authorityOf(page);
  if (authority === undefined) return undefined;
  if (session.olderCursor !== undefined && cursor !== session.olderCursor) {
    return "prepend-position";
  }
  const turns = page.data;
  const wireItems = turns.flatMap((turn) => turn.items ?? []);
  const items = outlineRowsOfWire(wireItems);
  if (wireItems.length === 0) {
    session.outlineComplete = true;
    session.olderCursor = undefined;
    if (session.header?.olderCursor !== undefined) {
      const { olderCursor: _dropped, ...rest } = session.header;
      session.header = rest;
      session.pending.headerDirty = true;
      scheduleLiveWrite(session);
    }
    return "applied";
  }
  // A cursor that stands above the stored edge pages through stored rows first.
  const pageOldest = earliestPosition(items.map((row) => row.item));
  const nextOldest = pageOldest && comparePositions(pageOldest, session.oldest) < 0 ? pageOldest : session.oldest;
  const nextHeader =
    session.header === undefined
      ? undefined
      : page.nextCursor === undefined
        ? (({ olderCursor: _dropped, ...rest }) => rest)(session.header)
        : { ...session.header, olderCursor: page.nextCursor };
  const write: OutlineCacheWrite = {
    hubScope: session.hubScope,
    cacheKey: session.cacheKey,
    mode: "prepend",
    fence: session.fence,
    sourceAuthority: authority,
    expectedOldestPosition: session.oldest,
    pageSnapshotLength: page.snapshot?.length ?? 0,
    meta: metaFor(
      session,
      authority,
      page.nextCursor === undefined,
      nextOldest,
      readOutlineArchived(session.ref),
      nextHeader,
    ),
    items,
    turns: turns.map(wireTurnScalarOf),
  };
  const outcome = await putOutlineSafely(write);
  if (outcome === "applied") {
    session.outlineComplete = page.nextCursor === undefined;
    session.oldest = nextOldest;
    session.olderCursor = page.nextCursor;
    session.header = nextHeader;
  }
  return outcome;
}

/** Reads and stores the next older outline chunk. */
export async function prefetchOlderOutlineChunk(ref: string, cursor: string): Promise<CacheWriteOutcome | undefined> {
  const session = sessions.get(ref);
  if (session === undefined || session.client === undefined || session.outlineComplete || session.oldest === undefined)
    return undefined;
  if (isOutlineWriteSuppressed(ref)) return undefined;
  return (await readOlderPage(session.client, { ref, itemsView: "outline", itemLimit: OUTLINE_ITEM_LIMIT, cursor }))
    ?.stash;
}

/** Only matching ranges share work. A reader joining a prefetch owns publication through the write. */
export async function readOlderPage(
  client: AppwireClientLike,
  params: ThreadTurnsListParams & { ref: string },
  readerStillOwns?: () => boolean,
): Promise<OlderPage | undefined> {
  const { ref, cursor, before, itemsView } = params;
  const session = sessions.get(ref);
  const reads = session?.client === client ? session.pendingOlder : uncachedOlderReads;
  const key = JSON.stringify([ref, itemsView, params.itemLimit, cursor, before?.entry, before?.item]);
  const pending = reads.get(key);
  if (pending && pending.readerStillOwns?.() !== false) {
    if (readerStillOwns) pending.readerStillOwns = readerStillOwns;
    return pending.result;
  }
  // Saved history and post-Clear gap requests page from display positions.
  // Neither may consume or advance the durable live cursor. A position at the
  // durable edge continues that range.
  const atEdge = !before || comparePositions(before, session?.oldest) === 0;
  const outline = itemsView === "outline" && atEdge && cursor && session?.client === client ? session : undefined;
  if (outline && cursor) {
    if (!readerStillOwns && outline.prefetchedOlder.has(cursor)) return;
    if (
      localOutlineSession(ref) === outline &&
      (outline.outlineComplete || (outline.olderCursor && outline.olderCursor !== cursor))
    )
      return;
  }
  const held = outline && cursor ? takePrefetchedOlderPage(ref, cursor) : undefined;
  const current = () => reads.get(key) === read && (!outline || sessions.get(ref) === outline);
  const store = async (response: ThreadTurnsListResponse) => {
    if (!outline || !cursor || outline.outlineComplete || !outline.oldest || isOutlineWriteSuppressed(ref)) return;
    const outcome = historyFallback(response)
      ? undefined
      : await serializeRefWrite(ref, () => writeOlderOutlinePage(outline, response, cursor)).catch(() => undefined);
    if (current() && !read.readerStillOwns && !isOutlineWriteSuppressed(ref)) {
      retainPrefetchedOlderPage(outline, cursor, response, outcome);
    }
    return outcome;
  };
  const source = held ? Promise.resolve(held) : client.request("thread/turns/list", params);
  const read: PendingOlderPage = {
    readerStillOwns,
    result: source.then((response) => {
      if (!current() || read.readerStillOwns?.() === false) return;
      return { response, stash: store(response) };
    }),
  };
  reads.set(key, read);
  const release = () => {
    if (reads.get(key) === read) reads.delete(key);
  };
  // Memory-only readers can display the reply before storage finishes. A prefetch waits for both.
  void read.result.then((page) => page?.stash).then(release, release);
  return read.result;
}

function retainPrefetchedOlderPage(
  session: OutlineSession,
  cursor: string,
  response: ThreadTurnsListResponse,
  outcome: CacheWriteOutcome | undefined,
): void {
  if (outcome === "applied" && localOutlineSession(session.ref) === session) {
    notifyOutlineCommitted(session, cursor);
    return;
  }
  // loadOlderTurns checks the retained response against the current page authority.
  session.prefetchedOlder.set(cursor, { response, requested: false });
  while (session.prefetchedOlder.size > 3) {
    const oldest = session.prefetchedOlder.keys().next().value;
    if (oldest === undefined) break;
    session.prefetchedOlder.delete(oldest);
  }
}

/**
 * Asks for the next older outline chunk once the reader's first visible row
 * reaches the midpoint of the oldest loaded chunk. The request is deduplicated
 * by the chunk it pages from, so scrolling around the midpoint issues one read
 * per loaded chunk; a successful read advances the session's oldest position
 * and lets the next crossing ask for the chunk above it.
 */
export function prefetchOlderOutlineAtMidpoint(
  ref: string,
  model: ThreadModel,
  firstVisible: ThreadItemPosition | undefined,
): void {
  if (historyFallback(model.servingFacts)) return;
  const session = sessions.get(ref);
  if (session === undefined || session.client === undefined || firstVisible === undefined || session.outlineComplete)
    return;
  const oldest = session.oldest;
  const newest = outlineBounds(model.history?.turns ?? []).last;
  if (oldest === undefined || newest === undefined) return;
  if (!shouldPrefetchOlderOutline({ outlineComplete: session.outlineComplete, oldest, newest, firstVisible })) return;
  const cursor = session.olderCursor ?? model.olderCursor;
  if (cursor === undefined) return;
  const requestKey = `${oldest.entry}:${oldest.item}\0${cursor}`;
  if (olderPrefetchFor.get(ref) === requestKey) return;
  olderPrefetchFor.set(ref, requestKey);
  void trackWrite(prefetchOlderOutlineChunk(ref, cursor));
}

/** Hydrates a pending ask_user call whose body the outline omitted. */
export function hydrateOmittedAskUser(ref: string, model: ThreadModel): void {
  const session = sessions.get(ref);
  if (session === undefined || model.askPending !== true) return;
  const omitted: ItemModel[] = [];
  for (const turn of model.history?.turns ?? []) {
    for (const item of turn.items) {
      // The producer emits an ask_user call as a commandExecution item whose
      // toolName is "ask_user"; a pending call's body is the tool arguments.
      if (item.toolName !== "ask_user" || item.bodyOmitted !== true) continue;
      if (item.transcriptKey !== undefined && session.hydrator.bodyFor(item) !== undefined) continue;
      omitted.push(item);
    }
  }
  if (omitted.length === 0) return;
  session.hydrator.requestItems(omitted, "visible");
}
