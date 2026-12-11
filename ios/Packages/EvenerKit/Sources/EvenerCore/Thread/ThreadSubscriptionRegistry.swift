import AppWire
import AppWireTypes

// Ported from appwire-client/typescript/threadSubscription.ts: one
// connection's shared, reference-counted thread subscriptions and the
// metadata every holder of a session shares.

/// Why a lease could not read.
public enum ThreadSubscriptionError: Error, Equatable, Sendable {
    /// The lease was released.
    case released
    /// The connection is not ready.
    case notConnected
}

/// One connection's thread subscriptions (see `ThreadSubscriptions`). The
/// owner feeds it every connection change and thread notification, before
/// any store folds them.
///
/// A read's answer is admitted in the hub's order against those
/// notifications (`ThreadWire.request(_:_:apply:)`): the metadata it seeds
/// is in place before the next frame is fed in.
@MainActor
public final class ThreadSubscriptionRegistry: ThreadSubscriptions {
    private let wire: any ThreadWire
    /// The history calls of this registry and of the stores that page
    /// through it, sharing what they learned about the hub's methods.
    let history: ThreadHistoryWire
    private var members: [String: Membership] = [:]
    /// Counts connection changes; a request issued under an older value
    /// settles into nothing.
    private var generation = 0
    private var hubGeneration: Int?

    public init(wire: any ThreadWire) {
        self.wire = wire
        history = ThreadHistoryWire(wire: wire)
    }

    public func acquire(_ ref: String) -> any ThreadSubscriptionLease {
        lease(ref)
    }

    /// A lease whose reads can also be applied in the hub's order.
    func lease(_ ref: String) -> ThreadLease {
        let member: Membership
        if let held = members[ref] {
            member = held
        } else {
            member = Membership(ref: ref)
            members[ref] = member
        }
        member.holders += 1
        return ThreadLease(registry: self, member: member)
    }

    /// Whether `ref` has a membership, held or still tearing down.
    func hasMembership(_ ref: String) -> Bool {
        members[ref] != nil
    }

    // MARK: Connection and notifications

    /// A connection generation became ready. A new one drops every wire
    /// subscription and all metadata; holders keep their leases and the next
    /// read subscribes again.
    func connectionReady(generation hubGeneration: Int) {
        let previous = self.hubGeneration
        self.hubGeneration = hubGeneration
        // The first generation seen is the one every request so far went
        // out on; only a later one drops them.
        guard let previous, previous != hubGeneration else { return }
        generation += 1
        for member in Array(members.values) {
            member.subscribed = false
            member.transition = nil
            member.metadata = nil
            member.statusRevision = 0
            member.liveStatus = nil
            member.resyncRevision = 0
            member.requestedEscalations.removeAll()
            member.resolvedEscalations.removeAll()
            member.pendingEscalations.removeAll()
            member.orphanedSubscribe = false
            releaseEmpty(member)
        }
    }

    /// Notifications were dropped before this registry read them, so cached
    /// question and approval answers may be stale: every membership is
    /// treated as resynced, and its next read seeds them again.
    func notificationsMissed() {
        for member in members.values { resync(member) }
    }

    /// Admits the facts a status, escalation or resync frame delivers.
    func admit(_ notification: ThreadNotification) {
        switch notification {
        case .statusChanged(let params): admitStatus(params)
        case .escalationRequested(let params):
            admitEscalation(ref: params.ref, threadId: params.threadId, id: params.escalationId, requested: true)
        case .escalationResolved(let params):
            admitEscalation(ref: params.ref, threadId: params.threadId, id: params.escalationId, requested: false)
        case .resync(let params):
            for member in members.values where member.ref == params.ref || member.metadata?.threadId == params.threadId {
                resync(member)
            }
        default: break
        }
    }

    private func admitStatus(_ params: ThreadStatusChangedParams) {
        let direct = members[params.ref]
        if let direct, direct.metadata != nil || params.askPending != nil || params.awaitingAnswer != nil {
            admitMemberStatus(direct, params)
        }
        for member in members.values where member !== direct && member.metadata?.threadId == params.threadId {
            admitMemberStatus(member, params)
        }
    }

    private func admitMemberStatus(_ member: Membership, _ params: ThreadStatusChangedParams) {
        member.statusRevision += 1
        let update = ThreadSubscriptionStatus(params, revision: member.statusRevision, following: member.liveStatus)
        member.liveStatus = update
        guard var metadata = member.metadata, metadata.threadId == update.threadId else { return }
        update.apply(to: &metadata)
        member.metadata = metadata
    }

    private func admitEscalation(ref: String, threadId: String, id: String, requested: Bool) {
        for member in members.values where member.ref == ref || member.metadata?.threadId == threadId {
            if requested {
                member.requestedEscalations.insert(id)
                member.resolvedEscalations.remove(id)
                member.pendingEscalations.insert(id)
            } else {
                member.requestedEscalations.remove(id)
                member.resolvedEscalations.insert(id)
                member.pendingEscalations.remove(id)
            }
            if let metadata = member.metadata { member.metadata = approvalMetadata(member, metadata) }
        }
    }

    /// The source is authoritative again: requests from before the
    /// interruption may have resolved meanwhile. A read issued before this
    /// can no longer seed metadata.
    private func resync(_ member: Membership) {
        member.requestedEscalations.removeAll()
        member.resolvedEscalations.removeAll()
        member.liveStatus = nil
        member.resyncRevision += 1
    }

    private func approvalMetadata(_ member: Membership, _ metadata: ThreadSubscriptionMetadata)
        -> ThreadSubscriptionMetadata
    {
        var next = metadata
        next.pendingEscalationIds = member.pendingEscalations.sorted()
        next.approvalPending = !member.pendingEscalations.isEmpty
        return next
    }

    // MARK: Reads and membership

    /// Reads `member`'s thread. In the answer's own turn, in the hub's order,
    /// the metadata is admitted and then `apply` runs.
    fileprivate func read(
        _ member: Membership,
        _ params: ThreadReadParams,
        lease: ThreadLease,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse {
        try lease.checkActive()
        // A held transition joins (concurrent first reads share one
        // subscribe); one whose last holder departed while it was pending is
        // skipped, and this read subscribes itself.
        if let transition = member.transition, !transition.retired {
            try await transition.task.value
            return try await read(member, params, lease: lease, apply: apply)
        }
        if !member.subscribed { return try await acquireWire(member, params, lease: lease, apply: apply) }
        let generation = generation
        let statusRevision = member.statusRevision
        let resyncRevision = member.resyncRevision
        var reading = params
        reading.ref = member.ref
        reading.subscribe = false
        reading.replaceSubscription = false
        return try await history.read(reading) { [weak self] response in
            if !lease.isReleased {
                self?.admitMetadata(member, response, generation, statusRevision, resyncRevision)
            }
            apply(response)
        }
    }

    fileprivate func ensure(_ member: Membership, lease: ThreadLease) async throws {
        try lease.checkActive()
        if let transition = member.transition, !transition.retired {
            try await transition.task.value
            try await ensure(member, lease: lease)
            return
        }
        if member.subscribed || member.holders == 0 { return }
        _ = try await acquireWire(member, ThreadReadParams(includeTurns: false), lease: lease, apply: { _ in })
    }

    fileprivate func release(_ member: Membership, lease: ThreadLease) {
        member.holders -= 1
        if member.transition?.owner === lease { member.transition?.retired = true }
        if member.holders == 0 {
            member.metadata = nil
            member.liveStatus = nil
        }
        releaseEmpty(member)
    }

    fileprivate func metadata(of member: Membership) -> ThreadSubscriptionMetadata? {
        wire.isConnectionReady ? member.metadata : nil
    }

    fileprivate var isConnectionReady: Bool { wire.isConnectionReady }

    private func acquireWire(
        _ member: Membership,
        _ params: ThreadReadParams,
        lease: ThreadLease,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse {
        let generation = generation
        member.transitionEpoch += 1
        let epoch = member.transitionEpoch
        let statusRevision = member.statusRevision
        let resyncRevision = member.resyncRevision
        member.outstandingAcquisitions += 1
        var subscribing = params
        subscribing.ref = member.ref
        subscribing.subscribe = true
        subscribing.replaceSubscription = false
        let transition = Transition()
        transition.owner = lease
        // The membership settles in the answer's own turn, before `apply`
        // and before the next frame is fed in.
        let request = Task { [weak self, history] () throws -> ThreadHistoryReadResponse in
            do {
                return try await history.read(subscribing) { response in
                    self?.acquisitionSettled(
                        member, transition, .success(response), generation, epoch, statusRevision, resyncRevision)
                    apply(response)
                }
            } catch {
                self?.acquisitionSettled(
                    member, transition, .failure(error), generation, epoch, statusRevision, resyncRevision)
                throw error
            }
        }
        transition.task = Task { _ = try await request.value }
        member.transition = transition
        return try await request.value
    }

    private func acquisitionSettled(
        _ member: Membership,
        _ transition: Transition,
        _ outcome: Result<ThreadHistoryReadResponse, any Error>,
        _ generation: Int,
        _ epoch: Int,
        _ statusRevision: Int,
        _ resyncRevision: Int
    ) {
        if case .success(let response) = outcome {
            if generation == self.generation, epoch == member.transitionEpoch {
                // Only the current acquisition flips membership state.
                member.subscribed = true
                admitMetadata(member, response, generation, statusRevision, resyncRevision)
            } else if generation == self.generation, !member.subscribed {
                // A superseded success holds a wire subscription nobody
                // recorded; the next empty release tears it down.
                member.orphanedSubscribe = true
            }
        }
        // Superseded acquisitions keep teardown ownership until they land, so
        // the membership cannot be forgotten under a flight that may still
        // subscribe on the wire.
        member.outstandingAcquisitions -= 1
        if member.transition !== transition { releaseEmpty(member) }
        settle(member, transition, generation)
    }

    private func admitMetadata(
        _ member: Membership,
        _ response: ThreadHistoryReadResponse,
        _ readGeneration: Int,
        _ readStatusRevision: Int,
        _ readResyncRevision: Int
    ) {
        guard readGeneration == generation, wire.isConnectionReady, member.holders > 0,
            readResyncRevision == member.resyncRevision
        else { return }
        let thread = response.thread
        // Seed from the snapshot, then overlay every escalation frame
        // received before this response: a resolved id never comes back, and
        // a requested id the snapshot predates is added back.
        let hadApprovals = member.metadata?.approvalPending != nil || !member.pendingEscalations.isEmpty
        member.pendingEscalations = Set(thread.evener.pendingEscalations.map(\.escalationId))
            .union(member.requestedEscalations)
            .subtracting(member.resolvedEscalations)
        var metadata = ThreadSubscriptionMetadata(
            threadId: thread.id,
            sessionId: thread.sessionId.isEmpty ? thread.id : thread.sessionId,
            status: thread.status,
            askPending: thread.evener.askPending,
            awaitingAnswer: thread.evener.awaitingAnswer
        )
        if let update = member.liveStatus {
            if update.threadId == thread.id {
                // Explicit attention flags hold until resync. The status itself
                // overrides only a snapshot requested before the frame.
                update.apply(to: &metadata, includingStatus: update.revision > readStatusRevision)
            } else if update.revision <= readStatusRevision {
                member.liveStatus = nil
            }
        }
        member.metadata =
            hadApprovals || !member.pendingEscalations.isEmpty ? approvalMetadata(member, metadata) : metadata
    }

    private func settle(_ member: Membership, _ transition: Transition, _ transitionGeneration: Int) {
        guard transitionGeneration == generation, member.transition === transition else { return }
        member.transition = nil
        releaseEmpty(member)
    }

    /// Tears down a membership nobody holds: unsubscribes on the wire when it
    /// is subscribed, else forgets it.
    private func releaseEmpty(_ member: Membership) {
        if member.holders > 0 || member.transition != nil || member.outstandingAcquisitions > 0 { return }
        if member.subscribed || member.orphanedSubscribe, wire.isConnectionReady {
            member.subscribed = false
            member.orphanedSubscribe = false
            // Local release is final; a failed unsubscribe is contained by
            // the hub's connection-close cleanup.
            let generation = generation
            let transition = Transition()
            transition.task = Task { [weak self, wire, ref = member.ref] in
                _ = try? await wire.request(.threadUnsubscribe, ThreadUnsubscribeParams(ref: ref))
                self?.settle(member, transition, generation)
            }
            member.transition = transition
            return
        }
        if members[member.ref] === member { members[member.ref] = nil }
    }
}

/// One acquisition or release on the wire that later holders join.
@MainActor
private final class Transition {
    var task: Task<Void, any Error>!
    weak var owner: ThreadLease?
    var retired = false
}

@MainActor
private final class Membership {
    let ref: String
    var holders = 0
    var subscribed = false
    var transition: Transition?
    /// Only the newest acquisition may install subscription metadata.
    var transitionEpoch = 0
    /// Acquisitions still on the wire, superseded ones included.
    var outstandingAcquisitions = 0
    /// A superseded acquisition succeeded after the current one failed.
    var orphanedSubscribe = false
    var metadata: ThreadSubscriptionMetadata?
    /// The newest status frame admitted, and the thread it named.
    var statusRevision = 0
    var liveStatus: ThreadSubscriptionStatus?
    var resyncRevision = 0
    var requestedEscalations: Set<String> = []
    var resolvedEscalations: Set<String> = []
    var pendingEscalations: Set<String> = []

    init(ref: String) {
        self.ref = ref
    }
}

/// How a thread store reads its latest window: through a shared subscription
/// lease, or once without subscribing.
@MainActor
protocol ThreadWindowReader: AnyObject {
    /// Reads and, when the hub answers, runs `apply` with the answer in the
    /// hub's order. A read that returns has run `apply` exactly once.
    func read(
        _ params: ThreadReadParams,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse
    func release()
}

/// Reads one thread without subscribing to it. The hub keeps no subscription
/// for it and sends it no notifications, so its holder folds one answer and
/// follows nothing.
@MainActor
final class UnsubscribedThreadReader: ThreadWindowReader {
    private let ref: String
    private let wire: any ThreadWire
    private let history: ThreadHistoryWire
    private var released = false

    init(ref: String, wire: any ThreadWire, history: ThreadHistoryWire) {
        self.ref = ref
        self.wire = wire
        self.history = history
    }

    func read(
        _ params: ThreadReadParams,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse {
        if released { throw ThreadSubscriptionError.released }
        if !wire.isConnectionReady { throw ThreadSubscriptionError.notConnected }
        var reading = params
        reading.ref = ref
        reading.subscribe = false
        reading.replaceSubscription = false
        return try await history.read(reading, apply: apply)
    }

    func release() {
        released = true
    }
}

/// The registry's lease. Beyond `ThreadSubscriptionLease`, a holder that
/// folds the read into state the session's notifications also change reads
/// with `read(_:apply:)`.
@MainActor
final class ThreadLease: ThreadSubscriptionLease, ThreadWindowReader {
    private let registry: ThreadSubscriptionRegistry
    private let member: Membership
    private(set) var isReleased = false

    fileprivate init(registry: ThreadSubscriptionRegistry, member: Membership) {
        self.registry = registry
        self.member = member
    }

    fileprivate func checkActive() throws {
        if isReleased { throw ThreadSubscriptionError.released }
        if !registry.isConnectionReady { throw ThreadSubscriptionError.notConnected }
    }

    func ensure() async throws {
        try checkActive()
        try await registry.ensure(member, lease: self)
    }

    func read(_ params: ThreadReadParams) async throws -> ThreadHistoryReadResponse {
        try await read(params, apply: { _ in })
    }

    /// Reads as `read(_:)` does and, when the hub answers, runs `apply` with
    /// the answer in the hub's order: after every notification the hub sent
    /// before the answer was fed to thread sync, and before any it sent
    /// after. A read that returns has run `apply` exactly once.
    func read(
        _ params: ThreadReadParams,
        apply: @escaping @MainActor (ThreadHistoryReadResponse) -> Void
    ) async throws -> ThreadHistoryReadResponse {
        try await registry.read(member, params, lease: self, apply: apply)
    }

    var metadata: ThreadSubscriptionMetadata? {
        isReleased ? nil : registry.metadata(of: member)
    }

    func release() {
        if isReleased { return }
        isReleased = true
        registry.release(member, lease: self)
    }
}
