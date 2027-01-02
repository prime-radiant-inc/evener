import { base64ByteLength, type ComposerMention, type ImageMarkerRange, type InputItem } from "@evener/appwire-client";
import { computeBase64Digest } from "./attachmentHydration";
import type {
  MutationAttachment,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryRecord,
} from "./mutationOutbox";
import { effectiveWireId } from "./mutationOutbox";
import type { VersionedMutationRecoveryRecord } from "./mutationOutboxIDBSchema";

// One attachment's composition identity, whichever shape its payload item
// carries. A dehydrated v6 item names the bytes through its metadata (size and
// contentSha), while a legacy row still carries them inline as base64; both
// answer the same (type, name, mediaType, marker, size, contentSha) tuple, so a
// frozen v5 wire payload and a restaged v6 resend of the same bytes compare
// equal. The staging's attachmentRefId is ephemeral and deliberately absent.
export function isLegacyMarkerlessAttachmentItem(item: unknown): boolean {
  if (typeof item !== "object" || item === null || Array.isArray(item)) return false;
  const entry = item as Record<string, unknown>;
  if (entry.type !== "image" && entry.type !== "file") return false;
  if (typeof entry.data !== "string") return false;
  const metadata =
    typeof entry.metadata === "object" && entry.metadata !== null && !Array.isArray(entry.metadata)
      ? (entry.metadata as Record<string, unknown>)
      : {};
  return typeof metadata.marker !== "string";
}

function canonicalInputItem(item: unknown, omitMarker = false): unknown {
  if (typeof item !== "object" || item === null || Array.isArray(item)) return canonicalJson(item);
  const entry = item as Record<string, unknown>;
  if (entry.type !== "image" && entry.type !== "file") return canonicalJson(item);
  const metadata =
    typeof entry.metadata === "object" && entry.metadata !== null && !Array.isArray(entry.metadata)
      ? (entry.metadata as Record<string, unknown>)
      : {};
  const data = typeof entry.data === "string" ? entry.data : undefined;
  const marker = omitMarker ? undefined : typeof metadata.marker === "string" ? metadata.marker : undefined;
  const size =
    typeof metadata.size === "string" ? metadata.size : data === undefined ? undefined : String(base64ByteLength(data));
  const contentSha =
    typeof metadata.contentSha === "string" && metadata.contentSha !== ""
      ? metadata.contentSha
      : data === undefined
        ? undefined
        : computeBase64Digest(data);
  return {
    type: entry.type,
    ...(typeof entry.name === "string" ? { name: entry.name } : {}),
    ...(typeof entry.mediaType === "string" ? { mediaType: entry.mediaType } : {}),
    ...(marker === undefined ? {} : { marker }),
    ...(size === undefined ? {} : { size }),
    ...(contentSha === undefined ? {} : { contentSha }),
  };
}

// A canonical deep-equal for JSON-shaped mutation payloads: object key
// order is not part of a payload's meaning (the daemon hashes a canonical
// serialization), so the comparison sorts keys at every depth.
function canonicalJson(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonicalJson);
  if (typeof value === "object" && value !== null) {
    const record = value as Record<string, unknown>;
    const sorted: Record<string, unknown> = {};
    for (const key of Object.keys(record).sort()) {
      const entry = record[key];
      // The composer input is compared through its attachments' composition
      // identity, not their staging or wire encoding.
      if (key === "input" && Array.isArray(entry)) {
        sorted[key] = entry.map((item) => canonicalInputItem(item));
        continue;
      }
      // A payload's attachmentRefId names one local staging of the bytes; a
      // resend restages the same bytes under a fresh presentation id without
      // changing the composition the daemon journaled. The contentSha beside
      // it DOES change when the bytes do, and comparing the rest of the
      // metadata (the editing marker) keeps the identity judgement on the
      // composition.
      if (key === "metadata" && typeof entry === "object" && entry !== null && !Array.isArray(entry)) {
        const metadata = entry as Record<string, unknown>;
        const stripped: Record<string, unknown> = {};
        for (const metaKey of Object.keys(metadata).sort()) {
          if (metaKey === "attachmentRefId") continue;
          stripped[metaKey] = canonicalJson(metadata[metaKey]);
        }
        sorted[key] = stripped;
        continue;
      }
      sorted[key] = canonicalJson(entry);
    }
    return sorted;
  }
  return value;
}

// Compares two payloads across both v5 (inline, markerless image items) and v6
// (dehydrated, marker-carrying items): when an aligned attachment pair carries
// a legacy markerless inline item on either side, marker metadata is omitted on
// both sides of that pair while bytes, name, mediaType, order, and text remain
// strictly compared. When both sides carry markers, markers stay compared.
export function sameJsonShape(left: unknown, right: unknown): boolean {
  if (
    typeof left === "object" &&
    left !== null &&
    !Array.isArray(left) &&
    typeof right === "object" &&
    right !== null &&
    !Array.isArray(right)
  ) {
    const leftRec = left as Record<string, unknown>;
    const rightRec = right as Record<string, unknown>;
    if (
      Array.isArray(leftRec.input) &&
      Array.isArray(rightRec.input) &&
      leftRec.input.length === rightRec.input.length
    ) {
      const leftInput = leftRec.input;
      const rightInput = rightRec.input;
      const canonicalLeftInput = leftInput.map((item, index) =>
        canonicalInputItem(
          item,
          isLegacyMarkerlessAttachmentItem(item) || isLegacyMarkerlessAttachmentItem(rightInput[index]),
        ),
      );
      const canonicalRightInput = rightInput.map((item, index) =>
        canonicalInputItem(
          item,
          isLegacyMarkerlessAttachmentItem(item) || isLegacyMarkerlessAttachmentItem(leftInput[index]),
        ),
      );
      const { input: _li, ...leftRest } = leftRec;
      const { input: _ri, ...rightRest } = rightRec;
      return (
        JSON.stringify(canonicalLeftInput) === JSON.stringify(canonicalRightInput) &&
        JSON.stringify(canonicalJson(leftRest)) === JSON.stringify(canonicalJson(rightRest))
      );
    }
  }
  return JSON.stringify(canonicalJson(left)) === JSON.stringify(canonicalJson(right));
}

export function retainedDisplaySource(subject: MutationRecord): MutationRecord | undefined {
  if (!("recoveryKind" in subject)) return subject;
  const recovery = subject as VersionedMutationRecoveryRecord;
  if ((recovery.compositionRevision ?? 0) === 0) return subject;
  const original = recovery.originalWirePayload;
  if (!original || !Array.isArray(original.input)) return undefined;
  return {
    ...subject,
    payload: original,
    // The frozen payload's attachmentRefIds name these stagings; the record's
    // own attachments may since have been replaced by an edit.
    attachments: recovery.originalWireAttachments ?? [],
    optimisticDisplay: { method: subject.method, input: original.input },
  };
}

// A stale row that still holds exactly the composition a refused pane meant to
// write already preserves it: duplicating it would give the same unsent work
// two recovery owners.
export function sameRecoveryComposition(
  record: MutationRecoveryRecord,
  input: readonly InputItem[],
  composerText: string,
  composerMentions: readonly ComposerMention[] | undefined,
  attachments: readonly MutationAttachment[],
  adoptedImageMarkers: readonly number[] | undefined,
  adoptedImageRanges: readonly ImageMarkerRange[] | undefined,
): boolean {
  return (
    record.composerText === composerText &&
    // Wrapped as a payload so canonicalJson takes its `input` branch, where
    // each attachment item is reduced to its composition identity. Passing
    // the arrays directly would take the array branch and never normalize a
    // legacy inline item against a dehydrated one.
    sameJsonShape({ input: record.payload.input ?? [] }, { input }) &&
    JSON.stringify(record.composerMentions ?? []) === JSON.stringify(composerMentions ?? []) &&
    // Adoption is part of the composition: an identical text whose adoption a
    // later repair retired is NOT the same work, and reusing that row would
    // resurrect the refusal.
    JSON.stringify(record.adoptedImageMarkers ?? []) === JSON.stringify(adoptedImageMarkers ?? []) &&
    // ...and WHERE those anchors are: the same numbers at different spellings
    // are different work, and reusing the row would let a repair delete the
    // other occurrence.
    JSON.stringify(record.adoptedImageRanges ?? []) === JSON.stringify(adoptedImageRanges ?? []) &&
    // Markers pair an attachment with its composer anchor, so two rows with
    // the same bytes and text but different associations are not the same
    // composition. Presentation IDs name a staging of those bytes, not the
    // composition, and are deliberately excluded; the bytes' own size and
    // hash are what tell a changed attachment from a restaged one.
    JSON.stringify(record.attachments.map(attachmentIdentity)) === JSON.stringify(attachments.map(attachmentIdentity))
  );
}

function attachmentIdentity({
  kind,
  marker,
  name,
  mediaType,
  size,
  contentSha,
}: MutationAttachment): Record<string, unknown> {
  return { kind: kind ?? "image", marker, name, mediaType, size, contentSha };
}

// The unresolved-attempt baseline a record's own metadata proves. A missing
// count on a pre-count record reads as the one unresolved attempt its
// attempted boolean claims. A record with neither field is a pre-#936 row,
// persisted untouched through every later schema version, whose delivery
// state from that era is unknown - the Stop guard's own rule for these rows
// - so it keeps one unresolved attempt as its baseline: only an explicit
// `attempted: false` proves no earlier attempt.
export function priorUnresolvedAttempts(record: { unresolvedAttempts?: number; attempted?: boolean }): number {
  if (record.unresolvedAttempts !== undefined) return record.unresolvedAttempts;
  if (record.attempted === undefined) return 1;
  return record.attempted ? 1 : 0;
}

// The rows a Stop may honestly cancel: still waiting ("submitting" or
// "blockedUnknown") and proven unattempted by the flag the dispatcher's
// pre-transport write sets. An attempted row may already be on the wire; it is
// reported in-flight/uncertain, not canceled. A row missing the flag entirely -
// the pre-#936 shape, before markAttempted existed - has unknown attempt state
// too, so it gets the same conservative treatment rather than a cancellation
// the client cannot honor. A queue cancel that repeats one with no answer has
// not gone out itself, and still has to: only its answer frees the message.
export function isCancelableByStop(record: MutationOutboxRecord): boolean {
  return (
    (record.state === "submitting" || record.state === "blockedUnknown") &&
    record.attempted === false &&
    !isUnansweredCancel(record)
  );
}

// Whether a cancel may take its message out of the queue, or have done so,
// although one of its attempts did not: an attempt before that one got no
// answer, or the row that superseded this cancel sends it again.
export function mayHaveTakenMessage(cancel: MutationOutboxRecord): boolean {
  return (
    cancel.state === "superseded" ||
    priorUnresolvedAttempts(cancel) > 1 ||
    effectiveWireId(cancel) !== cancel.clientMutationId
  );
}

// Whether a queue cancel has gone out and nobody has said what became of it: an
// attempt of it got no answer, or it repeats one that got none.
export function isUnansweredCancel(row: MutationOutboxRecord): boolean {
  return (
    row.method === "turn/cancelQueued" &&
    (row.state === "blockedUnknown" || priorUnresolvedAttempts(row) > 0 || mayHaveTakenMessage(row))
  );
}

// Stop fences the attempted send, not the interrupt that follows it. Only
// genuine delivery uncertainty closes the FIFO behind a blocked row.
function holdsDispatchPosition(row: MutationOutboxRecord): boolean {
  return row.state === "submitting" || (row.state === "blockedUnknown" && !row.stopFenced);
}

// The row of one target that goes out next, or that the others wait for. A Stop
// waits for no answer to a queue cancel, which starts no turn.
export function dispatchHead(rows: MutationOutboxRecord[]): MutationOutboxRecord | undefined {
  const waiting = rows.filter(holdsDispatchPosition).sort((left, right) => left.intentSequence - right.intentSequence);
  const next = waiting.find((row) => !isUnansweredCancel(row));
  return next?.method === "turn/interrupt" && next.state === "submitting" ? next : waiting[0];
}

// A silent peer can add work to an existing ref, edit a recovery in place,
// or move a row between stores. Keep only the identities and revisions that
// change, never the message bodies or attachments. getAll supplies key order.
export function idleRecoveryKeys(
  outbox: MutationOutboxRecord[],
  optimistic: MutationOptimisticRecord[],
  recovery: MutationRecoveryRecord[],
): Map<string, string> {
  const rows = new Map<string, unknown[][]>();
  const add = (ref: string, parts: unknown[]) => {
    const entries = rows.get(ref) ?? [];
    entries.push(parts);
    rows.set(ref, entries);
  };
  const addRow = (row: MutationOutboxRecord | MutationRecoveryRecord, parts: unknown[]) => {
    add(row.targetRef, parts);
    if (row.displayedRef) add(row.displayedRef, parts);
  };
  for (const row of outbox) {
    addRow(row, [row.clientMutationId, row.state, row.intentSequence, row.attempted, row.unresolvedAttempts]);
  }
  for (const row of optimistic) add(row.targetRef, [row.clientMutationId, row.state, row.queueEntryIds]);
  for (const row of recovery) {
    addRow(row, [row.clientMutationId, row.recoveryKind, row.compositionRevision ?? 0]);
  }
  const keys = new Map<string, string>();
  for (const [ref, entries] of rows) {
    const head = dispatchHead(outbox.filter((row) => row.targetRef === ref));
    if (head?.state !== "submitting") keys.set(ref, JSON.stringify(entries));
  }
  return keys;
}

// The wire-uncertainty predicate, one home for both consumers: the edit
// seam's stamping and the mint's wire-id inheritance must answer the same
// question or a wire's editing recovery and its minted successor split
// identities (they were verbatim twins kept in sync by comments before this
// home). A blockedUnknown row's own attempt may have landed (the state's
// definition), and a row whose effective wire id differs from its own storage
// key carries an id inherited from an uncertain predecessor that may have
// landed under the shared wire id. Canceled rows and unattempted submitting
// rows are provably not delivered - no uncertainty.
export function wireIdentityUncertain(record: { state: string; clientMutationId: string }, wireId: string): boolean {
  return record.state === "blockedUnknown" || wireId !== record.clientMutationId;
}
