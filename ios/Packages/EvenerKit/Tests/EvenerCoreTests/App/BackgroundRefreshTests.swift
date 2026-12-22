import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Observation
import Testing
@testable import EvenerCore

/// A background refresh: the app, in the background, connects to each paired
/// hub, takes in one settled Board, posts what changed while it was away,
/// refreshes the saved conversations with plain reads, and closes the
/// connection again, all inside one deadline.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct BackgroundRefreshTests {
    /// Retries the demo's failed session while the app is in front and goes
    /// to the background once it works again. The session asks for an
    /// approval a little later, while the app is away.
    private func retryTheFailedSessionAndLeave(_ harness: AppHarness, _ hub: HubScope) async throws -> String {
        let ref = DemoHub.ref(of: .failed)
        let card = try #require(hub.deck.cards.first { $0.ref == ref })
        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())
        try await settled("the retried session works") { !hub.board.bands.needsYou.contains { $0.ref == ref } }
        await harness.app.sceneChanged(to: .background)
        return ref
    }

    /// Opens the first saved hub in front and waits for its Board, so the
    /// hub's record is seeded.
    private func openInFront(_ harness: AppHarness) async throws -> HubScope {
        await harness.app.start()
        await harness.app.sceneChanged(to: .active)
        let hub = try #require(harness.app.hub)
        try await settled("the Board loads") {
            hub.board.loaded && !hub.board.retained && hub.events.causes != nil
                && hub.deck.cards.map(\.ref) == hub.board.bands.needsYou.map(\.ref)
        }
        return hub
    }

    /// Waits for the session to report the connection the run closed; it
    /// hears of it from its connection a moment after the run returns.
    private func expectClosed(_ session: HubSession) async throws {
        try await settled("the connection is closed") { isSuspended(session) }
    }

    private func isSuspended(_ session: HubSession) -> Bool {
        if case .suspended = session.connectionState { return true }
        return false
    }

    @Test func aNeedThatStartedWhileAwayIsPostedOnceAndTheBadgeFollows() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard], appClock: ManualClock(), notifications: notes)
        let hub = try await openInFront(harness)
        let ref = try await retryTheFailedSessionAndLeave(harness, hub)
        let postedInFront = notes.posted.count
        // While the app is away the session works on and asks.
        harness.clock.advance(by: .seconds(60))

        await harness.app.refreshInBackground()

        let raised = notes.posted.dropFirst(postedInFront)
        #expect(raised.map(\.ref) == [ref])
        #expect(raised.first?.state == .approval)
        #expect(hub.board.bands.needsYou.contains { $0.ref == ref })
        #expect(notes.badges.last == hub.board.bands.needsYou.count)
        // The run leaves no connection open.
        try await expectClosed(hub.session)
        #expect(hub.reach == .paused)

        // A second run right after finds nothing new.
        await harness.app.refreshInBackground()
        #expect(notes.posted.count == postedInFront + 1)
        try await expectClosed(hub.session)
    }

    @Test func nothingChangedRaisesNothing() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard], appClock: ManualClock(), notifications: notes)
        let hub = try await openInFront(harness)
        await harness.app.sceneChanged(to: .background)
        let generation = hub.session.generation

        await harness.app.refreshInBackground()

        // It did read the hub again.
        #expect(hub.session.generation > generation)
        #expect(notes.posted.isEmpty)
        #expect(notes.withdrawn.isEmpty)
        try await expectClosed(hub.session)
    }

    @Test func aCauseResolvedWhileAwayIsWithdrawn() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard], appClock: ManualClock(), notifications: notes)
        let hub = try await openInFront(harness)
        let ref = try await retryTheFailedSessionAndLeave(harness, hub)
        harness.clock.advance(by: .seconds(60))
        await harness.app.refreshInBackground()
        let event = try #require(notes.posted.first { $0.ref == ref })
        #expect(notes.shown.contains(event.id))

        // Someone shuts the session down from another device while the app
        // stays away.
        let saved = harness.saved[0]
        let demo = try #require(harness.demos[saved.id])
        let other = try HubSession(
            hub: saved, client: ClientInfo(name: "another-device", version: "1"), dial: demo.dialer, http: demo.http)
        await other.start()
        _ = try await other.call(.threadShutdown, ThreadShutdownParams(ref: ref))
        await other.close()

        await harness.app.refreshInBackground()
        #expect(notes.withdrawn.contains(event.id))
        #expect(!notes.shown.contains(event.id))
        #expect(notes.posted.filter { $0.id == event.id }.count == 1)
    }

    @Test func theConversationLeftOpenIsNotExemptAndIsNotMarkedSeen() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.busy], appClock: ManualClock(), notifications: notes)
        harness.app.settings.stopAlerts = true
        let hub = try await openInFront(harness)
        // A session working its first turn, which ends while the app is away.
        let ref = "\(DemoValue.localSource):\(DemoWorld.sessionID(title: "Backfill daily rollups for March", in: DemoProjects.orchard))"
        #expect(hub.board.bands.working.contains { $0.ref == ref })
        harness.app.router.open(ref)
        try await settled("its conversation reads") { hub.conversation?.thread.model != nil }
        await harness.app.sceneChanged(to: .background)

        // Each background run reads the hub as it is after another stretch
        // of the demo's time; the session's turn ends in one of them.
        for _ in 0..<60 where !notes.posted.contains(where: { $0.ref == ref }) {
            harness.clock.advance(by: .seconds(2))
            await harness.app.refreshInBackground()
        }

        let stop = try #require(notes.posted.first { $0.ref == ref })
        #expect(stop.kind == .stopped)
        #expect(hub.conversation?.ref == ref)
        // Nothing marked the reply seen: the row is still unread, and the
        // stop stands through another run.
        #expect(hub.board.bands.idle.first { $0.ref == ref }?.unseen == true)
        await harness.app.refreshInBackground()
        #expect(!notes.withdrawn.contains(stop.id))
    }

    @Test func everyPairedHubIsReadAndOnlyTheHubInUseSetsTheBadge() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard, .busy], appClock: ManualClock(), notifications: notes)
        harness.app.settings.stopAlerts = true
        let hub = try await openInFront(harness)
        let other = try #require(harness.saved.first { $0.id != hub.hub.id })
        await harness.app.sceneChanged(to: .background)

        // The first run seeds the other hub's record silently.
        await harness.app.refreshInBackground()
        #expect(!notes.posted.contains { $0.identity.hub == other.id })
        #expect(SessionEventTracker(hub: other.id, persistence: harness.persistence).causes != nil)

        // Its sessions work on while the app is away.
        for _ in 0..<60 where !notes.posted.contains(where: { $0.identity.hub == other.id }) {
            harness.clock.advance(by: .seconds(2))
            await harness.app.refreshInBackground()
        }
        #expect(notes.posted.contains { $0.identity.hub == other.id })
        #expect(notes.badges.last == hub.board.bands.needsYou.count)
        #expect(harness.app.hub === hub)
    }

    @Test func aHubNotInUseIsSavedUnderTheNameItSends() async throws {
        let paired = try ["a.test", "b.test"].map { host in
            try SavedHub(
                name: host, credential: HubCredential(address: "https://\(host)", token: "t"), namedByPerson: false)
        }
        let wires = [paired[0].id: scriptedHub(), paired[1].id: scriptedHub(initialize: initializeAnswer(hubName: "Attic"))]
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: paired),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: InMemoryPersistence(),
            http: RecordingHTTPClient(), client: ClientInfo(name: "evener-ios-tests", version: "1"),
            clock: SystemSessionClock())
        dependencies.connect = { saved, client in
            let wire = try #require(wires[saved.id])
            return try HubSession(hub: saved, client: client, dial: wire.dialer, http: RecordingHTTPClient())
        }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        await app.sceneChanged(to: .background)
        let hub = try #require(app.hub)
        defer { hub.shutDown() }

        let run = Task { await app.refreshInBackground() }
        try await settled("the other hub's name is saved") {
            app.hubs.hubs.first { $0.id == paired[1].id }?.name == "Attic"
        }
        // Neither hub answers its Board, so the run is still waiting on them.
        run.cancel()
        await run.value
        #expect(app.hub === hub)
        #expect(hub.hub.id == paired[0].id)
    }

    @Test func anUnreachableHubCostsNoMoreThanItsBoundAndRaisesNothing() async throws {
        let clock = ManualClock()
        let notes = RecordingNotifications()
        struct NoAnswer: Error {}
        let harness = try AppHarness(saved: [.standard], appClock: clock, notifications: notes) { hub, client in
            try HubSession(hub: hub, client: client, dial: { throw NoAnswer() }, http: RecordingHTTPClient(), clock: clock)
        }
        await harness.app.start()
        await harness.app.sceneChanged(to: .background)
        let hub = try #require(harness.app.hub)

        let bound = clock.now() + AppModel.backgroundSettleBound
        let run = Task { await harness.app.refreshInBackground() }
        let ended = RunEnded(run)
        try await settled("the run waits for the hub until its bound") { clock.hasSleeper(until: bound) }
        #expect(!ended.value)
        clock.advance(by: AppModel.backgroundSettleBound)
        try await settled("the run ends at the bound") { ended.value }
        #expect(notes.posted.isEmpty)
        try await expectClosed(hub.session)
    }

    /// A hub that answers everything but conversation reads, so a background
    /// run's refresh is still reading when its deadline or its expiry comes.
    /// Nothing on it waits for the person, so no card reads a conversation:
    /// every read it holds is the refresh's.
    private func harnessWithHeldConversationReads(
        _ clock: ManualClock, _ notes: RecordingNotifications, hubs: Int = 1
    ) throws -> (AppHarness, DemoHub) {
        let demo = DemoHub(scenario: .idle, holdingConversationReads: true)
        let harness = try AppHarness(
            saved: Array(repeating: .idle, count: hubs), appClock: clock, notifications: notes
        ) { hub, client in
            try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http, clock: clock)
        }
        return (harness, demo)
    }

    /// Starts a background run and returns once its conversation refresh
    /// has a read waiting on the hub over the run's own connection.
    private func runUntilTheRefreshReads(_ harness: AppHarness, _ demo: DemoHub) async throws -> Task<Void, Never> {
        let before = await demo.heldConversationReads
        let run = Task { await harness.app.refreshInBackground() }
        let deadline = ContinuousClock.now + .seconds(30)
        while await demo.heldConversationReads <= before {
            guard ContinuousClock.now < deadline else {
                Issue.record("the run's refresh read nothing")
                throw NeverSettled()
            }
            try await Task.sleep(for: .milliseconds(5))
        }
        return run
    }

    private func expectConsistentSavedState(_ harness: AppHarness, _ hub: HubScope) async throws {
        let saved = SessionEventTracker(hub: hub.hub.id, persistence: harness.persistence)
        #expect(saved.causes == hub.events.causes)
        try await expectClosed(hub.session)
    }

    @Test func theDeadlineStopsARefreshCleanly() async throws {
        let clock = ManualClock()
        let notes = RecordingNotifications()
        let (harness, demo) = try harnessWithHeldConversationReads(clock, notes)
        let hub = try await openInFront(harness)
        await harness.app.sceneChanged(to: .background)
        let copies = await hub.savedConversations()

        let run = try await runUntilTheRefreshReads(harness, demo)
        let ended = RunEnded(run)
        clock.advance(by: AppModel.backgroundRefreshBudget)
        try await settled("the run ends at its deadline") { ended.value }
        // Reads the deadline cut off leave the saved copies as they were.
        #expect(await hub.savedConversations() == copies)
        try await expectConsistentSavedState(harness, hub)
    }

    @Test func expiryEndsTheRunPromptly() async throws {
        let clock = ManualClock()
        let notes = RecordingNotifications()
        let (harness, demo) = try harnessWithHeldConversationReads(clock, notes)
        let hub = try await openInFront(harness)
        await harness.app.sceneChanged(to: .background)
        let copies = await hub.savedConversations()

        let run = try await runUntilTheRefreshReads(harness, demo)
        let ended = RunEnded(run)
        run.cancel()
        // It ends without the test moving the clock.
        try await settled("the expired run ends") { ended.value }
        #expect(await hub.savedConversations() == copies)
        try await expectConsistentSavedState(harness, hub)
    }

    @Test func comingToTheFrontEndsTheRunAndKeepsTheHubInUseConnected() async throws {
        let clock = ManualClock()
        let notes = RecordingNotifications()
        let (harness, demo) = try harnessWithHeldConversationReads(clock, notes, hubs: 2)
        let hub = try await openInFront(harness)
        await harness.app.sceneChanged(to: .background)
        let run = try await runUntilTheRefreshReads(harness, demo)
        let ended = RunEnded(run)

        await harness.app.sceneChanged(to: .active)
        // The other hub's refresh ends too, without the test moving the clock.
        try await settled("the run ends") { ended.value }
        try await settled("the hub in use is connected") { hub.reach == .connected }
        #expect(harness.app.hub === hub)
    }

    @Test func anAppLaunchedInTheBackgroundConnectsOnlyForTheRun() async throws {
        let first = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard], appClock: ManualClock(), notifications: first)
        let hub = try await openInFront(harness)
        _ = try await retryTheFailedSessionAndLeave(harness, hub)
        hub.shutDown()
        harness.clock.advance(by: .seconds(60))

        // iOS launches the app for a refresh with no scene at all.
        let notes = RecordingNotifications()
        let app = harness.relaunched(notifications: notes, inBackground: true)
        await app.start()
        let relaunched = try #require(app.hub)
        try await settled("the hub scope starts") { relaunched.reach == .paused }
        #expect(isSuspended(relaunched.session))

        await app.refreshInBackground()
        #expect(notes.posted.map(\.ref) == [DemoHub.ref(of: .failed)])
        #expect(notes.badges.last == relaunched.board.bands.needsYou.count)
        try await expectClosed(relaunched.session)
    }

    /// An app on a scripted hub, opened in front with `asking` in Needs you,
    /// then sent to the background, and a background run that has connected
    /// and been answered every Board read but Needs you. Conversation reads
    /// fail at once, so refreshing them never holds the run open.
    private func runOnAScriptedHub(
        _ notes: RecordingNotifications, asking: [NavigationSessionSummary] = [], leavingOpen open: String? = nil
    ) async throws -> (wire: BoardHarness, hub: HubScope, persistence: InMemoryPersistence,
                       run: Task<Void, Never>) {
        // With a conversation left open, its reads wait for the test, and the
        // connection's own sleepers (its heartbeat sleeps as long as a whole
        // run may) stay off the clock the test reads.
        let wire = try BoardHarness(
            results: open == nil
                ? [WireMethod.threadRead.name: "{}", WireMethod.evenerThreadHistoryRead.name: "{}"] : [:],
            connectionClock: open == nil ? nil : ContinuousConnectionClock())
        let persistence = InMemoryPersistence()
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [wire.session.hub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: persistence,
            http: RecordingHTTPClient(), client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: wire.clock)
        dependencies.connect = { _, _ in wire.session }
        dependencies.notifications = notes
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let hub = try #require(app.hub)
        try await wire.connect()
        await wire.answerBoot(needsYou: asking)
        try await settled("the hub's record is seeded") { hub.events.causes?.count == asking.count }
        if let open {
            app.router.open(open)
            try await settled("the conversation opens") { hub.conversation != nil }
            let conversation = try #require(hub.conversation)
            conversation.beganReading()
        }
        await app.sceneChanged(to: .background)

        let run = Task { await app.refreshInBackground() }
        try await wire.takeConnection()
        let pins = NavigationResourceKey.pinCatalog(offset: 0, limit: NavigationResourceKey.catalogLimit)
        wire.reply(await wire.read(liveKey), NavFixture.response(liveKey, sessions: []))
        wire.reply(await wire.read(pins), NavFixture.response(pins, pinSections: []))
        wire.reply(await wire.read(.manifest), NavFixture.manifestResponse())
        return (wire, hub, persistence, run)
    }

    private let liveKey = NavigationResourceKey.section(.live, offset: 0, limit: NavigationResourceKey.sectionLimit)
    private let needsYouKey = NavigationResourceKey.section(
        .needsYou, offset: 0, limit: NavigationResourceKey.sectionLimit)
    private var secondNeedsYouPage: NavigationResourceKey { needsYouKey.at(offset: NavigationResourceKey.sectionLimit) }

    private func asking(_ count: Int) -> [NavigationSessionSummary] {
        (0..<count).map { index in
            NavFixture.session("local:asking\(index)", state: "awaiting") { $0.askPending = true }
        }
    }

    @Test func aNeedOnALaterNeedsYouPageIsReadBeforeTheRunCloses() async throws {
        let notes = RecordingNotifications()
        let (wire, hub, _, run) = try await runOnAScriptedHub(notes)
        // While the app is away more sessions ask than one page holds.
        let asking = asking(51)
        wire.reply(
            await wire.read(needsYouKey),
            NavFixture.response(needsYouKey, sessions: Array(asking.prefix(50)), remaining: 1))
        let second = await wire.read(secondNeedsYouPage)
        try await settled("the first page is on the Board") { hub.board.bands.needsYou.count == 50 }
        wire.reply(second, NavFixture.response(secondNeedsYouPage, sessions: [asking[50]]))
        await run.value

        #expect(Set(notes.posted.map(\.ref)) == Set(asking.map(\.ref)))
        #expect(notes.badges.last == asking.count)
        try await expectClosed(hub.session)
    }

    @Test func aNeedsYouWalkThatCannotFinishKeepsTheSavedRecord() async throws {
        let notes = RecordingNotifications()
        let earlier = asking(1)
        let (wire, hub, persistence, run) = try await runOnAScriptedHub(notes, asking: earlier)
        let recorded = hub.events.causes
        // The session that asked earlier now sits on a page that cannot be
        // read.
        let others = (1...50).map { index in
            NavFixture.session("local:other\(index)", state: "awaiting") { $0.askPending = true }
        }
        wire.reply(await wire.read(needsYouKey), NavFixture.response(needsYouKey, sessions: others, remaining: 1))
        wire.fail(await wire.read(secondNeedsYouPage))
        try await settled("the run waits for the Board until its bound") {
            wire.clock.hasSleeper(until: AppModel.backgroundSettleBound)
        }
        wire.clock.advance(by: AppModel.backgroundSettleBound)
        await run.value

        #expect(SessionEventTracker(hub: hub.hub.id, persistence: persistence).causes == recorded)
        #expect(notes.posted.isEmpty)
        #expect(notes.withdrawn.isEmpty)
        try await expectClosed(hub.session)
    }

    /// A run with a conversation left open whose read is still on the wire,
    /// and with the Board in: nothing but that read is left to wait for.
    private func runWaitingOnTheOpenConversation() async throws
        -> (wire: BoardHarness, hub: HubScope, run: Task<Void, Never>, ended: RunEnded, held: SentFrame?) {
        let notes = RecordingNotifications()
        let (wire, hub, _, run) = try await runOnAScriptedHub(notes, leavingOpen: Kit.ref)
        let held = await wire.next(WireMethod.evenerThreadHistoryRead.name)
        let ended = RunEnded(run)
        wire.reply(await wire.read(needsYouKey), NavFixture.response(needsYouKey, sessions: []))
        let deadline = wire.clock.now() + AppModel.backgroundRefreshBudget
        // A run held only until the Board's cutoff still gets this far, so
        // that the test using it fails at its own expectations.
        let cutoff = wire.clock.now() + AppModel.backgroundSettleBound
        try await settled("the run waits or ends") {
            ended.value || wire.clock.hasSleeper(until: deadline)
                || hub.board.needsYouWalked && !hub.board.retained && wire.clock.hasSleeper(until: cutoff)
        }
        // The refresher sleeps until the same deadline for as long as its
        // pass lasts: only a sleeper left once the pass is over is the wait.
        await settle()
        #expect(wire.clock.hasSleeper(until: deadline))
        #expect(!ended.value)
        return (wire, hub, run, ended, held)
    }

    @Test func aRunWaitsForTheReadOfTheConversationLeftOpen() async throws {
        let (wire, hub, run, _, held) = try await runWaitingOnTheOpenConversation()
        let conversation = try #require(hub.conversation)
        #expect(conversation.thread.model == nil)
        let answer = Kit.read([Kit.turn("turn_1", 1, [Kit.item("turn_1", 0)])])
        wire.reply(held, answer)
        // The new connection may owe the store one more read, which the run
        // waits for too.
        let rereads = Task {
            while let next = await wire.next(WireMethod.evenerThreadHistoryRead.name) { wire.reply(next, answer) }
        }
        await run.value
        rereads.cancel()
        // A connection closed first would have failed the read instead.
        #expect(conversation.thread.model != nil)
        try await expectClosed(hub.session)
    }

    @Test func aRunWaitsForTheRetryOfAFailedReadOfTheConversationLeftOpen() async throws {
        let (wire, hub, run, ended, held) = try await runWaitingOnTheOpenConversation()
        let conversation = try #require(hub.conversation)
        var delay = RetryBackoff.delay(afterFailures: 1)
        wire.fail(held)
        try await settled("a retry is scheduled") { wire.clock.hasSleeper(until: wire.clock.now() + delay) }
        await settle()
        // The new connection may owe the store one more read, sent at once:
        // fail that too, so only a retry is left.
        if conversation.thread.isReading {
            delay = RetryBackoff.delay(afterFailures: 2)
            wire.fail(await wire.next(WireMethod.evenerThreadHistoryRead.name))
            try await settled("a retry is scheduled") { wire.clock.hasSleeper(until: wire.clock.now() + delay) }
            await settle()
        }
        #expect(!conversation.thread.isReading)
        #expect(!ended.value)

        wire.clock.advance(by: delay)
        let answer = Kit.read([Kit.turn("turn_1", 1, [Kit.item("turn_1", 0)])])
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name), answer)
        await run.value
        #expect(conversation.thread.model != nil)
        try await expectClosed(hub.session)
    }

    @Test func aReadThatNeverAnswersHoldsTheRunOnlyUntilItsDeadline() async throws {
        let (wire, hub, _, ended, _) = try await runWaitingOnTheOpenConversation()
        // The wait is the run's, not the shorter one for the Board.
        wire.clock.advance(by: AppModel.backgroundSettleBound)
        await settle()
        #expect(!ended.value)
        #expect(!isSuspended(hub.session))
        wire.clock.advance(by: AppModel.backgroundRefreshBudget - AppModel.backgroundSettleBound)
        try await settled("the run ends at its deadline") { ended.value }
        try await expectClosed(hub.session)
    }

    @Test func aHubUpdatedWhileAwayIsTriedAgainByTheRun() async throws {
        let updated = Mutex(false)
        // A hub that answers the handshake with another protocol until it
        // is updated, and with this app's own from then on.
        let scripted = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, frame.method == WireMethod.initialize.name else {
                return []
            }
            let version = updated.withLock { $0 } ? WireProtocol.version : "\(WireProtocol.version)-older"
            let answer = try! JSONEncoder().encode(InitializeResponse(protocolVersion: version))
            return [#"{"id":\#(id),"result":\#(String(decoding: answer, as: UTF8.self))}"#]
        })
        let clock = ManualClock()
        let harness = try AppHarness(
            saved: [.empty], appClock: clock,
            connect: { hub, client in
                try HubSession(hub: hub, client: client, dial: scripted.dialer, http: RecordingHTTPClient(), clock: clock)
            })
        await harness.app.start()
        let outdated = try #require(harness.app.hub)
        try await settled("the hub is found to need an update") { outdated.reach == .hubNeedsUpdate }
        await harness.app.sceneChanged(to: .background)
        updated.withLock { $0 = true }

        let bound = clock.now() + AppModel.backgroundSettleBound
        let run = Task { await harness.app.refreshInBackground() }
        // The updated hub answers the handshake; its Board never comes.
        try await settled("the run waits for the Board until its bound") { clock.hasSleeper(until: bound) }
        clock.advance(by: AppModel.backgroundSettleBound)
        await run.value

        let hub = try #require(harness.app.hub)
        #expect(hub !== outdated)
        #expect(hub.reach == .paused)
        try await expectClosed(hub.session)
    }

    @Test func aRunInFrontDoesNothing() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard], appClock: ManualClock(), notifications: notes)
        let hub = try await openInFront(harness)
        let generation = hub.session.generation

        await harness.app.refreshInBackground()

        #expect(hub.session.generation == generation)
        #expect(hub.reach == .connected)
    }
}

/// Whether a background run has returned, observable so a test can wait on it.
@MainActor
@Observable
private final class RunEnded {
    private(set) var value = false

    init(_ run: Task<Void, Never>) {
        Task { [weak self] in
            await run.value
            self?.value = true
        }
    }
}
