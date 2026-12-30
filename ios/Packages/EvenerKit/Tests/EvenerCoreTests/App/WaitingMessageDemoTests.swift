import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A queued message's Steer now, Edit and Remove, through a session's own
/// scope against the demo hub.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct WaitingMessageDemoTests {
    /// The working session's scope with one message of this phone's queued
    /// behind its running turn, and that message's row.
    private func queued(_ text: String) async throws -> (SessionScope, PendingRow) {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        #expect(scope.composer.actions.primary == .stop)

        try scope.composer.setText(text)
        #expect(scope.composer.actions.sendDecision.action == .queue)
        try scope.composer.send()
        try await settled("the hub queues it") { scope.thread.model?.queue?.texts == [text] }
        let row = try #require(scope.transcript.pending.shown.first { $0.text == text })
        #expect(row.state == .queued)
        return (scope, row)
    }

    @Test func aQueuedMessageLeavesTheTranscriptWhileTheDockShowsIt() async throws {
        let (scope, row) = try await queued("Then update the changelog.")
        let presentation = scope.presentation
        func inTranscript() -> Bool {
            presentation.blocks.contains { $0.id == row.id }
        }
        // With no dock to show it, the transcript does.
        try await settled("the transcript shows it") { inTranscript() }
        let sends = presentation.sends

        scope.transcript.dockShowsWaiting = true
        try await settled("the transcript leaves it to the dock") { !inTranscript() }

        // The dock runs out of room. The message returns, and is not a new one.
        scope.transcript.dockShowsWaiting = false
        try await settled("the transcript shows it again") { inTranscript() }
        #expect(presentation.sends == sends)
    }

    @Test func aQueuedMessageIsRemovedFromTheHubsQueue() async throws {
        let (scope, row) = try await queued("Then update the changelog.")
        #expect(scope.composer.actions(for: row).contains(.remove))

        try await scope.composer.remove(row)

        // The hub's queue and what became of its messages are two frames, and
        // until the second one the message still waits.
        try await settled("the message leaves the queue and the screen") {
            scope.thread.model?.queue?.depth == 0
                && scope.transcript.pending.shown.allSatisfy { $0.text != row.text }
        }
    }

    @Test func editingAQueuedMessageBringsItBackToTheDraft() async throws {
        let (scope, row) = try await queued("Then update the changelog.")
        try scope.composer.setText("One more thing")

        try await scope.composer.edit(row)

        #expect(scope.composer.draft.text == "One more thing\n\nThen update the changelog.")
        try await settled("the queue empties") { scope.thread.model?.queue?.depth == 0 }
    }

    @Test func steeringAQueuedMessageNowTakesItOutOfTheQueueAndIntoTheTurn() async throws {
        let (scope, row) = try await queued("Skip the flaky test for now.")
        #expect(scope.composer.actions(for: row).contains(.steerNow))

        try scope.composer.steerNow(row)

        try await settled("the queue empties") { scope.thread.model?.queue?.depth == 0 }
        try await settled("the steer is recorded once") {
            scope.recordedMessages.filter { $0 == row.text }.count == 1
        }
    }
}
