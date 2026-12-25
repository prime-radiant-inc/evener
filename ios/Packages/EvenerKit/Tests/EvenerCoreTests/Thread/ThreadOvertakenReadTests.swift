import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A hub that forwards a read to another hub gets the answer and the live
/// updates by separate paths, so updates newer than the answer can reach the
/// phone before it.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ThreadOvertakenReadTests {
    typealias K = Kit
    let historyRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    let wire = FakeThreadWire()
    let stores: ThreadStores

    init() {
        stores = ThreadStores(wire: wire, clock: ManualClock(), diagnose: { _ in })
        stores.receive(.connected(generation: 1))
        wire.respond(to: WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe) { _ in EmptyResponse() }
    }

    private var reads: [ThreadReadParams] {
        wire.calls(to: historyRead.name).compactMap { try? $0.decoded(ThreadReadParams.self) }
    }

    /// The held call of the read numbered `count`, once it is out.
    private func heldRead(_ count: Int) async throws -> FakeThreadWire.Call {
        await eventually { self.reads.count == count }
        let call = try #require(wire.calls(to: historyRead.name).last)
        await wire.waitUntilHeld(call.index)
        return call
    }

    /// Answers `call` as of `length` recorded entries, one row each.
    private func answer(
        _ call: FakeThreadWire.Call, _ rows: [ThreadItem], length: Int, epoch: UInt = 0, status: String = "inProgress"
    ) throws {
        let request = try call.decoded(ThreadReadParams.self)
        try wire.resolve(call.index, with: K.read(
            [K.turn("t1", 1, rows, status: status)], epoch: epoch, length: length,
            requestGeneration: request.requestGeneration))
    }

    private func answerWithChanges(_ call: FakeThreadWire.Call, _ rows: [ThreadItem], length: Int) throws {
        let request = try call.decoded(ThreadReadParams.self)
        var answer = K.read([], length: length, requestGeneration: request.requestGeneration)
        answer.deltaOnly = true
        answer.changes = HistoryChanges(items: rows)
        try wire.resolve(call.index, with: answer)
    }

    private func receive(_ notifications: ThreadNotification...) {
        for notification in notifications { stores.receive(.notification(notification)) }
    }

    private func shown(_ store: ThreadStore) -> [String] {
        store.model?.turns.flatMap(\.items).map(\.id) ?? []
    }

    private func text(_ store: ThreadStore, of id: String) -> String? {
        store.model?.turns.flatMap(\.items).first { $0.id == id }?.text
    }

    private func rows(_ ordinals: UInt...) -> [ThreadItem] { ordinals.map { K.item("t1", $0) } }

    // MARK: The first read

    @Test func theFirstReadKeepsTheUpdatesThatOvertookIt() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        let read = try await heldRead(1)
        // The session's hub answered at 2 and recorded one more row, which
        // arrives first.
        receive(
            K.updated(rows(1), length: 2), K.status("active", activeTurnId: "t1"),
            K.updated(rows(2), length: 3))
        try answer(read, rows(0, 1), length: 2)
        #expect(shown(handle.store) == rows(0, 1, 2).map(\.id))
        #expect(handle.store.model?.status.type == "active")
        receive(K.updated(rows(3), length: 4))
        #expect(shown(handle.store) == rows(0, 1, 2, 3).map(\.id))
        #expect(handle.store.conversationCheckpoint?.snapshot?.length == 4)
    }

    @Test func aToolCallThatEndedBeforeTheOlderAnswerArrivedIsShownEnded() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        let read = try await heldRead(1)
        let ended = K.item("t1", 0) { $0.type = "commandExecution"; $0.status = "completed"; $0.version = 2 }
        receive(K.updated([ended], length: 2))
        try answer(read, [K.item("t1", 0) { $0.type = "commandExecution"; $0.status = "inProgress" }], length: 1)
        #expect(handle.store.model?.turns.flatMap(\.items).map(\.status) == ["completed"])
    }

    @Test func aSavedCopyReopenedKeepsTheUpdatesThatOvertookItsAnswer() async throws {
        let first = stores.open(K.ref)
        try answer(try await heldRead(1), rows(0), length: 1)
        await eventually { !first.store.isReading }
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()

        let second = stores.open(K.ref, checkpoint: Task { saved })
        defer { second.release() }
        let read = try await heldRead(2)
        receive(K.updated(rows(2), length: 3))
        try answerWithChanges(read, rows(1), length: 2)
        #expect(shown(second.store) == rows(0, 1, 2).map(\.id))
    }

    /// The bodies an outline left out arrive after it, so frames can come both
    /// before the outline and after it.
    @Test func updatesFromBeforeAndAfterAnOutlineLandInTheirOrder() async throws {
        let first = stores.open(K.ref)
        try answer(try await heldRead(1), rows(0), length: 1)
        await eventually { !first.store.isReading }
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch

        let second = stores.open(K.ref, checkpoint: Task { saved })
        defer { second.release() }
        let read = try await heldRead(2)
        receive(K.updated(rows(2), length: 3), K.status("active", activeTurnId: "t1"))
        try answerWithChanges(read, [K.item("t1", 1) { $0.bodyOmitted = true; $0.text = "" }], length: 2)
        await eventually { self.wire.calls(to: fetch.name).count == 1 }
        receive(K.status("idle"), K.updated(rows(3), length: 4))
        let bodies = try #require(wire.calls(to: fetch.name).first)
        await wire.waitUntilHeld(bodies.index)
        try wire.resolve(bodies.index, with: ThreadHistoryItemsFetchResponse(
            items: rows(1), snapshot: SnapshotIdentity(incarnation: "inc_a", length: 2), bootGeneration: "1"))
        await eventually { !second.store.isReading }
        #expect(shown(second.store) == rows(0, 1, 2, 3).map(\.id))
        #expect(second.store.model?.status.type == "idle")
    }

    /// Rows recorded while frames were lost lie between the answer and the
    /// update, so the next read must still ask for them.
    @Test func aResyncAmongTheKeptUpdatesStillOwesARead() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        let read = try await heldRead(1)
        receive(K.resync(), K.updated(rows(5), length: 6))
        try answer(read, rows(0), length: 1)
        #expect(shown(handle.store) == rows(0, 5).map(\.id))
        _ = try await heldRead(2)
        #expect(reads.last?.heldSnapshot?.length == 1)
    }

    @Test func updatesFromBeforeALossOfFramesAreNotTakenAsTheWholeStory() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        let read = try await heldRead(1)
        receive(K.updated(rows(1), length: 2))
        stores.receive(.missed)
        receive(K.updated(rows(5), length: 6))
        try answer(read, rows(0), length: 1)
        _ = try await heldRead(2)
        #expect(reads.last?.heldSnapshot?.length == 1)
    }

    // MARK: A read of a session already shown

    private func opened() async throws -> ThreadStoreHandle {
        let handle = stores.open(K.ref)
        try answer(try await heldRead(1), rows(0), length: 1)
        await eventually { !handle.store.isReading }
        return handle
    }

    @Test func theReadThatReplacesAnInvalidHistoryKeepsTheUpdatesThatOvertookIt() async throws {
        let handle = try await opened()
        defer { handle.release() }
        // The first update of the new epoch asks for the read.
        receive(K.updated(rows(1), epoch: 1, length: 2))
        let read = try await heldRead(2)
        receive(
            K.status("active", activeTurnId: "t1"), K.updated(rows(2), epoch: 1, length: 3))
        try answer(read, rows(0, 1), length: 2, epoch: 1)
        #expect(shown(handle.store) == rows(0, 1, 2).map(\.id))
        #expect(handle.store.model?.status.type == "active")
        receive(K.updated(rows(3), epoch: 1, length: 4))
        #expect(shown(handle.store) == rows(0, 1, 2, 3).map(\.id))
        #expect(handle.store.conversationCheckpoint?.snapshot?.length == 4)
    }

    @Test func aWarningHeardDuringAReadIsKeptOnce() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        try answer(try await heldRead(1), rows(0), length: 1, status: "completed")
        await eventually { !handle.store.isReading }
        receive(K.updated(rows(1), epoch: 1, length: 2))
        let read = try await heldRead(2)
        receive(
            .warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "w")),
            K.updated(rows(2), epoch: 1, length: 3))
        try answer(read, rows(0, 1), length: 2, epoch: 1, status: "completed")
        #expect(shown(handle.store) == rows(0, 1, 2).map(\.id))
        #expect(handle.store.unplacedWarnings.count == 1)
    }

    /// The answer replaces an invalid history and the text streamed over it,
    /// so the updates that overtook it bring both back: the text once.
    @Test func textStreamedBeforeAnOlderAnswerIsShownOnce() async throws {
        let handle = try await opened()
        defer { handle.release() }
        let begun = K.streamOverlay("t1", "r1", 1, "a")
        receive(K.updated(rows(1), epoch: 1, length: 2))
        let read = try await heldRead(2)
        receive(K.upserted(begun), K.delta(begun.key, "b"), K.updated(rows(2), epoch: 1, length: 3))
        try answer(read, rows(0, 1), length: 2, epoch: 1)
        #expect(text(handle.store, of: begun.key) == "ab")
        #expect(shown(handle.store).contains(rows(2)[0].id))
    }

    /// What is shown is newer than the answer and stays, so the updates are
    /// already in it.
    @Test func anAnswerTooOldToApplyRepeatsNoStreamedText() async throws {
        let handle = try await opened()
        defer { handle.release() }
        let begun = K.streamOverlay("t1", "r1", 1, "a")
        receive(K.upserted(begun))
        handle.store.requestRead()
        let read = try await heldRead(2)
        receive(K.updated(rows(1, 2), length: 3), K.delta(begun.key, "b"))
        try answer(read, rows(0, 1), length: 2)
        #expect(text(handle.store, of: begun.key) == "ab")
        #expect(handle.store.conversationCheckpoint?.snapshot?.length == 3)
    }

    // MARK: The rule

    private let base = Kit.read([Kit.turn("t1", 1)], length: 100)

    @Test func anAnswerThatContainsEveryUpdateTakesNothingFromBeforeIt() {
        let buffered = [K.status("active"), K.updated(rows(98), length: 99), K.updated(rows(99), length: 100)]
        #expect(notificationsPastRead(base, buffered).isEmpty)
        var saved = base
        saved.servedFrom = ThreadWireValues.ServedFrom.savedIndex
        saved.fallbackReason = "unavailable"
        #expect(notificationsPastRead(saved, [K.updated(rows(100), length: 101)]).isEmpty)
        var unversioned = base
        unversioned.snapshot = nil
        #expect(notificationsPastRead(unversioned, [K.updated(rows(100), length: 101)]).isEmpty)
    }

    @Test(arguments: [("2", UInt(0), "inc_a"), ("1", 1, "inc_a"), ("1", 0, "inc_b")])
    func theLengthOfAnotherRecordProvesNothing(boot: String, epoch: UInt, incarnation: String) {
        let other = K.updated(rows(100), bootGeneration: boot, epoch: epoch, incarnation: incarnation, length: 101)
        #expect(notificationsPastRead(base, [K.status("active"), other]).isEmpty)
    }

    @Test func aLaterUpdateKeepsAllButWhatTheAnswerCanAlreadyHold() {
        let own = K.streamOverlay("t1", "r2", 1, "a")
        let before = [K.status("active"), K.upserted(own), K.delta(own.key, "b")]
        let later = [K.updated(rows(101), length: 102), K.delta("answered", "d"), K.status("idle")]
        let buffered = [before[0], K.updated(rows(99), length: 100), K.delta("answered", "c")] + before[1...] + later
        #expect(notificationsPastRead(base, buffered) == before + later)
    }
}
