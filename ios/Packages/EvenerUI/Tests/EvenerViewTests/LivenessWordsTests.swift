import SwiftUI
import Testing
@testable import EvenerCore
@testable import EvenerUI

@Suite struct LivenessWordsTests {
    private func row(_ reason: BoardReason, state: BoardState = .working) -> BoardRow {
        BoardRow(
            summary: .init(ref: "local:s", hostId: "local", sessionId: "s", title: "", project: "", state: state == .waiting ? "waiting" : "working", kind: "session"),
            state: state, unseen: false, reason: reason, pulse: nil)
    }

    private let tool = Liveness.step(.tool(nil, rowKey: "step:call-b"), startedAt: nil)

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
        func rendered(_ text: Text) throws -> Data {
            try #require(ImageRenderer(content: text).uiImage?.pngData())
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
        let app = AppModel(dependencies: .fresh)
        app.exploreDemo()
        let session = try #require(app.hub).open(DemoHub.transcriptRowsRef)
        defer { session.release() }
        let retry = Liveness.retrying(.init(cause: .rateLimited, attempt: 3, attemptCap: 5, stuckFor: nil))
        let words = try #require(LivenessWords(board: row(.stuck(silence: .seconds(720))), live: retry))
        let pill = LivenessPill(words: words, scope: session.scope).environment(app)
        for size in [DynamicTypeSize.large, .accessibility1] {
            func height(_ width: CGFloat) throws -> CGFloat {
                let view = pill.frame(width: width).dynamicTypeSize(size)
                return try #require(ImageRenderer(content: view).uiImage).size.height
            }
            let compact = try height(320)
            let wide = try height(600)
            #expect(compact > wide)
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
