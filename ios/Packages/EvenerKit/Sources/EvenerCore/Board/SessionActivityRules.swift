import AppWireTypes

/// The Quiet and May be stuck rules and the activity read's validation, port
/// of `appwire-client/typescript/sessionActivity.ts`.
public enum SessionActivityRules {
    /// A working session reads quiet after three minutes without transcript
    /// motion.
    public static let quietAfter: Duration = .seconds(3 * 60)
    /// A working session reads stuck after ten.
    public static let stuckAfter: Duration = .seconds(10 * 60)
    /// The wire's bound on a session's latest tool intent, in Unicode code
    /// points (`appwire.MaxIntentRunes`).
    public static let maxIntentCodePoints = AppWireTypes.maxIntentRunes

    /// Ten minutes of silence, and never while a subagent runs: a subagent
    /// inside one long model call sends nothing for minutes.
    public static func isStuck(silence: Duration, runningSubagents: Int) -> Bool {
        runningSubagents == 0 && silence >= stuckAfter
    }

    static func intentWithinBound(_ value: String) -> Bool {
        value.unicodeScalars.count <= maxIntentCodePoints
    }

    /// The sessions of an activity read that are well formed. A malformed
    /// entry is dropped alone, so one bad row never blanks every meter.
    static func validSessions(_ response: ActivityReadResponse) -> [SessionActivity] {
        response.sessions.filter { session in
            !session.ref.isEmpty && session.ref.utf16.count <= 1024
                && !session.minutes.isEmpty && session.minutes.count <= 60 && session.minutes.allSatisfy { $0 >= 0 }
                && session.runningSubagents >= 0 && (session.quietForMs ?? 0) >= 0
                && intentWithinBound(session.latestIntent) && session.lastMovedAt >= 0
        }
    }

    public enum Quiet: Equatable, Sendable {
        case quiet(for: Duration)
        case stuck(for: Duration)
    }

    /// Whether a working session reads quiet or stuck `sinceRead` after the
    /// read that returned `activity`; nil when it reads neither. The hub
    /// withholds the quiet time while the session is not working or any of
    /// its subagents runs, and so does this.
    public static func quiet(_ activity: SessionActivity, sinceRead: Duration) -> Quiet? {
        guard let quietForMs = activity.quietForMs, activity.runningSubagents == 0 else { return nil }
        let silence = Duration.milliseconds(quietForMs) + max(.zero, sinceRead)
        if isStuck(silence: silence, runningSubagents: activity.runningSubagents) { return .stuck(for: silence) }
        if silence >= quietAfter { return .quiet(for: silence) }
        return nil
    }
}
