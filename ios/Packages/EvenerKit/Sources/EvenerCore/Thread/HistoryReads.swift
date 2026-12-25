import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/transcriptHistory.ts and
// transcriptItems.ts (threadFields): applying history reads and backfill
// pages to a thread.

extension ThreadModel {
    /// The model one read builds by itself: every field a read sets except
    /// the transcript (turns, history, overlay and the running turn).
    init(readFields response: ThreadHistoryReadResponse, ref: String, now: Date) {
        let thread = response.thread
        let evener = thread.evener
        self.init(ref: ref, threadId: thread.id, lastFrameAt: now)
        servingFacts = HistoryServingFacts(response)
        parentRef = evener.parentRef.nonEmpty
        kind = evener.kind.nonEmpty
        harness = evener.harness
        failureTitle = evener.failure?.title ?? ""
        harnessFailure = evener.harnessFailure
        harnessFailureText = evener.harnessFailureText
        imageSessionId = EvenerCore.imageSessionId(of: thread)
        instanceId = evener.instanceId.nonEmpty
        name = thread.name
        status = thread.status
        resumeRequired = evener.resumeRequired
        mutationStateAuthoritative = evener.mutationStateAuthoritative
        resumeOnlyFoldable = evener.resumeOnlyFoldable
        artifactsDir = evener.artifactsDir.nonEmpty
        scratchDir = evener.scratchDir.nonEmpty
        modelProvider = thread.modelProvider
        // The wire's one overloaded model field; thread/model/changed splits it.
        model = thread.modelProvider
        // The provider instance the snapshot names for that model, when it
        // names both.
        modelProfile = !evener.profile.isEmpty && !thread.modelProvider.isEmpty ? evener.profile : nil
        reasoningEffort = evener.reasoningEffort.nonEmpty
        defaultReasoningEffort = evener.defaultReasoningEffort.nonEmpty
        visionModel = evener.visionModel
        manager = evener.manager
        askPending = evener.askPending
        awaitingAnswer = evener.awaitingAnswer
        pendingEscalations = evener.pendingEscalations
        pendingAcpPermissions = evener.pendingAcpPermissions
        // evener.activeTurnId first; a snapshot turn still in progress is the
        // fallback for sources that do not fill it.
        activeTurnId = evener.activeTurnId.nonEmpty
            ?? thread.turns.first(where: { $0.status == ThreadWireValues.Status.inProgress })?.id
        queue = evener.queue
        pendingMutations = evener.pendingMutations
        waitingInputUnknown = evener.waitingInputUnknown
        conversationProvenance = evener.conversationProvenance
        tasks = evener.tasks
        if let diagnostics = evener.diagnostics {
            self.diagnostics = ThreadDiagnostics(
                commands: diagnostics.commands,
                plugins: diagnostics.plugins?.map(\.name)
            )
        }
        delegates = evener.diagnostics?.delegates ?? []
        for delegate in delegates { rememberDestination(of: delegate) }
        skills = evener.diagnostics?.skills ?? []
        turnSlots = evener.diagnostics?.turnSlots
        olderCursor = response.olderCursor.nonEmpty
        capabilities = evener.capabilities
        capabilitySource = .read
        goal = evener.goal
        humanNote = evener.humanNote
        agentNote = evener.agentNote
        sessionUrls = evener.sessionUrls
        apply(
            ThreadMeters(
                contextPressure: evener.contextPressure, contextUsed: evener.contextUsed,
                contextWindow: evener.contextWindow, contextAssumed: evener.contextAssumed,
                compactionThreshold: evener.compactionThreshold, usage: evener.usage, cost: evener.cost,
                workMillis: evener.workMillis, activeTurnStartedAt: evener.activeTurnStartedAt))
        // Absent is "nobody counted", never 0.
        failedToolCalls = evener.failedToolCalls
        // A usage-limit wait installs only when the summary carries its stamp;
        // an unstamped summary installs nothing.
        if let failure = evener.failure, failure.waitStartedAt > 0 {
            quotaResumesAt = wireInstant(milliseconds: failure.resumesAt)
            quotaWaitStartedAt = failure.waitStartedAt
        }
        access = evener.access
        lastTurnEndedAt = wireInstant(milliseconds: evener.lastTurnEndedAt)
        reasoningEffortLevels = evener.reasoningEffortLevels
        supportsReasoning = evener.supportsReasoning
        cwd = thread.cwd
        gitBranch = thread.gitInfo?.branch.nonEmpty
        gitOrigin = thread.gitInfo?.originUrl.nonEmpty
        projectPath = thread.projectPath.nonEmpty
        createdAt = wireInstant(seconds: thread.createdAt)
        updatedAt = wireInstant(seconds: thread.updatedAt)
    }

    /// Installs the figures a turn moves, complete: a read and a status frame
    /// carry the same ones, and one left out is one the session has not got.
    mutating func apply(_ meters: ThreadMeters) {
        contextUsed = meters.contextUsed
        contextWindow = meters.contextWindow
        contextPressure = meters.contextPressure
        contextAssumed = meters.contextAssumed
        compactionThreshold = meters.compactionThreshold
        usage = meters.usage
        cost = meters.cost.nonEmpty
        workMillis = meters.workMillis
        activeTurnStartedAt = wireInstant(milliseconds: meters.activeTurnStartedAt)
    }

    /// Keeps the waiting input `held` shows for the same thread when the read
    /// behind this model could not tell what waits. A read that could keeps
    /// the starts `held` knows to be due while all of them still wait: a turn
    /// that began since would have taken the first.
    mutating func keepWaitingInput(of held: ThreadModel) {
        guard held.threadId == threadId else { return }
        guard waitingInputUnknown else {
            let accepted = pendingMutations.filter { $0.executionState == "accepted" }
            if status.type != ThreadStatusValue.active, held.startsDue.isSubset(of: accepted.map(\.clientMutationId)) {
                startsDue = held.startsDue
            }
            return
        }
        queue = held.queue
        pendingMutations = held.pendingMutations
        startsDue = held.startsDue
    }

    /// `fields` laid over this model, as the reference spreads a read's
    /// fields over the held model: fields a read sets only when present keep
    /// the held value when absent; every other field is the read's.
    func overlaying(readFields fields: ThreadModel) -> ThreadModel {
        var next = fields
        next.parentRef = fields.parentRef ?? parentRef
        next.kind = fields.kind ?? kind
        next.instanceId = fields.instanceId ?? instanceId
        next.modelProfile = fields.modelProfile ?? modelProfile
        next.conversationProvenance = fields.conversationProvenance ?? conversationProvenance
        next.diagnostics = fields.diagnostics ?? diagnostics
        next.access = fields.access ?? access
        next.keepWaitingInput(of: self)
        // A read never names these; they carry over.
        next.turns = turns
        next.history = history
        next.overlay = overlay
        next.runningTurnId = runningTurnId
        next.olderFrontier = olderFrontier
        next.modelRetry = modelRetry
        next.quotaWaitEndedStamp = quotaWaitEndedStamp
        next.quotaRetryOutputBaseline = quotaRetryOutputBaseline
        if fields.quotaWaitStartedAt == nil {
            next.quotaResumesAt = quotaResumesAt
            next.quotaWaitStartedAt = quotaWaitStartedAt
        }
        return next
    }
}

extension OlderFrontier {
    /// The frontier a source response names: its cursor, or the end of
    /// history when it carries none.
    init(cursor: String) {
        self = cursor.isEmpty ? .none : .cursor(cursor)
    }
}

extension ThreadSyncState {
    /// The whole state one read builds. A versioned read (one that names its
    /// snapshot) builds versioned history and the overlay; a read without a
    /// snapshot keeps the turns it carries as display turns, with no history.
    init(hydrating response: ThreadHistoryReadResponse, ref: String, now: Date) {
        var model = ThreadModel(readFields: response, ref: ref, now: now)
        model.olderFrontier = OlderFrontier(cursor: response.olderCursor)
        let route = model.imageSessionRoute
        guard response.snapshot != nil else {
            model.turns = response.thread.turns.map { TurnModel(wire: $0, imageSessionRoute: route) }
            self.init(model: model)
            return
        }
        model.runningTurnId = response.thread.evener.activeTurnId.nonEmpty
        let history = HistoryState(
            identity: ReadIdentity(response),
            appliedGeneration: response.requestGeneration,
            issuedGeneration: response.requestGeneration,
            turns: mergeHistory([], splitWireTurns(response.thread.turns, imageSessionRoute: route))
        )
        self.init(model: model)
        withDisplay(history: history, overlay: OverlayRecord(response.overlay))
    }

    /// The model's history, or the empty history before any read.
    var heldHistory: HistoryState { model.history ?? HistoryState() }

    /// Records a new latest-window read and returns the request generation it
    /// carries. The counter is per thread and never resets.
    mutating func issueLatestWindowRead() -> UInt {
        var history = heldHistory
        history.issuedGeneration += 1
        let generation = history.issuedGeneration
        update { $0.history = history }
        return generation
    }

    /// Marks history invalid so the next latest-window answer issued after
    /// this replaces it whole. Deferred pages are kept.
    mutating func invalidateHistory() {
        let history = invalidated(heldHistory)
        update { $0.history = history }
    }

    /// Records that the latest-window read issued as `requestGeneration`
    /// failed with the hub's history-failed error. Held history stays, and
    /// nothing merges until a later latest-window read succeeds, while the
    /// overlay keeps updating. A failure that applies ends the invalid state,
    /// so a store does not reissue the read in a loop. A failure of a
    /// superseded read changes nothing.
    mutating func applyHistoryReadFailure(_ failure: HistoryFailure, requestGeneration: UInt) {
        let held = heldHistory
        if requestGeneration < held.issuedGeneration { return }
        if let threshold = held.invalidatedAtGeneration, requestGeneration <= threshold { return }
        var history = held
        history.invalidatedAtGeneration = nil
        history.awaited = nil
        history.failed = failure
        update { $0.history = history }
    }

    /// Applies a latest-window read issued through `issueLatestWindowRead`.
    /// Returns false when the read was discarded.
    @discardableResult
    mutating func applyReadResponse(_ response: ThreadHistoryReadResponse, now: Date) -> Bool {
        let held = heldHistory
        let disposition = readDisposition(held, response)
        if disposition == .discard { return false }
        let fallback = response.isHistoryFallback
        let fields = ThreadModel(readFields: response, ref: model.ref, now: now)
        let route = fields.imageSessionRoute
        let fresh = splitWireTurns(response.thread.turns, imageSessionRoute: route)
        var turns: [TurnModel]
        var olderCursor = response.olderCursor.nonEmpty
        var olderFrontier = OlderFrontier(cursor: response.olderCursor)
        if disposition == .replace {
            turns = mergeHistory([], fresh)
        } else if disposition == .delta {
            turns = withoutEphemeralFlushRows(held.turns)
            if let changes = response.changes {
                var fragment = wireFragment(turns: changes.turns, items: changes.items, imageSessionRoute: route)
                if let oldest = earliestPosition(turns) {
                    fragment.items.removeAll { $0.position != nil && comparePositions($0.position, oldest) == .orderedAscending }
                    fragment.turns.removeAll { turnPosition($0) != nil && comparePositions(turnPosition($0), oldest) == .orderedAscending }
                }
                turns = mergeHistory(turns, fragment)
            }
            olderCursor = model.olderCursor
            olderFrontier = model.olderFrontier
        } else {
            let window = fragmentRange(fresh.items)
            let replaces = response.replacesHistoryWindow
            let observed = replaces && !response.servedFrom.isEmpty
            let windowStart = window?.first ?? ThreadItemPosition(entry: 0, item: 0)
            if observed {
                turns = replaceObservedWindow(held, fresh: fresh, from: windowStart, to: nil, snapshot: response.snapshot?.length ?? 0)
            } else if replaces {
                turns = dropItemsInRange(held.turns, from: windowStart)
            } else {
                turns = held.turns
            }
            // Held older pages keep their own cursor, but only when they
            // recorded a provenance: an unknown frontier is no evidence of a
            // held continuation.
            let oldest = earliestPosition(turns)
            if fallback, model.olderFrontier != .unknown, model.olderCursor != nil {
                // A saved fallback window never replaces the live
                // continuation held history names.
                olderCursor = model.olderCursor
                olderFrontier = model.olderFrontier
            } else if let oldest, window == nil || comparePositions(oldest, window?.first) == .orderedAscending {
                if model.olderFrontier != .unknown {
                    olderCursor = model.olderCursor
                    olderFrontier = model.olderFrontier
                }
            }
            if !observed {
                let fragment = fallback ? held.excludingOlderItems(fresh, snapshot: response.snapshot?.length ?? 0) : fresh
                turns = mergeHistory(turns, fragment)
            }
            if let changes = response.changes {
                turns = mergeHistory(
                    turns,
                    wireFragment(turns: changes.turns, items: changes.items, imageSessionRoute: route),
                    heldOnly: true
                )
            }
        }
        let identity = fallback && disposition != .delta ? ReadIdentity(held: held) : ReadIdentity(response)
        var history = HistoryState(
            identity: identity,
            appliedGeneration: response.requestGeneration,
            issuedGeneration: max(held.issuedGeneration, response.requestGeneration),
            turns: turns
        )
        history.unansweredResync = held.resyncLeft(by: response, disposition)
        if fallback && disposition != .delta { history.readLength = held.readLength }
        if disposition != .replace { history.observedPages = held.observedPages }
        let previous = model
        var next = previous.overlaying(readFields: fields)
        if disposition == .delta, previous.threadId == fields.threadId,
           previous.imageSessionId == fields.imageSessionId, previous.instanceId == fields.instanceId {
            next.delegateRefs.merge(previous.delegateRefs) { $0.union($1) }
        }
        // The read is the authority on the served roots and the running turn.
        next.artifactsDir = fields.artifactsDir
        next.scratchDir = fields.scratchDir
        next.runningTurnId = response.thread.evener.activeTurnId.nonEmpty
        next.servingFacts = fields.servingFacts
        next.olderCursor = olderCursor
        next.olderFrontier = olderFrontier
        let quotaWait = reconcileQuotaWait(
            held: previous,
            fresh: QuotaReadFacts(
                instanceId: fields.instanceId,
                bootGeneration: response.bootGeneration.nonEmpty,
                quotaResumesAt: fields.quotaResumesAt,
                quotaWaitStartedAt: fields.quotaWaitStartedAt,
                runningTurnId: response.thread.evener.activeTurnId.nonEmpty,
                turns: turns,
                fallback: fallback
            )
        )
        next.quotaResumesAt = quotaWait.resumesAt
        next.quotaWaitStartedAt = quotaWait.waitStartedAt
        if case .set(let stamp) = quotaWait.endedStamp { next.quotaWaitEndedStamp = stamp }
        if quotaWait.retireChip { next.modelRetry = nil }
        update { $0 = next }
        withDisplay(history: history, overlay: OverlayRecord(response.overlay))
        let nonLive = readIsNonLive(bootGeneration: response.bootGeneration.nonEmpty, fallback: fallback)
        let baseline = retryOutputBaselineAfterRead(held: previous, next: model, nonLive: nonLive)
        update { $0.quotaRetryOutputBaseline = baseline }
        for deferred in held.deferredPages where deferred.snapshot?.incarnation == history.incarnation {
            mergeVersionedPage(deferred, takeCursor: false)
        }
        return true
    }

    /// Folds one backfill page. Returns false when the page carried no
    /// snapshot identity or the model holds no versioned history, which this
    /// port does not merge (the reference's unversioned turn merge is left
    /// out). A page read again keeps the held older cursor.
    mutating func mergeOlderItemPage(_ page: ThreadHistoryTurnsListResponse, takeCursor: Bool = true) -> Bool {
        guard model.history != nil, page.snapshot != nil else { return false }
        mergeVersionedPage(page, takeCursor: takeCursor)
        return true
    }

    private mutating func mergeVersionedPage(_ page: ThreadHistoryTurnsListResponse, takeCursor: Bool) {
        let held = heldHistory
        switch pageDisposition(held, page) {
        case .discard:
            return
        case .deferUntilLatest:
            var history = held
            history.deferredPages.append(page)
            update { $0.history = history }
        case .invalidate:
            // A page of the incarnation it just announced waits for that
            // incarnation's latest window.
            var history = invalidated(held, ReadIdentity(page).signal)
            if history.pendingIncarnation == page.snapshot?.incarnation { history.deferredPages.append(page) }
            update { $0.history = history }
        case .merge:
            let fresh = splitWireTurns(page.data, imageSessionRoute: model.imageSessionRoute)
            let range = page.replacesHistoryWindow ? fragmentRange(fresh.items) : nil
            let servingFacts = HistoryServingFacts(page: page)
            let snapshot = page.snapshot?.length ?? 0
            var history = held
            let turns: [TurnModel]
            if let range, servingFacts != nil {
                turns = replaceObservedWindow(held, fresh: fresh, from: range.first, to: range.last, snapshot: snapshot)
                history.record(ObservedHistoryPage(first: range.first, last: range.last, snapshot: snapshot))
            } else {
                let base = range.map { dropItemsInRange(held.turns, from: $0.first, to: $0.last) } ?? held.turns
                turns = mergeHistory(base, held.excludingOlderItems(fresh, snapshot: snapshot))
            }
            update { model in
                // A page naming no successor cursor names the end of older
                // history for the range it serves.
                if takeCursor { model.setOlderFrontier(cursor: page.nextCursor.nonEmpty) }
                if let servingFacts { model.servingFacts = servingFacts }
            }
            // Reading an older range cannot advance the live history cut.
            history.turns = turns
            withDisplay(history: history, overlay: overlayOrEmpty)
        }
    }
}

/// Whether a read carries no live generation: a saved-index success or a
/// failed-live fallback. Neither observes the live daemon.
func readIsNonLive(bootGeneration: String?, fallback: Bool) -> Bool {
    guard let bootGeneration else { return fallback }
    return BootGeneration.live(bootGeneration) == nil
}

/// What a read says about the wait it merges against the held model.
struct QuotaReadFacts {
    var instanceId: String?
    var bootGeneration: String?
    var quotaResumesAt: Date?
    var quotaWaitStartedAt: UInt?
    var runningTurnId: String?
    /// The read's merged turns.
    var turns: [TurnModel]
    var fallback: Bool
}

/// The wait fields after a read merge.
struct QuotaWaitFields {
    enum EndedStamp {
        /// The held value stands.
        case keep
        case set(UInt?)
    }

    var resumesAt: Date?
    var waitStartedAt: UInt?
    var endedStamp: EndedStamp
    /// Whether the held retry chip dies with this merge.
    var retireChip: Bool
}

/// Reconciles the wait a read names with the one the model holds
/// (reconcileQuotaWait). A read is the authority on which wait stands; its
/// stamp ordering decides how that authority meets a held wait:
/// - a newer wait is adopted whole and retires the held quota chip;
/// - the same stamp refreshes the deadline and keeps the chip;
/// - an older or ended wait is not news;
/// - no wait at all ends a held stamped wait, recording its stamp as ended.
/// Stamps are a per-runtime sequence, so a changed instance or boot voids
/// every held stamp first.
func reconcileQuotaWait(held: ThreadModel, fresh: QuotaReadFacts) -> QuotaWaitFields {
    if readIsNonLive(bootGeneration: fresh.bootGeneration, fallback: fresh.fallback) {
        let ended: QuotaWaitFields.EndedStamp =
            (held.quotaWaitEndedStamp ?? 0) > 0 ? .set(held.quotaWaitEndedStamp) : .keep
        return QuotaWaitFields(
            resumesAt: held.quotaResumesAt, waitStartedAt: held.quotaWaitStartedAt, endedStamp: ended,
            retireChip: false)
    }
    var runtimeChanged = false
    if let freshInstance = fresh.instanceId, let heldInstance = held.instanceId, freshInstance != heldInstance {
        runtimeChanged = true
    }
    if let freshBoot = fresh.bootGeneration, let heldHistory = held.history, freshBoot != heldHistory.bootGeneration {
        runtimeChanged = true
    }
    let heldWaitStamp = held.quotaWaitStartedAt ?? 0
    let heldStamp = runtimeChanged ? 0 : heldWaitStamp
    let readStamp = fresh.quotaWaitStartedAt ?? 0
    let endedStamp = runtimeChanged ? 0 : (held.quotaWaitEndedStamp ?? 0)
    let endedFields: QuotaWaitFields.EndedStamp =
        runtimeChanged ? .set(nil) : endedStamp > 0 ? .set(endedStamp) : .keep
    let heldQuotaChip = held.modelRetry?.errorClass == ThreadWireValues.RetryErrorClass.quotaExceeded
    if readStamp > 0 {
        if readStamp == heldStamp {
            return QuotaWaitFields(
                resumesAt: fresh.quotaResumesAt, waitStartedAt: readStamp, endedStamp: endedFields, retireChip: false)
        }
        if readStamp > heldStamp, readStamp > endedStamp {
            return QuotaWaitFields(
                resumesAt: fresh.quotaResumesAt, waitStartedAt: readStamp, endedStamp: endedFields,
                retireChip: heldQuotaChip)
        }
        let ended: QuotaWaitFields.EndedStamp =
            endedStamp > 0 || readStamp > 0 ? .set(max(endedStamp, readStamp)) : .keep
        return QuotaWaitFields(
            resumesAt: held.quotaResumesAt, waitStartedAt: held.quotaWaitStartedAt, endedStamp: ended,
            retireChip: false)
    }
    if runtimeChanged, heldWaitStamp > 0 || held.quotaWaitEndedStamp != nil {
        return QuotaWaitFields(resumesAt: nil, waitStartedAt: nil, endedStamp: .set(nil), retireChip: heldQuotaChip)
    }
    if heldStamp > 0 {
        return QuotaWaitFields(
            resumesAt: nil, waitStartedAt: nil, endedStamp: .set(max(endedStamp, heldStamp)), retireChip: true)
    }
    let retryingTurn = held.modelRetry?.turnId ?? held.runningTurnId
    var liveZeroDelayRetry = false
    if held.modelRetry?.delayMs == 0, let retryingTurn, fresh.runningTurnId == retryingTurn {
        liveZeroDelayRetry = !readCarriesNewModelOutput(held: held, turns: fresh.turns, turnId: retryingTurn)
    }
    let endedQuotaChip = heldStamp == 0 && endedStamp > 0 && heldQuotaChip && !liveZeroDelayRetry
    return QuotaWaitFields(
        resumesAt: held.quotaResumesAt, waitStartedAt: nil, endedStamp: endedFields, retireChip: endedQuotaChip)
}

/// Whether the read's merge shows the retried call producing model output
/// the held model lacks: a new identity, or a higher version.
private func readCarriesNewModelOutput(held: ThreadModel, turns: [TurnModel], turnId: String) -> Bool {
    guard let turn = turns.first(where: { $0.id == turnId }) else { return false }
    let recorded = held.history?.turns ?? held.turns
    let baseline: QuotaRetryOutputBaseline? = {
        guard let observed = held.quotaRetryOutputBaseline, observed.turnId == turnId,
            observed.waitStamp == (held.quotaWaitEndedStamp ?? 0)
        else { return nil }
        return observed
    }()
    let heldVersions: [String: UInt?]
    if let baseline {
        heldVersions = Dictionary(baseline.versions.map { ($0.identity, $0.version) }, uniquingKeysWith: { _, last in last })
    } else {
        let items = recorded.first(where: { $0.id == turnId })?.items ?? []
        heldVersions = Dictionary(items.map { (itemIdentity($0), $0.version) }, uniquingKeysWith: { _, last in last })
    }
    return turn.items.contains { item in
        guard ThreadWireValues.modelOutputItemTypes.contains(item.type) else { return false }
        guard let before = heldVersions[itemIdentity(item)] else { return true }
        return (item.version ?? 0) > (before ?? 0)
    }
}

/// The baseline one read leaves for the wake chip's novelty check: while the
/// zero-delay quota chip stands, a non-live read captures what held history
/// said before its merge, unless an earlier one already captured this wait.
private func retryOutputBaselineAfterRead(
    held: ThreadModel,
    next: ThreadModel,
    nonLive: Bool
) -> QuotaRetryOutputBaseline? {
    guard let chip = next.modelRetry, chip.delayMs == 0,
        chip.errorClass == ThreadWireValues.RetryErrorClass.quotaExceeded,
        let retryingTurn = chip.turnId ?? next.runningTurnId
    else { return nil }
    let waitStamp = next.quotaWaitEndedStamp ?? 0
    if waitStamp == 0 { return nil }
    let matching: QuotaRetryOutputBaseline? = {
        guard let existing = held.quotaRetryOutputBaseline, existing.waitStamp == waitStamp,
            existing.turnId == retryingTurn
        else { return nil }
        return existing
    }()
    if !nonLive || matching != nil { return matching }
    let recorded = held.history?.turns ?? held.turns
    let items = recorded.first(where: { $0.id == retryingTurn })?.items ?? []
    return QuotaRetryOutputBaseline(
        waitStamp: waitStamp,
        turnId: retryingTurn,
        versions: items.map { .init(identity: itemIdentity($0), version: $0.version) }
    )
}
