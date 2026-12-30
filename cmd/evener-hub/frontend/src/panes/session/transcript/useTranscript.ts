// Selects the transcript and retains older-page demand across failures and
// inactive panes. SessionPane owns ensureThread/releaseThread; this hook's
// active readers own only the paging schedule.

import type { ItemModel, ThreadItemPosition, ThreadModel, TurnModel } from "@evener/appwire-client";
import {
  comparePositions,
  historyFallback,
  mergeHistory,
  mergeOlderItemPage,
  mergeTranscriptReaderWindow,
  positionKey,
  sessionActionError,
  withDisplay,
  withoutEphemeralFlushRows,
} from "@evener/appwire-client";
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { useConnectionStore } from "../../../stores/connection";
import { olderTranscriptPageKey } from "../../../stores/entryTranscriptRoutes";
import {
  hubOutlineGap,
  limitOutlineTurns,
  outlineBounds,
  readerOutlineSession,
  readLocalOutlinePage,
  restoreOutlinePage,
  shouldPrefetchOlderOutline,
} from "../../../stores/outlineTranscriptSync";
import { threadsStore, useConversationModel, useThreadsStore } from "../../../stores/threads";
import type { TranscriptReaderPage as ReaderPage, TranscriptReadView } from "./transcriptReadView";

export interface UseTranscriptResult {
  model: ThreadModel | undefined;
  tail: ThreadModel | undefined;
  // Capture the scheduling key with loadingOlder so consumers cannot combine
  // an older idle snapshot with a cursor advanced by an unfinished page.
  olderPageKey: string | null | undefined;
  hasOlder: boolean;
  // Filling a short port can extend the live window, but only scrollback
  // or Find may trade newer rows for older history.
  loadOlder(reason?: ReaderPage["requestedOlder"]): Promise<void>;
  loadingOlder: boolean;
  // Whether an older-page read is on the wire right now. Distinct from
  // loadingOlder, which also counts retained demand while a retry is paced or
  // a settled page has not advanced the cursor: a fetching affordance must
  // read this one, or it claims I/O that is not happening.
  olderReadInFlight: boolean;
  cancelOlder(): void;
  // The fire-and-forget form paging affordances use: same fetch, but the
  // rejection lands in olderError instead of propagating. Both transcript
  // surfaces (the live session pane and the read-only transcript pane) need
  // exactly this, so it lives here rather than being written twice.
  loadOlderReportingError(reason?: ReaderPage["requestedOlder"]): void;
  // Whether this pane is an active reader right now: its document is visible
  // and its view and reader are readable, the same state paging activation is
  // gated on below. An automatic affordance uses it to hold its re-check until
  // the reader comes back rather than queueing demand nobody can see.
  readerActive: boolean;
  // The last failed older-page fetch's finished sentence, or null when the
  // last attempt succeeded or none has been made. Cleared at the start of
  // every attempt, so a retry begins from a clean state.
  olderError: string | null;
  // Local reads wait for another click. Hub reads already pace their retries.
  olderRetryRequired: boolean;
  // A failure no retry can clear (an upgrade is required, or the session is
  // gone): demand stops, and the explanation in olderError stands.
  olderPermanent: boolean;
  // Find's own older-page demand: a separate consumer of the same paging
  // owner, so closing Find withdraws only what Find asked for and the reader's
  // demand stays. Asking again while a page is in flight or a retry is paced
  // changes nothing.
  findOlder(): void;
  cancelFindOlder(): void;
  // An explicit search step may cross the reader's entire window. Only a
  // match promotes the window it searched to the one on screen.
  findWindow?: {
    model?: ThreadModel;
    olderPageKey: string | null | undefined;
    hasNewer: boolean;
    step(direction: "older" | "newer"): Promise<void> | undefined;
    land(): void;
  };
  // Report the first and last positioned items in the reader's viewport and
  // whether the port is at its measured end so a bounded view can page its
  // local window.
  onVisiblePosition?(
    first: ThreadItemPosition | undefined,
    last: ThreadItemPosition | undefined,
    measuredEnd?: boolean,
  ): void;
  // Return this view's bounded window to the warm live tail. Present only
  // while this view holds a bounded page.
  returnToLive?(): void;
  // Newer history exists beyond this view's bounded window.
  hasNewer?: boolean;
  newerFailure?: { error: string; retry(): void };
}

import {
  createPaging,
  forgetConsumer,
  matchesBinding,
  pagingByRef,
  rememberConsumer,
  resetTranscriptPagingForTests,
  type TranscriptPaging,
  type TranscriptReader,
} from "./transcriptPaging";
import { adoptRemovedConsumers, cancelRemovedConsumers } from "./workspaceTranscriptMembership";

export type { TranscriptReader } from "./transcriptPaging";
export { resetTranscriptPagingForTests };

// Only the live tail owns temporary previews. The next recorded item can
// retire one without ever updating its position in a held page.
function holdPage(
  session: ReaderPage["session"],
  viewId: string,
  merged: TurnModel[],
  hasNewer: boolean,
  direction?: "older" | "newer" | "fill",
): ReaderPage {
  const turns = direction
    ? limitOutlineTurns(merged, 2 * session.readerPageSize, direction === "older" ? "oldest" : "newest")
    : merged;
  return {
    session,
    storedAuthority: session.storedAuthority,
    oldestCached: session.oldest,
    viewId,
    turns: withoutEphemeralFlushRows(turns),
    offEnd: direction !== "fill",
    hasNewer: hasNewer || (direction === "older" && turns !== merged),
  };
}

// A detached page accepts edits to its own rows. A page joined to the tail
// also takes appends before the shared tail rolls past them.
function mergeReaderChanges(page: ReaderPage, changes: { items: ItemModel[]; turns: TurnModel[] }, saved = false) {
  const start = outlineBounds(page.turns).first;
  // A saved page borders the durable range, not every pane's current window.
  const adjacent =
    saved &&
    comparePositions(start, page.session.oldest) <= 0 &&
    comparePositions(outlineBounds(changes.turns).first, start) < 0;
  const limit = 2 * page.session.readerPageSize;
  const current = changes.items.filter((item) => comparePositions(item.position, start) >= 0);
  // Only the requesting pane can trade newer rows for a saved page.
  const prepend =
    adjacent &&
    (page.requestedOlder ||
      page.turns.reduce((count, turn) => count + turn.items.length, 0) + changes.items.length - current.length <=
        limit);
  const items = prepend ? changes.items : current;
  const merged = mergeHistory(page.turns, { items, turns: changes.turns }, page.hasNewer && !prepend, false);
  if (merged === page.turns) return page;
  const turns = limitOutlineTurns(merged, limit, page.offEnd ? "oldest" : "newest");
  return {
    ...page,
    turns,
    requestedOlder: prepend ? undefined : page.requestedOlder,
    hasNewer: page.hasNewer || (page.offEnd && turns !== merged),
  };
}

// Saved rows precede the disk range. Page across them in memory until the
// next adjacent item belongs to the cache.
function savedOutlinePage(
  session: ReaderPage["session"],
  turns: TurnModel[],
  edge: ThreadItemPosition,
  forward: boolean,
) {
  const { oldest, readerPageSize } = session;
  if (!oldest || comparePositions(edge, oldest) > 0) return;
  const adjacent = turns.flatMap((turn) => {
    const items = turn.items.filter((item) =>
      forward
        ? comparePositions(item.position, edge) > 0 && comparePositions(item.position, oldest) < 0
        : comparePositions(item.position, edge) < 0,
    );
    return items.length ? [{ ...turn, items }] : [];
  });
  if (adjacent.length)
    return { turns: limitOutlineTurns(adjacent, readerPageSize, forward ? "oldest" : "newest"), more: true };
}

function useReaderWindow(
  tail: ThreadModel | undefined,
  localOldest: ThreadItemPosition | undefined,
  page: ReaderPage | undefined,
  publish: (page: ReaderPage) => void,
) {
  const turns = tail?.history?.turns;
  const fallback = historyFallback(tail?.servingFacts);
  // Clear or a refused write leaves a display boundary, but only the hub can fill the gap.
  const oldest = localOldest ?? (tail && hubOutlineGap(tail.ref, tail)?.session.oldest);
  const saved = useMemo(() => {
    if (!oldest || !turns || (localOldest && !fallback)) return;
    const { first } = outlineBounds(turns);
    if (comparePositions(first, oldest) < 0) return { first, turns, items: turns.flatMap((turn) => turn.items) };
  }, [fallback, localOldest, oldest, turns]);
  const visible = useMemo(() => {
    if (!turns) return;
    if (page) return mergeReaderChanges(page, saved ?? { items: turns.flatMap((turn) => turn.items), turns }, fallback);
    if (!saved || !oldest) return;
    // Leave the local page key on the live tail until this pane reaches the
    // oldest cached row. A saved prefix alone cannot bridge the missing rows.
    let newer = 0;
    for (const item of saved.items) {
      const order = comparePositions(item.position, oldest);
      if (order === 0) return;
      if (order > 0) newer++;
    }
    return { turns: limitOutlineTurns(turns, newer, "newest"), hasNewer: false };
  }, [turns, page, saved, oldest, fallback]);
  useLayoutEffect(() => {
    // An append must trim from the window this pane is reading, even if another pane fetched the prefix.
    if (!saved || !page || !visible || visible === page || !("session" in visible)) return;
    if (comparePositions(outlineBounds(visible.turns).first, outlineBounds(page.turns).first) < 0) publish(visible);
  }, [saved, page, visible, publish]);
  const displayed = useRef<ThreadModel | undefined>(undefined);
  const readerWindow = useMemo(() => {
    const hasNewer = visible?.hasNewer ?? false;
    const { first, last } = outlineBounds(visible?.turns ?? tail?.history?.turns ?? []);
    let model = tail;
    if (tail?.history && visible) {
      let overlay = tail.overlay ?? {};
      if (hasNewer) {
        // Only notices travel with recorded entries. A turn can straddle
        // both edges, so a matching turn alone cannot place the notice.
        overlay = Object.fromEntries(
          Object.entries(overlay).filter(
            ([, item]) =>
              item.kind === "notice" &&
              item.anchor &&
              first &&
              last &&
              comparePositions(first, item.anchor) < 0 &&
              item.anchor.entry <= last.entry,
          ),
        );
      }
      // The shared tail can lack a notice-bearing turn that this pane still
      // shows. Compare against the pane's display, keeping only exact matches
      // of the recorded turn and its overlays within the same image scope.
      const prior = displayed.current;
      const source =
        prior?.ref === tail.ref && prior.threadId === tail.threadId && prior.imageSessionId === tail.imageSessionId
          ? { ...tail, turns: prior.turns }
          : tail;
      model = withDisplay(source, { ...tail.history, turns: visible.turns }, overlay);
    }
    const start = localOldest && (saved?.first ?? localOldest);
    const localKey = first && start && comparePositions(start, first) < 0 ? `local:${positionKey(first)}` : undefined;
    return { model, hasNewer, first, last, localKey, saved };
  }, [tail, localOldest, visible, saved]);
  useLayoutEffect(() => {
    displayed.current = readerWindow.model;
  }, [readerWindow.model]);
  return readerWindow;
}

export function useTranscript(
  ref: string,
  reader: string | TranscriptReadView | null = ref,
  ownerDocument: Document = document,
): UseTranscriptResult {
  return useTranscriptInternal(ref, reader, ownerDocument);
}

export function useTranscriptReader(ref: string, reader: TranscriptReader): UseTranscriptResult {
  return useTranscriptInternal(ref, reader, document);
}

function useTranscriptInternal(
  ref: string,
  reader: string | TranscriptReadView | TranscriptReader | null,
  ownerDocument: Document,
): UseTranscriptResult {
  const typedReader = typeof reader === "object" && reader !== null && "membership" in reader ? reader : undefined;
  const standalone = typedReader?.membership === "standalone" ? typedReader : undefined;
  const view =
    typeof reader === "object" && reader !== null && !typedReader ? (reader as TranscriptReadView) : undefined;
  const viewId = typeof reader === "string" ? reader : (reader?.id ?? ref);
  const tail = useConversationModel(ref);
  const hubPageKey = useThreadsStore(() => olderTranscriptPageKey(ref));
  const readerSession = readerOutlineSession(ref);
  const session = readerSession?.paused ? undefined : readerSession;
  const [probe, setProbe] = useState<ReaderPage>();
  const forThisView = useCallback(
    (current?: ReaderPage) => (current?.session === readerSession && current?.viewId === viewId ? current : undefined),
    [readerSession, viewId],
  );
  const [page, setPage] = useState(() => {
    const saved = forThisView(view?.getReaderPage());
    // A background owner can commit edits while this reader is unmounted.
    if (!session || saved?.storedAuthority === session.storedAuthority) return saved;
  });
  // A write can trim the shared tail before this pane has asked for a page, or
  // while it replaces the page this pane held. Carry only the tail this view
  // last rendered with, never a later replacement.
  const displayed = useRef<{ viewId: string; turns: TurnModel[] } | undefined>(undefined);
  const previous = displayed.current;
  const trimmed =
    !page &&
    session &&
    previous?.viewId === viewId &&
    tail?.history &&
    session.tailTrims.get(previous.turns) === tail.history.turns
      ? holdPage(session, viewId, previous.turns, false, "fill")
      : undefined;
  const own = forThisView(page);
  // While storage refuses writes, the hub's older rows join the shared tail.
  // Once the tail reaches past this pane's page, it covers the whole page.
  const covered =
    own &&
    !session &&
    tail?.history &&
    comparePositions(outlineBounds(tail.history.turns).first, outlineBounds(own.turns).first) < 0
      ? holdPage(own.session, viewId, tail.history.turns, false)
      : undefined;
  const held = covered ?? own ?? trimmed;
  // A remount can precede the cache open. Keep the pane's range until hydration
  // and avoid consuming its capture against a tail that lacks the anchor.
  const [retained, setRetained] = useState(() => {
    if (held) return;
    const saved = view?.getReaderPage();
    // A live fill has no reading position to restore over a newer warm tail.
    if (saved?.offEnd || saved?.hasNewer || view?.getCapture()?.followingBottom === false) return saved;
  });
  // A reopened session has a new pane identity. The warm tail can start
  // after the saved anchor. Hold its first render for at most one bounded,
  // fenced cache read so the proportional fallback cannot consume it early.
  const [bookmark, setBookmark] = useState(() =>
    retained || held || !view || view.getCapture()?.followingBottom !== false ? undefined : view.getRange(),
  );
  const warm = tail?.history?.turns;
  const hasTail = !!tail;
  const missingPrefix =
    bookmark &&
    (!hasTail ||
      (session &&
        warm &&
        session.cacheKey === bookmark.cacheKey &&
        session.incarnation === bookmark.incarnation &&
        session.storedAuthority.epoch === bookmark.epoch &&
        comparePositions(bookmark.first, outlineBounds(warm).first) < 0));
  useLayoutEffect(() => {
    if (!bookmark) return;
    if (!missingPrefix) {
      setBookmark(undefined);
      return;
    }
    if (!session || !hasTail) return;
    let active = true;
    const before = { ...bookmark.last, sub: (bookmark.last.sub ?? 0) + 1 };
    void readLocalOutlinePage(session, { before }, 2 * session.readerPageSize)
      .catch(() => undefined)
      .then((result) => {
        if (!active) return;
        if (result?.turns.length) {
          const newest = threadsStore.getState().threads.get(session.ref)?.history?.turns;
          const { first, last } = outlineBounds(result.turns);
          if (
            first &&
            last &&
            comparePositions(first, bookmark.first) <= 0 &&
            comparePositions(last, bookmark.first) >= 0
          ) {
            const newer = newest && comparePositions(outlineBounds(newest).last, last) > 0;
            setPage(holdPage(session, viewId, result.turns, !!newer));
          }
        }
        setBookmark(undefined);
      });
    return () => {
      active = false;
    };
  }, [bookmark, missingPrefix, session, hasTail, viewId]);
  const restoring =
    retained?.session.ref === ref && retained.viewId === view?.id && (!tail || session) ? retained : undefined;
  useLayoutEffect(() => {
    displayed.current = !restoring && tail?.history ? { viewId, turns: tail.history.turns } : undefined;
    const next = covered ?? trimmed;
    if (next) setPage(next);
  }, [restoring, viewId, tail?.history, covered, trimmed]);
  useLayoutEffect(() => view?.setReaderPage(held ?? restoring), [view, held, restoring]);
  useLayoutEffect(() => {
    if (!restoring) {
      setRetained(undefined);
      return;
    }
    if (!session) return;
    let active = true;
    void restoreOutlinePage(restoring.session, session, restoring.turns, restoring.oldestCached)
      .catch(() => undefined)
      .then((turns) => {
        if (!active) return;
        if (turns) {
          // The live tail may have rolled past the whole retained page.
          const tail = threadsStore.getState().threads.get(session.ref)?.history?.turns;
          const last = outlineBounds(turns).last;
          const newest = tail && outlineBounds(tail).last;
          const hasNewer = restoring.hasNewer || (!!newest && comparePositions(newest, last) > 0);
          setPage({
            ...restoring,
            session,
            storedAuthority: session.storedAuthority,
            oldestCached: session.oldest,
            turns,
            hasNewer,
          });
        }
        setRetained(undefined);
      });
    return () => {
      active = false;
    };
  }, [restoring, session]);
  const searching = forThisView(probe);
  const holdsRows = !!held || !!searching;
  useLayoutEffect(() => {
    if (!readerSession || !holdsRows) return;
    const update = (changes?: { items: ItemModel[]; turns: TurnModel[] }) => {
      const merge = (current: ReaderPage | undefined) => {
        if (current?.session !== readerSession || !changes) return undefined;
        return mergeReaderChanges(current, changes);
      };
      setPage(merge);
      setProbe(merge);
    };
    readerSession.readers.add(update);
    return () => {
      readerSession.readers.delete(update);
    };
  }, [readerSession, holdsRows]);
  const display = useReaderWindow(restoring || missingPrefix ? undefined : tail, session?.oldest, held, setPage);
  const probeWindow = useReaderWindow(searching && tail, session?.oldest, searching, setProbe);
  const search = searching ? probeWindow : display;
  const { model, hasNewer, first, last, localKey } = display;
  useLayoutEffect(() => {
    if (view && session && first && last) {
      view.setRange({
        cacheKey: session.cacheKey,
        incarnation: session.incarnation,
        epoch: session.storedAuthority.epoch,
        first,
        last,
      });
    }
  }, [view, session, first, last]);
  const tailTurns = model?.history?.turns;
  const olderPageKey = localKey ?? hubPageKey;
  const { state: connection } = useConnectionStore();
  const binding = model?.instanceId ?? model?.threadId;
  const [entry, setEntry] = useState(() => {
    const retained = pagingByRef.get(ref);
    return matchesBinding(retained, binding) ? retained : createPaging(ref, binding);
  });
  const [readerActive, setReaderActive] = useState(false);
  // What the last render published. The activation effect re-runs whenever the
  // owning document changes - a pane moved between windows rebinds without a
  // visibility event in either document - and it must start from that value:
  // seeding the effect's own tracker with "inactive" makes a hidden replacement
  // document agree with it while the pane still reports an active reader.
  const publishedActiveRef = useRef(false);
  // Only committed readers can install or bind shared demand. A suspended
  // first render must not retire a waiting reader's unknown binding.
  useLayoutEffect(() => {
    const retained = pagingByRef.get(ref);
    let selected: TranscriptPaging;
    if (matchesBinding(retained, binding)) selected = retained;
    else selected = entry.ref === ref && matchesBinding(entry, binding) ? entry : createPaging(ref, binding);
    if (retained && retained !== selected) {
      for (const id of retained.paneConsumers.keys()) {
        retained.paging.cancel(id);
        forgetConsumer(retained, id);
      }
    }
    if (binding !== undefined) selected.binding = binding;
    pagingByRef.set(ref, selected);
    if (!standalone) adoptRemovedConsumers(selected, viewId, view);
    if (selected !== entry) setEntry(selected);
  }, [entry, ref, binding, viewId, view, standalone]);
  const paging = entry.paging;
  const state = useSyncExternalStore(paging.subscribe, paging.getSnapshot);
  // Wait for hydration when a pane returns before resuming its demand.
  const online = connection === "ready";
  const ready = reader !== null && model !== undefined && (online || !!session);
  const findConsumer = `${viewId}:find`;
  const probing = !!searching;
  useLayoutEffect(() => {
    if (!session || !tail?.history || !tail.olderCursor || state.loading || !state.pending) return;
    const page = session.prefetchedOlder.get(tail.olderCursor);
    if (!page?.requested) return;
    // Keep the durable cursor for retry. A hub response borders the requesting
    // window, which can be many pages away from another pane's live tail.
    const history = tail.history;
    const prepend = (current?: ReaderPage) => {
      const held = forThisView(current);
      const base = held ? { ...tail, history: { ...history, turns: held.turns } } : tail;
      const merged = mergeOlderItemPage(base, page.response).history?.turns;
      if (!merged || merged === base.history?.turns) return current;
      // A refused write leaves the same demand pending. Its retry must not
      // turn an automatic fill into a request to drop the live ending.
      const requestedOlder = held?.requestedOlder ?? "older";
      return { ...holdPage(session, viewId, merged, !!held?.hasNewer, requestedOlder), requestedOlder };
    };
    if (paging.hasDemand(viewId) || (!probing && paging.hasDemand(findConsumer))) setPage(prepend);
    if (probing && paging.hasDemand(findConsumer)) setProbe(prepend);
  }, [session, tail, state, forThisView, paging, viewId, findConsumer, probing]);
  useLayoutEffect(() => {
    view?.setReadable(true);
    return () => view?.setReadable(false);
  }, [view]);
  useEffect(() => {
    if (!ready) {
      publishedActiveRef.current = false;
      setReaderActive(false);
      return;
    }
    if (pagingByRef.get(ref) === undefined) {
      // A remount above this hook can let the outgoing reader's store
      // subscription retire the idle entry between the layout install and this
      // effect. Nobody else owns the ref then, so restore this committed entry
      // rather than leaving the reinstalled demand unserved forever.
      if (!matchesBinding(entry, binding)) return;
      pagingByRef.set(ref, entry);
    } else if (pagingByRef.get(ref) !== entry) return;
    let release: (() => void) | undefined;
    let active = publishedActiveRef.current;
    const sync = () => {
      const inactive =
        ownerDocument.visibilityState === "hidden" ||
        (view && !view.readable) ||
        (typedReader && !typedReader.readable);
      if (inactive) {
        release?.();
        release = undefined;
      } else if (online && !release) {
        const releaseReader = paging.activate(viewId);
        const releaseFind = paging.activate(findConsumer);
        release = () => {
          releaseReader();
          releaseFind();
        };
      }
      const next = !inactive;
      if (next !== active) {
        active = next;
        publishedActiveRef.current = next;
        setReaderActive(next);
      }
    };
    sync();
    const unsubscribe = (typedReader ?? view)?.subscribe(sync);
    ownerDocument.addEventListener("visibilitychange", sync);
    return () => {
      ownerDocument.removeEventListener("visibilitychange", sync);
      unsubscribe?.();
      release?.();
    };
  }, [paging, ready, online, ref, entry, binding, viewId, findConsumer, view, typedReader, ownerDocument]);

  useEffect(() => {
    if (!standalone) return;
    return () => {
      const selected = pagingByRef.get(ref);
      if (!selected) return;
      selected.paging.cancel(viewId);
      forgetConsumer(selected, viewId);
    };
  }, [standalone, ref, viewId]);

  // A layout commit can adopt another pane's owner before the state update
  // renders. Automatic effects must already route to the committed ref.
  const committedEntry = useCallback(() => pagingByRef.get(ref) ?? entry, [ref, entry]);
  // The pane and Find can be reading from different positions or in opposite directions.
  const pending = useRef(new Map<string, Promise<void>>());
  const firstVisible = useRef<{ position: ThreadItemPosition; measuredEnd: boolean } | null>(null);
  const [reading, setReading] = useState(false);
  const [failure, setLocalFailure] = useState<{ id: string; key: string; error: unknown }>();
  const localFailure = failure?.key === localKey ? failure : undefined;
  const newerKey = session && hasNewer && last ? `newer:${positionKey(last)}` : undefined;
  const newerFailure = failure?.key === newerKey ? failure : undefined;
  useLayoutEffect(() => {
    setLocalFailure(undefined);
    setPage(forThisView);
    setProbe(forThisView);
  }, [forThisView]);
  useLayoutEffect(() => {
    setReading(false);
    if (!session || !readerActive) return;
    const demand = pending.current;
    return () => {
      demand.delete(viewId);
      demand.delete(findConsumer);
    };
  }, [session, viewId, findConsumer, readerActive]);
  const cancelLocal = useCallback((id: string) => {
    if (pending.current.delete(id)) setReading(pending.current.size > 0);
  }, []);
  const readPage = useCallback(
    (id: string, direction: "older" | "newer" | "fill" = "older", sweep = false) => {
      const forward = direction === "newer";
      const fill = direction === "fill";
      const { model, first, last, localKey, hasNewer, saved } = sweep ? search : display;
      if (!session || !first || !last) return;
      const limit = 2 * session.readerPageSize;
      let pageSize = session.readerPageSize;
      if (fill && model?.history) {
        // A short port is also at its measured end. Dropping the tail would
        // immediately page forward and expose the same older boundary again.
        const count = model.history.turns.reduce((sum, turn) => sum + turn.items.length, 0);
        if (hasNewer || count >= limit) return Promise.resolve();
        pageSize = Math.min(pageSize, limit - count);
      }
      const publish = sweep ? setProbe : setPage;
      if (!forward && !localKey) {
        // Publishing a new window rearms search, even before a reply arrives.
        if (hubPageKey && model?.history && (sweep ? searching : held)?.requestedOlder !== direction) {
          publish({
            ...holdPage(session, viewId, model.history.turns, hasNewer, direction),
            requestedOlder: direction,
          });
        }
        return;
      }
      if (!readerActive) return Promise.resolve();
      const active = pending.current.get(id);
      if (active) return active;
      if (sweep && !searching && held) setProbe(held);
      const key = sweep ? undefined : forward ? newerKey : localKey;
      if (key) setLocalFailure(undefined);
      setReading(true);
      const adjacent = saved && savedOutlinePage(session, saved.turns, forward ? last : first, forward);
      const request = (
        adjacent
          ? Promise.resolve(adjacent)
          : readLocalOutlinePage(session, forward ? { after: last } : { before: first }, pageSize)
      )
        .then((result) => {
          const history = model?.history;
          if (pending.current.get(id) !== request) return;
          // The disk copy can pause before a render retires its page key.
          if (!result && !forward && session.paused) {
            const entry = committedEntry();
            const paging = id === viewId ? rememberConsumer(entry, viewId, view, standalone) : entry.paging;
            return paging.request(id);
          }
          if (!result || !history) return;
          const anchor = forward && !sweep ? firstVisible.current : undefined;
          publish((current) => {
            // Live edits can reach the held rows while the adjacent range is reading.
            const held = forThisView(current);
            const latest = held && saved ? mergeReaderChanges(held, saved, true) : held;
            const base = latest ? { ...model, history: { ...history, turns: latest.turns } } : model;
            let incoming = result.turns;
            if (anchor) {
              // Keep the reading line unless hidden rows already fill both
              // chunks from there and the reader has nowhere left to scroll.
              const retained = (latest?.turns ?? history.turns).reduce(
                (count, turn) =>
                  count + turn.items.filter((item) => comparePositions(item.position, anchor.position) >= 0).length,
                0,
              );
              if (retained < limit || !anchor.measuredEnd)
                incoming = limitOutlineTurns(incoming, limit - retained, "oldest");
            }
            const merged = mergeTranscriptReaderWindow(base, incoming).history?.turns;
            if (!merged) return current;
            const newer = forward ? result.more || incoming !== result.turns : (latest?.hasNewer ?? hasNewer);
            return holdPage(session, viewId, merged, newer, direction);
          });
        })
        .catch((error) => {
          if (key && pending.current.get(id) === request) setLocalFailure({ id, key, error });
          throw error;
        })
        .finally(() => {
          if (pending.current.get(id) === request) cancelLocal(id);
        });
      pending.current.set(id, request);
      return request;
    },
    [
      session,
      readerActive,
      viewId,
      view,
      standalone,
      committedEntry,
      search,
      display,
      searching,
      held,
      forThisView,
      cancelLocal,
      newerKey,
      hubPageKey,
    ],
  );
  const loadOlder = useCallback(
    (reason?: ReaderPage["requestedOlder"]) =>
      reader === null || view?.alive === false || typedReader?.alive === false || localFailure
        ? Promise.resolve()
        : (readPage(viewId, reason) ?? rememberConsumer(committedEntry(), viewId, view, standalone).request(viewId)),
    [committedEntry, viewId, view, reader, standalone, typedReader, readPage, localFailure],
  );
  const cancelOlder = useCallback(() => {
    cancelLocal(viewId);
    const selected = committedEntry();
    selected.paging.cancel(viewId);
    forgetConsumer(selected, viewId);
    if (!standalone) cancelRemovedConsumers(selected, ref);
  }, [committedEntry, viewId, ref, standalone, cancelLocal]);
  const findOlder = useCallback(() => {
    if (reader === null || view?.alive === false || typedReader?.alive === false) return;
    void (readPage(findConsumer) ?? committedEntry().paging.request(findConsumer)).catch(() => {});
  }, [committedEntry, findConsumer, reader, view, typedReader, readPage]);
  const cancelFindOlder = useCallback(() => {
    setProbe(undefined);
    setLocalFailure((failure) => (failure?.id === findConsumer ? undefined : failure));
    cancelLocal(findConsumer);
    committedEntry().paging.cancel(findConsumer);
  }, [committedEntry, findConsumer, cancelLocal]);
  const olderFailure = localFailure ?? (state.error === null ? undefined : state);
  const loadNewer = () => {
    void readPage(viewId, "newer")?.catch(() => {});
  };
  return {
    model,
    tail,
    hasNewer,
    newerFailure: newerFailure && {
      error: sessionActionError("Couldn't load newer turns", newerFailure.error),
      retry: loadNewer,
    },
    returnToLive:
      held === undefined
        ? undefined
        : () => {
            cancelLocal(viewId);
            setPage(undefined);
          },
    onVisiblePosition:
      session && tailTurns
        ? (visibleStart, visibleEnd, measuredEnd = false) => {
            const previousStart = firstVisible.current?.position;
            firstVisible.current = visibleStart ? { position: visibleStart, measuredEnd } : null;
            // Keep the first viewport even if a single live batch rolls past
            // the entire shared tail before the reader asks for another page.
            const offEnd = visibleStart !== undefined;
            if (offEnd !== (held?.offEnd ?? false)) {
              setPage(held ? { ...held, offEnd } : holdPage(session, viewId, tailTurns, false));
            }
            // A prepend can move the midpoint behind a stationary reader.
            // At the measured end, hidden rows can advance only the boundary.
            const crossedMidpoint =
              visibleEnd !== undefined &&
              (!previousStart || (visibleStart && comparePositions(visibleStart, previousStart) > 0)) &&
              !shouldPrefetchOlderOutline({
                oldest: first,
                newest: last,
                firstVisible: visibleEnd,
                outlineComplete: false,
              });
            if (hasNewer && !newerFailure && (measuredEnd || crossedMidpoint)) loadNewer();
          }
        : undefined,
    olderPageKey,
    hasOlder: olderPageKey != null,
    readerActive,
    loadOlder,
    cancelOlder,
    loadingOlder: localKey ? reading : state.loading || (state.pending && state.error === null),
    olderReadInFlight: localKey ? reading : state.loading,
    loadOlderReportingError: (reason) => {
      if (reader === null || view?.alive === false || typedReader?.alive === false) return;
      const local = readPage(viewId, reason);
      if (local) {
        void local.catch(() => {});
        return;
      }
      const owner = rememberConsumer(committedEntry(), viewId, view, standalone);
      // Geometry can repeat quiet demand; only the error row's explicit Retry
      // should bypass pacing after a rejected read.
      const request = owner.getSnapshot().error === null ? owner.request : owner.retryNow;
      void request(viewId).catch(() => {});
    },
    olderError: olderFailure ? sessionActionError("Couldn't load older turns", olderFailure.error) : null,
    olderRetryRequired: !!localFailure,
    olderPermanent: state.permanent,
    findOlder,
    cancelFindOlder,
    findWindow: session && {
      model: searching && search.model,
      olderPageKey: search.localKey ?? hubPageKey,
      hasNewer: search.hasNewer,
      step(direction) {
        if (!readerActive) return;
        const local = readPage(findConsumer, direction, true);
        if (local) return local;
        if (direction === "older") {
          if (!searching && !hubPageKey && tailTurns) setProbe(held ?? holdPage(session, viewId, tailTurns, hasNewer));
          void committedEntry()
            .paging.request(findConsumer)
            .catch(() => {});
        }
      },
      land() {
        if (searching) setPage(searching);
        setProbe(undefined);
      },
    },
  };
}
