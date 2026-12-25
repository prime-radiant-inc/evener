import AppWire
import AppWireTypes
import Foundation
import Observation

// Ported from mobile-native/src/nativeMutationRuntime.ts: target gating,
// settling by an authoritative read on each ready connection, settling by
// live frames, submit and Stop, and the interval scan
// (appwire-client/typescript/state/mutation/outbox.ts SCAN_INTERVAL_MS).
// Left out: the direct send when storage refuses a write (with its retained
// consumed ids), recovery resends, queued-message edit and remove, resume
// with retargeting, and "submitted here" provenance, none of which this
// app's composer uses yet.

/// The connection facts and streams the runtime follows. `HubSession` is the
/// production one.
@MainActor
public protocol MutationConnection: MutationTransport {
    /// Whether calls go straight out now.
    var isConnected: Bool { get }
    /// Counts successful handshakes; a target opened under one generation is
    /// closed again under the next.
    var generation: Int { get }
    /// The current generation once connected, then each new one.
    func generations() -> AsyncStream<Int>
    /// Everything the connection hears, for one listener.
    func notifications() async -> AsyncStream<ConnectionEvent>
    func resumeForSend(_ ref: String, whileRequested: @MainActor () -> Bool) async throws -> WireThread
}

// `isConnected` is the one `HubSession` already has for `ActivityHub`.
extension HubSession: MutationConnection {}

/// What the mutation layer needs from the store that holds a conversation's
/// thread. The thread store implements it; the runtime, the composer, the
/// question dock and the approval controls read through it.
@MainActor
public protocol MutationThreadSource: AnyObject {
    /// The session as the thread store holds it now; nil before its first
    /// read.
    var thread: ThreadModel? { get }
    /// While `thread` is nil because a new connection has yet to read the
    /// session: the thread as this phone still shows it. What it says may be
    /// out of date, so it can end what is on screen and begin nothing.
    var awaitingRead: ThreadModel? { get }
    /// What a message sent while `thread` is nil is recorded against: the
    /// identity of what the phone shows of the session (a thread held from
    /// an earlier connection, else the saved checkpoint on screen), else the
    /// bare ref with no identity. Nil when the hub will not serve the session
    /// at all.
    var provisionalTarget: MutationTarget? { get }
    /// Whether a read found that the hub could not read the session's history
    /// and none has landed since.
    var historyUnreadable: Bool { get }
    /// Reads the session's latest window again, folds it into `thread`, and
    /// returns the answer. Throws when the read fails.
    func reread() async throws -> ThreadHistoryReadResponse
    /// Lets the runtime hear latest-window read failures, including those
    /// started by the conversation's own resync reads.
    func observeReadFailures(_ observer: (@MainActor (any Error) -> Void)?)
    /// Lets the runtime hear every latest-window read once `thread` holds it,
    /// with a moment no later than the read's start.
    func observeReads(_ observer: (@MainActor (ThreadHistoryReadResponse, Date) -> Void)?)
}

public extension MutationThreadSource {
    var awaitingRead: ThreadModel? { nil }
    var historyUnreadable: Bool { false }
    func observeReadFailures(_ observer: (@MainActor (any Error) -> Void)?) {}
    func observeReads(_ observer: (@MainActor (ThreadHistoryReadResponse, Date) -> Void)?) {}
}

private extension ThreadHistoryReadResponse {
    /// Whether the read lists all input that still waits, so that a message
    /// it does not name waits no longer.
    var listsAllWaitingInput: Bool {
        thread.evener.mutationStateAuthoritative && !thread.evener.resumeRequired
            && thread.status.type != ThreadStatusValue.restartRequired
            && thread.status.type != ThreadStatusValue.notLoaded
    }
}

/// The identity a mutation is sent against.
public struct MutationTarget: Hashable, Sendable {
    public var ref: String
    public var threadId: String
    /// The session instance behind the ref; nil before the hub named one.
    public var instanceId: String?

    public init(ref: String, threadId: String, instanceId: String?) {
        self.ref = ref
        self.threadId = threadId
        self.instanceId = instanceId
    }

    /// The target of `thread` as the thread store holds it.
    public init(_ thread: ThreadModel) {
        self.init(ref: thread.ref, threadId: thread.threadId, instanceId: thread.instanceId)
    }

    /// The fence every mutation sends: the instance, else the thread id.
    public var expectedInstanceId: String { instanceId ?? threadId }
}

/// One of the composer's input-carrying verbs.
public enum ComposerVerb: Hashable, Sendable {
    case send
    case resumeAndSend
    case queue
    /// Queue behind this phone's own waiting messages, on a session a Send
    /// resumes.
    case resumeAndQueue
    case steer
    /// Steer that first drains the queue; fenced on the queue revision the
    /// person saw.
    case drain(expectedQueueRevision: UInt)
    /// Steer the queued entry at `index` now; fenced on its id.
    case promote(index: Int, entryId: String)

    /// Whether the message authorizes resuming its session before it goes.
    var resumes: Bool { self == .resumeAndSend || self == .resumeAndQueue }
}

extension MutationPayload {
    /// The wire call `verb` makes to `target` with `input`, fenced on the
    /// target's instance; its client mutation id is the outbox's to set.
    init(_ verb: ComposerVerb, to target: MutationTarget, input: [InputItem]) {
        let fence = target.expectedInstanceId
        switch verb {
        case .send, .resumeAndSend:
            self = .start(TurnStartParams(ref: target.ref, expectedInstanceId: fence, input: input))
        case .queue, .resumeAndQueue:
            self = .queue(TurnQueueParams(ref: target.ref, expectedInstanceId: fence, input: input))
        case .steer:
            self = .steer(TurnSteerParams(ref: target.ref, expectedInstanceId: fence, input: input))
        case .drain(let revision):
            self = .drain(TurnDrainAsSteerParams(
                ref: target.ref, expectedInstanceId: fence, expectedQueueRevision: revision, input: input
            ))
        case .promote(let index, let entryId):
            self = .promote(TurnPromoteQueuedAsSteerParams(
                ref: target.ref, index: index, expectedInstanceId: fence, expectedEntryId: entryId
            ))
        }
    }
}

/// The durable mutations of one hub, and the work of getting each one
/// applied exactly once.
@MainActor
@Observable
public final class MutationRuntime {
    public let store: MutationOutboxStore

    @ObservationIgnored private let connection: any MutationConnection
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private var dispatcher: MutationDispatcher!
    /// Targets open to dispatch, by the generation whose authoritative read
    /// opened them.
    @ObservationIgnored private var openTargets: [String: Int] = [:]
    @ObservationIgnored private var resuming: String?
    @ObservationIgnored private var closed = false
    var moveDraft: ((String, MutationTarget, String) throws -> Void)?
    var didResume: ((String, String) -> Void)?
    /// The settle read in flight per target: its generation and token.
    @ObservationIgnored private var settles: [String: (generation: Int, token: UUID)] = [:]
    @ObservationIgnored private var sources: [String: WeakSource] = [:]
    /// The newest Clear that settled per target: the instance it replaced, and
    /// the conversation in its place. The phone shows the old one until its
    /// next read, and a message written there belongs to the new one.
    @ObservationIgnored private var clears: [String: (replaced: String?, by: MutationTarget)] = [:]
    /// Settles in a row that left a target closed, and when the last ended.
    @ObservationIgnored private var settleFailures: [String: (count: Int, at: Duration)] = [:]
    /// Targets whose last read found an unreadable history.
    @ObservationIgnored private var unreadHistories: Set<String> = []
    /// Targets whose last read found no daemon and left only Stops to answer.
    /// The scan does not read them again: only something else starts a daemon.
    @ObservationIgnored private var restingStops: Set<String> = []
    /// The turn that ran when the person pressed each waiting Stop, where the
    /// phone knew it. No record holds it, so it is unknown after a restart of
    /// the app.
    @ObservationIgnored private var stoppedTurns: [String: String] = [:]
    @ObservationIgnored private var tasks: [Task<Void, Never>] = []

    /// How often waiting work is looked at again while connected.
    public static let scanInterval: Duration = .seconds(2)
    /// The window a settle read asks for when no thread store reads for the
    /// target (mobile-native READ_ITEM_LIMIT).
    static let settleReadItemLimit = 40

    private struct WeakSource {
        weak var source: (any MutationThreadSource)?
        let refused: (@MainActor (String) -> Void)?
    }

    public init(store: MutationOutboxStore, connection: any MutationConnection, clock: any SessionClock) {
        self.store = store
        self.connection = connection
        self.clock = clock
        dispatcher = MutationDispatcher(
            store: store,
            transport: { [weak self] targetRef in self?.transport(for: targetRef) },
            cleared: { [weak self] clear, replacement in
                if let replacement {
                    self?.clears[clear.targetRef] = (clear.instanceId, replacement)
                    // Display copies only: a write that fails leaves them for
                    // the next settle.
                    _ = try? self?.store.retireReplacedInstanceAccepted(by: replacement)
                }
                guard let source = self?.sources[clear.targetRef]?.source else { return }
                Task { _ = try? await source.reread() }
            },
            onBlocked: { [weak self] targetRef in self?.openTargets[targetRef] = nil },
            onRefusedPromotion: { [weak self] targetRef in
                // The message may have left the queue before the refusal.
                Task { await self?.settle([targetRef]) }
            },
            onRefused: { [weak self] record in self?.noteRefused(record) }
        )
    }

    // MARK: Lifecycle

    /// Follows the connection: settles every target on each ready, settles
    /// identities from live frames, and rescans waiting work every
    /// `scanInterval`. Call `close()` when done.
    public func start() {
        guard tasks.isEmpty else { return }
        let generations = connection.generations()
        // Each loop holds the runtime weakly and ends once it is gone.
        tasks.append(Task { [weak self] in
            for await generation in generations {
                guard let self else { return }
                await self.connected(generation: generation)
            }
        })
        tasks.append(Task { [weak self, connection] in
            for await event in await connection.notifications() {
                guard let self else { return }
                await self.handle(event)
            }
        })
        tasks.append(Task { [weak self, clock] in
            while !Task.isCancelled {
                do { try await clock.sleep(for: Self.scanInterval) } catch { return }
                guard let self else { return }
                await self.scan()
            }
        })
    }

    /// Stops following the connection. Named apart from `stop(_:)`, which
    /// sends a Stop to a session. Dropping the runtime closes it too.
    public func close() {
        closed = true
        for task in tasks { task.cancel() }
        tasks.removeAll()
    }

    isolated deinit {
        close()
    }

    /// Lets `source` do the settle reads for `ref`, so the read that settles
    /// mutations is the one the conversation folds. Held weakly. `refused`
    /// hears the id of each message to `ref` that the hub refused for good
    /// and that provably did not land.
    public func attach(
        _ source: any MutationThreadSource, to ref: String, refused: (@MainActor (String) -> Void)? = nil
    ) {
        detach(ref)
        sources[ref] = WeakSource(source: source, refused: refused)
        source.observeReadFailures { [weak self] error in
            self?.readFailed(error, for: ref)
        }
        source.observeReads { [weak self] read, started in
            self?.readLanded(read, started: started, for: ref)
        }
        if restingStops.contains(ref) { kick(ref) }
    }

    public func detach(_ ref: String) {
        sources[ref]?.source?.observeReadFailures(nil)
        sources[ref]?.source?.observeReads(nil)
        sources[ref] = nil
    }

    private func noteRefused(_ record: MutationRecord) {
        sources[record.targetRef]?.refused?(record.clientMutationId)
    }

    /// Whether calls go straight out now.
    public var isConnected: Bool { connection.isConnected }

    /// The transport direct calls (an approval, a queued message's removal)
    /// go out on.
    public var transport: any MutationTransport { connection }

    /// Whether `ref` may dispatch now: connected, opened by this generation's
    /// authoritative read, and holding no provisional message that read has
    /// not bound.
    public func isOpen(_ ref: String) -> Bool {
        transport(for: ref) != nil
    }

    private func transport(for targetRef: String) -> (any MutationTransport)? {
        guard connection.isConnected, openTargets[targetRef] == connection.generation,
              !store.awaitsBinding(targetRef) else { return nil }
        return connection
    }

    func connected(generation: Int) async {
        // A ready transition only permits a new authoritative read; it never
        // opens a target by itself. A new connection is a new condition, so
        // the scan's backoff starts over.
        openTargets.removeAll()
        settleFailures.removeAll()
        await settle(followedRefs)
    }

    /// The targets a new connection has to read again: those with work, the
    /// open conversations, and those a refused promotion may be over for.
    private var followedRefs: Set<String> {
        Set(store.targetRefs()).union(sources.keys).union(store.refusedPromotionRefs())
    }

    private func handle(_ event: ConnectionEvent) async {
        switch event {
        case .connected:
            // generations() reports the same handshake.
            return
        case .missed:
            await settle(followedRefs)
        case .notification(let notification):
            if let params = try? notification.params(as: .threadQueueChanged) {
                settleIdentities(settledMutationIds(params))
            } else if let params = try? notification.params(as: .historyUpdated) {
                settleIdentities(settledMutationIds(params))
            } else if let params = try? notification.params(as: .threadPendingMutationsChanged) {
                try? store.pruneRefusedPromotions(params.ref, pending: params.pendingMutations)
                // No turn comes of a message that has ended, so the next one
                // does not wait behind this phone's copy of it.
                settleIdentities(params.pendingMutations.filter(\.hasEnded).map(\.clientMutationId))
            } else if let params = try? notification.params(as: .evenerThreadResync),
                restingStops.contains(params.ref) || !store.accepted(for: params.ref).isEmpty {
                // The hub asks for a new read once a daemon serves the session,
                // which a resting Stop waits for. Another client's Clear arrives
                // as a resync too, and only a settle tells whether an accepted
                // copy still waits.
                await settle([params.ref])
            }
        }
    }

    /// Dispatches what is waiting on open targets and retries the settle of
    /// closed targets that hold work, each once its backoff has passed or its
    /// conversation could read its history again.
    func scan() async {
        guard connection.isConnected else { return }
        let targets = Set(store.targetRefs())
        let open = targets.filter(isOpen)
        await dispatcher.dispatch(open)
        let readable = targets.intersection(unreadHistories).filter { sources[$0]?.source?.historyUnreadable == false }
        await settle(targets.subtracting(open).subtracting(restingStops).filter(settleIsDue).union(readable))
    }

    /// Whether the scan may settle `targetRef` again: the shared retry
    /// backoff after each settle that left it closed (a failed read, a parked
    /// row, a session needing a restart or resume).
    private func settleIsDue(_ targetRef: String) -> Bool {
        guard let failed = settleFailures[targetRef] else { return true }
        return clock.now() - failed.at >= RetryBackoff.delay(afterFailures: failed.count)
    }

    private func settleFailed(_ targetRef: String) {
        settleFailures[targetRef] = (count: (settleFailures[targetRef]?.count ?? 0) + 1, at: clock.now())
    }

    // MARK: Settling

    /// Settles each target by an authoritative read, then opens and
    /// dispatches it unless the session needs a restart or a resume.
    func settle(_ targetRefs: Set<String>) async {
        await withTaskGroup(of: Void.self) { group in
            for targetRef in targetRefs {
                group.addTask { await self.settle(targetRef) }
            }
        }
    }

    private func settle(_ targetRef: String) async {
        let generation = connection.generation
        guard !closed, resuming != targetRef, connection.isConnected, settles[targetRef]?.generation != generation else { return }
        let token = UUID()
        settles[targetRef] = (generation, token)
        openTargets[targetRef] = nil
        unreadHistories.remove(targetRef)
        restingStops.remove(targetRef)
        defer {
            if settles[targetRef]?.token == token { settles[targetRef] = nil }
        }
        let isCurrent = { [weak self] in
            guard let self else { return false }
            return self.settles[targetRef]?.token == token && self.connection.isConnected
                && self.connection.generation == generation
        }
        // A copy accepted after this moment was not in what the read saw, so
        // its absence there proves nothing.
        let readStarted = clock.wallTime()
        let read: ThreadHistoryReadResponse
        do {
            read = try await authoritativeRead(targetRef)
        } catch {
            // The target stays closed; a later scan reads again.
            guard isCurrent() else { return }
            settleFailed(targetRef)
            readFailed(error, for: targetRef)
            return
        }
        guard isCurrent() else { return }
        let recoverySend = store.outbox(for: targetRef).first { $0.resumeForSend == true && $0.state == .submitting }
        if read.thread.evener.ref != targetRef {
            // A lost resume reply can leave the source ref resolving to the
            // replacement. The hub's read of that source owns the new route.
            if let recoverySend, !read.thread.evener.resumeRequired {
                do {
                    try adopt(read.thread, for: recoverySend)
                    kick(read.thread.evener.ref)
                } catch { settleFailed(targetRef) }
            }
            return
        }

        let ids = authoritativeMutationIds(thread: read.thread, changes: read.changes)
        let status = read.thread.status.type
        let restartRequired = status == ThreadStatusValue.restartRequired
        let notLoaded = status == ThreadStatusValue.notLoaded
        let resumeRequired = read.thread.evener.resumeRequired
        var offeredAgain = false
        do {
            try dispatcher.reconcileIdentities(ids)
            if read.listsAllWaitingInput {
                try store.settleUnansweredStops(targetRef) { stop, _ in isStale(stop, by: read) }
                // The projection is complete: a parked row it does not name
                // never landed, and an accepted copy it does not name has.
                try store.restoreProvenAbsent(targetRef, authoritativeIds: ids)
                try store.pruneUnlistedAccepted(targetRef, acceptedBefore: readStarted, authoritativeIds: ids)
                try store.pruneRefusedPromotions(targetRef, pending: read.thread.evener.pendingMutations)
            } else {
                // Without a complete projection, a request that went out is
                // of unknown outcome; it waits for a read that can tell. A
                // Stop that holds a message still to be done settles once no
                // daemon runs the session: only that message can start one.
                // Any other Stop whose turn is known stays: that turn runs
                // again when the session next starts, and the Stop ends it.
                if read.servedWithoutDaemon {
                    try store.settleUnansweredStops(targetRef) { stop, holdsWork in
                        holdsWork || isStale(stop, by: read)
                    }
                    try store.retireReplacedInstanceAccepted(by: MutationTarget(
                        ref: targetRef, threadId: read.thread.id, instanceId: read.thread.evener.instanceId.nonEmpty))
                }
                for row in store.outbox(for: targetRef) where row.state == .submitting && row.attempted {
                    try store.markUnknown(row.clientMutationId, onlyAttempted: true)
                }
                // Only a message behind a parked Clear can start a stopped
                // session, so there the Clear must not hold it. Saved history
                // that stands in for a failed live read says nothing of a stop.
                if notLoaded, !read.isHistoryFallback {
                    let shown = MutationTarget(
                        ref: targetRef, threadId: read.thread.id, instanceId: read.thread.evener.instanceId.nonEmpty)
                    try store.setAsideUnansweredClears(targetRef, shown: shown)
                }
                // No later read can tell what became of the rest: only a
                // request starts a daemon. The originals go out again under
                // their own ids, so the session's journal answers each or
                // runs it once. A Stop waits for the daemon that another
                // request or client starts.
                if read.servedWithoutDaemon, !resumeRequired {
                    offeredAgain = try store.reopenUnanswered(targetRef)
                }
            }
        } catch {
            settleFailed(targetRef)
            return
        }
        await dispatcher.reconcileAcceptedCopies(targetRef, authoritativeIds: ids, on: connection)
        // A parked row holds its whole target until a read can tell what
        // became of it, so the target stays closed and the scan reads again.
        let parked = store.outbox(for: targetRef).contains { $0.state == .blockedUnknown }
        guard isCurrent() else { return }
        // Bound after the read's last suspension, so a message recorded while
        // the read was out is bound by it too and none opens the target unbound.
        do {
            try bindProvisional(targetRef, to: read)
        } catch {
            settleFailed(targetRef)
            return
        }
        // A provisional Send just bound to resume joins any already waiting.
        if !restartRequired,
           let recoverySend = store.outbox(for: targetRef).first(where: { $0.resumeForSend == true && $0.state == .submitting }) {
            if resumeRequired {
                let parentOwnsRecovery = !read.thread.evener.mutationStateAuthoritative && !notLoaded
                    && !read.thread.evener.parentRef.isEmpty
                // A foreign harness is resumed only by the person's own
                // Resume action; a waiting message never resumes it
                // (nativeMutationRuntime's needsHarnessReconnect fence).
                if !parentOwnsRecovery, !isForeignHarness(read.thread.evener.harness) {
                    await resume(recoverySend)
                }
                return
            }
            // Another client may already have resumed this session. Bind
            // the waiting message to the identity the hub just confirmed.
            do { try adopt(read.thread, for: recoverySend) } catch { settleFailed(targetRef); return }
        }
        guard !restartRequired, !resumeRequired, !parked else {
            if parked, read.servedWithoutDaemon,
               store.outbox(for: targetRef).filter(\.holdsItsPlace).allSatisfy(\.payload.isStop) {
                restingStops.insert(targetRef)
            }
            settleFailed(targetRef)
            return
        }
        // Requests that keep going unanswered go out again after growing
        // pauses: each may start a daemon.
        if offeredAgain { settleFailed(targetRef) } else { settleFailures[targetRef] = nil }
        openTargets[targetRef] = generation
        settles[targetRef] = nil
        await dispatcher.dispatch([targetRef])
    }

    /// Whether a Stop with no answer must not go out again: its request names
    /// no turn, so it could end a later one when its own turn is over or
    /// unknown. One whose request is still out waits for that answer.
    private func isStale(_ stop: MutationRecord, by read: ThreadHistoryReadResponse) -> Bool {
        guard !dispatcher.attempting.contains(stop.clientMutationId) else { return false }
        guard let turnId = stoppedTurns[stop.clientMutationId] else { return true }
        return !read.servedWithoutDaemon && read.showsEnd(ofTurn: turnId)
    }

    /// Retires the accepted copies that an open conversation's own read shows
    /// are no longer waiting. A delta names only changed rows, so the rows the
    /// phone holds count as named too.
    private func readLanded(_ read: ThreadHistoryReadResponse, started: Date, for targetRef: String) {
        guard !closed, read.listsAllWaitingInput, read.thread.evener.ref == targetRef,
            !store.accepted(for: targetRef).isEmpty else { return }
        var ids = authoritativeMutationIds(thread: read.thread, changes: read.changes)
        if read.deltaOnly {
            let held = sources[targetRef]?.source?.thread?.history?.turns ?? []
            ids.formUnion(held.flatMap(\.items).compactMap(\.clientMutationId))
        }
        // Display copies only: a write that fails leaves them for the next read.
        _ = try? store.pruneUnlistedAccepted(targetRef, acceptedBefore: started, authoritativeIds: ids)
    }

    /// No later read of a deleted session can open the target or confirm an
    /// accepted message, so everything waits with the refused ones. After any
    /// other failure a later read can: the messages stay as they are.
    private func readFailed(_ error: any Error, for targetRef: String) {
        guard let refusal = error as? WireCallError else { return }
        if refusal.mutationOutcome == .targetDeleted {
            try? store.refuseUnsettled(targetRef, kind: .orphaned)
            try? store.refuseAccepted(targetRef, kind: .orphaned)
        } else if refusal.evenerErrorInfo == ErrorInfo.transcriptHistoryFailed.rawValue {
            unreadHistories.insert(targetRef)
        }
    }

    /// Binds `targetRef`'s provisional messages to the session as `wire`
    /// shows it, oldest first, each decided by the composer's own gate as if
    /// it had been pressed with this read in hand. A message written against
    /// another instance than the one read now is refused, never delivered
    /// into it, unless it follows a Clear of that instance that went out.
    /// Saved history served because the live read failed names no instance, so
    /// a message written against one keeps that fence, as a composer holding
    /// the same read sends, and the hub enforces it.
    private func bindProvisional(_ targetRef: String, to read: ThreadHistoryReadResponse) throws {
        guard store.awaitsBinding(targetRef) else { return }
        let thread = ThreadModel(readFields: read, ref: targetRef, now: clock.wallTime())
        let target = MutationTarget(thread)
        var pendingSend = hasPendingSend(to: targetRef, on: thread, countingProvisional: false)
        try store.bindProvisional(targetRef) { record in
            var bound = target
            if let shown = record.instanceId, shown != target.expectedInstanceId {
                if read.isHistoryFallback {
                    bound.instanceId = shown
                } else if !store.followsUnsettledClear(record) {
                    return .refuse(.instanceChanged)
                }
            }
            if let unsupported = thread.unsupportedInput(
                attachments: record.attachments.map(\.kind),
                selections: record.displayInput?.compactMap(CatalogSelection.from) ?? []
            ) {
                return .refuse(.unsupported(unsupported))
            }
            let decision = thread.sendDecision(hasPendingSend: pendingSend, connected: true)
            guard let verb = ComposerVerb(decision, recovery: thread.sendRecovery) else { return .refuse(.notAccepted(decision.reason)) }
            // A second message bound in this pass sees the first as this
            // phone's pending send, as a second press would.
            pendingSend = true
            return .bind(verb, to: bound)
        }
    }

    private func resume(_ send: MutationRecord) async {
        guard resuming == nil else { return }
        let source = send.targetRef
        resuming = source
        defer { resuming = nil }
        let stopEpochs = store.snapshot.targets.mapValues(\.stopEpoch)
        let requested: @MainActor @Sendable () -> Bool = {
            !self.closed && self.store.outbox(send.clientMutationId)?.state == .submitting
                && self.store.stopEpoch(of: source) == send.stopEpochAtEnqueue
        }
        guard requested() else { return }
        do {
            let thread = try await connection.resumeForSend(source, whileRequested: requested)
            guard requested(), connection.isConnected, !thread.evener.resumeRequired else {
                settleFailed(source)
                return
            }
            let destination = thread.evener.ref
            let stopped = store.stopEpoch(of: destination) > (stopEpochs[destination] ?? 0)
            try adopt(thread, for: send, stopped: stopped)
            // Even a same-ref resume can replace the daemon. Reconcile its
            // receipts and any delivery-uncertain rows before dispatch.
            settles[source] = nil
            kick(thread.evener.ref)
        } catch let refusal as WireCallError {
            if requested() {
                let moved = try? store.transferToRecovery(send.clientMutationId, kind: .rejected, reason: refusal.message)
                if let moved, !moved.attempted { noteRefused(moved) }
            }
        } catch {
            settleFailed(source)
        }
    }

    private func adopt(_ thread: WireThread, for send: MutationRecord, stopped: Bool = false) throws {
        let ref = thread.evener.ref
        guard !ref.isEmpty, !thread.id.isEmpty else { throw HubConnectionError.connectionLost }
        let target = MutationTarget(ref: ref, threadId: thread.id, instanceId: thread.evener.instanceId.nonEmpty)
        if ref != send.targetRef {
            try moveDraft?(send.targetRef, target, send.clientMutationId)
        }
        try store.adoptResumedTarget(target, from: send.targetRef, stopped: stopped)
        if ref != send.targetRef {
            didResume?(send.targetRef, ref)
            openTargets[ref] = nil
        }
    }

    /// The settle read with the serving facts it carried; a hub without the
    /// history read answers `thread/read`, which carries none.
    private func authoritativeRead(_ targetRef: String) async throws -> ThreadHistoryReadResponse {
        if let source = sources[targetRef]?.source {
            return try await source.reread()
        }
        let params = ThreadReadParams(
            ref: targetRef,
            includeTurns: true,
            itemsView: TurnItemsView.full.rawValue,
            itemLimit: Self.settleReadItemLimit
        )
        do {
            return try await connection.request(.evenerThreadHistoryRead, params)
        } catch where isMethodNotFound(error) {
            let response = try await connection.request(.threadRead, params)
            var read = ThreadHistoryReadResponse()
            read.thread = response.thread
            read.changes = response.changes
            return read
        }
    }

    /// Settles every record a live frame names as applied: the daemon has
    /// moved past it, so sending it again could never help.
    public func settleIdentities(_ ids: [String]) {
        try? dispatcher.reconcileIdentities(ids)
    }

    // MARK: Submitting

    /// The stop epoch a press observed. Capture it when the person presses,
    /// before any await, and pass it to `submit`: a Stop that lands in
    /// between makes the message commit held.
    public func stopBarrier(for ref: String) -> MutationStopBarrier {
        MutationStopBarrier(stopEpoch: store.stopEpoch(of: ref))
    }

    /// Writes the message to the outbox and starts sending it. Returns the
    /// durable record; its id is the message's identity for life.
    ///
    /// A `provisional` message is a Send pressed before this connection read
    /// the session: `target` is the identity the phone holds, with no
    /// instance when it holds none, and the settle read chooses its verb
    /// (`MutationRecord.provisional`).
    @discardableResult
    public func submit(
        _ verb: ComposerVerb,
        to target: MutationTarget,
        input: [InputItem],
        display: [InputItem]? = nil,
        attachments: [MutationAttachmentRef] = [],
        composerText: String? = nil,
        composerMentions: [InputMention]? = nil,
        composerAttachmentAnchors: [ComposerAttachmentAnchor]? = nil,
        submittedDraft: UUID? = nil,
        barrier: MutationStopBarrier,
        provisional: Bool = false
    ) throws -> MutationRecord {
        var target = target
        if let clear = clears[target.ref], clear.replaced == target.expectedInstanceId,
           MutationPayload(verb, to: target, input: []).isPlainMessage {
            target = clear.by
        }
        let fence = target.expectedInstanceId
        var intent = MutationIntent(
            targetRef: target.ref,
            threadId: target.threadId.nonEmpty,
            instanceId: fence.nonEmpty,
            payload: MutationPayload(provisional ? .send : verb, to: target, input: input),
            attachments: attachments,
            displayInput: display ?? input,
            composerText: composerText,
            composerMentions: composerMentions,
            composerAttachmentAnchors: composerAttachmentAnchors)
        intent.resumeForSend = !provisional && verb.resumes
        intent.provisional = provisional
        let record = try store.enqueue(intent, barrier: barrier, clientMutationId: nil, submittedDraft: submittedDraft)
        if intent.resumeForSend { openTargets[target.ref] = nil }
        kick(target.ref)
        return record
    }

    /// Sends a refused message again exactly as it first went: the same
    /// method, params and id. For a refusal that left delivery uncertain this
    /// is the one resend that cannot deliver twice: if an earlier attempt
    /// landed, the hub's journal replays it. The refused row must already be
    /// gone from recovery.
    @discardableResult
    public func resend(
        _ refused: MutationRecord, barrier: MutationStopBarrier, resumeForSend: Bool = false, submittedDraft: UUID? = nil
    ) throws -> MutationRecord {
        var intent = MutationIntent(
            targetRef: refused.targetRef,
            threadId: refused.threadId,
            instanceId: refused.instanceId,
            payload: refused.payload,
            attachments: refused.attachments,
            displayInput: refused.displayInput,
            composerText: refused.composerText,
            composerMentions: refused.composerMentions,
            composerAttachmentAnchors: refused.composerAttachmentAnchors)
        intent.resumeForSend = resumeForSend
        let record = try store.enqueue(
            intent, barrier: barrier, clientMutationId: refused.clientMutationId, submittedDraft: submittedDraft,
            createdAt: refused.createdAt)
        if resumeForSend { openTargets[refused.targetRef] = nil }
        kick(refused.targetRef)
        return record
    }

    @discardableResult
    func clear(_ target: MutationTarget) throws -> MutationRecord {
        let record = try store.enqueue(MutationIntent(
            targetRef: target.ref, threadId: target.threadId, instanceId: target.expectedInstanceId,
            payload: .clear(ThreadClearParams(ref: target.ref, expectedInstanceId: target.expectedInstanceId))))
        kick(target.ref)
        return record
    }

    /// Stop, as one durable step: cancels the target's messages that never
    /// went out, raises its stop epoch, and enqueues the interrupt.
    /// `runningTurnId` is the turn the person saw running, nil when the phone
    /// knew none.
    @discardableResult
    public func stop(_ target: MutationTarget, runningTurnId: String?) throws -> MutationRecord {
        let record = try store.enqueueInterruptAndCancel(MutationIntent(
            targetRef: target.ref,
            threadId: target.threadId,
            instanceId: target.expectedInstanceId,
            payload: .interrupt(TurnInterruptParams(ref: target.ref, expectedInstanceId: target.expectedInstanceId))
        ))
        stoppedTurns = stoppedTurns.filter { store.outbox($0.key) != nil }
        stoppedTurns[record.clientMutationId] = runningTurnId
        kick(target.ref)
        return record
    }

    /// "Send now" on a message a Stop held. `barrier` is the press's capture.
    @discardableResult
    public func releaseCanceled(_ clientMutationId: String, on ref: String, barrier: MutationStopBarrier) throws -> Bool {
        let released = try store.releaseCanceled(clientMutationId, targetRef: ref, barrier: barrier)
        if released { kick(ref) }
        return released
    }

    /// "Send now" on a Clear that got no answer.
    @discardableResult
    func releaseUnansweredClear(_ clientMutationId: String, on ref: String) throws -> Bool {
        let released = try store.releaseUnansweredClear(clientMutationId, targetRef: ref)
        if released { kick(ref) }
        return released
    }

    /// Discards a message that has not gone out, that a Stop held, or whose
    /// delivery is unknown. Removing a parked head lets the next message go.
    @discardableResult
    public func discardUndelivered(_ clientMutationId: String, on ref: String) throws -> Bool {
        let discarded = try store.discardUndelivered(clientMutationId, targetRef: ref)
        if discarded { kick(ref) }
        return discarded
    }

    /// Whether the conversation open on `ref` could not read its history.
    /// The person can then take back any message this phone still holds for
    /// it, since the history may never be readable again.
    public func historyUnreadable(_ ref: String) -> Bool {
        sources[ref]?.source?.historyUnreadable == true
    }

    /// Drops a message that waits for an unreadable history.
    @discardableResult
    func withdraw(_ clientMutationId: String, on ref: String) throws -> Bool {
        guard historyUnreadable(ref) else { return false }
        let withdrawn = try store.withdraw(clientMutationId, targetRef: ref)
        if withdrawn { kick(ref) }
        return withdrawn
    }

    private func kick(_ ref: String) {
        Task { [weak self] in
            guard let self else { return }
            if self.isOpen(ref) {
                await self.dispatcher.dispatch([ref])
            } else {
                await self.settle([ref])
            }
        }
    }

    /// Removes one queued message directly, as native does: not through the
    /// outbox, and refused unless its receipt proves exactly that entry left.
    public func cancelQueued(index: Int, entryId: String, on target: MutationTarget) async throws {
        let clientMutationId = ClientMutationID.make()
        let response = try await connection.request(.turnCancelQueued, TurnCancelQueuedParams(
            ref: target.ref,
            index: index,
            clientMutationId: clientMutationId,
            expectedInstanceId: target.expectedInstanceId,
            expectedEntryId: entryId
        ))
        let receipt = response.receipt
        try validateReceipt(
            receipt,
            kind: .cancel,
            clientMutationId: clientMutationId,
            expectedInstanceId: target.expectedInstanceId
        )
        guard response.removedImages >= 0, receipt.threadId == target.threadId,
            receipt.instanceId == target.expectedInstanceId, receipt.queueEntryIds == [entryId]
        else { throw ReceiptRejection.correlationMismatch }
    }

    // MARK: What the composer shows

    /// The person's input to `ref` the thread has not recorded yet, oldest
    /// first: messages on their way, uncertain ones, and accepted ones the
    /// thread does not show yet. Held and refused messages are separate.
    /// While the history is unreadable nothing can show what became of a
    /// message that went out, so its delivery is uncertain.
    public func pendingInputs(for ref: String) -> [PendingInput] {
        let unreadable = historyUnreadable(ref)
        let outbox = store.outbox(for: ref).compactMap { record -> (MutationRecord, PendingInput)? in
            let delivery: PendingInput.Delivery
            switch record.state {
            case .submitting where unreadable: delivery = record.attempted ? .uncertain : .awaitingHistory
            case .submitting: delivery = .sending
            case .blockedUnknown: delivery = .uncertain
            case .canceled, .accepted: return nil
            }
            return Self.pendingInput(record, delivery).map { (record, $0) }
        }
        let accepted = store.accepted(for: ref).compactMap { record -> (MutationRecord, PendingInput)? in
            let delivery: PendingInput.Delivery
            switch record.payload {
            case _ where unreadable: delivery = .uncertain
            case .queue: delivery = .queued
            // A start brings its own turn, so it is on its way until that
            // turn records it.
            case .start: delivery = .sending
            default: delivery = .accepted
            }
            return Self.pendingInput(record, delivery).map { (record, $0) }
        }
        // Oldest first across both stores, as the reference's pending
        // projection orders by creation time.
        return (outbox + accepted)
            .sorted { ($0.0.createdAt, $0.0.intentSequence) < ($1.0.createdAt, $1.0.intentSequence) }
            .map(\.1)
    }

    /// Messages a Stop held before they left the phone: the person sends or
    /// discards each.
    public func heldByStop(for ref: String) -> [MutationRecord] {
        store.outbox(for: ref).filter { $0.state == .canceled && $0.displayInput != nil }
    }

    /// Messages the hub refused, with its reason.
    public func refused(for ref: String) -> [MutationRecord] {
        store.recovery(for: ref)
    }

    /// Whether this phone has input of its own on its way to `ref` that opens
    /// a turn on a session that reads idle (ownPendingSend): the next message
    /// then queues behind it. A turn/start counts until the session shows it,
    /// unless `thread` shows it waiting behind something a Stop parked.
    /// Any other input counts while it waits in the outbox, which sends it
    /// first; once accepted, the session orders it, and a plain Send may
    /// still have to run ahead of what a Stop parked there. A provisional
    /// message counts: whatever its verb becomes, it was pressed first.
    public func hasPendingSend(to ref: String, on thread: ThreadModel?) -> Bool {
        hasPendingSend(to: ref, on: thread, countingProvisional: true)
    }

    private func hasPendingSend(to ref: String, on thread: ThreadModel?, countingProvisional: Bool) -> Bool {
        let behindParked = thread?.startsBehindParked ?? []
        return store.outbox(for: ref).contains {
            $0.payload.isPendingTurn && $0.state != .canceled && (countingProvisional || $0.provisional != true)
        } || store.accepted(for: ref).contains {
            if case .start = $0.payload { !behindParked.contains($0.clientMutationId) } else { false }
        }
    }

    private static func pendingInput(_ record: MutationRecord, _ delivery: PendingInput.Delivery) -> PendingInput? {
        guard let input = record.displayInput else { return nil }
        let kind: PendingInput.Kind
        switch record.payload {
        case .start: kind = .send
        case .queue: kind = .queue
        case .steer: kind = .steer
        case .drain: kind = .drain
        case .promote: kind = .promote
        case .interrupt, .humanNote, .clear: return nil
        }
        let attachments = input.compactMap(\.pendingAttachment)
        var projected = PendingInput(
            id: record.clientMutationId, text: record.inputPreview, attachmentCount: attachments.count, delivery: delivery, kind: kind
        )
        projected.attachmentItems = attachments
        if case .promote(let params) = record.payload { projected.promotedEntryId = params.expectedEntryId }
        if kind == .drain { projected.takenEntryIds = record.queueEntryIds ?? [] }
        projected.isQueueOnlySteer = record.isQueueOnlySteer
        return projected
    }
}
