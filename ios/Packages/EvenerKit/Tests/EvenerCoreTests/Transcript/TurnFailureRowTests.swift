import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A failed turn's row says whether Retry can still act on it: only the
/// conversation's latest turn, while it is the failure, can be retried.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct TurnFailureRowTests {
    private func failureBlocks(_ blocks: [TranscriptBlock]) -> [TranscriptBlock] {
        blocks.filter { block in
            guard case .row(let row, _) = block.content, case .failure(let failure) = row.content,
                  case .turn = failure.kind else { return false }
            return true
        }
    }

    @Test(arguments: [TranscriptVerbosity.chat, .intent, .full])
    func theLatestFailedTurnCanBeRetriedUntilANewTurnStarts(_ level: TranscriptVerbosity) async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .failed))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }

        // The demo's failed session failed twice; only the latest can be
        // retried.
        let failures = failureBlocks(presentation.blocks)
        #expect(failures.map(\.isRetryableFailure) == [false, true])
        let failure = try #require(failures.last)
        #expect(presentation.blocks.filter { $0.isRetryableFailure }.map(\.id) == [failure.id])

        // Each failure is stated once: no error notice repeats it.
        #expect(!presentation.blocks.contains { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return notice.eventKind == .error
        })

        #expect(scope.retry())
        try await settled("a new turn leaves the failure behind") {
            presentation.blocks.first { $0.id == failure.id }?.isRetryableFailure == false
        }
        #expect(!presentation.blocks.contains { $0.isRetryableFailure })
    }

    @Test func onlyTheNamedTurnsFailureIsRetryable() {
        let error = TurnError(message: "The model provider is overloaded")
        let turns = [
            makeTurn([makeItem("r1", "agentMessage", turnId: "turn-1", text: "Trying.")], id: "turn-1", status: "failed", error: error),
            makeTurn([makeItem("r2", "agentMessage", turnId: "turn-2", text: "Again.")], id: "turn-2", status: "failed", error: error),
        ]
        let rows = TranscriptTimelineCache().timeline(turns: turns, verbosity: .intent)

        let blocks = TranscriptBlock.arrange(
            rows: rows, verbosity: .intent, retryableFailureTurnId: "turn-2", reply: { _ in nil })

        let failures = failureBlocks(blocks)
        #expect(failures.map(\.turnId) == ["turn-1", "turn-2"])
        #expect(failures.map(\.isRetryableFailure) == [false, true])
    }

    /// The failed turn's own numbers belong to its end; anything else after
    /// the failure is a new end.
    @Test func aTranscriptEndsInARetryableFailureWithOrWithoutTheTurnsNumbers() {
        func numbers(_ turn: String) -> TranscriptRow {
            TranscriptRow(id: "metrics:\(turn)", content: .metrics(durationMs: 1_000, usage: nil, cost: nil), turnId: turn)
        }
        var failed = makeTurn([], id: "turn-1", status: "failed", error: TurnError(message: "The model provider is overloaded"))
        failed.durationMs = 1_000
        var timed = TranscriptVerbosity.intent
        timed.advanced.roundTimings = true
        let card = TranscriptTimelineCache().timeline(turns: [failed], verbosity: .intent)
        let cardAndNumbers = TranscriptTimelineCache().timeline(turns: [failed], verbosity: timed)
        #expect(cardAndNumbers.count == card.count + 1)
        func ends(_ rows: [TranscriptRow], retryable: String? = "turn-1") -> Bool {
            TranscriptBlock.arrange(rows: rows, verbosity: timed, retryableFailureTurnId: retryable, reply: { _ in nil })
                .endsInRetryableFailure
        }

        #expect(ends(card))
        #expect(ends(cardAndNumbers))
        #expect(!ends([]))
        #expect(!ends([numbers("turn-1")]))
        #expect(!ends(cardAndNumbers, retryable: nil))
        #expect(!ends(card + [numbers("turn-2")]))
        #expect(!ends(cardAndNumbers + [TranscriptRow(id: "note", content: .note(text: "Go on"), turnId: "turn-1")]))
    }
}
