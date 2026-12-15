import AppWireTypes
import Foundation
import Observation

// Ported from the reference clients' ACP permission decision flow
// (cmd/evener-hub's ACPPermissionCard and mobile-native's ACPPermissionDock):
// the offered choices a harness waits on, answered through
// evener/acp/permission/resolve. The native sandbox escalation flow
// (ApprovalStore) stands unchanged beside it.

/// The harness permission choices one session waits on: one decision in
/// flight at a time, only for the card still current, followed by a reread.
@MainActor
@Observable
public final class AcpPermissionStore {
    /// The request whose decision is on its way.
    public private(set) var inFlight: String?
    /// A reread after a decision is running.
    public private(set) var refreshing = false
    /// The last decision could not be confirmed: it may or may not have been
    /// applied. A new press tries again; the hub refuses a second decision
    /// for a request it already settled, so trying never decides twice.
    public private(set) var unconfirmed = false
    /// Native transports are bearer-only, so the hub refuses human decisions.
    public let humanDecisionsAvailable = false

    @ObservationIgnored private let ref: String
    @ObservationIgnored private let source: any MutationThreadSource
    @ObservationIgnored private let transport: any MutationTransport
    /// Requests this phone decided and the hub acknowledged; hidden until
    /// the next successful reread, which then decides what shows.
    @ObservationIgnored private var decided: Set<String> = []
    @ObservationIgnored private var disposed = false

    public init(ref: String, source: any MutationThreadSource, transport: any MutationTransport) {
        self.ref = ref
        self.source = source
        self.transport = transport
    }

    /// The permission choices to show, oldest first.
    public var pending: [ACPPermission] {
        let listed = source.thread?.pendingAcpPermissions ?? []
        return listed.filter { !decided.contains($0.requestId) }
    }

    /// Ends the store; late answers change nothing.
    public func dispose() {
        disposed = true
    }

    private var isCurrent: Bool { !disposed && source.thread?.ref == ref }

    /// Sends the chosen option for `displayed`, only when nothing else is in
    /// flight and the card still equals the current entry, then rereads.
    public func resolve(_ displayed: ACPPermission, optionId: String) async {
        guard isCurrent, inFlight == nil, !refreshing,
            pending.first(where: { $0.requestId == displayed.requestId }) == displayed
        else { return }
        inFlight = displayed.requestId
        unconfirmed = false
        do {
            _ = try await transport.request(
                .evenerAcpPermissionResolve,
                ACPPermissionResolveParams(ref: ref, requestId: displayed.requestId, optionId: optionId)
            )
        } catch {
            guard !disposed else { return }
            inFlight = nil
            unconfirmed = true
            return
        }
        guard !disposed else { return }
        guard isCurrent else {
            inFlight = nil
            unconfirmed = true
            return
        }
        decided.insert(displayed.requestId)
        inFlight = nil
        await reread()
    }

    /// Rereads the session to settle an unconfirmed decision. Does nothing
    /// while a decision or a reread is running.
    public func refresh() async {
        guard isCurrent, inFlight == nil, !refreshing else { return }
        await reread()
    }

    private func reread() async {
        guard isCurrent else { return }
        refreshing = true
        do {
            _ = try await source.reread()
            guard !disposed else { return }
            refreshing = false
            guard isCurrent else {
                unconfirmed = true
                return
            }
            unconfirmed = false
            // Decisions and rereads never overlap, so this read began after
            // every acknowledged decision: what it lists is the hub's answer,
            // and a card it still lists shows again.
            decided.removeAll()
        } catch {
            guard !disposed else { return }
            refreshing = false
            unconfirmed = true
        }
    }
}
