import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/stableDelegate.ts (activity instants,
// the projector's join), activityData.ts (the failure predicates),
// sessionActivity.ts (the intent bound) and delegateDetails.ts (timing).
// Wire strings the generator does not carry are named here once, each with
// the Go declaration it mirrors.

/// appwire.MaxIntentRunes: the longest stated intent the wire admits.
let maxIntentCodePoints = AppWireTypes.maxIntentRunes

/// An intent within the wire's bound, counted in Unicode scalars (Go runes).
func intentWithinBound(_ value: String) -> Bool {
    value.unicodeScalars.count <= maxIntentCodePoints
}

/// An RFC3339Nano activity timestamp as whole seconds since the epoch (offset
/// applied) and fractional nanoseconds, so two values order exactly as the
/// projector's time.Time does.
struct ActivityInstant: Comparable, Sendable {
    let seconds: Int64
    let nanos: Int

    static func < (lhs: Self, rhs: Self) -> Bool {
        lhs.seconds != rhs.seconds ? lhs.seconds < rhs.seconds : lhs.nanos < rhs.nanos
    }
}

/// Parses `value` the way Go's time.RFC3339Nano does, or nil: a looser shape,
/// a leap second, or a calendar-invalid day never orders against a real value.
func activityInstant(_ value: String) -> ActivityInstant? {
    let pattern = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?(Z|([+-])(\d{2}):(\d{2}))$/
    guard let match = value.wholeMatch(of: pattern),
        let year = Int(match.1), let month = Int(match.2), let day = Int(match.3),
        let hour = Int(match.4), let minute = Int(match.5), let second = Int(match.6)
    else { return nil }
    guard (1...12).contains(month), (1...31).contains(day), hour <= 23, minute <= 59, second <= 59 else { return nil }
    var offset = 0
    if let sign = match.9, let offsetHour = match.10.flatMap({ Int($0) }), let offsetMinute = match.11.flatMap({ Int($0) }) {
        guard offsetHour <= 23, offsetMinute <= 59 else { return nil }
        offset = (sign == "-" ? -1 : 1) * (offsetHour * 3600 + offsetMinute * 60)
    }
    var calendar = Calendar(identifier: .gregorian)
    calendar.timeZone = TimeZone(identifier: "UTC")!
    let components = DateComponents(year: year, month: month, day: day, hour: hour, minute: minute, second: second)
    guard let date = calendar.date(from: components),
        calendar.dateComponents([.year, .month, .day], from: date) == DateComponents(year: year, month: month, day: day)
    else { return nil }
    let fraction = match.7.map(String.init) ?? ""
    let nanos = Int(String((fraction + "000000000").prefix(9))) ?? 0
    return ActivityInstant(seconds: Int64(date.timeIntervalSince1970.rounded()) - Int64(offset), nanos: nanos)
}

/// internal/appprojector.delegateActivityAfter: a blank candidate never wins, a
/// blank current loses to any non-blank candidate, and otherwise the candidate
/// wins only when both parse and it is strictly later.
func activityAfter(_ candidate: String, _ current: String) -> Bool {
    if candidate.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return false }
    if current.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return true }
    guard let candidateAt = activityInstant(candidate), let currentAt = activityInstant(current) else { return false }
    return candidateAt > currentAt
}

/// The projector's join for one delegate: `incomingWins` picks the snapshot
/// fields, while latestActivityAt is the later of the two, so a lower revision
/// may advance it and a higher one never moves it backward.
func joinDelegateState(_ incoming: SessionDelegate, _ current: SessionDelegate, incomingWins: Bool) -> SessionDelegate {
    var winner = incomingWins ? incoming : current
    let other = incomingWins ? current : incoming
    if activityAfter(other.latestActivityAt, winner.latestActivityAt) {
        winner.latestActivityAt = other.latestActivityAt
    }
    return winner
}

// MARK: Failure vocabulary

/// The outcome agent/jobs_activity.go derives for a failed shell job
/// (appwire.lifecycle.go's job outcome class "failure").
let failedJobOutcome = "failure"

/// Delegate outcomes in appwire's delegateOutcome machine with class failed.
private let failedDelegateOutcomes: Set<String> = [DelegateOutcome.failed.rawValue, DelegateOutcome.exhausted.rawValue]

/// Job statuses in appwire's job machine with class failed.
private let failedJobStatuses: Set<String> = [
    JobStatus.commandExitedNonzero.rawValue, JobStatus.commandKilled.rawValue,
    JobStatus.failed.rawValue, JobStatus.exhausted.rawValue,
]

/// Delegate run statuses in appwire's delegateRun machine with class failed.
private let failedDelegateRunStatuses: Set<String> = [
    DelegateRunStatus.failed.rawValue, DelegateRunStatus.exhausted.rawValue,
]

/// The word the transcript's failure vocabulary uses outside any lifecycle
/// machine (activityData.ts isActivityFailure).
private let transcriptErrorStatus = "error"

func isFailedJobOutcome(_ outcome: String) -> Bool {
    outcome == failedJobOutcome
}

func isFailedDelegateOutcome(_ outcome: String) -> Bool {
    failedDelegateOutcomes.contains(outcome)
}

/// A failure by outcome, or, for a reader with no outcome, by status.
func isActivityFailure(outcome: String, status: String) -> Bool {
    if isFailedJobOutcome(outcome) || isFailedDelegateOutcome(outcome) { return true }
    let normalized = status.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if normalized.isEmpty { return false }
    return normalized == transcriptErrorStatus || failedJobStatuses.contains(normalized)
        || failedDelegateRunStatuses.contains(normalized)
}

/// The statuses a stop records: a parent's stop settles a run as stopped, the
/// user's as cancelled (agent/internal/delegatestore and jobstore record.go).
private let stoppedStatuses: Set<String> = [DelegateRunStatus.stopped.rawValue, DelegateRunStatus.cancelled.rawValue]

func isStoppedStatus(_ status: String) -> Bool {
    stoppedStatuses.contains(status)
}

// MARK: Timing

/// delegateDetails.ts RUNNING_QUIET_AFTER_MS: how long a running delegate may
/// stay silent before it reads as quiet.
public let delegateQuietAfter: Duration = .seconds(20)

/// How long a delegate has run and been quiet, measured at one instant.
public struct DelegateTiming: Hashable, Sendable {
    public var startedAt: Date?
    /// Only for a terminal run: a resumed run can carry its previous run's end.
    public var endedAt: Date?
    /// A terminal run's length, or a running one's age.
    public var duration: Duration?
    /// A running delegate's silence, measured only when the hub sent activity
    /// evidence of its own.
    public var quietFor: Duration?
    public var terminal: Bool
}

/// Port of delegateDetails.ts delegateTiming over the read row, which carries
/// no frozen snapshot durations: a terminal run is measured end minus start; a
/// running one from its start to `now`, and its silence from the newer of its
/// start and its latest activity.
public func delegateTiming(_ delegate: SessionDelegate, now: Date) -> DelegateTiming {
    let started = hubDate(delegate.runStartedAt)
    let ended = hubDate(delegate.runEndedAt)
    var timing = DelegateTiming(startedAt: started, terminal: delegate.terminal)
    if delegate.terminal {
        timing.endedAt = ended
        if let started, let ended, ended >= started { timing.duration = .seconds(ended.timeIntervalSince(started)) }
        return timing
    }
    if let started { timing.duration = elapsed(from: started, to: now) }
    guard !delegate.latestActivityAt.isEmpty else { return timing }
    let latest = hubDate(delegate.latestActivityAt)
    let anchor: Date? = switch (latest, started) {
    case (let latest?, let started?): max(latest, started)
    case (let latest?, nil): latest
    case (nil, let started?): started
    case (nil, nil): nil
    }
    if let anchor { timing.quietFor = elapsed(from: anchor, to: now) }
    return timing
}

private func elapsed(from then: Date, to now: Date) -> Duration {
    .seconds(max(0, now.timeIntervalSince(then)))
}

/// An ISO 8601 instant the hub wrote, with or without fractional seconds.
public func hubDate(_ value: String) -> Date? {
    guard !value.isEmpty else { return nil }
    if let date = try? Date.ISO8601FormatStyle(includingFractionalSeconds: true).parse(value) { return date }
    return try? Date.ISO8601FormatStyle().parse(value)
}
