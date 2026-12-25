import type { InputItem } from "../../types.gen";
import { COMPOSER_METHODS, PENDING_TURN_METHODS } from "./composerMethods";
import type { MutationStopBarrier } from "./outbox";
import type { MutationAttachmentRef, MutationIntent, MutationOutboxRecord, MutationRecoveryRecord } from "./records";
import { effectiveWireId } from "./records";

// Optional composition ownership actions, separate from the dispatcher's port.
// Lost claims resolve absent/false. Storage failures reject, never enqueue a fallback.
export interface QueuedMessageStorage<A extends MutationAttachmentRef = MutationAttachmentRef> {
  getOutboxWithStopEpoch(id: string): Promise<{ record: MutationOutboxRecord<A> | undefined; stopEpoch: number }>;
  editQueuedMessage(
    expected: MutationOutboxRecord<A>,
    barrier: MutationStopBarrier,
  ): Promise<MutationRecoveryRecord<A> | undefined>;
  removeQueuedMessage(expected: MutationOutboxRecord<A>, barrier: MutationStopBarrier): Promise<boolean>;
  resendRecovery(
    sourceIds: string | readonly string[],
    intent: MutationIntent<A>,
    barrier: MutationStopBarrier | undefined,
    expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  ): Promise<MutationOutboxRecord<A> | undefined>;
}

// Called only on a durable read inside the host's write transaction. The
// policy is checked separately against that same row, never the rendered copy.
// The capture a Retry's mint carries: the press-time snapshot
// getOutboxWithStopEpoch read - the row as the click saw it, plus both stop
// epochs it crosses. The record half is optional exactly as the snapshot
// returns it: a row another tab settled between the capture and the mint is
// a refusal the mint's own re-read decides.
export interface MutationRetryCapture<A extends MutationAttachmentRef = MutationAttachmentRef> {
  record: MutationOutboxRecord<A> | undefined;
  stopEpoch: number;
  displayedStopEpoch: number;
}

// The web recovery fence's storage surface. The base contract above stays the
// whole shared surface - hosts without displayed-ref rows implement it alone
// and are never forced to grow a web-only fence. The web runtime's retargeted
// resends cross a still-displayed ref whose Stop epoch the click must capture
// alongside the destination's, and its parked rows re-queue only through the
// explicit-Retry mint, so the web store declares this extension and the
// conformance suite's web describe pins it.
export interface WebQueuedMessageStorage<A extends MutationAttachmentRef = MutationAttachmentRef>
  extends QueuedMessageStorage<A> {
  getOutboxWithStopEpoch(
    id: string,
  ): Promise<{ record: MutationOutboxRecord<A> | undefined; stopEpoch: number; displayedStopEpoch: number }>;
  mintRetryFromRow(id: string, capture: MutationRetryCapture<A>): Promise<MutationOutboxRecord<A> | undefined>;
}

export function matchesQueuedMessageSnapshot(record: MutationOutboxRecord, expected: MutationOutboxRecord): boolean {
  return (
    record.clientMutationId === expected.clientMutationId &&
    record.targetRef === expected.targetRef &&
    record.instanceId === expected.instanceId &&
    record.threadId === expected.threadId &&
    record.method === expected.method &&
    record.state === expected.state &&
    record.intentSequence === expected.intentSequence
  );
}

// A local message stays the user's until it leaves the outbox. The one row a
// click must not take is the one another pass is sending right now - a
// submitting row with attempt evidence - because the edit would race a send.
// Canceled rows are parked by a Stop, and an uncertain row is exactly the one
// that closes its queue: both are the user's to remove, or nothing behind an
// uncertain head can ever move.
function isLocalQueuedMessage(record: MutationOutboxRecord): boolean {
  if (record.state === "blockedUnknown" || record.state === "canceled") return true;
  if (record.state !== "submitting") return false;
  return record.attempted === false;
}

// Whether a row provably never left the client: it carries explicit proof of no
// unresolved attempt, and no earlier row's possibly delivered wire id. Taking
// such a message back undoes it; any other may have reached the session.
export function neverLeftClient(record: MutationOutboxRecord): boolean {
  return record.attempted === false && effectiveWireId(record) === record.clientMutationId;
}

// Editing an uncertain row is the user choosing to send it again: the edit
// brings the text back to the composer, and the send that follows is a new
// message. That is the user's call, not a duplicate the client should hide.

function recordInput(record: MutationOutboxRecord): InputItem[] {
  return Array.isArray(record.payload.input) ? (record.payload.input as InputItem[]) : [];
}

function hasComposerInput(record: MutationOutboxRecord): boolean {
  return recordInput(record).some((item) => {
    // An attachment is the message even when the draft carries no text: the
    // inline [image N]/[file N] marker is only a reference to it.
    if (item.type === "image" || item.type === "file") return true;
    if (item.type === "text") return typeof item.text === "string" && item.text.trim() !== "";
    if (item.type === "skill" || item.type === "command")
      return typeof item.name === "string" && item.name.trim() !== "";
    return false;
  });
}

export function canEditQueuedMessage(record: MutationOutboxRecord): boolean {
  if (!isLocalQueuedMessage(record)) return false;
  if (
    record.method === COMPOSER_METHODS.send ||
    record.method === COMPOSER_METHODS.queue ||
    record.method === COMPOSER_METHODS.steer
  )
    return true;
  return record.method === COMPOSER_METHODS.drain && hasComposerInput(record);
}

export function canRemoveQueuedMessage(record: MutationOutboxRecord): boolean {
  return isLocalQueuedMessage(record) && PENDING_TURN_METHODS.includes(record.method);
}
