import AppWireTypes
import Foundation
import Observation

/// One session that needs the person, as a card.
///
/// The card shows at once from the Board row's facts. A failed card can retry
/// from the session's own scope once it has read the thread. Questions and
/// approvals open the conversation, where the person can respond in context.
@MainActor
@Observable
public final class NeedsYouCard: Identifiable {
    public let ref: String
    /// The Board's row: the facts the card renders from.
    public internal(set) var row: BoardRow
    /// The session's scope, once the deck has prepared the card.
    public private(set) var scope: SessionScope?

    @ObservationIgnored private var handle: SessionScopeHandle?

    public nonisolated var id: String { ref }

    init(row: BoardRow) {
        ref = row.ref
        self.row = row
    }

    // MARK: Readiness

    /// Whether the card can retry its failed turn now.
    public var isAnswerable: Bool {
        row.state == .failed && scope?.retryEligibility == .allowed
    }

    /// The live thread has recovered from a failed turn ahead of the Board.
    var resolved: Bool {
        row.state == .failed && scope?.attention == .nothing
    }

    // MARK: A failed turn

    /// Asks the agent to continue after its failed turn. Returns whether the
    /// request was written to be sent.
    @discardableResult
    public func retry() -> Bool {
        scope?.retry() ?? false
    }

    // MARK: Driven by the deck

    var hasActions: Bool { row.state == .failed }

    func prepare(_ open: (String) -> SessionScopeHandle?) {
        guard handle == nil, let opened = open(ref) else { return }
        handle = opened
        scope = opened.scope
    }

    func release() {
        guard let handle else { return }
        handle.release()
        self.handle = nil
        scope = nil
    }
}

/// The sessions that need the person, across the hub, as a deck of cards in
/// the Board's order: failed first, then questions and approvals, then
/// warnings.
///
/// The first few failed cards keep their session scopes open so Retry can
/// work as soon as their threads load. A recovered failed card leaves the deck
/// as soon as its live thread reflects the recovery.
@MainActor
@Observable
public final class NeedsYouDeck {
    /// How many failed cards from the top are kept prepared.
    public static let preparedCount = 4

    /// Every Needs-you row's card, resolved ones included.
    private var all: [NeedsYouCard] = []
    @ObservationIgnored private var requested: Set<String> = []
    @ObservationIgnored var open: (@MainActor (String) -> SessionScopeHandle?)?

    init() {}

    /// The cards to show, top first.
    public var cards: [NeedsYouCard] {
        all.filter { !$0.resolved }
    }

    /// The session that needs the person next, leaving out `ref`: what a
    /// conversation offers after the person resolves something in it.
    public func next(after ref: String?) -> NeedsYouCard? {
        cards.first { $0.ref != ref }
    }

    /// Prepares a failed card beyond the first few when the deck shows it.
    public func prepare(_ ref: String) {
        guard let card = all.first(where: { $0.ref == ref }), card.hasActions else { return }
        requested.insert(ref)
        guard let open else { return }
        card.prepare(open)
    }

    /// Takes the Board's Needs-you rows as the deck: a session already in
    /// the deck keeps its card, one that left gives its scope up.
    func sync(with rows: [BoardRow]) {
        let held = Dictionary(all.map { ($0.ref, $0) }, uniquingKeysWith: { first, _ in first })
        var next: [NeedsYouCard] = []
        for row in rows {
            if let card = held[row.ref] {
                if card.row != row { card.row = row }
                if !card.hasActions { card.release() }
                next.append(card)
            } else {
                next.append(NeedsYouCard(row: row))
            }
        }
        let kept = Set(next.map(\.ref))
        for card in all where !kept.contains(card.ref) { card.release() }
        requested.formIntersection(kept)
        if let open {
            let actionable = next.filter(\.hasActions)
            for (index, card) in actionable.enumerated() where index < Self.preparedCount || requested.contains(card.ref) {
                card.prepare(open)
            }
        }
        if next.map(\.ref) != all.map(\.ref) { all = next }
    }

    func close() {
        for card in all { card.release() }
        all = []
        requested = []
    }
}
