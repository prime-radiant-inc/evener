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
}
