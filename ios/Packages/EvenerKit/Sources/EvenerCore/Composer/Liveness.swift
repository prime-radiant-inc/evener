import AppWireTypes
import Foundation

// Ported from mobile-native/src/session/trayLine.ts (trayLine, retryText's
// facts, latestToolIntent, currentStep, stepFor), over the transcript's
// timeline in place of the reference's raw items: the timeline already holds
// each running step with its summary parsed. Left out: the thinking token
// estimate and the pulse counts. Added here: a session resting on agents it
// started reads as waiting on them, where the reference shows no line.

/// What a working session is doing right now, as facts for the line above
/// the composer. The view chooses the words.
public enum Liveness: Hashable, Sendable {
    /// What the running turn last set out to do, in the agent's own words.
    /// It stands until the turn ends, whatever else is true.
    case intent(String, rowKey: String)
    /// A model call failed and waits to be tried again.
    case retrying(Retry)
    /// No update for this long, and no agent running under the session.
    case stuck(silence: Duration)
    /// The session waits on this many agents under it.
    case waitingOnAgents(Int)
    /// The step in progress, and when it started if the hub said.
    case step(LiveStep, startedAt: Date?)
    /// Working with nothing to name, and no update for this long.
    case quiet(silence: Duration)
    /// Working, with nothing more to say.
    case working

    public struct Retry: Hashable, Sendable {
        public enum Cause: Hashable, Sendable {
            case rateLimited
            case providerError
        }

        public var cause: Cause
        /// Counts retries; the first retry is 1.
        public var attempt: Int
        /// How many attempts will be made; nil when the hub did not say.
        public var attemptCap: Int?
        /// Set once the silence reads as stuck: the retry still explains it,
        /// and the line says how long it has been.
        public var stuckFor: Duration?

        public init(cause: Cause, attempt: Int, attemptCap: Int?, stuckFor: Duration?) {
            self.cause = cause
            self.attempt = attempt
            self.attemptCap = attemptCap
            self.stuckFor = stuckFor
        }
    }
}

/// The step a working session is on.
public enum LiveStep: Hashable, Sendable {
    /// A thought is streaming.
    case thinking
    /// A reply is streaming.
    case writing
    /// A tool call is running. The summary is nil only for a row this build
    /// could not summarize.
    case tool(ToolSummary?, rowKey: String)
}

/// Everything the liveness line depends on except the clock: derived when
/// the thread changes, then asked what it reads at an instant.
public struct LivenessFacts: Hashable, Sendable {
    /// A silence is shown in whole seconds for this long, and in whole
    /// minutes after. `nextChange(after:)` wakes the line on that grid.
    public static let secondsShownFor: Duration = .seconds(60)

    private var intent: Liveness?
    /// Conversations identified by the call that supplies the line's intent or step.
    public private(set) var inlineAgents: [InlineAgent] = []
    var retry: ModelRetryState?
    var runningAgents: Int
    var step: LiveStep?
    var stepStartedAt: Date?
    var stepWaitsOnAgents: Bool
    /// The session's turn ended while agents it started still run.
    var restsOnAgents = false
    var lastFrameAt: Date

    /// The ModelRetryState.errorClass of a provider's rate limit. Go writes
    /// it inline: llm/errorkind.go (ErrorKind.String).
    private static let rateLimitErrorClass = "rate_limit"

    /// The tools whose running step only waits on other work
    /// (trayLine.ts WAITING_TOOLS).
    private static let waitingTools: Set<String> = ["delegate", "delegate_send", "job_watch", "job_status", "job_list"]

    /// The facts for `thread`, or nil when it is neither working nor resting
    /// on agents it started. `timeline` is the thread's own
    /// (`SessionTranscript.timeline`). The count of running agents is the
    /// activity read's when it knows one, else the Board row's tally, else
    /// none.
    public init?(
        thread: ThreadModel, timeline: [TranscriptRow], activity: SessionActivitySummary?, rowRunningAgents: Int?
    ) {
        lastFrameAt = thread.lastFrameAt
        if let activity, activity.delegates.known {
            runningAgents = max(0, activity.delegates.active)
        } else {
            runningAgents = max(0, rowRunningAgents ?? 0)
        }
        stepWaitsOnAgents = false
        guard thread.status.type == ThreadStatusValue.active else {
            // A finished turn whose agents still run is in flight on their
            // behalf, and the line says only that: the turn's own steps are
            // over. A turn that awaits the person's reply or answer leaves the
            // line to that request.
            let rests = thread.status.type == ThreadStatusValue.idle || thread.status.type == ThreadStatusValue.awaiting
            guard rests, !thread.awaitingAnswer, !thread.askPending, runningAgents > 0 else { return nil }
            restsOnAgents = true
            return
        }
        retry = thread.modelRetry
        // The running turn lends its intent only while it is still open: a
        // finished turn the status has not caught up with says nothing.
        let running = thread.turns.last { $0.id == thread.runningTurnId && isInProgressStatus($0.status) }
        let current = running ?? thread.turns.last { $0.id == thread.activeTurnId } ?? thread.turns.last
        guard let current else { return }
        // The current turn's rows end the timeline, newest last.
        var newestStep: (activity: Activity, rowKey: String)?
        var writing = false
        for row in Self.steps(of: current.id, in: timeline) {
            switch row.content {
            case .activity(let activity):
                if running != nil, intent == nil, activity.family == .tool, let stated = activity.intent {
                    if activity.state == .running || (newestStep == nil && !writing && retry == nil) {
                        intent = .intent(stated, rowKey: row.key)
                        inlineAgents = thread.agentResolver.inlineAgents(for: activity.item)
                    }
                }
                if newestStep == nil, !writing, activity.state == .running { newestStep = (activity, row.key) }
            case .assistant(let message):
                if newestStep == nil, message.streaming { writing = true }
            default:
                break
            }
            if intent != nil { break }
        }
        if writing {
            step = .writing
        } else if let (newestStep, rowKey) = newestStep {
            switch newestStep.family {
            case .reasoning:
                step = .thinking
            case .tool, .unknown:
                step = .tool(newestStep.summary, rowKey: rowKey)
                if intent == nil { inlineAgents = thread.agentResolver.inlineAgents(for: newestStep.item) }
                stepStartedAt = newestStep.item.startedAt
                stepWaitsOnAgents = Self.waitingTools.contains(newestStep.toolName ?? "")
            }
        }
    }

    /// The rows of one turn, newest first, with clustered activities as
    /// their members. Stops at the first row of another turn, so it never
    /// walks the whole transcript.
    private static func steps(of turnId: String, in timeline: [TranscriptRow]) -> [TranscriptRow] {
        var rows: [TranscriptRow] = []
        for row in timeline.reversed() {
            var members = [row]
            if case .activity(let activity) = row.content, let clustered = activity.members, !clustered.isEmpty {
                // A cluster can reach back into the turn before.
                members = clustered.reversed()
            }
            for member in members {
                guard let rowTurn = member.turnId else { continue }
                if rowTurn != turnId { return rows }
                rows.append(member)
            }
        }
        return rows
    }

    private func silence(at now: Date) -> Duration {
        .seconds(max(0, now.timeIntervalSince(lastFrameAt)))
    }

    /// What the line reads at `now`. The first rule that matches wins, and
    /// the order is the contract.
    public func liveness(at now: Date) -> Liveness {
        if restsOnAgents { return .waitingOnAgents(runningAgents) }
        if let intent { return intent }
        let silence = silence(at: now)
        let stuck = SessionActivityRules.isStuck(silence: silence, runningSubagents: runningAgents)
        // A retry the hub reported explains the silence. A first attempt
        // waits for the quiet threshold, so one that resolves on its next try
        // never flashes by.
        if let retry, silence >= delegateQuietAfter || retry.attempt >= 2 {
            return .retrying(Liveness.Retry(
                cause: retry.errorClass == Self.rateLimitErrorClass ? .rateLimited : .providerError,
                attempt: retry.attempt,
                attemptCap: retry.attemptCap > 0 ? retry.attemptCap : nil,
                stuckFor: stuck ? silence : nil))
        }
        // Never while an agent runs: one inside a long model call sends
        // nothing for minutes.
        if stuck { return .stuck(silence: silence) }
        if runningAgents > 0, step == nil || stepWaitsOnAgents { return .waitingOnAgents(runningAgents) }
        if let step { return .step(step, startedAt: stepStartedAt) }
        return silence >= delegateQuietAfter ? .quiet(silence: silence) : .working
    }

    /// When the line would next read differently if no frame arrived, or
    /// nil when only a frame can change it. A shown silence counts whole
    /// seconds up to `secondsShownFor` and whole minutes after.
    public func nextChange(after now: Date) -> Date? {
        if intent != nil { return nil }
        let silence = silence(at: now)
        func at(_ duration: Duration) -> Date { lastFrameAt.addingTimeInterval(duration.seconds) }
        switch liveness(at: now) {
        case .intent:
            return nil
        case .quiet, .stuck:
            return at(Self.nextShown(after: silence))
        case .retrying(let retry):
            if retry.stuckFor != nil { return at(Self.nextShown(after: silence)) }
            return runningAgents > 0 ? nil : at(SessionActivityRules.stuckAfter)
        case .waitingOnAgents:
            return nil
        case .step:
            return runningAgents > 0 ? nil : at(SessionActivityRules.stuckAfter)
        case .working:
            if runningAgents > 0 { return retry == nil ? nil : at(delegateQuietAfter) }
            return at(delegateQuietAfter)
        }
    }

    /// The next silence at which a shown duration reads differently.
    private static func nextShown(after silence: Duration) -> Duration {
        let grid: Double = silence < secondsShownFor ? 1 : 60
        return .seconds((silence.seconds / grid).rounded(.down) * grid + grid)
    }
}

extension Duration {
    fileprivate var seconds: Double {
        Double(components.seconds) + Double(components.attoseconds) / 1e18
    }
}
