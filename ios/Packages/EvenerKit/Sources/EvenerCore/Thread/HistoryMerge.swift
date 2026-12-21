import AppWireTypes

// Ported from appwire-client/typescript/transcriptHistory.ts: versioned item
// and turn merges into recorded history.
//
// Recorded items merge by version and are identified by transcriptKey; a
// merge never removes one. Only a replacement does: another boot generation,
// a newer epoch or incarnation, a read after invalidation, or an
// authoritative read for the position range it returned.
//
// The store hydrates omitted outline bodies before merging.

/// Turn scalars (items empty) and the items a response or notification
/// carried.
struct HistoryFragment: Hashable, Sendable {
    var turns: [TurnModel] = []
    var items: [ItemModel] = []
}

/// A served page speaks for the positions it actually covered at this
/// snapshot. It does not move the latest-window or notification watermark.
struct ObservedHistoryPage: Hashable, Codable, Sendable {
    var first: ThreadItemPosition
    var last: ThreadItemPosition
    var snapshot: Int

    func contains(_ position: ThreadItemPosition?) -> Bool {
        guard let position else { return false }
        return comparePositions(position, first) != .orderedAscending && comparePositions(position, last) != .orderedDescending
    }

    func covers(_ page: Self) -> Bool {
        snapshot >= page.snapshot && contains(page.first) && contains(page.last)
    }
}

extension HistoryState {
    mutating func record(_ page: ObservedHistoryPage) {
        guard !observedPages.contains(where: { $0.covers(page) }) else { return }
        var merged = page
        for held in observedPages where held.snapshot == page.snapshot && (page.contains(held.first) || page.contains(held.last)) {
            if comparePositions(held.first, merged.first) == .orderedAscending { merged.first = held.first }
            if comparePositions(held.last, merged.last) == .orderedDescending { merged.last = held.last }
        }
        observedPages.removeAll { merged.covers($0) }
        observedPages.append(merged)
    }

    func excludingOlderItems(_ fresh: HistoryFragment, snapshot: Int) -> HistoryFragment {
        let newer = observedPages.filter { $0.snapshot > snapshot }
        guard !newer.isEmpty else { return fresh }
        var kept = fresh
        kept.items.removeAll { item in newer.contains { $0.contains(item.position) } }
        return kept
    }
}

/// An item's identity across reads and live projections.
func itemIdentity(_ item: ItemModel) -> String {
    item.transcriptKey ?? item.id
}

/// The higher version wins; a held item or turn without a version always
/// yields.
func supersedes(held: UInt?, incoming: UInt?) -> Bool {
    guard let held else { return true }
    guard let incoming else { return false }
    return incoming > held
}

/// Flattens wire turns into turn scalars and their items. An item without
/// its own turn id belongs to the turn that carried it.
func splitWireTurns(_ turns: [Turn], imageSessionRoute: String?) -> HistoryFragment {
    var fragment = HistoryFragment()
    for turn in turns {
        var scalars = TurnModel(wire: turn, imageSessionRoute: imageSessionRoute)
        scalars.items = []
        fragment.turns.append(scalars)
        for wire in turn.items {
            var item = ItemModel(wire: wire, imageSessionRoute: imageSessionRoute)
            if item.turnId.isEmpty { item.turnId = turn.id }
            fragment.items.append(item)
        }
    }
    return fragment
}

/// The fragment a notification or `changes` payload carries: turn scalars and
/// items as sent, never re-parented.
func wireFragment(turns: [Turn], items: [ThreadItem], imageSessionRoute: String?) -> HistoryFragment {
    HistoryFragment(
        turns: turns.map { turn in
            var scalars = TurnModel(wire: turn, imageSessionRoute: imageSessionRoute)
            scalars.items = []
            return scalars
        },
        items: items.map { ItemModel(wire: $0, imageSessionRoute: imageSessionRoute) }
    )
}

/// Where a turn sits: its first item's position, or, for a turn holding no
/// item yet, the entry its version names.
func turnPosition(_ turn: TurnModel) -> ThreadItemPosition? {
    if let first = turn.items.first { return first.position }
    guard let version = turn.version else { return nil }
    return ThreadItemPosition(entry: version, item: 0)
}

/// The number of items that sort before `position`: an upper-bound search, so
/// an arrival tying held positions (including two items with no position)
/// lands after every item already there, preserving arrival order.
func itemsBefore(_ items: [ItemModel], _ position: ThreadItemPosition?) -> Int {
    var low = 0
    var high = items.count
    while low < high {
        let mid = (low + high) / 2
        if comparePositions(items[mid].position, position) != .orderedDescending {
            low = mid + 1
        } else {
            high = mid
        }
    }
    return low
}

/// Payload fields whose absence on a wire item means "this entry said
/// nothing new here": a version-superseding replacement keeps the held value
/// for each one the incoming item omits (ITEM_OMISSION_TOLERANT_FIELDS).
private func keepOmittedFields(of held: ItemModel, in merged: inout ItemModel) {
    if merged.images == nil { merged.images = held.images }
    if merged.outputImages == nil { merged.outputImages = held.outputImages }
    if merged.files == nil { merged.files = held.files }
    if merged.output == nil { merged.output = held.output }
    if merged.error == nil { merged.error = held.error }
    if merged.raw == nil { merged.raw = held.raw }
    if merged.prevalOnly == nil { merged.prevalOnly = held.prevalOnly }
    if merged.exitCode == nil { merged.exitCode = held.exitCode }
    if merged.argumentsJSON == nil { merged.argumentsJSON = held.argumentsJSON }
    if merged.description == nil { merged.description = held.description }
    if merged.toolName == nil { merged.toolName = held.toolName }
    if merged.callId == nil { merged.callId = held.callId }
    if merged.eventKind == nil { merged.eventKind = held.eventKind }
    if merged.steeringKind == nil { merged.steeringKind = held.steeringKind }
    if merged.source == nil { merged.source = held.source }
    if merged.actor == nil { merged.actor = held.actor }
}

/// A version-superseding replacement: the incoming item is authoritative for
/// every field it carries; an omitted tolerant field, or omitted text, keeps
/// the held value. The text stays marked as the incoming side's (omitted),
/// as the reference's copyItemTextPresence leaves it.
private func mergeReplacedItem(held: ItemModel?, incoming: ItemModel) -> ItemModel {
    guard let held else { return incoming }
    var merged = incoming
    keepOmittedFields(of: held, in: &merged)
    if !incoming.textProvided, held.textProvided {
        merged.text = held.text
    }
    return merged
}

/// The recorded-history version rule for one keyed item.
func mergeTranscriptItemVersioned(
    held: ItemModel?,
    heldVersion: UInt?,
    incoming: ItemModel,
    incomingVersion: UInt
) -> ItemModel {
    if let held, held.bodyOmitted == true, heldVersion == incomingVersion, incoming.bodyOmitted != true {
        var hydrated = incoming
        if hydrated.outlineMeta == nil { hydrated.outlineMeta = held.outlineMeta }
        return hydrated
    }
    if let held, !supersedes(held: heldVersion, incoming: incomingVersion) {
        if heldVersion == incomingVersion, fillsAskEvidence(held: held, incoming: incoming) {
            return withAskEvidence(held: held, incoming: incoming)
        }
        return held
    }
    // An outline for a newer version cannot borrow a superseded body's text or output.
    return incoming.bodyOmitted == true ? incoming : mergeReplacedItem(held: held, incoming: incoming)
}

/// Whether incoming supplies ask-resolution evidence the held row lacks. The
/// call list and the legacy count arrive independently, so each counts alone.
private func fillsAskEvidence(held: ItemModel, incoming: ItemModel) -> Bool {
    (held.resolvedAskCalls == nil && incoming.resolvedAskCalls != nil)
        || (held.resolvedAskLegacyCount == nil && incoming.resolvedAskLegacyCount != nil)
}

/// The held row plus only the evidence it lacks.
private func withAskEvidence(held: ItemModel, incoming: ItemModel) -> ItemModel {
    var filled = held
    if held.resolvedAskCalls == nil, let calls = incoming.resolvedAskCalls { filled.resolvedAskCalls = calls }
    if held.resolvedAskLegacyCount == nil, let count = incoming.resolvedAskLegacyCount {
        filled.resolvedAskLegacyCount = count
    }
    return filled
}

/// Merges a fragment into recorded turns by version. A turn or item history
/// does not hold is added, unless `heldOnly` (a `changes` payload, which
/// refreshes held items and never adds pages the client did not load).
/// Turns end ordered by position; a turn without one keeps its place.
func mergeHistory(_ turns: [TurnModel], _ fragment: HistoryFragment, heldOnly: Bool = false) -> [TurnModel] {
    var order = turns.map(\.id)
    var byId = Dictionary(turns.map { ($0.id, $0) }, uniquingKeysWith: { _, last in last })
    var changed = false
    for incoming in fragment.turns where !incoming.id.isEmpty {
        let held = byId[incoming.id]
        if let held {
            if !supersedes(held: held.version, incoming: incoming.version) { continue }
        } else if heldOnly {
            continue
        }
        var next = incoming
        next.items = held?.items ?? []
        if held == nil { order.append(incoming.id) }
        byId[incoming.id] = next
        changed = true
    }
    for incoming in fragment.items {
        // A recorded item always names its turn; one that does not has none
        // to join.
        if incoming.turnId.isEmpty { continue }
        let held = byId[incoming.turnId]
        if held == nil, heldOnly { continue }
        var turn = held ?? TurnModel(id: incoming.turnId, status: ThreadWireValues.Status.inProgress)
        let identity = itemIdentity(incoming)
        let index = turn.items.firstIndex { itemIdentity($0) == identity }
        if let index {
            let heldItem = turn.items[index]
            let merged = mergeTranscriptItemVersioned(
                held: heldItem,
                heldVersion: heldItem.version,
                incoming: incoming,
                incomingVersion: incoming.version ?? 0
            )
            if merged == heldItem { continue }
            turn.items[index] = merged
        } else {
            if heldOnly { continue }
            turn.items.insert(incoming, at: itemsBefore(turn.items, incoming.position))
        }
        if held == nil { order.append(turn.id) }
        byId[turn.id] = turn
        changed = true
    }
    guard changed else { return turns }
    let unordered = order.compactMap { byId[$0] }
    // A stable sort, as JavaScript's Array.prototype.sort is.
    return unordered.enumerated().sorted { left, right in
        switch comparePositions(turnPosition(left.element), turnPosition(right.element)) {
        case .orderedAscending: true
        case .orderedDescending: false
        case .orderedSame: left.offset < right.offset
        }
    }.map(\.element)
}

/// Drops the items `keep` rejects, removing a turn left with none.
func filterTurnItems(_ turns: [TurnModel], keep: (ItemModel) -> Bool) -> [TurnModel] {
    var changed = false
    var kept: [TurnModel] = []
    for turn in turns {
        let items = turn.items.filter(keep)
        if items.count == turn.items.count {
            kept.append(turn)
            continue
        }
        changed = true
        if !items.isEmpty {
            var trimmed = turn
            trimmed.items = items
            kept.append(trimmed)
        }
    }
    return changed ? kept : turns
}

/// Drops rows a previous read marked ephemeralFlush: every read re-delivers a
/// live flush row while it stays ephemeral.
func withoutEphemeralFlushRows(_ turns: [TurnModel]) -> [TurnModel] {
    filterTurnItems(turns) { $0.ephemeralFlush != true }
}

/// The earliest held item's position. Every turn's first item counts, since a
/// turn without items can come first.
func earliestPosition(_ turns: [TurnModel]) -> ThreadItemPosition? {
    var earliest: ThreadItemPosition?
    for turn in turns {
        guard let position = turn.items.first?.position else { continue }
        if earliest == nil || comparePositions(position, earliest) == .orderedAscending { earliest = position }
    }
    return earliest
}

/// The first and last positions among `items`.
func fragmentRange(_ items: [ItemModel]) -> (first: ThreadItemPosition, last: ThreadItemPosition)? {
    var first: ThreadItemPosition?
    var last: ThreadItemPosition?
    for item in items {
        guard let position = item.position else { continue }
        if first == nil || comparePositions(position, first) == .orderedAscending { first = position }
        if last == nil || comparePositions(position, last) == .orderedDescending { last = position }
    }
    guard let first, let last else { return nil }
    return (first, last)
}

/// An authoritative response replaces what it returned: held items in
/// [from, to] (to nil: through the end) go, unless `keep` holds for them.
func dropItemsInRange(
    _ turns: [TurnModel],
    from: ThreadItemPosition,
    to: ThreadItemPosition? = nil,
    keep: ((ItemModel) -> Bool)? = nil
) -> [TurnModel] {
    filterTurnItems(turns) { item in
        guard let position = item.position,
            comparePositions(position, from) != .orderedAscending,
            to == nil || comparePositions(position, to) != .orderedDescending
        else { return true }
        return keep?(item) ?? false
    }
}

/// The highest entry ordinal a response reported: the boundary of what its
/// replacement can have omitted.
private func servedCutOrdinal(_ fresh: HistoryFragment) -> UInt {
    let items = fresh.items.compactMap(\.version).max() ?? 0
    let turns = fresh.turns.compactMap(\.version).max() ?? 0
    return max(items, turns)
}

/// An observed (served-from-known-source) response replaces its window:
/// held items in range that it omits go, except one recorded after the
/// entries it returned.
func replaceObservedWindow(
    _ held: HistoryState,
    fresh: HistoryFragment,
    from: ThreadItemPosition,
    to: ThreadItemPosition?,
    snapshot: Int
) -> [TurnModel] {
    let cutOrdinal = servedCutOrdinal(fresh)
    struct Key: Hashable {
        let turnId: String
        let identity: String
        init(_ item: ItemModel) {
            turnId = item.turnId
            identity = itemIdentity(item)
        }
    }
    let newer = held.observedPages.filter { $0.snapshot > snapshot }
    var accepted = fresh
    if !newer.isEmpty {
        let known = Set(held.turns.flatMap { $0.items.map(Key.init) })
        accepted.items.removeAll { item in !known.contains(Key(item)) && newer.contains { $0.contains(item.position) } }
        if accepted.items.count != fresh.items.count {
            let hadItems = Set(fresh.items.map(\.turnId))
            let keptTurns = Set(accepted.items.map(\.turnId)).union(held.turns.map(\.id))
            accepted.turns.removeAll { hadItems.contains($0.id) && !keptTurns.contains($0.id) }
        }
    }
    let returned = Set(accepted.items.map(Key.init))
    let kept = dropItemsInRange(held.turns, from: from, to: to) { item in
        returned.contains(Key(item)) || (item.version ?? 0) > cutOrdinal || newer.contains { $0.contains(item.position) }
    }
    return mergeHistory(kept, accepted)
}
