import {
  type AppwireClientLike,
  latestOperationFromPage,
  lifecycleStateClass,
  type OperationRecord,
  operationShownInIncarnation,
} from "@evener/appwire-client";
import { connectionStore } from "./connection";
import { type HostOpRefusal, hostOpRefusal } from "./hostOpsRefusal";
import {
  type HostOperationRef,
  type HostOpsStoreState,
  type OperationGet,
  type OperationSet,
  operationNeedsRead,
  operationShownOnHost,
  operationStateSettled,
} from "./hostOpsTypes";
import { hostsStore } from "./hosts";

/** OPERATION_READ_TIMEOUT_MS bounds one `evener/host/operations` read. The call
 * is a cheap controller-local store read (08b §6: it never dials), so a short
 * bound surfaces a stalled connection as the visible stopped-progress state
 * instead of hanging the poll. */
export const OPERATION_READ_TIMEOUT_MS = 15_000;

/** OPERATION_POLL_MS reads a tracked operation's record once a second (S15). */
export const OPERATION_POLL_MS = 1000;

const operationSequences = new Map<string, number>();
// The deploy/restart REQUEST tokens issued per host name, bumped when a
// request is sent (never by a publish, a dialog close, or unmount), plus the
// newest token that actually PUBLISHED. A response may publish unless a
// strictly newer request already published: two issued requests are ordered by
// the published token, not by arrival, and a newer request that never
// publishes (refused, or still in flight) cannot suppress an older valid
// response.
const operationRequestSequences = new Map<string, number>();
const operationPublishedRequestSeqs = new Map<string, number>();
// Outstanding operation reads, keyed by host name and the record id the read
// is for, as per-read tokens (a direct caller and the section's tick can
// overlap). The tick skips a pending (name, id), so the interval keeps at most
// one read per operation in flight — and a superseded operation's lingering
// read never blocks its replacement. A token is released in pollOperation's
// finally, or wholesale by stopOperationPoll on unmount; a released token can
// no longer release a newer read's entry.
const operationReadsPending = new Map<string, Map<string, Set<object>>>();

function operationSequence(name: string): number {
  return operationSequences.get(name) ?? 0;
}

export function nextOperationRequestSeq(name: string): number {
  const seq = (operationRequestSequences.get(name) ?? 0) + 1;
  operationRequestSequences.set(name, seq);
  return seq;
}

/** operationRequestPublished answers whether a response bearing `requestSeq`
 * may still publish: it must not be older than the newest request that
 * actually published. */
function operationRequestPublished(name: string, requestSeq: number): boolean {
  return requestSeq >= (operationPublishedRequestSeqs.get(name) ?? 0);
}

function markOperationRequestPublished(name: string, requestSeq: number): void {
  const published = operationPublishedRequestSeqs.get(name) ?? 0;
  if (requestSeq > published) operationPublishedRequestSeqs.set(name, requestSeq);
}

/** operationReadPending reports whether a read for this exact operation is
 * still in flight: the section's tick skips a pending operation instead of
 * piling another read on top of a slow one. Keyed by the record id, so a
 * superseded operation's lingering read never stalls its replacement. */
export function operationReadPending(name: string, id: string): boolean {
  return (operationReadsPending.get(name)?.get(id)?.size ?? 0) > 0;
}

function beginOperationRead(name: string, id: string): object {
  const token = {};
  const byId = operationReadsPending.get(name) ?? new Map<string, Set<object>>();
  const tokens = byId.get(id) ?? new Set<object>();
  tokens.add(token);
  byId.set(id, tokens);
  operationReadsPending.set(name, byId);
  return token;
}

function endOperationRead(name: string, id: string, token: object): void {
  const byId = operationReadsPending.get(name);
  const tokens = byId?.get(id);
  if (byId === undefined || tokens === undefined) return;
  tokens.delete(token);
  if (tokens.size === 0) byId.delete(id);
  if (byId.size === 0) operationReadsPending.delete(name);
}

/** releaseOperationReads drops every pending read for the name: unmount
 * cancels the poll, so its skip entries must not survive into a remount's
 * first tick and block it for up to the read timeout. The released tokens can
 * no longer release anything when their reads settle. */
function releaseOperationReads(name: string): void {
  operationReadsPending.delete(name);
}

/** operationPollIsCurrent answers whether a poll read may publish: it is still
 * the newest read issued for the name, and it came through the connection that
 * is current now (a replaced connection's answer describes the hub that was). */
function operationPollIsCurrent(name: string, sequence: number, client: AppwireClientLike | null): boolean {
  return operationSequence(name) === sequence && connectionStore.getState().client === client;
}

/** operationRef is the seed the deploy/restart response leaves (08b §10: the
 * response carries only the id, client operation ID, and state): the kind comes
 * from the call that started the operation, the identity from what that call
 * knew (the plan's generation, the restart's intended pair), and the poll fills
 * the body. */
export function operationRef(
  result: { id: string; clientOperationId: string; state: string },
  kind: string,
  identity: { host: string; generation?: number; incarnationId?: string },
): HostOperationRef {
  return {
    id: result.id,
    clientOperationId: result.clientOperationId,
    kind,
    state: result.state,
    progress: [],
    host: identity.host,
    ...(identity.generation === undefined ? {} : { generation: identity.generation }),
    ...(identity.incarnationId === undefined ? {} : { incarnationId: identity.incarnationId }),
  };
}

/** readOperationRecord reads one operation record by its controller-assigned
 * id, host-pinned: `{name, id}` is the narrowest exact read 08b §10 offers
 * (the `id` detail filter resolves the record directly, and `name` pins the
 * page's window to this host so no cross-host boundary map is minted). */
async function readOperationRecord(
  client: AppwireClientLike,
  name: string,
  id: string,
): Promise<OperationRecord | undefined> {
  const response = await client.request(
    "evener/host/operations",
    { name, id },
    { timeoutMs: OPERATION_READ_TIMEOUT_MS },
  );
  return response.operations.find((candidate) => candidate.id === id);
}

/** recordToOperationRef projects a wire record onto the ref the row renders.
 * `compacted` is read structurally: the generated base types do not name S6's
 * tombstone-replay marker yet, and the projection must keep it the moment the
 * marker lands (a replay renders as the operation's past outcome). */
function recordToOperationRef(record: OperationRecord): HostOperationRef {
  const ref: HostOperationRef = {
    id: record.id,
    clientOperationId: record.clientOperationId,
    kind: record.kind,
    state: record.state,
    progress: record.progress ?? [],
    host: record.host,
    generation: record.generation,
    incarnationId: record.incarnationId,
    fetched: true,
  };
  if (record.result !== undefined) ref.result = record.result;
  if (record.provision !== undefined) ref.provision = record.provision;
  if ((record as { compacted?: unknown }).compacted === true) ref.compacted = true;
  return ref;
}

/** publishStartedOperation seeds one started operation — but only while no
 * STRICTLY NEWER deploy/restart request has already PUBLISHED for the name.
 * `requestSeq` is that request's token from nextOperationRequestSeq (per host
 * name, bumped at issue): two requests that both publish are ordered by the
 * published token whatever the arrival order, so the newer response wins; but
 * a newer request that never publishes — refused, or still in flight — must
 * not suppress an older valid response, whose operation exists server-side
 * and whose record must be tracked. A dialog close alone does not bump the
 * token, so a superseded CONFIRMATION with no newer published request still
 * publishes (S14's designed case), and neither does unmount (the section's
 * stopOperationPoll bumps the read sequence, not this one). On a real publish
 * it supersedes any in-flight read for the name: the previous operation's poll
 * must not publish onto the record this one just answered. */
export function publishStartedOperation(
  set: OperationSet,
  name: string,
  ref: HostOperationRef,
  requestSeq: number,
): void {
  let published = false;
  set((previous) => {
    if (!operationRequestPublished(name, requestSeq)) return previous;
    published = true;
    return { operations: { ...previous.operations, [name]: ref } };
  });
  if (published) {
    markOperationRequestPublished(name, requestSeq);
    operationSequences.set(name, operationSequence(name) + 1);
  }
}

/** publishOperationRecord merges one read's record onto the ref the row
 * renders — only while the same (name, id) is still the tracked one. A first
 * observation of a settled state nudges the host rows: 08b §6's worker
 * publishes the verified post-operation facts before marking the record
 * `complete`, so the row's version signal can be current now instead of
 * waiting for the pane's own poll. */
function publishOperationRecord(
  set: OperationSet,
  get: OperationGet,
  name: string,
  id: string,
  record: OperationRecord,
): void {
  const held = get().operations[name];
  if (held === undefined || held.id !== id) return;
  const wasSettled = operationStateSettled(held.state);
  // A seed (the deploy/restart response) carries no result/progress: its first
  // full read is a refresh-worthy terminal observation too, so a replayed
  // (deduplicated) operation does not leave the row on stale facts.
  const firstBody = held.fetched !== true;
  set((previous) => {
    const current = previous.operations[name];
    if (current === undefined || current.id !== id) return previous;
    return { operations: { ...previous.operations, [name]: recordToOperationRef(record) } };
  });
  if ((!wasSettled || firstBody) && operationStateSettled(record.state)) {
    // A failed refresh is the background poll's own business (it keeps the
    // last rows); it must never surface as an unhandled rejection here.
    void hostsStore
      .getState()
      .refresh()
      .catch(() => undefined);
  }
}

/** publishOperationReadFailure records why progress updates stopped, leaving
 * the last-known state and progress rendered underneath (the loop keeps
 * retrying: a transient failure never ends polling). */
function publishOperationReadFailure(set: OperationSet, name: string, id: string, refusal: HostOpRefusal): void {
  set((previous) => {
    const current = previous.operations[name];
    if (current === undefined || current.id !== id) return previous;
    // A read that is no longer the newest must not strand a stopped-progress
    // error on a record whose body was already read and settled: nothing would
    // ever clear it, because a settled record owes no further read.
    if (current.fetched === true && operationStateSettled(current.state)) return previous;
    // The same refusal seen again is not a new fact: republishing it every tick
    // would re-render and re-announce the row's alert every second while the
    // hub stays away.
    if (
      current.readRefusal !== undefined &&
      current.readRefusal.kind === refusal.kind &&
      current.readRefusal.message === refusal.message
    ) {
      return previous;
    }
    return { operations: { ...previous.operations, [name]: { ...current, readRefusal: refusal } } };
  });
}

/** markOperationGone records that the hub retains no record for this id: the
 * retained outcome stops rendering as the host's current fact, and no further
 * read can bring it back, so the loop stops. The state and progress this store
 * observed stay put: they are what was seen, and the row reports the record's
 * absence beside them. */
function markOperationGone(set: OperationSet, name: string, id: string): void {
  set((previous) => {
    const current = previous.operations[name];
    if (current === undefined || current.id !== id) return previous;
    return {
      operations: {
        ...previous.operations,
        [name]: { ...current, readRefusal: undefined, gone: true, result: undefined },
      },
    };
  });
}

export function resetOperationTracking(): void {
  operationSequences.clear();
  operationRequestSequences.clear();
  operationPublishedRequestSeqs.clear();
  operationReadsPending.clear();
}

export function createHostOperationActions(
  set: OperationSet,
  get: OperationGet,
  requireClient: () => AppwireClientLike,
): Pick<HostOpsStoreState, "pollOperation" | "loadLatestOperation" | "stopOperationPoll"> {
  return {
    pollOperation: async (name) => {
      const ref = get().operations[name];
      if (ref === undefined || !operationNeedsRead(ref)) return;
      let client: AppwireClientLike;
      try {
        client = requireClient();
      } catch (error) {
        publishOperationReadFailure(set, name, ref.id, hostOpRefusal(error, "progress"));
        return;
      }
      // Per-issue sequence: this read owns the newest position, so any earlier
      // read (a direct caller's overlap) is dropped whole — its record and its
      // refusal alike. The tick's own skip keeps the interval at one read per
      // name, so this never starves a publish.
      const sequence = operationSequence(name) + 1;
      operationSequences.set(name, sequence);
      const readToken = beginOperationRead(name, ref.id);
      try {
        try {
          const record = await readOperationRecord(client, name, ref.id);
          if (!operationPollIsCurrent(name, sequence, client)) return;
          if (record === undefined) {
            markOperationGone(set, name, ref.id);
            return;
          }
          publishOperationRecord(set, get, name, ref.id, record);
        } catch (error) {
          if (!operationPollIsCurrent(name, sequence, client)) return;
          const refusal = hostOpRefusal(error, "progress");
          if (refusal.kind !== "cursor-invalidated") {
            publishOperationReadFailure(set, name, ref.id, refusal);
            return;
          }
          // 08b §8: compaction invalidated the position this read resumed from,
          // and the fix is a fresh first-page read. This poll never presents a
          // cursor, so the arm cannot arise with its shape; if it ever does, retry
          // ONCE from scratch rather than surfacing the refusal, and never loop on
          // the invalidated position.
          try {
            const record = await readOperationRecord(client, name, ref.id);
            if (!operationPollIsCurrent(name, sequence, client)) return;
            if (record === undefined) {
              markOperationGone(set, name, ref.id);
              return;
            }
            publishOperationRecord(set, get, name, ref.id, record);
          } catch (retryError) {
            if (!operationPollIsCurrent(name, sequence, client)) return;
            publishOperationReadFailure(set, name, ref.id, hostOpRefusal(retryError, "progress"));
          }
        }
      } finally {
        endOperationRead(name, ref.id, readToken);
      }
    },

    loadLatestOperation: async (row) => {
      const trackedInFlight = (ref: HostOperationRef | undefined): boolean =>
        ref !== undefined &&
        operationShownOnHost(ref, row) &&
        lifecycleStateClass("hostOperation", ref.state) === "active";
      // The ref this hydrate speaks for, captured before the read: one published
      // while the read is out owns the name, and the read predates it.
      const held = get().operations[row.name];
      if (trackedInFlight(held)) return true;
      const client = connectionStore.getState().client;
      if (client === null) return false;
      try {
        const response = await client.request(
          "evener/host/operations",
          { name: row.name, latest: true, limit: 200 },
          { timeoutMs: OPERATION_READ_TIMEOUT_MS },
        );
        if (connectionStore.getState().client !== client) return false;
        const record = latestOperationFromPage(
          response.operations.filter((operation) => operationShownInIncarnation(operation, row)),
        );
        if (record === undefined) {
          // A listing is record-only, so journal retention compacts the cached
          // record out of this page while its tombstone still answers a detail
          // lookup by id. Read the id once — the same read the poll makes — so a
          // retained outcome replays honestly and only a record the hub answers
          // for nowhere gets cleared. A settled ref owes no read of its own
          // (operationNeedsRead), so nothing else would ever ask. A gone ref is
          // the one exception: nothing remains to learn, and the replay already
          // held would be re-fetched on every opening.
          if (held === undefined || !operationShownOnHost(held, row) || held.gone === true) return true;
          const replay = await readOperationRecord(client, row.name, held.id);
          if (connectionStore.getState().client !== client) return false;
          if (replay !== undefined) {
            publishOperationRecord(set, get, row.name, held.id, replay);
          } else {
            markOperationGone(set, row.name, held.id);
          }
          return true;
        }
        set((previous) => {
          const current = previous.operations[row.name];
          if (trackedInFlight(current)) return previous;
          const provisionGain = record.provision !== undefined && current?.provision === undefined;
          if (current?.id === record.id && current?.state === record.state && current?.fetched && !provisionGain)
            return previous;
          return { operations: { ...previous.operations, [row.name]: recordToOperationRef(record) } };
        });
        return true;
      } catch {
        // Best-effort hydration: an older controller or transient error leaves
        // the sheet showing the host's facts and any attach diagnostic.
        return false;
      }
    },

    stopOperationPoll: (name) => {
      operationSequences.set(name, operationSequence(name) + 1);
      releaseOperationReads(name);
    },
  };
}
