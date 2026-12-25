import { canonicalSkillNames } from "../../composerInput";
import type { ThreadModel, TurnModel } from "../../model";
import { isQueueParked, isSessionResting, SHUT_DOWN_STATUSES } from "../../submitRouting";
import { clip } from "../../toolCallText";
import type { InputItem, PendingMutation } from "../../types.gen";
import { type ComposerVerb, composerVerb } from "./composerMethods";
import type { ConsumedQueueEntry } from "./pendingMessages";
import {
  effectiveWireId,
  type MutationOptimisticRecord,
  type MutationOutboxRecord,
  type MutationRecord,
} from "./records";

export type PendingMethod = ComposerVerb;
export type { ConsumedQueueEntry } from "./pendingMessages";
// "canceled" is the durable Stop cancellation state surfaced as-is: the entry
// stays visible (with its Retry affordance) until the user retries it or the
// thread goes away. "held" is input a session accepted that goes with the next
// turn: the session shut down before running it, or it is a start behind a
// message a Stop parked (`behindParked`). "ended" is a send whose turn ended, by a
// Stop or a failure, before the conversation held it: it never runs, and the row
// stands in for it until the session records it.
export type PendingTurnState = "submitting" | "blockedUnknown" | "canceled" | "accepted" | "claimed" | "held" | "ended";

export interface PendingTurnEntry {
  id: string;
  ref: string;
  method: PendingMethod;
  text: string;
  imageCount: number;
  fileCount: number;
  // Canonical skill selections submitted alongside (or instead of) the text,
  // from the same input the entry is otherwise built from. A skill-only
  // queued submission has no text at all, so these names are its whole
  // user-visible content.
  skillNames: string[];
  commandNames?: string[];
  createdAt?: number;
  state: PendingTurnState;
  // A held start of a session at rest: the next Send runs ahead of it.
  behindParked?: true;
  source: "outbox" | "optimistic" | "authoritative";
  // Whether THIS client submitted the mutation. Separate from `source`, which
  // names the projection currently DESCRIBING the row and flips to
  // "authoritative" the moment a hydrate reports the same clientMutationId:
  // one submission, two describers. Send/queue routing asks whose submission it
  // is once the session accepted it (ownPendingSend counts strictly this
  // client's, never the daemon's session-wide projection of every client's),
  // and that answer cannot change when a hydrate lands.
  fromThisClient: boolean;
  // A queue entry a confirmed receipt or pending projection says this
  // command's message owns. A promotion's expected entry is only a
  // precondition and never appears here.
  queueEntryId?: string;
  // The queue revision a drain steers with, likewise: the queue it takes.
  queueRevision?: number;
}

// Collapses any whitespace run to a single space and trims both ends.
export function normalizeText(s: string): string {
  return s.replace(/\s+/g, " ").trim();
}

// The synthetic label an image-only entry displays (and the string this
// module trusts the daemon's own queue preview to also produce for an
// image-only queued entry - see reconcilePendingEntries below).
export function imagePlaceholder(count: number): string {
  if (count === 1) return "[image]";
  if (count > 1) return `[${count} images]`;
  return "";
}

// The synthetic label a file-only entry displays. Mirrors the daemon's own
// queue preview (agent/session_queue.go's queuedEntryPreviewLine): images win
// when a row carries both kinds, files speak only when there are no images.
export function filePlaceholder(count: number): string {
  if (count === 1) return "[file]";
  if (count > 1) return `[${count} files]`;
  return "";
}

// The inverse of imagePlaceholder for a daemon queue preview. The preview is a
// wire string, so its grammar stays next to the composer that writes it.
export function parseImagePlaceholder(preview: string | undefined): number {
  if (!preview) return 0;
  const normalized = preview.trim();
  if (normalized === imagePlaceholder(1)) return 1;
  const match = /^\[(\d+) images\]$/.exec(normalized);
  return match ? Number(match[1]) : 0;
}

// queueEntryPreviewText is the one label computation used for BOTH a real
// queue row's fallback text and a pending entry's display/matching text:
// normalized text wins whenever non-blank; only a blank (or whitespace-only)
// text falls back to the image placeholder. The label is a MATCHING KEY
// between a queued daemon row and its optimistic pending row, not just a
// display choice.
export function queueEntryPreviewText(text: string, imageCount: number): string {
  const normalized = normalizeText(text);
  return normalized || imagePlaceholder(imageCount);
}

// skillMarkers renders an entry's canonical skill selections for display and
// copy: the name is the selection's whole user-visible identity - the part of
// an entry that is distinct from its typed text. Without it a skill-only entry
// previews blank and copies as an empty string.
//
// One definition shared by the projection's durable, daemon and pending rows,
// so every representation of the same submission names a selection
// identically.
export function skillMarkers(names: readonly string[]): string {
  return names.map((name) => `[skill: ${name}]`).join(" ");
}

// The one entry-body composition the pending stack renders. The bubble body
// keeps the entry's own line structure: an indented code block renders
// flattened by neither this nor the delivered form, and the daemon's queue
// preview is a label, not the body. Only the ends trim; interior whitespace
// survives. Contentless input still composes to "" - the matching-key
// contract queueEntryPreviewText carries above.
export function pendingEntryPreview(entry: {
  text: string;
  imageCount: number;
  fileCount?: number;
  skillNames: readonly string[];
  commandNames?: readonly string[];
}): string {
  return [
    entry.text.trim() || imagePlaceholder(entry.imageCount) || filePlaceholder(entry.fileCount ?? 0),
    skillMarkers(entry.skillNames),
    commandMarkers(entry.commandNames ?? []),
  ]
    .filter((part) => part !== "")
    .join(" ");
}

// One index of the daemon's queue arrays, canonicalized. Both the pending
// projection and the web store's carried-row registry read the wire shape
// through here so the two cannot disagree about text, previews, or selections.
export function queueEntryAt(
  queue: {
    ids?: readonly string[];
    clientMutationIds?: readonly string[];
    texts?: readonly string[];
    preview?: readonly string[];
    skillNames?: readonly (readonly string[])[];
    commandNames?: readonly (readonly string[])[];
    imageCounts?: readonly number[];
    fileCounts?: readonly number[];
  },
  index: number,
): {
  entryId: string | undefined;
  clientMutationId: string | undefined;
  fullText: string | undefined;
  text: string;
  preview: string | undefined;
  imageCount: number;
  fileCount: number;
  skillNames: string[];
  commandNames: string[];
} {
  const fullText = queue.texts?.[index];
  const preview = queue.preview?.[index];
  // A preview is the daemon's compact label, so a literal text message whose
  // own text IS "[image]" must not classify its row as image-bearing: the
  // placeholder grammar speaks only when no full text says otherwise.
  // The wire's per-entry ImageCounts is authoritative; the preview's
  // placeholder grammar is the old-daemon fallback, and it speaks only
  // when no full text says otherwise.
  const imageCount =
    queue.imageCounts?.[index] ??
    (fullText === undefined || fullText.trim() === "" ? parseImagePlaceholder(preview) : 0);
  return {
    entryId: queue.ids?.[index],
    clientMutationId: queue.clientMutationIds?.[index],
    fullText,
    text: fullText ?? preview ?? "",
    preview,
    imageCount,
    fileCount: queue.fileCounts?.[index] ?? 0,
    skillNames: canonicalSkillNames(queue.skillNames?.[index] ?? []),
    commandNames: canonicalSkillNames(queue.commandNames?.[index] ?? []),
  };
}

// Whether input is on its way that opens a turn on a session that reads idle:
// deriveSendQueueAvailability's tier 6 input. A fast second message is composed
// while the thread still reads idle, and belongs in the queue behind the first.
//
// Whatever waits in the outbox counts, whichever tab wrote it: the tabs share
// one outbox, sent in one order, so it goes out ahead of a message written now.
// An accepted send of this client counts until the session reflects it, and an
// accepted queued message until the session shows it. From then on the session
// orders its queue, and a plain send may have to run ahead of what a Stop
// parked, a start behind it included.
//
// Input the session accepted from another client never counts: a routing
// decision must not follow another tab's or the TUI's. It is fromThisClient,
// not entry.source, that says whose a send is, because a hydrate landing
// mid-send re-describes this client's own unsettled send as "authoritative".
// blockedUnknown counts: the response was lost, so its turn may already be
// running. What never runs does not count (isOver).
//
// The answer is "held" when the session already has all of it: sends that wait
// in a session that shut down before running them, and accepted queued
// messages. They still come first, so a message behind them queues; but they
// are not on their way, so none of them is the send that resumes the session.
export type PendingSend = "none" | "held" | "sending";

export function ownPendingSend(entries: readonly PendingTurnEntry[] | null | undefined): PendingSend {
  const unshownQueue = (entry: PendingTurnEntry) => entry.method === "queue" && entry.source === "optimistic";
  const ahead = (entries ?? []).filter(
    (entry) =>
      !isOver(entry) &&
      !entry.behindParked &&
      (entry.source === "outbox" || (entry.fromThisClient && (entry.method === "send" || unshownQueue(entry)))),
  );
  if (ahead.length === 0) return "none";
  return ahead.every((entry) => entry.state === "held" || unshownQueue(entry)) ? "held" : "sending";
}

// No turn can be running or coming because of these: Stop wrote a canceled
// row's cancellation before dispatch, and an ended one's turn is over.
function isOver(entry: PendingTurnEntry): boolean {
  return entry.state === "canceled" || entry.state === "ended";
}

// Whether THIS client has any composer input still unresolved, for Retry's
// repeated-press guard. Ordinary routing can put the shared continuation on
// either turn/start or turn/queue, so both count; steering a message is not a
// submitted turn input and neither is a drain or promote. The payload need not
// be a continuation: any unresolved submission of this client's blocks a
// second Retry from acting on a stale failure.
//
// This is not readiness. Null or undefined entries mean the pending read has
// not answered yet, so a false result here is not proof the read completed;
// the caller loads that state from its owner. Ordinary composer routing asks
// ownPendingSend above instead.
export function ownPendingTurnInput(entries: readonly PendingTurnEntry[] | null | undefined): boolean {
  return (entries ?? []).some(
    (entry) => (entry.method === "send" || entry.method === "queue") && entry.fromThisClient && !isOver(entry),
  );
}

const DEFAULT_MAX_DISPLAY_LENGTH = 140;

// The client-side visual cap layered on top of the daemon's own first-line
// truncation - independent of and smaller than
// most real messages, so this mostly matters for a single very long line.
// It is the same head truncation clip performs, so a cut inside a surrogate
// pair drops the pair whole rather than rendering a lone half.
export function truncateForDisplay(text: string, max: number = DEFAULT_MAX_DISPLAY_LENGTH): string {
  return clip(text, max);
}

export function commandMarkers(names: readonly string[]): string {
  return names.map((name) => `[command: ${name}]`).join(" ");
}

// Known values sort first, ascending; undefined sorts last. Shared by the
// durable-entry sort and the pending projection's ordering by time.
export function compareKnownNumber(left: number | undefined, right: number | undefined): number {
  if (left === undefined && right === undefined) return 0;
  if (left === undefined) return 1;
  if (right === undefined) return -1;
  return left - right;
}

// Where the session has each accepted input in its order, by mutation id and
// by the ids of the queue entries the input took. A list whose reserved turns
// do not ascend comes from a daemon that sorts it by id: it places nothing. An
// input without a turn waits in the queue, which has its own order.
export function sessionPlaces(pending: readonly PendingMutation[] | undefined): ReadonlyMap<string, number> {
  const places = new Map<string, number>();
  let last = 0;
  for (const [index, mutation] of (pending ?? []).entries()) {
    if (!mutation.turnId) continue;
    const reserved = Number(/^turn_m(\d+)$/.exec(mutation.turnId)?.[1] ?? last);
    if (reserved < last) return new Map();
    last = reserved;
    for (const id of [mutation.clientMutationId, ...(mutation.queueEntryIds ?? [])]) places.set(id, index);
  }
  return places;
}

// The number each item sorts by before any time does. An item the session has
// placed keeps that place, whatever its own time says. Any other item shares
// the number of the first placed one known to be written after it, or comes
// after them all when there is none. Times therefore only decide between items
// that share a number, which keeps the order total.
export function sessionSeats<T>(
  items: readonly T[],
  placeOf: (item: T) => number | undefined,
  writtenBefore: (item: T, other: T) => boolean,
): ReadonlyMap<T, number> {
  const placed = items.flatMap((item) => {
    const place = placeOf(item);
    return place === undefined ? [] : [{ item, place }];
  });
  return new Map(
    items.map((item) => [
      item,
      placeOf(item) ??
        Math.min(
          Number.MAX_SAFE_INTEGER,
          ...placed.filter((other) => writtenBefore(item, other.item)).map((other) => other.place),
        ),
    ]),
  );
}

interface TextualInput {
  text: string;
  skillNames: string[];
  commandNames: string[];
}

export function textualInput(input: readonly InputItem[] | undefined): TextualInput {
  return {
    text:
      input
        ?.filter((item): item is InputItem & { text: string } => item.type === "text" && typeof item.text === "string")
        .map((item) => item.text)
        .join("\n") ?? "",
    skillNames: canonicalSkillNames(
      input
        ?.filter((item): item is InputItem & { name: string } => item.type === "skill" && typeof item.name === "string")
        .map((item) => item.name),
    ),
    commandNames: canonicalSkillNames(
      input
        ?.filter(
          (item): item is InputItem & { name: string } => item.type === "command" && typeof item.name === "string",
        )
        .map((item) => item.name),
    ),
  };
}

function inputPreview(input: InputItem[] | undefined): TextualInput & { imageCount: number; fileCount: number } {
  const content = textualInput(input);
  const imageCount = input?.filter((item) => item.type === "image").length ?? 0;
  const fileCount = input?.filter((item) => item.type === "file").length ?? 0;
  return { ...content, imageCount, fileCount };
}

type PendingRecord = MutationOutboxRecord | MutationOptimisticRecord;

export function outboxInput(record: MutationRecord): InputItem[] | undefined {
  const display = record.optimisticDisplay;
  if (display && typeof display === "object" && "input" in display && Array.isArray(display.input)) {
    return display.input as InputItem[];
  }
  return Array.isArray(record.payload.input) ? (record.payload.input as InputItem[]) : undefined;
}

// A durable record's display parts, through the same extraction every
// projected pending entry uses: the optimisticDisplay.input carries a
// promoted row's composed content (its wire params carry only the queue
// position), so it is preferred over the payload input every other method
// populates. The surfaces that render or copy a durable row directly read
// this, so a durable row and its optimistic twin can never compose the same
// message differently.
export function outboxRecordPreview(record: PendingRecord): {
  text: string;
  imageCount: number;
  fileCount: number;
  skillNames: string[];
  commandNames: string[];
} {
  return inputPreview(outboxInput(record));
}

// The transcript-item half of the reflected-identity rule, shared by the
// reflected set below and the pending projection's retirement check. A caller
// may name the turns to scan: a delta read names only changed rows, so its
// held identities come from the recorded history turns, not the display.
// A fresh set every call, deliberately: callers that need to test membership
// against extra identities add to the result (settleConsumedFromModel), so a
// shared instance would corrupt every later read of the same model. The
// pending store memoizes its own copy in transcriptIdsFor when it needs one.
export function transcriptMutationIds(
  model: ThreadModel | undefined,
  turns: readonly TurnModel[] | undefined = model?.turns,
): Set<string> {
  const ids = new Set<string>();
  for (const turn of turns ?? []) {
    for (const item of turn.items) {
      const clientMutationId = (item as typeof item & { clientMutationId?: string }).clientMutationId;
      if (clientMutationId) ids.add(clientMutationId);
    }
  }
  return ids;
}

// The conversation input ids a recorded user item speaks for. A promotion or
// drain records its own client mutation id but inherits the consumed queue
// entry's input ids, so this is what ties a delivered message back to the
// queue entry another client consumed. A daemon that does not send the field
// yields nothing, and callers fall back to identity matching.
export function recordedInputLineage(model: ThreadModel | undefined): Set<string> {
  const ids = new Set<string>();
  for (const turn of model?.turns ?? []) {
    for (const item of turn.items) {
      // Only an item that RENDERS as the user's own message is a replacement
      // the reader can see. A promotion or drain records type "steering" with
      // source "user", and SteeringItem draws that through UserMessageView, so
      // it counts. An agent or system steering item does not: it renders
      // inside the turn it steered, and retiring a carried row on it would drop
      // the only visible copy of the message.
      const rendersAsUserMessage = item.type === "userMessage" || (item.type === "steering" && item.source === "user");
      if (!rendersAsUserMessage) continue;
      for (const id of item.conversationInputIds ?? []) {
        ids.add(id);
      }
    }
  }
  return ids;
}

// The ONE home of the reflected-identity rule - which client mutation ids
// have landed in the live model (queue rows or transcript items). Both the
// pending reconciliation below and the held-steer announcements region
// consume it, so a departure's outcome classification can never diverge
// from reconcile's own settle rule.
export function reflectedMutationIds(model: ThreadModel | undefined): Set<string> {
  const ids = new Set(model?.queue?.clientMutationIds ?? []);
  for (const id of transcriptMutationIds(model)) ids.add(id);
  return ids;
}

// Every delivered SOURCE identity a model proves: a recorded item's own id
// (normal consumption records the source's id with no lineage - the Go
// transcript projection omits it there), plus the conversation-input lineage
// a recorded replacement item carries (a promotion or drain inheriting its
// consumed entry's input). A queue entry's own id is NOT here: still queued
// means NOT delivered, and a refused promote whose source remains queued (the
// index-shift refusal another client's removal causes) must keep its
// recovery. The one delivered-evidence truth every promote-recovery settle
// reads, so no call site computes a partial set of its own.
export function deliveredSourceIds(model: ThreadModel | undefined): Set<string> {
  const ids = transcriptMutationIds(model);
  for (const turn of model?.turns ?? []) {
    for (const item of turn.items ?? []) {
      for (const inputId of item.conversationInputIds ?? []) {
        if (inputId.startsWith("client:")) ids.add(inputId.slice("client:".length));
      }
    }
  }
  return ids;
}

// Every SETTLED source identity a model proves: the delivered identities
// above, plus the inputs the daemon names retired - a canceled queue entry
// will never deliver, so a promote recovery linked to it is dead the same
// way a delivered one is (a removed message must not resurrect as refused
// work). An edited recovery never rides this set: the storage's own
// compositionRevision check preserves it there.
export function settledSourceIds(model: ThreadModel | undefined): Set<string> {
  const ids = deliveredSourceIds(model);
  for (const inputId of model?.conversationProvenance?.retiredInputs ?? []) {
    ids.add(inputId.startsWith("client:") ? inputId.slice("client:".length) : inputId);
  }
  return ids;
}

function outboxEntry(
  record: PendingRecord,
  isOwnMutationRecord: (record: { originClientId?: string }) => boolean,
): PendingTurnEntry | undefined {
  const method = composerVerb(record.method);
  if (!method) return undefined;
  // A superseded row is settled terminal work: its send lives in the fresh
  // row a mint or reconcile queued (which projects on its own), so the dead
  // predecessor leaves every pending surface - it is not a pending entry in
  // any state.
  if (record.state === "superseded") return undefined;
  const preview = inputPreview(outboxInput(record));
  // A receipt or pending projection names the entry a command owns. An active
  // promotion also names the entry it is replacing so the queue row hides
  // behind it while the command is in flight. A canceled promotion never
  // consumed the entry and must keep its own row.
  const queueEntryId =
    record.queueEntryIds?.[0] ??
    (method === "promote" && record.state !== "canceled" ? record.payload.expectedEntryId : undefined);
  const queueRevision = method === "drain" ? record.payload.expectedQueueRevision : undefined;
  return {
    id: record.clientMutationId,
    ref: record.targetRef,
    method,
    ...preview,
    createdAt: record.createdAt,
    state: record.state,
    source: record.state === "accepted" ? "optimistic" : "outbox",
    // The outbox is shared per origin, so a durable record is this client's
    // own submission only when it is unattributed (predates the owner field)
    // or names this client - an accepted send of another client's must not
    // claim tier-6 routing here.
    fromThisClient: isOwnMutationRecord(record),
    ...(typeof queueEntryId === "string" ? { queueEntryId } : {}),
    ...(typeof queueRevision === "number" ? { queueRevision } : {}),
  };
}

// The place the session accepted an input in: the N of its "turn_m<N>".
function acceptedPlace(mutation: PendingMutation): number | undefined {
  const digits = /^turn_m(\d+)$/.exec(mutation.turnId ?? "")?.[1];
  return digits === undefined ? undefined : Number(digits);
}

// Whether an accepted start waits behind something a Stop parked, instead of
// beginning a turn of its own. A session at rest holds only what is parked: a
// queued message, or a person's steer. Another session's message is never in
// `pendingMutations`, and a start does not wait for it.
function startsBehindParked(model: ThreadModel | undefined, start: PendingMutation): boolean {
  if (!model || start.method !== "turn/start" || start.executionState !== "accepted") return false;
  if (!isSessionResting(model.status.type)) return false;
  if (isQueueParked(model.status.type, model.queue?.depth ?? 0) && !model.startsDue?.includes(start.clientMutationId))
    return true;
  const place = acceptedPlace(start);
  return (model.pendingMutations ?? []).some((other) => {
    const verb = composerVerb(other.method);
    if (other.executionState !== "accepted" || (verb !== "steer" && verb !== "drain" && verb !== "promote"))
      return false;
    const ahead = acceptedPlace(other);
    return ahead !== undefined && place !== undefined && ahead < place;
  });
}

function authoritativeState(executionState: string, held: boolean): PendingTurnState {
  if (executionState === "failureRecording") return "ended";
  if (held) return "held";
  return executionState === "claimed" ? "claimed" : "accepted";
}

function authoritativeEntry(
  ref: string,
  mutation: PendingMutation,
  fromThisClient: boolean,
  submittedHere: ReadonlyMap<string, number>,
  durableCreatedAt: number | undefined,
  shutDown: boolean,
  behindParked: boolean,
): PendingTurnEntry | undefined {
  const method = composerVerb(mutation.method);
  if (!method) return undefined;
  return {
    id: mutation.clientMutationId,
    ref,
    method,
    ...inputPreview(mutation.input),
    // The wire's PendingMutation carries no timestamp. Prefer this client's
    // page-session carrier after settle; while a matching durable record
    // exists, its timestamp is known regardless of which client submitted it.
    createdAt: submittedHere.get(mutation.clientMutationId) ?? durableCreatedAt,
    state: authoritativeState(mutation.executionState, shutDown || behindParked),
    source: "authoritative",
    fromThisClient,
    ...(behindParked ? { behindParked } : {}),
  };
}

// Pending presentation is identity based. The durable outbox owns transport
// ambiguity; a separate durable optimistic record owns accepted but
// not-yet-reflected input until pendingMutations, queue, or transcript state
// replaces it.
//
// submittedHere is the id -> createdAt map of the mutations this client
// itself submitted (the host's pending-turns store owns it). The durable
// records answer that for as long as they exist, and they do not outlast the
// hydrate that reports the same id: publishing a read settles every
// authoritative identity out of durable storage (the host's own
// reconcileIdentities). This map is what carries provenance past that
// settlement - the `fromThisClient` carrier, widened to also carry
// `createdAt` across the settle.
//
// isOwnMutationRecord is the host's ClientIdentity capability
// (createClientIdentity's own method in records.ts) - required, not
// defaulted: a partial "unattributed only" stand-in here would silently
// diverge from that rule's "or names this client" branch the moment a real
// caller's own submission carries an originClientId.
export function reconcilePendingEntries(
  ref: string,
  outbox: PendingRecord[],
  model: ThreadModel | undefined,
  submittedHere: ReadonlyMap<string, number>,
  isOwnMutationRecord: (record: { originClientId?: string }) => boolean,
  consumedQueueEntries?: readonly ConsumedQueueEntry[],
): PendingTurnEntry[] {
  const reflected = reflectedMutationIds(model);
  const entries = new Map<string, PendingTurnEntry>();

  for (const record of outbox) {
    // Key the durable side by the record's effective wire id - the same key
    // space the daemon's feed names - and let a reflected feed id retire a
    // durable replacement that carries it: a replacement owns a fresh storage
    // key while traveling under its predecessor's wire id, and any other
    // keying projects the one composition twice. The entry's own id stays
    // the storage key; only the projection's identity is the wire id.
    const wireId = effectiveWireId(record);
    // A retargeted resend targets the destination a peer chose while the
    // pane that authored it stays its displayedRef: presentation follows
    // the displayed ref (the same association the blocked, canceled and
    // recovery selectors carry), so the author keeps seeing their
    // in-flight work. Submission routing reads the record's own targetRef
    // and never this filter. displayedRef is an outbox-record field - an
    // optimistic (accepted) snapshot never carries it, so the read narrows.
    const displayedHere = "displayedRef" in record ? record.displayedRef : undefined;
    if ((record.targetRef !== ref && displayedHere !== ref) || reflected.has(wireId)) continue;
    const entry = outboxEntry(record, isOwnMutationRecord);
    if (entry) entries.set(wireId, entry);
  }

  // A consumed queue row still awaiting its authoritative replacement: the
  // registry (consumedQueueEntriesFor) keeps it after thread/queueChanged
  // removes the queue row and before hydration supplies the pending mutation
  // or transcript item, so the message never vanishes for that window. A row
  // the model reflects, or that the queue still names, retires here exactly
  // as the pending-message projection retires it.
  const queuedEntryIds = new Set(model?.queue?.ids ?? []);
  for (const carried of consumedQueueEntries ?? []) {
    if (queuedEntryIds.has(carried.entryId)) continue;
    if (entries.has(carried.entryId)) continue;
    if (entries.has(carried.clientMutationId)) continue;
    if (reflected.has(carried.clientMutationId)) continue;
    entries.set(carried.entryId, {
      id: carried.entryId,
      ref,
      method: "queue",
      text: carried.text,
      imageCount: carried.imageCount,
      fileCount: carried.fileCount ?? 0,
      skillNames: [...carried.skillNames],
      commandNames: [...carried.commandNames],
      createdAt: submittedHere.get(carried.clientMutationId),
      state: "submitting",
      source: "authoritative",
      // The daemon accepted this entry into a mutation this client may not
      // have submitted; provenance stays the registry's own answer.
      fromThisClient: submittedHere.has(carried.clientMutationId),
    });
  }

  const shutDown = SHUT_DOWN_STATUSES.has(model?.status.type ?? "");
  for (const mutation of model?.pendingMutations ?? []) {
    if (reflected.has(mutation.clientMutationId)) continue;
    // An entry already placed came from a durable record - which may be
    // another client's, since the outbox is shared - so the daemon's
    // projection inherits THAT entry's provenance and timestamp rather than
    // assuming every durable record is this client's. No durable record means
    // submittedHere is the only provenance and timestamp carrier for the id.
    const existing = entries.get(mutation.clientMutationId);
    const fromThisClient = existing ? existing.fromThisClient : submittedHere.has(mutation.clientMutationId);
    const entry = authoritativeEntry(
      ref,
      mutation,
      fromThisClient,
      submittedHere,
      existing?.createdAt,
      shutDown,
      startsBehindParked(model, mutation),
    );
    if (entry) entries.set(entry.id, entry);
  }

  // What the session holds stands in its order, and the rest around it by
  // time: known createdAt first, ascending, unknown after them. The stable sort
  // keeps array order for equal createdAt - a same-millisecond double-submit
  // keeps submission order in-session, an accepted corner. No entry here is
  // a queue row, so no queue position applies; projectPendingMessages places
  // these entries around the session's queue.
  const places = sessionPlaces(model?.pendingMutations);
  const placeById = new Map([...entries].map(([wireId, entry]) => [entry, places.get(wireId)]));
  const sorted = [...entries.values()];
  const seats = sessionSeats(
    sorted,
    (entry) => placeById.get(entry),
    (entry, other) => other.createdAt !== undefined && compareKnownNumber(entry.createdAt, other.createdAt) < 0,
  );
  return sorted.sort(
    (left, right) =>
      compareKnownNumber(seats.get(left), seats.get(right)) || compareKnownNumber(left.createdAt, right.createdAt),
  );
}
