import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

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
