import AppWireTypes
import Foundation

/// The attention class of a session: which mark it shows and which band it
/// sits in. Port of `appwire-client/typescript/sessionAttention.ts`.
public enum BoardState: Hashable, Sendable {
    case failed
    case question
    case approval
    case awaitingAnswer
    case warning
    case restartNeeded
    case working
    case waiting
    case idle
    case shutDown

    /// The Board band a state sits in; nil for a shut-down session, which
    /// only Projects lists.
    public var band: BoardBand? {
        switch self {
        case .failed, .question, .approval, .awaitingAnswer, .warning, .restartNeeded: .needsYou
        case .working: .working
        case .waiting: .idle
        case .idle: .idle
        case .shutDown: nil
        }
    }

    /// Whether someone has to look, as opposed to working, waiting, idle,
    /// shut down, or failed.
    public var needsYou: Bool {
        switch self {
        case .question, .approval, .awaitingAnswer, .warning, .restartNeeded: true
        case .failed, .working, .waiting, .idle, .shutDown: false
        }
    }
}

/// The Board's three bands, in the one order every screen reads them.
public enum BoardBand: Hashable, Sendable, CaseIterable {
    case needsYou
    case working
    case idle
}

/// An active background turn can briefly interrupt the same unanswered request.
/// Its row shows Working while the outstanding alert retains its original state.
struct BoardAlertBaseline {
    private var previous: [String: BoardState]?

    func contains(_ row: BoardRow) -> Bool { previous?[row.ref] == row.state }

    mutating func update(_ bands: BoardBands) -> [BoardRow] {
        let fresh = previous.map { before in bands.needsYou.filter { before[$0.ref] != $0.state } } ?? []
        var current = Dictionary(uniqueKeysWithValues: bands.needsYou.map { ($0.ref, $0.state) })
        for row in bands.working where row.summary.awaitingAnswer && previous?[row.ref] == .awaitingAnswer {
            current[row.ref] = .awaitingAnswer
        }
        previous = current
        return fresh
    }
}

/// The facts around a wire state that decide its class.
struct AttentionFacts {
    var askPending = false
    var approvalPending = false
    var awaitingAnswer = false
    /// A live child is running.
    var runningChildren = false
    /// The hub's own wake fact: the row's session owns a non-agent job, a
    /// live child or an armed watch that will wake it
    /// (NavigationSessionSummary's wake_pending). Absent from an older hub.
    var wakePending = false
    /// A non-agent job the row's session owns is still running
    /// (running_job_count): the old-hub stand-in for wakePending.
    var runningJobs = false
    /// An armed watch on the row's own session will wake it
    /// (armed_watch_count): the old-hub stand-in for wakePending.
    var armedWatches = false
    /// The row's source cannot be reached, whatever state it last reported.
    var offline = false
}

/// The session-state vocabulary the navigation summary uses
/// (`hubcore.NormalizeState`); the wire carries it as a plain string.
/// `errored` and `ended` are written inline in
/// cmd/evener-hub/internal/hubcore/tree.go:575, 582-585; the rest are
/// appwire's thread status constants.
enum WireSessionState {
    static let active = ThreadStatusType.active
    static let awaiting = ThreadStatusType.awaiting
    static let warning = ThreadStatusType.warning
    static let restartRequired = ThreadStatusType.restartRequired
    static let errored = "errored"
    static let ended = "ended"
    static let notLoaded = ThreadStatusType.notLoaded
    static let closed = ThreadStatusType.closed
    static let systemError = ThreadStatusType.systemError
}

enum Attention {
    /// Maps the raw thread-status vocabulary onto the navigation one:
    /// closed is ended and systemError is errored.
    static func normalize(_ state: String) -> String {
        switch state {
        case WireSessionState.closed: WireSessionState.ended
        case WireSessionState.systemError: WireSessionState.errored
        default: state
        }
    }

    // A failure, a restart need, and a session that ended or never loaded
    // cannot be answered by an approval.
    private static let outranksApproval: Set<String> = [
        WireSessionState.errored, WireSessionState.restartRequired, WireSessionState.ended,
        WireSessionState.notLoaded,
    ]

    /// A session waiting on a person to allow or deny a sandbox escalation.
    /// The escalation blocks the turn mid-tool, so the state stays active.
    /// Mirrors `hubapi.AttentionState`.
    static func approvalWaiting(state: String, approvalPending: Bool) -> Bool {
        approvalPending && !outranksApproval.contains(normalize(state))
    }

    /// Offline, failed, restart needed, shut down, then a blocking warning,
    /// a question, an approval, an awaited reply, working. Below those, any
    /// wake fact decides a rest: a session whose turn ended but owns a job, a
    /// live child, an armed watch or the hub's wake_pending flag is waiting
    /// (it will wake on its own), while a nonblocking warning with live work
    /// behind it keeps the working presentation it has always had. A rest
    /// with no wake fact is idle. A wake fact never decides a needs-you
    /// class, and a failed child never decides the parent's. An awaiting
    /// turn with no pending question and no awaited reply merely finished,
    /// so it rests.
    static func state(_ wireState: String, _ facts: AttentionFacts = AttentionFacts()) -> BoardState {
        if facts.offline { return .shutDown }
        let state = normalize(wireState)
        let decisive = decisiveState(state)
        if let decisive, decisive != .warning || facts.askPending || facts.approvalPending || facts.awaitingAnswer { return decisive }
        if state == WireSessionState.awaiting, facts.askPending { return .question }
        if facts.approvalPending { return .approval }
        if state == WireSessionState.awaiting, facts.awaitingAnswer { return .awaitingAnswer }
        if state == WireSessionState.active { return .working }
        // Any wake fact decides a rest: waiting for the rests the hub counts
        // (idle and the bare awaiting finish), working for a nonblocking
        // warning, whose live background work stays what is happening.
        let wake = facts.wakePending || facts.runningJobs || facts.armedWatches || facts.runningChildren
        if wake { return decisive == .warning ? .working : .waiting }
        return decisive ?? .idle
    }

    private static func decisiveState(_ state: String) -> BoardState? {
        switch state {
        case WireSessionState.errored: .failed
        case WireSessionState.restartRequired: .restartNeeded
        case WireSessionState.warning: .warning
        case WireSessionState.ended, WireSessionState.notLoaded: .shutDown
        default: nil
        }
    }

    // The states that put a session in the hub's needs_you section on their
    // own.
    private static let explained: Set<String> = [
        WireSessionState.awaiting, WireSessionState.warning, WireSessionState.restartRequired,
        WireSessionState.errored,
    ]

    /// The rows of the needs_you section that are there for an approval: a
    /// hub that predates `approval_pending` promotes them without saying so,
    /// leaving their state active.
    static func approvalRows(_ needsYouSection: [NavigationSessionSummary]) -> [String: NavigationSessionSummary] {
        var requests: [String: NavigationSessionSummary] = [:]
        for row in needsYouSection where boardState(row, approval: !explained.contains(row.state)) == .approval {
            requests[row.ref] = row
        }
        return requests
    }

    /// The running subagents a row's tally shows: only a live root carries
    /// one, and done subagents are history.
    static func runningSubagentsToShow(_ row: NavigationSessionSummary) -> Int {
        guard row.live, let tally = row.subagents, tally.running != 0 || tally.failed != 0 else { return 0 }
        return tally.running
    }

    static func boardState(_ row: NavigationSessionSummary, approval: Bool) -> BoardState {
        state(
            row.state,
            AttentionFacts(
                askPending: row.askPending,
                approvalPending: approval || row.approvalPending,
                awaitingAnswer: row.awaitingAnswer,
                runningChildren: row.kind == NavigationCodec.sessionKind && runningSubagentsToShow(row) > 0,
                wakePending: row.wakePending,
                runningJobs: row.runningJobCount > 0,
                armedWatches: row.armedWatchCount > 0,
                offline: row.offline
            ))
    }

    /// The unread dot: only a live session that has run, and whenever
    /// anything is new since the person last looked. A session mid-turn reads
    /// the hub alone (a turn end with this device's pending marks applied, or
    /// motion after its seen mark). An archived session gets no dot.
    static func unseen(_ row: NavigationSessionSummary, state: BoardState, seen: Bool, moved: Bool) -> Bool {
        if !row.live || row.dormant || state == .shutDown { return false }
        if row.archived { return false }
        if state == .working || row.state == WireSessionState.active {
            return (HubTimestamp.milliseconds(row.turnEndedAt) != nil && !seen) || moved
        }
        return !seen || moved
    }

    // MARK: Band order

    /// A row's last update in ms; an unreadable one sorts as the oldest.
    static func updated(_ row: NavigationSessionSummary) -> Int64 {
        HubTimestamp.milliseconds(row.updatedAt) ?? 0
    }

    /// When the row's turn ended, else its last update.
    static func ended(_ row: NavigationSessionSummary) -> Int64 {
        HubTimestamp.milliseconds(row.turnEndedAt) ?? updated(row)
    }

    /// Failed leads, then a request for a reply or approval, then a warning
    /// or restart need, regardless of age. A warning that also carries a
    /// request keeps its mark but is blocked on the person, so
    /// it reads the flags directly; a restart need outranks an approval.
    static func needsYouRank(_ row: NavigationSessionSummary, _ state: BoardState) -> Int {
        if state == .failed { return 0 }
        if row.askPending || row.awaitingAnswer || approvalWaiting(state: row.state, approvalPending: row.approvalPending)
            || state == .approval
        {
            return 1
        }
        return 2
    }
}
