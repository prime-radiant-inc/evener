import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// A refresher over a scripted hub: a ref's history read is answered from
/// `sessions`, as a delta when the read holds the current snapshot, and held
/// while its ref is in `holding`.
@MainActor
private final class RefresherRig {
    struct HubSessionState {
        var turns: [Turn]
        var length: Int
        var instance = "inst_a"
        var incarnation = "inc_a"
    }

    static let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    let wire = FakeThreadWire()
    let clock = ManualClock()
    let stores: ThreadStores
    let cache: ConversationCache
    let access: ConversationCache.Access
    var sessions: [String: HubSessionState] = [:]
    var holding: Set<String> = []
    var failing: Set<String> = []
    var failure: any Error = FakeWireError.scripted
    /// Sessions whose live read fails, so the hub answers from its saved index.
    var fallingBack: Set<String> = []
    var bands = BoardBands()
    var conversation: ThreadStoreHandle?
    /// Sessions a view has open for reading, which save their own copy.
    var savingViews: Set<String> = []
    var refresher: ConversationRefresher!

    init(outline: Bool = true, persistence: any Persistence = InMemoryPersistence()) throws {
        cache = ConversationCache(persistence: persistence)
        wire.offersHistoryOutlines = outline
        stores = ThreadStores(wire: wire, clock: clock)
        let hub = try SavedHub(name: "Hub", credential: HubCredential(address: "https://hub.test", token: "token"))
        access = cache.bind(hub)
        refresher = ConversationRefresher(
            threads: stores, wire: wire, cache: cache, access: access, clock: clock,
            // A background pass may outlive the test that started it.
            bands: { [weak self] in self?.bands },
            conversationReading: { [weak self] in self?.conversation?.store.isReading == true },
            savedByView: { [weak self] in self?.savingViews.contains($0) == true })
        wire.responders[Self.read.name] = { [weak self] call in
            guard let self, let params = try? call.decoded(ThreadReadParams.self) else { return .hold }
            if failing.contains(params.ref) { return .failure(failure) }
            if holding.contains(params.ref) { return .hold }
            guard let answer = answer(params) else { return .hold }
            return (try? JSONValue(encoding: answer)).map(FakeThreadWire.Answer.value) ?? .hold
        }
        wire.respond(to: WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe) { _ in EmptyResponse() }
        stores.receive(.connected(generation: 1))
    }

    /// History reads sent so far.
    var readCount: Int { wire.calls(to: Self.read.name).count }

    /// The refs the phone told the hub to stop sending, in order.
    var unsubscribed: [String] {
        wire.calls(to: WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe.name)
            .compactMap { try? $0.decoded(ThreadUnsubscribeParams.self).ref }
    }

    func answer(_ params: ThreadReadParams) -> ThreadHistoryReadResponse? {
        guard let state = sessions[params.ref] else { return nil }
        var answer = Kit.read(state.turns, incarnation: state.incarnation, length: state.length,
                              requestGeneration: params.requestGeneration)
        answer.thread.id = "thr_\(params.ref)"
        answer.thread.evener.ref = params.ref
        answer.thread.evener.instanceId = state.instance
        if fallingBack.contains(params.ref) {
            answer.servedFrom = ThreadWireValues.ServedFrom.savedIndex
            answer.fallbackReason = "live-read-failed"
            answer.snapshot = SnapshotIdentity(incarnation: "saved_index", length: 1)
            answer.thread.turns = Array(answer.thread.turns.suffix(1))
            return answer
        }
        if params.itemsView == "outline", let held = params.heldSnapshot, held == answer.snapshot {
            answer.thread.turns = []
            answer.changes = HistoryChanges()
            answer.deltaOnly = true
        }
        return answer
    }

    /// Answers the held read at `index` from the scripted hub.
    func resolve(_ index: Int) throws {
        let params = try wire.calls[index].decoded(ThreadReadParams.self)
        try wire.resolve(index, with: try #require(answer(params)))
    }

    func session(_ ref: String, turns: Int = 1, instance: String = "inst_a") {
        let items = (0..<UInt(turns)).map { Kit.item("t_\(ref)_\($0)", $0) }
        sessions[ref] = HubSessionState(
            turns: items.enumerated().map { Kit.turn("t_\(ref)_\($0.offset)", UInt($0.offset) + 1, [$0.element]) },
            length: turns, instance: instance)
    }

    static func row(_ ref: String, state: String, updated: Int, ask: Bool = false) -> BoardRow {
        BoardClassifier().row(NavFixture.session(ref, state: state) { row in
            row.updatedAt = DemoTime.rfc3339(updated)
            row.askPending = ask
            row.live = true
        })
    }

    /// A session whose turn ended while its subagents run: waiting, in its
    /// own band.
    static func waiting(_ ref: String, updated: Int) -> BoardRow {
        BoardClassifier().row(NavFixture.session(ref, state: "idle") { row in
            row.updatedAt = DemoTime.rfc3339(updated)
            row.subagents = NavigationSubagentTally(running: 1, failed: 0, done: 0)
            row.live = true
        })
    }

    func reads(of ref: String? = nil) throws -> [ThreadReadParams] {
        try wire.calls(to: Self.read.name).map { try $0.decoded(ThreadReadParams.self) }
            .filter { ref == nil || $0.ref == ref }
    }

    func saved(_ ref: String) async -> ConversationCheckpoint? {
        await cache.read(ref, for: access)
    }

    /// Moves the refresher's clock a second at a time until `condition` holds.
    func advance(until what: String, _ condition: @escaping @MainActor () async -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(30)
        while !(await condition()) {
            if ContinuousClock.now >= deadline {
                Issue.record("never settled while the clock advanced: \(what)")
                throw NeverSettled()
            }
            clock.advance(by: .seconds(1))
            try? await Task.sleep(for: .milliseconds(10))
        }
    }

    func newItem(_ ref: String) -> ThreadNotification {
        let ordinal = UInt(sessions[ref]?.length ?? 0)
        let turnID = "t_\(ref)_new"
        let item = Kit.item(turnID, ordinal)
        // A running turn: a frame that settles one owes a read by itself.
        sessions[ref]?.turns.append(Kit.turn(turnID, ordinal + 1, [item], status: "inProgress"))
        sessions[ref]?.length += 1
        guard case .historyUpdated(var params) = Kit.updated([item], [Kit.turn(turnID, ordinal + 1, status: "inProgress")],
                                                             length: sessions[ref]?.length ?? 0)
        else { return Kit.updated([]) }
        params.ref = ref
        params.threadId = "thr_\(ref)"
        return .historyUpdated(params)
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1))) struct ConversationRefresherTests {
    private typealias Rig = RefresherRig

    @Test func openingTheAppSavesEveryBoardSessionAndANeverOpenedOnePaintsFromIt() async throws {
        let (harness, hub) = try await AppHarness.exploring(.standard)
        let bands = hub.board.bands
        let live = Set((bands.needsYou + bands.working + bands.waiting).map(\.ref))
        let recent = Set(bands.idle.map(\.ref))
        try #require(!live.isEmpty && !recent.isEmpty)
        let deadline = ContinuousClock.now + .seconds(30)
        while Set(await hub.savedConversations().map(\.ref)) != live.union(recent) {
            try #require(ContinuousClock.now < deadline, "every Board session is saved, and nothing else")
            try await Task.sleep(for: .milliseconds(25))
        }
        // Held live sessions share the conversation's stores; nothing else is held.
        for ref in live { #expect(hub.threads.store(for: ref) != nil) }
        // A refresh read lets go of its store just after its copy is written.
        try await settled("the refresh reads let go") { recent.allSatisfy { hub.threads.store(for: $0) == nil } }

        // Away from the hub, so no read can answer: the copy alone paints it.
        await harness.app.sceneChanged(to: .background)
        let never = try #require(bands.idle.first?.ref)
        let handle = hub.open(never)
        defer { handle.release() }
        try await settled("the saved copy is on screen") { !handle.scope.transcript.rows.isEmpty }
        #expect(handle.scope.thread.model == nil)
        #expect(handle.scope.transcript.showingSavedHistory)
    }

    @Test func aPassKeepsEveryLiveAndRecentSessionAndNothingElse() async throws {
        let rig = try Rig()
        for ref in ["n1", "w1", "i1", "i2", "x1"] { rig.session(ref) }
        rig.bands.needsYou = [Rig.row("n1", state: "awaiting", updated: 4, ask: true)]
        rig.bands.working = [Rig.row("w1", state: "active", updated: 3)]
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2), Rig.row("i2", state: "idle", updated: 1)]

        let report = await rig.refresher.refresh(until: nil, holding: true)

        #expect(report.subscribed == 2)
        #expect(report.reads == 2)
        #expect(report.refreshed == 2)
        let reads = try rig.reads()
        #expect(Set(reads.map(\.ref)) == ["n1", "w1", "i1", "i2"])
        // A refresh read keeps no subscription; a hold keeps its own.
        try await settled("the refreshed sessions are released") { Set(rig.unsubscribed) == ["i1", "i2"] }
        try await rig.advance(until: "every board session is saved") {
            await rig.cache.marks(rig.access).keys.sorted() == ["i1", "i2", "n1", "w1"]
        }
    }

    @Test func clearingDownloadsHoldsUntilTheAppReturnsOrASessionIsOpened() async throws {
        let (harness, hub) = try await AppHarness.exploring(.standard)
        let bands = hub.board.bands
        let all = Set((bands.needsYou + bands.working + bands.waiting + bands.idle).map(\.ref))
        func saved() async -> Set<String> { Set(await hub.savedConversations().map(\.ref)) }
        let deadline = ContinuousClock.now + .seconds(30)
        while await saved() != all {
            try #require(ContinuousClock.now < deadline, "every Board session is saved first")
            try await Task.sleep(for: .milliseconds(25))
        }

        try await hub.clearDownloadedHistory()
        #expect(await saved().isEmpty)
        // The agents keep working and the Board keeps moving; nothing is saved again.
        for _ in 0..<10 {
            harness.clock.advance(by: .seconds(2))
            try await Task.sleep(for: .milliseconds(50))
        }
        try await Task.sleep(for: .seconds(1.5))
        #expect(await saved().isEmpty)

        // Opening a session saves that session, as always.
        let opened = try #require(bands.idle.first?.ref)
        harness.app.router.open(opened)
        let scope = try #require(hub.conversation)
        try await settled("the opened session is read") { scope.thread.model != nil }
        while await saved() != [opened] {
            try #require(ContinuousClock.now < deadline + .seconds(30), "the opened session is saved")
            try await Task.sleep(for: .milliseconds(25))
        }
        try await Task.sleep(for: .seconds(1.5))
        #expect(await saved() == [opened])

        // Coming back to the app saves the Board's sessions again.
        await harness.app.sceneChanged(to: .background)
        await harness.app.sceneChanged(to: .active)
        try await settled("the Board reloads") { hub.board.loaded && !hub.board.retained }
        let now = Set(
            (hub.board.bands.needsYou + hub.board.bands.working + hub.board.bands.waiting
                + hub.board.bands.idle).map(\.ref))
        while await saved() != now.union([opened]) {
            try #require(ContinuousClock.now < deadline + .seconds(60), "the Board's sessions are saved again")
            try await Task.sleep(for: .milliseconds(25))
        }
    }

    @Test func clearedDownloadsStayClearedOnAnotherHubUntilTheAppReturns() async throws {
        let harness = try AppHarness(saved: [.standard, .standard])
        await harness.app.start()
        let first = try #require(harness.app.hub)
        try await settled("the first Board loads") { first.board.loaded && !first.board.retained }
        let deadline = ContinuousClock.now + .seconds(30)
        while await first.savedConversations().isEmpty {
            try #require(ContinuousClock.now < deadline, "the first hub saves its sessions")
            try await Task.sleep(for: .milliseconds(25))
        }
        try await first.clearDownloadedHistory()

        // Another hub takes over while the app stays on screen.
        harness.app.hubs.activate(harness.saved[1].id)
        try await settled("the app moves to the other hub") { harness.app.hub?.hub.id == harness.saved[1].id }
        let second = try #require(harness.app.hub)
        try await settled("its Board loads") { second.board.loaded && !second.board.retained }
        try await Task.sleep(for: .seconds(2))
        #expect(await second.savedConversations().isEmpty)

        // Returning to the app lifts the hold.
        await harness.app.sceneChanged(to: .background)
        await harness.app.sceneChanged(to: .active)
        while await second.savedConversations().isEmpty {
            try #require(ContinuousClock.now < deadline + .seconds(30), "the hub saves its sessions again")
            try await Task.sleep(for: .milliseconds(25))
        }
    }

    @Test func anUnchangedSessionCostsNoReadAndAChangedOneCostsOneDelta() async throws {
        let rig = try Rig()
        rig.session("i1")
        rig.session("i2")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2), Rig.row("i2", state: "idle", updated: 1)]
        #expect(await rig.refresher.refresh(until: nil, holding: true).refreshed == 2)

        let unchanged = await rig.refresher.refresh(until: nil, holding: true)
        #expect(unchanged.reads == 0)
        #expect(try rig.reads().count == 2)

        rig.bands.idle[0] = Rig.row("i1", state: "idle", updated: 9)
        let changed = await rig.refresher.refresh(until: nil, holding: true)
        #expect(changed.reads == 1)
        #expect(changed.refreshed == 1)
        let reread = try #require(try rig.reads(of: "i1").last)
        #expect(try rig.reads().count == 3)
        #expect(reread.heldSnapshot != nil)
        #expect(reread.itemsView == "outline")
        try await settled("the reread keeps no subscription") { rig.unsubscribed.filter { $0 == "i1" }.count == 2 }
        #expect(await rig.saved("i1")?.boardMark == ConversationMark(rig.bands.idle[0].summary))
    }

    @Test func aNeverOpenedSessionsCopyRestoresWithoutARead() async throws {
        let rig = try Rig()
        rig.session("i1", turns: 3)
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        let saved = try #require(await rig.saved("i1"))
        // What a conversation opening on this copy paints before its read lands.
        #expect(saved.turns.flatMap(\.items).count == 3)
        #expect(saved.snapshot != nil)
        #expect(!saved.cwd.isEmpty)
    }

    @Test func aHeldSessionsCopyFollowsItsFramesWithoutARead() async throws {
        let rig = try Rig()
        rig.session("w1")
        rig.bands.working = [Rig.row("w1", state: "active", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        try await rig.advance(until: "the held session is saved") { await rig.saved("w1") != nil }
        let readsBefore = try rig.reads().count

        rig.stores.receive(.notification(rig.newItem("w1")))
        try await rig.advance(until: "the new item is saved") {
            await rig.saved("w1")?.turns.contains { $0.id == "t_w1_new" } == true
        }
        #expect(try rig.reads().count == readsBefore)
        // A held copy carries no Board mark: the row may be ahead of the frames.
        #expect(await rig.saved("w1")?.boardMark == nil)
    }

    @Test func openingAHeldSessionJoinsItsSubscriptionAndClosingKeepsIt() async throws {
        let rig = try Rig()
        rig.session("w1")
        rig.bands.working = [Rig.row("w1", state: "active", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        #expect(try rig.reads(of: "w1").filter(\.subscribe).count == 1)

        let opened = rig.stores.open("w1")
        #expect(opened.store.model != nil)
        #expect(try rig.reads(of: "w1").count == 1)
        opened.release()
        #expect(rig.wire.calls(to: WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe.name).isEmpty)
        #expect(rig.stores.store(for: "w1") != nil)
    }

    @Test func aSessionLeavingWorkIsSavedReleasedAndReadOnceMore() async throws {
        let rig = try Rig()
        rig.session("w1")
        rig.bands.working = [Rig.row("w1", state: "active", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        try await rig.advance(until: "the held session is saved") { await rig.saved("w1") != nil }
        rig.stores.receive(.notification(rig.newItem("w1")))

        rig.bands.working = []
        rig.bands.idle = [Rig.row("w1", state: "idle", updated: 2)]
        rig.holding = ["w1"]
        let pass = Task { await rig.refresher.refresh(until: nil, holding: true) }
        try await settled("the read after the release is out") {
            guard let last = rig.wire.calls.last, last.method == Rig.read.name else { return false }
            return (try? last.decoded(ThreadReadParams.self).ref) == "w1" && rig.unsubscribed == ["w1"]
                && rig.wire.heldCalls.contains(last.index)
        }

        // Saved from the hold's own frames before the read could bring them.
        #expect(await rig.saved("w1")?.turns.contains { $0.id == "t_w1_new" } == true)
        let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe.name
        let unsubscribed = try #require(rig.wire.calls.firstIndex { $0.method == unsubscribe })
        let lastRead = try #require(rig.wire.calls.lastIndex { $0.method == Rig.read.name })
        #expect(unsubscribed < lastRead)
        try rig.resolve(lastRead)
        let report = await pass.value
        #expect(report.reads == 1)
        #expect(rig.stores.store(for: "w1") == nil)
        #expect(await rig.saved("w1")?.boardMark == ConversationMark(rig.bands.idle[0].summary))
    }

    @Test func holdingASessionAnotherViewAlreadyReadSavesItWithoutARead() async throws {
        let rig = try Rig()
        rig.session("n1")
        let card = rig.stores.open("n1")
        defer { card.release() }
        try await settled("the card's read landed") { card.store.model != nil && !card.store.isReading }
        rig.bands.needsYou = [Rig.row("n1", state: "awaiting", updated: 1, ask: true)]

        _ = await rig.refresher.refresh(until: nil, holding: true)

        let deadline = ContinuousClock.now + .seconds(5)
        while await rig.saved("n1") == nil, ContinuousClock.now < deadline { await Task.yield() }
        #expect(await rig.saved("n1") != nil)
        #expect(try rig.reads(of: "n1").count == 1)
    }

    @Test func subscriptionsAreCappedAndTheRestAreRead() async throws {
        let rig = try Rig()
        let refs = (0..<10).map { "w\($0)" }
        for ref in refs { rig.session(ref) }
        rig.bands.working = refs.enumerated().map { Rig.row($0.element, state: "active", updated: $0.offset) }

        let report = await rig.refresher.refresh(until: nil, holding: true)

        let reads = try rig.reads()
        let newest = Set(refs.suffix(ConversationRefresher.subscriptionLimit))
        #expect(report.subscribed == ConversationRefresher.subscriptionLimit)
        #expect(Set(reads.map(\.ref)) == Set(refs))
        try await settled("only the sessions beyond the cap are released") {
            Set(rig.unsubscribed) == Set(refs).subtracting(newest)
        }
        for ref in newest { #expect(rig.stores.store(for: ref) != nil) }
    }

    @Test func aSessionWaitingOnItsSubagentsIsHeld() async throws {
        let rig = try Rig()
        rig.session("p1")
        rig.bands.waiting = [Rig.waiting("p1", updated: 1)]
        #expect(rig.bands.waiting[0].state == .waiting)

        let report = await rig.refresher.refresh(until: nil, holding: true)

        #expect(report.subscribed == 1)
        #expect(report.reads == 0)
        #expect(rig.stores.store(for: "p1") != nil)
        try await rig.advance(until: "the held session is saved") { await rig.saved("p1") != nil }
        #expect(rig.unsubscribed.isEmpty)
    }

    @Test func sessionsProducingOutputTakeTheCapAheadOfNewerWaitingOnes() async throws {
        let rig = try Rig()
        let waiting = (0..<ConversationRefresher.subscriptionLimit).map { "p\($0)" }
        for ref in waiting + ["w0"] { rig.session(ref) }
        // Every waiting session is newer than the one producing output.
        rig.bands.working = [Rig.row("w0", state: "active", updated: 0)]
        rig.bands.waiting = waiting.enumerated().map { Rig.waiting($0.element, updated: 10 + $0.offset) }

        let report = await rig.refresher.refresh(until: nil, holding: true)

        #expect(report.subscribed == ConversationRefresher.subscriptionLimit)
        #expect(rig.stores.store(for: "w0") != nil)
        // The oldest waiting session is read instead, and the newest keep their holds.
        try await settled("the oldest waiting session's read is released") { rig.unsubscribed == ["p0"] }
        for ref in waiting.dropFirst() { #expect(rig.stores.store(for: ref) != nil) }
        #expect(rig.stores.store(for: "p0") == nil)
    }

    @Test func aHeldWaitingSessionGivesItsHoldToOneThatStartsProducing() async throws {
        let rig = try Rig()
        let waiting = (0..<ConversationRefresher.subscriptionLimit).map { "p\($0)" }
        for ref in waiting + ["w0"] { rig.session(ref) }
        rig.bands.waiting = waiting.enumerated().map { Rig.waiting($0.element, updated: 10 + $0.offset) }
        _ = await rig.refresher.refresh(until: nil, holding: true)
        for ref in waiting { #expect(rig.stores.store(for: ref) != nil) }

        rig.bands.working = [Rig.row("w0", state: "active", updated: 0)]
        _ = await rig.refresher.refresh(until: nil, holding: true)

        #expect(rig.stores.store(for: "w0") != nil)
        // The least recently active waiting session lets go: saved, released,
        // read once more.
        try await settled("the oldest waiting session is released") { rig.unsubscribed.contains("p0") }
        for ref in waiting.dropFirst() { #expect(rig.stores.store(for: ref) != nil) }
        #expect(!rig.unsubscribed.contains("w0"))
    }

    @Test func aHeldSessionKeepsItsHoldWhileANewerOneWaits() async throws {
        let rig = try Rig()
        let refs = (0..<10).map { "w\($0)" }
        for ref in refs { rig.session(ref) }
        rig.bands.working = refs.enumerated().map { Rig.row($0.element, state: "active", updated: $0.offset) }
        _ = await rig.refresher.refresh(until: nil, holding: true)
        let held = Set(refs.suffix(ConversationRefresher.subscriptionLimit))

        rig.bands.working[0] = Rig.row("w0", state: "active", updated: 100)
        _ = await rig.refresher.refresh(until: nil, holding: true)

        // w0 is read again and released; no held session gives up its hold.
        try await settled("w0's refresh is released") { rig.unsubscribed.filter { $0 == "w0" }.count == 2 }
        #expect(held.isDisjoint(with: rig.unsubscribed))
        for ref in held { #expect(rig.stores.store(for: ref) != nil) }
        #expect(rig.stores.store(for: "w0") == nil)
    }

    @Test func aHistoryTheHubKeepsFailingIsNotPolled() async throws {
        let rig = try Rig()
        rig.session("i1")
        rig.failing = ["i1"]
        rig.failure = try hubError(.transcriptHistoryFailed)
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        rig.refresher.resume()
        try await settled("the read failed") { (try? rig.reads(of: "i1").count) == 1 }
        for _ in 0..<60 {
            rig.clock.advance(by: .seconds(1))
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(try rig.reads(of: "i1").count == 1)

        rig.failing = []
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2)]
        rig.refresher.schedulePass()
        try await rig.advance(until: "a moved row is read again and saved") {
            await rig.saved("i1")?.boardMark == ConversationMark(rig.bands.idle[0].summary)
        }
        #expect(try rig.reads(of: "i1").count == 2)
    }

    @Test func openingASessionDuringItsRefreshJoinsThatRead() async throws {
        let rig = try Rig()
        rig.session("i1")
        rig.holding = ["i1"]
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        let pass = Task { await rig.refresher.refresh(until: nil, holding: false) }
        try await settled("the refresh read is out") { rig.wire.heldCalls.count == 1 }

        let view = rig.stores.open("i1")
        defer { view.release() }
        try rig.resolve(0)
        try await settled("the view has the refreshed model") { view.store.model != nil && !view.store.isReading }
        #expect(rig.readCount == 1)
        #expect(await pass.value.refreshed == 1)
        // The view still holds the session, so its subscription stands.
        #expect(rig.unsubscribed.isEmpty)
    }

    @Test func aHeldSessionServedFromTheSavedIndexKeepsItsCopy() async throws {
        let rig = try Rig()
        rig.session("w1", turns: 3)
        rig.bands.idle = [Rig.row("w1", state: "idle", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        let before = try #require(await rig.saved("w1"))

        rig.fallingBack = ["w1"]
        rig.bands.idle = []
        rig.bands.working = [Rig.row("w1", state: "active", updated: 2)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        try await settled("the hold's read landed") { rig.stores.store(for: "w1")?.model != nil }
        for _ in 0..<3 {
            rig.clock.advance(by: .seconds(1))
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(await rig.saved("w1")?.turns == before.turns)
    }

    @Test func aSessionAViewHoldsCostsThePassNothing() async throws {
        let rig = try Rig()
        rig.session("c1")
        let view = rig.stores.open("c1")
        defer { view.release() }
        rig.savingViews = ["c1"]
        try await settled("the view's read landed") { view.store.model != nil && !view.store.isReading }
        rig.bands.idle = [Rig.row("c1", state: "idle", updated: 1)]
        let report = await rig.refresher.refresh(until: nil, holding: true)
        #expect(report.reads == 0)
        #expect(try rig.reads(of: "c1").count == 1)
    }

    @Test func aSessionOnlyACardHoldsIsStillSaved() async throws {
        let rig = try Rig()
        rig.session("f1")
        // A Needs-you card's scope holds the store but never saves a copy.
        let card = rig.stores.open("f1")
        defer { card.release() }
        try await settled("the card's read landed") { card.store.model != nil && !card.store.isReading }
        rig.bands.idle = [Rig.row("f1", state: "idle", updated: 1)]
        let report = await rig.refresher.refresh(until: nil, holding: true)
        #expect(report.refreshed == 1)
        #expect(await rig.saved("f1") != nil)
    }

    @Test func aHeldCopyWhoseWriteFailedIsSavedWhenTheAppLeaves() async throws {
        let rig = try Rig(persistence: FirstManifestWriteFails())
        rig.session("w1")
        rig.bands.working = [Rig.row("w1", state: "active", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        #expect(await rig.saved("w1") == nil)
        await rig.refresher.suspend()
        #expect(await rig.saved("w1") != nil)
    }

    @Test func atMostTwoReadsAreInFlight() async throws {
        let rig = try Rig()
        let refs = (0..<5).map { "i\($0)" }
        for ref in refs { rig.session(ref) }
        rig.holding = Set(refs)
        rig.bands.idle = refs.enumerated().map { Rig.row($0.element, state: "idle", updated: 10 - $0.offset) }
        let pass = Task { await rig.refresher.refresh(until: nil, holding: false) }

        try await settled("two reads are out") { rig.wire.heldCalls.count == 2 }
        for _ in 0..<20 { await Task.yield() }
        #expect(rig.readCount == 2)
        #expect(Set(try rig.reads().map(\.ref)) == ["i0", "i1"])
        try rig.resolve(0)
        try await settled("the next read follows") { rig.readCount == 3 }
        #expect(rig.wire.heldCalls.count == 2)
        // Each read that lands lets exactly one more out.
        for expected in 4...5 {
            let held = try #require(rig.wire.heldCalls.min())
            try rig.resolve(held)
            try await settled("read \(expected) follows") { rig.readCount == expected }
            #expect(rig.wire.heldCalls.count == 2)
        }
        for held in rig.wire.heldCalls.sorted() { try rig.resolve(held) }
        #expect(await pass.value.refreshed == 5)
    }

    @Test func theOpenConversationsReadIsNeverQueuedBehindTheRefresher() async throws {
        let rig = try Rig()
        let refs = (0..<4).map { "i\($0)" }
        for ref in refs + ["c1"] { rig.session(ref) }
        rig.holding = Set(refs + ["c1"])
        rig.bands.idle = refs.enumerated().map { Rig.row($0.element, state: "idle", updated: 10 - $0.offset) }
        let pass = Task { await rig.refresher.refresh(until: nil, holding: false) }
        try await settled("the refresher fills its slots") { rig.wire.heldCalls.count == 2 }

        rig.conversation = rig.stores.open("c1")
        try await settled("the conversation's read goes out at once") { rig.wire.heldCalls.count == 3 }
        try rig.resolve(0)
        for _ in 0..<20 { await Task.yield() }
        // No refresher read starts while the conversation is reading.
        #expect(rig.readCount == 3)
        let conversationRead = try #require(rig.wire.calls.firstIndex {
            (try? $0.decoded(ThreadReadParams.self))?.ref == "c1"
        })
        try rig.resolve(conversationRead)
        try await settled("the conversation's read landed") { rig.conversation?.store.model != nil }
        try await settled("the refresher resumes") { rig.readCount == 4 }
        rig.holding = []
        for held in rig.wire.heldCalls.sorted() { try rig.resolve(held) }
        try await settled("the rest is read") { rig.readCount == 5 && rig.wire.heldCalls.isEmpty }
        #expect(await pass.value.refreshed == 4)
    }

    @Test func aFailedReadKeepsTheCopyAndRetriesAfterTheBackoff() async throws {
        let rig = try Rig()
        rig.session("i1")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        let before = try #require(await rig.saved("i1"))

        rig.failing = ["i1"]
        _ = rig.newItem("i1")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2)]
        rig.refresher.resume()
        try await settled("the read failed") { (try? rig.reads(of: "i1").count) == 2 }
        #expect(await rig.saved("i1") == before)

        rig.refresher.schedulePass()
        for _ in 0..<20 { await Task.yield() }
        // Another trigger inside the backoff reads nothing.
        #expect(try rig.reads(of: "i1").count == 2)
        rig.failing = []
        try await rig.advance(until: "the retry saves the change") {
            await rig.saved("i1")?.turns.contains { $0.id == "t_i1_new" } == true
        }
        #expect(try rig.reads(of: "i1").count == 3)
    }

    @Test func aFallbackAnswerKeepsTheSavedCopyAndIsRetried() async throws {
        let rig = try Rig()
        rig.session("i1", turns: 3)
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        let before = try #require(await rig.saved("i1"))

        rig.fallingBack = ["i1"]
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2)]
        let report = await rig.refresher.refresh(until: nil, holding: true)
        #expect(report.failed == 1)
        #expect(await rig.saved("i1") == before)

        rig.fallingBack = []
        try await rig.advance(until: "the recovered read saves the new mark") {
            _ = await rig.refresher.refresh(until: nil, holding: true)
            return await rig.saved("i1")?.boardMark == ConversationMark(rig.bands.idle[0].summary)
        }
    }

    @Test func leavingTheScreenCancelsReadsInFlight() async throws {
        let rig = try Rig()
        rig.session("i1")
        rig.holding = ["i1"]
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        rig.refresher.resume()
        try await settled("the read is out") { rig.wire.heldCalls.count == 1 }
        await rig.refresher.suspend()
        try rig.resolve(0)
        for _ in 0..<20 { await Task.yield() }
        #expect(await rig.cache.marks(rig.access).isEmpty)
    }

    @Test func aReconnectResubscribesHeldSessionsWithTheirSnapshots() async throws {
        let rig = try Rig()
        rig.session("w1")
        rig.bands.working = [Rig.row("w1", state: "active", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        rig.stores.receive(.connected(generation: 2))
        try await settled("the held session rereads") { (try? rig.reads(of: "w1").count) == 2 }
        let reread = try #require(try rig.reads(of: "w1").last)
        #expect(reread.subscribe)
        #expect(reread.heldSnapshot != nil)
    }

    @Test func anInstanceChangeReplacesTheCopy() async throws {
        let rig = try Rig()
        rig.session("i1", turns: 2, instance: "inst_a")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        _ = await rig.refresher.refresh(until: nil, holding: true)
        #expect(await rig.saved("i1")?.instanceID == "inst_a")

        rig.sessions["i1"] = .init(turns: [Kit.turn("u1", 1, [Kit.item("u1", 0)])], length: 1,
                                   instance: "inst_b", incarnation: "inc_b")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 2)]
        _ = await rig.refresher.refresh(until: nil, holding: true)

        let saved = try #require(await rig.saved("i1"))
        #expect(saved.instanceID == "inst_b")
        #expect(saved.turns.map(\.id) == ["u1"])
    }

    /// A Clear keeps a session's ref, and the Board can still hold the row
    /// from before it.
    @Test(arguments: [true, false])
    func aCopyTakesItsTitleOnlyFromARowOfItsOwnSession(held: Bool) async throws {
        let rig = try Rig()
        rig.session("cleared")
        rig.session("same")
        let shown = Kit.thread([]).sessionId
        let rows = [("cleared", "sess_before"), ("same", shown)].map { ref, session in
            BoardClassifier().row(NavFixture.session(ref, state: held ? "active" : "idle") { row in
                row.sessionId = session
                row.updatedAt = DemoTime.rfc3339(1)
                row.live = true
            })
        }
        if held { rig.bands.working = rows } else { rig.bands.idle = rows }

        _ = await rig.refresher.refresh(until: nil, holding: true)
        try await rig.advance(until: "both sessions are saved") {
            await rig.cache.marks(rig.access).keys.sorted() == ["cleared", "same"]
        }
        #expect(await rig.saved("cleared")?.title.isEmpty == true)
        #expect(await rig.saved("same")?.title == "same")
    }

    @Test func aHubWithoutOutlinesStillRefreshes() async throws {
        let rig = try Rig(outline: false)
        rig.session("i1")
        rig.bands.idle = [Rig.row("i1", state: "idle", updated: 1)]
        let report = await rig.refresher.refresh(until: nil, holding: true)
        #expect(report.refreshed == 1)
        let read = try #require(try rig.reads(of: "i1").first)
        #expect(read.itemsView == TurnItemsView.full.rawValue)
        #expect(read.itemLimit == ThreadStore.itemPageSize)
        #expect(await rig.saved("i1") != nil)
    }

    @Test func theDeadlinePassReturnsInTimeWithWhatItFinishedSaved() async throws {
        let rig = try Rig()
        for ref in ["w1", "i0", "i1", "i2"] { rig.session(ref) }
        rig.holding = ["i1", "i2"]
        rig.bands.working = [Rig.row("w1", state: "active", updated: 4)]
        rig.bands.idle = [Rig.row("i0", state: "idle", updated: 3), Rig.row("i1", state: "idle", updated: 2),
                          Rig.row("i2", state: "idle", updated: 1)]
        let deadline = rig.clock.now() + .seconds(20)
        let pass = Task { await rig.refresher.refresh(until: deadline, holding: false) }
        // Both slow reads out means both fast ones landed and freed their slots.
        try await settled("the slow reads are out") { rig.wire.heldCalls.count == 2 }
        rig.clock.advance(by: .seconds(20))
        let report = await pass.value

        #expect(!report.finished)
        #expect(report.refreshed == 2)
        // The pass holds nothing that could outlive it.
        try await settled("what it read is released") { Set(rig.unsubscribed) == ["i0", "w1"] }
        #expect(rig.stores.store(for: "w1") == nil)
        #expect(Set(await rig.cache.marks(rig.access).keys) == ["i0", "w1"])
    }
}


/// Persistence whose first conversation manifest write fails, as a full disk would.
private final class FirstManifestWriteFails: Persistence {
    private let failed = Mutex(false)
    private let backing = InMemoryPersistence()

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        let fails = key.contains(".manifest.") && failed.withLock { failed in
            defer { failed = true }
            return !failed
        }
        if fails { throw CocoaError(.fileWriteOutOfSpace) }
        try backing.save(value, forKey: key)
    }
    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? { try backing.load(type, forKey: key) }
    func remove(forKey key: String) throws { try backing.remove(forKey: key) }
}
