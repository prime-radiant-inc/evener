import AppWireTypes
import AppWire
import Foundation

/// Host registry writes can commit the configuration yet leave cleanup
/// outstanding. A competing or ambiguous entry needs operator review.
public enum HostRegistryReceipt: Equatable, Sendable {
    case complete
    case ambiguous(HostRow)
    case collision(HostRow?)
    case repair(id: String, seam: String, escalated: Bool)
    case unknown

    public init(_ result: EvenerHostAddResult) {
        switch result {
        case .hostMutationCommitted: self = .complete
        case .hostMutationAmbiguous(let receipt): self = .ambiguous(receipt.observedRow)
        case .hostMutationCollisionDropped(let receipt): self = .collision(receipt.host)
        case .hostMutationTeardownFailure(let receipt): self.init(failure: receipt)
        case .unknown: self = .unknown
        }
    }

    public init(_ result: EvenerHostUpdateResult) {
        switch result {
        case .hostMutationCommitted: self = .complete
        case .hostMutationCollisionDropped(let receipt): self = .collision(receipt.host)
        case .hostMutationTeardownFailure(let receipt): self.init(failure: receipt)
        case .unknown: self = .unknown
        }
    }

    public init(_ result: EvenerHostRemoveResult) {
        switch result {
        case .hostMutationCommittedRemoved: self = .complete
        case .hostMutationCollisionDropped(let receipt): self = .collision(receipt.host)
        case .hostMutationTeardownFailureRemoved(let receipt):
            self = .repair(id: receipt.remnantId, seam: receipt.seam, escalated: receipt.host.escalationAgeSec != nil)
        case .unknown: self = .unknown
        }
    }

    private init(failure: HostMutationTeardownFailure) {
        self = .repair(id: failure.remnantId, seam: failure.seam, escalated: failure.host.escalationAgeSec != nil)
    }

    public init(_ result: EvenerHostTeardownRetryResult) {
        switch result {
        case .hostTeardownRetryCompleteLive, .hostTeardownRetryCompleteRemoved,
             .hostTeardownRetryClearedLive, .hostTeardownRetryClearedRemoved:
            self = .complete
        case .hostTeardownRetryFailedLive(let receipt):
            self = .repair(id: receipt.remnantId, seam: receipt.seam, escalated: receipt.escalationAgeSec != nil)
        case .hostTeardownRetryFailedRemoved(let receipt):
            self = .repair(id: receipt.remnantId, seam: receipt.seam, escalated: receipt.escalationAgeSec != nil)
        case .unknown: self = .unknown
        }
    }

    public init(_ result: HostTeardownRecoverResult, host: String, remnant: String) {
        self = result.outcome == "recovered-cleared" && result.remnantId == remnant && result.clearedName == host
            ? .complete : .unknown
    }
}

extension HubSession {
    /// A host can be removed and registered again by the same name. Each
    /// query, page and displayed record belongs to the selected registration.
    public func hostOperations(for host: HostRow, tracking id: String?) async throws -> [OperationRecord] {
        var query = HostOperationsParams(name: host.name, generation: host.generation, incarnationId: host.incarnationId, limit: 12)
        let history = try await call(.evenerHostOperations, query)
        query.latest = true
        let latest = try await call(.evenerHostOperations, query)
        var pages = [latest, history]
        if let id, !pages.contains(where: { $0.operations.contains { $0.id == id } }) {
            query.latest = false
            query.id = id
            pages.insert(try await call(.evenerHostOperations, query), at: 0)
        }
        var seen = Set<String>()
        return pages.filter { $0.generation == host.generation && $0.incarnationId == host.incarnationId }
            .flatMap { $0.operations.reversed() }.filter {
                $0.host == host.name && $0.generation == host.generation && $0.incarnationId == host.incarnationId
                    && seen.insert($0.id).inserted
            }
    }

    /// pushCredentials takes just a name. Verify the operator's selected
    /// registration immediately before submitting that name to the hub.
    public func pushCredentials(to host: HostRow) async throws -> HostPushCredentialsResponse {
        let current = generation
        guard isConnectionReady else { throw HubConnectionError.notConnected }
        let verified = try await call(.evenerHostStatus, HostStatusParams(name: host.name)).host
        guard generation == current, verified.name == host.name, verified.attached, !verified.removed,
            !host.incarnationId.isEmpty, verified.openRemnantId.isEmpty, verified.generation == host.generation,
            verified.incarnationId == host.incarnationId else { throw HostSettingsError.changed }
        let report: HostPushCredentialsResponse
        do {
            report = try await call(.evenerHostPushCredentials, HostPushCredentialsParams(host: host.name), timeout: .seconds(120))
        } catch HubConnectionError.connectionLost { throw CredentialPushUnknown() }
        catch HubConnectionError.timedOut { throw CredentialPushUnknown() }
        guard generation == current, report.host == host.name else { throw CredentialPushUnknown() }
        return report
    }
}

private struct CredentialPushUnknown: LocalizedError {
    var errorDescription: String? {
        String(localized: "The hub did not confirm which credentials reached the host. Check its providers before pushing again.")
    }
}
