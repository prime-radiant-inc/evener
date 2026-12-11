import EvenerCore
import EvenerDesign
import SwiftUI

// EvenerCore's card is the model; EvenerDesign's is the surface it is drawn
// on. Both are named NeedsYouCard.
private typealias DeckCard = EvenerCore.NeedsYouCard

/// The sessions waiting for the person. Questions and approvals open their conversation.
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
        LazyVStack(alignment: .leading, spacing: 12) {
            if !cards.isEmpty {
                SectionHeader("Needs you", count: cards.count)
                if app.offersNotifications {
                    NotificationOffer(app: app)
                        .padding(.horizontal, Metrics.pageMargin)
                        .transition(.opacity)
                }
                ForEach(cards) { card in
                    BoardDeckCard(
                        card: card,
                        open: {
                            if card.row.state == .approval { app.router.openApproval(card.ref) }
                            else { app.router.open(card.ref) }
                        },
                        resolved: { resolvedHere += 1 }
                    )
                    .padding(.horizontal, Metrics.pageMargin)
                    // The deck keeps its first few cards ready; one further
                    // down is made ready when it comes into view.
                    .onAppear { hub.deck.prepare(card.ref) }
                    .transition(.opacity.combined(with: .scale(scale: 0.96, anchor: .top)))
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
}

/// The Board's one offer to turn notifications on, made the first time a
/// session needs the person: what they would get, a button that shows the
/// system's prompt, and a way to say no that is remembered.
private struct NotificationOffer: View {
    let app: AppModel

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            Image(systemName: "bell.badge")
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 8) {
                Text("Get a notification when a session needs you or fails.",
                     comment: "The Board's offer to turn notifications on.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                    .fixedSize(horizontal: false, vertical: true)
                Button {
                    app.acceptNotificationOffer()
                } label: {
                    Text("Turn on notifications", comment: "Button that asks iOS to allow Evener's notifications.")
                }
                // A one-time offer stays quieter than the cards it sits above.
                .buttonStyle(.quiet)
                .accessibilityIdentifier("board.notificationOffer.allow")
            }
            Spacer(minLength: 0)
            Button {
                app.dismissNotificationOffer()
            } label: {
                Label {
                    Text("Not now", comment: "Dismisses the Board's offer to turn notifications on, for good.")
                } icon: {
                    Image(systemName: "xmark")
                }
                .labelStyle(.iconOnly)
                .frame(minWidth: 44, minHeight: 44)
                .contentShape(.rect)
            }
            .buttonStyle(.plain)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityIdentifier("board.notificationOffer.dismiss")
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.notificationOffer")
    }
}

/// One card of the deck, drawn for what its session waits on.
private struct BoardDeckCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        Group {
            switch card.row.state {
            case .question, .awaitingAnswer, .approval:
                CardSurface(row: card.row, open: open) {
                    EmptyView()
                } actions: {
                    EmptyView()
                }
                .accessibilityIdentifier(card.row.state == .approval ? "board.card.approvalSummary" : "board.card.questionSummary")
            case .failed:
                FailedCard(card: card, open: open, resolved: resolved)
            case .warning, .restartNeeded, .working, .waiting, .idle, .shutDown:
                // Nothing to press: the card says why, and opens.
                CardSurface(row: card.row, open: open) {
                    CardReason(row: card.row)
                } actions: {
                    EmptyView()
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.card.\(card.ref)")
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
                open: open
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
                Label("Retry", systemImage: "arrow.clockwise")
            }
            .buttonStyle(.ink)
            .disabled(!card.isAnswerable)
            .accessibilityIdentifier("board.card.retry")
        }
    }
}
