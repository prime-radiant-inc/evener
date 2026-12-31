import AppWireTypes
import Foundation
import Observation

/// One session that needs the person, as an entry of the deck. The Board
/// draws a failed one as a card with Retry, and every other one as a row.
///
/// The entry shows at once from the Board row's facts. A failed one can retry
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

    /// Whether the card has something to press: Retry, on a failed turn.
    /// The Board draws only these as cards, and every other one as a row.
    public var hasActions: Bool { row.state == .failed }

    // MARK: Driven by the deck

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

/// The sessions that need the person, across the hub, as a deck of entries
/// in the Board's Live order. The Board draws a failed entry as a card and
/// the rest as rows.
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
    /// Later Needs-you pages can insert rows anywhere in Live order.
    public private(set) var complete = false

    public var confirmedEmpty: Bool { complete && cards.isEmpty }
    @ObservationIgnored private var requested: Set<String> = []
    @ObservationIgnored var open: (@MainActor (String) -> SessionScopeHandle?)?

    init() {}

    /// The entries to show, top first.
    public var cards: [NeedsYouCard] {
        all.filter { !$0.resolved }
    }

    /// Once every page is in, advance in the Board's order. From outside
    /// the deck or at its end, start at the head. Never reopen `ref`.
    public func next(after ref: String?) -> String? {
        guard complete else { return nil }
        let cards = self.cards
        guard let index = cards.firstIndex(where: { $0.ref == ref }) else { return cards.first?.ref }
        if index + 1 < cards.count { return cards[index + 1].ref }
        return cards.count > 1 ? cards.first?.ref : nil
    }

    /// The session a Needs you tap opens from the conversation on screen:
    /// the successor rule's answer for that conversation. A decision the
    /// conversation itself has finished writing — an answer sent, an
    /// approval or a permission decided — does not count: its store clears
    /// at once, while the Board's row stays in the deck until its next
    /// navigation refresh drops it. Until then the tap opens the deck's
    /// first row that is not the decided conversation's own — the head
    /// wherever the stale row sits behind it, the next row when the stale
    /// row is the head — matching what the tap does once the refresh lands
    /// and the row is gone.
    public func next(from scope: SessionScope?) -> String? {
        guard complete else { return nil }
        guard let scope else { return next(after: nil) }
        guard let mine = cards.first(where: { $0.ref == scope.ref }) else { return next(after: scope.ref) }
        let decidedHere = scope.attention != nil
            && ((mine.row.state == .question && !scope.questions.hasPending)
                || (mine.row.state == .approval
                    && scope.approvals.pending.isEmpty && scope.acpPermissions.pending.isEmpty))
        guard decidedHere else { return next(after: scope.ref) }
        return cards.first { $0.ref != scope.ref }?.ref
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
    func sync(with board: BoardStore) {
        let rows = board.bands.needsYou
        if complete != board.needsYouWalked { complete = board.needsYouWalked }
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
        complete = false
        requested = []
    }
}

extension AppModel {
    /// The reader on top of the navigation stack, including a session a
    /// link pushed. Looking it up never opens a new subscription.
    public var visibleSessionScope: SessionScope? {
        guard let ref = router.visibleConversation else { return nil }
        switch router.sheet {
        case nil, .overview: return hub?.scopeIfOpen(ref)
        default: return nil
        }
    }

    public func deferDecision(from scope: SessionScope, to destination: String) {
        guard scope.awaitsDecision else { return }
        openWaitingSession(from: scope, to: destination)
    }

    /// Keep the destination the person picked through a reorder. If either
    /// end has gone away, leave the current reader alone.
    public func openWaitingSession(from scope: SessionScope, to destination: String) {
        guard let hub, visibleSessionScope === scope, scope.presentation.find == nil,
            destination != scope.ref, hub.deck.cards.contains(where: { $0.ref == destination }),
            hub.board.bands.needsYou.contains(where: { $0.ref == destination })
        else { return }
        router.openOrPop(to: destination)
    }
}
