import AppWire
import AppWireTypes
import Foundation
import Observation

/// A warning the thread could not hold: one that arrived with no active turn,
/// or with an active turn the loaded transcript does not show. Warnings are
/// never recorded in history, so no read brings one back; the transcript
/// shows these from here.
public struct UnplacedWarning: Hashable, Sendable, Identifiable {
    /// Counts up per store, in arrival order.
    public let id: Int
    /// The warning's message, as the hub sent it.
    public let text: String
    public let warning: ItemWarning
    /// The identity (transcript key, else id) of the last item the transcript
    /// showed when the warning arrived; nil when it showed none.
    public let afterItem: String?
}

/// Why the newest read of a thread failed.
public struct ThreadReadFailure: Hashable, Sendable {
    /// The hub error's `evenerErrorInfo`; nil for a transport failure.
    public var errorInfo: String?
    /// The store stopped reading: the hub requires an upgrade, or the session
    /// was deleted.
    public var permanent: Bool
    /// The hub confirmed the target was removed, so its saved history is gone too.
    public var targetDeleted = false
}

/// Something thread sync noticed that is worth a log line but changes no
/// state a view shows.
public enum ThreadSyncDiagnostic: Hashable, Sendable {
    /// A turn-bearing read carried no snapshot identity, so it replaced the
    /// thread wholesale instead of merging by version.
    case readWithoutSnapshot(ref: String)
    /// An older page carried no snapshot identity, or arrived for a thread
    /// without versioned history; it was not merged.
    case pageWithoutSnapshot(ref: String)
}

/// One session's transcript and live state: its history windows and overlay,
/// status, queue and capabilities, kept current from the hub's notifications.
///
/// The store rereads by itself whenever its view may be stale: on a resync, on
/// a new connection, when history is invalidated, when a frame about the
/// transcript changed nothing it shows (a gap), and when a turn settles. A read
/// that fails with the hub's history-failed error marks the history failed
/// once and is not retried in a loop; any other failure retries with backoff
/// while the connection is up, and a new connection rereads anyway.
///
/// Reads, older pages and notifications are folded in the order the hub sent
/// them: each read and page is applied in its answer's own turn
/// (`ThreadWire.request(_:_:apply:)`), never on top of a frame the hub sent
/// after it.
@MainActor
@Observable
public final class ThreadStore {
    public let ref: String
    /// Nil until the first read lands.
    public var model: ThreadModel? { state?.model }
    var isConnectionReady: Bool { wire.isConnectionReady }
    public var canReadBodies: Bool { isConnectionReady && model?.history?.isLive == true }
    /// Kept until a read shows another daemon instance serving the session.
    public private(set) var unplacedWarnings: [UnplacedWarning] = []
    /// Set while the newest read failed; cleared by the next success.
    public private(set) var readFailure: ThreadReadFailure?
    /// Set when a read finds that the hub cannot read the history. A later
    /// read that fails for another reason says nothing of the history, so only
    /// one that lands clears it.
    public private(set) var historyUnreadable = false
    /// Older-page demand. `olderPages.request()` asks for the page before the
    /// oldest loaded one. It reads nothing once the store is closed.
    @ObservationIgnored public let olderPages: HistoryPaging

    /// Items the first window asks for, and each older page.
    static let itemPageSize = 40
    static let outlinePageSize = 1000

    /// The one copy of the thread this store keeps; `model` reads through it.
    /// Folds change it in place. A second stored copy, or a copy held across
    /// a fold, would make every streamed token copy the whole turns array.
    private var state: ThreadSyncState?
    @ObservationIgnored private let wire: any ThreadWire
    @ObservationIgnored private let history: ThreadHistoryWire
    @ObservationIgnored private let lease: ThreadLease
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let diagnose: @MainActor (ThreadSyncDiagnostic) -> Void
    private var readInFlight = false
    @ObservationIgnored private var rereadRequested = false
    /// Counts latest-window reads started, and the callers of
    /// `readLatestWindow()` each waiting for the first read started at or
    /// after the count it names.
    @ObservationIgnored private var readsStarted = 0
    @ObservationIgnored private var readWaiters: [UUID: ReadWaiter] = [:]
    /// The newest read was refused because no connection was ready.
    @ObservationIgnored private var awaitsConnection = false
    /// Request generations issued while the model holds no history.
    @ObservationIgnored private var issuedWithoutHistory: UInt = 0
    @ObservationIgnored private var readFailures = 0
    private var retryTask: Task<Void, Never>?
    @ObservationIgnored private var nextWarningID = 0
    /// Counts connection changes, so a page from before one is dropped.
    @ObservationIgnored private var connectionEpoch = 0
    @ObservationIgnored private var closed = false
    @ObservationIgnored private var checkpointLoad: Task<ConversationCheckpoint?, Never>?
    @ObservationIgnored private var reconnectCheckpoint: ConversationCheckpoint?
    @ObservationIgnored private var supportsOutline = true
    /// Frames a resync said went missing, until a read makes up for them.
    @ObservationIgnored private var missed: MissedFrames?
    @ObservationIgnored private var missedAtReadStart: MissedFrames?
    /// Held pages older than the window that made up for the rest.
    @ObservationIgnored private var stalePages: StalePages?
    /// Reads the stale pages again, on the store's own demand.
    @ObservationIgnored private let pageRereads: HistoryPaging
    @ObservationIgnored private var bodyFetch: Task<Void, any Error>?
    private var usesOutline: Bool { supportsOutline && wire.offersHistoryOutlines }
    /// What arrived since the newest latest-window read went out. Only its
    /// answer tells which of it the answer lacks (`notificationsPastRead`).
    /// Nil when no read is out, or when frames were lost since it went out:
    /// what follows a loss cannot fold onto an answer from before it.
    @ObservationIgnored private var framesDuringRead: FramesDuringRead?
    /// A body fetch completes an outline read at its original position in the frame stream.
    @ObservationIgnored private var framesAfterOutline: [ThreadNotification]?
    @ObservationIgnored private var coldWarningSource: ConversationCheckpoint?
    /// The identity of the saved checkpoint shown for this session before
    /// any read landed.
    @ObservationIgnored var restoredTarget: MutationTarget?
    /// The mutation runtime following this store's latest-window reads.
    @ObservationIgnored var readFailureObserver: (@MainActor (any Error) -> Void)?
    /// Hears each latest-window read once it is folded, with the moment
    /// before its request went out.
    @ObservationIgnored var readObserver: (@MainActor (ThreadHistoryReadResponse, Date) -> Void)?
    @ObservationIgnored private var readStartedAt = Date.distantPast

    var conversationCheckpoint: ConversationCheckpoint? {
        guard let model, let history = model.history, history.isLive, history.failed == nil else { return nil }
        return ConversationCheckpoint(
            ref: ref, threadID: model.threadId, instanceID: model.instanceId ?? "",
            title: model.name, cwd: model.cwd, bootGeneration: history.bootGeneration,
            epoch: history.epoch, snapshot: completeCut, olderCursor: model.olderCursor,
            turns: history.turns, imageSessionID: model.imageSessionId,
            delegateRefs: model.delegateRefs.isEmpty ? nil : model.delegateRefs,
            observedPages: history.observedPages.isEmpty ? nil : history.observedPages)
    }

    /// The cut everything held is complete to. A cut past missed frames would
    /// hide from a delta what they changed.
    private var completeCut: SnapshotIdentity? {
        guard let history = model?.history, history.isLive, let incarnation = history.incarnation?.nonEmpty else { return nil }
        return missed?.since ?? stalePages?.since ?? SnapshotIdentity(incarnation: incarnation, length: Int(history.length))
    }

    private struct MissedFrames: Equatable {
        var since: SnapshotIdentity
        /// Tells a read started before the newest resync from one after it.
        var resyncs: Int
    }

    private struct FramesDuringRead {
        /// The read went out with no thread to fold them into meanwhile.
        let foundNoThread: Bool
        var notifications: [ThreadNotification] = []
    }

    private struct StalePages {
        let since: SnapshotIdentity
        var cursor: String
        /// The oldest position held when the frames went missing.
        let through: ThreadItemPosition
    }

    private struct ReadWaiter {
        let read: Int
        let continuation: CheckedContinuation<ThreadHistoryReadResponse, any Error>
    }

    /// The paging's way back to its store. The paging is made first, so the
    /// store can hold it as a constant; it reads nothing until `store` is set.
    @MainActor
    private final class Paged {
        weak var store: ThreadStore?
    }

    init(
        ref: String,
        wire: any ThreadWire,
        history: ThreadHistoryWire,
        lease: ThreadLease,
        clock: any SessionClock,
        checkpoint: Task<ConversationCheckpoint?, Never>? = nil,
        diagnose: @escaping @MainActor (ThreadSyncDiagnostic) -> Void
    ) {
        self.ref = ref
        self.wire = wire
        self.history = history
        self.lease = lease
        self.clock = clock
        checkpointLoad = checkpoint
        self.diagnose = diagnose
        let paged = Paged()
        olderPages = HistoryPaging(
            clock: clock,
            pageKey: { paged.store?.olderPageKey ?? .unavailable },
            loadPage: { try await paged.store?.loadOlderPage() }
        )
        // Each load reads every stale page, so the key stands for all of them.
        pageRereads = HistoryPaging(
            clock: clock,
            pageKey: { paged.store?.stalePages == nil ? .end : .cursor("") },
            loadPage: { while try await paged.store?.rereadStalePage() == true {} }
        )
        paged.store = self
        _ = pageRereads.activate("store")
    }

    // MARK: Driven by ThreadStores

    func start() {
        requestRead()
    }

    func close() {
        closed = true
        readFailureObserver = nil
        readObserver = nil
        bodyFetch?.cancel()
        retryTask?.cancel()
        retryTask = nil
        olderPages.close()
        pageRereads.close()
        lease.release()
        let waiters = Array(readWaiters.values)
        readWaiters.removeAll()
        for waiter in waiters { waiter.continuation.resume(throwing: ThreadSubscriptionError.released) }
    }

    /// The first connection this store's owner has seen is ready: a store
    /// whose read was refused for want of one reads now. A read still on its
    /// way out finds the connection ready by itself and owes no second one.
    func connectionAvailable() {
        if awaitsConnection { requestRead() }
    }

    /// A new connection or dropped notifications: the history held may be
    /// missing what was published meanwhile, so the next read replaces it.
    func connectionChanged() {
        supportsOutline = true
        if let checkpoint = conversationCheckpoint { reconnectCheckpoint = checkpoint }
        framesDuringRead = nil
        framesAfterOutline = nil
        pageRereads.cancel("store")
        connectionEpoch += 1
        readFailures = 0
        retryTask?.cancel()
        retryTask = nil
        if state?.model.history != nil { mutate { $0.invalidateHistory() } }
        requestRead()
    }

    /// Folds one notification about this thread and rereads when the frame
    /// shows the held view is stale.
    func receive(_ notification: ThreadNotification) {
        if !closed, state == nil, let source = coldWarningSource, case .warning(let warning) = notification {
            // Warnings have no recorded body. Keep their place even if a body fetch
            // races a write and the read must restart at a newer cut.
            let last = source.turns.last(where: { !$0.items.isEmpty })?.items.last
            recordUnplacedWarning(warning, afterItem: last.map(itemIdentity))
            return
        }
        if framesAfterOutline != nil {
            framesAfterOutline?.append(notification)
            if framesAfterOutline?.count == 512 { replayFramesAfterOutline() }
            return
        }
        framesDuringRead?.notifications.append(notification)
        fold(notification)
    }

    /// Folds `notification` into the held thread, if there is one. `again` is
    /// a frame an answer replaced the effect of: the reread it asked for and
    /// the warning it left still stand.
    private func fold(_ notification: ThreadNotification, again: Bool = false) {
        guard !closed, let before = state.map({ FoldFacts($0, for: notification) }) else { return }
        state?.apply(notification, now: clock.wallTime())
        guard let after = state.map({ FoldFacts($0, for: notification) }) else { return }
        if !again, case .warning(let params) = notification, !after.showsActiveTurn {
            recordUnplacedWarning(params, afterItem: before.lastShownItem)
        }
        if case .resync = notification, let since = completeCut {
            missed = MissedFrames(since: since, resyncs: (missed?.resyncs ?? 0) + 1)
        }
        if !again, owesReread(notification, before: before, after: after) { requestRead() }
    }

    /// What deciding a fold's aftermath takes from the thread on either side
    /// of it, as plain values. The thread itself is not held across the fold:
    /// that would make the fold copy its turns instead of changing them in
    /// place.
    private struct FoldFacts {
        var invalidatedAtGeneration: UInt?
        var activeTurnId: String?
        var turnsRevision: UInt
        var needsQueueInput = false
        /// Whether the transcript shows the active turn. Read for a warning
        /// only.
        var showsActiveTurn = false
        /// The identity of the last item the transcript shows. Read for a
        /// warning only.
        var lastShownItem: String?

        init(_ state: ThreadSyncState, for notification: ThreadNotification) {
            invalidatedAtGeneration = state.model.history?.invalidatedAtGeneration
            activeTurnId = state.model.activeTurnId
            turnsRevision = state.turnsRevision
            if case .queueChanged(let frame) = notification, state.model.queue != frame.queue {
                let inputs = QueuedMessageInputs(state.model.pendingMutations, local: [])
                let queue = frame.queue
                needsQueueInput = queue.ids.indices.contains { index in
                    guard queue.imageCount(at: index) + queue.fileCount(at: index) > 0 else { return false }
                    let input = inputs.input(entry: queue.ids[index], mutation: queue.clientMutationIds[safe: index])
                    // The pushed set names an image without its bytes.
                    return input.isEmpty
                        || input.contains { $0.type == InputItemTypeValue.image && $0.data.isEmpty && $0.url.isEmpty }
                }
            }
            guard case .warning = notification else { return }
            showsActiveTurn = activeTurnId != nil && state.model.turns.contains { $0.id == activeTurnId }
            lastShownItem = state.model.turns.last(where: { !$0.items.isEmpty })?.items.last.map(itemIdentity)
        }
    }

    private func owesReread(_ notification: ThreadNotification, before: FoldFacts, after: FoldFacts) -> Bool {
        if case .resync = notification { return true }
        // The queue push names counts. Its owning read supplies names, staged sizes and image previews.
        if before.needsQueueInput { return true }
        // A change to the invalidation threshold must issue a read.
        if before.invalidatedAtGeneration != after.invalidatedAtGeneration, after.invalidatedAtGeneration != nil {
            return true
        }
        // The gap rule: a frame about the transcript that left the turns
        // unchanged was about something the held view is missing. A warning
        // with no active turn is the exception: the wire never records one,
        // so no read could bring it.
        var droppedWarning = false
        if case .warning = notification { droppedWarning = before.activeTurnId == nil }
        if notification.touchesTranscript, !droppedWarning, after.turnsRevision == before.turnsRevision {
            return true
        }
        switch notification {
        case .historyUpdated(let params):
            // A frame that settles a turn owes a read (mobile-native's
            // frameOwesReread). That covers the settled-turn-with-warnings
            // rule too: a settled turn still showing a warning the wire never
            // recorded is one such turn.
            return params.turns.contains { $0.status != ThreadWireValues.Status.inProgress }
        case .jobsTreeUpdated:
            return true
        default:
            return false
        }
    }

    private func recordUnplacedWarning(_ params: WarningParams, afterItem: String?) {
        let folded = WarningFold(params)
        unplacedWarnings.append(
            UnplacedWarning(
                id: nextWarningID,
                text: folded.text,
                warning: folded.itemWarning,
                afterItem: afterItem
            )
        )
        nextWarningID += 1
    }

    // MARK: Latest-window reads

    /// Whether a latest-window read is on the wire or about to be.
    public var isReading: Bool { readInFlight }

    /// Whether a read is still to land: one on the wire, or the retry of one
    /// that failed.
    var owesRead: Bool { readInFlight || retryTask != nil }

    /// Reads the latest window, now or after the read in flight.
    func requestRead() {
        guard !closed else { return }
        if readInFlight {
            rereadRequested = true
            return
        }
        readInFlight = true
        readsStarted += 1
        let read = readsStarted
        Task { await self.performRead(read) }
    }

    /// Reads the latest window, folds it, and returns the hub's answer: the
    /// first read this store starts from now on, so the answer was cut after
    /// this call. For an owner that needs the read itself and not only the
    /// model it leaves, such as settling mutations against it. Throws the
    /// read's error, or `ThreadSubscriptionError.released` once the store is
    /// closed.
    public func readLatestWindow() async throws -> ThreadHistoryReadResponse {
        if closed { throw ThreadSubscriptionError.released }
        try Task.checkCancellation()
        // A read already out may have been cut before this call, so the one
        // that counts is the next to start, now or when that one settles.
        let read = readsStarted + 1
        let id = UUID()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                if closed {
                    continuation.resume(throwing: ThreadSubscriptionError.released)
                    return
                }
                if Task.isCancelled {
                    continuation.resume(throwing: CancellationError())
                    return
                }
                readWaiters[id] = ReadWaiter(read: read, continuation: continuation)
                requestRead()
            }
        } onCancel: {
            Task { @MainActor [weak self] in
                self?.cancelReadWaiter(id)
            }
        }
    }

    private func cancelReadWaiter(_ id: UUID) {
        readWaiters.removeValue(forKey: id)?.continuation.resume(throwing: CancellationError())
    }

    private func performRead(_ read: Int) async {
        awaitsConnection = false
        let disk = await checkpointLoad?.value
        guard !closed else { return }
        let checkpoint = conversationCheckpoint ?? reconnectCheckpoint ?? (state == nil ? disk : nil)
        missedAtReadStart = missed
        readStartedAt = clock.wallTime()
        var generation = issueRead()
        var params = ThreadReadParams(
            includeTurns: true,
            itemsView: TurnItemsView.full.rawValue,
            itemLimit: Self.itemPageSize,
            requestGeneration: generation
        )
        params.ref = ref
        do {
            // Mutation reconciliation consumes the full response window. Ordinary reads
            // and subscriptions can resume the recorded cut the phone already holds.
            if supportsOutline, let checkpoint, checkpoint.ref == ref, let snapshot = checkpoint.snapshot,
                !readWaiters.values.contains(where: { $0.read <= read }) {
                var conditional = params
                conditional.itemsView = "outline"
                if usesOutline { conditional.itemLimit = Self.outlinePageSize }
                conditional.heldSnapshot = snapshot
                if try await resumeRead(read, params: conditional, checkpoint: checkpoint) { return }
                guard !closed else { return }
                // The source could not validate this cut. Retained older pages also
                // belonged to it and must not be spliced into the replacement.
                if supportsOutline, state?.model.history != nil { mutate { $0.invalidateHistory() } }
                generation = issueRead()
                params.requestGeneration = generation
            }
            // Everything a landed read changes is changed in the answer's own
            // turn, so no frame the hub sent after it is folded first.
            if usesOutline, !readWaiters.values.contains(where: { $0.read <= read }) {
                var outline = params
                outline.itemsView = "outline"
                outline.itemLimit = Self.outlinePageSize
                do {
                    _ = try await lease.read(outline) { [weak self] response in self?.readLanded(read, response) }
                    return
                } catch let error as WireCallError where error.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
                    supportsOutline = false
                }
            }
            _ = try await lease.read(params) { [weak self] response in self?.readLanded(read, response) }
        } catch {
            if !closed { readFailed(error, generation: generation) }
            readSettled(read, .failure(error))
        }
    }

    /// An outline delta carries changed rows and fresh session metadata. Only rows
    /// whose new body was omitted need a second request. A replacing outline has its
    /// own paging cursor, so it starts a new full-body window.
    private func resumeRead(
        _ read: Int, params: ThreadReadParams, checkpoint: ConversationCheckpoint
    ) async throws -> Bool {
        let epoch = connectionEpoch
        var applied = false
        var pending: ThreadHistoryReadResponse?
        do {
            _ = try await lease.read(params) { [self] answer in
                guard !closed, epoch == connectionEpoch else { return }
                if !answer.deltaOnly {
                    // A source may answer with an ordinary full read.
                    if !answer.replacedHeldHistory && (usesOutline || answer.thread.turns.allSatisfy({ !$0.items.contains(where: \.bodyOmitted) })) {
                        if usesOutline, answer.requestGeneration == params.requestGeneration,
                            checkpoint.matches(answer), mayResume(checkpoint, generation: params.requestGeneration) {
                            acceptResumedRead(read, answer: answer, checkpoint: checkpoint)
                        } else {
                            readLanded(read, answer)
                        }
                        applied = true
                    }
                    return
                }
                guard answer.requestGeneration == params.requestGeneration, checkpoint.matches(answer),
                    mayResume(checkpoint, generation: params.requestGeneration) else { return }
                var answer = answer
                // Live notifications may have already delivered the full version since our last read.
                if answer.changes?.items.contains(where: \.bodyOmitted) == true {
                    let turns = model?.history?.turns ?? checkpoint.turns
                    let items = checkpoint.itemsNeedingMerge(answer.changes?.items ?? [], held: turns)
                    answer.changes?.items = items
                }
                if !usesOutline, answer.changes?.items.contains(where: \.bodyOmitted) == true {
                    pending = answer
                    framesAfterOutline = []
                    if state == nil { coldWarningSource = checkpoint }
                } else {
                    acceptResumedRead(read, answer: answer, checkpoint: checkpoint)
                    applied = true
                }
            }
        } catch let error as WireCallError where error.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
            if epoch == connectionEpoch { supportsOutline = false }
            return false
        }
        if applied { return true }
        guard var answer = pending, framesAfterOutline != nil, let changes = answer.changes,
            let snapshot = answer.snapshot else { return false }
        defer { replayFramesAfterOutline() }
        do {
            let stillReading: @MainActor () -> Bool = {
                self.connectionEpoch == epoch && !self.closed && self.framesAfterOutline != nil
            }
            guard let items = try await history.hydratedItems(
                changes.items, ref: ref, snapshot: snapshot, bootGeneration: answer.bootGeneration, epoch: answer.epoch,
                whileCurrent: stillReading), stillReading() else { return false }
            answer.changes?.items = items
            acceptResumedRead(read, answer: answer, checkpoint: checkpoint)
            return true
        } catch let error as WireCallError where error.evenerErrorInfo == ErrorInfo.transcriptItemCursorStale.rawValue {
            return false
        } catch where isMethodNotFound(error) || (error as? WireCallError)?.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
            if epoch == connectionEpoch { supportsOutline = false }
            return false
        }
    }

    private func mayResume(_ checkpoint: ConversationCheckpoint, generation: UInt) -> Bool {
        guard let held = model?.history else { return true }
        if let threshold = held.invalidatedAtGeneration {
            return reconnectCheckpoint != nil && threshold < generation && held.pendingIncarnation == nil
                && held.awaited?.epoch == checkpoint.epoch && held.awaited?.bootGeneration == checkpoint.bootGeneration
        }
        return held.incarnation == checkpoint.snapshot?.incarnation && held.failed == nil
    }

    private func acceptResumedRead(_ read: Int, answer: ThreadHistoryReadResponse, checkpoint: ConversationCheckpoint) {
        if state?.model.history?.isLive != true {
            var fields = ThreadModel(readFields: answer, ref: ref, now: clock.wallTime())
            fields.olderFrontier = OlderFrontier(cursor: checkpoint.olderCursor ?? "")
            fields.olderCursor = checkpoint.olderCursor
            if let refs = checkpoint.delegateRefs { fields.delegateRefs.merge(refs) { $0.union($1) } }
            fields.history = HistoryState(
                identity: ReadIdentity(bootGeneration: checkpoint.bootGeneration, epoch: checkpoint.epoch, snapshot: checkpoint.snapshot),
                appliedGeneration: 0, issuedGeneration: answer.requestGeneration, turns: checkpoint.turns)
            fields.history?.observedPages = checkpoint.observedPages ?? []
            if let held = model { fields.keepWaitingInput(of: held) }
            state = ThreadSyncState(model: fields)
        }
        readLanded(read, answer)
    }

    private func replayFramesAfterOutline() {
        let frames = framesAfterOutline
        framesAfterOutline = nil
        for frame in frames ?? [] { receive(frame) }
    }

    /// Folds what overtook `response` onto it.
    private func replayFramesPastRead(_ response: ThreadHistoryReadResponse) {
        guard let during = framesDuringRead else { return }
        for frame in notificationsPastRead(response, during.notifications) { fold(frame, again: !during.foundNoThread) }
    }

    private func readLanded(_ read: Int, _ response: ThreadHistoryReadResponse) {
        if let source = coldWarningSource {
            if source.threadID != response.thread.id || source.imageSessionID != imageSessionId(of: response.thread)
                || source.instanceID != response.thread.evener.instanceId {
                unplacedWarnings.removeAll()
            }
            coldWarningSource = nil
        }
        checkpointLoad = nil
        reconnectCheckpoint = nil
        let disposition = model?.history.map { readDisposition($0, response) } ?? .replace
        if !closed {
            applyRead(response)
            settleMissedFrames(read, response, disposition)
            // A discarded answer replaced nothing, so nothing is folded again.
            if disposition != .discard { replayFramesPastRead(response) }
            if disposition != .discard { readObserver?(response, readStartedAt) }
        }
        replayFramesAfterOutline()
        readFailure = nil
        historyUnreadable = false
        // A retry an earlier failure scheduled has nothing left to do.
        retryTask?.cancel()
        retryTask = nil
        if disposition == .discard, missed != nil, !closed { scheduleRetry() } else { readFailures = 0 }
        if stalePages != nil, !closed { pageRereads.request("store") }
        readSettled(read, .success(response))
    }

    /// What a landed read says about the frames missed before it started. A
    /// delta since their cut names every change and a replacement leaves nothing
    /// older. A merged window is silent about the held pages behind it.
    private func settleMissedFrames(_ read: Int, _ response: ThreadHistoryReadResponse, _ disposition: ReadDisposition) {
        if disposition == .discard { return }
        let started = missed == missedAtReadStart
        if disposition == .replace || disposition == .delta {
            stalePages = nil
            if started { missed = nil } else if disposition == .replace, let cut = response.snapshot { missed?.since = cut }
            return
        }
        guard let gap = missed, started, !response.isHistoryFallback else { return }
        if supportsOutline, readWaiters.values.contains(where: { $0.read <= read }) {
            // Reconciliation asked for the full window; the outline names the changes.
            rereadRequested = true
            return
        }
        missed = nil
        stalePages = nil
        let window = response.thread.turns.flatMap(\.items).compactMap(\.position).min { comparePositions($0, $1) == .orderedAscending }
        if let window, let cursor = response.olderCursor.nonEmpty, let oldest = earliestPosition(model?.history?.turns ?? []),
            comparePositions(oldest, window) == .orderedAscending {
            stalePages = StalePages(since: gap.since, cursor: cursor, through: oldest)
        }
    }

    private func readSettled(_ read: Int, _ outcome: Result<ThreadHistoryReadResponse, any Error>) {
        readInFlight = false
        framesDuringRead = nil
        let settled = readWaiters.values.filter { $0.read <= read }
        readWaiters = readWaiters.filter { $0.value.read > read }
        for waiter in settled { waiter.continuation.resume(with: outcome) }
        if rereadRequested, !closed {
            rereadRequested = false
            requestRead()
        }
    }

    private func issueRead() -> UInt {
        framesDuringRead = FramesDuringRead(foundNoThread: state == nil)
        guard state?.model.history != nil else {
            issuedWithoutHistory += 1
            return issuedWithoutHistory
        }
        var generation: UInt = 0
        mutate { generation = $0.issueLatestWindowRead() }
        return generation
    }

    private func applyRead(_ response: ThreadHistoryReadResponse) {
        let now = clock.wallTime()
        let held = state?.model
        guard response.snapshot != nil else {
            // A read without a snapshot identity cannot be merged by version;
            // it replaces the thread whole.
            diagnose(.readWithoutSnapshot(ref: ref))
            replace(with: ThreadSyncState(hydrating: response, ref: ref, now: now))
            retireUnplacedWarnings(held: held, response: response)
            return
        }
        guard var next = state, next.model.history != nil else {
            replace(with: ThreadSyncState(hydrating: response, ref: ref, now: now))
            retireUnplacedWarnings(held: held, response: response)
            return
        }
        let before = next.model.history?.invalidatedAtGeneration
        let applied = next.applyReadResponse(response, now: now)
        state = next
        if applied { retireUnplacedWarnings(held: held, response: response) }
        // Deferred pages can announce yet another incarnation.
        if let after = next.model.history?.invalidatedAtGeneration, after != before { requestRead() }
    }

    /// Drops the unplaced warnings when an applied read comes from another
    /// owner or daemon instance than the held model's: the instance that
    /// raised them no longer serves this session (mobile-native's
    /// `replacesInstance`). A saved-history fallback, or a read recovering
    /// the held fallback's incarnation, keeps them.
    private func retireUnplacedWarnings(held: ThreadModel?, response: ThreadHistoryReadResponse) {
        guard let held, !unplacedWarnings.isEmpty else { return }
        let thread = response.thread
        let sameOwner = held.threadId == thread.id && held.imageSessionId == imageSessionId(of: thread)
        let sameInstance = held.instanceId == thread.evener.instanceId.nonEmpty
        let recoversHeldHistory =
            held.servingFacts?.isHistoryFallback == true && held.history?.incarnation != nil
            && held.history?.incarnation == response.snapshot?.incarnation
        if sameOwner, sameInstance || response.isHistoryFallback || recoversHeldHistory { return }
        unplacedWarnings.removeAll()
    }

    private func replace(with fresh: ThreadSyncState) {
        issuedWithoutHistory = max(issuedWithoutHistory, fresh.model.history?.issuedGeneration ?? 0)
        var fresh = fresh
        if let held = state?.model { fresh.update { $0.keepWaitingInput(of: held) } }
        state = fresh
    }

    private func readFailed(_ error: any Error, generation: UInt) {
        // A read that never went out for want of a connection failed nothing;
        // the next connection reads.
        if error as? ThreadSubscriptionError == .notConnected {
            awaitsConnection = true
            return
        }
        let wireError = error as? WireCallError
        let info = wireError?.evenerErrorInfo
        if info == ErrorInfo.transcriptHistoryFailed.rawValue {
            // The history shown stays, marked failed, until a read lands. The
            // hub can serve it again without an event to say so.
            mutate { $0.applyHistoryReadFailure(HistoryFailure(errorInfo: info), requestGeneration: generation) }
            historyUnreadable = true
        }
        let deleted = wireError?.mutationOutcome == .targetDeleted
        let permanent = info == ErrorInfo.upgradeRequired.rawValue || deleted
        readFailure = ThreadReadFailure(errorInfo: info, permanent: permanent, targetDeleted: deleted)
        if let wireError { readFailureObserver?(wireError) }
        // A connection that is not ready rereads when the next one is.
        guard !permanent, wire.isConnectionReady else { return }
        scheduleRetry()
    }

    private func scheduleRetry() {
        readFailures += 1
        let delay = RetryBackoff.delay(afterFailures: readFailures)
        retryTask?.cancel()
        retryTask = Task { [clock] in
            do {
                try await clock.sleep(for: delay)
            } catch {
                return
            }
            self.retryTask = nil
            self.requestRead()
        }
    }

    // MARK: Older pages

    /// Reads a detached page without changing the latest history or its cursor.
    func indexedHistoryPage(before: ThreadItemPosition? = nil, cursor: String = "") async throws -> ThreadHistoryTurnsListResponse {
        guard let identity = indexedHistoryIdentity else { throw ThreadSubscriptionError.notConnected }
        let answer = try await history.page(
            ThreadTurnsListParams(ref: ref, cursor: cursor, itemsView: TurnItemsView.full.rawValue,
                                  itemLimit: Self.itemPageSize, before: before), apply: { _ in })
        try validateIndexedHistory(identity, snapshot: answer.snapshot, boot: answer.bootGeneration, epoch: answer.epoch)
        return answer
    }

    func indexedHistoryTurns(_ window: ThreadTurnWindow) async throws -> ThreadHistoryReadResponse {
        guard let identity = indexedHistoryIdentity else { throw ThreadSubscriptionError.notConnected }
        var answer = try await history.read(
            ThreadReadParams(ref: ref, includeTurns: true, itemsView: TurnItemsView.full.rawValue,
                             itemLimit: Self.itemPageSize, turnWindow: window), apply: { _ in })
        if var snapshot = answer.snapshot {
            // The hub and its upstream daemon can each fence their view.
            while snapshot.incarnation.hasPrefix("window1.") {
                guard let source = Self.windowSourceIncarnation(snapshot.incarnation) else { throw CancellationError() }
                snapshot.incarnation = source
            }
            answer.snapshot = snapshot
        }
        try validateIndexedHistory(identity, snapshot: answer.snapshot, boot: answer.bootGeneration, epoch: answer.epoch)
        return answer
    }

    /// Turn-window snapshots fence their view separately from the underlying
    /// item positions. Recover the source fence as AppWire does for a fetch.
    private static func windowSourceIncarnation(_ value: String) -> String? {
        func decode(_ text: Substring) -> Data? {
            let encoded = text.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
            return Data(base64Encoded: encoded + String(repeating: "=", count: (4 - encoded.count % 4) % 4))
        }
        let parts = value.dropFirst("window1.".count).split(separator: ":", omittingEmptySubsequences: false)
        guard parts.count == 2, decode(parts[0])?.count == 32,
              let bytes = decode(parts[1]), !bytes.isEmpty else { return nil }
        return String(data: bytes, encoding: .utf8)
    }

    func indexedHistoryItem(at position: ThreadItemPosition, snapshot: SnapshotIdentity) async throws -> ThreadItem? {
        guard let identity = indexedHistoryIdentity else { throw ThreadSubscriptionError.notConnected }
        let answer = try await wire.request(.evenerThreadHistoryItemsFetch,
            ThreadHistoryItemsFetchParams(ref: ref, incarnation: identity.incarnation, positions: [position]))
        try validateIndexedHistory(identity, snapshot: answer.snapshot, boot: answer.bootGeneration, epoch: answer.epoch)
        guard answer.snapshot == snapshot, answer.missingPositions.isEmpty, answer.remainingPositions.isEmpty,
              answer.items.count == 1 else { return nil }
        return answer.items.first
    }

    struct IndexedHistoryIdentity: Equatable {
        let connection: Int
        let readGeneration: UInt
        let incarnation: String
        let boot: String
        let epoch: UInt
    }

    var indexedHistoryIdentity: IndexedHistoryIdentity? {
        guard !closed, isConnectionReady, let held = model?.history, held.isLive,
              let incarnation = held.incarnation else { return nil }
        return IndexedHistoryIdentity(connection: connectionEpoch, readGeneration: held.appliedGeneration,
                                      incarnation: incarnation, boot: held.bootGeneration, epoch: held.epoch)
    }

    private func validateIndexedHistory(_ identity: IndexedHistoryIdentity, snapshot: SnapshotIdentity?,
                                        boot: String, epoch: UInt) throws {
        try Task.checkCancellation()
        guard indexedHistoryIdentity == identity, snapshot?.incarnation == identity.incarnation,
              identity.boot == boot, epoch == identity.epoch
        else { throw CancellationError() }
    }

    private var olderPageKey: HistoryPageKey {
        // A closed store has released its subscription; a consumer still
        // holding its paging must not read through it.
        guard !closed, let model else { return .unavailable }
        if let cursor = model.olderCursor { return .cursor(cursor) }
        return model.olderFrontier == .none ? .end : .unavailable
    }

    private func loadOlderPage() async throws {
        guard let cursor = model?.olderCursor else { return }
        let epoch = connectionEpoch
        do {
            // Merged in the page's own turn, like a read.
            try await readPage(cursor) { [weak self] page in
                self?.olderPageLanded(page, cursor: cursor, epoch: epoch)
            }
        } catch let error as WireCallError where error.evenerErrorInfo == ErrorInfo.transcriptItemCursorStale.rawValue {
            // The cursor outlived its history: one latest-window read brings a
            // fresh one, unless the thread already moved on.
            if pageStillCurrent(cursor: cursor, epoch: epoch) {
                reconnectCheckpoint = nil
                mutate { $0.invalidateHistory() }
                requestRead()
            }
        }
    }

    private func readPage(_ cursor: String, apply: @escaping @MainActor (ThreadHistoryTurnsListResponse) -> Void) async throws {
        let params = ThreadTurnsListParams(
            ref: ref,
            cursor: cursor,
            itemsView: usesOutline ? "outline" : TurnItemsView.full.rawValue,
            itemLimit: usesOutline ? Self.outlinePageSize : Self.itemPageSize
        )
        do {
            _ = try await history.page(params, apply: apply)
        } catch let error as WireCallError where usesOutline && error.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
            supportsOutline = false
            try await readPage(cursor, apply: apply)
        }
    }

    /// Reads the newest stale page and merges it in place; the reader's own
    /// older cursor stays. Returns whether another one can follow at once.
    private func rereadStalePage() async throws -> Bool {
        guard !closed, let cursor = stalePages?.cursor, model?.history?.isLive == true else { return false }
        let epoch = connectionEpoch
        var advanced = false
        do {
            try await readPage(cursor) { [weak self] page in
                guard let self, !closed, epoch == connectionEpoch, let stale = stalePages, stale.cursor == cursor,
                    let held = model?.history, !page.isHistoryFallback else { return }
                let merges = pageDisposition(held, page) == .merge
                mergePage(page, takeCursor: false)
                guard merges else { return }
                let first = page.data.flatMap(\.items).compactMap(\.position).min { comparePositions($0, $1) == .orderedAscending }
                if let next = page.nextCursor.nonEmpty,
                    first.map({ comparePositions($0, stale.through) == .orderedDescending }) ?? true {
                    stalePages?.cursor = next
                    advanced = next != cursor
                } else {
                    stalePages = nil
                }
            }
        } catch let error as WireCallError where error.evenerErrorInfo == ErrorInfo.transcriptItemCursorStale.rawValue {
            // A new window names a cursor that works, and the same pages stay owed.
            if epoch == connectionEpoch, stalePages?.cursor == cursor, let since = completeCut {
                missed = MissedFrames(since: since, resyncs: (missed?.resyncs ?? 0) + 1)
                requestRead()
            }
        }
        return advanced
    }

    private func olderPageLanded(_ page: ThreadHistoryTurnsListResponse, cursor: String, epoch: Int) {
        // A page that lands after the thread moved on (another cursor, a new
        // connection, or a latest-window read in flight) would merge into a
        // view it was not read against.
        guard pageStillCurrent(cursor: cursor, epoch: epoch) else { return }
        mergePage(page, takeCursor: true)
    }

    private func mergePage(_ page: ThreadHistoryTurnsListResponse, takeCursor: Bool) {
        let before = model?.history?.invalidatedAtGeneration
        var merged = false
        mutate { merged = $0.mergeOlderItemPage(page, takeCursor: takeCursor) }
        if !merged { diagnose(.pageWithoutSnapshot(ref: ref)) }
        // A page from a newer incarnation invalidates history, which must
        // issue a read.
        if let after = model?.history?.invalidatedAtGeneration, after != before { requestRead() }
    }

    private func pageStillCurrent(cursor: String, epoch: Int) -> Bool {
        !closed && epoch == connectionEpoch && !readInFlight && model?.olderCursor == cursor
    }

    // MARK: State

    /// A viewport, evidence page and Find share the same body requests. A
    /// full item stays in recorded history at its version, including on disk.
    public func hydrateBodies(at positions: [ThreadItemPosition]) async throws {
        var wanted = Set<ThreadItemPosition>()
        let ordered = positions.filter { wanted.insert($0).inserted }
        guard !wanted.isEmpty else { return }
        while !Task.isCancelled, !closed {
            if let bodyFetch {
                try await bodyFetch.value
                continue
            }
            guard let model, let held = model.history, held.isLive, let incarnation = held.incarnation else {
                throw ThreadSubscriptionError.notConnected
            }
            let items = held.turns.lazy.flatMap(\.items).filter { item in
                item.bodyOmitted == true && item.position.map(wanted.contains) == true
            }
            let omitted = Dictionary(items.compactMap { item in item.position.map { ($0, item) } }, uniquingKeysWith: { _, last in last })
            let batch: [ThreadItem] = ordered.compactMap { omitted[$0] }.prefix(32).map { item in
                ThreadItem(type: item.type, id: item.id, transcriptKey: item.transcriptKey ?? "", position: item.position,
                           turnId: item.turnId, bodyOmitted: true, version: item.version ?? 0)
            }
            guard !batch.isEmpty else { return }
            let epoch = connectionEpoch
            let generation = held.bootGeneration
            let historyEpoch = held.epoch
            let snapshot = SnapshotIdentity(incarnation: incarnation, length: Int(held.length))
            guard wire.isConnectionReady else { throw ThreadSubscriptionError.notConnected }
            let task = Task { @MainActor in
                defer { bodyFetch = nil }
                let current: @MainActor () -> Bool = { [self] in
                    !closed && connectionEpoch == epoch && self.model?.history?.isLive == true
                        && self.model?.history?.incarnation == incarnation && self.model?.history?.epoch == historyEpoch
                        && self.model?.history?.bootGeneration == generation
                }
                let fetched: [ThreadItem]?
                do {
                    fetched = try await history.hydratedItems(batch, ref: ref, snapshot: snapshot,
                        bootGeneration: generation, epoch: historyEpoch, whileCurrent: current)
                } catch where isMethodNotFound(error) || (error as? WireCallError)?.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
                    if current() {
                        supportsOutline = false
                        requestRead()
                    }
                    throw error
                }
                guard let bodies = fetched, current() else {
                    if current() { requestRead() }
                    throw CancellationError()
                }
                mutate { state in
                    var history = state.heldHistory
                    let fragment = wireFragment(turns: [], items: bodies, imageSessionRoute: state.model.imageSessionRoute)
                    history.turns = mergeHistory(history.turns, fragment, heldOnly: true)
                    state.withDisplay(history: history, overlay: state.overlayOrEmpty)
                }
            }
            bodyFetch = task
            try await task.value
        }
        throw CancellationError()
    }

    private func mutate(_ body: (inout ThreadSyncState) -> Void) {
        guard state != nil else { return }
        body(&state!)
    }
}
