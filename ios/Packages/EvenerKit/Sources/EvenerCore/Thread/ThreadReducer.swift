import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/reducer.ts: folds one live
// notification at a time into a thread. A read replaces or merges whole
// (HistoryReads.swift); everything here is one frame's change.

/// Which of the notifications delivered between a read's request and its
/// answer to fold onto that answer, in order. A source sends its answer after
/// every update the answer contains and before every later one, but a hub that
/// forwards the read to another hub can deliver later updates first. A
/// history/updated of the same record with a greater length proves it.
///
/// The buffer then runs from before the answer's cut to after it, so folding
/// it whole ends at the newest state. Only two kinds must stay out from before
/// the proof: updates the answer contains, and text appended to an overlay
/// item that began before the buffer, which the answer can already show.
///
/// Without the proof nothing is kept. A saved-history answer orders nothing
/// against live updates.
func notificationsPastRead(
    _ response: ThreadHistoryReadResponse, _ buffered: [ThreadNotification]
) -> [ThreadNotification] {
    guard response.snapshot != nil, !response.isHistoryFallback else { return [] }
    let read = ReadIdentity(response)
    let proof = buffered.firstIndex { notification in
        guard case .historyUpdated(let params) = notification else { return false }
        return params.snapshot.incarnation == read.incarnation && params.epoch == read.epoch
            && BootGeneration.compare(held: read.bootGeneration, incoming: params.bootGeneration) == .apply
            && UInt(max(0, params.snapshot.length)) > read.length
    }
    guard let proof else { return [] }
    var begun = Set<String>()
    return buffered.enumerated().filter { index, notification in
        if case .overlayUpserted(let params) = notification { begun.insert(params.item.key) }
        if index >= proof { return true }
        switch notification {
        case .overlayDelta(let params): return begun.contains(params.key)
        case .historyUpdated: return false
        default: return true
        }
    }.map(\.element)
}

extension ThreadModel {
    /// Whether the held queue is newer than the frame's, as after a read that
    /// overtook the frame. Revisions order the queues of one conversation. A
    /// daemon that numbers none sends 0.
    func hasOvertaken(_ frame: ThreadQueueChangedParams) -> Bool {
        guard let queue, frame.queue.revision != 0, frame.threadId.isEmpty || frame.threadId == threadId else { return false }
        return frame.queue.revision < queue.revision
    }

    /// Whether the held provenance is newer than `provenance`. Revisions order
    /// the states of one conversation instance.
    func hasOvertaken(_ provenance: ConversationProvenanceState) -> Bool {
        guard let held = conversationProvenance, held.instanceId == provenance.instanceId else { return false }
        return provenance.revision < held.revision
    }
}

extension ThreadSyncState {
    /// Folds `notification` at `now`. A notification about another thread
    /// changes nothing.
    mutating func apply(_ notification: ThreadNotification, now: Date) {
        guard notification.targets(ref: model.ref, threadId: model.threadId) else { return }
        // A pending retry is sticky: it clears only when the model's own
        // output item is recorded. Only a history update can record one, so
        // only then is the recorded history kept to compare against; kept
        // across any other fold it would cost that fold a copy.
        guard model.modelRetry != nil, case .historyUpdated(let params) = notification else {
            applyToThread(notification, now: now)
            return
        }
        let recorded = model.history?.turns
        applyToThread(notification, now: now)
        guard model.history?.turns != recorded,
            params.items.contains(where: { ThreadWireValues.modelOutputItemTypes.contains($0.type) })
        else { return }
        update { $0.modelRetry = nil }
    }

    private mutating func applyToThread(_ notification: ThreadNotification, now: Date) {
        switch notification {
        case .historyUpdated(let params):
            applyHistoryUpdated(params, now: now)

        case .resync(let params):
            applyResync(params, now: now)

        case .overlayUpserted(let params):
            applyOverlayChange(now: now) { overlay in
                var next = overlay
                next.upsert(params.item)
                return next
            }

        case .overlayDelta(let params):
            applyOverlayDelta(params, now: now)

        case .overlayReset(let params):
            applyOverlayChange(now: now) { $0.removing { $0.streamId == params.streamId } }

        case .overlayEnd(let params):
            applyOverlayChange(now: now) { $0.removing { $0.kind != .notice && $0.roundId == params.roundId } }

        case .queueChanged(let params):
            let overtaken = model.hasOvertaken(params)
            update {
                if !overtaken { $0.queue = params.queue }
                $0.lastFrameAt = now
            }

        case .provenanceChanged(let params):
            // The state names inputs that ended before reaching history: the
            // only durable evidence a pending row's message will never arrive.
            let overtaken = params.provenance.map(model.hasOvertaken) == true
            update {
                if let provenance = params.provenance, !overtaken { $0.conversationProvenance = provenance }
                $0.lastFrameAt = now
            }

        case .pendingMutationsChanged(let params):
            update { model in
                model.startsDue = model.dueStarts(in: params.pendingMutations)
                let held = model.pendingMutations
                model.pendingMutations = params.pendingMutations.map { pushed in
                    pushed.keepingImageBytes(of: held.first { $0.clientMutationId == pushed.clientMutationId })
                }
                model.lastFrameAt = now
            }

        case .statusChanged(let params):
            applyStatusChanged(params, now: now)

        case .modelChanged(let params):
            // The new model's whole reasoning profile: an omitted ladder or
            // default replaces the old model's.
            update { model in
                model.modelProvider = params.modelProvider
                model.model = params.model
                model.modelProfile = params.modelProvider
                model.reasoningEffortLevels = params.reasoningEffortLevels
                model.supportsReasoning = params.supportsReasoning
                model.defaultReasoningEffort = params.defaultReasoningEffort.nonEmpty
                let windowNamed = params.contextWindow != 0
                model.contextUsed = params.contextUsed != 0 ? params.contextUsed : (windowNamed ? 0 : model.contextUsed)
                model.contextWindow = windowNamed ? params.contextWindow : model.contextWindow
                model.contextPressure =
                    params.contextPressure != 0 ? params.contextPressure : (windowNamed ? 0 : model.contextPressure)
                model.contextAssumed = params.contextAssumed
                model.compactionThreshold = params.compactionThreshold
                model.lastFrameAt = now
            }

        case .reasoningEffortChanged(let params):
            update {
                $0.reasoningEffort = params.reasoningEffort.nonEmpty
                $0.lastFrameAt = now
            }

        case .goalUpdated(let params):
            update {
                $0.goal = params.goal
                $0.lastFrameAt = now
            }

        case .notesUpdated(let params):
            update {
                $0.humanNote = params.humanNote
                $0.agentNote = params.agentNote
                $0.lastFrameAt = now
            }

        case .urlsUpdated(let params):
            update {
                $0.sessionUrls = params.urls
                $0.lastFrameAt = now
            }

        case .visionModelChanged(let params):
            update {
                $0.visionModel = params.visionModel
                $0.lastFrameAt = now
            }

        case .taskUpdated(let params):
            update { model in
                // An omitted remaining count with a cancelled count is derived;
                // with neither, or from counts no Int can subtract, it stays
                // absent (zero).
                let (open, overflow) = params.total.subtractingReportingOverflow(params.done)
                let (left, underflow) = open.subtractingReportingOverflow(params.cancelled)
                let remaining =
                    params.remaining != 0
                    ? params.remaining
                    : params.cancelled != 0 && !overflow && !underflow ? max(0, left) : 0
                model.tasks = TaskAggregate(
                    total: params.total,
                    done: params.done,
                    cancelled: params.cancelled,
                    remaining: remaining,
                    current: params.current
                )
                model.lastFrameAt = now
            }

        case .nameChanged(let params):
            update {
                $0.name = params.name
                $0.lastFrameAt = now
            }

        case .escalationRequested(let params):
            // Hydration and this frame can both deliver one card: last write
            // wins, in place.
            update { model in
                if let index = model.pendingEscalations.firstIndex(where: { $0.escalationId == params.escalationId }) {
                    model.pendingEscalations[index] = params
                } else {
                    model.pendingEscalations.append(params)
                }
                model.lastFrameAt = now
            }

        case .escalationResolved(let params):
            update {
                $0.pendingEscalations.removeAll { $0.escalationId == params.escalationId }
                $0.lastFrameAt = now
            }

        case .acpPermissionsChanged(let params):
            // The harness's whole pending set, replaced at once: a live
            // frame is the authority on what still waits.
            update {
                $0.pendingAcpPermissions = params.permissions
                $0.lastFrameAt = now
            }

        case .jobStarted, .jobFinished:
            // No job list lives here: the stamp tells the jobs panel its list
            // went stale.
            update {
                $0.jobsUpdatedAt = now
                $0.lastFrameAt = now
            }

        case .delegateUpdated(let params):
            update {
                $0.delegates = upsertStableDelegate($0.delegates, params.delegate)
                $0.rememberDestination(of: params.delegate)
                $0.jobsUpdatedAt = now
                $0.lastFrameAt = now
            }

        case .jobsTreeUpdated(let params):
            if let held = model.jobsTreeRevision, params.revision <= held { return }
            update {
                $0.jobsTreeRevision = params.revision
                $0.jobsUpdatedAt = now
            }

        case .warning(let params):
            applyWarning(params, now: now)

        case .modelRetry(let params):
            applyModelRetry(params, now: now)

        case .other:
            return
        }
    }

    /// history/updated: the full current form of every recorded item and turn
    /// an entry changed, merged by version at its reported history cut.
    private mutating func applyHistoryUpdated(_ params: HistoryUpdatedParams, now: Date) {
        let held = heldHistory
        update { $0.lastFrameAt = now }
        if held.failed != nil { return }
        let signal = HistorySignal(
            bootGeneration: params.bootGeneration,
            epoch: params.epoch,
            incarnation: params.snapshot.incarnation
        )
        switch classifySignal(held, signal) {
        case .invalidate:
            update { $0.history = invalidated(held, signal) }
            return
        case .ignore:
            return
        case .apply:
            if !held.isLive { return }
        }
        let fragment = wireFragment(turns: params.turns, items: params.items, imageSessionRoute: model.imageSessionRoute)
        let merged = mergeHistory(held.turns, held.excludingOlderItems(fragment, snapshot: params.snapshot.length))
        // An update whose snapshot grew past held history re-delivers every
        // live ephemeral row: the copy held until then is superseded.
        let length = UInt(max(0, params.snapshot.length))
        let advanced = length > max(held.length, held.unansweredResync?.updatedLength ?? 0)
        let turns = advanced ? withoutEphemeralFlushRows(merged) : merged
        var history = held
        if advanced, held.unansweredResync != nil {
            history.unansweredResync?.updatedLength = length
        } else if advanced {
            history.readLength = held.readLength ?? held.length
            history.length = length
        }
        if turns == held.turns {
            if advanced { update { $0.history = history } }
            return
        }
        history.turns = turns
        withDisplay(history: history, overlay: overlayOrEmpty)
    }

    /// A versioned resync invalidates history. A hub's epochless hint only
    /// asks for a read, whose identity decides whether history changed; until
    /// that read applies, the held length stays where it is.
    private mutating func applyResync(_ params: ThreadResyncParams, now: Date) {
        guard let held = model.history else { return }
        update { $0.lastFrameAt = now }
        if params.bootGeneration.isEmpty, params.epoch == 0 {
            update { $0.history?.awaitReadAfterResync() }
            return
        }
        let signal = HistorySignal(
            bootGeneration: params.bootGeneration.nonEmpty,
            epoch: params.epoch == 0 ? nil : params.epoch
        )
        if classifySignal(held, signal) == .invalidate {
            update { $0.history = invalidated(held, signal) }
        }
    }

    /// overlay/upserted, /reset and /end: change the overlay and re-derive the
    /// display. Nothing applies while history is not live.
    private mutating func applyOverlayChange(now: Date, _ change: (OverlayRecord) -> OverlayRecord) {
        update { $0.lastFrameAt = now }
        guard let history = model.history, history.isLive else { return }
        let current = overlayOrEmpty
        let next = change(current)
        if next == current { return }
        withDisplay(history: history, overlay: next)
    }

    /// overlay/delta appends to one item's text or output. A delta for an
    /// item the overlay no longer holds is ignored.
    private mutating func applyOverlayDelta(_ params: OverlayDeltaParams, now: Date) {
        update { $0.lastFrameAt = now }
        guard model.history?.isLive == true, var item = overlay?[params.key] else { return }
        if params.field == .output {
            item.item.output += params.delta
        } else {
            item.item.text += params.delta
        }
        var next = overlayOrEmpty
        next.upsert(item)
        setOverlay(next)
        if !redisplayOverlayItem(item), let history = model.history { withDisplay(history: history, overlay: next) }
    }

    private mutating func applyStatusChanged(_ params: ThreadStatusChangedParams, now: Date) {
        let status = params.status
        let active = status.type == ThreadWireValues.ThreadStatusType.active
        let frameTurnId = params.activeTurnId.nonEmpty
        let heldResumesAt = model.quotaResumesAt
        let heldStamp = model.quotaWaitStartedAt
        let heldChip = model.modelRetry
        let running = model.runningTurnId
        // A wait ends with its turn: a terminal frame, or a replacement (an
        // active frame naming another turn than the one running).
        let replacedTurn = active && frameTurnId != nil && running != nil && frameTurnId != running
        let waitEndsHere = !active || replacedTurn
        let endedTurnId = params.endedTurnId.nonEmpty ?? (active ? (replacedTurn ? running : nil) : running)
        // Only the wait's own chip (a positive delay) ends with it; a
        // zero-delay chip is ordinary retry progress.
        var endedWaitChip = false
        if waitEndsHere, let chip = heldChip, chip.errorClass == ThreadWireValues.RetryErrorClass.quotaExceeded,
            chip.delayMs > 0, let endedTurnId
        {
            endedWaitChip = (chip.turnId ?? running) == endedTurnId
        }
        update { model in
            model.modelRetry = endedWaitChip ? nil : heldChip
            // The running turn is the frame's; an idle frame ends it.
            model.runningTurnId = frameTurnId
            // A turn that begins takes the start that was due, and a Stop of
            // it can park the ones behind it.
            if active, model.status.type != ThreadStatusValue.active { model.startsDue = [] }
            model.status = status
            // Absent (an older daemon's or a descendant's frame) means no
            // update.
            if let meters = params.meters { model.apply(meters) }
            // The work-clock anchor belongs to a running turn.
            if !active { model.activeTurnStartedAt = nil }
            // A usage-limit wait belongs to one running turn.
            model.quotaResumesAt = active && !replacedTurn ? heldResumesAt : nil
            model.quotaWaitStartedAt = active && !replacedTurn ? heldStamp : nil
            if let heldStamp, waitEndsHere {
                model.quotaWaitEndedStamp = max(model.quotaWaitEndedStamp ?? 0, heldStamp)
            }
            // Absent means no update, never "cleared".
            model.failedToolCalls = params.failedToolCalls ?? model.failedToolCalls
            model.askPending = params.askPending ?? model.askPending
            model.awaitingAnswer = params.awaitingAnswer ?? model.awaitingAnswer
            // Send and queue are defined by this very transition, so the
            // frame's set replaces the read's.
            if let capabilities = params.capabilities {
                model.capabilities = capabilities
                model.capabilitySource = .statusFrame
            }
            model.lastFrameAt = now
        }
    }

    /// A warning with an active turn the model shows becomes a warning item
    /// in that turn, but only on a model no versioned read stamped (a
    /// versioned model shows warnings as overlay notices). Otherwise only the
    /// liveness stamp moves.
    private mutating func applyWarning(_ params: WarningParams, now: Date) {
        update { $0.lastFrameAt = now }
        guard let activeTurnId = model.activeTurnId, (model.history?.bootGeneration ?? "").isEmpty,
            let turnIndex = model.turns.firstIndex(where: { $0.id == activeTurnId })
        else { return }
        let folded = WarningFold(params)
        // Counted, not globally numbered, so several warnings in one turn get
        // distinct, ordered ids.
        let count = model.turns[turnIndex].items.filter { $0.type == ThreadWireValues.ItemType.warning }.count
        var item = ItemModel(
            id: "item_warning_live_\(activeTurnId)_\(count)",
            turnId: activeTurnId,
            type: ThreadWireValues.ItemType.warning,
            text: folded.text
        )
        item.status = ThreadWireValues.Status.completed
        item.warning = folded.itemWarning
        update { $0.turns[turnIndex].items.append(item) }
        turnsChanged()
    }

    /// evener/thread/modelRetry: the retry chip, and a usage-limit wait's
    /// start and end ordered by the daemon's stamp, never by turn or clock.
    /// It never restamps lastFrameAt: it explains a silence rather than
    /// ending one.
    private mutating func applyModelRetry(_ params: ThreadModelRetryParams, now: Date) {
        var chip = ModelRetryState(
            attempt: params.attempt,
            maxAttempts: params.maxAttempts,
            delayMs: params.delayMs,
            groupElapsedMs: params.groupElapsedMs,
            attemptCap: params.attemptCap,
            receivedAt: now
        )
        chip.errorClass = params.errorClass.nonEmpty
        chip.statusCode = params.statusCode == 0 ? nil : params.statusCode
        chip.turnId = params.turnId.nonEmpty
        chip.model = params.model.nonEmpty
        guard params.errorClass == ThreadWireValues.RetryErrorClass.quotaExceeded else {
            update { $0.modelRetry = chip }
            return
        }
        let stamp = params.waitStartedAt
        let heldStamp = model.quotaWaitStartedAt ?? 0
        let endedStamp = model.quotaWaitEndedStamp ?? 0
        let deadline = wireInstant(milliseconds: params.resumesAt)
        if stamp > 0 {
            if params.delayMs > 0 {
                // A start. An equal stamp re-announces the held wait: it fills
                // the chip and never moves the deadline.
                if stamp == heldStamp {
                    update { $0.modelRetry = chip }
                    return
                }
                // An ended or superseded wait is not news.
                if stamp <= endedStamp || (heldStamp > 0 && stamp < heldStamp) { return }
                update { model in
                    model.modelRetry = chip
                    model.quotaWaitStartedAt = stamp
                    model.quotaResumesAt = deadline
                }
                return
            }
            // The wake. Matching the held wait ends it whole; the ended stamp
            // survives to refuse a later frame or read naming it.
            if stamp == heldStamp {
                update { model in
                    model.modelRetry = chip
                    model.quotaWaitEndedStamp = max(endedStamp, stamp)
                    model.quotaResumesAt = nil
                    model.quotaWaitStartedAt = nil
                }
                return
            }
            if stamp <= endedStamp { return }
            update { $0.quotaWaitEndedStamp = stamp }
            return
        }
        // An unstamped frame never installs a wait. It may only end one, by
        // a zero-delay wake naming the held wait's owning turn.
        if params.delayMs != 0 { return }
        let holdsWait =
            model.quotaResumesAt != nil || model.quotaWaitStartedAt != nil
            || model.modelRetry?.errorClass == ThreadWireValues.RetryErrorClass.quotaExceeded
        guard holdsWait, let owner = model.modelRetry?.turnId ?? model.runningTurnId,
            params.turnId.nonEmpty == owner
        else { return }
        update { model in
            model.modelRetry = chip
            if heldStamp > 0 { model.quotaWaitEndedStamp = max(endedStamp, heldStamp) }
            model.quotaResumesAt = nil
            model.quotaWaitStartedAt = nil
        }
    }
}

extension PendingMutation {
    /// A pushed set names its images without their bytes. Those a read brought
    /// stay with the same item of the same message (`held`).
    fileprivate func keepingImageBytes(of held: PendingMutation?) -> PendingMutation {
        guard let held else { return self }
        var kept = self
        for (index, item) in input.enumerated() where item.type == InputItemTypeValue.image && item.data.isEmpty {
            guard var own = held.input[safe: index] else { continue }
            let data = own.data
            own.data = Data()
            if own == item { kept.input[index].data = data }
        }
        return kept
    }
}
