import AppWire
import AppWireTypes
import Foundation

/// Why an activity read failed, as a fact a view can word.
public enum ActivityFailure: Equatable, Sendable {
    /// The hub answered with an error.
    case hub(WireCallError)
    /// No answer arrived.
    case connection(HubConnectionError)
    /// The answer, or the subscription it needed, could not be used.
    case unreadable

    init(_ error: any Error) {
        switch error {
        case let error as WireCallError: self = .hub(error)
        case let error as HubConnectionError: self = .connection(error)
        default: self = .unreadable
        }
    }

    var wireError: WireCallError? {
        if case .hub(let error) = self { return error }
        return nil
    }
}

extension WireCallError {
    func hasInfo(_ info: ErrorInfo) -> Bool {
        evenerErrorInfo == info.rawValue
    }
}

/// The read cannot succeed against this source as it stands: the method or
/// resource is missing, the hub needs a newer client, the session was deleted,
/// or the action is unavailable with no automatic retry. Port of
/// sessionActivityStore.ts unavailableError, without its "thread not found"
/// arm: the hub marks that case only in the message, and messages are never
/// matched.
func isUnavailableActivityError(_ error: any Error) -> Bool {
    guard let wire = error as? WireCallError else { return false }
    if wire.hasInfo(.methodNotFound) || wire.hasInfo(.resourceNotFound) || wire.hasInfo(.upgradeRequired) {
        return true
    }
    if wire.mutationOutcome == .targetDeleted { return true }
    return wire.hasInfo(.actionUnavailable) && wire.retryDisposition != .automatic
}

/// A refusal no retry can cure: unavailable, or a request the hub rejected as
/// malformed. A stale activity cursor is the one invalid-params refusal that a
/// fresh walk cures. Port of sessionActivityStore.ts permanentError; the hub
/// stamps invalid requests, invalid params and unknown methods with the
/// `invalidParams` and `methodNotFound` discriminators, which this reads in
/// place of the JSON-RPC codes.
func isPermanentActivityError(_ error: any Error) -> Bool {
    if isUnavailableActivityError(error) { return true }
    guard let wire = error as? WireCallError else { return false }
    if wire.hasInfo(.sessionActivityCursorStale) { return false }
    return wire.hasInfo(.invalidParams) || wire.hasInfo(.methodNotFound)
}

/// Whether the error is the connection failing rather than the hub refusing.
func isConnectionFailure(_ error: any Error) -> Bool {
    error is HubConnectionError
}
