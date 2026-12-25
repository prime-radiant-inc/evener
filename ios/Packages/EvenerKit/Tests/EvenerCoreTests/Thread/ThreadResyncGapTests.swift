import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The length a read names after a resync: rows recorded while no
/// notification reached the phone lie between what it holds and the next
/// history update, and only a read brings them.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ThreadResyncGapTests {
    typealias K = Kit
    let historyRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe
    let wire = FakeThreadWire()
    let stores: ThreadStores

    /// The held row as it stands after the entries of the gap.
    let changedRow = K.item("t1", 0) { $0.version = 3; $0.status = "completed" }
    let missedRow = K.item("t1", 1)
    let noticedRow = K.item("t1", 5)

    init() {
        stores = ThreadStores(wire: wire, clock: ManualClock(), diagnose: { _ in })
        stores.receive(.connected(generation: 1))
        wire.respond(to: unsubscribe) { _ in EmptyResponse() }
        wire.respond(to: historyRead) { call in
            let params = try? call.decoded(ThreadReadParams.self)
            let held = K.item("t1", 0) { $0.status = "inProgress" }
            return K.read([K.turn("t1", 1, [held], status: "inProgress")], requestGeneration: params?.requestGeneration ?? 0)
        }
    }

    private var reads: [ThreadReadParams] {
        wire.calls(to: historyRead.name).compactMap { try? $0.decoded(ThreadReadParams.self) }
    }

    private func opened() async -> ThreadStoreHandle {
        let handle = stores.open(K.ref)
        await eventually { handle.store.model != nil && !handle.store.isReading }
        return handle
    }

    private func holdReads() {
        wire.respond(to: historyRead) { _ in nil }
    }

    /// The held call of the read numbered `count`, once it is out.
    private func heldRead(_ count: Int) async throws -> FakeThreadWire.Call {
        await eventually { self.reads.count == count }
        let call = try #require(wire.calls(to: historyRead.name).last)
        await wire.waitUntilHeld(call.index)
        return call
    }

    private func answer(_ call: FakeThreadWire.Call, length: Int, items: [ThreadItem] = []) throws {
        let request = try call.decoded(ThreadReadParams.self)
        var answer = K.read([], length: length, requestGeneration: request.requestGeneration)
        answer.deltaOnly = true
        answer.changes = HistoryChanges(items: items)
        try wire.resolve(call.index, with: answer)
    }

    private func items(_ store: ThreadStore) -> [ItemModel] {
        store.model?.history?.turns.flatMap(\.items) ?? []
    }

    @Test func leavingBeforeTheAnswerStillFetchesTheGapOnReturn() async throws {
        let first = await opened()
        holdReads()
        stores.receive(.notification(K.resync()))
        _ = try await heldRead(2)
        stores.receive(.notification(K.updated([noticedRow], length: 600)))
        #expect(items(first.store).map(\.id) == [K.itemKey("t1", 0), noticedRow.id])

        let disk = try JSONEncoder().encode(#require(first.store.conversationCheckpoint))
        first.release()
        let saved = try JSONDecoder().decode(ConversationCheckpoint.self, from: disk)
        let second = stores.open(K.ref, checkpoint: Task { saved })
        defer { second.release() }
        let reopening = try await heldRead(3)
        #expect(reads.last?.heldSnapshot == SnapshotIdentity(incarnation: "inc_a", length: 100))
        try answer(reopening, length: 600, items: [changedRow, missedRow, noticedRow])
        await eventually { !second.store.isReading }
        #expect(items(second.store).map(\.id) == [changedRow.id, missedRow.id, noticedRow.id])
        #expect(items(second.store).first?.status == "completed")
    }

    @Test func anAnswerCutBeforeTheNoticeFillsTheGapInPlace() async throws {
        let handle = await opened()
        defer { handle.release() }
        holdReads()
        stores.receive(.notification(K.resync()))
        let read = try await heldRead(2)
        stores.receive(.notification(K.updated([noticedRow], length: 600)))
        try answer(read, length: 300, items: [changedRow, missedRow])
        await eventually { !handle.store.isReading }
        #expect(items(handle.store).map(\.id) == [changedRow.id, missedRow.id, noticedRow.id])
        #expect(items(handle.store).first?.status == "completed")

        // The answer proves the history up to its own cut, not the notice's.
        handle.store.requestRead()
        let next = try await heldRead(3)
        #expect(reads.last?.heldSnapshot?.length == 300)
        try answer(next, length: 600)
        await eventually { !handle.store.isReading }
        handle.store.requestRead()
        _ = try await heldRead(4)
        #expect(reads.last?.heldSnapshot?.length == 600)
    }

    @Test func aNoticeThatFollowsWhatIsHeldMovesTheLength() async throws {
        let handle = await opened()
        defer { handle.release() }
        holdReads()
        stores.receive(.notification(K.updated([missedRow], length: 200)))
        handle.store.requestRead()
        _ = try await heldRead(2)
        #expect(reads.last?.heldSnapshot?.length == 200)
    }

    @Test func noticesMoveTheLengthAgainOnceTheResyncIsAnswered() async throws {
        let handle = await opened()
        defer { handle.release() }
        holdReads()
        stores.receive(.notification(K.resync()))
        let read = try await heldRead(2)
        #expect(reads.last?.heldSnapshot?.length == 100)
        try answer(read, length: 300, items: [changedRow, missedRow])
        await eventually { !handle.store.isReading }
        stores.receive(.notification(K.updated([noticedRow], length: 600)))
        handle.store.requestRead()
        _ = try await heldRead(3)
        #expect(reads.last?.heldSnapshot?.length == 600)
    }

    @Test func aReadIssuedBeforeTheResyncDoesNotAnswerIt() async throws {
        let handle = await opened()
        defer { handle.release() }
        holdReads()
        handle.store.requestRead()
        let early = try await heldRead(2)
        stores.receive(.notification(K.resync()))
        try answer(early, length: 150)
        // The read the resync asked for has not gone out when the notice lands.
        stores.receive(.notification(K.updated([noticedRow], length: 600)))
        _ = try await heldRead(3)
        // Nothing the early answer lacks may be skipped; asking from further back is safe.
        #expect(try #require(reads.last?.heldSnapshot?.length) <= 150)
    }

    @Test func aReconnectBeforeTheAnswerNamesTheLengthBeforeTheGap() async throws {
        let handle = await opened()
        defer { handle.release() }
        holdReads()
        stores.receive(.notification(K.resync()))
        let dropped = try await heldRead(2)
        stores.receive(.notification(K.updated([noticedRow], length: 600)))
        stores.receive(.connected(generation: 2))
        try wire.reject(dropped.index, with: FakeWireError.scripted)
        _ = try await heldRead(3)
        #expect(reads.last?.heldSnapshot?.length == 100)
    }

    @Test func aSavedFallbackDoesNotAnswerTheResync() {
        let (reading, generation) = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])]).applying(K.resync()).issued()
        var fallback = K.read([], length: 150, requestGeneration: generation)
        fallback.servedFrom = ThreadWireValues.ServedFrom.savedIndex
        fallback.fallbackReason = "daemon-unreachable"
        #expect(fallback.isHistoryFallback)
        let next = reading.reading(fallback).applying(K.updated([noticedRow], length: 600))
        #expect(next.model.history?.length == 100)
        #expect(next.model.history?.turns.flatMap(\.items).map(\.id).contains(noticedRow.id) == true)
    }

    @Test func aFlushRowAtTheNoticedLengthStaysOnScreen() {
        let flush = K.item("t1", 6) { $0.ephemeralFlush = true }
        let next = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
            .applying(K.resync())
            .applying(K.updated([noticedRow], length: 600))
            .applying(K.updated([flush], length: 600))
        #expect(next.model.history?.turns.flatMap(\.items).map(\.id).contains(flush.id) == true)
    }
}
