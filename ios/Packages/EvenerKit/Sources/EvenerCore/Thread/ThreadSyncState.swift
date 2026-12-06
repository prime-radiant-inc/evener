import AppWireTypes

/// The live overlay in arrival order, keyed by OverlayItem.key.
///
/// The reference client keeps the overlay in a JavaScript object, whose
/// iteration follows insertion order, and the display derivation depends on
/// that order: overlay items without a recorded item trail their turn in it,
/// and placeholder turns appear in it. A Swift dictionary has no order, so
/// the order lives here and `ThreadModel.overlay` mirrors the contents.
struct OverlayRecord: Hashable, Sendable {
    private(set) var items: [OverlayItem] = []

    init(_ items: [OverlayItem] = []) {
        for item in items { upsert(item) }
    }

    var isEmpty: Bool { items.isEmpty }
    var keys: [String] { items.map(\.key) }

    subscript(key: String) -> OverlayItem? {
        items.first { $0.key == key }
    }

    /// Replaces the item with the same key in place, or appends a new one.
    mutating func upsert(_ item: OverlayItem) {
        if let index = items.firstIndex(where: { $0.key == item.key }) {
            items[index] = item
        } else {
            items.append(item)
        }
    }

    /// The record without the items `drop` names.
    func removing(where drop: (OverlayItem) -> Bool) -> OverlayRecord {
        var copy = self
        copy.items.removeAll(where: drop)
        return copy
    }

    var dictionary: [String: OverlayItem] {
        Dictionary(items.map { ($0.key, $0) }, uniquingKeysWith: { _, last in last })
    }
}

/// Everything the thread reducer folds: the model and the ordered overlay
/// that `model.overlay` mirrors.
///
/// A fold changes this in place. Whoever holds a second copy of the model
/// across a fold makes that fold copy the whole turns array to change one
/// item, so a holder that needs to know whether the turns changed reads
/// `turnsRevision` before and after instead of keeping the turns to compare.
struct ThreadSyncState: Hashable, Sendable {
    private(set) var model: ThreadModel
    /// Nil until a versioned read laid an overlay down, as the model's own
    /// `overlay` is.
    private(set) var overlay: OverlayRecord?
    /// Grows each time a fold leaves `model.turns` holding a different
    /// value. How a state got here is no part of what it is, so this takes
    /// no part in equality.
    private(set) var turnsRevision: UInt = 0

    init(model: ThreadModel, overlay: OverlayRecord? = nil) {
        self.model = model
        self.overlay = overlay
        self.model.overlay = overlay?.dictionary
    }

    static func == (left: ThreadSyncState, right: ThreadSyncState) -> Bool {
        left.model == right.model && left.overlay == right.overlay
    }

    func hash(into hasher: inout Hasher) {
        hasher.combine(model)
        hasher.combine(overlay)
    }

    /// Records that the fold in progress changed `model.turns`.
    mutating func turnsChanged() {
        turnsRevision &+= 1
    }

    /// Edits model fields. The overlay is set through `setOverlay(_:)` only,
    /// so the mirror cannot drift.
    mutating func update(_ body: (inout ThreadModel) -> Void) {
        body(&model)
        model.overlay = overlay?.dictionary
    }

    mutating func setOverlay(_ overlay: OverlayRecord) {
        self.overlay = overlay
        model.overlay = overlay.dictionary
    }

    var overlayOrEmpty: OverlayRecord { overlay ?? OverlayRecord() }
}
