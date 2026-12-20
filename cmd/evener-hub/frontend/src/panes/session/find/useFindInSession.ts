// Find in the session: the words being looked for, the entries that hold
// them, the one the reader is on, and the search into older history.
//
// Find searches what is loaded and never answers "no matches" for the session
// until history is known to end. Stepping older past the oldest loaded match
// asks the shared paging owner for older pages, as Find's own consumer, until
// a match appears or the start of history is confirmed; a failed or
// disconnected read leaves the search waiting, and it resumes on its own.
// Closing Find, or changing the words, withdraws only that demand.
//
// The transcript's scroll owner moves the reader (jumpToRow); Find only names
// the row and then settles the entry into view inside it.
import {
  ACTIONS,
  findNeedle,
  type ItemModel,
  projectThread,
  scopedDisclosureId,
  type ThreadHistoryItemsFetchResponse,
  type ThreadItemPosition,
  type TranscriptDisplayConfigV1,
  wireItemToModel,
} from "@evener/appwire-client";
import { type RefObject, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { createKeybindingDispatcher } from "../../../keybindings/dispatcher";
import { installKeybindings } from "../../../shell/installKeybindings";
import { paletteStore } from "../../../shell/palette/paletteController";
import { BODY_HYDRATOR_MAX_BATCH, type BodyHydrator } from "../../../stores/bodyHydrator";
import { positionKey, type TranscriptCachePort } from "../../../stores/transcriptCachePort";
import type { VirtualListHandle } from "../../../widgets";
import {
  isDisclosureOpenExplicitly,
  isDisclosureOpenNow,
  setDisclosureOpen,
} from "../../../widgets/disclosure/disclosureStore";
import { mermaidRenderVersion, subscribeMermaidRender } from "../../../widgets/mermaid/renderState";
import { requestComposerFocus } from "../composer/composerFocus";
import { useBodyHydratorRevision } from "../transcript/bodyHydration";
import type { TranscriptBodyRow } from "../transcript/TranscriptBody";
import { itemScopeKey } from "../transcript/tools/subagentModuleStore";
import { transcriptRowsForProjection } from "../transcript/transcriptRows";
import type { UseTranscriptResult } from "../transcript/useTranscript";
import {
  bodyAnswersFor,
  entrySearchOrder,
  type FindHit,
  findHits,
  indexOfMatch,
  isOverlay,
  type UnsearchedBodyItem,
  unsearchedBodyItems,
} from "./findHits";
import { landingScrollTop, markTranscript } from "./findMarks";
import { consumeFindRequest, useFindRequest } from "./findRequest";
import { revealForFind } from "./findReveal";
import { useOlderSearchDemand } from "./useOlderSearchDemand";

/** How the search stands, for the bar to say:
 *  - idle: no words yet.
 *  - matches: the reader is among `count` loaded matches.
 *  - unsearched: nothing loaded matches, and older history has not been read.
 *  - searching: older history is being read (including paced retries).
 *  - incomplete: older history cannot be read; `error` explains.
 *  - none: history is fully loaded and holds no match. */
export type FindStatus = "idle" | "matches" | "unsearched" | "searching" | "incomplete" | "none";

export interface FindView {
  query: string;
  status: FindStatus;
  /** 1-based from the newest match, 0 when the reader is on none. */
  position: number;
  count: number;
  /** Older history exists that this search has not read. */
  moreHistory: boolean;
  error: string | null;
  canStepOlder: boolean;
  canStepNewer: boolean;
  /** Bumps whenever the bar should take focus and select its words. */
  focusEpoch: number;
  setQuery(query: string): void;
  step(direction: 1 | -1): void;
  close(): void;
}

interface FindInSessionOptions {
  ref: string;
  /** The seat's pane id: the request address and the composer focus target. */
  paneId: string;
  rows: readonly TranscriptBodyRow[];
  /** What the rows show, so a thought the view hides is not counted. */
  config: TranscriptDisplayConfigV1;
  /** The session's working directory, which a tool call's summary reads at. */
  cwd?: string;
  /** The transcript view the rows' disclosures belong to. */
  disclosureScope: string;
  listRef: RefObject<VirtualListHandle | null>;
  ownerDocument: Document;
  jumpToRow(index: number): void;
  holdPosition(): void;
  /** Gives back the place a landing held, once no match is current. */
  releaseHold(): void;
  markGesture(readerIntent?: boolean, beforeOffset?: number): void;
  /** null is the confirmed start of history; undefined is "not known yet". */
  olderPageKey: string | null | undefined;
  /** A page is being read, or a retry is waiting its turn. */
  olderLoading: boolean;
  olderError: string | null;
  olderPermanent: boolean;
  findOlder(): void;
  findWindow?: UseTranscriptResult["findWindow"];
  returnToLive?: UseTranscriptResult["returnToLive"];
  cancelFindOlder(): void;
  /** Whether this conversation is the one the keyboard is in. */
  ownsKeyboard(): boolean;
  /** Whether the loaded window holds this source item, shown or not. */
  itemLoaded(itemId: string): boolean;
  /** Whether the transcript subtree is mounted. A dormant conversation shows
   * an empty-state surface in its place, so rows can exist with no scroll port
   * to mark or observe; the port appears when this turns true. */
  transcriptMounted: boolean;
  /** The session's resident bodies, layered over outline rows. */
  hydrator?: BodyHydrator;
  /** The shared transcript cache, read before the items endpoint. */
  cachePort?: TranscriptCachePort;
  hubScope?: string;
  cacheKey?: string;
  incarnation?: string;
  /** A bounded items read for bodies no layer holds. */
  itemsFetch?: (positions: readonly ThreadItemPosition[]) => Promise<ThreadHistoryItemsFetchResponse>;
}

interface FindState {
  ref: string;
  query: string;
  /** The current match: its entry's display key, and the source item that
   * says which message it is. A palette handoff knows the item before the
   * destination reader has loaded the row that gives it a display key. */
  key: string | null;
  item: string | null;
  round: string | null;
  /** What older history is being read for, if anything: the next match
   * older than the current one, or the current match itself after a refresh
   * or resync dropped the page that held it. */
  seek: null | "older" | "newer" | "restore";
  /** A sweep stopped on a body no layer could produce: the search has an
   * unread body it cannot answer for. */
  incomplete?: boolean;
  exhaustedBefore?: string;
}

// How long after a step Find may still settle the entry into view. A fold
// opening and the row's first measurement land within a few frames; past
// this, a remount of the same entry is the reader scrolling, not the step.
const SETTLE_WINDOW_MS = 1500;
// How long a row jump gets to render its row before Find asks again.
const JUMP_RETRY_MS = 150;
// By node type, not class: a popped-out session's elements belong to another
// window and are not instances of this window's classes.
function isElement(target: unknown): target is Element {
  return target !== null && typeof target === "object" && (target as Node).nodeType === 1;
}

function isFocusable(target: unknown): target is HTMLElement {
  return isElement(target) && typeof (target as HTMLElement).focus === "function";
}

const NO_MATCH = { key: null, item: null, round: null } as const;

const popoutDispatchers = new WeakMap<Window, { users: number; detach: () => void }>();

function attachPopoutDispatcher(view: Window): () => void {
  let attached = popoutDispatchers.get(view);
  if (!attached) {
    const dispatcher = createKeybindingDispatcher({
      isModalOpen: (event) =>
        paletteStore.getState().open ||
        (isElement(event.target) && event.target.closest('[aria-modal="true"]') !== null),
    });
    const onKeyDown = (event: KeyboardEvent) => dispatcher.handleKeyDown(event);
    view.addEventListener("keydown", onKeyDown);
    attached = {
      users: 0,
      detach: () => {
        view.removeEventListener("keydown", onKeyDown);
        dispatcher.dispose();
      },
    };
    popoutDispatchers.set(view, attached);
  }
  attached.users += 1;
  return () => {
    attached.users -= 1;
    if (attached.users === 0) {
      attached.detach();
      popoutDispatchers.delete(view);
    }
  };
}

function matchOf(hit: FindHit | undefined): Pick<FindState, "key" | "item" | "round"> {
  return hit === undefined ? NO_MATCH : { key: hit.key, item: hit.itemId, round: hit.roundId ?? null };
}

// What hides a hit's words, as one comparable value: a hit can open more than
// one disclosure (a steer with several matching cards, or a card whose words
// sit inside its raw frame), and the landing reruns only when the list changes.
function opensKey(hit: FindHit): string {
  return hit.opens?.join("\u0000") ?? "";
}

export function useFindInSession({
  ref,
  paneId,
  rows,
  config,
  cwd,
  disclosureScope,
  listRef,
  ownerDocument,
  jumpToRow,
  holdPosition,
  releaseHold,
  markGesture,
  olderPageKey,
  olderLoading,
  olderError,
  olderPermanent,
  findOlder,
  findWindow,
  returnToLive,
  cancelFindOlder,
  ownsKeyboard,
  itemLoaded,
  transcriptMounted,
  hydrator,
  cachePort,
  hubScope,
  cacheKey,
  incarnation,
  itemsFetch,
}: FindInSessionOptions): {
  view: FindView | null;
  open(): void;
  /** The reader left history for the live end: a search into older history
   * stops and no match is current, so neither a late match nor a refresh can
   * pull them back. Find stays open on its words. */
  leaveHistory(): void;
} {
  const [state, setState] = useState<FindState | null>(null);
  const find = state?.ref === ref ? state : null;
  const isOpen = find !== null;
  const [focusEpoch, setFocusEpoch] = useState(0);
  // Bumps when a caller names a match to land on, so landing on the match
  // that is already current still jumps.
  const [jumpEpoch, setJumpEpoch] = useState(0);
  const returnFocus = useRef<Element | null>(null);

  const query = find?.query ?? "";
  const needle = findNeedle(query);
  // A body arriving in the hydrator changes what the loaded rows can match,
  // so the search re-runs on the same signal the transcript re-renders on.
  const hydratorRevision = useBodyHydratorRevision(hydrator);
  // Bodies this search read transiently. They are searchable while the words
  // stay the same, but only a landed match is adopted into the hydrator.
  const swept = useRef(new Map<string, ItemModel>());
  // The version at which a scanned body answered no match. The outline's
  // stripped text cannot answer for the body it left out, so a row whose scan
  // found nothing is skipped until a newer version or another transcript key
  // makes it a different recording.
  const scannedNoMatch = useRef(new Map<string, { version?: number; transcriptKey?: string }>());
  const [sweptVersion, setSweptVersion] = useState(0);
  // biome-ignore lint/correctness/useExhaustiveDependencies: sweptVersion and hydratorRevision invalidate the lookup when a body arrives; the bodies themselves are read imperatively
  const bodyFor = useCallback(
    (item: ItemModel): ItemModel | undefined => hydrator?.bodyFor(item) ?? swept.current.get(item.id),
    [hydrator, hydratorRevision, sweptVersion],
  );
  const scannedFor = useCallback((item: ItemModel): boolean => {
    const scanned = scannedNoMatch.current.get(item.id);
    if (scanned === undefined || scanned.version !== item.version) return false;
    return (
      scanned.transcriptKey === undefined ||
      item.transcriptKey === undefined ||
      scanned.transcriptKey === item.transcriptKey
    );
  }, []);
  // A diagram renders asynchronously: one can fail while Find is open, which
  // puts its source on screen and must add matches without the query or the
  // rows changing. The counter re-runs the search below when that happens.
  const [renderVersion, setRenderVersion] = useState(0);
  useEffect(() => subscribeMermaidRender(() => setRenderVersion(mermaidRenderVersion())), []);
  // Rows re-project on every streamed token, usually without changing the
  // matches; keeping the same array then keeps the marks and the step from
  // being redone for nothing.
  const lastHits = useRef<FindHit[]>([]);
  const hits = useMemo(() => {
    const next = isOpen
      ? findHits(rows, query, {
          config,
          version: renderVersion,
          sessionRef: ref,
          cwd,
          bodyFor,
          scannedFor,
        })
      : [];
    const previous = lastHits.current;
    const same =
      next.length === previous.length &&
      next.every((hit, index) => {
        const before = previous[index];
        return (
          before !== undefined &&
          before.key === hit.key &&
          before.itemId === hit.itemId &&
          before.rowIndex === hit.rowIndex &&
          opensKey(before) === opensKey(hit) &&
          before.opensIgnoreBaseline === hit.opensIgnoreBaseline &&
          (before.opensSession ?? []).join("\0") === (hit.opensSession ?? []).join("\0")
        );
      });
    if (!same) lastHits.current = next;
    return lastHits.current;
  }, [isOpen, rows, query, renderVersion, config, ref, cwd, bodyFor, scannedFor]);
  const currentIndex =
    find == null || find.item === null
      ? -1
      : indexOfMatch(hits, { key: find.key, itemId: find.item, roundId: find.round });
  const current = currentIndex < 0 ? null : (hits[currentIndex] ?? null);
  const historyEnded = olderPageKey === null || (olderPageKey !== undefined && find?.exhaustedBefore === olderPageKey);
  const sweepRows = useMemo(
    () => (findWindow?.model ? transcriptRowsForProjection(projectThread(findWindow.model, config)) : rows),
    [findWindow?.model, config, rows],
  );
  const sweepRowsRef = useRef(sweepRows);
  sweepRowsRef.current = sweepRows;
  // The bodies the loaded outline still holds unread. Nothing here is fetched
  // while the reader types: this only says how much of the answer is unread.
  const pendingBodies = useMemo(
    () => (isOpen && needle !== "" ? unsearchedBodyItems(rows, config, bodyFor, scannedFor) : []),
    [isOpen, needle, rows, config, bodyFor, scannedFor],
  );
  const needsOrder = hits.length > 0 && pendingBodies.length > 0;
  const searchOrder = useMemo(() => (needsOrder ? entrySearchOrder(rows) : undefined), [needsOrder, rows]);
  const currentOrder = current === null ? undefined : searchOrder?.get(current.itemId);
  // Bumped whenever the search's causes change: a late read from the previous
  // words or a closed bar is discarded instead of landing.
  const sweepEpoch = useRef(0);
  const sweeping = useRef(false);
  /** Set while the sweep waits for older history, so the page's arrival
   * restarts the sweep before any hit on it can be landed on. */
  const sweepWaiting = useRef<"older" | "newer" | null>(null);
  const findPin = useRef<{ hydrator: BodyHydrator; key: string } | null>(null);

  const unpinFindBody = useCallback(() => {
    const previous = findPin.current;
    findPin.current = null;
    previous?.hydrator.unpin("find", previous.key);
  }, []);

  const pinFindBody = useCallback(
    (body: ItemModel) => {
      if (hydrator === undefined || body.transcriptKey === undefined) {
        unpinFindBody();
        return;
      }
      const previous = findPin.current;
      if (previous !== null && previous.hydrator === hydrator && previous.key !== body.transcriptKey) {
        previous.hydrator.unpin("find", previous.key);
      }
      hydrator.remember([body]);
      hydrator.pin("find", body.transcriptKey);
      findPin.current = { hydrator, key: body.transcriptKey };
    },
    [hydrator, unpinFindBody],
  );

  // The demand is read through a ref so a cancel does not depend on the
  // paging callback's identity, which changes as pages commit.
  const cancelFindOlderRef = useRef(cancelFindOlder);
  cancelFindOlderRef.current = cancelFindOlder;

  const cancelSweep = useCallback(() => {
    sweepEpoch.current += 1;
    sweeping.current = false;
    sweepWaiting.current = null;
    unpinFindBody();
    cancelFindOlderRef.current();
    swept.current.clear();
    scannedNoMatch.current.clear();
    setSweptVersion((version) => version + 1);
  }, [unpinFindBody]);

  const rowsRef = useRef(rows);
  rowsRef.current = rows;

  const openWith = useCallback(
    (request?: { query?: string; itemId?: string }) => {
      // The reader's window, not the module's: a popout is its own document,
      // and a dormant session has no scroll element to resolve it from.
      const active = (listRef.current?.getScrollElement()?.ownerDocument ?? ownerDocument).activeElement;
      if (active !== null && active.closest("[data-find-bar]") === null) returnFocus.current = active;
      setFocusEpoch((epoch) => epoch + 1);
      if (request?.query !== undefined) {
        // A handoff for different words owns the selection: the sweep for the
        // previous words must not land after it.
        cancelSweep();
        setJumpEpoch((epoch) => epoch + 1);
      }
      setState((previous) => {
        const kept = previous?.ref === ref ? previous : null;
        if (request?.query === undefined) return kept ?? { ref, query: "", ...NO_MATCH, seek: null };
        const found = findHits(rowsRef.current, request.query, {
          config,
          sessionRef: ref,
          cwd,
          bodyFor,
          scannedFor,
        });
        const picked = found.find((hit) => hit.itemId === request.itemId);
        if (!picked && request.itemId && !isOverlay(request.itemId) && !itemLoaded(request.itemId)) {
          return { ref, query: request.query, key: null, item: request.itemId, round: null, seek: "restore" };
        }
        return { ref, query: request.query, ...matchOf(picked ?? found.at(-1)), seek: null };
      });
    },
    [ref, listRef, ownerDocument, config, cwd, bodyFor, scannedFor, cancelSweep, itemLoaded],
  );
  const open = useCallback(() => openWith(), [openWith]);

  const request = useFindRequest(ref, paneId);
  useEffect(() => {
    if (!request) return;
    // The palette searches back from the live tail. Start an off-window
    // restore there too, so it can reach matches newer than this reader.
    if (request.itemId && findWindow?.hasNewer && !itemLoaded(request.itemId)) returnToLive?.();
    openWith(request);
    consumeFindRequest(ref);
  }, [request, findWindow?.hasNewer, itemLoaded, returnToLive, openWith, ref]);

  const close = useCallback(() => {
    cancelSweep();
    hydrator?.releaseFetchHold();
    setState(null);
    const target = returnFocus.current;
    returnFocus.current = null;
    // A popout is its own document, and an element there is `isConnected`
    // within it: focusing a target captured from the opener's document would
    // move the reader's focus into a different window. The restore stays in
    // the window the reader is in.
    if (isFocusable(target) && target.isConnected && target.ownerDocument === ownerDocument) target.focus();
    else requestComposerFocus(ref, paneId);
  }, [ref, paneId, ownerDocument, cancelSweep, hydrator]);

  const setQuery = useCallback(
    (next: string) => {
      // New words make the old sweep's answer meaningless: its reads stop and
      // the bodies it scanned are released.
      cancelSweep();
      // Typing lands on the newest loaded match, as the reader is usually at
      // the end. It never reads older history by itself: each keystroke of a
      // longer word would otherwise page the whole session for a prefix.
      const found = findHits(rowsRef.current, next, { config, sessionRef: ref, cwd, bodyFor, scannedFor });
      const newest = found.at(-1);
      // Typing is never a reader demand for a body, including words that match
      // nothing loaded: the hold stays until an explicit step, a transcript
      // gesture, or closing Find releases it.
      hydrator?.holdFetches();
      setState({ ref, query: next, ...matchOf(newest), seek: null });
    },
    [ref, config, cwd, bodyFor, scannedFor, cancelSweep, hydrator],
  );

  // --- Phase 2: reading outline bodies on an explicit step ---
  //
  // Typing never reads a body. A step (-1 older, +1 newer) sweeps the unread
  // bodies between the reader's match and the next one that holds the words,
  // in reading order, and lands on the first body that matches. A body is read
  // through the cache first and the items endpoint second, in reading order,
  // and is kept only for this search: the transcript's resident bodies are the
  // reader's, and the one match Find lands on is the only body it adopts.
  const configRef = useRef(config);
  configRef.current = config;
  const cwdRef = useRef(cwd);
  cwdRef.current = cwd;
  const renderVersionRef = useRef(renderVersion);
  renderVersionRef.current = renderVersion;
  const queryRef = useRef(query);
  queryRef.current = query;
  const stateRef = useRef<FindState | null>(find);
  stateRef.current = find;

  interface BodyRead {
    readonly bodies: Map<string, ItemModel>;
    /** The candidates no layer could produce, in reading order. A body Find
     * could not read stops the sweep rather than being skipped over. */
    readonly unreadable: Set<string>;
  }

  // Reads candidate bodies in reading order: the cache first for the whole
  // batch, then one items read whose continuation is followed in the order
  // the endpoint names.
  const readBodies = useCallback(
    async (candidates: readonly UnsearchedBodyItem[]): Promise<BodyRead | null> => {
      const run = sweepEpoch.current;
      const bodies = new Map<string, ItemModel>();
      const unreadable = new Set<string>();
      const byKey = new Map<string, ItemModel>();
      const byPosition = new Map<string, ItemModel>();
      const wanted = candidates.filter((candidate) => candidate.item.position !== undefined);
      for (const candidate of candidates) {
        if (candidate.item.position === undefined) unreadable.add(candidate.itemId);
      }
      if (wanted.length === 0) return { bodies, unreadable };
      if (cachePort !== undefined && hubScope !== undefined && cacheKey !== undefined) {
        const keys = wanted.flatMap((candidate) =>
          candidate.item.transcriptKey === undefined ? [] : [candidate.item.transcriptKey],
        );
        if (keys.length > 0) {
          try {
            const found = await cachePort.getBodies(hubScope, cacheKey, keys);
            for (const [key, cached] of found) {
              if (cached.item.bodyOmitted === true) continue;
              byKey.set(key, cached.item);
            }
          } catch {
            // A cache fault leaves every body to the authoritative read.
          }
          if (run !== sweepEpoch.current) return null;
        }
      }
      const resolve = (candidate: UnsearchedBodyItem): ItemModel | undefined => {
        const key = candidate.item.transcriptKey;
        const position = candidate.item.position;
        const body =
          (key === undefined ? undefined : byKey.get(key)) ??
          (position === undefined ? undefined : byPosition.get(positionKey(position)));
        return body !== undefined && bodyAnswersFor(candidate.item, body) ? body : undefined;
      };
      const missing: UnsearchedBodyItem[] = [];
      for (const candidate of wanted) {
        const body = resolve(candidate);
        if (body === undefined) missing.push(candidate);
        else bodies.set(candidate.itemId, body);
      }
      if (missing.length > 0) {
        if (itemsFetch === undefined) {
          for (const candidate of missing) unreadable.add(candidate.itemId);
          return { bodies, unreadable };
        }
        // Ask at most one bounded batch at a time. A response that resolves
        // some requested positions makes progress: the unresolved remainder,
        // including a position deferred by the byte budget, is asked again in
        // scan order.
        while (true) {
          const unresolved = missing.filter(
            (candidate) => resolve(candidate) === undefined && !unreadable.has(candidate.itemId),
          );
          if (unresolved.length === 0) break;
          const batch = unresolved.slice(0, BODY_HYDRATOR_MAX_BATCH);
          let response: ThreadHistoryItemsFetchResponse;
          try {
            response = await itemsFetch(batch.map((candidate) => candidate.item.position as ThreadItemPosition));
          } catch {
            for (const candidate of unresolved) unreadable.add(candidate.itemId);
            break;
          }
          if (run !== sweepEpoch.current) return null;
          const fetched: ItemModel[] = [];
          for (const wire of response.items ?? []) {
            const item = wireItemToModel(wire);
            fetched.push(item);
            if (item.transcriptKey !== undefined) byKey.set(item.transcriptKey, item);
            if (item.position !== undefined) byPosition.set(positionKey(item.position), item);
          }
          if (fetched.length > 0) hydrator?.offerToCache(fetched);
          if (!batch.some((candidate) => resolve(candidate) !== undefined)) {
            // The hub answered none of this batch, so asking again would not
            // progress. Advancing would skip a readable body, so the sweep
            // stops here.
            for (const candidate of batch) unreadable.add(candidate.itemId);
            break;
          }
        }
        for (const candidate of missing) {
          const body = resolve(candidate);
          if (body === undefined) unreadable.add(candidate.itemId);
          else bodies.set(candidate.itemId, body);
        }
      }
      return { bodies, unreadable };
    },
    [cachePort, hubScope, cacheKey, itemsFetch, hydrator],
  );

  const canSweep =
    itemsFetch !== undefined || (cachePort !== undefined && hubScope !== undefined && cacheKey !== undefined);

  /** Runs one sweep. The latest closure is kept in startSweep so the effect
   * that restarts a sweep after a page can call the current one. */
  const startSweep = useRef<(direction: "older" | "newer", resumed?: boolean) => void>(() => {});
  startSweep.current = (direction, resumed = false) => {
    if (sweeping.current) return;
    const start = stateRef.current;
    if (start === null || start.seek === "restore" || findNeedle(start.query) === "") return;
    const run = sweepEpoch.current;
    const anchorItemId = start.item;
    // The order map is only built while unread bodies remain, so a sweep that
    // resumes after a page arrives has none to resolve its anchor against.
    // Build it for the sweep's own use instead of requiring every step to have it.
    const fresh = () =>
      findHits(sweepRowsRef.current, queryRef.current, {
        config: configRef.current,
        version: renderVersionRef.current,
        sessionRef: ref,
        cwd: cwdRef.current,
        bodyFor,
        scannedFor,
      });
    const away = sweepRows !== rows;
    const sweepOrder = away ? entrySearchOrder(sweepRows) : (searchOrder ?? entrySearchOrder(rows));
    const scanHits = away ? fresh() : hits;
    const scanPending = away ? unsearchedBodyItems(sweepRows, config, bodyFor, scannedFor) : pendingBodies;
    const scanIndex =
      away && start.key !== null && start.item !== null
        ? indexOfMatch(scanHits, { key: start.key, itemId: start.item, roundId: start.round })
        : currentIndex;
    const anchorOrder = resumed && anchorItemId !== null ? sweepOrder.get(anchorItemId) : currentOrder;
    // The reader can select a preview whose body the outline still holds
    // unread; that row sits at the anchor's own order and is the next body an
    // Older step must read, so it stays a candidate. Its own match is not a
    // landing: the step asked for a strictly older match, so the read only
    // verifies the preview the reader is on.
    const anchorUnread = anchorOrder !== undefined && scanPending.some((pending) => pending.order === anchorOrder);
    // A hit whose body is already searchable bounds the sweep: the reader
    // lands on it before any unread body beyond it is considered.
    const unreadIds = new Set(scanPending.map((pending) => pending.itemId));
    let nextKnownOrder: number | undefined;
    if (scanIndex >= 0 || resumed) {
      // If paging displaced the anchor, enter from the near edge of the new page.
      const delta = direction === "older" ? -1 : 1;
      const nearEdge = direction === "older" ? scanHits.length - 1 : 0;
      const from = scanIndex >= 0 ? scanIndex + delta : nearEdge;
      for (let index = from; index >= 0 && index < scanHits.length; index += delta) {
        const hit = scanHits[index];
        if (!hit || unreadIds.has(hit.itemId)) continue;
        const order = sweepOrder.get(hit.itemId);
        if (order === undefined) continue;
        if (scanIndex < 0 && direction === "older" && anchorOrder !== undefined && order >= anchorOrder) continue;
        nextKnownOrder = order;
        break;
      }
    }
    const candidates = scanPending
      .filter((pending) => {
        if (direction === "older") {
          if (anchorOrder !== undefined) {
            if (pending.order > anchorOrder) return false;
            if (pending.order === anchorOrder && !anchorUnread) return false;
          }
          return nextKnownOrder === undefined || pending.order > nextKnownOrder;
        }
        if (anchorOrder === undefined ? !resumed : pending.order <= anchorOrder) return false;
        return nextKnownOrder === undefined || pending.order < nextKnownOrder;
      })
      .sort((left, right) => (direction === "older" ? right.order - left.order : left.order - right.order));
    // A batch answers per item: keep each matching body so its hit stays on
    // the list, and record a no-match answer at the item's version so the
    // outline's stripped text is not searched as if it were the body.
    const keepScanned = (
      read: ReadonlyMap<string, ItemModel>,
      matched: readonly FindHit[],
      batch: readonly UnsearchedBodyItem[],
    ) => {
      const matchedIds = new Set(matched.map((hit) => hit.itemId));
      const scannedById = new Map(batch.map((candidate) => [candidate.itemId, candidate.item]));
      const next = new Map<string, ItemModel>();
      for (const [itemId, item] of swept.current) {
        if (!read.has(itemId)) next.set(itemId, item);
      }
      for (const [itemId, body] of read) {
        if (matchedIds.has(itemId)) next.set(itemId, body);
        else {
          const scanned = scannedById.get(itemId);
          if (scanned !== undefined)
            scannedNoMatch.current.set(scanned.id, {
              version: scanned.version,
              transcriptKey: scanned.transcriptKey,
            });
        }
      }
      swept.current.clear();
      for (const [itemId, item] of next) swept.current.set(itemId, item);
      setSweptVersion((version) => version + 1);
    };
    const stop = (incomplete = false) => {
      if (run !== sweepEpoch.current) return;
      sweeping.current = false;
      sweepWaiting.current = null;
      if (away) cancelFindOlderRef.current();
      const exhaustedBefore = direction === "older" && !incomplete && away ? (olderPageKey ?? undefined) : undefined;
      setState((previous) => (previous === null ? previous : { ...previous, seek: null, incomplete, exhaustedBefore }));
    };
    const land = (hit: FindHit, body: ItemModel | undefined) => {
      if (run !== sweepEpoch.current) return;
      // The in-memory body is handed over before the match is named, so the
      // landing never depends on the disk write and the settle window opens
      // with the body already resident.
      if (body !== undefined) pinFindBody(body);
      // A match on a row the outline carries whole releases the body the
      // previous match pinned; only a landing that read a body keeps one.
      else unpinFindBody();
      sweeping.current = false;
      sweepWaiting.current = null;
      findWindow?.land();
      setState((previous) =>
        previous === null ? previous : { ...previous, ...matchOf(hit), seek: null, incomplete: false },
      );
    };
    const fallback = (): FindHit | undefined => {
      const live = stateRef.current;
      if (live === null) return undefined;
      const refreshed = away && candidates.length === 0 ? scanHits : fresh();
      const index =
        live.key === null || live.item === null
          ? -1
          : indexOfMatch(refreshed, { key: live.key, itemId: live.item, roundId: live.round });
      if (direction === "older") {
        if (index >= 0) return refreshed[index - 1];
        if (anchorOrder === undefined) return refreshed.at(-1);
        // The anchor itself disappeared during the sweep (for example a false
        // preview whose body turned out not to match): land on the newest hit
        // strictly older than that anchor rather than jumping to refreshed.at(-1).
        const liveOrder = sweepRowsRef.current === sweepRows ? sweepOrder : entrySearchOrder(sweepRowsRef.current);
        const anchorLiveOrder = anchorItemId === null ? undefined : liveOrder.get(anchorItemId);
        const orderOf = anchorLiveOrder !== undefined ? liveOrder : sweepOrder;
        const boundaryOrder = anchorLiveOrder ?? anchorOrder;
        for (let i = refreshed.length - 1; i >= 0; i -= 1) {
          const hit = refreshed[i];
          if (hit === undefined) continue;
          const hitOrder = orderOf.get(hit.itemId);
          if (hitOrder !== undefined && hitOrder < boundaryOrder) return hit;
        }
        return undefined;
      }
      return index < 0 && !resumed ? undefined : refreshed[index + 1];
    };
    const waitForPage = () => {
      if (run !== sweepEpoch.current) return;
      sweeping.current = false;
      sweepWaiting.current = direction;
      const atStart = findWindow ? findWindow.olderPageKey === null : historyEnded;
      if (direction === "newer" ? !findWindow?.hasNewer : atStart) {
        stop();
        return;
      }
      // A permanent read failure keeps the search waiting for the history it
      // cannot read, which is the bar's "incomplete" state.
      if (direction === "older" && olderPermanent) return;
      setState((previous) => (previous === null ? previous : { ...previous, seek: direction }));
      if (findWindow) findWindow.step(direction);
      else findOlder();
    };

    if (candidates.length === 0) {
      const hit = fallback();
      if (hit !== undefined) {
        land(hit, swept.current.get(hit.itemId));
        return;
      }
      waitForPage();
      return;
    }

    sweeping.current = true;
    sweepWaiting.current = null;
    // The reader is told the search is out of band while the bodies read.
    setState((previous) =>
      previous === null || previous.seek === direction ? previous : { ...previous, seek: direction },
    );
    void (async () => {
      try {
        // Read and evaluate one bounded batch at a time. A match in an earlier
        // batch lands before a later batch is requested, so one sweep never
        // holds more than a batch of decoded bodies outside the hydrator.
        for (let start = 0; start < candidates.length; start += BODY_HYDRATOR_MAX_BATCH) {
          const batch = candidates.slice(start, start + BODY_HYDRATOR_MAX_BATCH);
          const read = await readBodies(batch);
          if (read === null || run !== sweepEpoch.current) return;
          for (const [itemId, body] of read.bodies) swept.current.set(itemId, body);
          if (read.bodies.size > 0) setSweptVersion((version) => version + 1);
          const refreshed = fresh();
          keepScanned(read.bodies, refreshed, batch);
          for (const candidate of batch) {
            // A body Find could not read may hold an earlier match, so the
            // sweep stops there instead of stepping past it.
            if (read.unreadable.has(candidate.itemId)) {
              stop(true);
              return;
            }
            const body = read.bodies.get(candidate.itemId);
            if (body === undefined) {
              stop(true);
              return;
            }
            const hit = refreshed.find((candidateHit) => candidateHit.itemId === candidate.itemId);
            // The anchor's own body only verifies the preview the reader is
            // on: an Older step asked for a match before it, so the verified
            // row is not a landing and the sweep keeps looking strictly older.
            if (hit !== undefined && candidate.itemId !== anchorItemId) {
              land(hit, body);
              return;
            }
          }
        }
        const hit = fallback();
        if (hit !== undefined) {
          land(hit, swept.current.get(hit.itemId));
          return;
        }
        waitForPage();
      } finally {
        if (run === sweepEpoch.current && sweeping.current) sweeping.current = false;
      }
    })();
  };

  const step = useCallback(
    (direction: 1 | -1) => {
      if (find === null || needle === "") return;
      // An explicit step is the reader asking for the next match, so any
      // typing-landing hold is over before its body may hydrate.
      hydrator?.releaseFetchHold();
      if (canSweep) {
        // Unread bodies may hold a nearer match: the sweep decides where to
        // land, in reading order, before any loaded hit beyond them.
        if (direction === -1) {
          startSweep.current("older");
          return;
        }
        if (currentIndex < 0) {
          const newest = hits.at(-1);
          if (newest) {
            const body = swept.current.get(newest.itemId);
            if (body !== undefined) pinFindBody(body);
            else unpinFindBody();
            setState({ ...find, ...matchOf(newest), seek: null });
          }
          return;
        }
        const newerPending =
          currentOrder !== undefined && pendingBodies.some((pending) => pending.order > currentOrder);
        if (newerPending || (findWindow?.hasNewer && !hits[currentIndex + 1])) {
          startSweep.current("newer");
          return;
        }
        const next = hits[currentIndex + 1];
        if (next) {
          // A sweep that read this body kept it for the search: stepping onto
          // the match it verified hands the body over, so the row renders the
          // matched words without loading the body again.
          const body = swept.current.get(next.itemId);
          if (body !== undefined) pinFindBody(body);
          else unpinFindBody();
          setState({ ...find, ...matchOf(next), seek: null });
        }
        return;
      }
      // With no match current, either direction starts at the newest.
      const next = currentIndex < 0 ? hits.at(-1) : hits[currentIndex + direction];
      if (next) {
        unpinFindBody();
        setState({ ...find, ...matchOf(next), seek: null });
      }
      // Nothing older is loaded: look in older history.
      else if (direction === -1 && !historyEnded) setState({ ...find, seek: "older" });
    },
    [
      find,
      needle,
      currentIndex,
      hits,
      historyEnded,
      canSweep,
      findWindow?.hasNewer,
      currentOrder,
      pendingBodies,
      hydrator,
      pinFindBody,
      unpinFindBody,
    ],
  );

  // A new history line owns new bodies: a read from the previous line must not
  // answer for it, and a sweep for the old line's words stops.
  // biome-ignore lint/correctness/useExhaustiveDependencies: ref and incarnation are the reset's triggers; the bodies they own are cleared imperatively
  useEffect(() => {
    swept.current.clear();
    setSweptVersion((version) => version + 1);
    cancelSweep();
  }, [ref, incarnation, cancelSweep]);

  useEffect(
    () => () => {
      cancelSweep();
      hydrator?.releaseFetchHold();
    },
    [cancelSweep, hydrator],
  );

  // A refresh or a resync after reconnecting replaces the loaded window with
  // the newest page, which can drop the page the current match was found on.
  // Find then reads back to it rather than losing the reader's place. A match
  // whose message is still loaded but no longer holds the words is simply no
  // longer current.
  // What the last landing was for, so the same match is not landed on twice.
  const landed = useRef<{ item: string; needle: string; epoch: number } | null>(null);
  const lost = find !== null && find.key !== null && current === null;
  useEffect(() => {
    if (find === null) return;
    // A sweep owns the reader's place while it reads; its result either lands
    // or steps, and the preview hit it removed is not a lost match.
    if (sweeping.current || sweepWaiting.current !== null) return;
    if (current !== null && (current.key !== find.key || current.itemId !== find.item)) {
      // Renamed or recorded: follow the message to what it goes by now. It is
      // the same match, so no landing is owed for it.
      if (landed.current?.item === find.item) landed.current.item = current.itemId;
      setState({ ...find, ...matchOf(current), seek: find.seek === "restore" ? null : find.seek });
      return;
    }
    if (!lost || find.seek === "restore") return;
    // A discarded overlay was never recorded, so no page of older history can
    // bring it back: reading for it would page the whole session in vain. Only
    // a recorded message can have been evicted.
    const evicted = find.item !== null && !isOverlay(find.item) && !itemLoaded(find.item);
    if (evicted && !historyEnded) setState({ ...find, seek: "restore" });
    else setState({ ...find, ...NO_MATCH, seek: null });
  }, [find, current, lost, historyEnded, itemLoaded]);

  const seeking = find !== null && find.seek !== null;
  const olderMatch = find?.seek === "older" ? (currentIndex < 0 ? hits.at(-1) : hits[currentIndex - 1]) : undefined;
  const seekSettled =
    !seeking ||
    (find.seek === "restore" ? current !== null || historyEnded : lost || olderMatch !== undefined || historyEnded);

  // Settle a seek as soon as the target match appears or history is confirmed
  // exhausted; useOlderSearchDemand keeps Find's paging demand standing until then.
  useEffect(() => {
    if (!seeking || !seekSettled) return;
    // A sweep owns its seek: it lands from the bodies it read, or waits for
    // the page those bodies came from, rather than settling on loaded hits.
    if (find.seek === "newer" || sweeping.current || sweepWaiting.current !== null) return;
    if (find.seek === "restore") {
      if (current !== null) setState({ ...find, seek: null });
      else if (historyEnded) setState({ ...find, ...NO_MATCH, seek: null });
      return;
    }
    if (lost) return;
    if (olderMatch !== undefined) setState({ ...find, ...matchOf(olderMatch), seek: null });
    else if (historyEnded) setState({ ...find, seek: null });
  }, [seeking, seekSettled, find, current, lost, olderMatch, historyEnded]);

  // A sweep waiting on older history restarts when the page's rows or its
  // load state change, so the new page's unread bodies are searched before
  // any hit on it is landed on. Placed after the lost/seek effects so a
  // synchronous landing in the resumed sweep is not clobbered in the same commit.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the restart's causes are the row set and the page's load state; the sweep reads the current rows through its own closure
  useEffect(() => {
    if (sweepWaiting.current === null || sweeping.current) return;
    startSweep.current(sweepWaiting.current, true);
  }, [sweepRows, olderPageKey, findWindow?.olderPageKey, olderLoading, olderError, olderPermanent]);

  useOlderSearchDemand({
    active: seeking && find?.seek !== "newer" && !sweeping.current && sweepWaiting.current === null,
    settled: seekSettled,
    olderPageKey,
    olderLoading,
    olderPermanent,
    findOlder,
    cancelFindOlder,
  });

  // A new current match is a jump the reader asked for. Landing takes a few
  // frames: the row may not be rendered yet, a page may have just prepended
  // above it, and the row has to be measured.
  // So for a short window after the step, each frame either asks the scroll
  // owner for the row again (while the entry is not mounted) or settles the
  // mounted entry into view. The reader's own scroll ends the window.
  const settle = useRef<{ key: string; until: number; jumpedAt: number } | null>(null);
  const settleFrame = useRef<{ id: number; view: Window } | null>(null);
  const lastFindGeometry = useRef<{ top: number; height: number; viewport: number } | null>(null);
  const currentKey = current?.key ?? null;

  const sync = useRef(() => {});
  sync.current = () => {
    const port = listRef.current?.getScrollElement() ?? null;
    const marked = markTranscript(port, hits, currentKey, needle);
    const pending = settle.current;
    if (!port || !pending) return;
    const now = performance.now();
    const hit = pending.key === currentKey ? hits.find((candidate) => candidate.key === currentKey) : undefined;
    if (!hit || now > pending.until) {
      settle.current = null;
      return;
    }
    if (marked.current === null) {
      if (now - pending.jumpedAt < JUMP_RETRY_MS) return;
      pending.jumpedAt = now;
      jumpToRow(hit.rowIndex);
      if (lastFindGeometry.current) lastFindGeometry.current.top = port.scrollTop;
      return;
    }
    const rect = (marked.focus ?? marked.current).getBoundingClientRect();
    const target = landingScrollTop(port, rect);
    if (target === null) return;
    const before = port.scrollTop;
    port.scrollTop = target;
    if (lastFindGeometry.current) lastFindGeometry.current.top = port.scrollTop;
    if (port.scrollTop !== before) markGesture(true, before);
  };

  // A landing is owed for a new current match, for one named again by a
  // caller, and for new words inside the same message (the place in it
  // moves), and when what hides it opens (a thought's disclosure or an action
  // group). A match that only goes by a new key or item is the same match:
  // the reader may have scrolled on, and is not pulled back to it. Rows
  // prepending above it are not a landing either.
  const currentOpens = current === null ? "" : opensKey(current);
  // biome-ignore lint/correctness/useExhaustiveDependencies: the dependencies are the landing's causes, listed above
  useEffect(() => {
    if (current === null) {
      settle.current = null;
      // The hold was for the match. With none, a reader at the end follows
      // new output again.
      if (landed.current !== null) releaseHold();
      landed.current = null;
      return;
    }
    // Whatever hides the matching words opens first, so the entry can mount
    // and show them. They stay open, as a reader's own toggle would.
    // Every disclosure holding the words opens: the card and, when the words
    // only sit there, its raw frame.
    for (const disclosure of current.opens ?? []) {
      const scoped = scopedDisclosureId(disclosureScope, disclosure);
      // A notes snapshot ignores the expand-all baseline, so the baseline's
      // "open" is not what its row shows: open it explicitly in that case too.
      if (current.opensIgnoreBaseline) {
        if (!isDisclosureOpenExplicitly(scoped)) setDisclosureOpen(scoped, true);
      } else if (!isDisclosureOpenNow(scoped, false)) setDisclosureOpen(scoped, true);
    }
    // A steer's or a memory refresh's body folds by the session ref plus its
    // own id (SteeringDivider's key). Its owner may keep it closed through an
    // expand-all baseline, so only the reader's own choice says it is open.
    for (const id of current.opensSession ?? []) {
      const scoped = itemScopeKey(ref, id);
      if (!isDisclosureOpenExplicitly(scoped)) setDisclosureOpen(scoped, true);
    }
    const before = landed.current;
    if (before !== null && before.item === current.itemId && before.needle === needle && before.epoch === jumpEpoch) {
      return;
    }
    landed.current = { item: current.itemId, needle, epoch: jumpEpoch };
    // The reader chose this place, in view or not: output arriving later
    // must not carry them off it.
    holdPosition();
    settle.current = {
      key: current.key,
      until: performance.now() + SETTLE_WINDOW_MS,
      jumpedAt: Number.NEGATIVE_INFINITY,
    };
    const port = listRef.current?.getScrollElement();
    lastFindGeometry.current = port
      ? { top: port.scrollTop, height: port.scrollHeight, viewport: port.clientHeight }
      : null;
    // Frames, not this effect, drive the scroll: the virtual list flushes its
    // own state when it moves, which React forbids inside a commit.
    const tick = () => {
      settleFrame.current = null;
      sync.current();
      if (settle.current !== null) {
        const view = listRef.current?.getScrollElement()?.ownerDocument.defaultView ?? window;
        settleFrame.current = { id: view.requestAnimationFrame(tick), view };
      }
    };
    if (settleFrame.current === null) {
      const view = listRef.current?.getScrollElement()?.ownerDocument.defaultView ?? window;
      settleFrame.current = { id: view.requestAnimationFrame(tick), view };
    }
  }, [currentKey, current?.itemId, jumpEpoch, needle, currentOpens, disclosureScope]);
  // A row that folds its own text away - a tool body's tail fold or line clip -
  // renders the stretch holding the words while Find is landed on it, and goes
  // back to its own rendering as soon as Find moves on or closes.
  const currentItemId = current?.itemId ?? null;
  useEffect(() => {
    if (currentItemId === null) return;
    revealForFind(disclosureScope, currentItemId, needle);
    return () => revealForFind(disclosureScope, null, "");
  }, [disclosureScope, currentItemId, needle]);
  // Marks are document state, not React output, so they follow what is
  // mounted: the virtual list mounting a row, a fold opening, a streamed
  // reply growing. One pass per frame at most; closing Find, or this
  // conversation unmounting, takes them away. The scroll port exists only
  // once the transcript has rows, which can be after Find opened.
  // The port exists once the transcript subtree mounts, which a dormant
  // conversation defers behind its empty-state surface. Rows alone do not say
  // so: a dormant conversation can carry rows while showing no transcript.
  // biome-ignore lint/correctness/useExhaustiveDependencies: transcriptMounted stands for the port mounting
  useLayoutEffect(() => {
    if (!isOpen) return;
    const port = listRef.current?.getScrollElement();
    if (!port) return;
    const view = ownerDocument.defaultView ?? window;
    let frame: number | null = null;
    const observer = new MutationObserver(() => {
      if (frame !== null) return;
      frame = view.requestAnimationFrame(() => {
        frame = null;
        sync.current();
      });
    });
    observer.observe(port, { childList: true, subtree: true, characterData: true });
    const readerMoved = () => {
      settle.current = null;
      // An explicit input is the reader acting on a row, including the one
      // the typing landing holds: their disclosure may hydrate now.
      hydrator?.releaseFetchHold();
    };
    const readerScrolled = () => {
      const previous = lastFindGeometry.current;
      const next = { top: port.scrollTop, height: port.scrollHeight, viewport: port.clientHeight };
      lastFindGeometry.current = next;
      // The scroll owner admits a reader move only against stable geometry;
      // VirtualList measurement/prepend compensation changes content height.
      if (
        previous &&
        previous.height === next.height &&
        previous.viewport === next.viewport &&
        previous.top !== next.top
      )
        readerMoved();
    };
    const readerPressed = (event: KeyboardEvent) => {
      if (!port.contains(event.target as Node) && event.target !== port) return;
      if (["ArrowDown", "ArrowUp", "PageDown", "PageUp", "Home", "End", "Enter", " "].includes(event.key))
        readerMoved();
    };
    // Explicit input can cancel before its scroll event; an otherwise bare
    // scroll must pass the scroll owner's stable-geometry reader check above.
    port.addEventListener("wheel", readerMoved, { passive: true });
    port.addEventListener("touchmove", readerMoved, { passive: true });
    port.addEventListener("pointerdown", readerMoved, { passive: true });
    port.addEventListener("scroll", readerScrolled, { passive: true });
    port.addEventListener("keydown", readerPressed);
    return () => {
      observer.disconnect();
      port.removeEventListener("wheel", readerMoved);
      port.removeEventListener("touchmove", readerMoved);
      port.removeEventListener("pointerdown", readerMoved);
      port.removeEventListener("scroll", readerScrolled);
      port.removeEventListener("keydown", readerPressed);
      if (frame !== null) view.cancelAnimationFrame(frame);
      if (settleFrame.current !== null) settleFrame.current.view.cancelAnimationFrame(settleFrame.current.id);
      settleFrame.current = null;
      settle.current = null;
      markTranscript(port, [], null, "");
    };
  }, [isOpen, listRef, transcriptMounted, ownerDocument, hydrator]);
  // Marking is safe inside a commit; only the scroll waits for a frame.
  // biome-ignore lint/correctness/useExhaustiveDependencies: moving the port changes its highlight registry even when hits do not change
  useLayoutEffect(() => {
    if (!isOpen) return;
    markTranscript(listRef.current?.getScrollElement() ?? null, hits, currentKey, needle);
  }, [isOpen, listRef, hits, currentKey, needle, ownerDocument]);

  // The app's find chord. Declining leaves the keydown to the browser, which
  // is how its own find stays available outside a transcript, and inside the
  // bar itself for a reader who wants it.
  const ownsKeyboardRef = useRef(ownsKeyboard);
  ownsKeyboardRef.current = ownsKeyboard;
  // biome-ignore lint/correctness/useExhaustiveDependencies: transcriptMounted signals that the scroll port mounted after the render
  useEffect(() => {
    installKeybindings();
    const unregister = keybindingsRegistry.getState().registerAction(ACTIONS.transcriptFind, (event) => {
      if (!ownsKeyboardRef.current()) return false;
      const target = event?.target;
      if (isElement(target) && target.closest("[data-find-bar]") !== null) return false;
      open();
      return true;
    });
    // The shell dispatcher lives in the opener window. A Dockview popout's
    // keydowns never reach it; give the popout the same binding registry.
    const view = ownerDocument.defaultView;
    if (!view || view === window) return unregister;
    const detach = attachPopoutDispatcher(view);
    return () => {
      detach();
      unregister();
    };
  }, [open, ownerDocument, transcriptMounted, listRef]);

  const leaveHistory = useCallback(() => {
    settle.current = null;
    cancelSweep();
    setState((previous) => {
      if (previous?.ref !== ref || (previous.key === null && previous.seek === null)) return previous;
      // The reader left the match for the live end. Keeping it current would
      // have a later refresh read history back to it and carry them off
      // again; the words stay, and stepping starts over from the newest.
      return { ...previous, ...NO_MATCH, seek: null };
    });
  }, [ref, cancelSweep]);

  if (find === null) return { view: null, open, leaveHistory };

  let status: FindStatus;
  if (needle === "") status = "idle";
  else if (seeking) status = olderPermanent ? "incomplete" : "searching";
  else if (find.incomplete === true) status = "incomplete";
  else if (hits.length > 0) status = "matches";
  else status = historyEnded && pendingBodies.length === 0 ? "none" : "unsearched";

  // An unread body inside the loaded outline is history this search has not
  // answered for, exactly as an unloaded older page is.
  const moreHistory = !historyEnded || pendingBodies.length > 0;
  const olderUnread =
    currentOrder === undefined
      ? pendingBodies.length > 0
      : pendingBodies.some((pending) => pending.order <= currentOrder);
  const newerUnread = currentOrder !== undefined && pendingBodies.some((pending) => pending.order > currentOrder);
  const olderHitExists = currentIndex < 0 ? hits.length > 0 : currentIndex > 0;
  const newerHitExists = currentIndex < 0 ? hits.length > 0 : currentIndex < hits.length - 1;

  return {
    open,
    leaveHistory,
    view: {
      query,
      status,
      position: currentIndex < 0 ? 0 : hits.length - currentIndex,
      count: hits.length,
      moreHistory,
      error: status === "incomplete" ? olderError : null,
      canStepOlder: needle !== "" && !seeking && (olderHitExists || olderUnread || !historyEnded),
      canStepNewer:
        needle !== "" && !seeking && (newerHitExists || newerUnread || (currentIndex >= 0 && !!findWindow?.hasNewer)),
      focusEpoch,
      setQuery,
      step,
      close,
    },
  };
}
