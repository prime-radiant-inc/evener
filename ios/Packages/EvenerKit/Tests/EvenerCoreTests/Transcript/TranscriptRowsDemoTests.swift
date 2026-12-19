import AppWireTypes
import Testing
@testable import EvenerCore

/// The notices of the demo's transcript-rows conversation, the reference
/// conversation of the transcript's row design.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct TranscriptRowsDemoTests {
    @Test func itHoldsAQuietNoteNoticesOfBothLengthsAWarningAndAnError() async throws {
        let (harness, hub) = try await AppHarness.exploring(.transcriptRows)
        harness.app.router.open(DemoHub.transcriptRowsRef)
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == .intent }

        let notices = presentation.blocks.compactMap { block -> Notice? in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return nil }
            return notice
        }
        let quiet = try #require(notices.first { $0.isQuietNote })
        #expect(quiet.foldedText != nil, "the quiet note has no commentary")
        let system = notices.filter {
            guard case .other = $0.event, !$0.needsAttention, !$0.failedHook else { return false }
            return true
        }
        // One opens to more than its line; the other has nothing to open.
        #expect(system.map { $0.foldedText != nil } == [true, false])

        // A warning the hub recorded in a turn: a concern with what to do
        // about it. And an error from a turn that did not fail: a failure.
        let warning = try #require(notices.first { $0.needsAttention && !$0.reportsFailure })
        #expect(warning.hint != nil, "the warning says nothing about what to do")
        #expect(notices.contains { $0.reportsFailure && !$0.failedHook })
        // Nothing arrives that has no place in a turn: the hub sends no such
        // warning to a conversation it is reading.
        #expect(!presentation.blocks.contains { if case .warning = $0.content { true } else { false } })
    }
}
