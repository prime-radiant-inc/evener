import EvenerCore
import EvenerDesign
import SwiftUI

// EvenerCore's card is the model; EvenerDesign's is the surface it is drawn
// on. Both are named NeedsYouCard.
private typealias DeckCard = EvenerCore.NeedsYouCard

/// The sessions waiting for the person, in the deck's order. A failure, which
/// has Retry to press, is a card; every other one is a row. Each opens its
/// conversation, an approval at its decision.
struct BoardDeck: View {
    let hub: HubScope
    /// Whether to say so when nothing needs the person. The Board leaves the
    /// line out while it has nothing else to show either.
    let saysWhenEmpty: Bool

    @Environment(AppModel.self) private var app
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    /// How many cards the person resolved here: each one is a light tap.
    @State private var resolvedHere = 0

    var body: some View {
        let cards = hub.deck.cards
        let selected = app.router.selectedSession
        LazyVStack(alignment: .leading, spacing: 0) {
            if !cards.isEmpty {
                // The jump strip carries the count.
                SectionHeader("Needs you")
                    .accessibilityIdentifier("board.section.needsYou.header")
                    .padding(.bottom, 4)
                ForEach(Array(cards.enumerated()), id: \.element.id) { index, card in
                    let next = cards.indices.contains(index + 1) ? cards[index + 1] : nil
                    Group {
                        if card.hasActions {
                            FailedCard(card: card, open: { open(card) }, resolved: { resolvedHere += 1 })
                                .padding(.horizontal, Metrics.pageMargin)
                                // Two cards keep 8 between them; a row keeps its own room.
                                .padding(.top, index > 0 && cards[index - 1].hasActions ? 8 : 0)
                                .accessibilityElement(children: .contain)
                                .accessibilityIdentifier("board.card.\(card.ref)")
                                .transition(.opacity.combined(with: .scale(scale: 0.96, anchor: .top)))
                        } else {
                            BoardSessionRow(
                                hub: hub, row: card.row, isSelected: card.ref == selected,
                                isLast: next.map(\.hasActions) ?? true, isNeedsYou: true,
                                open: { open(card) })
                                .accessibilityElement(children: .contain)
                                .accessibilityIdentifier("board.needsYou.\(card.row.state.needsYouKind)")
                                .transition(.opacity)
                        }
                    }
                    // The deck keeps its first few failures ready; one further
                    // down is made ready when it comes into view.
                    .onAppear { hub.deck.prepare(card.ref) }
                }
            } else if saysWhenEmpty {
                Text("Nothing needs you.", comment: "The Board's one line when no session is waiting for the person.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .padding(.horizontal, Metrics.pageMargin)
                    .transition(.opacity)
                    .accessibilityIdentifier("board.deck.empty")
            }
        }
        .animation(reduceMotion ? nil : .snappy(duration: 0.4), value: cards.map(\.ref))
        .haptic(.cardResolved, trigger: resolvedHere)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.section.needsYou")
    }

    private func open(_ card: DeckCard) {
        if card.row.state == .approval { app.router.openApproval(card.ref) }
        else { app.router.open(card.ref) }
    }
}

private extension BoardState {
    /// The kind of wait a Needs-you row stands for, in its accessibility
    /// identifier.
    var needsYouKind: String {
        switch self {
        case .question, .awaitingAnswer: "question"
        default: "\(self)"
        }
    }
}

/// The Board's one offer to turn notifications on, made the first time a
/// session needs the person: a card with what they would get, a button that
/// shows the system's prompt, and a way to say no that is remembered. It is
/// about the app, not a session, so it sits above Needs you.
struct BoardNotificationOffer: View {
    let app: AppModel

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // At the accessibility sizes a close glyph beside the sentence would
        // take a column from it, so the way to say no is a button with words.
        let roomy = dynamicTypeSize.isAccessibilitySize
        let shape = RoundedRectangle(cornerRadius: Metrics.surfaceCorner, style: .continuous)
        VStack(alignment: .leading, spacing: Space.s) {
            HStack(alignment: .top, spacing: Space.m) {
                Text("Get a notification when a session needs you or fails.",
                     comment: "The Board's offer to turn notifications on.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                if !roomy {
                    dismiss
                        // The glyph's target reaches into the card's corner.
                        .padding(.vertical, -12)
                        .padding(.trailing, -12)
                }
            }
            Button {
                app.acceptNotificationOffer()
            } label: {
                Text("Turn on notifications", comment: "Button that asks iOS to allow Evener's notifications.")
            }
            // An offer nobody asked for stays quiet; a filled button answers
            // something that is waiting.
            .buttonStyle(.quiet)
            .accessibilityIdentifier("board.notificationOffer.allow")
            if roomy { dismiss }
        }
        .padding(Space.l)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Theme.raised, in: shape)
        .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.notificationOffer")
    }

    @ViewBuilder private var dismiss: some View {
        let words = Text("Not now", comment: "Dismisses the Board's offer to turn notifications on, for good.")
        if dynamicTypeSize.isAccessibilitySize {
            Button { app.dismissNotificationOffer() } label: { words }
                .buttonStyle(.quiet)
                .accessibilityIdentifier("board.notificationOffer.dismiss")
        } else {
            Button { app.dismissNotificationOffer() } label: {
                Label { words } icon: { Image(systemName: "xmark") }
                    .labelStyle(.iconOnly)
                    .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                    .contentShape(.rect)
            }
            .buttonStyle(.plain)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityIdentifier("board.notificationOffer.dismiss")
        }
    }
}

/// The design system's card, filled from a Board row: its signal, state
/// word, name, and how long it has waited.
private struct CardSurface<Content: View, Actions: View>: View {
    let row: BoardRow
    let open: () -> Void
    @ViewBuilder let content: Content
    @ViewBuilder let actions: Actions

    var body: some View {
        // An age is only true for a minute.
        TimelineView(.everyMinute) { timeline in
            EvenerDesign.NeedsYouCard(
                row.state.signal ?? .needsYou,
                state: row.state.word ?? Text(verbatim: ""),
                session: row.titleText,
                project: row.project.isEmpty ? nil : Text(verbatim: row.project),
                age: row.updatedAt.map { waitingSince in
                    BoardWords.age(of: waitingSince, now: timeline.date)
                        .accessibilityLabel(BoardWords.age(of: waitingSince, now: timeline.date, spoken: true))
                },
                open: open,
                actionsBesideContent: true
            ) {
                content
            } actions: {
                actions
            }
        }
    }
}

/// Why a session needs the person, as the Board row says it.
private struct CardReason: View {
    let row: BoardRow

    var body: some View {
        row.needsYouReason
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
    }
}


// MARK: A failed turn

/// What failed, with Retry, which asks the agent to continue.
private struct FailedCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        CardSurface(row: card.row, open: open) {
            CardReason(row: card.row)
        } actions: {
            Button {
                if card.retry() { resolved() }
            } label: {
                Text("Retry", comment: "Button on a failed session's card that asks its agent to continue.")
            }
            .buttonStyle(.ink)
            .disabled(!card.isAnswerable)
            .accessibilityIdentifier("board.card.retry")
        }
    }
}
