import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The thread store and its registry: the first-window read, shared stores
/// and subscriptions, and every reason a store rereads on its own.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ThreadStoreTests {
    typealias K = Kit
    let historyRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    let turnsList = WireMethod<ThreadTurnsListParams, ThreadHistoryTurnsListResponse>.evenerThreadHistoryTurnsList
    let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe

    let wire = FakeThreadWire()
    let clock = ManualClock()
    let stores: ThreadStores
    let diagnostics = DiagnosticLog()

    @MainActor
    final class DiagnosticLog {
        var entries: [ThreadSyncDiagnostic] = []
    }

    init() {
        let diagnostics = diagnostics
        stores = ThreadStores(wire: wire, clock: clock, diagnose: { diagnostics.entries.append($0) })
        stores.receive(.connected(generation: 1))
        wire.respond(to: unsubscribe) { _ in EmptyResponse() }
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
    }

    /// Answers every history read with `turns`, echoing the request
    /// generation as the hub does.
    private func serve(
        _ turns: [Turn],
        bootGeneration: String = "1",
        incarnation: String = "inc_a",
        olderCursor: String = "",
        activeTurnId: String? = nil
    ) {
        wire.respond(to: historyRead) { call in
            let params = try? call.decoded(ThreadReadParams.self)
            return K.read(
                turns, bootGeneration: bootGeneration, incarnation: incarnation,
                requestGeneration: params?.requestGeneration ?? 0, olderCursor: olderCursor,
                activeTurnId: activeTurnId)
        }
    }

    private var reads: [ThreadReadParams] {
        wire.calls(to: historyRead.name).compactMap { try? $0.decoded(ThreadReadParams.self) }
    }

    private func opened(_ ref: String = Kit.ref) async -> ThreadStoreHandle {
        let handle = stores.open(ref)
        await eventually { handle.store.model != nil && !handle.store.isReading }
        return handle
    }

    private func settled(_ store: ThreadStore, reads count: Int) async {
        await eventually { self.reads.count == count && !store.isReading }
    }

    // MARK: Opening

    @Test func unchangedReopenSubscribesWithTheSavedCutAndReceivesNoTranscriptBodies() async throws {
        let first = await opened()
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            #expect(request.itemsView == "outline")
            #expect(request.heldSnapshot == saved.snapshot)
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.snapshot = saved.snapshot
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            return answer
        }
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        await eventually { reopened.store.model != nil && !reopened.store.isReading }
        #expect(reopened.store.model?.history?.turns == saved.turns)
        #expect(reads.count == 2)
        reopened.release()
    }

    @Test func changedReopenFetchesOnlyMissingBodiesAndOrdersLaterStreamingFramesAfterTheRead() async throws {
        serve([K.turn("t1", 1, [K.item("t1", 0)])], olderCursor: "earlier")
        let first = await opened()
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        let newItem = K.item("t1", 1) { $0.text = String(repeating: "long reply ", count: 500) }
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in nil }
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], length: 101, requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            var outline = newItem
            outline.bodyOmitted = true
            outline.text = ""
            let alreadyHere = K.item("t1", 0) { $0.bodyOmitted = true; $0.text = "" }
            answer.changes = HistoryChanges(items: [alreadyHere, outline])
            return answer
        }
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        await eventually { self.wire.calls(to: fetch.name).count == 1 }
        let request = try #require(wire.calls(to: fetch.name).first).decoded(ThreadHistoryItemsFetchParams.self)
        #expect(request.positions == [try #require(newItem.position)])
        stores.receive(.notification(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "new title"))))
        let held = try #require(wire.calls.firstIndex(where: { $0.method == fetch.name }))
        try wire.resolve(held, with: ThreadHistoryItemsFetchResponse(
            items: [newItem], snapshot: SnapshotIdentity(incarnation: "inc_a", length: 101), bootGeneration: "1"))
        await eventually { !reopened.store.isReading }
        #expect(reopened.store.model?.turns.first?.items.map(\.text) == [K.item("t1", 0).text, newItem.text])
        #expect(reopened.store.model?.olderCursor == "earlier")
        #expect(reopened.store.model?.name == "new title")
        #expect(reads.count == 2)
        reopened.release()
    }

    @Test func deltaForAnotherHistoryStartsAFreshWindowWithoutMixingTheTwoHistories() async throws {
        let first = await opened()
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read(
                request.heldSnapshot == nil ? [K.turn("replacement", 1, [K.item("replacement", 0)])] : [],
                incarnation: "different", requestGeneration: request.requestGeneration)
            answer.deltaOnly = request.heldSnapshot != nil
            answer.changes = answer.deltaOnly ? HistoryChanges() : nil
            return answer
        }
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        await eventually { reopened.store.model != nil && !reopened.store.isReading }
        #expect(reads.map(\.itemsView) == ["full", "outline", "full"])
        #expect(reopened.store.model?.turns.map(\.id) == ["replacement"])
        reopened.release()
    }

    @Test func bodyChangingDuringHydrationRereadsAndKeepsAnInterveningWarning() async throws {
        let first = await opened()
        let saved = try #require(first.store.conversationCheckpoint)
        first.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        var body = K.item("t1", 1)
        body.version += 1
        let changed = body
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            if request.heldSnapshot == nil {
                return K.read([K.turn("t1", 2, [changed])], length: 102, requestGeneration: request.requestGeneration)
            }
            var answer = K.read([], length: 101, requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            answer.changes = HistoryChanges(items: [K.item("t1", 1) { $0.bodyOmitted = true }])
            return answer
        }
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in nil }
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        await eventually { self.wire.calls(to: fetch.name).count == 1 }
        stores.receive(.notification(.warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "diagnostic"))))
        let call = try #require(wire.calls(to: fetch.name).first)
        try wire.resolve(call.index, with: ThreadHistoryItemsFetchResponse(
            items: [changed], snapshot: SnapshotIdentity(incarnation: "inc_a", length: 102), bootGeneration: "1"))
        await eventually { !reopened.store.isReading }
        #expect(reopened.store.model?.history?.turns.first?.items.first?.version == changed.version)
        #expect(reopened.store.unplacedWarnings.count == 1)
        #expect(reads.map(\.itemsView) == ["full", "outline", "full"])
        reopened.release()
    }

    @Test func leavingDuringABodyTransferDoesNotFetchItsRemainingPages() async throws {
        let first = K.item("t1", 0)
        let second = K.item("t1", 1)
        let pending = try #require(second.position)
        var current = true
        let snapshot = SnapshotIdentity(incarnation: "inc_a", length: 2)
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in
            current = false
            return ThreadHistoryItemsFetchResponse(
                items: [first], remainingPositions: [pending], snapshot: snapshot, bootGeneration: "1")
        }
        let outlines = [first, second].map { item in
            var outline = item
            outline.bodyOmitted = true
            return outline
        }
        let result = try await ThreadHistoryWire(wire: wire).hydratedItems(
            outlines, ref: K.ref, snapshot: snapshot, bootGeneration: "1", epoch: 0, whileCurrent: { current })
        #expect(result == nil)
        #expect(wire.calls(to: fetch.name).count == 1)
    }

    @Test func openingReadsTheFirstWindowWithFullBodiesAndSubscribes() async throws {
        let handle = await opened()
        let first = try #require(reads.first)
        #expect(first.ref == K.ref)
        #expect(first.includeTurns)
        #expect(first.itemsView == TurnItemsView.full.rawValue)
        #expect(first.itemLimit == 40)
        #expect(first.subscribe)
        #expect(!first.replaceSubscription)
        #expect(first.requestGeneration == 1)
        #expect(first.heldSnapshot == nil)
        #expect(handle.store.model?.turns.map(\.id) == ["t1"])
        #expect(handle.store.model?.history?.appliedGeneration == 1)
        handle.release()
    }

    @Test func openingASessionTwiceSharesOneStoreAndOneSubscription() async throws {
        let conversation = await opened()
        let card = stores.open(K.ref)
        #expect(card.store === conversation.store)
        #expect(reads.count == 1)
        conversation.release()
        #expect(wire.calls(to: unsubscribe.name).isEmpty)
        #expect(stores.store(for: K.ref) === card.store)
        card.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        #expect(stores.store(for: K.ref) == nil)
        // A released handle releasing again changes nothing.
        card.release()
        #expect(wire.calls(to: unsubscribe.name).count == 1)
    }

    @Test func aStoreOpenedAgainAfterItsLastReleaseReadsAndSubscribesAgain() async throws {
        let first = await opened()
        first.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }
        let second = await opened()
        #expect(second.store !== first.store)
        #expect(reads.count == 2)
        #expect(reads[1].subscribe)
        second.release()
    }

    @Test func notificationsReachOnlyTheStoreTheyName() async throws {
        let mine = await opened()
        let other = await opened("ref_other")
        stores.receive(.notification(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "mine"))))
        #expect(mine.store.model?.name == "mine")
        #expect(other.store.model?.name != "mine")
        mine.release()
        other.release()
    }

    @Test func framesBeforeTheFirstReadLandsAreNotFolded() async throws {
        wire.respond(to: historyRead) { _ in nil }
        let handle = stores.open(K.ref)
        await wire.waitUntilHeld(0)
        stores.receive(.notification(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "x"))))
        #expect(handle.store.model == nil)
        try wire.resolve(0, with: K.read([], requestGeneration: 1))
        await eventually { handle.store.model != nil }
        handle.release()
    }

    @Test func aHandleDroppedWithoutReleaseGivesUpItsShare() async throws {
        var conversation: ThreadStoreHandle? = await opened()
        let card = stores.open(K.ref)
        #expect(conversation?.store === card.store)
        conversation = nil
        // The other holder keeps the store and its subscription.
        #expect(stores.store(for: K.ref) === card.store)
        #expect(wire.calls(to: unsubscribe.name).isEmpty)
        card.release()
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 1 }

        var only: ThreadStoreHandle? = await opened()
        #expect(only?.store.model != nil)
        only = nil
        await eventually { self.wire.calls(to: self.unsubscribe.name).count == 2 }
        #expect(stores.store(for: K.ref) == nil)
    }

    // MARK: The hub's order

    @Test func aReadIsFoldedBeforeTheFrameThatFollowsItsAnswer() async throws {
        let handle = await opened()
        wire.respond(to: historyRead) { _ in nil }
        stores.receive(.notification(K.resync()))
        await wire.waitUntilHeld(1)
        var read = K.read([K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: 2)
        read.thread.name = "from the read"
        read.thread.evener.pendingEscalations = [
            SandboxEscalationRequested(threadId: K.threadId, ref: K.ref, escalationId: "esc_1", tool: "read_file")
        ]
        // The hub answers, then resolves the approval its answer still lists
        // and renames the session.
        try wire.resolve(1, with: read)
        stores.receive(
            .notification(
                .escalationResolved(SandboxEscalationResolved(threadId: K.threadId, ref: K.ref, escalationId: "esc_1"))))
        stores.receive(.notification(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "renamed"))))
        #expect(handle.store.model?.history?.appliedGeneration == 2)
        #expect(handle.store.model?.pendingEscalations.isEmpty == true)
        #expect(handle.store.model?.name == "renamed")
        handle.release()
    }

    /// Without outlines a reread brings the latest window alone, which cannot
    /// say what the missed frames changed on the older pages.
    @Test func aResyncWithoutOutlinesReadsHeldOlderPagesAgainInPlace() async throws {
        let window = K.turn("t1", 1, [K.item("t1", 9)], status: "inProgress")
        var middle = K.item("t1", 5) { $0.status = "inProgress" }
        var oldest = K.item("t1", 2) { $0.status = "inProgress" }
        let held = [middle, oldest].map(\.transcriptKey)
        func page(_ call: FakeThreadWire.Call) -> ThreadHistoryTurnsListResponse {
            let first = (try? call.decoded(ThreadTurnsListParams.self))?.cursor == "earlier"
            return K.page([K.turn("t1", 1, [first ? middle : oldest], status: "inProgress")],
                          nextCursor: first ? "earliest" : "beyond")
        }
        wire.respond(to: turnsList) { page($0) }
        wire.responders[historyRead.name] = { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return .hold }
            if request.itemsView == "outline" { return .failure(wireError(.outlineUnsupported)) }
            let answer = K.read([window], requestGeneration: request.requestGeneration, olderCursor: "earlier")
            return (try? JSONValue(encoding: answer)).map(FakeThreadWire.Answer.value) ?? .hold
        }
        let handle = await opened()
        defer { handle.release() }
        let leave = handle.store.olderPages.activate("reader")
        defer { leave() }
        func shown() -> [String?] {
            let items = handle.store.model?.history?.turns.flatMap(\.items) ?? []
            return held.map { key in items.first { $0.transcriptKey == key }?.status }
        }
        try await handle.store.olderPages.request().value
        try await handle.store.olderPages.request().value
        try #require(shown() == ["inProgress", "inProgress"])

        middle.status = "completed"
        middle.version = 90
        oldest.status = "completed"
        oldest.version = 91
        // The first page is read again; the second fails once.
        let pages = wire.calls(to: turnsList.name).count
        wire.responders[turnsList.name] = { call in
            if self.wire.calls(to: self.turnsList.name).count == pages + 2 { return .failure(FakeWireError.scripted) }
            return (try? JSONValue(encoding: page(call))).map(FakeThreadWire.Answer.value) ?? .hold
        }
        stores.receive(.notification(K.resync()))
        await clock.waitForSleeper()
        #expect(shown() == ["completed", "inProgress"])
        #expect(handle.store.model?.olderCursor == "beyond")

        clock.advance(by: .seconds(60))
        await eventually { shown() == ["completed", "completed"] }
        #expect(shown() == ["completed", "completed"])
        #expect(handle.store.model?.olderCursor == "beyond")
        #expect(wire.calls(to: turnsList.name).count == pages + 3)
    }

    /// A full read for reconciliation moves the held cut past the missed
    /// frames without naming what they changed on the older pages.
    @Test func aReconcilingReadAfterAResyncLeavesOlderPagesToTheOutlineRead() async throws {
        wire.offersHistoryOutlines = true
        let window = K.turn("t1", 1, [K.item("t1", 9)], status: "inProgress")
        var older = K.item("t1", 2) { $0.status = "inProgress" }
        let key = older.transcriptKey
        wire.respond(to: turnsList) { _ in K.page([K.turn("t1", 1, [older], status: "inProgress")], nextCursor: "beyond") }
        serve([window], olderCursor: "earlier")
        let handle = await opened()
        defer { handle.release() }
        let leave = handle.store.olderPages.activate("reader")
        defer { leave() }
        func shown() -> String? {
            handle.store.model?.history?.turns.flatMap(\.items).first { $0.transcriptKey == key }?.status
        }
        try await handle.store.olderPages.request().value
        try #require(shown() == "inProgress")

        // The resync and the reconciliation share the read after this one.
        wire.respond(to: historyRead) { _ in nil }
        handle.store.requestRead()
        await eventually { self.wire.heldCalls.count == 1 }
        stores.receive(.notification(K.resync()))
        let asked = Task { try await handle.store.readLatestWindow() }
        await Task.yield()
        for (index, view) in [(1, "outline"), (2, "full")] {
            let request = try #require(reads.last)
            #expect(reads.count == index + 1)
            #expect(request.itemsView == view)
            var answer = K.read(index == 1 ? [] : [window], length: index == 1 ? 100 : 120,
                                requestGeneration: request.requestGeneration, olderCursor: index == 1 ? "" : "earlier")
            answer.deltaOnly = index == 1
            answer.changes = index == 1 ? HistoryChanges() : nil
            try wire.resolve(try #require(wire.heldCalls.first), with: answer)
            if index == 1 { await eventually { self.reads.count == 3 } }
        }
        _ = try await asked.value
        #expect(shown() == "inProgress")

        await eventually { self.reads.count == 4 }
        let owed = try #require(reads.last)
        #expect(owed.itemsView == "outline")
        #expect(owed.heldSnapshot == SnapshotIdentity(incarnation: "inc_a", length: 100))
        older.status = "completed"
        older.version = 110
        var answer = K.read([], length: 120, requestGeneration: owed.requestGeneration)
        answer.deltaOnly = true
        answer.changes = HistoryChanges(items: [older])
        try wire.resolve(try #require(wire.heldCalls.first), with: answer)
        await eventually { !handle.store.isReading }
        #expect(shown() == "completed")
        #expect(reads.count == 4)
    }

    @Test func anOlderPageIsMergedBeforeTheFrameThatFollowsIt() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        wire.respond(to: turnsList) { _ in nil }
        let leave = handle.store.olderPages.activate("reader")
        let request = handle.store.olderPages.request()
        await wire.waitUntilHeld(1)
        // The page holds entry 1 at version 2; the update that follows it
        // carries the same item at a higher version.
        try wire.resolve(1, with: K.page([K.turn("t1", 2, [K.item("t1", 1)])], nextCursor: "c0"))
        #expect(handle.store.model?.turns.map(\.id) == ["t1", "t5"])
        stores.receive(
            .notification(K.updated([K.item("t1", 1) { $0.version = 9; $0.text = "newer" }], [K.turn("t1", 3, status: "inProgress")])))
        #expect(handle.store.model?.turns.first?.items.map(\.text) == ["newer"])
        try await request.value
        #expect(handle.store.model?.turns.first?.items.map(\.text) == ["newer"])
        leave()
        handle.release()
    }

    // MARK: The cost of a streamed token

    /// Where the store's display turns are stored now. Reading it holds the
    /// model only for the length of the call.
    private func turnsStorage(of store: ThreadStore) -> UnsafeRawPointer? {
        store.model?.turns.withUnsafeBufferPointer { UnsafeRawPointer($0.baseAddress) }
    }

    @Test func aStreamedDeltaChangesTheTurnsInPlaceHoweverManyThereAre() async throws {
        let turns = (0..<50).map { K.turn("t\($0)", UInt($0) + 1, [K.item("t\($0)", UInt($0))]) }
        let stream = K.streamOverlay("t49", "r1", 0, "")
        wire.respond(to: historyRead) { call in
            K.read(
                turns, requestGeneration: (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0,
                overlay: [stream], activeTurnId: "t49")
        }
        let handle = await opened()
        let store = handle.store
        let storage = try #require(turnsStorage(of: store))
        for _ in 0..<3 {
            stores.receive(.notification(K.delta(stream.key, "token ")))
            // The same storage: the delta did not copy fifty turns to change
            // one item.
            #expect(turnsStorage(of: store) == storage)
        }
        #expect(store.model?.turns.last?.items.last?.text == "token token token ")
        #expect(!store.isReading)
        handle.release()
    }

    @Test func aRunningToolsOutputDeltaChangesTheTurnsInPlace() async throws {
        let key = K.itemKey("t1", 1)
        let turns = [
            K.turn("t0", 1, [K.item("t0", 0)]),
            K.turn("t1", 2, [K.item("t1", 1) { $0.type = "commandExecution"; $0.status = "inProgress" }], status: "inProgress"),
        ]
        let tool = K.toolOverlay("t1", "r1", historyKey: key, output: "")
        wire.respond(to: historyRead) { call in
            K.read(
                turns, requestGeneration: (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0,
                overlay: [tool], activeTurnId: "t1")
        }
        let handle = await opened()
        let store = handle.store
        let storage = try #require(turnsStorage(of: store))
        stores.receive(.notification(K.delta(tool.key, "line 1\n", field: .output)))
        #expect(turnsStorage(of: store) == storage)
        stores.receive(.notification(K.delta(tool.key, "line 2\n", field: .output)))
        #expect(turnsStorage(of: store) == storage)
        #expect(store.model?.turns.last?.items.last?.output == "line 1\nline 2\n")
        #expect(!store.isReading)
        handle.release()
    }

    @Test func aFrameThatLeavesTheTurnsAsTheyWereIsStillAGapAfterFramesThatChangedThem() async throws {
        let stream = K.streamOverlay("t1", "r1", 0, "")
        wire.respond(to: historyRead) { call in
            K.read(
                [K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")],
                requestGeneration: (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0,
                overlay: [stream], activeTurnId: "t1")
        }
        let handle = await opened()
        stores.receive(.notification(K.delta(stream.key, "x")))
        #expect(!handle.store.isReading)
        // An empty delta appends nothing: the frame was about something the
        // held view does not show.
        stores.receive(.notification(K.delta(stream.key, "")))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        handle.release()
    }

    // MARK: Reading on demand

    @Test func readingTheLatestWindowReturnsTheAnswerAlreadyFolded() async throws {
        let handle = await opened()
        serve([K.turn("t9", 3, [K.item("t9", 2)])], incarnation: "inc_b")
        let response = try await handle.store.readLatestWindow()
        #expect(response.requestGeneration == 2)
        #expect(response.thread.turns.map(\.id) == ["t9"])
        #expect(handle.store.model?.turns.map(\.id) == ["t9"])
        handle.release()
    }

    @Test func readingTheLatestWindowWaitsForAReadStartedAfterTheCall() async throws {
        let handle = await opened()
        let store = handle.store
        wire.respond(to: historyRead) { _ in nil }
        stores.receive(.notification(K.resync()))
        await wire.waitUntilHeld(1)
        // Read 2 is out: its answer may have been cut before this call.
        let asked = Task { try await store.readLatestWindow() }
        for _ in 0..<20 { await Task.yield() }
        try wire.resolve(1, with: K.read([K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: 2))
        await wire.waitUntilHeld(2)
        try wire.resolve(2, with: K.read([K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: 3))
        #expect(try await asked.value.requestGeneration == 3)
        #expect(reads.count == 3)
        handle.release()
    }

    @Test func readingTheLatestWindowThrowsWhatTheReadThrew() async throws {
        let handle = await opened()
        wire.fail(historyRead, with: HubConnectionError.timedOut)
        await #expect(throws: HubConnectionError.timedOut) { try await handle.store.readLatestWindow() }
        handle.release()
    }

    @Test func aClosedStoreEndsAndRefusesReadsOfTheLatestWindow() async throws {
        let handle = await opened()
        let store = handle.store
        wire.respond(to: historyRead) { _ in nil }
        let asked = Task { try await store.readLatestWindow() }
        await wire.waitUntilHeld(1)
        handle.release()
        await #expect(throws: ThreadSubscriptionError.released) { try await asked.value }
        await #expect(throws: ThreadSubscriptionError.released) { try await store.readLatestWindow() }
    }

    // MARK: A hub at the protocol floor

    private var plainRead: WireMethod<ThreadReadParams, ThreadReadResponse> { .threadRead }
    private var plainTurnsList: WireMethod<ThreadTurnsListParams, ThreadTurnsListResponse> { .threadTurnsList }

    /// `response` as a hub without the history methods answers: the same
    /// members, minus the serving facts only the history methods carry.
    private func plain<Plain: Decodable>(_ response: some Encodable, as type: Plain.Type = Plain.self) -> Plain? {
        try? JSONValue(encoding: response).decode(Plain.self)
    }

    /// A hub that has only the plain read and page methods.
    private func serveOnlyPlainMethods(_ turns: [Turn], olderCursor: String = "") throws {
        wire.fail(historyRead, with: try hubError(.methodNotFound))
        wire.fail(turnsList, with: try hubError(.methodNotFound))
        wire.respond(to: plainRead) { call in
            let params = try? call.decoded(ThreadReadParams.self)
            return self.plain(
                K.read(turns, requestGeneration: params?.requestGeneration ?? 0, olderCursor: olderCursor))
        }
    }

    @Test func aHubWithoutTheHistoryReadIsReadWithThePlainOne() async throws {
        try serveOnlyPlainMethods([K.turn("t1", 1, [K.item("t1", 0)])])
        let handle = await opened()
        #expect(handle.store.model?.turns.map(\.id) == ["t1"])
        #expect(handle.store.model?.history?.appliedGeneration == 1)
        #expect(handle.store.readFailure == nil)
        // The plain read carries exactly what the history read asked.
        let asked = try #require(reads.first)
        let fallback = try #require(wire.calls(to: plainRead.name).first).decoded(ThreadReadParams.self)
        #expect(fallback == asked)
        #expect(fallback.subscribe)
        // A plain answer names no serving source.
        #expect(handle.store.model?.servingFacts == nil)
        handle.release()
    }

    @Test func onceAHubLacksTheHistoryMethodsTheyAreNotTriedAgain() async throws {
        try serveOnlyPlainMethods([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        stores.receive(.notification(K.resync()))
        await eventually { self.wire.calls(to: self.plainRead.name).count == 2 && !handle.store.isReading }
        #expect(reads.count == 1)
        #expect(try wire.calls(to: plainRead.name)[1].decoded(ThreadReadParams.self).requestGeneration == 2)

        wire.respond(to: plainTurnsList) { _ in
            self.plain(K.page([K.turn("t1", 2, [K.item("t1", 1)])], nextCursor: "c0"))
        }
        let leave = handle.store.olderPages.activate("reader")
        try await handle.store.olderPages.request().value
        #expect(wire.calls(to: turnsList.name).isEmpty)
        let page = try #require(wire.calls(to: plainTurnsList.name).first).decoded(ThreadTurnsListParams.self)
        #expect(page.cursor == "c1")
        #expect(handle.store.model?.turns.map(\.id) == ["t1", "t5"])
        #expect(handle.store.model?.olderCursor == "c0")
        leave()
        handle.release()
    }

    @Test func anyOtherRefusalOfTheHistoryReadIsNotAFallback() async throws {
        wire.fail(historyRead, with: try hubError(.invalidParams))
        wire.respond(to: plainRead) { _ in self.plain(K.read([])) }
        let handle = stores.open(K.ref)
        await eventually { handle.store.readFailure != nil && !handle.store.isReading }
        #expect(wire.calls(to: plainRead.name).isEmpty)
        #expect(handle.store.model == nil)
        handle.release()
    }

    // MARK: Rereads

    @Test func aResyncRereadsTheLatestWindowWithoutResubscribing() async throws {
        let handle = await opened()
        stores.receive(.notification(K.resync()))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        #expect(reads[1].requestGeneration == 2)
        #expect(!reads[1].subscribe)
        handle.release()
    }

    @Test func aNewConnectionInvalidatesResubscribesAndReplacesHistory() async throws {
        let handle = await opened()
        serve([K.turn("t9", 3, [K.item("t9", 2)])])
        stores.receive(.connected(generation: 2))
        #expect(handle.store.model?.history?.invalidatedAtGeneration == 1)
        await settled(handle.store, reads: 2)
        #expect(reads[1].subscribe)
        #expect(reads[1].requestGeneration == 2)
        #expect(handle.store.model?.turns.map(\.id) == ["t9"])
        #expect(handle.store.model?.history?.invalidatedAtGeneration == nil)
        handle.release()
    }

    @Test func theSameConnectionAnnouncedAgainChangesNothing() async throws {
        let handle = await opened()
        stores.receive(.connected(generation: 1))
        #expect(!handle.store.isReading)
        handle.release()
    }

    @Test func missedNotificationsInvalidateAndReread() async throws {
        let handle = await opened()
        serve([K.turn("t9", 3, [K.item("t9", 2)])])
        stores.receive(.missed)
        await settled(handle.store, reads: 2)
        #expect(handle.store.model?.turns.map(\.id) == ["t9"])
        handle.release()
    }

    @Test func anInvalidatingUpdateIssuesTheReadThatReplacesHistory() async throws {
        let handle = await opened()
        serve([K.turn("t9", 3, [K.item("t9", 2)])], bootGeneration: "2")
        stores.receive(.notification(K.updated([K.item("t1", 4)], bootGeneration: "2")))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        #expect(handle.store.model?.history?.bootGeneration == "2")
        #expect(handle.store.model?.turns.map(\.id) == ["t9"])
        handle.release()
    }

    @Test func aTranscriptFrameThatChangesNothingShownIsAGap() async throws {
        let handle = await opened()
        stores.receive(.notification(K.delta("stream:unknown", "x")))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        stores.receive(.notification(.other(method: "evener/thread/futureFrame", routing: ThreadUnsubscribeParams(ref: K.ref))))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 3)
        handle.release()
    }

    @Test func aTranscriptFrameThatChangedTheTurnsIsNoGap() async throws {
        let handle = await opened()
        stores.receive(.notification(K.upserted(K.streamOverlay("t1", "r1", 0, "hi"))))
        #expect(handle.store.model?.turns.last?.items.last?.overlayKey == "stream:r1/0:agentMessage")
        #expect(!handle.store.isReading)
        stores.receive(.notification(K.updated([K.item("t1", 1)], [K.turn("t1", 2, status: "inProgress")])))
        #expect(!handle.store.isReading)
        handle.release()
    }

    @Test func scalarFramesNeverReread() async throws {
        let handle = await opened()
        stores.receive(.notification(K.status("active", activeTurnId: "t1")))
        stores.receive(.notification(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "n"))))
        stores.receive(
            .notification(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: QueueState(depth: 1)))))
        #expect(!handle.store.isReading)
        #expect(reads.count == 1)
        handle.release()
    }

    @Test func aFrameThatSettlesATurnRereads() async throws {
        let handle = await opened()
        stores.receive(.notification(K.updated([K.item("t1", 1)], [K.turn("t1", 2, status: "completed")])))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        handle.release()
    }

    @Test func aJobsTreeUpdateRereads() async throws {
        let handle = await opened()
        stores.receive(.notification(.jobsTreeUpdated(JobsTreeUpdatedParams(threadId: K.threadId, ref: K.ref, revision: 1))))
        #expect(handle.store.isReading)
        await settled(handle.store, reads: 2)
        handle.release()
    }

    @Test func aWarningNoTurnCanHoldIsKeptApartAndOwesNoRead() async throws {
        let handle = await opened()
        stores.receive(.notification(.warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "careful", title: "T"))))
        #expect(!handle.store.isReading)
        let warning = try #require(handle.store.unplacedWarnings.first)
        #expect(warning.text == "careful")
        #expect(warning.warning.title == "T")
        #expect(warning.afterItem == K.itemKey("t1", 0))
        handle.release()
    }

    @Test func unplacedWarningsLastUntilAReadComesFromAnotherDaemonInstance() async throws {
        func serve(instance: String) {
            wire.respond(to: historyRead) { call in
                var response = K.read(
                    [K.turn("t1", 1, [K.item("t1", 0)])],
                    requestGeneration: (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0)
                response.thread.evener.instanceId = instance
                return response
            }
        }
        serve(instance: "inst_a")
        let handle = await opened()
        stores.receive(.notification(.warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "careful"))))
        #expect(handle.store.unplacedWarnings.count == 1)
        // A reread of the same instance keeps what it raised.
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        #expect(handle.store.unplacedWarnings.count == 1)
        // A new instance behind the ref did not raise them.
        serve(instance: "inst_b")
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 3)
        #expect(handle.store.model?.instanceId == "inst_b")
        #expect(handle.store.unplacedWarnings.isEmpty)
        handle.release()
    }

    @Test func aReadThatSucceedsCancelsTheRetryAFailedOneScheduled() async throws {
        let handle = await opened()
        wire.fail(historyRead, with: HubConnectionError.timedOut)
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        await clock.waitForSleeper()
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 3)
        #expect(handle.store.readFailure == nil)
        clock.advance(by: .seconds(60))
        for _ in 0..<20 { await Task.yield() }
        #expect(!handle.store.isReading)
        #expect(reads.count == 3)
        handle.release()
    }

    @Test func triggersWhileAReadIsInFlightCoalesceIntoOneMoreRead() async throws {
        let handle = await opened()
        wire.respond(to: historyRead) { _ in nil }
        stores.receive(.notification(K.resync()))
        await wire.waitUntilHeld(1)
        stores.receive(.notification(K.resync()))
        stores.receive(.notification(K.resync()))
        #expect(reads.count == 2)
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        try wire.resolve(1, with: K.read([K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: 2))
        await settled(handle.store, reads: 3)
        #expect(reads.map(\.requestGeneration) == [1, 2, 3])
        handle.release()
    }

    // MARK: Failures

    /// Opens a conversation, then has the hub refuse its history on the next
    /// read. Returns once the retry of that read is waiting on the clock.
    private func openedThenHistoryFailed() async throws -> ThreadStoreHandle {
        let handle = await opened()
        wire.fail(historyRead, with: try hubError(.transcriptHistoryFailed))
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        try #require(handle.store.owesRead)
        await clock.waitForSleeper()
        return handle
    }

    @Test func aHistoryFailedReadKeepsTheTranscriptAndRetriesWithBackoffUntilItReads() async throws {
        let handle = try await openedThenHistoryFailed()
        var count = 2
        for wait in [1, 2, 4, 8, 16, 30, 30, 30, 30] {
            #expect(handle.store.model?.history?.failed?.errorInfo == ErrorInfo.transcriptHistoryFailed.rawValue)
            #expect(handle.store.readFailure?.errorInfo == ErrorInfo.transcriptHistoryFailed.rawValue)
            #expect(handle.store.model?.turns.map(\.id) == ["t1"])
            // No read has said what the session can take, so no message is taken.
            #expect(handle.store.provisionalTarget == nil)
            await clock.waitForSleeper()
            clock.advance(by: .seconds(wait) - .milliseconds(1))
            #expect(reads.count == count)
            clock.advance(by: .milliseconds(1))
            count += 1
            await settled(handle.store, reads: count)
        }
        serve([K.turn("t1", 2, [K.item("t1", 0), K.item("t1", 1)])])
        await clock.waitForSleeper()
        clock.advance(by: .seconds(30))
        await settled(handle.store, reads: count + 1)
        #expect(handle.store.model?.turns.first?.items.count == 2)
        #expect(handle.store.model?.history?.failed == nil)
        #expect(handle.store.readFailure == nil)
        #expect(handle.store.provisionalTarget != nil)
        // A conversation that reads is not polled.
        #expect(clock.sleeperCount == 0)
        handle.release()
    }

    @Test func aHistoryStaysUnreadableThroughAnotherFailureUntilAReadLands() async throws {
        let handle = try await openedThenHistoryFailed()
        #expect(handle.store.historyUnreadable)
        wire.fail(historyRead, with: HubConnectionError.connectionLost)
        clock.advance(by: .seconds(1))
        await settled(handle.store, reads: 3)
        #expect(handle.store.readFailure == ThreadReadFailure(errorInfo: nil, permanent: false))
        #expect(handle.store.historyUnreadable)

        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await settled(handle.store, reads: 4)
        #expect(!handle.store.historyUnreadable)
        handle.release()
    }

    @Test func anEventThatReadsAFailedHistoryEndsItsRetry() async throws {
        let handle = try await openedThenHistoryFailed()
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 3)
        #expect(handle.store.readFailure == nil)
        #expect(clock.sleeperCount == 0)
        handle.release()
    }

    @Test func leavingAConversationEndsTheRetryOfItsFailedHistory() async throws {
        let handle = try await openedThenHistoryFailed()
        handle.release()
        #expect(clock.sleeperCount == 0)
        #expect(!handle.store.owesRead)
        #expect(reads.count == 2)
    }

    @Test func aFailedHistoryWaitsForTheConnectionWhileThereIsNone() async throws {
        let handle = try await openedThenHistoryFailed()
        wire.isConnectionReady = false
        clock.advance(by: .seconds(1))
        await eventually { !handle.store.owesRead }
        #expect(clock.sleeperCount == 0)
        #expect(reads.count == 2)
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        wire.isConnectionReady = true
        stores.receive(.connected(generation: 2))
        await settled(handle.store, reads: 3)
        #expect(handle.store.readFailure == nil)
        handle.release()
    }

    @Test func aTransportFailureWhileConnectedRetriesWithBackoff() async throws {
        let handle = await opened()
        wire.fail(historyRead, with: HubConnectionError.timedOut)
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        #expect(handle.store.readFailure == ThreadReadFailure(errorInfo: nil, permanent: false))
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(999))
        #expect(reads.count == 2)
        clock.advance(by: .milliseconds(1))
        await settled(handle.store, reads: 3)
        #expect(handle.store.readFailure == nil)
        handle.release()
    }

    @Test func aFirstReadThatFindsTheHistoryFailedTakesNoMessageAndIsRetried() async throws {
        wire.fail(historyRead, with: try hubError(.transcriptHistoryFailed))
        let handle = stores.open(K.ref)
        await eventually { handle.store.readFailure != nil && !handle.store.isReading }
        #expect(handle.store.model == nil)
        #expect(handle.store.provisionalTarget == nil)
        try #require(handle.store.owesRead)
        serve([K.turn("t1", 1, [K.item("t1", 0)])])
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await settled(handle.store, reads: 2)
        #expect(handle.store.model?.turns.map(\.id) == ["t1"])
        #expect(handle.store.readFailure == nil)
        handle.release()
    }

    @Test func aDeletedSessionStopsReading() async throws {
        let handle = await opened()
        wire.fail(historyRead, with: try hubError(outcome: .targetDeleted))
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        #expect(handle.store.readFailure?.permanent == true)
        clock.advance(by: .seconds(120))
        #expect(reads.count == 2)
        handle.release()
    }

    @Test func aStoreOpenedBeforeTheConnectionIsReadyReadsWhenItIs() async throws {
        let fresh = ThreadStores(wire: wire, clock: clock)
        wire.isConnectionReady = false
        let handle = fresh.open(K.ref)
        await eventually { !handle.store.isReading }
        #expect(reads.isEmpty)
        #expect(handle.store.model == nil)
        // Waiting for a connection is not a failed read.
        #expect(handle.store.readFailure == nil)
        wire.isConnectionReady = true
        fresh.receive(.connected(generation: 1))
        await eventually { handle.store.model != nil }
        #expect(reads.first?.subscribe == true)
        handle.release()
    }

    @Test func aStoreWhoseFirstReadWasNotRefusedReadsOnceWhenTheConnectionIsAnnounced() async throws {
        let fresh = ThreadStores(wire: wire, clock: clock)
        // Opened on a ready connection whose announcement arrives a moment
        // later, before the first read has gone out: that read is not
        // waiting for a connection, so the announcement owes no second one.
        let handle = fresh.open(K.ref)
        fresh.receive(.connected(generation: 1))
        await eventually { handle.store.model != nil && !handle.store.isReading }
        for _ in 0..<20 { await Task.yield() }
        #expect(reads.count == 1)
        #expect(!handle.store.isReading)
        handle.release()
    }

    @Test func aReadWithoutASnapshotReplacesTheThreadWholeAndIsReported() async throws {
        wire.respond(to: historyRead) { _ in
            var response = K.read([K.turn("legacy", 0, [K.item("legacy", 0)])])
            response.snapshot = nil
            return response
        }
        let handle = await opened()
        #expect(handle.store.model?.history == nil)
        #expect(handle.store.model?.turns.map(\.id) == ["legacy"])
        #expect(diagnostics.entries == [.readWithoutSnapshot(ref: K.ref)])
        handle.release()
    }

    @Test func aRecordedFilePromotionReplacesItsDaemonProjectedPendingRow() async throws {
        let file = InputItem(type: "file", name: "trace.txt", metadata: ["size": "5"])
        let promotion = PendingMutation(
            clientMutationId: "promote", method: "turn/promoteQueuedAsSteer", input: [file], queueEntryIds: ["q"])
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([], requestGeneration: request?.requestGeneration ?? 0)
            answer.thread.evener.pendingMutations = [promotion]
            return answer
        }
        let handle = await opened()
        defer { handle.release() }
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { [] }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "promotion-place")
        transcript.project()
        #expect(transcript.pending.shown.map(\.id) == ["pending:promote"])

        var recorded = K.item("t1", 0)
        recorded.clientMutationId = "promote"
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read(
                [K.turn("t1", 1, [recorded])], requestGeneration: request?.requestGeneration ?? 0)
            answer.thread.evener.pendingMutations = [promotion]
            return answer
        }
        _ = try await handle.store.reread()
        transcript.project()
        #expect(transcript.pending.shown.isEmpty)
    }

    /// The frames of a steer that takes the queue, in the order they arrive
    /// while history is behind: a waiting message is on screen after each one,
    /// as its own row, in the steer's, or as what the conversation records.
    @Test func messagesSteeredTogetherAreOnScreenAfterEveryFrame() async throws {
        func queued(_ id: String, _ entry: String) -> PendingMutation {
            PendingMutation(
                clientMutationId: id, method: "turn/queue", input: [InputItem(type: "text", text: id)],
                executionState: "accepted", queueEntryIds: [entry])
        }
        let waiting = [queued("first", "queue_1"), queued("second", "queue_2")]
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, status: "inProgress")], requestGeneration: request?.requestGeneration ?? 0, activeTurnId: "t1")
            answer.thread.evener.pendingMutations = waiting
            answer.thread.evener.queue = QueueState(
                depth: 2, ids: ["queue_1", "queue_2"], clientMutationIds: ["first", "second"], texts: ["first", "second"])
            return answer
        }
        let handle = await opened()
        defer { handle.release() }
        let steer = PendingInput(id: "third", text: "third", attachmentCount: 0, delivery: .accepted, kind: .drain)
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { [steer] }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "steered-place")
        transcript.project()
        #expect(transcript.pending.shown.map(\.text) == ["first", "second", "third"])

        stores.receive(.notification(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: QueueState(depth: 0)))))
        transcript.project()
        #expect(transcript.pending.shown.map(\.text) == ["first", "second", "third"])

        let whole = PendingMutation(
            clientMutationId: "third", method: "turn/drainAsSteer", input: [InputItem(type: "text", text: "first\n\nsecond\n\nthird")],
            executionState: "accepted", queueEntryIds: ["queue_1", "queue_2"])
        stores.receive(
            .notification(.pendingMutationsChanged(PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref, pendingMutations: [whole]))))
        transcript.project()
        #expect(transcript.pending.shown.map(\.text) == ["first\n\nsecond\n\nthird"])
    }

    /// A recorded message speaks for every input it brought, and an input the
    /// session retired reaches no turn: neither waits any more, even while
    /// the set of waiting inputs is still the one from before.
    @Test func aRecordedOrRetiredMessageThatLeftTheQueueIsNotShownAsWaiting() async throws {
        let waiting = ["steered", "removed", "taken"].enumerated().map { index, id in
            PendingMutation(
                clientMutationId: id, method: "turn/queue", input: [InputItem(type: "text", text: id)],
                executionState: "accepted", queueEntryIds: ["queue_\(index)"])
        }
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, status: "inProgress")], requestGeneration: request?.requestGeneration ?? 0, activeTurnId: "t1")
            answer.thread.evener.pendingMutations = waiting
            return answer
        }
        let handle = await opened()
        defer { handle.release() }
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { [] }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "retired-place")
        transcript.project()
        #expect(transcript.pending.shown.map(\.text) == ["steered", "removed", "taken"])

        stores.receive(
            .notification(
                .provenanceChanged(
                    ConversationProvenanceChangedParams(
                        threadId: K.threadId, ref: K.ref, provenance: ConversationProvenanceState(retiredInputs: ["client:removed"])))))
        stores.receive(
            .notification(
                K.updated([
                    K.item("t1", 1) {
                        $0.type = "steering"
                        $0.source = "user"
                        $0.clientMutationId = "steer"
                        $0.conversationInputIds = ["client:steered", "client:steer"]
                    }
                ])))
        transcript.project()
        #expect(transcript.pending.shown.map(\.text) == ["taken"])
    }

    // MARK: Where a question is read

    /// A session that asked something, and the two places that can show it,
    /// kept in step as a session's scope keeps them.
    @MainActor
    private struct Asking {
        let handle: ThreadStoreHandle
        let questions: QuestionStore
        let transcript: SessionTranscript

        init(_ handle: ThreadStoreHandle) {
            self.handle = handle
            let questions = QuestionStore(source: handle.store) { _ in "reply" }
            self.questions = questions
            transcript = SessionTranscript(
                thread: handle.store, pendingInputs: { [] }, offeredCalls: { questions.offeredCalls },
                hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "question-place")
            follow()
        }

        func follow() {
            questions.reconcile()
            transcript.project()
        }

        var onCard: [String] { questions.questions.map(\.key.call.callId) }
        var inConversation: [String] {
            transcript.rows.compactMap { row in
                guard case .activity(let activity) = row.content else { return nil }
                return activity.item.callId
            }
        }
    }

    private func ask(read: Bool = true) -> ThreadItem {
        K.item("t1", 1) {
            $0.type = "commandExecution"
            $0.toolName = "ask_user"
            $0.callId = "c1"
            $0.status = "completed"
            if read {
                $0.raw = ["version": 1, "questions": [["question": "?", "options": [["label": "Yes"], ["label": "No"]]]]]
            } else {
                $0.bodyOmitted = true
            }
        }
    }

    private func asking(_ item: ThreadItem) async -> Asking {
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, [K.item("t1", 0), item])], requestGeneration: request?.requestGeneration ?? 0)
            answer.thread.status = ThreadStatus(type: ThreadStatusValue.awaiting)
            answer.thread.evener.askPending = true
            return answer
        }
        return Asking(await opened())
    }

    @Test func anAnsweredQuestionIsReadInTheConversationUntilItIsOfferedAgain() async throws {
        let session = await asking(ask())
        defer { session.handle.release() }
        #expect(session.onCard == ["c1"])
        #expect(session.inConversation.isEmpty)

        let batch = try #require(session.questions.batches.first)
        session.questions.setResolution(.skip, for: try #require(batch.questions.first).key)
        #expect(session.questions.send(batch.id) == .sent)
        session.follow()
        #expect(session.onCard.isEmpty)
        #expect(session.inConversation == ["c1"])

        session.questions.takeBack("reply")
        session.follow()
        #expect(session.onCard == ["c1"])
        #expect(session.inConversation.isEmpty)
    }

    @Test func aQuestionWhoseWordsAreStillToBeReadHasItsRow() async {
        let session = await asking(ask(read: false))
        defer { session.handle.release() }
        #expect(session.onCard.isEmpty)
        #expect(session.inConversation == ["c1"])
    }

    @Test func aQuestionStaysOnTheCardWhileANewConnectionReadsTheSession() async throws {
        let session = await asking(ask())
        defer { session.handle.release() }
        let batch = try #require(session.questions.batches.first)
        let key = try #require(batch.questions.first).key
        session.questions.setResolution(.option(labels: ["No"]), for: key)

        stores.receive(.connected(generation: 2))
        #expect(session.handle.store.thread == nil)
        session.follow()
        #expect(session.questions.batches == [batch])
        #expect(session.questions.answers[key]?.resolution == .option(labels: ["No"]))
        #expect(session.inConversation.isEmpty)

        await settled(session.handle.store, reads: 2)
        session.follow()
        #expect(session.questions.batches == [batch])
        #expect(session.questions.answers[key]?.resolution == .option(labels: ["No"]))
        #expect(session.inConversation.isEmpty)
    }

    /// Until the session is read, a later question cannot be told from the
    /// one that was settled.
    @Test func aQuestionSettledBeforeTheReadLandsIsNotOfferedAgain() async {
        let session = await asking(ask())
        defer { session.handle.release() }
        stores.receive(.connected(generation: 2))
        session.follow()
        for pending in [false, true] {
            stores.receive(
                .notification(
                    .statusChanged(
                        ThreadStatusChangedParams(
                            threadId: K.threadId, ref: K.ref, status: ThreadStatus(type: ThreadStatusValue.awaiting),
                            askPending: pending))))
            session.follow()
            #expect(session.handle.store.thread == nil)
            #expect(session.onCard.isEmpty)
            #expect(session.inConversation == ["c1"])
        }
    }

    private func queue(_ ids: [String], revision: UInt, named: Bool = true) -> QueueState {
        QueueState(
            depth: ids.count, revision: revision, ids: ids.map { "entry-\($0)" },
            clientMutationIds: named ? ids : [], texts: ids)
    }

    /// The transcript of a session at work with `waiting` in its queue, and
    /// the frame that changes the queue.
    private func queuedSession(
        _ waiting: QueueState, own: [PendingInput] = []
    ) async -> (handle: ThreadStoreHandle, transcript: SessionTranscript, change: (QueueState) -> Void) {
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, status: "inProgress")], requestGeneration: request?.requestGeneration ?? 0, activeTurnId: "t1")
            answer.thread.status = ThreadStatus(type: ThreadStatusValue.active)
            answer.thread.evener.queue = waiting
            return answer
        }
        let handle = await opened()
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { own }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "queue-place")
        transcript.project()
        return (handle, transcript, { [stores] queue in
            stores.receive(.notification(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: queue))))
            transcript.project()
        })
    }

    /// Frames that were on their way before the read left the session show an
    /// older queue than the one the read brought.
    @Test func aQueueFrameOlderThanTheReadTakesNoMessageAway() async throws {
        let (handle, transcript, change) = await queuedSession(queue(["first"], revision: 25))
        defer { handle.release() }
        let asked = reads.count
        var older = queue(["gone"], revision: 23)
        older.imageCounts = [1]
        for frame in [older, queue([], revision: 24)] {
            change(frame)
            #expect(transcript.pending.shown.map(\.clientMutationId) == ["first"])
        }
        // A frame that is not taken over asks for nothing to go with it.
        for _ in 0..<50 { await Task.yield() }
        #expect(reads.count == asked)

        change(queue(["first", "second"], revision: 25))
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["first", "second"])
        change(queue([], revision: 26))
        #expect(transcript.pending.shown.isEmpty)
    }

    /// A daemon that numbers no queues says nothing about their order, and the
    /// queue of a new conversation counts from its own start.
    @Test(arguments: [(UInt(0), K.threadId), (1, "after-clear")])
    func aQueueFrameThatCannotBeOlderIsTaken(revision: UInt, threadId: String) async throws {
        let (handle, transcript, _) = await queuedSession(queue(["first"], revision: 25))
        defer { handle.release() }
        stores.receive(
            .notification(
                .queueChanged(
                    ThreadQueueChangedParams(threadId: threadId, ref: K.ref, queue: queue(["second"], revision: revision)))))
        transcript.project()
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["second"])
    }

    /// The read is the session's own answer, whatever it held before.
    @Test func aReadReplacesTheQueueWhateverItsRevision() async throws {
        let (handle, transcript, _) = await queuedSession(queue(["first"], revision: 25))
        defer { handle.release() }
        let second = queue(["second"], revision: 2)
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, status: "inProgress")], requestGeneration: request?.requestGeneration ?? 0, activeTurnId: "t1")
            answer.thread.evener.queue = second
            return answer
        }
        _ = try await handle.store.reread()
        transcript.project()
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["second"])
    }

    /// An older frame does not know yet that an input ended. Its message stays
    /// off the screen.
    @Test func aProvenanceFrameOlderThanTheHeldOneBringsNoRetiredMessageBack() async throws {
        let removed = PendingMutation(
            clientMutationId: "removed", method: "turn/start", input: [InputItem(type: "text", text: "removed")],
            executionState: "accepted")
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1, status: "inProgress")], requestGeneration: request?.requestGeneration ?? 0, activeTurnId: "t1")
            answer.thread.evener.pendingMutations = [removed]
            answer.thread.evener.conversationProvenance = ConversationProvenanceState(
                revision: 9, instanceId: "s", retiredInputs: ["client:removed"])
            return answer
        }
        let handle = await opened()
        defer { handle.release() }
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { [] }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "provenance-place")
        func push(revision: UInt, retired: [String]) {
            stores.receive(
                .notification(
                    .provenanceChanged(
                        ConversationProvenanceChangedParams(
                            threadId: K.threadId, ref: K.ref,
                            provenance: ConversationProvenanceState(revision: revision, instanceId: "s", retiredInputs: retired)))))
            transcript.project()
        }
        push(revision: 8, retired: [])
        #expect(transcript.pending.shown.isEmpty)
        push(revision: 10, retired: [])
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["removed"])
    }

    /// Records a message with the words of the first queued one.
    private func record(_ clientMutationId: String, at position: UInt = 1, in transcript: SessionTranscript) {
        stores.receive(.notification(K.updated([
            K.item("t1", position) {
                $0.type = "userMessage"
                $0.text = "first"
                $0.clientMutationId = clientMutationId
            }
        ])))
        transcript.project()
    }

    @Test func aRecordedMessageLeavesTheQueueRowsBeforeTheQueueFrameArrives() async throws {
        let ids = ["first", "second", "third", "fourth", "fifth"]
        let unsent = PendingInput(id: "unsent", text: "first", attachmentCount: 0, delivery: .sending)
        let (handle, transcript, _) = await queuedSession(queue(ids, revision: 4), own: [unsent])
        defer { handle.release() }
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["first", "second", "third", "unsent"])
        #expect(transcript.pending.moreQueued == 2)

        record("first", in: transcript)
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["second", "third", "fourth", "unsent"])
        #expect(transcript.pending.moreQueued == 1)
        // The composer acts on an entry by its place in the session's queue.
        #expect(transcript.pending.shown.first?.origin == .queue(index: 1, entryId: "entry-second"))
        #expect(transcript.pending.inDock.map(\.clientMutationId) == ["second", "third", "fourth"])
    }

    @Test(arguments: [true, false])
    func onlyTheIdTellsThatAQueuedMessageIsRecorded(named: Bool) async throws {
        let (handle, transcript, _) = await queuedSession(queue(["first"], revision: 4, named: named))
        defer { handle.release() }
        record(named ? "another" : "first", in: transcript)
        #expect(transcript.pending.shown.map(\.origin) == [.queue(index: 0, entryId: "entry-first")])
    }

    /// The daemon returns a message to its queue only when the transcript
    /// holds no record of it.
    @Test func aMessageARefusedTurnReturnsToTheQueueShowsAgain() async throws {
        let (handle, transcript, change) = await queuedSession(queue(["first", "second"], revision: 4))
        defer { handle.release() }
        record("earlier", in: transcript)
        change(queue(["second"], revision: 5))
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["second"])
        change(queue(["first", "second"], revision: 6))
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["first", "second"])

        // What decides is the transcript as it is now, not what it once held.
        record("first", at: 2, in: transcript)
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["second"])
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1)], incarnation: "inc_b", requestGeneration: request?.requestGeneration ?? 0)
            answer.thread.evener.queue = self.queue(["first", "second"], revision: 6)
            return answer
        }
        _ = try await handle.store.reread()
        transcript.project()
        #expect(transcript.pending.shown.map(\.clientMutationId) == ["first", "second"])
    }

    /// While no daemon runs the session the hub may be unable to tell what
    /// waits. That answer empties nothing; the next one that can tell decides.
    @Test(arguments: [true, false])
    func aReadThatCannotTellWhatWaitsLeavesTheWaitingMessageOnScreen(versioned: Bool) async throws {
        var answers: [(inout EvenerThread) -> Void] = [
            {
                $0.queue = QueueState(depth: 1, revision: 4, ids: ["queue_1"], clientMutationIds: ["later"], texts: ["later"])
                $0.pendingMutations = [
                    PendingMutation(
                        clientMutationId: "later", method: "turn/queue", input: [InputItem(type: "text", text: "later")],
                        executionState: "accepted", queueEntryIds: ["queue_1"])
                ]
            },
            { $0.waitingInputUnknown = true },
            { $0.queue = QueueState(revision: 5) },
        ]
        wire.respond(to: historyRead) { call in
            let request = try? call.decoded(ThreadReadParams.self)
            var answer = K.read([K.turn("t1", 1)], requestGeneration: request?.requestGeneration ?? 0)
            if !versioned { answer.snapshot = nil }
            answers.removeFirst()(&answer.thread.evener)
            return answer
        }
        let handle = await opened()
        defer { handle.release() }
        let transcript = SessionTranscript(
            thread: handle.store, pendingInputs: { [] }, hubReach: { .connected },
            persistence: InMemoryPersistence(), readingKey: "unknown-place")
        for (read, shown) in [["later"], ["later"], []].enumerated() {
            if read > 0 { stores.receive(.notification(K.resync())) }
            await settled(handle.store, reads: read + 1)
            transcript.project()
            #expect(transcript.pending.shown.map(\.text) == shown)
        }
    }

    // MARK: Older pages

    @Test func aNoticePassageRestoresToTheSameSourceAfterPrependingOlderNotices() async throws {
        func notice(_ turn: String, _ position: Int) -> ThreadItem {
            K.item(turn, UInt(position)) {
                $0.type = "systemMessage"
                $0.eventKind = .quietYield
                $0.text = "Yield"
                $0.raw = .object(["commentary": .string("observation \(position)")])
            }
        }
        let target = notice("recent", 70)
        serve([K.turn("recent", 90, [target, notice("recent", 75)])], olderCursor: "prior")
        let handle = await opened()
        defer { handle.release() }
        let memory = InMemoryPersistence()
        func reader() -> SessionTranscript {
            SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: memory, readingKey: "notice-place")
        }
        let first = reader()
        first.project()
        let presentation = TranscriptPresentation(transcript: first, thread: handle.store)
        presentation.beginFind()
        presentation.setFindQuery("observation 70", near: nil)
        let selected = try #require(presentation.find?.selected)
        presentation.leftEnd()
        presentation.settled(on: selected.anchor)
        #expect(presentation.startBlockID == selected.anchor)
        wire.respond(to: turnsList) { _ in K.page([K.turn("earlier", 50, [notice("earlier", 42), notice("earlier", 46)])]) }
        let endReading = handle.store.olderPages.activate("reader")
        defer { endReading() }
        try await handle.store.olderPages.request().value
        first.project()
        await eventually { presentation.blocks.contains { $0.turnId == "earlier" } }
        #expect(presentation.startBlockID == selected.anchor)
        presentation.endFind()
        #expect(presentation.startBlockID == selected.id.block)
        presentation.close()
        let second = reader()
        second.project()
        let reopened = TranscriptPresentation(transcript: second, thread: handle.store)
        defer { reopened.close() }
        let restored = try #require(reopened.blocks.first { $0.id == reopened.startBlockID })
        #expect(restored.position == target.position)
    }

    @Test(arguments: [TranscriptVerbosity.tools, .chat])
    func searchingAcrossPagesFindsEveryOccurrenceInAnOmittedToolOutput(_ preset: TranscriptVerbosity) async throws {
        wire.offersHistoryOutlines = true
        let recent = K.turn("recent", 90, [K.item("recent", 89)])
        serve([recent], olderCursor: "earlier")
        let body = K.item("archive", 12) {
            $0.type = "commandExecution"
            $0.toolName = "shell"
            $0.output = "one zx-probe\n" + String(repeating: "build step\n", count: 250) + "two ZX-PROBE"
        }
        var outline = body
        outline.bodyOmitted = true
        outline.output = ""
        let thought = K.item("archive", 13) { $0.type = "reasoning"; $0.text = "Inspect a stalled checkpoint" }
        wire.respond(to: turnsList) { _ in K.page([K.turn("archive", 14, [outline, thought])]) }
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in
            ThreadHistoryItemsFetchResponse(items: [body], snapshot: .init(incarnation: "inc_a", length: 100), bootGeneration: "1")
        }
        let handle = await opened()
        defer { handle.release() }
        let reader = SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        reader.project(verbosity: preset)
        let presentation = TranscriptPresentation(transcript: reader, thread: handle.store)
        defer { presentation.close() }
        presentation.beginFind()
        presentation.setFindQuery("zx-probe", near: nil)
        #expect(presentation.find?.results.isEmpty == true)
        presentation.findNext()
        await eventually { handle.store.model?.olderCursor == nil }
        reader.project()
        await eventually { !presentation.searchingEarlier }
        let matches = try #require(presentation.find?.results)
        try #require(matches.count == 2)
        #expect(matches[0].id.block == matches[1].id.block)
        #expect(matches[0].id != matches[1].id)
        #expect(matches[1].line - matches[0].line == 251)
        presentation.selectMatch(matches[0].id)
        #expect(presentation.find?.selected?.before == "one ")
        presentation.findNext()
        #expect(presentation.find?.selected?.before == "two ")
        presentation.setFindQuery("build step", near: nil)
        presentation.searchEntireConversation()
        #expect(presentation.find?.results.count == 250)
        #expect(wire.calls(to: fetch.name).count == 1)
        presentation.setFindQuery("stalled checkpoint", near: nil)
        let thoughtBlock = try #require(presentation.find?.selected?.id.block)
        #expect(presentation.blocks.contains { $0.id == thoughtBlock })
        presentation.endFind()
        #expect(reader.verbosity == preset)
        if preset == .chat { #expect(!presentation.blocks.contains { $0.id == thoughtBlock }) }
    }

    @Test func aFailedCallCanBeFoldedWithoutLosingItsFindMatch() async throws {
        let call = K.item("t", 5) {
            $0.type = "commandExecution"
            $0.toolName = "exec_command"
            $0.output = "partial receipt"
            $0.error = "exit status 1"
        }
        serve([K.turn("t", 9, [call])])
        let handle = await opened()
        defer { handle.release() }
        let reader = SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        reader.project(verbosity: .activity)
        let presentation = TranscriptPresentation(transcript: reader, thread: handle.store)
        defer { presentation.close() }
        presentation.beginFind()
        presentation.setFindQuery("receipt", near: nil)
        let selected = try #require(presentation.find?.selected?.id)
        func isOpen() -> Bool? {
            guard case .row(_, let open) = presentation.blocks.first(where: { $0.id == selected.block })?.content else { return nil }
            return open
        }
        #expect(isOpen() == true)
        presentation.toggle(selected.block)
        #expect(isOpen() == false)
        #expect(presentation.find?.selected?.id == selected)
        presentation.setFindQuery("partial", near: nil)
        #expect(isOpen() == true)
        presentation.endFind()
        #expect(isOpen() == false)
    }

    /// Search opens an older passage from a read of its own, which holds the
    /// calls as they were recorded.
    @Test func aPassageOfAShutDownSessionShowsItsCutOffCallAsInterrupted() async throws {
        let call = K.item("t", 5) {
            $0.type = ThreadWireValues.ItemType.commandExecution
            $0.toolName = "shell"
            $0.text = ""
            $0.status = ThreadWireValues.Status.inProgress
        }
        wire.respond(to: historyRead) { request in
            let params = try? request.decoded(ThreadReadParams.self)
            var read = K.read([K.turn("t", 9, [call], status: "inProgress")], requestGeneration: params?.requestGeneration ?? 0)
            read.thread.status = ThreadStatus(type: ThreadStatusValue.notLoaded)
            read.servedFrom = ThreadWireValues.ServedFrom.savedIndex
            return read
        }
        let handle = await opened()
        defer { handle.release() }
        let reader = SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        let passage = try #require(handle.store.model?.history?.turns)
        #expect(passage.flatMap(\.items).map(\.status) == ["inProgress"])
        let steps = reader.rows(inLocatedHistory: passage, hasEarlier: false).flatMap { row in
            if case .run(let run) = row.content { run.steps } else { [row] }
        }
        let shown = steps.compactMap { step -> Activity? in
            if case .activity(let activity) = step.content { activity } else { nil }
        }
        #expect(shown.map(\.item.status) == ["interrupted"])
        #expect(shown.map(\.state) != [.running])
    }

    @Test(arguments: [nil as String?, "So the budget goes in the dispatcher."])
    func aFoldedOutlinedThoughtAsksForItsBody(preview: String?) async throws {
        wire.offersHistoryOutlines = true
        var thought = K.item("t", 5) { $0.type = "reasoning" }
        thought.bodyOmitted = true
        thought.outlineMeta = .init(thoughtCharCount: 4_000, thoughtPreview: preview ?? "")
        serve([K.turn("t", 9, [thought])])
        let handle = await opened()
        defer { handle.release() }
        let reader = SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        reader.project(verbosity: .activity)
        let presentation = TranscriptPresentation(transcript: reader, thread: handle.store)
        defer { presentation.close() }
        await eventually { presentation.isReady }
        let block = try #require(presentation.blocks.first {
            guard case .row(let row, let open) = $0.content, case .activity(let activity) = row.content else { return false }
            return activity.family == .reasoning && !open
        })
        #expect(presentation.visibleDemand(for: [block.id]).map(\.position) == [try #require(thought.position)])
    }

    @Test func hydratingAnOutlinedThoughtKeepsTheHubsPreviewAndCount() async throws {
        wire.offersHistoryOutlines = true
        let body = K.item("t", 5) { $0.type = "reasoning"; $0.text = "The whole thought, now hydrated." }
        var outline = body
        outline.bodyOmitted = true
        outline.text = ""
        outline.outlineMeta = .init(thoughtCharCount: 4_000, thoughtPreview: "So the budget goes in the dispatcher.")
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in
            ThreadHistoryItemsFetchResponse(
                items: [body], snapshot: .init(incarnation: "inc_a", length: 100), bootGeneration: "1")
        }
        serve([K.turn("t", 9, [outline])])
        let handle = await opened()
        defer { handle.release() }
        try await handle.store.hydrateBodies(at: [try #require(outline.position)])
        let hydrated = try #require(handle.store.model?.turns.first?.items.first)
        #expect(hydrated.text == body.text)
        #expect(hydrated.bodyOmitted != true)
        #expect(hydrated.outlineMeta?.thoughtPreview == "So the budget goes in the dispatcher.")
        #expect(hydrated.outlineMeta?.thoughtCharCount == 4_000)
    }

    @Test(arguments: [(TranscriptVerbosity.tools, nil as String?), (.tools, ""), (.tools, "harbor.yaml"),
                      (.activity, "harbor.yaml"), (.full, "harbor.yaml")])
    func aColdOutlineFetchesOnlyTheDemandedBodyAndCachesItsVersion(preset: TranscriptVerbosity, queryAtTap: String?) async throws {
        wire.offersHistoryOutlines = true
        let path = "config/harbor.yaml"
        let body = K.item("t", 5) {
            $0.type = "commandExecution"
            $0.toolName = "read_file"
            $0.argumentsJson = #"{"file_path":"config/harbor.yaml"}"#
            $0.output = "1\tretries: 3"
        }
        var outline = body
        outline.bodyOmitted = true
        outline.argumentsJson = ""
        outline.outlineMeta = .init(summaryTarget: path)
        outline.output = ""
        let other = K.item("t", 6) { $0.bodyOmitted = true }
        serve([K.turn("t", 9, [outline, other])])
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.respond(to: fetch) { _ in ThreadHistoryItemsFetchResponse(items: [body], snapshot: .init(incarnation: "inc_a", length: 100), bootGeneration: "1") }
        let handle = await opened()
        defer { handle.release() }
        #expect(try wire.calls(to: historyRead.name).first?.decoded(ThreadReadParams.self).itemsView == "outline")
        #expect(wire.calls(to: fetch.name).isEmpty)
        let position = try #require(body.position)
        let reader = SessionTranscript(thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        reader.project(verbosity: preset)
        let presentation = TranscriptPresentation(transcript: reader, thread: handle.store)
        defer { presentation.close() }
        await eventually { presentation.isReady }
        presentation.beginFind()
        presentation.setFindQuery(path, near: nil)
        let match = try #require(presentation.find?.selected?.id.block)
        func isOpen() -> Bool? {
            guard case .step(_, let isOpen) = presentation.blocks.first(where: { $0.id == match })?.content else { return nil }
            return isOpen
        }
        await presentation.hydrateVisible(presentation.visibleDemand(for: [match]))
        #expect(wire.calls(to: fetch.name).isEmpty)
        presentation.setFindQuery("", near: nil)
        #expect(isOpen() == (preset == .activity || preset == .full))
        if let queryAtTap {
            presentation.setFindQuery(queryAtTap, near: nil)
            if !queryAtTap.isEmpty { #expect(presentation.find?.selected?.id.block == match) }
        } else {
            presentation.endFind()
        }
        try #require(isOpen() == false)
        presentation.toggle(match)
        #expect(isOpen() == true)
        if let queryAtTap, !queryAtTap.isEmpty { #expect(presentation.find?.selected?.id.block == match) }
        let demand = presentation.visibleDemand(for: [match])
        if queryAtTap == nil { #expect(demand.map(\.position) == [position]) }
        await presentation.hydrateVisible(demand)
        await eventually { handle.store.conversationCheckpoint?.turns.first?.items.first?.output == body.output }
        try await handle.store.hydrateBodies(at: [position])
        #expect(try wire.calls(to: fetch.name).map { try $0.decoded(ThreadHistoryItemsFetchParams.self).positions } == [[position]])
        let items = try #require(handle.store.conversationCheckpoint?.turns.first?.items)
        #expect(items.first?.output == body.output)
        #expect(items.first?.bodyOmitted != true)
        #expect(items.last?.bodyOmitted == true)
        let saved = try #require(handle.store.conversationCheckpoint)
        handle.release()
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        defer { reopened.release() }
        await eventually { reopened.store.model != nil && !reopened.store.isReading }
        try await reopened.store.hydrateBodies(at: [position])
        #expect(reopened.store.model?.turns.first?.items.first?.output == body.output)
        #expect(wire.calls(to: fetch.name).count == 1)
    }

    // MARK: The body a row on screen waits for

    private let bodies = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch

    private var bodiesAsked: [[ThreadItemPosition]] {
        wire.calls(to: bodies.name).compactMap { try? $0.decoded(ThreadHistoryItemsFetchParams.self).positions }
    }

    private func bodyAnswer(_ items: [ThreadItem], missing: [ThreadItemPosition] = []) -> ThreadHistoryItemsFetchResponse {
        ThreadHistoryItemsFetchResponse(
            items: items, missingPositions: missing, snapshot: .init(incarnation: "inc_a", length: 100), bootGeneration: "1")
    }

    /// Two rows, thoughts unless `type` says otherwise, whose bodies the
    /// outline left out. They are on screen and folded.
    private func outlinedRows(_ type: String = "reasoning") async throws -> (
        handle: ThreadStoreHandle, presentation: TranscriptPresentation, whole: [ThreadItem], rows: [String]
    ) {
        wire.offersHistoryOutlines = true
        let whole = [5, 7].map { position in
            K.item("t", UInt(position)) { $0.type = type; $0.text = "text of \(position)" }
        }
        serve([
            K.turn("t", 9, whole.map { item in
                var outline = item
                outline.bodyOmitted = true
                outline.text = type == "reasoning" ? "" : "text"
                outline.outlineMeta = .init(thoughtCharCount: 4_000, thoughtPreview: "preview")
                return outline
            })
        ])
        let handle = await opened()
        let reader = SessionTranscript(
            thread: handle.store, pendingInputs: { [] }, hubReach: { .connected }, persistence: InMemoryPersistence(), readingKey: "place")
        reader.project(verbosity: .full)
        let presentation = TranscriptPresentation(transcript: reader, thread: handle.store)
        await eventually { presentation.isReady }
        let positions = whole.map(\.position)
        let rows = presentation.blocks.filter { $0.position != nil && positions.contains($0.position) }.map(\.id)
        try #require(rows.count == 2)
        for row in rows where isOpen(row, in: presentation) { presentation.toggle(row) }
        return (handle, presentation, whole, rows)
    }

    private func isOpen(_ row: String, in presentation: TranscriptPresentation) -> Bool {
        guard case .row(_, let open) = presentation.blocks.first(where: { $0.id == row })?.content else { return false }
        return open
    }

    /// Returns once the next request waits out exactly `pause`.
    private func waitsToAskAgain(after pause: Duration, sourceLocation: SourceLocation = #_sourceLocation) async {
        let due = clock.now() + pause
        await clock.waitForSleeper()
        #expect(clock.hasSleeper(until: due), sourceLocation: sourceLocation)
    }

    /// A folded thought and a long reply show only a part, so they ask again
    /// as an open row does.
    @Test(arguments: ["reasoning", "agentMessage"])
    func everyRowOnScreenAsksAgainForTheBodyThatFailed(type: String) async throws {
        let (handle, presentation, whole, rows) = try await outlinedRows(type)
        defer { handle.release() }
        defer { presentation.close() }
        let positions = whole.compactMap(\.position)
        wire.fail(bodies, with: FakeWireError.scripted)
        presentation.toggle(rows[0])
        let reading = Task { await presentation.hydrateVisible(presentation.visibleDemand(for: rows)) }
        defer { reading.cancel() }

        await waitsToAskAgain(after: .seconds(1))
        #expect(bodiesAsked == [positions])
        clock.advance(by: .seconds(1))
        await eventually { bodiesAsked.count == 2 }
        try #require(bodiesAsked == [positions, positions])
        await waitsToAskAgain(after: .seconds(2))

        wire.respond(to: bodies) { _ in self.bodyAnswer(whole) }
        clock.advance(by: .seconds(2))
        await reading.value
        #expect(handle.store.model?.turns.first?.items.map(\.text) == whole.map(\.text))
        #expect(bodiesAsked.count == 3)
        #expect(clock.sleeperCount == 0)
    }

    /// Opening a thought does not change what the rows on screen ask for, so
    /// the view starts no new read for it.
    @Test func aThoughtOpenedAfterItsReadFailedGetsItsText() async throws {
        let (handle, presentation, whole, rows) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        wire.fail(bodies, with: FakeWireError.scripted)
        let demand = presentation.visibleDemand(for: [rows[0]])
        let reading = Task { await presentation.hydrateVisible(demand) }
        defer { reading.cancel() }
        await waitsToAskAgain(after: .seconds(1))
        clock.advance(by: .seconds(1))
        for _ in 0..<50 { await Task.yield() }
        presentation.toggle(rows[0])
        #expect(presentation.visibleDemand(for: [rows[0]]) == demand)

        wire.respond(to: bodies) { _ in self.bodyAnswer([whole[0]]) }
        clock.advance(by: .seconds(2))
        await eventually { handle.store.model?.turns.first?.items.first?.text == whole[0].text }
        #expect(handle.store.model?.turns.first?.items.first?.text == whole[0].text)
        #expect(isOpen(rows[0], in: presentation))
    }

    @Test func aRowThatLeavesTheScreenEndsItsRequest() async throws {
        let (handle, presentation, _, rows) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        wire.fail(bodies, with: FakeWireError.scripted)
        let reading = Task { await presentation.hydrateVisible(presentation.visibleDemand(for: [rows[0]])) }
        await waitsToAskAgain(after: .seconds(1))
        reading.cancel()
        await reading.value
        #expect(bodiesAsked.count == 1)
        #expect(clock.sleeperCount == 0)
    }

    /// One read at a time goes out. The failure of the one ahead belongs to
    /// its own rows; a read that waited then asks for its rows once, and one
    /// cancelled meanwhile does not ask.
    @Test func aReadThatWaitedBehindAFailedOneStillAsksForItsRows() async throws {
        let (handle, presentation, whole, _) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        let positions = whole.compactMap(\.position)
        wire.respond(to: bodies) { _ in nil as ThreadHistoryItemsFetchResponse? }
        let ahead = Task { try await handle.store.hydrateBodies(at: [positions[0]]) }
        await eventually { !wire.heldCalls.isEmpty }
        let held = try #require(wire.heldCalls.first)
        let waiting = Task { try await handle.store.hydrateBodies(at: [positions[1]]) }
        let cancelled = Task { try await handle.store.hydrateBodies(at: [positions[0]]) }
        for _ in 0..<50 { await Task.yield() }
        cancelled.cancel()
        #expect(bodiesAsked == [[positions[0]]])

        wire.respond(to: bodies) { _ in self.bodyAnswer([whole[1]]) }
        try wire.reject(held, with: FakeWireError.scripted)
        await #expect(throws: FakeWireError.scripted) { try await ahead.value }
        await #expect(throws: Never.self) { try await waiting.value }
        await #expect(throws: CancellationError.self) { try await cancelled.value }
        #expect(bodiesAsked == [[positions[0]], [positions[1]]])
        #expect(handle.store.model?.turns.first?.items.map(\.text) == ["", whole[1].text])
    }

    /// Reads that fail one behind the other each fail for their caller, whose
    /// pause then holds the next one back.
    @Test func aReadThatWaitedFailsWithItsOwnRequest() async throws {
        let (handle, presentation, whole, _) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        let positions = whole.compactMap(\.position)
        wire.fail(bodies, with: FakeWireError.scripted)
        let reads = positions.map { position in Task { try await handle.store.hydrateBodies(at: [position]) } }
        for read in reads { await #expect(throws: FakeWireError.scripted) { try await read.value } }
        #expect(bodiesAsked == positions.map { [$0] })
    }

    /// Find reads the row a person opens in it without the viewport's demand.
    @Test func aRowOpenedInFindKeepsAskingUntilItIsClosed() async throws {
        let (handle, presentation, _, rows) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        wire.fail(bodies, with: FakeWireError.scripted)
        presentation.beginFind()
        presentation.toggle(rows[0])
        await waitsToAskAgain(after: .seconds(1))
        clock.advance(by: .seconds(1))
        await waitsToAskAgain(after: .seconds(2))
        #expect(bodiesAsked.count == 2)
        presentation.endFind()
        #expect(clock.sleeperCount == 0)
    }

    @Test func aNewConnectionAsksAtOnceForTheBodyAnOpenRowWaitsFor() async throws {
        let (handle, presentation, whole, rows) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        wire.fail(bodies, with: FakeWireError.scripted)
        presentation.toggle(rows[0])
        let reading = Task { await presentation.hydrateVisible(presentation.visibleDemand(for: [rows[0]])) }
        defer { reading.cancel() }
        await waitsToAskAgain(after: .seconds(1))
        wire.respond(to: bodies) { _ in self.bodyAnswer([whole[0]]) }
        stores.receive(.connected(generation: 2))
        await eventually { handle.store.model?.turns.first?.items.first?.text == whole[0].text }
        #expect(handle.store.model?.turns.first?.items.first?.text == whole[0].text)
        #expect(clock.now() == .zero)
    }

    /// The hub's answer that it holds no such body is final for that version
    /// of the row, and keeps no other row from its body.
    @Test func aBodyTheHubDoesNotHoldIsNotAskedForAgain() async throws {
        let (handle, presentation, whole, rows) = try await outlinedRows()
        defer { handle.release() }
        defer { presentation.close() }
        let positions = whole.compactMap(\.position)
        wire.respond(to: bodies) { call in
            let asked = (try? call.decoded(ThreadHistoryItemsFetchParams.self).positions) ?? []
            return self.bodyAnswer(
                whole.filter { $0.position != positions[0] && asked.contains($0.position!) }, missing: asked.filter { $0 == positions[0] })
        }
        for row in rows { presentation.toggle(row) }
        await presentation.hydrateVisible(presentation.visibleDemand(for: rows))
        #expect(handle.store.model?.turns.first?.items.map(\.text) == ["", whole[1].text])
        await presentation.hydrateVisible(presentation.visibleDemand(for: rows))
        #expect(bodiesAsked == [positions, [positions[1]]])
        #expect(clock.sleeperCount == 0)
    }

    @Test func aVerifiedColdResumeRetainsWhatAnOlderPageOmitted() async throws {
        serve([K.turn("latest", 91, [K.item("latest", 90)])], olderCursor: "older")
        let handle = await opened()
        var page = K.page([K.turn("old", 21, [K.item("old", 10), K.item("old", 20)])], length: 120)
        page.servedFrom = ThreadWireValues.ServedFrom.liveDaemon
        wire.respond(to: turnsList) { _ in page }
        let leave = handle.store.olderPages.activate("reader")
        try await handle.store.olderPages.request().value
        let record = try #require(handle.store.conversationCheckpoint)
        let saved = try JSONDecoder().decode(ConversationCheckpoint.self, from: JSONEncoder().encode(record))
        leave()
        handle.release()
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            return answer
        }
        let reopened = stores.open(K.ref, checkpoint: Task { saved })
        defer { reopened.release() }
        await eventually { reopened.store.model != nil && !reopened.store.isReading }
        let old = K.item("old", 15)
        let new = K.item("latest", 91)
        stores.receive(.notification(K.updated([old, new], length: 110)))
        let items = reopened.store.model?.turns.flatMap(\.items).map(\.id) ?? []
        #expect(!items.contains(old.id))
        #expect(items.contains(new.id))
        #expect(items.contains(K.itemKey("old", 10)))
    }

    @Test func olderPagesReadFromTheCursorAndMergeBehindTheWindow() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        wire.respond(to: turnsList) { _ in K.page([K.turn("t1", 2, [K.item("t1", 1)])], nextCursor: "c0") }
        let leave = handle.store.olderPages.activate("reader")
        try await handle.store.olderPages.request().value
        let params = try #require(wire.calls(to: turnsList.name).first).decoded(ThreadTurnsListParams.self)
        #expect(params.ref == K.ref)
        #expect(params.cursor == "c1")
        #expect(params.itemsView == TurnItemsView.full.rawValue)
        #expect(params.itemLimit == 40)
        #expect(handle.store.model?.turns.map(\.id) == ["t1", "t5"])
        #expect(handle.store.model?.olderCursor == "c0")
        #expect(!handle.store.olderPages.state.pending)
        leave()
        handle.release()
    }

    @Test func theEndOfOlderHistoryReadsNothing() async throws {
        let handle = await opened()
        #expect(handle.store.model?.olderFrontier == OlderFrontier.none)
        let leave = handle.store.olderPages.activate("reader")
        try await handle.store.olderPages.request().value
        #expect(wire.calls(to: turnsList.name).isEmpty)
        #expect(!handle.store.olderPages.state.pending)
        leave()
        handle.release()
    }

    @Test func aStaleCursorRereadsTheLatestWindowOnce() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        wire.fail(turnsList, with: try hubError(.transcriptItemCursorStale))
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c2")
        let leave = handle.store.olderPages.activate("reader")
        try await handle.store.olderPages.request().value
        await settled(handle.store, reads: 2)
        #expect(handle.store.model?.olderCursor == "c2")
        // The page is still wanted; the paced retry reads the fresh cursor.
        #expect(handle.store.olderPages.state.pending)
        wire.respond(to: turnsList) { _ in K.page([K.turn("t1", 2, [K.item("t1", 1)])]) }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { handle.store.model?.turns.map(\.id) == ["t1", "t5"] }
        let cursors = try wire.calls(to: turnsList.name).map { try $0.decoded(ThreadTurnsListParams.self).cursor }
        #expect(cursors == ["c1", "c2"])
        #expect(reads.count == 2)
        leave()
        handle.release()
    }

    @Test func aClosedStoreReadsNoOlderPages() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        wire.respond(to: turnsList) { _ in K.page([K.turn("t1", 2, [K.item("t1", 1)])], nextCursor: "c0") }
        let store = handle.store
        let leave = store.olderPages.activate("find")
        handle.release()
        try await store.olderPages.request("find").value
        #expect(wire.calls(to: turnsList.name).isEmpty)
        leave()
    }

    @Test func closingAStoreStopsEveryConsumersPaging() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        let store = handle.store
        wire.fail(turnsList, with: HubConnectionError.timedOut)
        let leave = store.olderPages.activate("find")
        await #expect(throws: HubConnectionError.timedOut) { try await store.olderPages.request("find").value }
        // The failed page is still wanted, so its retry is timed.
        await clock.waitForSleeper()
        #expect(store.olderPages.state.pending)
        handle.release()
        #expect(clock.sleeperCount == 0)
        #expect(!store.olderPages.state.pending)
        #expect(store.olderPages.state.failure == nil)
        clock.advance(by: .seconds(120))
        try await store.olderPages.retryNow("find").value
        #expect(wire.calls(to: turnsList.name).count == 1)
        #expect(clock.sleeperCount == 0)
        leave()
    }

    @Test func aPageThatLandsAfterTheCursorMovedIsDropped() async throws {
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c1")
        let handle = await opened()
        wire.respond(to: turnsList) { _ in nil }
        let leave = handle.store.olderPages.activate("reader")
        let request = handle.store.olderPages.request()
        await wire.waitUntilHeld(1)
        serve([K.turn("t5", 6, [K.item("t5", 5)])], olderCursor: "c9")
        stores.receive(.notification(K.resync()))
        await settled(handle.store, reads: 2)
        try wire.resolve(1, with: K.page([K.turn("t1", 2, [K.item("t1", 1)])]))
        try await request.value
        #expect(handle.store.model?.turns.map(\.id) == ["t5"])
        leave()
        handle.release()
    }
}
