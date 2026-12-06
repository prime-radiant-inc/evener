import Foundation

// Ported from appwire-client/typescript/itemFailure.ts: did a settled
// transcript item fail, and is it still running? The projector, the rows and
// the run summary all read these, so one call can never classify two ways.

/// Whether a shell call exited nonzero. The daemon never fabricates an exit
/// code of 0, so a nonzero value is honest even when the item carries no
/// error. It is not a failure: a nonzero exit is common and expected, and
/// shows as a small mark on the call instead.
public func isNonZeroExit(_ exitCode: Int?) -> Bool {
    guard let exitCode else { return false }
    return exitCode != 0
}

/// The item's own status settled as a failure. The wire says "completed" even
/// for an errored tool call, so this is one signal of two.
public func hasFailureStatus(_ item: ItemModel) -> Bool {
    item.status == "failed" || item.status == "interrupted"
}

/// The item carries error text worth showing: present and not blank.
public func hasErrorText(_ item: ItemModel) -> Bool {
    guard let error = item.error else { return false }
    return !error.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
}

/// A settled call whose only problem is a nonzero exit. It must not read as
/// failed; the exit stays visible as a mark on the call.
public func isExitOnly(_ item: ItemModel) -> Bool {
    isNonZeroExit(item.exitCode) && !hasErrorText(item) && !hasFailureStatus(item)
}

/// A settled item failed when its result carried non-blank error text or its
/// own status settled as failed or interrupted. A nonzero exit alone is not a
/// failure.
public func hasItemFailure(_ item: ItemModel) -> Bool {
    hasErrorText(item) || hasFailureStatus(item)
}

/// The wire's one in-flight status word for turns and items.
public func isInProgressStatus(_ status: String?) -> Bool {
    status == "inProgress"
}

/// Whether an item is still in flight. The item's own status decides when it
/// has one; the turn's status covers an older or partial frame that has not
/// carried its item status yet.
public func isActiveItem(_ item: ItemModel, turnStatus: String?) -> Bool {
    isInProgressStatus(item.status) || (isInProgressStatus(turnStatus) && item.status == nil)
}

/// The status to show for a turn. A recorded open turn shows as running only
/// while it is the thread's running turn, and as interrupted otherwise, so a
/// turn a crash left open never shows as running forever. A display rule
/// only; never stored back into the model.
public func displayTurnStatus(_ turn: TurnModel, runningTurnId: String?) -> String {
    if !isInProgressStatus(turn.status) || turn.id == runningTurnId { return turn.status }
    return "interrupted"
}
