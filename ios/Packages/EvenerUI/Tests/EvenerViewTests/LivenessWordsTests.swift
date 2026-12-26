import SwiftUI
import Testing
@testable import EvenerCore
@testable import EvenerUI

/// PNG bytes of `image` drawn into a bitmap the test makes, or of a blank one
/// the same size. The encode cannot fail the way `UIImage.pngData()` can on an
/// image with no bitmap behind it.
@MainActor
private func bitmapBytes(of image: UIImage, blank: Bool = false) -> Data {
    UIGraphicsImageRenderer(size: image.size, format: image.imageRendererFormat).pngData { _ in
        if !blank { image.draw(at: .zero) }
    }
}

@Suite struct LivenessWordsTests {
    private func row(_ reason: BoardReason, state: BoardState = .working) -> BoardRow {
        BoardRow(
            summary: .init(ref: "local:s", hostId: "local", sessionId: "s", title: "", project: "", state: state == .waiting ? "waiting" : "working", kind: "session"),
            state: state, unseen: false, reason: reason, pulse: nil)
    }

    private let tool = Liveness.step(.tool(nil, rowKey: "step:call-b"), startedAt: nil)

    @Test func readingBackKeepsWarningsButHidesRoutineWork() throws {
        let active = LivenessWords(tool)
        #expect(active.isVisible(following: true))
        #expect(!active.isVisible(following: false))
        let silence = Duration.seconds(720)
        #expect(LivenessWords(.stuck(silence: silence)).isVisible(following: false))
        let retry = Liveness.retrying(.init(cause: .providerError, attempt: 2, attemptCap: nil, stuckFor: nil))
        let saved = try #require(LivenessWords(board: row(.stuck(silence: silence)), live: retry))
        #expect(saved.isVisible(following: false))
    }

    @Test @MainActor func theGenerationIntentYieldsToTheCurrentCallOrRetry() throws {
        let board = row(.intent("call-a"))
        let retry = Liveness.retrying(.init(cause: .providerError, attempt: 2, attemptCap: nil, stuckFor: nil))
        #expect(LivenessWords(board: board, live: tool) == nil)
        #expect(LivenessWords(board: board, live: .intent("call-b", rowKey: "step:call-b")) == nil)
        #expect(LivenessWords(board: board, live: .waitingOnAgents(2)) == nil)
        #expect(LivenessWords(board: board, live: retry) == nil)
        #expect(LivenessWords(board: row(.quiet(silence: .seconds(30))), live: retry) == nil)
        let stuck = row(.stuck(silence: .seconds(720)))
        #expect((LivenessWords(board: stuck, live: retry) ?? LivenessWords(retry)).signal == .needsYou)
        for reason in [BoardReason.jobIntent("Counting"), .jobCommand("wc")] {
            #expect(LivenessWords(board: row(reason), live: retry) == nil)
            #expect(LivenessWords(board: row(reason), live: .working) != nil)
        }
        #expect(LivenessWords(board: board, live: .working) != nil)

        var thread = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        thread.status.type = ThreadStatusValue.active
        thread.modelRetry = ModelRetryState(
            attempt: 3, maxAttempts: 8, delayMs: 2_000, groupElapsedMs: 0, attemptCap: 5, receivedAt: thread.lastFrameAt)
        thread.modelRetry?.errorClass = "rate_limit"
        let facts = try #require(LivenessFacts(thread: thread, timeline: [], activity: nil, rowRunningAgents: 0))
        // Localized Text values can have different storage for the same rendered retry.
        // Two blank renders would compare equal, so each must differ from a blank one.
        func rendered(_ text: Text, sourceLocation: SourceLocation = #_sourceLocation) throws -> Data {
            let image = try drawnPicture(of: text)
            #expect(bitmapBytes(of: image) != bitmapBytes(of: image, blank: true), sourceLocation: sourceLocation)
            return bitmapBytes(of: image)
        }
        for (elapsed, longest) in [(1.0, 720.0), (660, 720), (840, 840)] {
            let live = facts.liveness(at: thread.lastFrameAt.addingTimeInterval(elapsed))
            let words = LivenessWords(board: stuck, live: live) ?? LivenessWords(live)
            let uninterrupted = LivenessWords(facts.liveness(at: thread.lastFrameAt.addingTimeInterval(longest)))
            #expect(words.signal == .needsYou)
            #expect(try rendered(words.line) == rendered(uninterrupted.line))
            #expect(try rendered(words.spoken) == rendered(uninterrupted.spoken))
        }
    }

    @Test @MainActor func aStalledRetryMakesRoomForItsDuration() throws {
        let retry = Liveness.retrying(.init(cause: .rateLimited, attempt: 3, attemptCap: 5, stuckFor: nil))
        for size in [DynamicTypeSize.large, .accessibility1] {
            func render(width: CGFloat, silence: Duration) throws -> UIImage {
                let words = try #require(LivenessWords(board: row(.stuck(silence: silence)), live: retry))
                let view = LivenessLabel(words: words).frame(width: width).dynamicTypeSize(size)
                return try drawnPicture(of: view)
            }
            let compact = try render(width: 320, silence: .seconds(720))
            let wide = try render(width: 600, silence: .seconds(720))
            let later = try render(width: 320, silence: .seconds(780))
            #expect(compact.size.height > wide.size.height)
            #expect(bitmapBytes(of: compact) != bitmapBytes(of: later))
        }
    }

    @Test func quietKeepsTheRunningToolsEvidence() throws {
        let board = row(.quiet(silence: .seconds(240)))
        let words = try #require(LivenessWords(board: board, live: tool))
        guard case .evidence(let key) = words.destination else { Issue.record("missing tool evidence"); return }
        #expect(key == "step:call-b")
        var thread = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        thread.status.type = ThreadStatusValue.active
        let facts = try #require(LivenessFacts(thread: thread, timeline: [], activity: nil, rowRunningAgents: 0))
        let recent = facts.liveness(at: thread.lastFrameAt.addingTimeInterval(60))
        #expect(LivenessWords(board: board, live: recent) != nil)
        let quiet = facts.liveness(at: thread.lastFrameAt.addingTimeInterval(360))
        #expect(LivenessWords(board: board, live: quiet) == nil)
        let stuck = row(.stuck(silence: .seconds(610)))
        #expect(LivenessWords(board: stuck, live: quiet)?.signal == .needsYou)
        let live = facts.liveness(at: thread.lastFrameAt.addingTimeInterval(660))
        for cached in [board, row(.intent("call-a")), stuck] {
            let selected = LivenessWords(board: cached, live: live)
            #expect(selected == nil)
            #expect((selected ?? LivenessWords(live)).signal == .needsYou)
        }
    }

    @Test func aRestingWatchOrJobHasNoWorkingMark() throws {
        var thread = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        thread.status.type = ThreadStatusValue.idle
        let facts = LivenessFacts(thread: thread, timeline: [], activity: nil, rowRunningAgents: 0)
        #expect(facts == nil)
        #expect(LivenessWords(board: row(.intent("call-a")), live: nil, threadLoaded: false) != nil)
        for reason in [BoardReason.intent("call-a"), .quiet(silence: .seconds(45)), .stuck(silence: .seconds(650)), .working] {
            #expect(LivenessWords(board: row(reason), live: facts?.liveness(at: .now)) == nil)
            #expect(LivenessWords(board: row(reason), live: .waitingOnAgents(2)) == nil)
        }
        for reason in [BoardReason.armedWatches(1), .jobIntent("Counting"), .jobCommand("wc")] {
            let words = try #require(LivenessWords(board: row(reason, state: .waiting), live: nil))
            #expect(words.signal == nil)
        }
    }

    @Test(arguments: [BoardState.working, .waiting])
    func theBoardAgentCountOpensAgents(_ state: BoardState) throws {
        for live in [tool, nil] {
            let words = try #require(LivenessWords(board: row(.runningSubagents(3), state: state), live: live))
            #expect(words.signal == .working)
            guard case .agents = words.destination else { Issue.record("missing agent list"); return }
        }
    }
}
