import EvenerCore
import EvenerDesign
import SwiftUI

/// The unselected conversation column. Reading the suggestion does not
/// open its thread or mark anything seen. Only the person's tap does.
struct SessionLanding: View {
    let hub: HubScope
    let router: AppRouter

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                if let visit = hub.recentConversations.first {
                    Text("Recently opened").textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                    Text(verbatim: visit.title).textStyle(.largeTitle)
                    if let message = hub.row(for: visit.ref)?.lastMessageText { excerpt(message) }
                    action("Resume session") { router.open(visit.ref) }
                        .accessibilityIdentifier("conversation.landing.resume")
                } else if let reply {
                    HStack(alignment: .firstTextBaseline) {
                        Text(reply.unseen ? "Unread reply" : "Latest reply")
                        if let date = reply.settledAt {
                            BoardWords.age(of: date, now: .now)
                        }
                    }
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
                    reply.titleText.textStyle(.largeTitle)
                    if let message = reply.lastMessageText { excerpt(message) }
                    action("Read reply") { router.open(reply.ref) }
                        .accessibilityIdentifier("conversation.landing.reply")
                } else if let card = hub.deck.cards.first {
                    HStack(spacing: 7) {
                        if let signal = card.row.state.signal { StatusMark(signal) }
                        card.row.state.word
                    }
                    .textStyle(.state)
                    .foregroundStyle(card.row.state.signal?.ink ?? Theme.inkSecondary)
                    card.row.titleText.textStyle(.largeTitle)
                    card.row.needsYouReason
                        .textStyle(.message)
                        .foregroundStyle(Theme.inkSecondary)
                    action("Review session") { router.open(card.ref) }
                        .accessibilityIdentifier("conversation.landing.review")
                } else {
                    Text("Select a session").textStyle(.largeTitle)
                    Text("Open a conversation from the Board, or start work on a new one.")
                        .textStyle(.message)
                        .foregroundStyle(Theme.inkSecondary)
                    action("New session") { router.present(.newSession) }
                        .accessibilityIdentifier("conversation.landing.newSession")
                }
            }
            .foregroundStyle(Theme.ink)
            .frame(maxWidth: 440, alignment: .leading)
            .padding(2 * Metrics.pageMargin)
            .frame(maxWidth: .infinity)
        }
        .defaultScrollAnchor(.center, for: .alignment)
        .scrollBounceBehavior(.basedOnSize)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("conversation.empty")
    }

    /// The Board already puts decisions first. Use the second column to
    /// catch up on a finished turn, with unread replies ahead of seen ones.
    private var reply: BoardRow? {
        let recent = hub.board.bands.idle
        return recent.first { $0.unseen && $0.lastMessage != nil } ?? recent.first { $0.lastMessage != nil }
    }

    private func excerpt(_ text: Text) -> some View {
        text.textStyle(.prose)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(4)
    }

    private func action(_ title: LocalizedStringResource, perform: @escaping () -> Void) -> some View {
        Button(action: perform) {
            Text(title)
                .font(.body.weight(.semibold))
                .foregroundStyle(Theme.onAccent)
                .fixedSize(horizontal: false, vertical: true)
        }
        .buttonStyle(.borderedProminent)
        .buttonBorderShape(.capsule)
        .controlSize(.large)
        .tint(Theme.accent)
        .fixedSize(horizontal: false, vertical: true)
    }
}
