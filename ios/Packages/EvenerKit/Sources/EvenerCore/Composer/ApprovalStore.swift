import AppWireTypes
import Foundation
import Observation

// Ported from appwire-client/typescript/reducer.ts (upsertPendingEscalation,
// the escalation requested and resolved cases) and
// mobile-native/src/approvalControls.ts (ApprovalControls).

/// The pending approvals fold: hydrate from the thread's
/// `pendingEscalations`, then apply live frames. The thread store owns the
/// list; these are the rules it applies.
public enum PendingApprovals {
    /// Whether a frame for (`ref`, `threadId`) belongs to `thread`: the
    /// frame's ref decides when it carries one, else its thread id. The wire
    /// omits an empty string, so empty reads as absent.
    public static func targets(_ thread: ThreadModel, ref: String, threadId: String) -> Bool {
        if !ref.isEmpty { return ref == thread.ref }
        return !threadId.isEmpty && threadId == thread.threadId
    }

    /// Adds `incoming`, or replaces the entry with its escalation id in place:
    /// the hydrated snapshot and the live frame can both deliver the same
    /// card, and the last write wins.
    public static func upserting(
        _ incoming: SandboxEscalationRequested,
        into escalations: [SandboxEscalationRequested]
    ) -> [SandboxEscalationRequested] {
        guard let index = escalations.firstIndex(where: { $0.escalationId == incoming.escalationId }) else {
            return escalations + [incoming]
        }
        var next = escalations
        next[index] = incoming
        return next
    }

    /// Removes the escalation a resolved frame names. The frame carries no
    /// outcome.
    public static func removing(
        _ escalationId: String,
        from escalations: [SandboxEscalationRequested]
    ) -> [SandboxEscalationRequested] {
        escalations.filter { $0.escalationId != escalationId }
    }

    /// `thread` with a requested frame applied, when the frame is its own.
    public static func applying(_ frame: SandboxEscalationRequested, to thread: ThreadModel) -> ThreadModel {
        guard targets(thread, ref: frame.ref, threadId: frame.threadId) else { return thread }
        var next = thread
        next.pendingEscalations = upserting(frame, into: thread.pendingEscalations)
        return next
    }

    /// `thread` with a resolved frame applied, when the frame is its own.
    public static func applying(_ frame: SandboxEscalationResolved, to thread: ThreadModel) -> ThreadModel {
        guard targets(thread, ref: frame.ref, threadId: frame.threadId) else { return thread }
        var next = thread
        next.pendingEscalations = removing(frame.escalationId, from: thread.pendingEscalations)
        return next
    }
}

/// Allow and Deny for a session's pending approvals: one decision in flight
/// at a time, only for the card still current, followed by a reread.
@MainActor
@Observable
public final class ApprovalStore {
    /// The escalation whose decision is on its way.
    public private(set) var inFlight: String?
    /// A reread after a decision is running.
    public private(set) var refreshing = false
    /// The last decision could not be confirmed: it may or may not have been
    /// applied. A new press tries again; the hub refuses a second decision
    /// for an escalation it already settled, so trying never decides twice.
    public private(set) var unconfirmed = false
    /// Native transports are bearer-only, so the hub refuses human decisions.
    public let humanDecisionsAvailable = false

    @ObservationIgnored private let ref: String
    @ObservationIgnored private let source: any MutationThreadSource
    @ObservationIgnored private let transport: any MutationTransport
    /// Escalations this phone decided and the hub acknowledged; hidden until
    /// the next successful reread, which then decides what shows.
    @ObservationIgnored private var decided: Set<String> = []
    @ObservationIgnored private var disposed = false

    public init(ref: String, source: any MutationThreadSource, transport: any MutationTransport) {
        self.ref = ref
        self.source = source
        self.transport = transport
    }

    /// The approvals to show, oldest first.
    public var pending: [SandboxEscalationRequested] {
        let listed = source.thread?.pendingEscalations ?? []
        return listed.filter { !decided.contains($0.escalationId) }
    }

    /// Ends the store; late answers change nothing.
    public func dispose() {
        disposed = true
    }

    private var isCurrent: Bool { !disposed && source.thread?.ref == ref }

    /// Sends one decision for `displayed`, only when nothing else is in
    /// flight and the card still equals the current entry, then rereads.
    public func resolve(_ displayed: SandboxEscalationRequested, approve: Bool) async {
        guard isCurrent, inFlight == nil, !refreshing,
            pending.first(where: { $0.escalationId == displayed.escalationId }) == displayed
        else { return }
        inFlight = displayed.escalationId
        unconfirmed = false
        do {
            _ = try await transport.request(
                .evenerSandboxEscalationResolve,
                SandboxEscalationResolveParams(ref: ref, escalationId: displayed.escalationId, approve: approve)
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
        decided.insert(displayed.escalationId)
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
