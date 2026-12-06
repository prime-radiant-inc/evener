import AppWireTypes
import Foundation
import Observation

/// One session that needs the person, as a card.
///
/// The card shows at once from the Board row's facts. Approvals and failures
/// supply actions when the corresponding session is ready. Their buttons work as
/// soon as `isAnswerable` turns true, which is when the session's own scope
/// has read the thread and holds the identifiers an answer or a decision
/// needs. Everything a card does goes through that scope, the same one the
/// session's conversation uses.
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

    /// Whether the card's buttons can act now.
    public var isAnswerable: Bool {
        guard let scope else { return false }
        switch row.state {
        case .approval: return approval != nil && scope.approvals.inFlight == nil && !scope.approvals.refreshing
        case .failed: return scope.retryEligibility == .allowed
        case .question, .awaitingAnswer, .warning, .restartNeeded, .working, .idle, .shutDown: return false
        }
    }

    /// The live thread no longer shows what the Board's row says this card
    /// waits for: the person resolved it here, or someone did elsewhere, and
    /// the Board has not caught up yet.
    var resolved: Bool {
        switch row.state {
        case .approval, .failed: scope?.attention == .nothing
        case .question, .awaitingAnswer, .warning, .restartNeeded, .working, .idle, .shutDown: false
        }
    }


    // MARK: An approval

    /// The approval to decide now, with its escalation id.
    public var approval: SandboxEscalationRequested? {
        scope?.approvals.pending.first
    }

    /// Decides the displayed request while it is still at the front of this card.
    /// Returns whether it left the session's pending requests.
    @discardableResult
    public func resolve(_ displayed: SandboxEscalationRequested, approve: Bool) async -> Bool {
        guard let approvals = scope?.approvals, approvals.pending.first == displayed else { return false }
        await approvals.resolve(displayed, approve: approve)
        return !approvals.pending.contains { $0.escalationId == displayed.escalationId }
    }

    // MARK: A failed turn

    /// Asks the agent to continue after its failed turn. Returns whether the
    /// request was written to be sent.
    @discardableResult
    public func retry() -> Bool {
        scope?.retry() ?? false
    }

    // MARK: Driven by the deck

    var hasActions: Bool { row.state == .approval || row.state == .failed }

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
/// The first few cards are prepared, meaning their session scopes are open,
/// so the top card is answerable and the ones behind it are ready when it
/// leaves. A card the person resolves leaves the deck at once, without
/// waiting for the Board to hear about it.
@MainActor
@Observable
public final class NeedsYouDeck {
    /// How many actionable cards from the top are kept prepared.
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

    /// Prepares a card beyond the first few, for a deck that shows it now.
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
