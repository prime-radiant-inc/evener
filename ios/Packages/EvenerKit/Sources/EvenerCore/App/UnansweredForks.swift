import AppWire
import AppWireTypes

/// The fork requests whose answer never came. Asking for the same fork again
/// carries the same id, so the hub answers with the session it already made.
/// An answered, refused or edited request leaves the next one a new id.
@MainActor
final class UnansweredForks {
    /// Where a fork is asked from. What else a request carries is what an
    /// edit changes.
    private struct Place: Hashable {
        let ref: String
        let aside: Bool
        let sourceItemKey: String
    }

    /// The last unanswered request from each place, with its id.
    private var requests: [Place: ThreadForkParams] = [:]

    func send(_ params: ThreadForkParams, over session: HubSession) async throws -> ThreadForkResponse {
        let place = Place(ref: params.ref, aside: params.aside, sourceItemKey: params.sourceItemKey)
        // An older hub makes a session for every request and takes no id.
        guard session.features.threadForkIdempotency else {
            requests[place] = nil
            return try await session.call(.threadFork, params)
        }
        var request = params
        request.clientMutationId = requests[place]?.clientMutationId ?? ""
        if request != requests[place] {
            request.clientMutationId = ClientMutationID.make()
            requests[place] = request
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
        if requests[place] == request { requests[place] = nil }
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
