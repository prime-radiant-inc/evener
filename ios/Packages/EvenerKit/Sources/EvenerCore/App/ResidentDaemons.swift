import AppWire
import AppWireTypes
import Foundation
import Observation

/// One visible inventory of the paired controller's resident processes.
@MainActor @Observable
public final class ResidentDaemons {
    public private(set) var inventory: DaemonListResponse?
    public private(set) var readError: String?
    public private(set) var actionError: String?
    public private(set) var pending: Set<DaemonIdentity> = []
    @ObservationIgnored private let hub: HubScope
    private var receipts: [DaemonIdentity: DaemonRetireResponse] = [:]
    private var generation = -1
    @ObservationIgnored private var revision = 0

    public init(hub: HubScope) { self.hub = hub }

    public func row(_ identity: DaemonIdentity) -> DaemonResident? {
        inventory?.daemons.first { $0.identity == identity }
    }

    public func receipt(for identity: DaemonIdentity) -> DaemonRetireResponse? { receipts[identity] }

    private func canAct(_ identity: DaemonIdentity) -> Bool {
        hub.updates.connected && hub.updates.phase != .restarting && !pending.contains(identity)
            && generation == hub.session.generation && readError == nil
    }

    public func canRetire(_ identity: DaemonIdentity) -> Bool {
        canAct(identity) && row(identity)?.canRetire == true && receipts[identity]?.accepted != true
    }

    public func canForceStop(_ identity: DaemonIdentity) -> Bool {
        canAct(identity) && row(identity)?.canForceStop == true
    }

    public func refresh() async {
        guard hub.updates.connected, hub.updates.phase != .restarting else { return }
        revision += 1
        let request = revision
        do {
            let list = try await hub.session.call(.evenerDaemonList, DaemonListParams())
            guard revision == request, !Task.isCancelled else { return }
            inventory = list
            generation = hub.session.generation
            readError = nil
            receipts = receipts.filter { identity, receipt in
                guard let daemon = row(identity) else { return false }
                guard daemon.probeState == "current", let phase = daemon.lifecycle?.phase else { return true }
                // A stale pre-claim probe can follow an accepted receipt.
                return phase == receipt.lifecycle.phase || (receipt.accepted && phase == "resident")
            }
        } catch {
            guard revision == request, !Task.isCancelled else { return }
            readError = (error as? WireCallError)?.message ?? error.localizedDescription
        }
    }

    public func retire(_ identity: DaemonIdentity) async {
        guard canRetire(identity) else { return }
        pending.insert(identity)
        defer { pending.remove(identity) }
        actionError = nil
        do {
            receipts[identity] = try await hub.session.call(.evenerDaemonRetire, DaemonRetireParams(identity: identity))
        } catch { recordActionError(error) }
        await refresh()
    }

    public func forceStop(_ identity: DaemonIdentity) async {
        guard canForceStop(identity) else { return }
        pending.insert(identity)
        defer { pending.remove(identity) }
        actionError = nil
        do { try await hub.forceShutdown(identity.ref, expectedDaemon: identity) }
        catch { recordActionError(error) }
        await refresh()
    }

    private func recordActionError(_ error: Error) {
        if let connection = error as? HubConnectionError, [.connectionLost, .timedOut].contains(connection) {
            actionError = "The hub did not confirm the action. Check the process in the refreshed list."
        } else {
            actionError = (error as? WireCallError)?.message ?? error.localizedDescription
        }
    }
}
