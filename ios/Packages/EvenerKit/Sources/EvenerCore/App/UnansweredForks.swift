import AppWire
import AppWireTypes

/// The fork requests whose answer never came. Asking for the same fork again
/// carries the same id, so the hub answers with the session it already made.
/// An answered, refused or edited request leaves the next one a new id. An
/// aside copies the parent as it stands, so a message sent to the parent since
/// makes it another request.
@MainActor
final class UnansweredForks {
    /// Where a fork is asked from. What else a request carries is what an
    /// edit changes.
    private struct Place: Hashable {
        let ref: String
        let aside: Bool
        let sourceItemKey: String
    }

    /// The last unanswered request from each place, with its id and where the
    /// parent stood when it was first asked for.
    private var requests: [Place: (params: ThreadForkParams, tip: ParentTip)] = [:]

    /// `parent` is what the phone holds of the session the fork is asked from.
    func send(
        _ params: ThreadForkParams, from parent: ThreadModel?, over session: HubSession
    ) async throws -> ThreadForkResponse {
        let place = Place(ref: params.ref, aside: params.aside, sourceItemKey: params.sourceItemKey)
        // An older hub makes a session for every request and takes no id.
        guard session.features.threadForkIdempotency else {
            requests[place] = nil
            return try await session.call(.threadFork, params)
        }
        let tip = params.aside ? ParentTip(parent) : ParentTip()
        var request = params
        if let asked = requests[place], !tip.hasMessage(since: asked.tip) {
            request.clientMutationId = asked.params.clientMutationId
        }
        if request != requests[place]?.params {
            request.clientMutationId = ClientMutationID.make()
            requests[place] = (request, tip)
        }
        do {
            let response = try await session.call(.threadFork, request)
            settle(request, at: place)
            return response
        } catch {
            if let wire = error as? WireCallError, wire.refusedForkForGood { settle(request, at: place) }
            throw error
        }
    }

    private func settle(_ request: ThreadForkParams, at place: Place) {
        if requests[place]?.params == request { requests[place] = nil }
    }
}

/// Where a parent stood in what the phone held of its record: the newest
/// message sent to it, the oldest and newest items, and the newest one's turn.
private struct ParentTip {
    private var message: ThreadItemPosition?
    private var oldest: ThreadItemPosition?
    private var newest: ThreadItemPosition?
    private var turnId: String?

    init(_ parent: ThreadModel? = nil) {
        for turn in parent?.history?.turns ?? parent?.turns ?? [] {
            for item in turn.items {
                // Streams and previews are not recorded yet and have no position.
                guard let position = item.position else { continue }
                if oldest == nil || comparePositions(position, oldest) == .orderedAscending { oldest = position }
                if newest == nil || comparePositions(position, newest) == .orderedDescending {
                    newest = position
                    turnId = turn.id
                }
                let isMessage = item.type == ThreadItemTypeValue.userMessage
                    || (item.type == ThreadItemTypeValue.steering && item.source == AskUserValue.userSource)
                if isMessage, message == nil || comparePositions(position, message) == .orderedDescending { message = position }
            }
        }
    }

    /// Whether a message reached the parent after `then`. A phone that reread
    /// it holds only the latest items, and a long turn's message can lie before
    /// them: nothing came as long as they reach back to `then` or belong to the
    /// same turn.
    func hasMessage(since then: ParentTip) -> Bool {
        if let message {
            if let known = then.message { return message != known }
            return then.newest == nil || comparePositions(message, then.newest) == .orderedDescending
        }
        if oldest != nil, then.newest != nil, comparePositions(oldest, then.newest) != .orderedDescending { return false }
        return turnId != nil && turnId != then.turnId
    }
}

private extension WireCallError {
    /// No fork stands behind the request: the hub refused it, or the fork it
    /// made is deleted. A full queue speaks for this attempt alone, while an
    /// earlier one may have made the fork.
    var refusedForkForGood: Bool {
        mutationOutcome == .targetDeleted
            || (mutationOutcome == .notAccepted && evenerErrorInfo != ErrorInfo.connectionBackpressure.rawValue)
    }
}
