import AppWireTypes
import Foundation
import Synchronization
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/testing/mutationOutboxStorageConformance.ts.
// The two legacy-shape cases (rows written before unresolvedAttempts and
// stopEpochAtEnqueue existed) are skipped there for any host whose storage
// cannot hold that shape; this one cannot, so they are not translated.

private let target = "local:conformance-1"
private let otherTarget = "local:conformance-2"

func textIntent(_ text: String, target targetRef: String = "local:conformance-1", displayed: Bool = false) -> MutationIntent {
    let input = [InputItem(type: "text", text: text)]
    return MutationIntent(
        targetRef: targetRef,
        threadId: "thread-1",
        payload: .queue(TurnQueueParams(ref: targetRef, input: input)),
        displayInput: displayed ? input : nil
    )
}

func interruptIntent(target targetRef: String = "local:conformance-1") -> MutationIntent {
    MutationIntent(targetRef: targetRef, payload: .interrupt(TurnInterruptParams(ref: targetRef)))
}

private func noteIntent(_ note: String, target targetRef: String = "local:conformance-1") -> MutationIntent {
    MutationIntent(
        targetRef: targetRef,
        threadId: "thread-1",
        payload: .humanNote(NotesHumanSetParams(ref: targetRef, expectedInstanceId: "instance-1", note: note))
    )
}

@MainActor
func conformanceStore(persistence: any Persistence = InMemoryPersistence()) throws -> MutationOutboxStore {
    var next = 0
    return MutationOutboxStore(
        persistence: persistence,
        key: "outbox",
        makeID: {
            next += 1
            return "conformance-\(next)"
        },
        now: { Date(timeIntervalSince1970: 1234) }
    )
}

@MainActor
struct MutationOutboxStoreTests {
    @Test func enqueuePersistsTheFullIntentWithTheGeneratedIdOnItsPayload() throws {
        let persistence = InMemoryPersistence()
        let store = try conformanceStore(persistence: persistence)
        let record = try store.enqueue(textIntent("survive reload"))
        #expect(record.clientMutationId == "conformance-1")
        #expect(record.targetRef == target)
        #expect(record.threadId == "thread-1")
        #expect(record.intentSequence == 1)
        #expect(record.createdAt == Date(timeIntervalSince1970: 1234))
        #expect(record.payload.methodName == "turn/queue")
        #expect(record.payload == .queue(TurnQueueParams(
            ref: target,
            clientMutationId: "conformance-1",
            input: [InputItem(type: "text", text: "survive reload")]
        )))
        #expect(record.state == .submitting)
        #expect(!record.attempted)

        let reloaded = MutationOutboxStore(persistence: persistence, key: "outbox", now: { Date() })
        #expect(reloaded.outbox("conformance-1") == record)
    }

    @Test func enqueuePersistsAttachmentsAndComposerText() throws {
        let persistence = InMemoryPersistence()
        let store = try conformanceStore(persistence: persistence)
        let attachment = MutationAttachmentRef(marker: 1, kind: .image, name: "photo.png", mediaType: "image/png", size: 4)
        var intent = textIntent("with attachment")
        intent.attachments = [attachment]
        intent.composerText = "with attachment [image 1]"
        let record = try store.enqueue(intent)
        let reloaded = MutationOutboxStore(persistence: persistence, key: "outbox", now: { Date() })
        let read = try #require(reloaded.outbox(record.clientMutationId))
        #expect(read.attachments == [attachment])
        #expect(read.composerText == "with attachment [image 1]")
    }

    @Test(arguments: ["", "   "])
    func enqueueRejectsAnEmptyTarget(_ ref: String) throws {
        let store = try conformanceStore()
        #expect(throws: MutationOutboxStore.StoreError.targetRequired) { try store.enqueue(textIntent("no target", target: ref)) }
        #expect(throws: MutationOutboxStore.StoreError.targetRequired) { try store.enqueueInterruptAndCancel(interruptIntent(target: ref)) }
    }

    @Test func intentSequenceIsGapFreeAndPerTarget() throws {
        let store = try conformanceStore()
        let first = try store.enqueue(textIntent("first"))
        let second = try store.enqueue(textIntent("second"))
        let other = try store.enqueue(textIntent("other", target: otherTarget))
        #expect(first.intentSequence == 1)
        #expect(second.intentSequence == 2)
        #expect(other.intentSequence == 1)
    }

    @Test func anIdHeldInAnyStoreIsRefusedAndRollsTheSequenceBack() throws {
        let store = MutationOutboxStore(persistence: InMemoryPersistence(), key: "outbox", makeID: { "same" }, now: { Date() })
        let first = try store.enqueue(textIntent("first", displayed: true))
        try store.settleReceipt(first.clientMutationId, projectionState: .pending)
        #expect(throws: MutationOutboxStore.StoreError.duplicateMutationId("same")) { try store.enqueue(textIntent("second")) }
        #expect(store.snapshot.targets[target]?.lastSequence == 1)
    }

    @Test func markAttemptedFlipsASubmittingRecordAndRefusesOthers() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("attempt me"))
        #expect(try store.markAttempted(record.clientMutationId))
        #expect(store.outbox(record.clientMutationId)?.attempted == true)
        #expect(try !store.markAttempted("missing"))
        try store.markUnknown(record.clientMutationId)
        #expect(try !store.markAttempted(record.clientMutationId))
    }

    @Test func unmarkAttemptedReturnsAOnceAttemptedRowToItsNeverAttemptedShape() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("refused in band"))
        try store.markAttempted(record.clientMutationId)
        #expect(try store.unmarkAttempted(record.clientMutationId))
        let row = try #require(store.outbox(record.clientMutationId))
        #expect(row.state == .submitting && !row.attempted && row.unresolvedAttempts == 0)
    }

    @Test func unmarkAttemptedReopensARowParkedWhileItsOnlyAttemptWasRefused() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("parked mid-attempt"))
        try store.markAttempted(record.clientMutationId)
        try store.markUnknown(record.clientMutationId)
        #expect(try store.unmarkAttempted(record.clientMutationId))
        let row = try #require(store.outbox(record.clientMutationId))
        #expect(row.state == .submitting && !row.attempted && row.unresolvedAttempts == 0)
    }

    @Test func unmarkAttemptedHoldsARowCancelledWhenAStopInterruptedTheRefusedAttempt() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("stopped mid-attempt"))
        try store.markAttempted(record.clientMutationId)
        try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(try !store.unmarkAttempted(record.clientMutationId))
        #expect(store.outbox(record.clientMutationId)?.state == .canceled)
    }

    @Test func unmarkAttemptedHoldsAParkedRowCancelledWhenAStopInterruptedTheRefusedAttempt() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("parked, then stopped"))
        try store.markAttempted(record.clientMutationId)
        try store.markUnknown(record.clientMutationId)
        try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(try !store.unmarkAttempted(record.clientMutationId))
        #expect(store.outbox(record.clientMutationId)?.state == .canceled)
    }

    @Test func theInterruptsOwnRefusedAttemptRedeliversRatherThanFenceCancels() throws {
        let store = try conformanceStore()
        let interrupt = try store.enqueueInterruptAndCancel(interruptIntent())
        try store.markAttempted(interrupt.clientMutationId)
        #expect(try store.unmarkAttempted(interrupt.clientMutationId))
        let row = try #require(store.outbox(interrupt.clientMutationId))
        #expect(row.state == .submitting && !row.attempted)
    }

    @Test func markAttemptedCountsConcurrentUnresolvedAttempts() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("two attempts, one row"))
        try store.markAttempted(record.clientMutationId)
        try store.markAttempted(record.clientMutationId)
        let row = try #require(store.outbox(record.clientMutationId))
        #expect(row.attempted && row.unresolvedAttempts == 2)
    }

    @Test func unmarkAttemptedRollsBackOnlyTheRefusedAttempt() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("earlier attempt unresolved"))
        try store.markAttempted(record.clientMutationId)
        try store.markAttempted(record.clientMutationId)
        #expect(try !store.unmarkAttempted(record.clientMutationId))
        var row = try #require(store.outbox(record.clientMutationId))
        #expect(row.state == .submitting && row.attempted && row.unresolvedAttempts == 1)
        #expect(try store.unmarkAttempted(record.clientMutationId))
        row = try #require(store.outbox(record.clientMutationId))
        #expect(row.state == .submitting && !row.attempted && row.unresolvedAttempts == 0)
    }

    @Test func unmarkAttemptedKeepsAParkedRowBlockedWhileEarlierEvidenceRemains() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("parked with earlier evidence"))
        try store.markAttempted(record.clientMutationId)
        try store.markAttempted(record.clientMutationId)
        try store.markUnknown(record.clientMutationId)
        #expect(try !store.unmarkAttempted(record.clientMutationId))
        let row = try #require(store.outbox(record.clientMutationId))
        #expect(row.state == .blockedUnknown && row.attempted && row.unresolvedAttempts == 1)
        #expect(try !store.unmarkAttempted("missing"))
    }

    @Test func markUnknownsOnlyAttemptedGuardRefusesAnUnattemptedRecord() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("unknown outcome"))
        #expect(try !store.markUnknown(record.clientMutationId, onlyAttempted: true))
        #expect(store.outbox(record.clientMutationId)?.state == .submitting)
        try store.markAttempted(record.clientMutationId)
        #expect(try store.markUnknown(record.clientMutationId, onlyAttempted: true))
        #expect(store.outbox(record.clientMutationId)?.state == .blockedUnknown)
    }

    @Test func anAttemptBeforeSettlementLeavesNoAttemptEvidenceOnTheAcceptedCopy() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("attempted before receipt", displayed: true))
        try store.markAttempted(record.clientMutationId)
        #expect(try store.settleReceipt(record.clientMutationId, projectionState: .pending))
        #expect(store.outbox(record.clientMutationId) == nil)
        let accepted = try #require(store.accepted(record.clientMutationId))
        #expect(accepted.state == .accepted && !accepted.attempted && accepted.unresolvedAttempts == 0)
    }

    @Test func nextDispatchableIsBlockedByAnEarlierUnknownOnTheSameTargetOnly() throws {
        let store = try conformanceStore()
        let first = try store.enqueue(textIntent("first"))
        let second = try store.enqueue(textIntent("second"))
        let other = try store.enqueue(textIntent("other", target: otherTarget))
        try store.markAttempted(first.clientMutationId)
        try store.markUnknown(first.clientMutationId)

        #expect(store.nextDispatchable(target) == nil)
        #expect(store.nextDispatchable(otherTarget)?.clientMutationId == other.clientMutationId)
        try store.settleApplied(first.clientMutationId)
        #expect(store.nextDispatchable(target)?.clientMutationId == second.clientMutationId)
    }

    @Test func aCancelledHeadDoesNotHoldTheLine() throws {
        let store = try conformanceStore()
        try store.enqueue(textIntent("cancelled"))
        let interrupt = try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(store.nextDispatchable(target)?.clientMutationId == interrupt.clientMutationId)
    }

    @Test func restoreProvenAbsentRequeuesOnlyTheSelectedTargetsOmittedRecords() throws {
        let store = try conformanceStore()
        let omitted = try store.enqueue(textIntent("omitted"))
        let named = try store.enqueue(textIntent("named"))
        let elsewhere = try store.enqueue(textIntent("blocked elsewhere", target: otherTarget))
        for record in [omitted, named, elsewhere] { try store.markUnknown(record.clientMutationId) }

        let restored = try store.restoreProvenAbsent(target, authoritativeIds: [named.clientMutationId])
        #expect(restored.map(\.clientMutationId) == [omitted.clientMutationId])
        #expect(store.outbox(omitted.clientMutationId)?.state == .submitting)
        #expect(store.outbox(named.clientMutationId)?.state == .blockedUnknown)
        #expect(store.outbox(elsewhere.clientMutationId)?.state == .blockedUnknown)
    }

    @Test func stopCancelsUnattemptedRowsAndCommitsTheInterruptWithThem() throws {
        let store = try conformanceStore()
        let queued = try store.enqueue(textIntent("queued"))
        let inFlight = try store.enqueue(textIntent("in flight"))
        try store.markAttempted(inFlight.clientMutationId)
        let other = try store.enqueue(textIntent("other ref", target: otherTarget))

        let interrupt = try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(interrupt.payload.methodName == "turn/interrupt")
        #expect(interrupt.state == .submitting && !interrupt.attempted)
        #expect(store.outbox(queued.clientMutationId)?.state == .canceled)
        #expect(store.outbox(inFlight.clientMutationId)?.state == .submitting)
        #expect(store.outbox(inFlight.clientMutationId)?.attempted == true)
        #expect(store.outbox(other.clientMutationId)?.state == .submitting)
        #expect(store.stopEpoch(of: target) == 1)
        #expect(store.stopEpoch(of: otherTarget) == 0)
    }

    @Test func aStopThatFailsToSaveChangesNothing() throws {
        let persistence = FailingPersistence()
        let store = try conformanceStore(persistence: persistence)
        let queued = try store.enqueue(textIntent("queued"))
        persistence.failing = true
        #expect(throws: FailingPersistence.Refused.self) { try store.enqueueInterruptAndCancel(interruptIntent()) }
        #expect(store.outbox(queued.clientMutationId)?.state == .submitting)
        #expect(store.stopEpoch(of: target) == 0)
        #expect(store.outbox(for: target).count == 1)
    }

    @Test func aSendBornAfterAStopItsPressDidNotSeeIsCancelled() throws {
        let store = try conformanceStore()
        let barrier = MutationStopBarrier(stopEpoch: store.stopEpoch(of: target))
        try store.enqueueInterruptAndCancel(interruptIntent())
        let late = try store.enqueue(textIntent("pressed before the stop landed"), barrier: barrier)
        #expect(late.state == .canceled)
        let fresh = try store.enqueue(textIntent("pressed after"), barrier: MutationStopBarrier(stopEpoch: store.stopEpoch(of: target)))
        #expect(fresh.state == .submitting)
    }

    @Test func aCancelledRecordCannotBeAttemptedOrReclassified() throws {
        let store = try conformanceStore()
        let queued = try store.enqueue(textIntent("queued"))
        try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(try !store.markAttempted(queued.clientMutationId))
        #expect(try !store.markUnknown(queued.clientMutationId))
        let row = try #require(store.outbox(queued.clientMutationId))
        #expect(row.state == .canceled && !row.attempted)
    }

    @Test func transferToRecoveryMovesARecordOutOfTheOutboxWithTheReason() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("steer that lost its turn"))
        let recovery = try #require(try store.transferToRecovery(record.clientMutationId, kind: .rejected, reason: "turn is not active"))
        #expect(recovery.clientMutationId == record.clientMutationId)
        #expect(recovery.recoveryKind == .rejected)
        #expect(recovery.recoveryReason == "turn is not active")
        #expect(store.outbox(record.clientMutationId) == nil)
        #expect(store.recovery(record.clientMutationId)?.recoveryReason == "turn is not active")
    }

    @Test func targetRefsReportsEveryTargetWithAWaitingOrAcceptedRecord() throws {
        let store = try conformanceStore()
        try store.enqueue(textIntent("a"))
        let accepted = try store.enqueue(textIntent("b", target: otherTarget, displayed: true))
        try store.settleReceipt(accepted.clientMutationId, projectionState: .pending)
        #expect(store.accepted(accepted.clientMutationId)?.state == .accepted)
        #expect(store.targetRefs() == [target, otherTarget].sorted())
    }

    @Test func aPendingReceiptForANoteKeepsAnAcceptedCopy() throws {
        let store = try conformanceStore()
        let note = try store.enqueue(noteIntent("saved note"))
        #expect(try store.settleReceipt(note.clientMutationId, projectionState: .pending))
        #expect(store.accepted(note.clientMutationId)?.state == .accepted)
        #expect(store.outbox(note.clientMutationId) == nil)
    }

    @Test func aPendingReceiptForAReceiptOnlyControlKeepsNoCopy() throws {
        let store = try conformanceStore()
        let stop = try store.enqueue(interruptIntent())
        #expect(try store.settleReceipt(stop.clientMutationId, projectionState: .pending))
        #expect(store.accepted(stop.clientMutationId) == nil)
        #expect(store.outbox(stop.clientMutationId) == nil)
    }

    private struct NoteScenario {
        let refusedOlder, orphanedOlder, settling, newer, otherMethod, otherTarget: MutationRecord
    }

    private func seedSupersededNoteScenario(_ store: MutationOutboxStore) throws -> NoteScenario {
        let refusedOlder = try store.enqueue(noteIntent("refused older"))
        try store.transferToRecovery(refusedOlder.clientMutationId, kind: .rejected, reason: "note refused")
        let orphanedOlder = try store.enqueue(noteIntent("orphaned older"))
        try store.transferToRecovery(orphanedOlder.clientMutationId, kind: .orphaned)
        let otherMethod = try store.enqueue(textIntent("a turn"))
        try store.transferToRecovery(otherMethod.clientMutationId, kind: .rejected, reason: "turn refused")
        let settling = try store.enqueue(noteIntent("settling now"))
        let newer = try store.enqueue(noteIntent("newer still"))
        try store.transferToRecovery(newer.clientMutationId, kind: .rejected, reason: "note refused")
        let elsewhere = try store.enqueue(noteIntent("elsewhere", target: otherTarget))
        try store.transferToRecovery(elsewhere.clientMutationId, kind: .orphaned)
        return NoteScenario(
            refusedOlder: refusedOlder, orphanedOlder: orphanedOlder, settling: settling,
            newer: newer, otherMethod: otherMethod, otherTarget: elsewhere
        )
    }

    private func expectSupersedeDroppedEarlierNotes(_ store: MutationOutboxStore, _ ids: NoteScenario) {
        #expect(store.recovery(ids.refusedOlder.clientMutationId) == nil)
        #expect(store.recovery(ids.orphanedOlder.clientMutationId) == nil)
        #expect(store.recovery(ids.newer.clientMutationId) != nil)
        #expect(store.recovery(ids.otherMethod.clientMutationId) != nil)
        #expect(store.recovery(ids.otherTarget.clientMutationId) != nil)
    }

    @Test func settleReceiptDiscardsATargetsSupersededNoteRecoveryRows() throws {
        let store = try conformanceStore()
        let ids = try seedSupersededNoteScenario(store)
        #expect(try store.settleReceipt(ids.settling.clientMutationId, projectionState: .pending))
        expectSupersedeDroppedEarlierNotes(store, ids)
    }

    @Test func settleAppliedDiscardsATargetsSupersededNoteRecoveryRows() throws {
        let store = try conformanceStore()
        let ids = try seedSupersededNoteScenario(store)
        #expect(try store.settleApplied(ids.settling.clientMutationId)?.clientMutationId == ids.settling.clientMutationId)
        expectSupersedeDroppedEarlierNotes(store, ids)
    }

    @Test func settlingANonNoteIntentPreservesTheTargetsRefusedNoteRows() throws {
        let store = try conformanceStore()
        let refused = try store.enqueue(noteIntent("refused older"))
        try store.transferToRecovery(refused.clientMutationId, kind: .rejected, reason: "note refused")
        let settling = try store.enqueue(textIntent("a turn"))
        #expect(try store.settleReceipt(settling.clientMutationId, projectionState: .pending))
        #expect(store.recovery(refused.clientMutationId) != nil)
    }

    @Test func settlingANonNoteIntentByApplyPreservesTheTargetsRefusedNoteRows() throws {
        let store = try conformanceStore()
        let refused = try store.enqueue(noteIntent("refused older"))
        try store.transferToRecovery(refused.clientMutationId, kind: .rejected, reason: "note refused")
        let settling = try store.enqueue(textIntent("a turn"))
        #expect(try store.settleApplied(settling.clientMutationId)?.clientMutationId == settling.clientMutationId)
        #expect(store.recovery(refused.clientMutationId) != nil)
    }

    @Test func aNoteSettlingFromRecoveryStillSupersedesEarlierNoteRows() throws {
        let store = try conformanceStore()
        let older = try store.enqueue(noteIntent("refused older"))
        try store.transferToRecovery(older.clientMutationId, kind: .rejected, reason: "note refused")
        let settling = try store.enqueue(noteIntent("recovered then receipted"))
        try store.transferToRecovery(settling.clientMutationId, kind: .rejected, reason: "note refused")
        #expect(try store.settleReceipt(settling.clientMutationId, projectionState: .pending))
        #expect(store.recovery(older.clientMutationId) == nil)
    }

    // The native adapter's own contracts beyond the shared suite.

    @Test func pruneRetiresOnlyAcceptedTurnCopiesTheReadCouldHaveSeen() throws {
        var clock = Date(timeIntervalSince1970: 100)
        var next = 0
        let store = MutationOutboxStore(
            persistence: InMemoryPersistence(),
            key: "outbox",
            makeID: { next += 1; return "m\(next)" },
            now: { clock }
        )
        let listed = try store.enqueue(textIntent("listed", displayed: true))
        let unlisted = try store.enqueue(textIntent("unlisted", displayed: true))
        let note = try store.enqueue(noteIntent("note"))
        for record in [listed, unlisted, note] {
            try store.settleReceipt(record.clientMutationId, projectionState: .pending)
        }
        let readStarted = clock
        clock = Date(timeIntervalSince1970: 200)
        let late = try store.enqueue(textIntent("accepted after the read began", displayed: true))
        try store.settleReceipt(late.clientMutationId, projectionState: .pending)

        let pruned = try store.pruneUnlistedAccepted(target, acceptedBefore: readStarted, authoritativeIds: [listed.clientMutationId])
        #expect(pruned == [unlisted.clientMutationId])
        #expect(store.accepted(listed.clientMutationId) != nil)
        #expect(store.accepted(note.clientMutationId) != nil)
        #expect(store.accepted(late.clientMutationId) != nil)
    }

    @Test func discardUndeliveredKeepsOnlyRowsThatAreOut() throws {
        let store = try conformanceStore()
        let unsent = try store.enqueue(textIntent("not gone out"))
        let owed = try store.enqueue(textIntent("still owed"))
        try store.markAttempted(owed.clientMutationId)
        let uncertain = try store.enqueue(textIntent("uncertain"))
        try store.markAttempted(uncertain.clientMutationId)
        try store.markUnknown(uncertain.clientMutationId)
        #expect(try !store.discardUndelivered(owed.clientMutationId, targetRef: target))
        #expect(try store.discardUndelivered(unsent.clientMutationId, targetRef: target))
        #expect(store.outbox(for: target).map(\.clientMutationId) == [owed.clientMutationId, uncertain.clientMutationId])
        #expect(try !store.discardUndelivered(uncertain.clientMutationId, targetRef: otherTarget))
        #expect(try store.discardUndelivered(uncertain.clientMutationId, targetRef: target))
        #expect(store.outbox(uncertain.clientMutationId) == nil)
    }

    @Test func releaseCanceledMovesTheRowBehindTheInterruptUnlessALaterStopLanded() throws {
        let store = try conformanceStore()
        let held = try store.enqueue(textIntent("held by stop"))
        let interrupt = try store.enqueueInterruptAndCancel(interruptIntent())
        let press = MutationStopBarrier(stopEpoch: store.stopEpoch(of: target))
        #expect(try store.releaseCanceled(held.clientMutationId, targetRef: target, barrier: press))
        let released = try #require(store.outbox(held.clientMutationId))
        #expect(released.state == .submitting)
        #expect(released.intentSequence > interrupt.intentSequence)
        #expect(store.nextDispatchable(target)?.clientMutationId == interrupt.clientMutationId)

        let again = try store.enqueue(textIntent("held again"))
        let stalePress = MutationStopBarrier(stopEpoch: store.stopEpoch(of: target))
        try store.enqueueInterruptAndCancel(interruptIntent())
        #expect(try !store.releaseCanceled(again.clientMutationId, targetRef: target, barrier: stalePress))
        #expect(store.outbox(again.clientMutationId)?.state == .canceled)
    }

    @Test func discardRecoveryIsScopedToItsTarget() throws {
        let store = try conformanceStore()
        let record = try store.enqueue(textIntent("refused"))
        try store.transferToRecovery(record.clientMutationId, kind: .rejected)
        #expect(try !store.discardRecovery(record.clientMutationId, targetRef: otherTarget))
        #expect(try store.discardRecovery(record.clientMutationId, targetRef: target))
        #expect(store.recovery(record.clientMutationId) == nil)
    }
}

/// Persistence whose saves fail while `failing` is set, for proving a failed
/// write leaves the store as it was.
final class FailingPersistence: Persistence {
    struct Refused: Error {}
    private let inner = InMemoryPersistence()
    private let refusing = Mutex(false)

    var failing: Bool {
        get { refusing.withLock { $0 } }
        set { refusing.withLock { $0 = newValue } }
    }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        try inner.load(type, forKey: key)
    }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        if failing { throw Refused() }
        try inner.save(value, forKey: key)
    }

    func remove(forKey key: String) throws {
        if failing { throw Refused() }
        try inner.remove(forKey: key)
    }
}
