import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// What a conversation's own question or approval puts in place of its
/// controls, through a session's scope against the demo hub.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct ConversationDecisionTests {
    @Test func aQuestionOrAnApprovalIsTheConversationsOwnDecisionUntilItIsAnswered() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let working = hub.open(DemoHub.ref(of: .working))
        let question = hub.open(DemoHub.ref(of: .question))
        let approval = hub.open(DemoHub.ref(of: .approval))
        defer { [working, question, approval].forEach { $0.release() } }

        try await settled("the working session is read") { working.scope.thread.model != nil }
        try await settled("the question arrives") { !question.scope.questions.batches.isEmpty }
        try await settled("the approval arrives") { !approval.scope.approvals.pending.isEmpty }
        #expect(!working.scope.awaitsQuestionOrApproval)
        #expect(question.scope.awaitsQuestionOrApproval)
        #expect(approval.scope.awaitsQuestionOrApproval)

        let request = try #require(approval.scope.approvals.pending.first)
        await approval.scope.approvals.resolve(request, approve: false)
        try await settled("the approval is answered") { approval.scope.approvals.pending.isEmpty }
        #expect(!approval.scope.awaitsQuestionOrApproval)
    }

    @Test func anApprovalTakesStopsPlaceOnlyWhileTheHubCanTakeItsDeny() async throws {
        struct Offline: Error {}
        let demo = DemoHub(clock: SteppedClock())
        let clock = ManualClock()
        let reachable = Mutex(true)
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [demo.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: InMemoryPersistence(),
            http: demo.http, client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: clock)
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: {
                guard reachable.withLock({ $0 }) else { throw Offline() }
                return try await demo.dialer()
            }, http: demo.http, clock: clock)
        }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        app.router.open(DemoHub.ref(of: .approval))
        let scope = try #require(app.hub?.conversation)
        try await settled("the approval arrives while the turn runs") {
            !scope.approvals.pending.isEmpty && scope.composer.actions.stop.isAvailable
        }
        #expect(scope.approvalTakesStopsPlace)

        // While the app connects again, as it does each time it comes to the
        // front, a Deny waits for the connection: the approval keeps Stop's
        // place, so nothing comes and goes under the card.
        await app.sceneChanged(to: .background)
        reachable.withLock { $0 = false }
        await app.sceneChanged(to: .active)
        try await settled("the app is connecting") { app.hub?.reach == .connecting }
        #expect(scope.approvalTakesStopsPlace)

        // Out of the hub's reach Deny cannot be sent, while a Stop waits on
        // the phone for the hub: Stop stays.
        try await settled("the hub is out of reach") {
            if app.hub?.reach == .unreachable { return true }
            clock.advance(by: HubScope.unreachableNoticeDelay)
            return false
        }
        #expect(!scope.approvals.pending.isEmpty)
        #expect(scope.composer.actions.stop.isAvailable)
        #expect(!scope.approvalTakesStopsPlace)

        await app.sceneChanged(to: .background)
        reachable.withLock { $0 = true }
        await app.sceneChanged(to: .active)
        try await settled("the hub is back and the approval still waits") {
            scope.hubConnected && !scope.approvals.pending.isEmpty
        }
        #expect(scope.approvalTakesStopsPlace)

        let request = try #require(scope.approvals.pending.first)
        await scope.approvals.resolve(request, approve: false)
        try await settled("the approval is answered") { scope.approvals.pending.isEmpty }
        #expect(!scope.approvalTakesStopsPlace)
    }

    @Test func anApprovalOnAHostThatIsAwayLeavesStopInPlace() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.pendingEscalations = [
            SandboxEscalationRequested(threadId: Kit.threadId, ref: ref, escalationId: "edit",
                                       tool: "edit_file", deniedPath: "/outside/schema.proto"),
        ]
        let wire = try BoardHarness(results: [
            WireMethod.evenerThreadHistoryRead.name: String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        // Started as the app starts it, so the hub's reach follows the
        // connection.
        await hub.start()
        try await wire.takeConnection()
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope

        func publish(online: Bool, revision: UInt) async throws {
            if revision > 1 {
                wire.notify(.evenerNavigationInvalidated,
                            NavFixture.invalidated(sequence: revision - 1, NavigationInvalidationTarget(kind: .manifest, revision: revision)))
            }
            let sources = [Source(id: "builder", kind: "remote", online: online)]
            wire.reply(await wire.read(.manifest), NavFixture.manifestResponse(revision: revision, sources: sources))
            try await settled("the owning host's state reaches the Board") { hub.board.manifest?.revision == revision }
        }

        try await publish(online: true, revision: 1)
        try await settled("the approval arrives") { !scope.approvals.pending.isEmpty }
        try await settled("the hub is connected") { hub.reach == .connected }
        #expect(scope.approvalTakesStopsPlace)

        // The phone still reaches its hub, but the hub cannot reach the host
        // the session runs on: Deny cannot be delivered, and Stop stays.
        try await publish(online: false, revision: 2)
        #expect(!scope.approvalTakesStopsPlace)

        try await publish(online: true, revision: 3)
        #expect(scope.approvalTakesStopsPlace)
        await wire.close()
    }
}

/// What the person is typing stays theirs when the session starts waiting on
/// them, through a session's own scope against the demo hub.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct DraftKeptDemoTests {
    private let draft = "Then update the changelog"

    @Test func aDraftIsKeptWhenAnApprovalArrives() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .failed)
        harness.app.router.open(ref)
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        #expect(scope.retry())
        try await settled("the session works") { scope.composer.actions.primary == .stop }

        try scope.composer.setText(draft)
        try await harness.advancing(until: "the session asks for approval") { scope.attention == .approval }

        #expect(scope.composer.draft.text == draft)
        // With text and the agent at work, Send queues and Steer is beside it.
        let actions = scope.composer.actions
        #expect(actions.primary == .send)
        #expect(actions.sendDecision.action == .queue)
        #expect(actions.steer.isAvailable)
    }

    @Test func aDraftIsKeptWhenTheQuestionIsAnswered() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .question))
        let scope = try #require(hub.conversation)
        try await settled("the question arrives") { scope.attention == .question }

        try scope.composer.setText(draft)
        let question = try #require(scope.questions.questions.first)
        scope.questions.setResolution(.option(labels: [question.options[0].label]), for: question.key)
        let batch = try #require(scope.questions.batches.first)
        #expect(scope.questions.send(batch.id) == .sent)
        try await settled("the hub has the answer") { scope.thread.model?.askPending == false }

        #expect(scope.composer.draft.text == draft)
        #expect(scope.composer.actions.primary == .send)
    }
}
