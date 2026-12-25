// One row per user message, across every place an undelivered message can
// live: the local outbox/optimistic/recovery stores, the daemon's input queue,
// and the daemon's pending executions. The transcript item is the only thing
// that retires a row; queue and pending-execution frames update it, never
// remove it. This is the projection the session's pending stack renders.
//
// `reconcilePendingEntries` remains the transport/routing reconciliation
// (ownPendingSend, Retry eligibility, composer routing). This module builds on
// the same identity rule and adds the queue merge, the drain/promote
// suppression, images, and the visible-delivery retirement the stack needs.

import type { ComposerMention } from "../../composerInput";
import { canonicalSkillNames } from "../../composerInput";
import { hasForeignHarness, type ThreadModel } from "../../model";
import { isQueueParked, isTurnActive, SHUT_DOWN_STATUSES } from "../../submitRouting";
import type { InputItem, PendingMutation } from "../../types.gen";
import { composerVerb } from "./composerMethods";
import {
  commandMarkers,
  compareKnownNumber,
  normalizeText,
  outboxInput,
  type PendingMethod,
  parseImagePlaceholder,
  pendingEntryPreview,
  reconcilePendingEntries,
  recordedInputLineage,
  sessionPlaces,
  sessionSeats,
  skillMarkers,
  textualInput,
  transcriptMutationIds,
} from "./pendingEntries";
import type {
  MutationAttachmentRef,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryKind,
  MutationRecoveryRecord,
} from "./records";
import { effectiveWireId } from "./records";

export type PendingMessageState =
  | "waiting"
  | "sending"
  | "queued"
  | "held"
  | "steering"
  | "delivering"
  | "uncertain"
  | "canceled"
  | "ended"
  | "refused"
  | "orphaned";

export interface PendingMessageImage {
  src: string;
  name?: string;
  // The attachment the served preview came from. A row promoted from another
  // client's queue names it instead of carrying bytes inline, so the promoted
  // row resolves the same preview the queue row already resolved.
  attachmentRefId?: string;
  contentSha?: string;
}

// What a preview resolves through: an attachment's identity, plus whatever
// byte carrier the host stages beside it (the web's `blob`). The identity
// alone is enough for a host to answer with a URL it already resolved, so the
// descriptive fields stay optional rather than invented for a caller that
// only has an identity to spend.
export type PendingPreviewAttachment = Pick<MutationAttachmentRef, "presentationId"> &
  Partial<Omit<MutationAttachmentRef, "presentationId">> & { blob?: unknown };

export interface PendingMessageFile {
  name: string;
  mediaType?: string;
  size?: number;
  marker?: number;
  // The daemon projection's attachment reference (the staged upload's path
  // on the serving host) and content hash. A row staged on another client
  // names them so the client can fetch the bytes on demand, as a served image
  // preview names its own attachment identity.
  path?: string;
  sha?: string;
}

export interface PendingMessage<A extends MutationAttachmentRef = MutationAttachmentRef> {
  // The wire identity (`clientMutationId`) every owner shares. A legacy queue
  // row with no mutation id is keyed `queue:<entryId>` so it still renders
  // exactly once.
  id: string;
  // A queue source and the command consuming it have different wire ids.
  // Keep the source's rendering key while actions use the current owner.
  displayId?: string;
  ref: string;
  method: PendingMethod;
  state: PendingMessageState;
  text: string;
  // The bubble's display composition: `text` plus the image placeholder and
  // selection markers. Actions still use the raw `text`.
  displayText: string;
  // Whether `text` carries the full composed prose. A queue row on an older
  // daemon may only have the truncated preview, which must stay visible but is
  // not safe to restore into the composer.
  textComplete: boolean;
  images: PendingMessageImage[];
  imageCount: number;
  files: PendingMessageFile[];
  fileCount: number;
  skillNames: string[];
  commandNames: string[];
  mentions?: readonly ComposerMention[];
  createdAt?: number;
  intentSequence?: number;
  fromThisClient: boolean;
  // The live queue position, when this row is backed by a daemon queue entry.
  // Cancel and promote send it with the entry id.
  queueIndex?: number;
  queueEntryId?: string;
  // The queue entries a drain or promote consumes; those queue rows are
  // represented by this row instead of rendering beside it.
  queueEntryIds: string[];
  queueRevision?: number;
  recoveryKind?: MutationRecoveryKind;
  reason?: string;
  // Controls carry no editable composition. Their durable state determines
  // whether the action layer offers Retry or Dismiss.
  interrupt?: boolean;
  // These operations name controls, not messages to edit or resend.
  controlFailure?: "cancel" | "clear";
  // The durable source this row came from, for the action layer. At most one
  // of these describes a given position in the wire family; recovery wins.
  outbox?: MutationOutboxRecord<A>;
  optimistic?: MutationOptimisticRecord<A>;
  recovery?: MutationRecoveryRecord<A>;
}

export interface PendingMessagesInput<A extends MutationAttachmentRef = MutationAttachmentRef> {
  ref: string;
  outbox: readonly MutationOutboxRecord<A>[];
  optimistic: readonly MutationOptimisticRecord<A>[];
  recovery: readonly MutationRecoveryRecord<A>[];
  // Previous rows supply identity links only. Their content and action owners
  // cannot create a row that the current inputs no longer contain.
  previousMessages?: readonly PendingMessage<A>[];
  // Queue entries this client saw consumed by another client's transition but
  // never owned locally. Their content has no other durable copy here, so they
  // stay visible until an authoritative snapshot names their replacement.
  consumedQueueEntries?: readonly ConsumedQueueEntry[];
  model: ThreadModel | undefined;
  // Ids the client has already seen as delivered. A later bounded read that
  // drops the item cannot resurrect the row, unless the queue lists the message.
  deliveredHere?: ReadonlySet<string>;
  // The transcript identity set, when the caller already computed it for the
  // same model. Avoids a second full transcript walk per projection.
  transcriptIds?: ReadonlySet<string>;
  // The model's queue and pending mutations are current durable authority, not
  // a saved or partial snapshot.
  mutationStateAuthoritative?: boolean;
  // This model is still the one a successfully published authoritative
  // hydration produced. A queue-only frame clears it until the next snapshot.
  mutationSnapshotCurrent?: boolean;
  submittedHere?: ReadonlyMap<string, number>;
  isOwnMutationRecord: (record: { originClientId?: string }) => boolean;
  // Turns a dehydrated attachment into a display URL. The package names no
  // browser global, so the host's preview cache supplies this; an unresolved
  // attachment keeps its count but has no `images` entry.
  resolveAttachmentPreviewUrl?: (attachment: PendingPreviewAttachment) => string | undefined;
}

export interface ConsumedQueueEntry {
  entryId: string;
  // The queue command that produced this entry. A recorded item carrying this
  // identity proves the message landed; any other recorded item does not.
  clientMutationId: string;
  text: string;
  // False when the content came from the daemon's truncated preview.
  textComplete: boolean;
  imageCount: number;
  // File count is separate from `imageCount` because older daemons omit the
  // field entirely; a missing value reads as zero.
  fileCount?: number;
  skillNames: readonly string[];
  commandNames: readonly string[];
}

export { transcriptMutationIds };

interface InputContent {
  text: string;
  images: PendingMessageImage[];
  imageCount: number;
  files: PendingMessageFile[];
  fileCount: number;
  skillNames: string[];
  commandNames: string[];
  mentions: ComposerMention[];
}

// The same input array is read by the base row and again when a queue row
// merges into it. The cache is per projection call - a WeakMap here once kept
// one caller's resolved preview URLs and leaked them into the next call - and
// each entry carries the attachment table its own family supplied.
const NO_INPUT: readonly InputItem[] = [];

interface InputContentContext<A extends MutationAttachmentRef> {
  attachments: readonly A[] | undefined;
  resolveAttachmentPreviewUrl: ((attachment: PendingPreviewAttachment) => string | undefined) | undefined;
  cache: Map<readonly InputItem[], InputContent>;
}

function metadataNumber(value: string | undefined): number | undefined {
  if (value === undefined) return undefined;
  const parsed = Number(value);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : undefined;
}

// A dehydrated wire or outbox item carries no bytes. Its marker (from
// metadata) names the local attachment it was built from; when the daemon
// strips metadata, the item's order among attachments of the same kind is the
// fallback, matching the input builder's push order.
function attachmentForItem<A extends MutationAttachmentRef>(
  item: InputItem,
  kind: "image" | "file",
  ordinal: number,
  attachments: readonly A[] | undefined,
): A | undefined {
  const marker = metadataNumber(item.metadata?.marker);
  if (marker !== undefined && attachments) {
    const matched = attachments.find(
      (attachment) => attachment.marker === marker && (attachment.kind ?? "image") === kind,
    );
    if (matched) return matched;
  }
  return attachments?.filter((attachment) => (attachment.kind ?? "image") === kind)[ordinal];
}

// A promoted row may name the attachment its preview came from without holding
// an attachment table for it (a queue row staged on another client). The
// identity is enough to ask the host for the URL it already resolved.
function previewAttachmentFromItem(item: InputItem): PendingPreviewAttachment | undefined {
  const presentationId = item.metadata?.attachmentRefId;
  if (presentationId === undefined || presentationId === "") return undefined;
  const marker = metadataNumber(item.metadata?.marker);
  const name = item.name?.trim();
  const contentSha = item.metadata?.contentSha;
  return {
    presentationId,
    ...(marker === undefined ? {} : { marker }),
    ...(name === undefined || name === "" ? {} : { name }),
    ...(item.mediaType === undefined ? {} : { mediaType: item.mediaType }),
    ...(contentSha === undefined || contentSha === "" ? {} : { contentSha }),
  };
}

function pendingMessageFile<A extends MutationAttachmentRef>(
  item: InputItem,
  attachment: A | undefined,
): PendingMessageFile {
  const mediaType = item.mediaType ?? attachment?.mediaType;
  const size = metadataNumber(item.metadata?.size) ?? attachment?.size;
  const marker = metadataNumber(item.metadata?.marker) ?? attachment?.marker;
  const name = item.name?.trim() || attachment?.name?.trim() || "file";
  const path = item.path?.trim();
  const sha = item.metadata?.sha?.trim();
  return {
    name,
    ...(mediaType !== undefined ? { mediaType } : {}),
    ...(size !== undefined ? { size } : {}),
    ...(marker !== undefined ? { marker } : {}),
    ...(path !== undefined && path !== "" ? { path } : {}),
    ...(sha !== undefined && sha !== "" ? { sha } : {}),
  };
}

function inputContent<A extends MutationAttachmentRef>(
  input: readonly InputItem[],
  context: InputContentContext<A>,
): InputContent {
  const cached = context.cache.get(input);
  if (cached) return cached;
  const content = textualInput(input);
  const images: PendingMessageImage[] = [];
  const files: PendingMessageFile[] = [];
  const mentions: ComposerMention[] = [];
  let imageIndex = 0;
  let fileIndex = 0;
  for (const item of input) {
    if (item.type === "image") {
      const attachment = attachmentForItem(item, "image", imageIndex, context.attachments);
      imageIndex += 1;
      const name = item.name?.trim() || attachment?.name;
      if (typeof item.data === "string") {
        images.push({
          src: `data:${item.mediaType ?? attachment?.mediaType ?? "image/png"};base64,${item.data}`,
          ...(name ? { name } : {}),
        });
      } else {
        const source = attachment ?? previewAttachmentFromItem(item);
        const src = source ? context.resolveAttachmentPreviewUrl?.(source) : undefined;
        if (source !== undefined && src !== undefined) {
          images.push({
            src,
            ...(name ? { name } : {}),
            attachmentRefId: source.presentationId,
            ...(source.contentSha === undefined ? {} : { contentSha: source.contentSha }),
          });
        }
      }
    } else if (item.type === "file") {
      files.push(pendingMessageFile(item, attachmentForItem(item, "file", fileIndex, context.attachments)));
      fileIndex += 1;
    }
    for (const mention of item.mentions ?? []) {
      if (mention.kind === "skill" || mention.kind === "command") {
        mentions.push({ kind: mention.kind, name: mention.name, offset: mention.offset });
      }
    }
  }
  const result = {
    ...content,
    images,
    imageCount: imageIndex,
    files,
    fileCount: files.length,
    mentions,
  };
  context.cache.set(input, result);
  return result;
}

// Pending rows render the actual image bytes when they have them, so the
// composer's text-only `[image]` placeholder is only for a queue row whose
// bytes this client does not hold.
function composeDisplayText(
  text: string,
  images: readonly PendingMessageImage[],
  imageCount: number,
  skillNames: readonly string[],
  commandNames: readonly string[],
  fileCount: number,
): string {
  return pendingEntryPreview({
    text,
    imageCount: images.length > 0 ? 0 : imageCount,
    fileCount,
    skillNames,
    commandNames,
  });
}

// A preview-only legacy row still carries the daemon's selection arrays. The
// named markers replace a synthetic selection-only preview, while literal user
// text keeps its own brackets.
function legacyQueueDisplayText(text: string, skillNames: readonly string[], commandNames: readonly string[]): string {
  const namedMarkers = [skillMarkers(skillNames), commandMarkers(commandNames)].filter(Boolean).join(" ");
  const genericSelection = namedMarkers !== "" && /^\[\d*\s*(skills?|commands?)\]$/i.test(text.trim());
  return [genericSelection ? "" : text, namedMarkers].filter((part) => part !== "").join(" ");
}

function sameStrings(left: readonly string[], right: readonly string[]): boolean {
  return left.length === right.length && left.every((value, index) => value === right[index]);
}

interface LocalFamily<A extends MutationAttachmentRef> {
  outbox?: MutationOutboxRecord<A>;
  optimistic?: MutationOptimisticRecord<A>;
  recovery?: MutationRecoveryRecord<A>;
}

function addLocal<A extends MutationAttachmentRef>(
  families: Map<string, LocalFamily<A>>,
  record: MutationRecord<A>,
): void {
  const id = effectiveWireId(record);
  const family = families.get(id) ?? {};
  if ("recoveryKind" in record) family.recovery = record as MutationRecoveryRecord<A>;
  else if ("state" in record && record.state === "accepted") family.optimistic = record as MutationOptimisticRecord<A>;
  else {
    // A reopened send's live record keeps its place in the order, so its
    // retired copy can come after it. The live record owns the row and its
    // controls.
    const outbox = record as MutationOutboxRecord<A>;
    if (outbox.state !== "superseded" || !family.outbox) family.outbox = outbox;
  }
  families.set(id, family);
}

function familyRecord<A extends MutationAttachmentRef>(
  family: LocalFamily<A> | undefined,
): MutationRecord<A> | undefined {
  return family?.recovery ?? family?.outbox ?? family?.optimistic;
}

function familyCreatedAt<A extends MutationAttachmentRef>(family: LocalFamily<A> | undefined): number | undefined {
  return familyRecord(family)?.createdAt;
}

function familyInput<A extends MutationAttachmentRef>(family: LocalFamily<A> | undefined): InputItem[] | undefined {
  const record = familyRecord(family);
  if (!record) return undefined;
  const input = outboxInput(record) ?? [];
  return input.length > 0 ? input : undefined;
}

// The durable attachments a dehydrated input item is enriched from. A wire
// projection that strips bytes still names enough to pair the item back to
// the record the client stored; a daemon that predates the pending file size
// names no size here, and the item keeps its own.
function familyAttachments<A extends MutationAttachmentRef>(
  family: LocalFamily<A> | undefined,
): readonly A[] | undefined {
  const record = familyRecord(family);
  return record && record.attachments.length > 0 ? record.attachments : undefined;
}

function withoutEditedRecovery<A extends MutationAttachmentRef>(
  family: LocalFamily<A> | undefined,
): LocalFamily<A> | undefined {
  return family?.recovery && (family.recovery.compositionRevision ?? 0) > 0
    ? { ...family, recovery: undefined }
    : family;
}

function recoveryRowId(recovery: MutationRecoveryRecord): string {
  const wireId = effectiveWireId(recovery);
  const revision = recovery.compositionRevision ?? 0;
  return revision > 0 ? `${wireId}:edited:${recovery.clientMutationId}:${revision}` : wireId;
}

function methodState(method: PendingMethod, claimed: boolean): PendingMessageState {
  if (claimed) return "delivering";
  switch (method) {
    case "send":
      return "sending";
    case "queue":
      return "queued";
    case "steer":
    case "drain":
    case "promote":
      return "steering";
  }
}

function entryState(state: string, method: PendingMethod): PendingMessageState {
  switch (state) {
    case "claimed":
      return methodState(method, true);
    case "held":
      // Queued or not, the message runs when the session resumes. A steer keeps
      // its own state, which already waits for the next turn.
      return method === "send" || method === "queue" ? "held" : methodState(method, false);
    case "blockedUnknown":
      return "uncertain";
    case "canceled":
      return "canceled";
    case "ended":
      return "ended";
    default:
      return methodState(method, false);
  }
}

function durableState<A extends MutationAttachmentRef>(
  family: LocalFamily<A> | undefined,
  authoritative: PendingMessageState | undefined,
): PendingMessageState | undefined {
  const recovery = family?.recovery;
  if (recovery) return recovery.recoveryKind === "orphaned" ? "orphaned" : "refused";
  const outbox = family?.outbox;
  if (outbox?.state === "blockedUnknown") return "uncertain";
  if (outbox?.state === "canceled") return "canceled";
  if (authoritative) return authoritative;
  if (outbox?.state === "submitting") return outbox.attempted === false ? "waiting" : "sending";
  if (family?.optimistic) {
    // The daemon no longer lists the execution and the transcript has not
    // shown the item yet: the message is on its way, not gone.
    return "delivering";
  }
  return undefined;
}

// True when this client's own durable record says the message already ended:
// Stop canceled it, or delivery became unknown to the point that the row must
// keep its own state. The daemon's queue can still list the entry, so the
// queue's own state is not the authority for these rows.
function locallyEnded<A extends MutationAttachmentRef>(row: PendingMessage<A>): boolean {
  return row.state === "canceled" || row.state === "uncertain";
}

function rowFromBase<A extends MutationAttachmentRef>(
  entry: {
    id: string;
    ref: string;
    method: PendingMethod;
    text: string;
    imageCount: number;
    fileCount?: number;
    skillNames: string[];
    commandNames?: string[];
    createdAt?: number;
    state: string;
    fromThisClient: boolean;
    queueEntryId?: string;
    queueRevision?: number;
  },
  families: Map<string, LocalFamily<A>>,
  pendingById: Map<string, PendingMutation>,
  inputCache: Map<readonly InputItem[], InputContent>,
  resolveAttachmentPreviewUrl: ((attachment: PendingPreviewAttachment) => string | undefined) | undefined,
): PendingMessage<A> {
  const family = families.get(entry.id);
  const baseFamily = withoutEditedRecovery(family);
  const pending = pendingById.get(entry.id);
  const input = pending?.input && pending.input.length > 0 ? pending.input : familyInput(baseFamily);
  const content = input
    ? inputContent(input, {
        attachments: familyAttachments(baseFamily),
        resolveAttachmentPreviewUrl,
        cache: inputCache,
      })
    : undefined;
  const text = content?.text ?? entry.text;
  const images = content?.images ?? [];
  const imageCount = content?.imageCount ?? entry.imageCount;
  const files = content?.files ?? [];
  const fileCount = content?.fileCount ?? entry.fileCount ?? 0;
  const skillNames = content?.skillNames ?? entry.skillNames;
  const commandNames = content?.commandNames ?? entry.commandNames ?? [];
  const familyEntry = familyRecord(baseFamily);
  const method = entry.method;
  const described = entryState(entry.state, method);
  const state = durableState(baseFamily, pending ? described : undefined) ?? described;
  const queueEntryIds = pending?.queueEntryIds ?? (entry.queueEntryId ? [entry.queueEntryId] : []);
  const localQueueEntryIds =
    baseFamily?.optimistic?.queueEntryIds ??
    baseFamily?.outbox?.queueEntryIds ??
    baseFamily?.recovery?.queueEntryIds ??
    [];
  return {
    id: entry.id,
    ref: entry.ref,
    method,
    state,
    text,
    displayText: composeDisplayText(text, images, imageCount, skillNames, commandNames, fileCount),
    textComplete: true,
    images,
    imageCount,
    files,
    fileCount,
    skillNames,
    commandNames,
    ...(content && content.mentions.length > 0 ? { mentions: content.mentions } : {}),
    ...(entry.createdAt !== undefined ? { createdAt: entry.createdAt } : {}),
    ...(familyEntry?.intentSequence !== undefined ? { intentSequence: familyEntry.intentSequence } : {}),
    fromThisClient: entry.fromThisClient,
    ...(entry.queueEntryId ? { queueEntryId: entry.queueEntryId } : {}),
    queueEntryIds: [...new Set([...queueEntryIds, ...localQueueEntryIds])],
    ...(entry.queueRevision !== undefined ? { queueRevision: entry.queueRevision } : {}),
    ...(baseFamily?.recovery
      ? {
          recoveryKind: baseFamily.recovery.recoveryKind,
          ...(baseFamily.recovery.recoveryReason !== undefined ? { reason: baseFamily.recovery.recoveryReason } : {}),
          recovery: baseFamily.recovery,
        }
      : {}),
    ...(family?.outbox ? { outbox: family.outbox } : {}),
    ...(family?.optimistic ? { optimistic: family.optimistic } : {}),
  };
}

function mergeQueueContent<A extends MutationAttachmentRef>(
  row: PendingMessage<A>,
  family: LocalFamily<A> | undefined,
  pending: PendingMutation | undefined,
  inputCache: Map<readonly InputItem[], InputContent>,
  resolveAttachmentPreviewUrl: ((attachment: PendingPreviewAttachment) => string | undefined) | undefined,
): PendingMessage<A> {
  const baseFamily = withoutEditedRecovery(family);
  const input = pending?.input ?? familyInput(baseFamily);
  if (input && input.length > 0) {
    const content = inputContent(input, {
      attachments: familyAttachments(baseFamily),
      resolveAttachmentPreviewUrl,
      cache: inputCache,
    });
    return {
      ...row,
      text: content.text,
      displayText: composeDisplayText(
        content.text,
        content.images,
        content.imageCount,
        content.skillNames,
        content.commandNames,
        content.fileCount,
      ),
      textComplete: true,
      images: content.images,
      imageCount: content.imageCount,
      files: content.files,
      fileCount: content.fileCount,
      skillNames: content.skillNames,
      commandNames: content.commandNames,
      ...(content.mentions.length > 0 ? { mentions: content.mentions } : {}),
    };
  }
  return row;
}

function compareWritten(left: PendingMessage, right: PendingMessage): number {
  return (
    compareKnownNumber(left.createdAt, right.createdAt) || compareKnownNumber(left.intentSequence, right.intentSequence)
  );
}

const AHEAD_OF_QUEUE = -1;
const BEHIND_QUEUE = Number.MAX_SAFE_INTEGER;

// The session orders its queue, and other clients' rows carry no time here, so
// times cannot be compared across the whole list. Every row therefore gets a
// position first and only rows sharing one compare by time, which keeps the
// order total. A queue entry's position is its index; what the session has
// already taken stands ahead. Any other row stands before the first message
// known to be written after it, or behind the queue when there is none. Rows
// sharing a position follow the session's order the same way (sessionSeats).
function orderRows<A extends MutationAttachmentRef>(
  rows: readonly PendingMessage<A>[],
  takenPosition: (row: PendingMessage<A>) => number | undefined,
  places: ReadonlyMap<string, number>,
): PendingMessage<A>[] {
  const positions = new Map<PendingMessage<A>, number>();
  for (const row of rows) {
    const position = row.queueIndex ?? takenPosition(row);
    if (position !== undefined) positions.set(row, position);
  }
  // A steer that names a queue entry is timed by its press, which says nothing
  // about when the message at that position was written.
  const written = [...positions].filter(([row]) => row.method === "queue" && row.createdAt !== undefined);
  for (const row of rows) {
    if (positions.has(row)) continue;
    const later = written.filter(([other]) => compareWritten(row, other) < 0).map(([, position]) => position);
    positions.set(row, Math.min(BEHIND_QUEUE, ...later));
  }
  const placeOf = (row: PendingMessage<A>): number | undefined =>
    [row.id, ...row.queueEntryIds].map((id) => places.get(id)).find((place) => place !== undefined);
  // What the session accepted before another input stands no further back.
  // Messages that one steer took share its place and keep their own order.
  const accepted = rows.flatMap((row) => {
    const place = placeOf(row);
    return place === undefined ? [] : [{ row, place }];
  });
  for (const { row, place } of accepted) {
    if (row.queueIndex !== undefined) continue;
    const from = accepted.filter((other) => other.row === row || other.place > place);
    positions.set(row, Math.min(...from.map((other) => positions.get(other.row) ?? BEHIND_QUEUE)));
  }
  const seats = sessionSeats(
    rows,
    placeOf,
    (row, other) =>
      positions.get(row) === positions.get(other) && other.createdAt !== undefined && compareWritten(row, other) < 0,
  );
  return [...rows].sort(
    (left, right) =>
      (positions.get(left) ?? BEHIND_QUEUE) - (positions.get(right) ?? BEHIND_QUEUE) ||
      compareKnownNumber(seats.get(left), seats.get(right)) ||
      compareWritten(left, right) ||
      left.id.localeCompare(right.id),
  );
}

// A steer the session has accepted. One that is unsent, uncertain, canceled or
// refused has another state. A drain known by its receipt alone ("delivering")
// goes with the messages it took, which can still be rows of the queue when the
// receipt does not name them.
function isAcceptedSteer(row: PendingMessage): boolean {
  if (row.method === "drain") return row.state === "steering";
  return (
    (row.method === "steer" || row.method === "promote") && (row.state === "steering" || row.state === "delivering")
  );
}

// The turn that runs takes the accepted steers before the next queued message
// gets a turn, whichever of them the session accepted first. The steers keep
// their order, and so do all other rows. Another harness takes no steer during
// a turn, so there the order of acceptance stands.
function steersAboveQueue<A extends MutationAttachmentRef>(rows: PendingMessage<A>[]): PendingMessage<A>[] {
  const head = rows.findIndex((row) => row.queueIndex !== undefined && !isAcceptedSteer(row));
  if (head < 0) return rows;
  const behind = rows.slice(head);
  return [...rows.slice(0, head), ...behind.filter(isAcceptedSteer), ...behind.filter((row) => !isAcceptedSteer(row))];
}

function drainFallback<A extends MutationAttachmentRef>(row: PendingMessage<A>): PendingMessage<A> {
  return row.method === "drain" && row.displayText === "" ? { ...row, displayText: "[queued messages]" } : row;
}

function isSteeringRow(row: PendingMessage): boolean {
  return (
    (row.method === "steer" || row.method === "drain" || row.method === "promote") &&
    (row.state === "steering" || row.state === "delivering" || row.state === "sending")
  );
}

// A confirmed queue entry is the durable lineage shared by the original queue
// command and the promotion, drain or delivery that consumes it. Join those
// commands before rendering so the message keeps one row and one identity
// across the transition.
function mergePendingRows<A extends MutationAttachmentRef>(
  existing: PendingMessage<A>,
  row: PendingMessage<A>,
): PendingMessage<A> {
  // Lineage shares display identity, but only the consuming command owns its
  // actions. A retained source recovery must not make that command editable.
  const consumer = isSteeringRow(row) ? row : isSteeringRow(existing) ? existing : undefined;
  // Two refused promotions of one still-queued entry (two tabs steering
  // through the same index shift) share the entry's lineage: the queue-shaped
  // row is the message, and an unedited refused promote merging into it must
  // not re-stamp its refused identity over the queue's - the twin would
  // render as refused work with no controls (the queue-row merge fixes one
  // recovery; this pass sees the rest).
  const queueRowOverRefusedPromote =
    row.method === "queue" &&
    existing.method === "promote" &&
    existing.state === "refused" &&
    (row.state === "queued" || row.state === "held");
  return {
    ...existing,
    ...(queueRowOverRefusedPromote ? { method: row.method, state: row.state } : {}),
    ...(isSteeringRow(row)
      ? {
          method: row.method,
          state: row.state,
          text: row.text,
          displayText: row.displayText,
          textComplete: row.textComplete,
          images: row.images,
          imageCount: row.imageCount,
          files: row.files,
          fileCount: row.fileCount,
          skillNames: row.skillNames,
          commandNames: row.commandNames,
          ...(row.mentions !== undefined ? { mentions: row.mentions } : {}),
        }
      : {}),
    ...(row.queueEntryId !== undefined ? { queueEntryId: row.queueEntryId } : {}),
    ...(row.queueIndex !== undefined ? { queueIndex: row.queueIndex } : {}),
    ...(row.queueRevision !== undefined ? { queueRevision: row.queueRevision } : {}),
    queueEntryIds: [...new Set([...existing.queueEntryIds, ...row.queueEntryIds])],
    fromThisClient: existing.fromThisClient || row.fromThisClient,
    ...(consumer
      ? {
          outbox: consumer.outbox,
          optimistic: consumer.optimistic,
          recovery: consumer.recovery,
          recoveryKind: consumer.recoveryKind,
          reason: consumer.reason,
        }
      : {
          ...(row.outbox !== undefined ? { outbox: row.outbox } : {}),
          ...(row.optimistic !== undefined ? { optimistic: row.optimistic } : {}),
          ...(row.recovery !== undefined
            ? {
                recovery: row.recovery,
                recoveryKind: row.recoveryKind,
                ...(row.reason !== undefined ? { reason: row.reason } : {}),
              }
            : {}),
        }),
  };
}

function mergeLineageRows<A extends MutationAttachmentRef>(rows: PendingMessage<A>[]): PendingMessage<A>[] {
  const byEntryId = new Map<string, PendingMessage<A>>();
  const out: PendingMessage<A>[] = [];
  for (const row of rows) {
    const intersecting = [
      ...new Set(
        row.queueEntryIds
          .map((id) => byEntryId.get(id))
          .filter((candidate): candidate is PendingMessage<A> => candidate !== undefined),
      ),
    ];
    if (intersecting.length === 0) {
      out.push(row);
      for (const id of row.queueEntryIds) byEntryId.set(id, row);
      continue;
    }
    const [first, ...rest] = intersecting;
    if (!first) continue;
    let merged = first;
    for (const other of rest) merged = mergePendingRows(merged, other);
    merged = mergePendingRows(merged, row);
    for (const other of intersecting) {
      const index = out.indexOf(other);
      if (index >= 0) out.splice(index, 1);
    }
    out.push(merged);
    for (const id of merged.queueEntryIds) byEntryId.set(id, merged);
  }
  return out;
}

// A retained accepted copy whose confirmed queue entry is gone from both the
// queue and the daemon's pending projection has been delivered or discarded by
// another client. Require a known-complete queue/pending snapshot and a recorded
// user item before hiding it, so an older daemon that omits consumed ids still
// clears the source row without ever blinking the message out mid-transition.
function deliveredSourceRow<A extends MutationAttachmentRef>(
  row: PendingMessage<A>,
  queuedEntryIds: ReadonlySet<string>,
  pendingEntryIds: ReadonlySet<string>,
  pendingMutationIds: ReadonlySet<string>,
  queueKnown: boolean,
  pendingKnown: boolean,
  mutationStateAuthoritative: boolean,
  mutationSnapshotCurrent: boolean,
  deliveredAny: boolean,
  isDelivered: (id: string) => boolean,
  entryRecordedOwners: ReadonlySet<string>,
): boolean {
  if (!queueKnown || !pendingKnown || !mutationStateAuthoritative || !mutationSnapshotCurrent) return false;
  // Only the original queue command is a source. A promotion or drain owns the
  // queue entry it consumed, so its own accepted copy must stay until the
  // transcript records that mutation.
  if (row.method !== "queue") return false;
  if (pendingMutationIds.has(row.id)) return false;
  if (!row.optimistic || row.outbox || row.recovery) return false;
  if (row.queueEntryIds.length === 0) return false;
  if (!row.queueEntryIds.every((id) => !queuedEntryIds.has(id) && !pendingEntryIds.has(id))) return false;
  // Absence from the queue proves delivery only together with evidence for
  // THIS message. A model-wide "some transcript item exists" is always true in
  // any session with an earlier turn, so it once hid messages another client
  // cancelled. Two identities count: the row's own wire identity, and the
  // queue entry it owned when a recorded mutation consumed that entry (a
  // promotion records its own id, never the source's). A legacy row with no
  // wire identity has nothing to match and keeps the weaker rule.
  if (row.id.startsWith("queue:")) return deliveredAny;
  const own = isDelivered(row.id);
  return own || row.queueEntryIds.some((id) => entryRecordedOwners.has(id));
}

export function projectPendingMessages<A extends MutationAttachmentRef = MutationAttachmentRef>(
  input: PendingMessagesInput<A>,
): PendingMessage<A>[] {
  const { ref, model } = input;
  // Preview URLs live only for this call. Nothing beyond the returned rows may
  // outlive the caller's own preview lifetime.
  const inputCache = new Map<readonly InputItem[], InputContent>();
  const resolveAttachmentPreviewUrl = input.resolveAttachmentPreviewUrl;
  const transcriptIds = input.transcriptIds ?? transcriptMutationIds(model);
  const isDelivered = (id: string): boolean => transcriptIds.has(id) || input.deliveredHere?.has(id) === true;
  const queuedEntryIds = new Set(model?.queue?.ids ?? []);
  const queueKnown = model?.queue != null && (model.queue.ids !== undefined || (model.queue.depth ?? 0) === 0);
  const pendingEntryIds = new Set<string>();
  const pendingMutationIds = new Set<string>();
  for (const mutation of model?.pendingMutations ?? []) {
    pendingMutationIds.add(mutation.clientMutationId);
    for (const id of mutation.queueEntryIds ?? []) pendingEntryIds.add(id);
  }
  const pendingKnown = model?.pendingMutations !== undefined;
  // Inputs the daemon retired before they reached canonical history: a
  // canceled message, or one whose preparation failed. Nothing will ever
  // record them, so they are positive evidence that a pending row is done.
  const retiredInputs = new Set(
    (model?.conversationProvenance?.retiredInputs ?? []).map((id) =>
      id.startsWith("client:") ? id.slice("client:".length) : id,
    ),
  );
  const recordedLineage = recordedInputLineage(model);
  // A drain, promotion or delivery that consumed an entry records ITS OWN
  // mutation id in the transcript, never the consumed entry's. The daemon does
  // name the lineage: a pending mutation carries the queueEntryIds it owns. So
  // an entry is delivered when a recorded mutation owns it, or when the
  // consumed entry's own id landed (an older daemon that never promoted it).
  // Lineage names the conversation INPUT, which the daemon derives from the
  // client mutation that produced the entry (`client:<clientMutationId>`), so
  // it must be compared against that identity. A queue ENTRY id is a different
  // value and only the pending mutation's queueEntryIds speak in it.
  const recordedOwnerOf = (entry: { entryId: string; clientMutationId: string }): boolean =>
    (model?.pendingMutations ?? []).some(
      (mutation) =>
        (mutation.queueEntryIds ?? []).includes(entry.entryId) && transcriptIds.has(mutation.clientMutationId),
    ) ||
    // A recorded item that inherited this entry's conversation input is the
    // same proof for a promotion or drain whose pending owner already settled.
    recordedLineage.has(`client:${entry.clientMutationId}`);
  const deliveredAny = (input.deliveredHere?.size ?? 0) > 0 || transcriptIds.size > 0;
  // Queue entries a recorded mutation consumed. A promotion records its own
  // id, so this is what ties a delivered item back to the entry it replaced.
  const recordedEntryOwners = new Set<string>();
  for (const mutation of model?.pendingMutations ?? []) {
    if (!transcriptIds.has(mutation.clientMutationId)) continue;
    for (const id of mutation.queueEntryIds ?? []) recordedEntryOwners.add(id);
  }
  const mutationStateAuthoritative = input.mutationStateAuthoritative === true;
  const mutationSnapshotCurrent = input.mutationSnapshotCurrent === true;
  // A consumed row this client never owned stays until the transcript records
  // the message, the queue or a pending mutation names it, or a current
  // snapshot retires it.
  const carriedConsumed = (input.consumedQueueEntries ?? []).filter(
    (entry) =>
      !queuedEntryIds.has(entry.entryId) &&
      !pendingEntryIds.has(entry.entryId) &&
      // The transcript already shows it, whatever else is current.
      !transcriptIds.has(entry.clientMutationId) &&
      !recordedOwnerOf(entry) &&
      !(mutationStateAuthoritative && mutationSnapshotCurrent && retiredInputs.has(entry.clientMutationId)),
  );

  const families = new Map<string, LocalFamily<A>>();
  const localOutbox = input.outbox.filter((record) => record.targetRef === ref || record.displayedRef === ref);
  for (const record of localOutbox) addLocal(families, record);
  for (const record of input.optimistic) if (record.targetRef === ref) addLocal(families, record);
  for (const record of input.recovery) {
    if (record.targetRef === ref || record.displayedRef === ref) addLocal(families, record);
  }
  // A Retry mints a fresh storage key that travels under its predecessor's
  // wire id. The projection's row identity, delivered set and family lookups
  // use the wire id; the record keeps its own key for actions.
  const wireByStorageKey = new Map<string, string>();
  for (const [wireId, family] of families) {
    for (const record of [family.recovery, family.outbox, family.optimistic]) {
      if (record) wireByStorageKey.set(record.clientMutationId, wireId);
    }
  }

  const pendingById = new Map<string, PendingMutation>();
  for (const pending of model?.pendingMutations ?? []) pendingById.set(pending.clientMutationId, pending);

  // Build the local/authoritative base entries against a model that cannot
  // reflect any of them: queue and transcript reflection is applied here, so a
  // queue row can absorb its local record instead of the local record
  // disappearing into a surface this projection does not render.
  const reconciliationModel: ThreadModel | undefined = model
    ? {
        ...model,
        queue: model.queue ? { ...model.queue, clientMutationIds: [] } : null,
        turns: [],
      }
    : undefined;
  const base = reconcilePendingEntries(
    ref,
    [
      ...localOutbox.map((record) => (record.targetRef === ref ? record : { ...record, targetRef: ref })),
      ...input.optimistic.filter((record) => record.targetRef === ref),
    ],
    reconciliationModel,
    input.submittedHere ?? new Map(),
    input.isOwnMutationRecord,
  ).filter((entry) => !isDelivered(wireByStorageKey.get(entry.id) ?? entry.id));

  // An accepted drain has only the words typed with it until the session names
  // it with the words of every message it took. Until then those messages keep
  // their own rows. `drained` lists their entry ids, each drain's own id after
  // the entries it took: the order in which the turn reads them. An older
  // daemon's receipt names no entries, and then no row changes. `wordless`
  // holds the entries of each drain sent without content of its own.
  const drained: string[] = [];
  const wordless = new Map<string, readonly string[]>();
  const rows = new Map<string, PendingMessage<A>>();
  for (const entry of base) {
    const wireId = wireByStorageKey.get(entry.id) ?? entry.id;
    const row = rowFromBase({ ...entry, id: wireId }, families, pendingById, inputCache, resolveAttachmentPreviewUrl);
    if (row.method === "drain" && row.optimistic && !pendingById.has(wireId)) {
      if (row.queueEntryIds.length > 0) drained.push(...row.queueEntryIds, wireId);
      if (row.displayText === "") wordless.set(wireId, row.queueEntryIds);
      const { queueEntryId: _taken, ...own } = row;
      rows.set(wireId, { ...own, queueEntryIds: [] });
    } else rows.set(wireId, row);
  }
  // The daemon's pending input can still list a taken message as queued after
  // the queue let go of it.
  for (const [id, row] of rows) {
    if (row.method !== "queue" || row.recovery || locallyEnded(row)) continue;
    if (!row.queueEntryIds.some((entryId) => drained.includes(entryId))) continue;
    const { queueEntryId: _taken, ...left } = row;
    rows.set(id, { ...left, state: "delivering" });
  }

  // Recovery and blocked/canceled control rows have no transport entry, but
  // remain visible until their durable owner settles or the user acts.
  for (const [id, family] of families) {
    const recovery = family.recovery;
    const outbox = family.outbox;
    const record =
      recovery ??
      (outbox &&
      (outbox.state === "blockedUnknown" || outbox.state === "canceled") &&
      (outbox.method === "turn/interrupt" || outbox.method === "turn/cancelQueued" || outbox.method === "thread/clear")
        ? outbox
        : undefined);
    if (!record) continue;
    const cancelFailure = record.method === "turn/cancelQueued";
    const clearFailure = record.method === "thread/clear";
    // A promotion names the queue entry it tried to promote in its payload,
    // and the row's own identity when the entry has one. After a refusal the
    // record keeps the payload, and the entry may already be DELIVERED - the
    // drain that won the race consumed it. While the winning consumer is
    // still a pending mutation, its recorded self owns the entry; once it
    // settles, the transcript item that replaced the entry speaks in the
    // consumed input's lineage (the SOURCE mutation's id). Both proofs say
    // the message is already on screen; neither exists while the entry is
    // still queued, so the row renders as refused work until delivery. An
    // EDITED composition is the user's own unsent work and never suppresses:
    // the row the reader sees is the edited text, not the delivered message
    // (settlementRetiresRecovery's rule, read structurally here).
    const revision = (record as { compositionRevision?: number }).compositionRevision;
    const uneditedPromote = record.method === "turn/promoteQueuedAsSteer" && (revision ?? 0) === 0;
    const entryLink =
      uneditedPromote && typeof record.payload?.expectedEntryId === "string" ? [record.payload.expectedEntryId] : [];
    const display = record.optimisticDisplay;
    const displaySource: Record<string, unknown> | undefined =
      display !== null && typeof display === "object" ? (display as Record<string, unknown>) : undefined;
    const sourceMutationId =
      uneditedPromote && typeof displaySource?.sourceMutationId === "string"
        ? displaySource.sourceMutationId
        : undefined;
    // While the entry this promote named is still carried as a consumed row,
    // that row is the one neutral in-progress copy of the message. The stale
    // refusal must not replace it with undelivered work before the handoff
    // either lands in history or is retired as removed.
    const handoffPending =
      entryLink.length > 0 && entryLink.every((entryId) => carriedConsumed.some((entry) => entry.entryId === entryId));
    if (
      handoffPending ||
      (entryLink.length > 0 && entryLink.every((entryId) => recordedEntryOwners.has(entryId))) ||
      (sourceMutationId !== undefined &&
        (isDelivered(sourceMutationId) || recordedLineage.has(`client:${sourceMutationId}`)))
    )
      continue;
    let rowId = id;
    if (recovery) {
      rowId = cancelFailure ? `${id}:cancel-failure:${recovery.clientMutationId}` : recoveryRowId(recovery);
    }
    if (rows.has(rowId) || (rowId === id && isDelivered(id))) continue;
    const method = composerVerb(record.method);
    const interrupt = record.method === "turn/interrupt";
    if (!method && !interrupt && !cancelFailure && !clearFailure) continue;
    const collected = inputContent(familyInput(family) ?? NO_INPUT, {
      attachments: familyAttachments(family),
      resolveAttachmentPreviewUrl,
      cache: inputCache,
    });
    rows.set(rowId, {
      id: rowId,
      ref,
      method: method ?? (cancelFailure ? "queue" : "send"),
      state: recovery
        ? recovery.recoveryKind === "orphaned"
          ? "orphaned"
          : "refused"
        : outbox?.state === "canceled"
          ? "canceled"
          : "uncertain",
      text: collected.text,
      displayText: composeDisplayText(
        collected.text,
        collected.images,
        collected.imageCount,
        collected.skillNames,
        collected.commandNames,
        collected.fileCount,
      ),
      textComplete: true,
      images: collected.images,
      imageCount: collected.imageCount,
      files: collected.files,
      fileCount: collected.fileCount,
      skillNames: collected.skillNames,
      commandNames: collected.commandNames,
      ...(record.createdAt !== undefined ? { createdAt: record.createdAt } : {}),
      ...(record.intentSequence !== undefined ? { intentSequence: record.intentSequence } : {}),
      fromThisClient: input.isOwnMutationRecord(record),
      queueEntryIds: entryLink,
      ...(interrupt || cancelFailure || clearFailure ? { interrupt: true } : {}),
      ...(cancelFailure ? { controlFailure: "cancel" } : clearFailure ? { controlFailure: "clear" } : {}),
      ...(recovery
        ? {
            recovery,
            recoveryKind: recovery.recoveryKind,
            ...(recovery.recoveryReason !== undefined ? { reason: recovery.recoveryReason } : {}),
          }
        : { outbox }),
    });
  }

  // Queue rows: one per daemon entry, merged with the local/pending row that
  // shares its identity or its queue entry id.
  const queue = model?.queue;
  // Queue snapshots and carried entries link the source mutation to the
  // consumer even before that lineage reaches the local accepted copy.
  const sourceIdByEntryId = new Map<string, string>();
  const linkSourceEntry = (entryId: string, mutationId: string | undefined): void => {
    if (mutationId) sourceIdByEntryId.set(entryId, mutationId);
    const source = mutationId ? rows.get(mutationId) : undefined;
    if (!source || source.queueEntryIds.includes(entryId)) return;
    rows.set(source.id, { ...source, queueEntryIds: [...source.queueEntryIds, entryId] });
  };
  // A read can replace the queue without a queue-change frame. Connection
  // replacement also retires carried content, but neither changes the identity
  // of a message the caller already displayed in this session.
  for (const previous of input.previousMessages ?? []) {
    if (previous.ref !== ref) continue;
    for (const entryId of previous.queueEntryIds) linkSourceEntry(entryId, previous.displayId ?? previous.id);
  }
  for (const [index, entryId] of (queue?.ids ?? []).entries()) {
    linkSourceEntry(entryId, queue?.clientMutationIds?.[index]);
  }
  for (const entry of input.consumedQueueEntries ?? []) {
    linkSourceEntry(entry.entryId, entry.clientMutationId);
  }
  // A depth-only snapshot counts work but does not identify individual messages.
  const rowCount = queue?.preview?.length ?? queue?.texts?.length ?? queue?.ids?.length ?? 0;
  // No running turn is about to take these: the session rests with them (see
  // isQueueParked), or it shut down with them.
  const statusType = model?.status.type ?? "";
  const queueHeld = isQueueParked(statusType, queue?.depth ?? 0) || SHUT_DOWN_STATUSES.has(statusType);
  const queueRows: PendingMessage<A>[] = [];
  const ownerByEntryId = new Map<string, PendingMessage<A>>();
  for (const row of rows.values()) {
    for (const ownedId of row.queueEntryIds) ownerByEntryId.set(ownedId, row);
    if (row.queueEntryId) ownerByEntryId.set(row.queueEntryId, row);
  }
  for (let index = 0; index < rowCount; index += 1) {
    const entryId = queue?.ids?.[index];
    const mutationId = queue?.clientMutationIds?.[index];
    const fullText = queue?.texts?.[index];
    const text = fullText ?? queue?.preview?.[index] ?? "";
    const preview = queue?.preview?.[index];
    // The wire's per-entry imageCounts is authoritative; the preview's
    // placeholder grammar is the old-daemon fallback, and it speaks only
    // when no full text says otherwise, so a text-only message whose literal
    // text is "[image]" stays text-bearing and keeps its Edit affordance
    // (queueEntryAt applies the same rule).
    const imageCount =
      queue?.imageCounts?.[index] ??
      (fullText === undefined || fullText.trim() === "" ? parseImagePlaceholder(preview) : 0);
    const fileCount = queue?.fileCounts?.[index] ?? 0;
    const skillNames = canonicalSkillNames(queue?.skillNames?.[index] ?? []);
    const commandNames = canonicalSkillNames(queue?.commandNames?.[index] ?? []);
    const queueMentions = queue?.mentions?.[index];
    const local = mutationId ? families.get(mutationId) : undefined;
    const localRecord = familyRecord(local);
    const pending = mutationId ? pendingById.get(mutationId) : undefined;
    const id = mutationId ?? (entryId ? `queue:${entryId}` : `queue:${index}`);
    // The queue is the session's word that a message waits, so only a transcript
    // that holds the message outweighs it. What this page saw recorded earlier
    // does not: a message can return to the queue.
    if (transcriptIds.has(id)) continue;
    // The steer that took the entry can be recorded before the queue without
    // the entry arrives.
    if (entryId && recordedOwnerOf({ entryId, clientMutationId: id })) continue;
    // An entry a drain took is no longer the queue's to steer, edit or remove.
    const taken = entryId !== undefined && drained.includes(entryId);
    const createdAt = (mutationId ? input.submittedHere?.get(mutationId) : undefined) ?? familyCreatedAt(local);
    const row: PendingMessage<A> = {
      id,
      ref,
      method: "queue",
      state: taken ? "delivering" : queueHeld ? "held" : "queued",
      text,
      displayText:
        fullText !== undefined
          ? pendingEntryPreview({
              text,
              imageCount,
              fileCount,
              skillNames,
              commandNames,
            })
          : legacyQueueDisplayText(text, skillNames, commandNames),
      textComplete: fullText !== undefined,
      images: [],
      imageCount,
      files: [],
      fileCount,
      skillNames,
      commandNames,
      ...(queueMentions
        ? {
            mentions: queueMentions.flatMap((mention): ComposerMention[] =>
              mention.kind === "skill" || mention.kind === "command" ? [{ ...mention, kind: mention.kind }] : [],
            ),
          }
        : {}),
      ...(createdAt !== undefined ? { createdAt } : {}),
      ...(localRecord?.intentSequence !== undefined ? { intentSequence: localRecord.intentSequence } : {}),
      fromThisClient: mutationId
        ? (input.submittedHere?.has(mutationId) ?? false) ||
          (localRecord ? input.isOwnMutationRecord(localRecord) : false)
        : false,
      ...(taken ? {} : { queueIndex: index }),
      ...(entryId && !taken ? { queueEntryId: entryId } : {}),
      queueEntryIds: entryId ? [entryId] : [],
      ...(queue?.revision !== undefined ? { queueRevision: queue.revision } : {}),
      ...(localRecord ? { outbox: local?.outbox, optimistic: local?.optimistic } : {}),
    };
    // The queue row is the pending representation of this message. If a
    // local/authoritative row already describes the same identity, update that
    // row instead of adding a second one. A drain or promote owns the queue
    // entries it names, so those queue rows disappear in its favor.
    let owner = entryId ? ownerByEntryId.get(entryId) : undefined;
    if (!owner && mutationId) owner = rows.get(mutationId);
    if (owner) {
      const withQueue = mergeQueueContent(
        owner,
        families.get(owner.id),
        pendingById.get(owner.id),
        inputCache,
        resolveAttachmentPreviewUrl,
      );
      // An unedited refused promote whose entry is STILL in the queue consumed
      // nothing - the index-shift refusal another client's removal causes.
      // The message sits in the daemon's queue, so the queue owns the
      // presentation: method and state come from the queue row, or the user's
      // still-queued message renders as refused work with no Steer, Edit, or
      // Remove until something else delivers it. An edited recovery is the
      // user's own unsent composition and keeps recovery ownership.
      const refusedPromoteUnedited =
        withQueue.method === "promote" && withQueue.state === "refused" && !locallyEnded(withQueue);
      const next: PendingMessage<A> = {
        ...withQueue,
        // A queued message's state is the queue's (including the Stop-parked
        // held state), unless the local record says Stop already ended it: a
        // Stop cancels an unattempted queue row while the daemon leaves the
        // entry in its queue, so taking the queue's word would render a
        // canceled message as "Queued" with actions that no longer apply.
        ...((withQueue.method === "queue" || refusedPromoteUnedited) && !locallyEnded(withQueue)
          ? { state: row.state }
          : {}),
        ...(refusedPromoteUnedited ? { method: row.method, fromThisClient: row.fromThisClient } : {}),
        ...(row.queueIndex !== undefined ? { queueIndex: row.queueIndex } : {}),
        ...(row.queueEntryId ? { queueEntryId: row.queueEntryId } : {}),
        ...(row.queueRevision !== undefined ? { queueRevision: row.queueRevision } : {}),
        queueEntryIds: [...new Set([...withQueue.queueEntryIds, ...(row.queueEntryId ? [row.queueEntryId] : [])])],
        displayText: withQueue.displayText !== "" ? withQueue.displayText : row.displayText,
        textComplete: withQueue.textComplete || row.textComplete,
        files: withQueue.files,
        fileCount: Math.max(withQueue.fileCount, row.fileCount),
        ...(row.mentions !== undefined ? { mentions: row.mentions } : {}),
      };
      rows.set(owner.id, next);
      if (entryId) ownerByEntryId.set(entryId, next);
    } else {
      queueRows.push(mergeQueueContent(row, local, pending, inputCache, resolveAttachmentPreviewUrl));
    }
  }

  // A legacy queue row carries no clientMutationId and no entry-id link. Merge
  // it only when its complete text matches a still-unmatched local queue row;
  // a preview alone must not be restored or acted on as if it were full
  // content. Pairing in queue order keeps two identical messages as two rows.
  const matchedLocalIds = new Set<string>();
  const normalizedText = new Map<string, string>();
  for (const [id, row] of rows) normalizedText.set(id, normalizeText(row.text));
  for (const row of queueRows) {
    if (!row.id.startsWith("queue:") || !row.textComplete) continue;
    let match: PendingMessage<A> | undefined;
    const rowText = normalizeText(row.text);
    for (const candidate of rows.values()) {
      if (
        !matchedLocalIds.has(candidate.id) &&
        candidate.method === "queue" &&
        !candidate.queueEntryId &&
        candidate.outbox?.attempted !== false &&
        candidate.textComplete &&
        normalizedText.get(candidate.id) === rowText &&
        candidate.imageCount === row.imageCount &&
        sameStrings(candidate.skillNames, row.skillNames) &&
        sameStrings(candidate.commandNames, row.commandNames) &&
        candidate.queueEntryIds.length === 0
      ) {
        match = candidate;
        break;
      }
    }
    if (!match) continue;
    matchedLocalIds.add(match.id);
    row.id = match.id;
    row.text = match.text;
    row.displayText = match.displayText || row.displayText;
    row.textComplete = match.textComplete;
    row.images = match.images;
    row.imageCount = match.imageCount;
    row.files = match.files;
    row.fileCount = match.fileCount;
    row.skillNames = match.skillNames;
    row.commandNames = match.commandNames;
    if (row.mentions === undefined) row.mentions = match.mentions;
    row.createdAt = match.createdAt;
    row.fromThisClient = match.fromThisClient;
    row.outbox = match.outbox;
    row.optimistic = match.optimistic;
    row.recovery = match.recovery;
    row.recoveryKind = match.recoveryKind;
    rows.delete(match.id);
  }

  const all = mergeLineageRows([...queueRows, ...rows.values()])
    .filter(
      (row) =>
        !deliveredSourceRow(
          row,
          queuedEntryIds,
          pendingEntryIds,
          pendingMutationIds,
          queueKnown,
          pendingKnown,
          mutationStateAuthoritative,
          mutationSnapshotCurrent,
          deliveredAny,
          isDelivered,
          recordedEntryOwners,
        ),
    )
    .map(drainFallback);

  // A local row that already owns this entry is the message's one
  // representation; carrying it again would show the same text twice.
  const ownedEntryIds = new Set(all.flatMap((row) => row.queueEntryIds));
  const carriedRows: PendingMessage<A>[] = carriedConsumed
    .filter((entry) => !ownedEntryIds.has(entry.entryId))
    .map((entry) => ({
      id: `queue:${entry.entryId}`,
      ref,
      method: "queue",
      state: "delivering",
      text: entry.text,
      // Match the live queue row's own rule: full text composes with markers,
      // a preview-only row falls back to the legacy display so the same
      // message does not change text when another client consumes it.
      displayText: entry.textComplete
        ? pendingEntryPreview({
            text: entry.text,
            imageCount: entry.imageCount,
            fileCount: entry.fileCount ?? 0,
            skillNames: entry.skillNames,
            commandNames: entry.commandNames,
          })
        : legacyQueueDisplayText(entry.text, entry.skillNames, entry.commandNames),
      textComplete: entry.textComplete,
      images: [],
      imageCount: entry.imageCount,
      files: [],
      fileCount: entry.fileCount ?? 0,
      skillNames: [...entry.skillNames],
      commandNames: [...entry.commandNames],
      fromThisClient: false,
      queueEntryIds: [entry.entryId],
    }));

  // Being absent from the queue is not proof of having left it: an accepted
  // message can be known here before the queue frame that lists it.
  const consumedEntryIds = new Set((input.consumedQueueEntries ?? []).map((entry) => entry.entryId));
  const takenPosition = (row: PendingMessage<A>): number | undefined => {
    const place = drained.findIndex((id) => id === row.id || row.queueEntryIds.includes(id));
    if (place >= 0) return AHEAD_OF_QUEUE + (place + 1) / (drained.length + 1);
    // An ended send stands ahead of the queue too: its turn is over.
    return pendingById.get(row.id)?.executionState === "claimed" ||
      row.state === "ended" ||
      row.queueEntryIds.some((id) => consumedEntryIds.has(id) || pendingEntryIds.has(id))
      ? AHEAD_OF_QUEUE
      : undefined;
  };
  // A steer without content of its own adds nothing beside the messages it took.
  const shownEntryIds = new Set([...ownedEntryIds, ...carriedRows.flatMap((row) => row.queueEntryIds)]);
  const own = all.filter((row) => !wordless.get(row.id)?.some((entryId) => shownEntryIds.has(entryId)));
  // Carried rows are already deduped against every owned entry id above, so
  // there is nothing left for the lineage merge to join.
  const ordered = orderRows([...own, ...carriedRows], takenPosition, sessionPlaces(model?.pendingMutations));
  const turnTakesSteers = isTurnActive(statusType) && !(model && hasForeignHarness(model));
  return (turnTakesSteers ? steersAboveQueue(ordered) : ordered).map((row) => {
    const displayId = row.queueEntryIds.map((id) => sourceIdByEntryId.get(id)).find((id) => id !== undefined);
    return displayId ? { ...row, displayId } : row;
  });
}
