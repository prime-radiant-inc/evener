import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor struct AwaitingAnswerTests {
    @Test func aFreeformWaitKeepsTheNormalComposerAndTracksLiveChanges() async throws {
        let ref = "local:reply"
        var read = Kit.read([], authoritative: true)
        read.thread.evener.ref = ref
        read.thread.status = ThreadStatus(type: "awaiting")
        read.thread.evener.awaitingAnswer = true
        let wire = try BoardHarness(results: ["evener/thread/history/read": String(decoding: try JSONEncoder().encode(read), as: UTF8.self)])
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        try await settled("the awaited turn has loaded") { scope.attention != nil }
        #expect(scope.attention == .awaitingAnswer)
        #expect(scope.questions.batches.isEmpty && scope.approvals.pending.isEmpty)
        try scope.composer.setText("Continue with the second option")
        #expect(scope.composer.actions.send.isAvailable)

        func status(_ value: String, awaiting: Bool? = nil) {
            wire.notify(.threadStatusChanged, ThreadStatusChangedParams(
                threadId: read.thread.id, ref: ref, status: ThreadStatus(type: value), awaitingAnswer: awaiting))
        }
        status("active")
        try await settled("a background turn is working") { scope.thread.model?.status.type == "active" && scope.attention == .nothing }
        status("awaiting")
        try await settled("the quiet turn returned to the same wait") { scope.attention == .awaitingAnswer }
        let submitted = try scope.composer.send()
        guard case .start(let message) = submitted.payload else { Issue.record("the reply must start a normal turn"); return }
        #expect(message.input.map(\.text) == ["Continue with the second option"])
        status("awaiting", awaiting: false)
        try await settled("a reply from another client cleared the wait") { scope.attention == .nothing }
    }
}
