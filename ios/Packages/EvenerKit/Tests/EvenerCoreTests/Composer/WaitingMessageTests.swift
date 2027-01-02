import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from the queue cases of mobile-native/src/session/ghosts.test.ts
// (queueGhosts, whatCanActNow, ghostActionTarget) and the queued-message
// handlers of mobile-native/src/screens.tsx (queuedGhostAction).

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct WaitingMessageTests {
    let connection = FakeHubConnection()
    let persistence = InMemoryPersistence()
    let source = FakeThreadSource()

    init() {
        source.thread = working(queue: ["entry-1": "first", "entry-2": "second"])
    }

    /// A working session whose queue holds `queue`, in the order given.
    func working(
        queue: KeyValuePairs<String, String>, status: String = ThreadStatusValue.active, images: [Int] = []
    ) -> ThreadModel {
        var model = threadModel(status: status, queueDepth: queue.count)
        let emptyNames = Array(repeating: [String](), count: queue.count)
        model.queue = QueueState(
            depth: queue.count, revision: 9, ids: queue.map(\.key), texts: queue.map(\.value),
            skillNames: emptyNames, commandNames: emptyNames, mentions: Array(repeating: [], count: queue.count),
            imageCounts: images.isEmpty ? Array(repeating: 0, count: queue.count) : images)
        return model
    }

    func makeComposer() throws -> (ComposerStore, MutationRuntime) {
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: persistence, key: "outbox", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        let composer = ComposerStore(
            ref: testTarget.ref, runtime: runtime, source: source, persistence: persistence, draftKey: "draft:local:s1")
        return (composer, runtime)
    }

    /// The rows a view would hold for the thread as it is now.
    var rows: [PendingRow] {
        PendingRows(queue: source.thread?.queue, statusType: source.thread?.status.type ?? "", pending: []).shown
    }

    func answerCancels() {
        connection.on(.turnCancelQueued) { params in
            var value = receipt(params.clientMutationId, projection: .removed, queueEntryIds: [params.expectedEntryId])
            value.instanceId = "instance-1"
            return TurnCancelQueuedResponse(removedText: "gone", receipt: value)
        }
    }

    // MARK: What is on offer

    @Test func steeringTheObservedQueueUsesItsRevisionOnceAndLeavesTheDraftAlone() throws {
        let (composer, runtime) = try makeComposer()
        let shown = try #require(composer.queuedSteer)
        #expect(composer.draft.isEmpty && composer.actions.primary == .stop)
        source.thread?.instanceId = UUID().uuidString
        #expect(throws: WaitingMessageError.unavailable) { try composer.steerQueued(shown) }
        source.thread?.instanceId = testTarget.instanceId
        source.thread?.queue?.revision += 1
        #expect(throws: WaitingMessageError.unavailable) { try composer.steerQueued(shown) }
        let current = try #require(composer.queuedSteer)
        let draft = UUID().uuidString
        try composer.setText(draft)
        let record = try composer.steerQueued(current)
        guard case .drain(let params) = record.payload else { Issue.record("Expected a queue drain"); return }
        #expect(params.input.isEmpty && params.expectedQueueRevision == 10)
        #expect(params.expectedInstanceId == testTarget.expectedInstanceId)
        #expect(composer.draft.text == draft)
        #expect(!record.canRestoreDraft)
        #expect(composer.queuedSteer == nil)
        #expect(throws: WaitingMessageError.unavailable) { try composer.steerQueued(current) }
        #expect(runtime.store.outbox(for: testTarget.ref).map(\.clientMutationId) == [record.clientMutationId])
    }

    @Test func aQueuedMessageOffersSteerNowEditAndRemoveWhileTheTurnRuns() throws {
        let (composer, _) = try makeComposer()
        #expect(composer.actions(for: rows[0]) == [.steerNow, .edit, .remove])
    }

    @Test func aQueueAStopParkedStillOffersAllThree() throws {
        source.thread = working(queue: ["entry-1": "first"], status: ThreadStatusValue.idle)
        let (composer, _) = try makeComposer()
        #expect(rows[0].state == .held)
        #expect(composer.actions(for: rows[0]) == [.steerNow, .edit, .remove])
        #expect(composer.queuedSteer?.parked == true)
    }

    @Test func aMessageCarryingAnAttachmentOrNoTextCannotBeEdited() throws {
        source.thread = working(queue: ["entry-1": "with a picture", "entry-2": "  "], images: [1, 0])
        let (composer, _) = try makeComposer()
        #expect(composer.actions(for: rows[0]) == [.steerNow, .remove])
        #expect(composer.actions(for: rows[1]) == [.steerNow, .remove])
    }

    @Test func aHarnessThatCannotSteerOffersNoSteerNow() throws {
        source.thread?.capabilities.steer = false
        let (composer, _) = try makeComposer()
        #expect(composer.actions(for: rows[0]) == [.edit, .remove])
        #expect(composer.queuedSteer == nil)
    }

    @Test func nothingIsOfferedWhileTheHubIsAway() throws {
        let (composer, _) = try makeComposer()
        let row = rows[0]
        connection.isConnected = false
        #expect(composer.actions(for: row).isEmpty)
        #expect(composer.queuedSteer == nil)
    }

    /// The queue of a session that shut down is in its files, where only the
    /// daemon a resume starts can change it. A press on a row drawn before the
    /// session ended must not copy a message that still runs.
    @Test(arguments: [ThreadStatusValue.ended, ThreadStatusValue.closed, ThreadStatusValue.notLoaded])
    func theQueueOfAStoppedSessionOffersNothing(_ status: String) async throws {
        let (composer, _) = try makeComposer()
        let drawn = rows[0]
        source.thread = working(queue: ["entry-1": "first", "entry-2": "second"], status: status)
        for row in [drawn, rows[0]] {
            #expect(composer.actions(for: row).isEmpty)
            await #expect(throws: WaitingMessageError.unavailable) { try await composer.edit(row) }
            await #expect(throws: WaitingMessageError.unavailable) { try await composer.remove(row) }
        }
        #expect(composer.queuedSteer == nil)
        #expect(composer.draft.isEmpty)
        #expect(connection.calls(to: .turnCancelQueued).isEmpty)
    }

    @Test func anEntryTheHubGaveNoIdOffersNothing() throws {
        source.thread?.queue = QueueState(depth: 1, revision: 9, texts: ["anonymous"])
        let (composer, _) = try makeComposer()
        #expect(composer.actions(for: rows[0]).isEmpty)
    }

    @Test func aMessageThatLeftTheQueueOffersNothing() throws {
        let (composer, _) = try makeComposer()
        let row = rows[1]
        source.thread = working(queue: ["entry-1": "first"])
        #expect(composer.actions(for: row).isEmpty)
    }

    /// The row is drawn once, and the store decides what it still offers.
    @Test func thisPhonesOwnMessageOffersOnlyRemovalAndNotWhileItIsOut() throws {
        let (composer, runtime) = try makeComposer()
        // Dropping it is this phone's own business, so it needs no hub.
        connection.isConnected = false
        let record = try runtime.submit(
            .send, to: testTarget, input: ComposerInput.build(text: "hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        let row = try #require(PendingRows(queue: nil, statusType: "", pending: composer.pendingInputs).shown.first)
        #expect(composer.actions(for: row) == [.remove])
        try runtime.store.markAttempted(record.clientMutationId)
        #expect(composer.actions(for: row).isEmpty)
        try runtime.store.markUnknown(record.clientMutationId)
        #expect(composer.actions(for: row) == [.remove])
    }

    /// The row, as the composer's own projection of what this phone holds.
    private func ownRow(_ id: String, _ runtime: MutationRuntime) throws -> PendingRow {
        let rows = PendingRows(queue: nil, statusType: "", pending: runtime.pendingInputs(for: testTarget.ref))
        return try #require(rows.inDock.first { $0.clientMutationId == id })
    }

    enum Outcome: CaseIterable { case unsent, unanswered, unknown, accepted }

    /// A message of this phone in a session whose history the hub cannot read.
    private func waiting(_ outcome: Outcome, _ runtime: MutationRuntime) throws -> MutationRecord {
        connection.isConnected = false
        runtime.attach(source, to: testTarget.ref)
        let record = try runtime.submit(
            .send, to: testTarget, input: ComposerInput.build(text: "hello"), composerText: "hello",
            barrier: runtime.stopBarrier(for: testTarget.ref))
        if outcome != .unsent { try runtime.store.markAttempted(record.clientMutationId) }
        if outcome == .unknown { try runtime.store.markUnknown(record.clientMutationId) }
        if outcome == .accepted { try runtime.store.settleReceipt(record.clientMutationId, projectionState: .pending) }
        source.thread = nil
        source.historyUnreadable = true
        return record
    }

    @Test(arguments: Outcome.allCases)
    func aMessageThatWaitsForAnUnreadableHistoryCanBeEdited(_ outcome: Outcome) async throws {
        let (composer, runtime) = try makeComposer()
        let record = try waiting(outcome, runtime)
        let row = try ownRow(record.clientMutationId, runtime)
        #expect(row.awaitsHistory == (outcome == .unsent))
        #expect(composer.actions(for: row) == [.edit, .remove])

        try await composer.edit(row)
        #expect(composer.draft.text == "hello")
        #expect(composer.earlierCopyDelivery == (outcome == .unsent ? nil : .uncertain))
        #expect(composer.pendingInputs.isEmpty && composer.refused.isEmpty)
    }

    @Test(arguments: Outcome.allCases)
    func aMessageThatWaitsForAnUnreadableHistoryCanBeRemoved(_ outcome: Outcome) async throws {
        let (composer, runtime) = try makeComposer()
        let record = try waiting(outcome, runtime)
        try await composer.remove(try ownRow(record.clientMutationId, runtime))
        #expect(composer.draft.isEmpty)
        #expect(composer.pendingInputs.isEmpty && composer.refused.isEmpty)
    }

    @Test func aMessageThatIsOutCannotBeTakenBackOnceTheHistoryWasRead() async throws {
        let (composer, runtime) = try makeComposer()
        let record = try waiting(.unanswered, runtime)
        let row = try ownRow(record.clientMutationId, runtime)
        #expect(row.state == .uncertain)
        source.historyUnreadable = false
        #expect(composer.actions(for: row).isEmpty)
        await #expect(throws: WaitingMessageError.unavailable) { try await composer.edit(row) }
        await #expect(throws: WaitingMessageError.unavailable) { try await composer.remove(row) }
        #expect(composer.draft.isEmpty)
        #expect(composer.pendingInputs.map(\.id) == [record.clientMutationId])
    }

    @Test func anUnsentMessageCanOnlyBeRemovedOnceTheHistoryWasRead() async throws {
        let (composer, runtime) = try makeComposer()
        let record = try waiting(.unsent, runtime)
        let row = try ownRow(record.clientMutationId, runtime)
        source.historyUnreadable = false
        #expect(composer.actions(for: row) == [.remove])
        await #expect(throws: WaitingMessageError.unavailable) { try await composer.edit(row) }
        #expect(composer.pendingInputs.map(\.id) == [record.clientMutationId])
        try await composer.remove(row)
        #expect(composer.draft.isEmpty)
        #expect(composer.pendingInputs.isEmpty)
    }

    // MARK: Steer now

    @Test func anIncompleteQueueRequiresItsOwningInputBeforeEdit() async throws {
        source.thread?.queue?.skillNames = []
        let (composer, _) = try makeComposer()
        let touched = rows[0]
        await #expect(throws: WaitingMessageError.unavailable) { try await composer.edit(touched) }
        #expect(connection.calls(to: .turnCancelQueued).isEmpty)
        #expect(composer.draft.isEmpty)
        source.thread?.pendingMutations = [
            PendingMutation(clientMutationId: "m1", method: "turn/queue",
                            input: [InputItem(type: "text", text: "first"), InputItem(type: "skill", name: "review")],
                            queueEntryIds: ["entry-1"])
        ]
        answerCancels()
        try await composer.edit(touched)
        #expect(composer.draft.selections == [.skill("review")])
        #expect(try connection.params(of: .turnCancelQueued).map(\.expectedEntryId) == ["entry-1"])
    }

    @Test func editRestoresSkillsCommandsAndExactInlineMentions() async throws {
        source.thread?.queue?.skillNames = [["review"], ["build"]]
        source.thread?.queue?.commandNames = [["check"], []]
        source.thread?.queue?.texts = ["first", "🧪 /build /build"]
        source.thread?.queue?.mentions = [[], [InputMention(kind: "skill", name: "build", offset: 3)]]
        answerCancels()
        let (composer, _) = try makeComposer()
        let touched = rows
        try await composer.edit(touched[0])
        try await composer.edit(touched[1])
        #expect(composer.draft.text == "first\n\n🧪 /build /build")
        #expect(composer.draft.separateSelections == [.skill("review"), .command("check")])
        #expect(composer.draft.mentions == [InputMention(kind: "skill", name: "build", offset: 10)])
        #expect(try connection.params(of: .turnCancelQueued).map(\.expectedEntryId) == ["entry-1", "entry-2"])
    }

    @Test func aRefusedPromotionRestoresItsSelectionsAndKeepsAnUnrestorableCopy() throws {
        source.thread?.queue?.skillNames = [["review"], []]
        source.thread?.queue?.commandNames = [["check"], ["run"]]
        source.thread?.queue?.mentions = [[], [InputMention(kind: "command", name: "run", offset: 0)]]
        let (composer, runtime) = try makeComposer()
        let selected = try composer.steerNow(rows[0]).clientMutationId
        let mentioned = try composer.steerNow(rows[1]).clientMutationId
        try runtime.store.transferToRecovery(selected, kind: .rejected)
        try runtime.store.transferToRecovery(mentioned, kind: .rejected)
        let (reopened, restoredRuntime) = try makeComposer()
        try reopened.restoreRefused(selected)
        #expect(reopened.draft.text == "first")
        #expect(reopened.draft.selections == [.skill("review"), .command("check")])
        #expect(restoredRuntime.store.recovery(selected) == nil)
        let draft = reopened.draft
        #expect(throws: WaitingMessageError.unavailable) { try reopened.restoreRefused(mentioned) }
        #expect(reopened.draft == draft)
        #expect(restoredRuntime.store.recovery(mentioned) != nil)
        #expect(connection.calls(to: .turnCancelQueued).isEmpty)
    }

    @Test func aPromotionKeepsAnotherClientsFileAndImageInItsDurableDisplay() throws {
        let image = InputItem(type: "image", mediaType: "image/png", data: Data([1, 2, 3]), name: "diagram.png")
        let file = InputItem(type: "file", mediaType: "text/plain", name: "trace.txt", metadata: ["size": "32768"])
        source.thread?.queue?.clientMutationIds = ["m1", "m2"]
        source.thread?.pendingMutations = [
            PendingMutation(clientMutationId: "m1", method: "turn/queue", input: [InputItem(type: "file", name: "other")]),
            PendingMutation(clientMutationId: "m2", method: "turn/queue", input: [file, image], queueEntryIds: ["entry-2"])
        ]
        let (composer, runtime) = try makeComposer()
        let promoted = try composer.steerNow(rows[1])
        let saved = try #require(runtime.store.outbox(promoted.clientMutationId))
        #expect(saved.displayInput?.filter { $0.type != "text" } == [file, image])
        #expect(composer.pendingInputs.first?.attachmentCount == 2)
        let relaunched = MutationOutboxStore(persistence: persistence, key: "outbox", now: { Date() })
        #expect(relaunched.outbox(promoted.clientMutationId)?.displayInput == saved.displayInput)
        try runtime.store.transferToRecovery(promoted.clientMutationId, kind: .rejected)
        #expect(throws: WaitingMessageError.unavailable) { try composer.restoreRefused(promoted.clientMutationId) }
        #expect(composer.draft.isEmpty)
        #expect(runtime.store.recovery(promoted.clientMutationId) != nil)
    }

    @Test func aPromotionReadsAnAttachmentCountPastTheWireBoundAsUnknown() throws {
        let image = InputItem(type: "image", mediaType: "image/png", data: Data([1, 2, 3]), name: "diagram.png")
        source.thread?.queue?.clientMutationIds = ["m1", "m2"]
        source.thread?.queue?.imageCounts = [0, .min]
        source.thread?.queue?.fileCounts = [0, .max]
        source.thread?.pendingMutations = [
            PendingMutation(clientMutationId: "m2", method: "turn/queue", input: [image], queueEntryIds: ["entry-2"])
        ]
        let (composer, runtime) = try makeComposer()
        let promoted = try composer.steerNow(rows[1])
        #expect(runtime.store.outbox(promoted.clientMutationId)?.displayInput?.filter { $0.type != "text" } == [image])
    }

    @Test func steerNowPromotesTheMessageWhereItSitsNow() throws {
        let (composer, runtime) = try makeComposer()
        let sender = SessionActor(kind: "manager", managerRef: "studio:release", projectManager: true)
        source.thread?.queue?.actors = [SessionActor(kind: "human"), sender]
        let row = rows[1]
        // The entry ahead of it left the queue after the row was drawn, and
        // another message now sits where the row was.
        source.thread = working(queue: ["entry-2": "second", "entry-3": "third"])
        source.thread?.queue?.actors = [sender, SessionActor(kind: "human")]
        let record = try composer.steerNow(row)
        guard case .promote(let params) = record.payload else {
            Issue.record("not a promote")
            return
        }
        #expect(params.index == 0)
        #expect(params.expectedEntryId == "entry-2")
        #expect(params.expectedInstanceId == "instance-1")
        #expect(runtime.store.outbox(record.clientMutationId) != nil)
        // The words it steers with show while it is on its way.
        #expect(composer.pendingInputs.map(\.text) == ["second"])
        // The queue can lose the entry before the session names the steer.
        source.thread = working(queue: ["entry-3": "third"])
        let pending = PendingRows(queue: source.thread?.queue, statusType: "active", pending: composer.pendingInputs)
        #expect(pending.shown.map(\.managerRef) == [nil, sender.managerRef])
        #expect(pending.shown.last?.actor == sender)
        var promotion = PendingMutation(clientMutationId: record.clientMutationId,
            method: "turn/promoteQueuedAsSteer", queueEntryIds: ["entry-2"])
        let unnamed = PendingRows(queue: nil, statusType: "active", pending: composer.pendingInputs, projected: [promotion])
        #expect(unnamed.shown.map(\.managerRef) == [sender.managerRef])
        #expect(unnamed.shown.first?.actor == sender)
        promotion.actor = SessionActor(kind: "human")
        let settled = PendingRows(queue: nil, statusType: "active", pending: composer.pendingInputs, projected: [promotion])
        #expect(settled.shown.map(\.managerRef) == [nil])
    }

    @Test func steerNowOnAMessageThatLeftTheQueueWritesNothing() throws {
        let (composer, runtime) = try makeComposer()
        let row = rows[1]
        source.thread = working(queue: ["entry-1": "first"])
        #expect(throws: WaitingMessageError.unavailable) { try composer.steerNow(row) }
        #expect(runtime.store.targetRefs().isEmpty)
    }

    // MARK: Remove

    @Test func removeCancelsExactlyThatEntryWhereItSitsNow() async throws {
        answerCancels()
        let (composer, _) = try makeComposer()
        let row = rows[1]
        source.thread = working(queue: ["entry-2": "second", "entry-3": "third"])
        try await composer.remove(row)
        let sent = try #require(try connection.params(of: .turnCancelQueued).first)
        #expect(sent.index == 0)
        #expect(sent.expectedEntryId == "entry-2")
    }

    @Test func aRemovalTheHubDoesNotConfirmSaysSo() async throws {
        let (composer, _) = try makeComposer()
        await #expect(throws: WaitingMessageError.notRemoved) { try await composer.remove(rows[0]) }
    }

    @Test func removingThisPhonesUncertainMessageDropsItFromTheOutbox() async throws {
        source.thread = threadModel(status: ThreadStatusValue.idle)
        let (composer, runtime) = try makeComposer()
        try composer.setText("did this arrive")
        let record = try composer.send()
        #expect(try runtime.store.markAttempted(record.clientMutationId))
        #expect(try runtime.store.markUnknown(record.clientMutationId, onlyAttempted: true))
        let row = try #require(
            PendingRows(queue: nil, statusType: "", pending: composer.pendingInputs).shown.first)
        #expect(row.state == .uncertain)
        try await composer.remove(row)
        #expect(composer.pendingInputs.isEmpty)
        #expect(runtime.store.outbox(record.clientMutationId) == nil)
    }

    /// A session that cannot start has the hub refuse its message again and
    /// again, so the person must be able to take the message back.
    @Test func removingAMessageTheHubKeepsRefusingDropsItBetweenAttempts() async throws {
        source.thread = threadModel(status: ThreadStatusValue.idle)
        let (composer, runtime) = try makeComposer()
        try composer.setText("the folder is gone")
        let record = try composer.send()
        let row = try #require(
            PendingRows(queue: nil, statusType: "", pending: composer.pendingInputs).shown.first)
        #expect(try runtime.store.markAttempted(record.clientMutationId))
        #expect(composer.actions(for: row).isEmpty)

        #expect(try runtime.store.unmarkAttempted(record.clientMutationId))
        #expect(composer.actions(for: row) == [.remove])
        try await composer.remove(row)
        #expect(composer.pendingInputs.isEmpty)
        #expect(runtime.store.outbox(record.clientMutationId) == nil)
    }

    // MARK: Edit

    @Test func editPutsTheTextInTheDraftBeforeTheMessageLeavesTheQueue() async throws {
        let (composer, _) = try makeComposer()
        try composer.setText("already typing")
        var draftAtCancel: String?
        connection.on(.turnCancelQueued) { [composer] params in
            draftAtCancel = composer.draft.text
            var value = receipt(params.clientMutationId, projection: .removed, queueEntryIds: [params.expectedEntryId])
            value.instanceId = "instance-1"
            return TurnCancelQueuedResponse(removedText: "second", receipt: value)
        }
        try await composer.edit(rows[1])
        #expect(draftAtCancel == "already typing\n\nsecond")
        #expect(composer.draft.text == "already typing\n\nsecond")
        #expect(try connection.params(of: .turnCancelQueued).first?.expectedEntryId == "entry-2")
    }

    @Test func anEditWhoseRemovalFailsKeepsTheTextAndSaysItIsStillQueued() async throws {
        let (composer, _) = try makeComposer()
        await #expect(throws: WaitingMessageError.movedButStillQueued) { try await composer.edit(rows[0]) }
        #expect(composer.draft.text == "first")
    }

    @Test func aMessageThatCannotBeEditedIsLeftWhereItIs() async throws {
        source.thread = working(queue: ["entry-1": "with a picture"], images: [1])
        let (composer, _) = try makeComposer()
        await #expect(throws: WaitingMessageError.unavailable) { try await composer.edit(rows[0]) }
        #expect(composer.draft.text.isEmpty)
        #expect(connection.calls(to: .turnCancelQueued).isEmpty)
    }

    // MARK: Held by a Stop, and refused

    @Test func aMessageAStopHeldIsSentNowOrDropped() throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        let (composer, runtime) = try makeComposer()
        try composer.setText("one")
        let one = try composer.send()
        try composer.setText("two")
        let two = try composer.send()
        try composer.stop()
        #expect(composer.heldByStop.map(\.clientMutationId) == [one.clientMutationId, two.clientMutationId])
        #expect(composer.heldByStop.allSatisfy(composer.canSendHeld))

        #expect(try composer.sendHeld(one.clientMutationId))
        #expect(runtime.store.outbox(one.clientMutationId)?.state == .submitting)
        #expect(try composer.discardHeld(two.clientMutationId))
        #expect(runtime.store.outbox(two.clientMutationId) == nil)
        #expect(composer.heldByStop.isEmpty)
    }

    @Test func aHeldSteerThatDrainedAQueueThatHasSinceChangedCannotBeSent() throws {
        source.thread = threadModel(status: ThreadStatusValue.active, queueDepth: 2)
        let (composer, _) = try makeComposer()
        try composer.setText("and these")
        let drain = try composer.steer()
        try composer.stop()
        let held = try #require(composer.heldByStop.first { $0.clientMutationId == drain.clientMutationId })
        #expect(composer.canSendHeld(held))
        source.thread?.queue?.revision = 10
        #expect(!composer.canSendHeld(held))
    }

    @Test func aRefusedMessageCanBeDropped() throws {
        source.thread = threadModel(status: ThreadStatusValue.idle)
        let (composer, runtime) = try makeComposer()
        try composer.setText("no thanks")
        let record = try composer.send()
        try runtime.store.transferToRecovery(record.clientMutationId, kind: .rejected, reason: "turn is already active")
        #expect(composer.refused.map(\.clientMutationId) == [record.clientMutationId])
        try composer.discardRefused(record.clientMutationId)
        #expect(composer.refused.isEmpty)
        #expect(composer.draft.text.isEmpty)
    }
}
