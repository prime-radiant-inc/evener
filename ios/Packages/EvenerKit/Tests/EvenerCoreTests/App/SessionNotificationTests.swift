import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// The system's notifications as the app model asks for them: the one
/// boundary the notification tests fake. Like the system, it shows what was
/// posted until it is withdrawn.
@MainActor
final class RecordingNotifications: SessionNotifications {
    var opened: (@MainActor (SessionEventTarget) -> Void)?
    /// What the system says, and what the prompt answers when asked.
    var answer: NotificationPermission
    private(set) var current: NotificationPermission
    private(set) var prompts = 0
    private(set) var posted: [SessionEvent] = []
    private(set) var withdrawn: [String] = []
    private(set) var badges: [Int] = []
    /// What is on show, including what an earlier launch left there.
    var shown: [String] = []

    init(_ permission: NotificationPermission = .allowed, answer: NotificationPermission = .allowed) {
        current = permission
        self.answer = answer
    }

    func permission() async -> NotificationPermission { current }

    func requestPermission() async -> NotificationPermission {
        if current == .undetermined {
            prompts += 1
            current = answer
        }
        return current
    }

    func post(_ event: SessionEvent) {
        posted.append(event)
        shown.append(event.id)
    }

    func withdraw(_ ids: [String]) {
        withdrawn += ids
        shown.removeAll { ids.contains($0) }
    }

    func delivered() async -> [String] { shown }

    func setBadge(_ count: Int) { badges.append(count) }

    func flush() async {}

    func posted(_ kind: SessionEventKind) -> [SessionEvent] { posted.filter { $0.kind == kind } }
}

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct SessionNotificationTests {
    // The demo's failed session, once retried, works for a while and then
    // asks for an approval: a session that newly needs the person.
    private func retryTheFailedSession(_ harness: AppHarness, _ hub: HubScope) async throws -> String {
        let ref = DemoHub.ref(of: .failed)
        let card = try #require(hub.deck.cards.first { $0.ref == ref })
        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())
        try await harness.advancing(until: "the session asks for approval") {
            hub.deck.cards.contains { $0.ref == ref && $0.row.state == .approval }
        }
        return ref
    }

    @Test(arguments: [SceneActivity.active, .inactive])
    func aNewNeedIsAlertedOnceAndWithdrawnWhenItIsMet(_ activity: SceneActivity) async throws {
        let notes = RecordingNotifications()
        let (harness, hub) = try await AppHarness.exploring(notifications: notes)
        await harness.app.sceneChanged(to: activity)
        // Another session is on screen, so the banner may show.
        harness.app.router.open(DemoHub.ref(of: .long))

        let ref = try await retryTheFailedSession(harness, hub)
        if activity == .active {
            // The banner is the alert while the app is in front.
            try await settled("the banner shows") { harness.app.alert?.ref == ref }
            #expect(notes.posted.isEmpty)
            return
        }
        try await settled("the approval is posted") { !notes.posted.isEmpty }
        // The questions, approvals and failure the Board held when the app
        // first read it raise nothing.
        #expect(notes.posted.map(\.ref) == [ref])
        let event = try #require(notes.posted.first)
        #expect(event.kind == .needsYou)
        #expect(event.state == .approval)
        #expect(event.target == SessionEventTarget(hub: hub.hub.id, ref: ref, approval: true))
        #expect(event.detail != nil)
        #expect(harness.app.alert == nil)

        // More reads of the same request post nothing more: the Board
        // moves on with the demo's other sessions while the request stands.
        let bands = hub.board.bands
        try await harness.advancing(until: "the Board reads the hub again") { hub.board.bands != bands }
        #expect(hub.board.bands.needsYou.contains { $0.ref == ref && $0.state == .approval })
        #expect(notes.posted.count == 1)

        let handle = hub.open(ref)
        defer { handle.release() }
        let approvals = handle.scope.approvals
        try await settled("the approval is actionable") { !approvals.pending.isEmpty }
        await approvals.resolve(try #require(approvals.pending.first), approve: true)
        try await settled("the notification is withdrawn") { notes.withdrawn.contains(event.id) }
        #expect(notes.shown.isEmpty)
    }

    /// The busy demo's sessions end turns (stops), one turn fails and one
    /// asks a question while the app runs.
    @Test(arguments: [nil, SessionEventKind.needsYou, .failed, .stopped])
    func eachSettingGatesItsKind(_ off: SessionEventKind?) async throws {
        let notes = RecordingNotifications()
        let (harness, hub) = try await AppHarness.exploring(.busy, notifications: notes)
        let settings = harness.app.settings
        settings.stopAlerts = true
        switch off {
        case .needsYou: settings.needsYouAlerts = false
        case .failed: settings.failureAlerts = false
        case .stopped: settings.stopAlerts = false
        case nil: break
        }
        await harness.app.sceneChanged(to: .inactive)
        let wanted = SessionEventKind.allCases.filter { $0 != off }
        // Every kind happens, the one turned off too. A stop lasts only until
        // its session's next turn, so kinds are gathered as they are raised.
        // The bound is the demo's own time, ten minutes of it, not the
        // wall clock: a loaded run takes longer but the demo still gets there.
        var raised: Set<SessionEventKind> = []
        func done() -> Bool {
            raised.formUnion((hub.events.causes ?? [:]).values.filter(\.active).map(\.kind))
            return raised == Set(SessionEventKind.allCases) && wanted.allSatisfy { !notes.posted($0).isEmpty }
        }
        for _ in 0..<300 where !done() {
            harness.clock.advance(by: .seconds(2))
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(done(), "every kind is raised, and every wanted kind posted")
        if let off { #expect(notes.posted(off).isEmpty) }
        // Each cause is posted once.
        #expect(Set(notes.posted.map(\.id)).count == notes.posted.count)
        #expect(notes.posted(.failed).allSatisfy { $0.state == .failed && $0.detail != nil })
        #expect(notes.posted(.needsYou).allSatisfy { $0.state == .question && $0.detail != nil })
    }

    @Test func aStopEndsWhenThePersonReadsTheReply() async throws {
        let notes = RecordingNotifications()
        let (harness, hub) = try await AppHarness.exploring(.busy, notifications: notes)
        harness.app.settings.stopAlerts = true
        await harness.app.sceneChanged(to: .inactive)
        try await harness.advancing(until: "a stop is posted") { !notes.posted(.stopped).isEmpty }
        let stop = try #require(notes.posted(.stopped).first)
        #expect(hub.board.bands.idle.contains { $0.ref == stop.ref && $0.unseen })

        harness.app.router.open(stop.ref)
        try await settled("the stop is withdrawn") { notes.withdrawn.contains(stop.id) }
        harness.app.router.closeConversation()
        #expect(notes.posted.filter { $0.id == stop.id }.count == 1)
    }

    @Test func aCauseNotifiesOnceAcrossARelaunchAndAGapIsCaughtUp() async throws {
        let first = RecordingNotifications()
        let harness = try AppHarness(saved: [.busy], notifications: first)
        harness.app.settings.stopAlerts = true
        await harness.app.start()
        await harness.app.sceneChanged(to: .inactive)
        let hub = try #require(harness.app.hub)
        try await settled("the Board loads") { hub.board.loaded && hub.deck.cards.count == hub.board.bands.needsYou.count }
        let ref = try await retryTheFailedSession(harness, hub)
        try await settled("the approval is posted") { first.posted.contains { $0.ref == ref } }
        let before = Set(first.posted.map(\.id))
        hub.shutDown()

        // While the app is gone, the busy hub's sessions stop, fail and ask.
        // Each step gives the hub a moment to take it in, as `advancing` does.
        for _ in 0..<40 {
            harness.clock.advance(by: .seconds(2))
            try await Task.sleep(for: .milliseconds(10))
        }

        let second = RecordingNotifications()
        second.shown = first.shown
        let app = harness.relaunched(notifications: second)
        await app.sceneChanged(to: .inactive)
        await app.start()
        let again = try #require(app.hub)
        try await settled("the Board reads the hub") { again.board.loaded && !again.board.retained }
        try await harness.advancing(until: "what changed is posted") { !second.posted.isEmpty }
        #expect(!second.posted.contains { $0.ref == ref })
        #expect(second.posted.allSatisfy { !before.contains($0.id) })
    }

    @Test func pairingAgainKeepsTheHubsHistoryBoardAndNotificationsUntilItIsRemoved() async throws {
        struct Offline: Error {}
        @MainActor final class Reachable { var demo: DemoHub? }
        let notes = RecordingNotifications()
        let reachable = Reachable()
        // Only the first credential connects, so what the hub shows after
        // pairing again can only have come from the phone.
        let harness = try AppHarness(saved: [.standard], notifications: notes, connect: { hub, client in
            let demo = hub.token == DemoHub.token ? reachable.demo : nil
            return try HubSession(hub: hub, client: client, dial: {
                guard let demo else { throw Offline() }
                return try await demo.dialer()
            }, http: RecordingHTTPClient())
        })
        let app = harness.app
        let paired = harness.saved[0]
        reachable.demo = harness.demos[paired.id]
        await app.start()
        await app.sceneChanged(to: .inactive)
        let hub = try #require(app.hub)
        try await settled("the Board loads") { hub.board.loaded && hub.deck.cards.count == hub.board.bands.needsYou.count }
        let asked = try await retryTheFailedSession(harness, hub)
        try await settled("the approval is posted") { notes.posted.contains { $0.ref == asked } }
        let ref = DemoHub.ref(of: .long)
        app.router.open(ref)
        let conversation = try #require(hub.conversation)
        try await settled("recorded history arrived") { conversation.transcript.loaded && !conversation.transcript.rows.isEmpty }
        let shown = notes.shown
        try #require(!shown.isEmpty)

        let added = try await app.hubs.add(HubCredential(address: paired.origin.serialized, token: "new"))
        #expect(added.hub.id == paired.id)
        try await settled("the new pairing is in use") { app.hub?.hub.token == "new" }
        let again = try #require(app.hub)
        #expect(await again.savedConversations().map(\.ref).contains(ref))
        #expect(!again.board.bands.needsYou.isEmpty)
        app.router.open(ref)
        let offline = try #require(again.conversation)
        try await settled("the saved passage is readable") { !offline.transcript.rows.isEmpty }
        #expect(offline.transcript.showingSavedHistory)
        // Coming to the screen withdraws whatever is no longer known.
        await app.sceneChanged(to: .active)
        #expect(again.events.active.isSuperset(of: shown))
        #expect(notes.shown == shown)

        try await app.hubs.remove(paired.id)
        #expect(await again.savedConversations().isEmpty)
        #expect(SessionEventTracker(hub: paired.id, persistence: harness.persistence).causes == nil)
        #expect(BoardStore(session: again.session, persistence: harness.persistence).bands.needsYou.isEmpty)
        try await settled("the hub's notifications are withdrawn") { notes.shown.isEmpty }
    }

    @Test func theBadgeCountsTheSessionsThatNeedThePerson() async throws {
        let notes = RecordingNotifications()
        let (harness, hub) = try await AppHarness.exploring(notifications: notes)
        let before = hub.board.bands.needsYou.count
        #expect(before > 0)
        try await settled("the badge is set") { notes.badges.last == before }

        let ref = DemoHub.ref(of: .failed)
        let card = try #require(hub.deck.cards.first { $0.ref == ref })
        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())
        try await settled("the retried session leaves Needs you") {
            !hub.board.bands.needsYou.contains { $0.ref == ref }
        }
        try await settled("the badge follows") { notes.badges.last == before - 1 }

        await harness.app.sceneChanged(to: .background)
        #expect(notes.badges.last == before - 1)
        harness.app.leaveDemo()
        #expect(notes.badges.last == 0)
    }

    @Test func openingANotificationOpensItsSessionOnItsHub() async throws {
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard, .standard], notifications: notes)
        let first = harness.saved[0].id
        let second = harness.saved[1].id
        let question = DemoHub.ref(of: .question)
        let approval = DemoHub.ref(of: .approval)
        // Opened before the app has started, as a tap that launches it.
        notes.opened?(SessionEventTarget(hub: first, ref: question, approval: false))
        await harness.app.start()
        try await settled("the question opens on its hub") {
            harness.app.hub?.hub.id == first && harness.app.router.selectedSession == question
        }
        #expect(harness.app.router.pendingApprovalReveal == nil)

        harness.app.router.present(.settings)
        notes.opened?(SessionEventTarget(hub: second, ref: approval, approval: true))
        try await settled("the approval opens on the other hub") {
            harness.app.hub?.hub.id == second && harness.app.router.selectedSession == approval
        }
        #expect(harness.app.router.pendingApprovalReveal == approval)
        #expect(harness.app.router.sheet == nil)

        // The session already selected, with a document pushed over it,
        // shows its conversation.
        let hub = try #require(harness.app.hub)
        try await settled("the conversation reads") { hub.conversation?.thread.model != nil }
        let model = try #require(hub.conversation?.thread.model)
        harness.app.router.push(.document(try #require(WorkingFile(path: "README.md", model: model))))
        notes.opened?(SessionEventTarget(hub: second, ref: approval, approval: false))
        #expect(harness.app.router.path.isEmpty)
        #expect(harness.app.router.visibleConversation == approval)

        // A hub that is no longer paired opens nothing.
        notes.opened?(SessionEventTarget(hub: UUID(), ref: question, approval: false))
        #expect(harness.app.hub?.hub.id == second)
        #expect(harness.app.router.selectedSession == approval)
    }

    @Test func aNotificationWhoseHubCannotConnectIsNotOpenedLater() async throws {
        let reachable = Mutex(false)
        let demo = DemoHub(scenario: .standard)
        struct Unreachable: Error {}
        let notes = RecordingNotifications()
        let harness = try AppHarness(saved: [.standard, .standard], notifications: notes) { hub, client in
            if hub.name == "Hub 2", !reachable.withLock({ $0 }) { throw Unreachable() }
            return try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http)
        }
        await harness.app.start()
        try await settled("the first hub connects") { harness.app.hub?.hub.id == harness.saved[0].id }
        notes.opened?(SessionEventTarget(hub: harness.saved[1].id, ref: DemoHub.ref(of: .question), approval: false))
        try await settled("the second hub is tried and cannot connect") {
            harness.app.hubs.activeHub?.id == harness.saved[1].id && harness.app.hub == nil
        }

        // Reached later by the person's own choice, it opens on the Board.
        reachable.withLock { $0 = true }
        harness.app.hubs.activate(harness.saved[0].id)
        try await settled("back on the first hub") { harness.app.hub?.hub.id == harness.saved[0].id }
        harness.app.hubs.activate(harness.saved[1].id)
        try await settled("the second hub connects") { harness.app.hub?.hub.id == harness.saved[1].id }
        #expect(harness.app.router.selectedSession == nil)
    }

    /// A request can stand in Needs you alone (an age-archived session),
    /// and Live can land first: the hub's first read is both.
    @Test func aHubsFirstReadIncludesNeedsYouEvenWhenLiveLandsFirst() async throws {
        let wire = try BoardHarness()
        let storage = InMemoryPersistence()
        let scope = HubScope(
            hub: try savedHub(), isDemo: false, session: wire.session, persistence: storage,
            settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        defer { scope.shutDown() }
        var raised: [SessionEvent] = []
        var settledBoards = 0
        scope.eventsChanged = { changes, _ in
            raised += changes.raised
            settledBoards += 1
        }
        await scope.start()
        try await wire.connect()
        let liveKey = NavigationResourceKey.section(.live, offset: 0, limit: 50)
        let needsYouKey = NavigationResourceKey.section(.needsYou, offset: 0, limit: 50)
        wire.reply(await wire.read(liveKey), NavFixture.response(liveKey, sessions: []))
        try await settled("Live has landed") { scope.board.loaded }
        func question(_ ref: String) -> NavigationSessionSummary {
            NavFixture.session(ref, state: "awaiting") {
                $0.live = true
                $0.askPending = true
                $0.turnEndedAt = "2026-12-01T10:00:00.000Z"
            }
        }
        // Needs you comes in two pages, a request on each.
        wire.reply(await wire.read(needsYouKey),
                   NavFixture.response(needsYouKey, sessions: [question("local:first")], remaining: 1))
        let secondPage = NavigationResourceKey.section(.needsYou, offset: 1, limit: 50)
        wire.reply(await wire.read(secondPage), NavFixture.response(secondPage, sessions: [question("local:second")]))
        try await settled("both requests are on the Board") {
            scope.board.bands.needsYou.count == 2 && settledBoards > 0
        }
        #expect(raised.isEmpty)
        await wire.close()
    }

    @Test func comingToTheScreenWithdrawsNotificationsWhoseCauseEnded() async throws {
        let notes = RecordingNotifications()
        let (harness, hub) = try await AppHarness.exploring(notifications: notes)
        await harness.app.sceneChanged(to: .inactive)
        let ref = try await retryTheFailedSession(harness, hub)
        try await settled("the approval is posted") { notes.posted.contains { $0.ref == ref } }
        let live = try #require(notes.posted.first).id
        let ended = SessionEventID(hub: hub.hub.id, ref: DemoHub.ref(of: .question), cause: "question@earlier").string
        let unpaired = SessionEventID(hub: UUID(), ref: ref, cause: "failed@earlier").string
        notes.shown += [ended, unpaired]

        await harness.app.sceneChanged(to: .active)
        try await settled("the ended causes are withdrawn") { notes.shown == [live] }
    }

    @Test func permissionIsAskedForOnlyWhenThePersonAsks() async throws {
        let notes = RecordingNotifications(.undetermined)
        let (harness, hub) = try await AppHarness.exploring(notifications: notes)
        let app = harness.app
        try await settled("the permission is read") { app.notificationPermission == .undetermined }
        #expect(notes.prompts == 0)
        // A session needs the person, so the Board offers notifications.
        #expect(!hub.deck.cards.isEmpty)
        #expect(app.offersNotifications)

        // Turning a notification off asks nothing; turning one on asks.
        app.setNotifies(.needsYou, false)
        #expect(notes.prompts == 0)
        app.setNotifies(.needsYou, true)
        try await settled("the person is asked") { app.notificationPermission == .allowed }
        #expect(notes.prompts == 1)
        #expect(!app.offersNotifications)
        app.setNotifies(.stopped, true)
        #expect(notes.prompts == 1)
    }

    @Test func theBoardsOfferIsMadeOnceAndADismissalIsKept() async throws {
        let notes = RecordingNotifications(.undetermined, answer: .denied)
        let harness = try AppHarness(notifications: notes)
        let app = harness.app
        await app.start()
        app.exploreDemo()
        try await settled("the offer shows") { app.offersNotifications }
        app.dismissNotificationOffer()
        #expect(!app.offersNotifications)
        #expect(notes.prompts == 0)
        let relaunched = harness.relaunched(notifications: RecordingNotifications(.undetermined))
        await relaunched.start()
        relaunched.exploreDemo()
        try await settled("the permission is read") { relaunched.notificationPermission == .undetermined }
        #expect(!relaunched.offersNotifications)

        let accepting = try AppHarness(notifications: notes)
        await accepting.app.start()
        accepting.app.exploreDemo()
        try await settled("the offer shows") { accepting.app.offersNotifications }
        accepting.app.acceptNotificationOffer()
        try await settled("the person answered") { accepting.app.notificationPermission == .denied }
        #expect(notes.prompts == 1)
        #expect(!accepting.app.offersNotifications)
    }

    @Test func anEventsIdentityAndTargetReadBack() throws {
        let hub = UUID()
        let id = SessionEventID(hub: hub, ref: "local:a/b", cause: "approval@2026-12-10T10:00:00Z@edit_file@|tmp|x")
        #expect(SessionEventID(id.string) == id)
        #expect(SessionEventID("not an identity") == nil)
        let target = SessionEventTarget(hub: hub, ref: "local:a", approval: true)
        #expect(SessionEventTarget(userInfo: target.userInfo) == target)
        #expect(SessionEventTarget(userInfo: ["aps": "other"]) == nil)
    }
}
