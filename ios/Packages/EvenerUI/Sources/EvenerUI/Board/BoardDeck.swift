import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

// EvenerCore's card is the model; EvenerDesign's is the surface it is drawn
// on. Both are named NeedsYouCard.
private typealias DeckCard = EvenerCore.NeedsYouCard

/// The sessions waiting for the person. Questions open their conversation.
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
                ForEach(cards) { card in
                    BoardDeckCard(
                        card: card,
                        open: { app.router.open(card.ref) },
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

/// One card of the deck, drawn for what its session waits on.
private struct BoardDeckCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        Group {
            switch card.row.state {
            case .question, .awaitingAnswer:
                CardSurface(row: card.row, open: open) {
                    EmptyView()
                } actions: {
                    EmptyView()
                }
                .accessibilityIdentifier("board.card.questionSummary")
            case .approval:
                ApprovalCard(card: card, open: open, resolved: resolved)
            case .failed:
                FailedCard(card: card, open: open, resolved: resolved)
            case .warning, .restartNeeded, .working, .idle, .shutDown:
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


// MARK: An approval

/// What the sandbox blocked, with Allow and Deny.
private struct ApprovalCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        let row = card.row
        let request = card.approval
        CardSurface(row: row, open: open) {
            if let request {
                ApprovalDetail(words: ApprovalWords(request))
            } else if let approval = row.approval {
                VStack(alignment: .leading, spacing: 6) {
                    Group {
                        if approval.tool.isEmpty {
                            Text("Blocked by the sandbox", comment: "Says an approval is for something the sandbox blocked.")
                        } else {
                            Text(
                                "The sandbox blocked \(Text(verbatim: approval.tool).font(.system(.subheadline, design: .monospaced)))",
                                comment: "Says which tool an approval is for. The placeholder is the tool's name.")
                        }
                    }
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    if !approval.target.isEmpty {
                        Text(verbatim: approval.target)
                            .textStyle(.code)
                            .foregroundStyle(Theme.ink)
                    }
                }
            } else {
                CardReason(row: row)
            }
        } actions: {
            if let request { actions(for: request) }
        }
    }

    private func actions(for request: SandboxEscalationRequested) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            BoardAdaptiveRow {
                Button {
                    decide(request, approve: false)
                } label: {
                    Text("Deny", comment: "Button that denies an approval.")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.quiet)
                .accessibilityIdentifier("board.card.deny")
                Button {
                    decide(request, approve: true)
                } label: {
                    Text("Allow", comment: "Button that allows an approval.")
                        .frame(maxWidth: .infinity)
                }
                .buttonStyle(.ink)
                .accessibilityIdentifier("board.card.allow")
            }
            .disabled(!card.isAnswerable)
            if card.scope?.approvals.unconfirmed == true {
                Text(
                    "The hub didn't confirm that. Allow or deny again.",
                    comment: "Shown under Allow and Deny when the last decision's outcome is unknown.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }

    private func decide(_ request: SandboxEscalationRequested, approve: Bool) {
        Task {
            if await card.resolve(request, approve: approve) { resolved() }
        }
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
