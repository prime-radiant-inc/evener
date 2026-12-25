import AppWireTypes

// Ported from appwire-client/typescript/transcriptHistory.ts: overlay
// coverage and the display derivation. `history.turns` holds the recorded
// turns, the overlay holds live streams, previews, running tools and notices,
// and `model.turns` is derived from both.
//
// The reference reuses unchanged display turns by reference (a WeakMap of
// display sources); value types need no such cache, so every derivation
// rebuilds, with the same result.

/// Drops the overlay state history now covers: a stream once history holds an
/// item of its round, a preview once history holds the agentMessage (or quiet
/// yield) of its call, a tool once its history item carries the completing
/// entry, and a notice once history holds an item with its identity.
func pruneCoveredOverlay(_ turns: [TurnModel], _ overlay: OverlayRecord) -> OverlayRecord {
    if overlay.isEmpty { return overlay }
    var rounds: Set<String> = []
    var communicated: Set<String> = []
    var completed: Set<String> = []
    var unrecordedNotices = Set(overlay.items.filter { $0.kind == .notice }.map { overlayItemIdentity($0.item) })
    for turn in turns {
        for item in turn.items {
            if !unrecordedNotices.isEmpty { unrecordedNotices.remove(itemIdentity(item)) }
            if let roundId = item.roundId { rounds.insert(roundId) }
            if item.type == ThreadWireValues.ItemType.agentMessage || item.eventKind == .quietYield,
                let callId = item.callId
            {
                communicated.insert(callId)
            }
            if item.completedAtEntry != nil, let key = item.transcriptKey { completed.insert(key) }
        }
    }
    return overlay.removing { item in
        switch item.kind {
        case .stream: !item.roundId.isEmpty && rounds.contains(item.roundId)
        case .preview: !item.callId.isEmpty && communicated.contains(item.callId)
        case .tool: !item.historyKey.isEmpty && completed.contains(item.historyKey)
        case .notice: !unrecordedNotices.contains(overlayItemIdentity(item.item))
        default: false
        }
    }
}

/// A wire item's identity, as `itemIdentity` reads the model it becomes.
private func overlayItemIdentity(_ item: ThreadItem) -> String {
    item.transcriptKey.isEmpty ? item.id : item.transcriptKey
}

/// A display item the overlay contributes on its own: a stream, preview,
/// notice, or a tool whose history item is not held.
private func overlayDisplayItem(_ overlayItem: OverlayItem, imageSessionRoute: String?) -> ItemModel {
    var item = ItemModel(wire: overlayItem.item, imageSessionRoute: imageSessionRoute)
    item.overlayKey = overlayItem.key
    if item.turnId.isEmpty, !overlayItem.turnId.isEmpty { item.turnId = overlayItem.turnId }
    if let anchor = overlayItem.anchor { item.position = anchor }
    // A live item renders from pendingText, which has no wire counterpart, so
    // it is minted from the overlay's accumulated text on every display.
    if item.status == ThreadWireValues.Status.inProgress, !item.text.isEmpty { item.pendingText = [item.text] }
    return item
}

/// A tool's execution state laid over its in-progress history item: running
/// output, status and images. The item keeps its id and version.
private func layOverHistoryItem(_ item: ItemModel, _ overlayItem: OverlayItem) -> ItemModel {
    var laid = item
    laid.output = overlayItem.item.output.nonEmpty ?? item.output
    laid.status = overlayItem.item.status.nonEmpty ?? item.status
    laid.outputImages = ItemImage.outputImages(overlayItem.item.outputImages) ?? item.outputImages
    let result = overlayItem.item
    if result.toolName == "write_file", result.status == "completed", result.error.isEmpty,
       parseArguments(result.argumentsJson).string("content") != nil {
        laid.argumentsJSON = result.argumentsJson
    }
    laid.overlayKey = overlayItem.key
    return laid
}

/// The turn holding the recorded item a tool's execution state lays over.
private func toolHistoryTurn(_ overlayItem: OverlayItem, _ turns: [TurnModel]) -> TurnModel? {
    func holds(_ turn: TurnModel) -> Bool { turn.items.contains { $0.transcriptKey == overlayItem.historyKey } }
    if let hinted = turns.first(where: { $0.id == overlayItem.turnId }), holds(hinted) { return hinted }
    return turns.first(where: holds)
}

/// The turn holding the recorded item that precedes a notice's anchor across
/// every turn (turns can interleave), or nil when nothing precedes it.
private func noticeHistoryTurn(_ anchor: ThreadItemPosition, _ turns: [TurnModel]) -> TurnModel? {
    var found: TurnModel?
    var preceding: ThreadItemPosition?
    for turn in turns {
        let before = itemsBefore(turn.items, anchor)
        guard before > 0, let position = turn.items[before - 1].position else { continue }
        if preceding == nil || comparePositions(position, preceding) == .orderedDescending {
            found = turn
            preceding = position
        }
    }
    return found
}

/// The display turn that shows an overlay item: "" when it names no turn and
/// none is running, and then it is not shown.
private func overlayTurnId(
    _ overlayItem: OverlayItem,
    _ turns: [TurnModel],
    runningTurnId: String?,
    transcriptStartLoaded: Bool
) -> String {
    let fallback = overlayItem.turnId.nonEmpty ?? overlayItem.item.turnId.nonEmpty ?? runningTurnId?.nonEmpty ?? ""
    if overlayItem.kind == .tool, !overlayItem.historyKey.isEmpty {
        return toolHistoryTurn(overlayItem, turns)?.id ?? fallback
    }
    if overlayItem.kind == .notice, let anchor = overlayItem.anchor {
        if let held = noticeHistoryTurn(anchor, turns) { return held.id }
        // The notice's own turn is the id its producer stamped. The running
        // turn is not: a notice emitted while no turn ran names no turn.
        let ownTurnId = overlayItem.turnId.nonEmpty ?? overlayItem.item.turnId
        if turns.isEmpty { return ownTurnId.nonEmpty ?? systemPreludeTurnID }
        // Nothing loaded precedes the anchor, so the first visible turn is no
        // evidence of the owner. Show it only where its own turn places it,
        // or at the transcript's start once the source named the end of older
        // history; otherwise it waits in the overlay for a page.
        if !ownTurnId.isEmpty, ownTurnId == runningTurnId || turns.contains(where: { $0.id == ownTurnId }) {
            return ownTurnId
        }
        guard let earliest = earliestPosition(turns) else {
            return turns.first?.id ?? (ownTurnId.nonEmpty ?? systemPreludeTurnID)
        }
        return earliest.entry <= 1 && transcriptStartLoaded ? (turns.first?.id ?? "") : ""
    }
    return fallback
}

/// One display turn: its recorded items with notices placed by anchor, tool
/// state laid over held in-progress items, and every other overlay item
/// trailing in overlay order.
func buildDisplayTurn(
    id: String,
    recorded: TurnModel?,
    overlay: [OverlayItem],
    imageSessionRoute: String?
) -> TurnModel {
    var laid: [String: OverlayItem] = [:]
    var trailing: [ItemModel] = []
    var items = recorded?.items ?? []
    for overlayItem in overlay {
        if overlayItem.kind == .notice {
            let notice = overlayDisplayItem(overlayItem, imageSessionRoute: imageSessionRoute)
            items.insert(notice, at: itemsBefore(items, notice.position))
        } else if overlayItem.kind == .tool, !overlayItem.historyKey.isEmpty,
            recorded?.items.contains(where: { $0.transcriptKey == overlayItem.historyKey }) == true
        {
            laid[overlayItem.historyKey] = overlayItem
        } else {
            trailing.append(overlayDisplayItem(overlayItem, imageSessionRoute: imageSessionRoute))
        }
    }
    if !laid.isEmpty {
        items = items.map { item in
            guard let key = item.transcriptKey, let overlayItem = laid[key], item.completedAtEntry == nil else {
                return item
            }
            return layOverHistoryItem(item, overlayItem)
        }
    }
    var turn = recorded ?? TurnModel(id: id, status: ThreadWireValues.Status.inProgress)
    turn.items = items + trailing
    return turn
}

/// The display turns for recorded turns and an overlay: recorded turns in
/// order, then a placeholder for each turn the overlay shows that history
/// does not hold yet, in overlay order.
private func displayTurns(
    _ recorded: [TurnModel],
    _ overlay: OverlayRecord,
    imageSessionRoute: String?,
    runningTurnId: String?,
    transcriptStartLoaded: Bool
) -> [TurnModel] {
    var turnOrder: [String] = []
    var byTurn: [String: [OverlayItem]] = [:]
    for overlayItem in overlay.items {
        let id = overlayTurnId(
            overlayItem, recorded, runningTurnId: runningTurnId, transcriptStartLoaded: transcriptStartLoaded)
        if id.isEmpty { continue }
        if byTurn[id] == nil { turnOrder.append(id) }
        byTurn[id, default: []].append(overlayItem)
    }
    if byTurn.isEmpty { return recorded }
    var turns = recorded.map { turn in
        guard let items = byTurn[turn.id] else { return turn }
        return buildDisplayTurn(id: turn.id, recorded: turn, overlay: items, imageSessionRoute: imageSessionRoute)
    }
    let held = Set(recorded.map(\.id))
    for id in turnOrder where !held.contains(id) {
        turns.append(
            buildDisplayTurn(id: id, recorded: nil, overlay: byTurn[id] ?? [], imageSessionRoute: imageSessionRoute))
    }
    return turns
}

extension ThreadSyncState {
    /// Sets history and overlay and derives the display turns. The overlay
    /// first loses whatever the history now covers.
    mutating func withDisplay(history: HistoryState, overlay: OverlayRecord) {
        let shown = pruneCoveredOverlay(history.turns, overlay)
        setOverlay(shown)
        let turns = model.settlingCutOffCalls(displayTurns(
            history.turns,
            shown,
            imageSessionRoute: model.imageSessionRoute,
            runningTurnId: model.runningTurnId,
            transcriptStartLoaded: model.olderHistoryExhausted
        ))
        if !sameTurns(turns, model.turns) { turnsChanged() }
        update { model in
            model.history = history
            model.turns = turns
        }
    }

    /// Applies one overlay/delta's change to the display without a full
    /// derivation: the one display item that shows `key` is rebuilt from the
    /// changed overlay item, in place. Returns false when no display item
    /// shows it, so the caller takes the full derivation.
    mutating func redisplayOverlayItem(_ overlayItem: OverlayItem) -> Bool {
        let key = overlayItem.key
        // Live items sit in the newest turns, and only one display item shows
        // a key, so searching from the end finds it without walking the
        // whole transcript on every delta.
        for turnIndex in model.turns.indices.reversed() {
            guard let itemIndex = model.turns[turnIndex].items.firstIndex(where: { $0.overlayKey == key }) else {
                continue
            }
            let shown = model.turns[turnIndex].items[itemIndex]
            let turnId = model.turns[turnIndex].id
            let rebuilt: ItemModel
            if overlayItem.kind == .tool, !overlayItem.historyKey.isEmpty,
                shown.transcriptKey == overlayItem.historyKey,
                let recorded = model.history?.turns.last(where: { $0.id == turnId })?
                    .items.first(where: { $0.transcriptKey == overlayItem.historyKey })
            {
                rebuilt = layOverHistoryItem(recorded, overlayItem)
            } else {
                rebuilt = overlayDisplayItem(overlayItem, imageSessionRoute: model.imageSessionRoute)
            }
            if rebuilt != shown { turnsChanged() }
            update { $0.turns[turnIndex].items[itemIndex] = rebuilt }
            return true
        }
        return false
    }
}

/// Whether two displays hold the same turns. Frames change the newest turns,
/// so comparing from the end finds a change without walking the whole
/// transcript.
func sameTurns(_ left: [TurnModel], _ right: [TurnModel]) -> Bool {
    guard left.count == right.count else { return false }
    return zip(left.reversed(), right.reversed()).allSatisfy { $0 == $1 }
}

extension ThreadModel {
    /// Whether no daemon can finish a call this model shows as running: the
    /// session is shut down, on the word of a read its owner's absence backs.
    /// A saved read that stands in for an unanswered daemon says nothing
    /// about that daemon.
    private var callsAreCutOff: Bool {
        shutDownStatuses.contains(status.type) && servingFacts?.isHistoryFallback != true
    }

    /// Recorded turns as they show: a cut-off call has the status its
    /// interruption is recorded with once the session is restored. History
    /// keeps the call as recorded, because versions, not statuses, decide
    /// which copy of an item wins, and only the session's records settle it.
    func settlingCutOffCalls(_ turns: [TurnModel]) -> [TurnModel] {
        guard callsAreCutOff else { return turns }
        return turns.map { turn in
            var turn = turn
            for index in turn.items.indices
            where turn.items[index].type == ThreadWireValues.ItemType.commandExecution
                && isInProgressStatus(turn.items[index].status)
            {
                turn.items[index].status = TurnStatus.interrupted
            }
            return turn
        }
    }

    /// True only when a source read or page named the end of older history:
    /// no cursor and a recorded frontier of none.
    var olderHistoryExhausted: Bool {
        olderCursor == nil && olderFrontier == .none
    }

    /// Writes a source-named frontier: the cursor and its provenance change
    /// together.
    mutating func setOlderFrontier(cursor: String?) {
        olderCursor = cursor
        olderFrontier = cursor.map(OlderFrontier.cursor) ?? .none
    }
}
