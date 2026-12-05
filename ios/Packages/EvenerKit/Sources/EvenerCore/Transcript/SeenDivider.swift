import Foundation

// The boundary between what this device has shown of a session and what
// arrived while the person was away. Ported from the web's
// panes/session/transcript/flow/useSeenDivider.ts (boundaryFor,
// latestSettledTurnId, unseenOpeningTurnId, isDormantTranscript). The
// watermark is the latest settled turn when the person leaves; storing it
// and deciding once per open are the conversation store's job.

/// Where the "new since you were here" divider goes.
public struct SeenBoundary: Hashable, Sendable {
    /// The first turn not shown to its end, or nil for no divider.
    public var dividerTurnId: String?
    /// Whether that turn had finished when the session opened: only a
    /// finished unseen reply is a place to open at.
    public var settled: Bool

    public static let none = SeenBoundary(dividerTurnId: nil, settled: false)

    public init(dividerTurnId: String?, settled: Bool) {
        self.dividerTurnId = dividerTurnId
        self.settled = settled
    }

    /// The boundary after `watermark`, the turn last seen to its end. A
    /// watermark not among the loaded turns places no boundary rather than a
    /// guess.
    public init(watermark: String?, turns: [TurnModel], runningTurnId: String?) {
        guard let watermark, let seen = turns.firstIndex(where: { $0.id == watermark }), seen + 1 < turns.count else {
            self = .none
            return
        }
        let next = turns[seen + 1]
        self.init(dividerTurnId: next.id, settled: isSettledTurn(next, runningTurnId: runningTurnId))
    }

    /// The turn a session opens at instead of its live end: a finished reply
    /// not yet shown, when the person wants that, nothing waits for them at
    /// the live end (a question or an approval), and they have no place of
    /// their own up the transcript to return to.
    public func openingTurnId(
        openAtUnread: Bool, somethingPending: Bool, retainedAwayFromEnd: Bool
    ) -> String? {
        guard openAtUnread, settled, !somethingPending, !retainedAwayFromEnd else { return nil }
        return dividerTurnId
    }
}

private func isSettledTurn(_ turn: TurnModel, runningTurnId: String?) -> Bool {
    !isInProgressStatus(displayTurnStatus(turn, runningTurnId: runningTurnId))
}

/// The latest turn no longer in progress: what a reader leaving now has
/// seen to its end, and so the watermark to store.
public func latestSettledTurnId(_ turns: [TurnModel], runningTurnId: String?) -> String? {
    turns.last { isSettledTurn($0, runningTurnId: runningTurnId) }?.id
}

/// A transcript with nothing in it yet but, at most, the system prelude: no
/// boundary is decided from it.
public func isDormantTranscript(_ turns: [TurnModel]) -> Bool {
    turns.isEmpty || (turns.count == 1 && turns[0].id == systemPreludeTurnID)
}
