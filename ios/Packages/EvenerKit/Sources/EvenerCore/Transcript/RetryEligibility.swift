import Foundation

// Ported from appwire-client/typescript/retryEligibility.ts,
// turnContinuation.ts (isLatestRetryTurn, TURN_CONTINUATION_TEXT) and
// state/mutation/pendingEntries.ts (ownPendingTurnInput). Retry is offered on
// the latest canonical turn's own failure, with no unresolved input of this
// client's and a loaded pending projection.

/// What a failed turn's Retry sends: a new message asking the agent to
/// continue.
public let turnContinuationText = "continue"

/// Whether Retry on a failure row may act, and if not why. Precedence is part
/// of the contract: the first failing fact names the answer.
public enum RetryEligibility: Hashable, Sendable {
    case allowed
    /// Hide the action: the failure is not the conversation's live tail.
    case notLatestTurn
    /// Hide the action: the turn no longer carries the failure.
    case clickedTurnNotFailed
    /// Hide the action: nothing is bound to send the continuation.
    case noLiveService
    /// Disable the action: this client already has input in flight.
    case pendingInputOwned
    /// Disable the action: this client's pending input is not known yet.
    case pendingNotReady

    /// `pending` is this client's not-yet-recorded input, nil until it is
    /// known; `serviceReady` is whether a live connection can send. Only a
    /// send or queue blocks Retry (ownPendingTurnInput); a steer, drain or
    /// promote changes the turn underway and does not.
    public init(
        failedTurnId: String, thread: ThreadModel, turnFailed: Bool, pending: [PendingInput]?, serviceReady: Bool
    ) {
        if !isLatestRetryTurn(thread, failedTurnId: failedTurnId) {
            self = .notLatestTurn
        } else if !turnFailed {
            self = .clickedTurnNotFailed
        } else if !serviceReady {
            self = .noLiveService
        } else if (pending ?? []).contains(where: \.kind.startsTurn) {
            self = .pendingInputOwned
        } else if pending == nil {
            self = .pendingNotReady
        } else {
            self = .allowed
        }
    }
}

/// Whether `failedTurnId` is the conversation's live tail: history that is
/// invalidated or failed cannot say; a different running turn vetoes; an
/// active status with no running turn is incoherent and vetoes; otherwise
/// the last display turn is the tail.
public func isLatestRetryTurn(_ thread: ThreadModel, failedTurnId: String) -> Bool {
    if thread.history?.invalidatedAtGeneration != nil || thread.history?.failed != nil { return false }
    if let running = thread.runningTurnId, running != failedTurnId { return false }
    if thread.runningTurnId == nil && thread.status.type == "active" { return false }
    return thread.turns.last?.id == failedTurnId
}
