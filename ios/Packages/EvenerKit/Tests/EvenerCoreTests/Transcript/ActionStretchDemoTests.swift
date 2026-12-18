import AppWireTypes
import Testing
@testable import EvenerCore

/// The action groups of the demo's transcript-rows conversation, the
/// reference conversation of the transcript's row design.
@MainActor
@Suite struct ActionStretchDemoTests {
    @Test(arguments: [TranscriptVerbosity.intent, .tools, .activity, .full])
    func aFailedHookIsACountedFailureInsideItsStretch(_ level: TranscriptVerbosity) async throws {
        let (harness, hub) = try await AppHarness.exploring(.transcriptRows)
        harness.app.router.open(DemoHub.transcriptRowsRef)
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }

        let groups = presentation.blocks.filter { $0.actionTally != nil }
        // Reading the notes ends at the hook that failed after them; editing
        // them gathers two hooks' context, the notes handed over and a thought.
        #expect(groups.compactMap(\.actionTally) == [
            ActionTally(count: 5, failed: 2, isRunning: false),
            ActionTally(count: 4, failed: 0, isRunning: false),
        ])
        let first = try #require(groups.first)
        let failedHook = try #require(presentation.blocks.first { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return notice.failedHook
        })
        #expect(failedHook.memberOf == first.id)
        #expect(failedHook.countsAsAction)
        #expect(failedHook.isLastMember)
    }
}
