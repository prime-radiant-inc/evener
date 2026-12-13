import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from mobile-native/src/session/trayLine.test.ts, over the
// transcript's timeline in place of the reference's raw items.

private let start = Date(timeIntervalSince1970: 1_000_000)

private func tool(
    _ id: String, _ name: String, status: String = "inProgress", intent: String? = nil, arguments: String? = nil,
    startedAt: Date? = nil
) -> ItemModel {
    makeItem(id, "commandExecution", status: status) {
        $0.toolName = name
        $0.callId = "call-\(id)"
        $0.description = intent
        $0.argumentsJSON = arguments
        $0.startedAt = startedAt
    }
}

/// A working thread whose one turn is the running one, and its timeline.
private func working(
    _ items: [ItemModel], turnStatus: String = "inProgress", status: String = ThreadStatusValue.active,
    configure: (inout ThreadModel) -> Void = { _ in }
) -> (ThreadModel, [TranscriptRow]) {
    var thread = makeThread([makeTurn(items, status: turnStatus)])
    thread.status = ThreadStatus(type: status)
    thread.runningTurnId = "turn-1"
    thread.lastFrameAt = start
    configure(&thread)
    return (thread, TranscriptRows.timeline(turns: thread.turns))
}

private func liveness(
    _ items: [ItemModel], after silence: TimeInterval = 0, turnStatus: String = "inProgress",
    status: String = ThreadStatusValue.active, activity: SessionActivitySummary? = nil,
    tally: Int? = nil, configure: (inout ThreadModel) -> Void = { _ in }
) -> Liveness? {
    let (thread, timeline) = working(items, turnStatus: turnStatus, status: status, configure: configure)
    return LivenessFacts(thread: thread, timeline: timeline, activity: activity, rowRunningAgents: tally)?
        .liveness(at: start.addingTimeInterval(silence))
}

private func agents(_ active: Int, known: Bool = true) -> SessionActivitySummary {
    SessionActivitySummary(delegates: SessionActivityCounts(known: known, total: active, active: active))
}

@Suite struct LivenessTests {
    @Test func theDockLinksOnlyTheAgentWhoseToolItIsShowing() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        var delegate = try calls.step("call_send_2")
        delegate.turnId = "turn-1"
        delegate.description = "Check the delegate’s result"
        let (thread, rows) = working([delegate])
        let linked = LivenessFacts(thread: thread, timeline: rows, activity: nil, rowRunningAgents: nil)
        #expect(linked?.inlineAgents.map(\.ref) == ["local:02wMz5TxvChildSession1"])

        let (next, timeline) = working([delegate, tool("shell", "shell", intent: "Run the checks")])
        let shell = LivenessFacts(thread: next, timeline: timeline, activity: nil, rowRunningAgents: nil)
        #expect(shell?.inlineAgents.isEmpty == true)
    }
    @Test func aSessionAtRestHasNoLivenessLine() {
        let step = tool("a", "read_file")
        #expect(liveness([step], status: ThreadStatusValue.idle) == nil)
        #expect(liveness([step], status: ThreadStatusValue.awaiting) == nil)
        #expect(liveness([step], status: ThreadStatusValue.idle, activity: agents(0), tally: 3) == nil)
    }

    @Test func aStoppedTurnLeavesNoLine() {
        // Stop interrupts the turn's running step; with nothing else live the
        // status has no current work to name.
        let step = tool("a", "shell")
        #expect(liveness([step], turnStatus: "interrupted", status: ThreadStatusValue.idle) == nil)
        #expect(liveness([step], turnStatus: "interrupted", status: ThreadStatusValue.idle, tally: 0) == nil)
    }

    /// A session whose turn ended, with `configure` applied.
    private func rested(
        status: String, activity: SessionActivitySummary? = nil, tally: Int? = nil,
        configure: (inout ThreadModel) -> Void = { _ in }
    ) -> LivenessFacts? {
        let (thread, timeline) = working(
            [tool("a", "delegate", status: "completed", intent: "Split the review")], turnStatus: "completed",
            status: status
        ) {
            $0.runningTurnId = nil
            configure(&$0)
        }
        return LivenessFacts(thread: thread, timeline: timeline, activity: activity, rowRunningAgents: tally)
    }

    @Test func aSessionAtRestWaitsOnTheAgentsItStartedForAsLongAsTheyRun() throws {
        let hourLater = start.addingTimeInterval(3600)
        let read = try #require(rested(status: ThreadStatusValue.idle, activity: agents(2)))
        // Not the finished turn's intent, and never quiet or stuck: the
        // session's own silence is not a stall while its agents work.
        #expect(read.liveness(at: hourLater) == .waitingOnAgents(2))
        #expect(read.nextChange(after: hourLater) == nil)
        // The Board row's tally stands in until the activity read knows.
        #expect(rested(status: ThreadStatusValue.idle, tally: 1)?.liveness(at: hourLater) == .waitingOnAgents(1))
        #expect(rested(status: ThreadStatusValue.awaiting, tally: 1)?.liveness(at: hourLater) == .waitingOnAgents(1))
    }

    @Test func aRestingSessionWithNoAgentRunningOrThatAwaitsAReplyHasNoLine() {
        #expect(rested(status: ThreadStatusValue.idle) == nil)
        #expect(rested(status: ThreadStatusValue.idle, activity: agents(0), tally: 2) == nil)
        #expect(rested(status: ThreadStatusValue.awaiting, tally: 2) { $0.awaitingAnswer = true } == nil)
        #expect(rested(status: ThreadStatusValue.awaiting, tally: 2) { $0.askPending = true } == nil)
        #expect(rested(status: ThreadStatusValue.systemError, tally: 2) == nil)
    }

    @Test func aLaterLiveStepLeavesAFinishedToolsIntent() {
        let line = liveness([
            tool("a", "read_file", status: "completed", intent: "Read the retry budget"),
            tool("b", "grep", status: "completed", intent: "  "),
            makeItem("c", "reasoning", status: "inProgress"),
        ], after: 45)
        #expect(line == .step(.thinking, startedAt: nil))
    }

    @Test func aFinishedToolsIntentStandsWhileTheTurnHasNothingLive() {
        let line = liveness([
            tool("a", "read_file", status: "completed", intent: "Read the retry budget"),
            tool("b", "grep", status: "completed", intent: "  "),
        ], after: 45)
        #expect(line == .intent("Read the retry budget", rowKey: "step:call-a"))
    }

    @Test func aTurnThatIsNotTheRunningOneLendsNoIntent() {
        // The turn ended; only the status frame has not caught up.
        let line = liveness(
            [tool("a", "read_file", status: "completed", intent: "Read the retry budget")], turnStatus: "completed")
        #expect(line == .working)
    }

    @Test func aRunningStepWithNoIntentIsNamedByWhatItDoes() {
        let started = start.addingTimeInterval(-12)
        let line = liveness([
            tool("a", "shell", arguments: #"{"command":"go test ./..."}"#, startedAt: started)
        ])
        #expect(line == .step(.tool(.shell(command: "go test ./..."), rowKey: "step:call-a"), startedAt: started))
    }

    @Test func aLiveThoughtIsThinkingAndAStreamingReplyIsWriting() {
        #expect(liveness([makeItem("a", "reasoning", status: "inProgress")]) == .step(.thinking, startedAt: nil))
        #expect(
            liveness([makeItem("a", "agentMessage", text: "Half a", status: "inProgress")])
                == .step(.writing, startedAt: nil))
    }

    @Test func theNewestRunningStepIsTheCurrentOne() {
        let line = liveness([
            makeItem("a", "reasoning", status: "completed"),
            tool("b", "read_file", arguments: #"{"file_path":"retry.go"}"#),
            makeItem("c", "agentMessage", text: "Now", status: "inProgress"),
        ])
        #expect(line == .step(.writing, startedAt: nil))
    }

    @Test func waitingOnAgentsReplacesNoStepOrADelegatingStep() {
        #expect(liveness([], activity: agents(2)) == .waitingOnAgents(2))
        #expect(liveness([tool("a", "delegate")], activity: agents(3)) == .waitingOnAgents(3))
        #expect(liveness([tool("a", "job_watch")], activity: agents(1)) == .waitingOnAgents(1))
        // The agent's own step still shows while its agents run.
        #expect(
            liveness([makeItem("a", "reasoning", status: "inProgress")], activity: agents(2))
                == .step(.thinking, startedAt: nil))
    }

    @Test func theActivityReadsCountWinsOverTheBoardRowsTally() {
        #expect(liveness([], activity: agents(2), tally: 5) == .waitingOnAgents(2))
        #expect(liveness([], activity: agents(0), tally: 5) == .working)
        // A summary that does not know its delegate count answers nothing.
        #expect(liveness([], activity: agents(0, known: false), tally: 5) == .waitingOnAgents(5))
        #expect(liveness([], tally: 1) == .waitingOnAgents(1))
    }

    @Test func itGoesQuietAfterTwentySecondsWithoutAFrame() {
        #expect(liveness([], after: 19) == .working)
        #expect(liveness([], after: 20) == .quiet(silence: .seconds(20)))
        #expect(liveness([], after: 95) == .quiet(silence: .seconds(95)))
    }

    @Test func itMayBeStuckAfterTenMinutesWhateverStepRuns() {
        #expect(liveness([], after: 600) == .stuck(silence: .seconds(600)))
        #expect(liveness([makeItem("a", "reasoning", status: "inProgress")], after: 601) == .stuck(silence: .seconds(601)))
    }

    @Test func itIsNeverQuietOrStuckWhileAnAgentRuns() {
        #expect(liveness([], after: 3_600, activity: agents(1)) == .waitingOnAgents(1))
    }

    private func retrying(_ attempt: Int, cap: Int = 5, errorClass: String? = "rate_limit") -> (inout ThreadModel) -> Void {
        { thread in
            var retry = ModelRetryState(
                attempt: attempt, maxAttempts: 8, delayMs: 2_000, groupElapsedMs: 0, attemptCap: cap, receivedAt: start)
            retry.errorClass = errorClass
            thread.modelRetry = retry
        }
    }

    @Test func aFirstRetryWaitsForTheQuietThresholdAndALaterOneAlwaysShows() {
        #expect(liveness([], after: 5, configure: retrying(1)) == .working)
        #expect(
            liveness([], after: 20, configure: retrying(1))
                == .retrying(.init(cause: .rateLimited, attempt: 1, attemptCap: 5, stuckFor: nil)))
        #expect(
            liveness([], after: 1, configure: retrying(2, cap: 0, errorClass: "server_error"))
                == .retrying(.init(cause: .providerError, attempt: 2, attemptCap: nil, stuckFor: nil)))
    }

    @Test func aLongRetryKeepsItsExplanationAndAddsTheSilence() {
        #expect(
            liveness([], after: 660, configure: retrying(3))
                == .retrying(.init(cause: .rateLimited, attempt: 3, attemptCap: 5, stuckFor: .seconds(660))))
        // Never while an agent runs.
        #expect(
            liveness([], after: 660, activity: agents(1), configure: retrying(3))
                == .retrying(.init(cause: .rateLimited, attempt: 3, attemptCap: 5, stuckFor: nil)))
    }

    @Test func aRetryOutranksAFinishedToolsIntent() {
        let line = liveness(
            [tool("a", "read_file", status: "completed", intent: "Read the retry budget")], after: 900,
            configure: retrying(3))
        #expect(
            line
                == .retrying(.init(cause: .rateLimited, attempt: 3, attemptCap: 5, stuckFor: .seconds(900))))
    }

    @Test func theNextChangeIsWhenTheLineWouldNextReadDifferently() {
        let (thread, timeline) = working([])
        let facts = LivenessFacts(thread: thread, timeline: timeline, activity: nil, rowRunningAgents: nil)
        // Working turns quiet at twenty seconds, and quiet counts seconds.
        #expect(facts?.nextChange(after: start.addingTimeInterval(3)) == start.addingTimeInterval(20))
        #expect(facts?.nextChange(after: start.addingTimeInterval(41.5)) == start.addingTimeInterval(42))
        // A stated intent never changes with the clock.
        let (stated, statedTimeline) = working([tool("a", "read_file", intent: "Read the retry budget")])
        let fixed = LivenessFacts(thread: stated, timeline: statedTimeline, activity: nil, rowRunningAgents: nil)
        #expect(fixed?.nextChange(after: start) == nil)
    }
}
