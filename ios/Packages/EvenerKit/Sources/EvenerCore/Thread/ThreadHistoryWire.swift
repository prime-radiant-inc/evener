import AppWire
import AppWireTypes

// Ported from appwire-client/typescript/client.ts requestHistory: history
// reads and pages go out as the versioned methods, and fall back to the plain
// ones on a hub that predates them.

/// History reads and older pages of one hub.
///
/// A hub at the protocol floor has no `evener/thread/history/read` or
/// `evener/thread/history/turns/list`. It answers them with method-not-found,
/// and the same request then goes out as `thread/read` or `thread/turns/list`.
/// The first such answer switches every later request on that connection to
/// the plain methods; a request already out still falls back for itself. The
/// hub at the end of the next connection may be a newer one, so it is asked
/// anew: only the versioned methods say that no daemon runs a session.
@MainActor
final class ThreadHistoryWire {
    private let wire: any ThreadWire
    private var versionedUnsupported = false
    /// Counts connections, so an answer from before a change says nothing
    /// about the hub that is connected now.
    private var connection = 0

    // The plain methods answer with the versioned results' members minus the
    // serving facts. Decoded as the versioned result, a plain answer is one
    // that names no serving source, which keeps the legacy meaning of
    // `authoritative` (`HistoryServed.replacesHistoryWindow`).
    private static let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    private static let plainRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>(
        WireMethod<ThreadReadParams, ThreadReadResponse>.threadRead.name)
    private static let page = WireMethod<ThreadTurnsListParams, ThreadHistoryTurnsListResponse>
        .evenerThreadHistoryTurnsList
    private static let plainPage = WireMethod<ThreadTurnsListParams, ThreadHistoryTurnsListResponse>(
        WireMethod<ThreadTurnsListParams, ThreadTurnsListResponse>.threadTurnsList.name)

    init(wire: any ThreadWire) {
        self.wire = wire
    }

    /// A new connection is ready, perhaps to another version of the hub.
    func connectionChanged() {
        connection += 1
        versionedUnsupported = false
    }

    /// Reads a thread, running `apply` with the answer in the hub's order
    /// (see `ThreadWire.request(_:_:apply:)`).
    func read(
        _ params: ThreadReadParams,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse {
        try await request(Self.read, plain: Self.plainRead, params, apply: apply)
    }

    /// Reads one older page, running `apply` with it in the hub's order.
    func page(
        _ params: ThreadTurnsListParams,
        apply: @escaping @MainActor (ThreadHistoryTurnsListResponse) -> Void
    ) async throws -> ThreadHistoryTurnsListResponse {
        try await request(Self.page, plain: Self.plainPage, params, apply: apply)
    }

    /// Fetches exactly the bodies omitted from an incremental response. A missing
    /// position or a newer version means these bodies no longer describe that cut.
    func hydratedItems(
        _ items: [ThreadItem], ref: String, snapshot: SnapshotIdentity, bootGeneration: String, epoch: UInt,
        whileCurrent: @MainActor () -> Bool
    ) async throws -> [ThreadItem]? {
        let omitted = items.filter(\.bodyOmitted)
        var positions = omitted.compactMap(\.position)
        guard positions.count == omitted.count else { return nil }
        var bodies: [ThreadItemPosition: ThreadItem] = [:]
        while !positions.isEmpty {
            guard whileCurrent() else { return nil }
            let request = ThreadHistoryItemsFetchParams(ref: ref, incarnation: snapshot.incarnation, positions: positions)
            let result = try await wire.request(.evenerThreadHistoryItemsFetch, request)
            guard result.snapshot?.incarnation == snapshot.incarnation, result.bootGeneration == bootGeneration,
                result.epoch == epoch else { return nil }
            guard result.missingPositions.isEmpty else { throw MissingBodies(positions: Set(result.missingPositions)) }
            guard result.remainingPositions.count < positions.count else { return nil }
            for item in result.items {
                if let position = item.position { bodies[position] = item }
            }
            positions = result.remainingPositions
        }
        var hydrated = items
        for index in hydrated.indices where hydrated[index].bodyOmitted {
            let outline = hydrated[index]
            guard let position = outline.position, let body = bodies[position], !body.bodyOmitted,
                body.version == outline.version, body.transcriptKey == outline.transcriptKey,
                body.id == outline.id, body.turnId == outline.turnId else { return nil }
            hydrated[index] = body
        }
        return hydrated
    }

    private func request<P, R>(
        _ versioned: WireMethod<P, R>,
        plain: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        if versionedUnsupported { return try await wire.request(plain, params, apply: apply) }
        let asked = connection
        do {
            return try await wire.request(versioned, params, apply: apply)
        } catch where isMethodNotFound(error) {
            if asked == connection { versionedUnsupported = true }
            return try await wire.request(plain, params, apply: apply)
        }
    }
}

/// The hub answered for the history asked about, and holds no body at these
/// positions.
struct MissingBodies: Error {
    let positions: Set<ThreadItemPosition>
}
