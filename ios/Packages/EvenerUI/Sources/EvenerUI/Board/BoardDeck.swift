import EvenerCore
import EvenerDesign
import SwiftUI

// EvenerCore's card is the model; EvenerDesign's is the surface it is drawn
// on. Both are named NeedsYouCard.
private typealias DeckCard = EvenerCore.NeedsYouCard

/// Needs you: the sessions waiting for the person, as a deck of cards, each
/// answered where it lies. A card shows at once from the Board row's facts,
/// and its buttons come alive when the deck's card says it is answerable.
/// When one resolves, the next slides up.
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
            case .question:
                QuestionCard(card: card, open: open, resolved: resolved)
            case .approval:
                ApprovalCard(card: card, open: open, resolved: resolved)
            case .failed:
                FailedCard(card: card, open: open, resolved: resolved)
            case .awaitingAnswer, .warning, .restartNeeded, .working, .idle, .shutDown:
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

// MARK: A question

/// A question with its options as buttons. A tap only chooses: one option
/// for a question with one answer, any for one whose options combine. Send
/// sends, because an answer cannot be taken back. A session that asked
/// several questions shows them one after another.
private struct QuestionCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        let row = card.row
        // The live question, once the session's thread has been read; the
        // Board row's copy of it until then.
        let asked = card.question
        let chosen = Self.labels(card.answer)
        // One list under both, keyed by label, so a button keeps its
        // identity when the live question takes over from the row's.
        let options = asked?.options ?? (row.question?.options ?? []).map { AskOption(label: $0, detail: "") }
        CardSurface(row: row, open: open) {
            if let count = row.question?.count, count > 1 {
                QuestionCount(count: count, header: asked?.header)
            }
        } actions: {
            VStack(alignment: .leading, spacing: 8) {
                if let text = asked?.question ?? row.question?.text, !text.isEmpty {
                    QuestionProse(question: text, why: asked?.why, fallback: asked?.ifUnanswered)
                        .sessionMarkdownLinks(scope: card.scope, fromBoard: true)
                } else {
                    CardReason(row: row)
                }
                ForEach(options, id: \.label) { option in
                    let isOn = chosen.contains(option.label)
                    Button {
                        card.choose(option)
                    } label: {
                        OptionLabel(option: option, isOn: isOn, multiSelect: asked?.multiSelect == true)
                    }
                    .buttonStyle(.option)
                    .disabled(!card.isAnswerable)
                    .accessibilityAddTraits(isOn ? .isSelected : [])
                    .accessibilityIdentifier("board.card.option")
                }

                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 8) {
                        customAnswer.fixedSize()
                        Spacer(minLength: 0)
                        sendAnswer.fixedSize()
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        sendAnswer
                        customAnswer
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
    }

    private var customAnswer: some View {
        Button(action: open) {
            Text("Write an answer", comment: "Opens the conversation to answer in the person's own words.")
                .textStyle(.supporting)
                .foregroundStyle(Theme.ink)
                .frame(minHeight: Metrics.minimumTarget)
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("board.card.somethingElse")
    }

    private var sendAnswer: some View {
        Button(action: send) {
            if (card.row.question?.count ?? 1) > 1 {
                Text("Send answers", comment: "Button that sends the answers to a session's questions.")
            } else {
                Text("Send answer", comment: "Button that sends the answer to a question.")
            }
        }
        .buttonStyle(.ink)
        .disabled(!card.isAnswerable || Self.labels(card.answer).isEmpty)
        .accessibilityIdentifier("board.card.send")
    }

    private static func labels(_ answer: AskAnswer?) -> [String] {
        if case .option(let labels)? = answer?.resolution { labels } else { [] }
    }

    private func send() {
        switch card.sendAnswers() {
        case .sent: resolved()
        // Another question waits that the card has not shown; the
        // conversation shows them all.
        case .notReady: open()
        case .stale, .failed: break
        }
    }
}

/// Says that a session asked more than one question, and which one this is.
private struct QuestionCount: View {
    let count: Int
    let header: String?

    var body: some View {
        Group {
            if let header, !header.isEmpty {
                Text(
                    "\(count) questions · \(header)",
                    comment: "Caption on a question card when the session asked several. The placeholders are how many, and the heading of the one on show.")
            } else {
                Text("\(count) questions", comment: "Caption on a question card when the session asked several.")
            }
        }
        .textStyle(.caption)
        .foregroundStyle(Theme.inkTertiary)
    }
}

/// An option's label: what it says, what it means when the agent explained
/// it, and a mark that fills when it is chosen: round for one answer, square
/// for several, as in the conversation's question dock.
private struct OptionLabel: View {
    let option: AskOption
    let isOn: Bool
    let multiSelect: Bool

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Image(systemName: isOn ? "checkmark.\(shape).fill" : shape)
                .foregroundStyle(isOn ? Theme.accentInk : Theme.inkTertiary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: option.label)
                if !option.detail.isEmpty {
                    Text(verbatim: option.detail)
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                }
                if option.recommended {
                    Text("Recommended", comment: "Marks the option the agent recommends.")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                }
            }
        }
    }

    private var shape: String { multiSelect ? "square" : "circle" }
}

// MARK: An approval

/// What the sandbox blocked, with Allow and Deny.
private struct ApprovalCard: View {
    let card: DeckCard
    let open: () -> Void
    let resolved: () -> Void

    var body: some View {
        let row = card.row
        CardSurface(row: row, open: open) {
            if let approval = row.approval {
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
            VStack(alignment: .leading, spacing: 8) {
                BoardAdaptiveRow {
                    Button {
                        decide(approve: false)
                    } label: {
                        Text("Deny", comment: "Button that denies an approval.")
                            .frame(maxWidth: .infinity)
                    }
                    .buttonStyle(.quiet)
                    .accessibilityIdentifier("board.card.deny")
                    Button {
                        decide(approve: true)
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
    }

    private func decide(approve: Bool) {
        guard let approvals = card.scope?.approvals, let asked = card.approval else { return }
        Task {
            await card.resolve(approve: approve)
            // Resolved once the hub took the decision, which is when the
            // approval stops being one of the session's pending ones.
            if !approvals.pending.contains(where: { $0.escalationId == asked.escalationId }) { resolved() }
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
