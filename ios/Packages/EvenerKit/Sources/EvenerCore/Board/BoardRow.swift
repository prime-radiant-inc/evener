import AppWireTypes
import Foundation

/// One session on the Board, as facts for a view to put into words: its
/// attention state and the reason behind it, whether it holds anything the
/// person has not seen, and what the hub says about it.
public struct BoardRow: Identifiable, Hashable, Sendable {
    /// The hub's row, for anything the facts below do not lift out.
    public let summary: NavigationSessionSummary
    public let state: BoardState
    /// Something is new since the person last looked: the unread dot.
    public let unseen: Bool
    /// Why the row is where it is; nil for a row with nothing to say (idle,
    /// shut down).
    public let reason: BoardReason?
    /// The last seven one-minute activity counts, oldest first, from a fresh
    /// activity read; nil when there is none.
    public let pulse: [Int]?

    public var id: String { summary.ref }
    public var ref: String { summary.ref }
    public var title: String { summary.title }
    public var project: String { summary.project }
    public var hostId: String { summary.hostId }
    public var band: BoardBand? { state.band }

    /// The title, when the row is about `session`. The hub takes a row's
    /// session id from its ref, which a Clear keeps while it puts another
    /// session behind it. So no row is about the session after a Clear.
    func title(of session: String) -> String? { summary.sessionId == session ? title : nil }

    /// A waiting session whose running subagents will wake it: work is in
    /// flight on its behalf, so it shows the working mark and pulse.
    public var waitsOnRunningSubagents: Bool {
        guard state == .waiting, case .runningSubagents = reason else { return false }
        return true
    }

    /// The opening of the agent's last message, when the hub sent one.
    public var lastMessage: String? { summary.lastMessage.isEmpty ? nil : summary.lastMessage }
    /// The first question of a pending ask: its text, options, and how many
    /// questions the ask holds.
    public var question: NavigationQuestion? { summary.question }
    /// What a pending approval asks for, when the hub says.
    public var approval: BoardApproval? {
        guard !summary.approvalTool.isEmpty || !summary.approvalTarget.isEmpty else { return nil }
        return BoardApproval(tool: summary.approvalTool, target: summary.approvalTarget)
    }
    /// Why the session failed, when its daemon summarized it.
    public var failure: NavigationFailure? { summary.failure }

    public var createdAt: Date? { HubTimestamp.date(summary.createdAt) }
    public var updatedAt: Date? { HubTimestamp.date(summary.updatedAt) }
    public var turnEndedAt: Date? { HubTimestamp.date(summary.turnEndedAt) }
}

/// The tool a pending approval was denied and the path it asked for.
public struct BoardApproval: Hashable, Sendable {
    public let tool: String
    public let target: String
}

/// Why a row is where it is, as `whyLine` in
/// `appwire-client/typescript/state/navigation/liveAttention.ts` decides it.
public enum BoardReason: Hashable, Sendable {
    /// A model call waits out a provider's usage limit until this instant.
    /// The wait is still live once the instant has passed, until the daemon
    /// clears it.
    case quotaWait(resumesAt: Date)
    /// The state itself: failed, a question, an approval, a warning, or a
    /// restart need. The row's `question`, `approval`, and `failure` carry
    /// the details.
    case attention(BoardState)
    case runningSubagents(Int)
    /// A working session with no update for this long, and no subagent
    /// running.
    case stuck(silence: Duration)
    case quiet(silence: Duration)
    /// What the session last set out to do.
    case intent(String)
    /// What a running job says it is for.
    case jobIntent(String)
    /// The command a running job runs, when it stated no intent.
    case jobCommand(String)
    /// The armed watches that will wake a resting session, by count.
    case armedWatches(Int)
    /// Working, with nothing more to say.
    case working
}

/// Live split into its four bands, each in its order.
public struct BoardBands: Hashable, Sendable {
    public var needsYou: [BoardRow] = []
    public var working: [BoardRow] = []
    public var waiting: [BoardRow] = []
    public var idle: [BoardRow] = []

    public init() {}

    public subscript(band: BoardBand) -> [BoardRow] {
        switch band {
        case .needsYou: needsYou
        case .working: working
        case .waiting: waiting
        case .idle: idle
        }
    }
}

/// Turns the hub's rows into Board rows: the approvals the needs_you
/// section implies, the seen state, and the activity read.
struct BoardClassifier {
    private let approvals: [String: NavigationSessionSummary]
    let isSeen: (NavigationSessionSummary) -> Bool
    let movedSinceSeen: (NavigationSessionSummary) -> Bool
    /// A fresh activity read's entry for a ref, and how long ago it was read.
    let activity: (String) -> SessionActivity?
    let sinceRead: Duration

    init(
        needsYouSection: [NavigationSessionSummary] = [],
        isSeen: @escaping (NavigationSessionSummary) -> Bool = { _ in true },
        movedSinceSeen: @escaping (NavigationSessionSummary) -> Bool = { _ in false },
        activity: @escaping (String) -> SessionActivity? = { _ in nil },
        sinceRead: Duration = .zero
    ) {
        approvals = Attention.approvalRows(needsYouSection)
        self.isSeen = isSeen
        self.movedSinceSeen = movedSinceSeen
        self.activity = activity
        self.sinceRead = sinceRead
    }

    /// Live and Needs You refresh independently. Use the request's tool and
    /// target together, without letting an older request resurrect a resolved approval.
    private func applySectionApproval(to summary: inout NavigationSessionSummary) -> Bool {
        guard let request = approvals[summary.ref], request.sessionId == summary.sessionId else { return false }
        let sourceDate = HubTimestamp.milliseconds(request.updatedAt)
        let liveDate = HubTimestamp.milliseconds(summary.updatedAt)
        if let sourceDate, let liveDate, sourceDate < liveDate { return false }
        if !request.approvalTool.isEmpty || !request.approvalTarget.isEmpty,
            (summary.approvalTool.isEmpty && summary.approvalTarget.isEmpty) || (sourceDate ?? 0) > (liveDate ?? 0) {
            summary.approvalTool = request.approvalTool
            summary.approvalTarget = request.approvalTarget
        }
        return true
    }

    func row(_ source: NavigationSessionSummary) -> BoardRow {
        var summary = source
        let sectionApproval = applySectionApproval(to: &summary)
        let state = Attention.boardState(summary, approval: sectionApproval)
        let read = activity(summary.ref)
        return BoardRow(
            summary: summary,
            state: state,
            unseen: Attention.unseen(summary, state: state, seen: isSeen(summary), moved: movedSinceSeen(summary)),
            reason: reason(summary, state, read),
            pulse: read?.minutes
        )
    }

    /// A stuck row floats to the top of Working.
    func isStuck(_ summary: NavigationSessionSummary) -> Bool {
        guard let read = activity(summary.ref), case .stuck = SessionActivityRules.quiet(read, sinceRead: sinceRead)
        else { return false }
        return true
    }

    private func reason(_ row: NavigationSessionSummary, _ state: BoardState, _ read: SessionActivity?) -> BoardReason? {
        if let resumesAt = HubTimestamp.date(row.failure?.resumesAt) { return .quotaWait(resumesAt: resumesAt) }
        switch state {
        case .working:
            guard let read else { return workingFallback(row) }
            if read.runningSubagents > 0 { return .runningSubagents(read.runningSubagents) }
            switch SessionActivityRules.quiet(read, sinceRead: sinceRead) {
            case .stuck(let silence): return .stuck(silence: silence)
            case .quiet(let silence): return .quiet(silence: silence)
            case nil: return intentOrJob(row, latestIntent: read.latestIntent)
            }
        case .failed, .question, .approval, .awaitingAnswer, .warning, .restartNeeded:
            return .attention(state)
        case .waiting:
            return waitingReason(row)
        case .idle, .shutDown:
            return nil
        }
    }

    /// What will wake a resting row, from the evidence the row itself
    /// carries: the same sources the wake facts read. Running subagents lead
    /// (a person can watch them finish), then the running job's intent or
    /// command, then the armed watches; a wake fact the row cannot name says
    /// only that it waits.
    private func waitingReason(_ row: NavigationSessionSummary) -> BoardReason? {
        let running = row.subagents?.running ?? 0
        if running > 0 { return .runningSubagents(running) }
        if !row.runningJobIntent.isEmpty { return .jobIntent(row.runningJobIntent) }
        if !row.runningJobCommand.isEmpty { return .jobCommand(row.runningJobCommand) }
        if row.armedWatchCount > 0 { return .armedWatches(row.armedWatchCount) }
        return nil
    }

    /// With no activity read, the row's own subagent tally stands in.
    private func workingFallback(_ row: NavigationSessionSummary) -> BoardReason {
        let running = row.subagents?.running ?? 0
        if running > 0 { return .runningSubagents(running) }
        return intentOrJob(row, latestIntent: "")
    }

    private func intentOrJob(_ row: NavigationSessionSummary, latestIntent: String) -> BoardReason {
        if !latestIntent.isEmpty { return .intent(latestIntent) }
        if !row.runningJobIntent.isEmpty { return .jobIntent(row.runningJobIntent) }
        if !row.runningJobCommand.isEmpty { return .jobCommand(row.runningJobCommand) }
        return .working
    }

    /// Splits Live into the four bands. A needs_you row joins when Live's
    /// loaded pages do not hold it yet, so a session that needs the person is
    /// never hidden behind paging; a row in both keeps its Live copy. Working
    /// holds the sessions whose own turn runs, in the hub's order except that
    /// stuck rows float to the top. Waiting holds the rests that will wake,
    /// newest finished turn first.
    func bands(live: [NavigationSessionSummary], needsYou: [NavigationSessionSummary]) -> BoardBands {
        var seenRefs: Set<String> = []
        var rows: [NavigationSessionSummary] = []
        for summary in live + needsYou where seenRefs.insert(summary.ref).inserted {
            rows.append(summary)
        }
        var bands = BoardBands()
        var stuck: [BoardRow] = []
        var waiting: [BoardRow] = []
        var unavailable: [BoardRow] = []
        let liveRefs = Set(live.map(\.ref))
        for summary in rows {
            let item = row(summary)
            switch item.band {
            case .needsYou: bands.needsYou.append(item)
            case .working:
                if isStuck(summary) {
                    stuck.append(item)
                } else {
                    bands.working.append(item)
                }
            // A waiting rest's turn is over, so stuck never lifts it.
            case .waiting: waiting.append(item)
            case .idle: bands.idle.append(item)
            case nil:
                if liveRefs.contains(item.ref) { unavailable.append(item) }
            }
        }
        bands.working = stuck + bands.working
        bands.waiting = waiting.sorted(by: Self.newestEndedFirst)
        bands.needsYou.sort { a, b in
            let rankA = Attention.needsYouRank(a.summary, a.state)
            let rankB = Attention.needsYouRank(b.summary, b.state)
            if rankA != rankB { return rankA < rankB }
            let timeA = Attention.updated(a.summary)
            let timeB = Attention.updated(b.summary)
            if timeA != timeB { return timeA < timeB }
            return a.ref < b.ref
        }
        bands.idle.sort(by: Self.newestEndedFirst)
        bands.idle += unavailable
        return bands
    }

    private static func newestEndedFirst(_ a: BoardRow, _ b: BoardRow) -> Bool {
        let timeA = Attention.ended(a.summary)
        let timeB = Attention.ended(b.summary)
        if timeA != timeB { return timeA > timeB }
        return a.ref < b.ref
    }
}
