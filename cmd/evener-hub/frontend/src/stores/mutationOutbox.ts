import type {
  MutationAttachmentRef,
  MutationCommit as PackageMutationCommit,
  MutationIntent as PackageMutationIntent,
  MutationOptimisticRecord as PackageMutationOptimisticRecord,
  MutationOutboxRecord as PackageMutationOutboxRecord,
  MutationRecord as PackageMutationRecord,
  MutationRecoveryRecord as PackageMutationRecoveryRecord,
} from "@evener/appwire-client/state/mutation";
import { effectiveWireId } from "@evener/appwire-client/state/mutation";

export type { MutationOutboxState, MutationRecoveryKind } from "@evener/appwire-client/state/mutation";

// The web is the one host with attachment bytes to stage: the package's
// record shapes carry only the identifying metadata (marker pairs an
// attachment back to its "[image N]" composerText anchor), and this adds the
// Blob no other host has.
export interface MutationAttachment extends MutationAttachmentRef {
  blob: Blob;
}

export type MutationIntent = PackageMutationIntent<MutationAttachment>;
export type MutationRecord = PackageMutationRecord<MutationAttachment>;
export type MutationOutboxRecord = PackageMutationOutboxRecord<MutationAttachment>;
export type MutationOptimisticRecord = PackageMutationOptimisticRecord<MutationAttachment>;
export type MutationRecoveryRecord = PackageMutationRecoveryRecord<MutationAttachment>;
export type MutationCommit = PackageMutationCommit<MutationAttachment>;

// Whether a recovery row is a Clear that went out and got no answer, as opposed
// to one the hub refused: reconciliation set it aside parked and without a
// reason.
export function isUnansweredClear(record: MutationRecoveryRecord): boolean {
  return (
    record.method === "thread/clear" &&
    record.recoveryKind === "rejected" &&
    record.state === "blockedUnknown" &&
    record.recoveryReason === undefined
  );
}

const TAKEN_BACK = ":edit";

// The recovery row that holds a queued message while its queue cancel, named
// here by its wire id, asks the daemon to hand the message back for editing.
// The id is the only tie between the two rows.
export function takenBackMessageId(cancelWireId: string): string {
  return `${cancelWireId}${TAKEN_BACK}`;
}

// Whether a recovery row is a message asked back from the daemon's queue whose
// cancel ended without an answer. The message may have run there. A message of
// this client's own that the person edits stays theirs to send, whatever became
// of its delivery.
export function mayHaveRunInQueue(record: MutationRecoveryRecord): boolean {
  return record.state === "blockedUnknown" && record.clientMutationId.endsWith(TAKEN_BACK);
}

// The saved messages that belong to the daemon's queue: their cancel is open, or
// was refused by a tab that knows nothing of them, so nobody may offer or move
// them on their own. A superseded cancel says nothing; the row that took its
// place does.
export function messagesInQueue(
  outbox: readonly MutationOutboxRecord[],
  recovery: readonly MutationRecoveryRecord[],
): Set<string> {
  const cancels = [
    ...outbox.filter((record) => record.state !== "superseded"),
    ...recovery.filter((record) => record.recoveryKind === "rejected"),
  ].filter((record) => record.method === "turn/cancelQueued");
  return new Set(cancels.map((record) => takenBackMessageId(effectiveWireId(record))));
}

// The class itself is the package's (state/mutation/outbox.ts): discovery over
// a storage port, with every host-shaped capability an option. This module is
// the web's side of that — the attachment type with bytes in it (above), and
// the re-export every importer here already names.
export type {
  MutationClientLookup,
  MutationOutboxOptions,
  MutationRetryCapture,
  MutationStopBarrier,
  MutationStopCapture,
} from "@evener/appwire-client/state/mutation";
export {
  acceptedRecord,
  carriesOptimisticInput,
  effectiveWireId,
  MutationOutbox,
  retainsAcceptedCopy,
  settlementRetiresRecovery,
} from "@evener/appwire-client/state/mutation";
