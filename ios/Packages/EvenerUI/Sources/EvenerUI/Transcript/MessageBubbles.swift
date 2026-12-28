import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI
import UIKit

// What the person wrote: an indigo bubble once the thread
// has recorded it, and an outlined one while it still waits to get there.

private enum BubbleMetrics {
    /// The least room a bubble leaves on its leading side, so a short message
    /// still reads as the person's bubble at the trailing edge.
    static let leadingRoom: CGFloat = 44
}

private extension SessionActor {
    var assigningAgent: String? { kind == "agent" ? agentRef : nil }

    @MainActor @ViewBuilder var assignmentCaption: some View {
        if let assigningAgent {
            Text("Assigned by \(assigningAgent)", comment: "Under an assigned task. The placeholder is the assigning agent’s reference.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
        }
    }
}

struct ManagerSenderLink: View {
    let ref: String
    @Environment(AppModel.self) private var app

    var body: some View {
        Button { app.router.push(.session(ref: ref)) } label: {
            HStack(spacing: 4) {
                Text("Manager · \(ref)", comment: "The session that sent a message. Opens that conversation.")
                    .textStyle(.caption)
                Image(systemName: "chevron.forward").accessibilityHidden(true)
            }
            .foregroundStyle(Theme.accentInk)
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("message.manager.\(ref)")
    }
}

/// A message the person sent or a task another agent assigned.
struct PersonBubble: View, Equatable {
    let message: UserMessage
    /// The words Find looks for, marked where they stand; "" for none.
    var findWords = ""
    var keptMatch: TranscriptMatch?
    var scope: SessionScope?
    var sourceItemKey: String?
    @Environment(AppModel.self) private var app
    @State private var forking = false
    @State private var forkError: String?

    nonisolated static func == (lhs: PersonBubble, rhs: PersonBubble) -> Bool {
        lhs.message == rhs.message && lhs.findWords == rhs.findWords && lhs.keptMatch == rhs.keptMatch
            && lhs.sourceItemKey == rhs.sourceItemKey && lhs.scope === rhs.scope
    }

    var body: some View {
        VStack(alignment: .trailing, spacing: 4) {
            SessionMarkdownText(message.text, style: .message, findWords: findWords, keptMatch: keptMatch, linkInk: Theme.onFill)
                // Touch and hold belongs to the menu, whose Select text…
                // opens a sheet to pick a range in.
                .markdownSelectionDisabled()
                .deliveredMessageBubble()
                .contentShape(.contextMenuPreview, RoundedRectangle(cornerRadius: Radius.bubble, style: .continuous))
                .messageMenu(text: message.text, fork: forkAction)
            message.actor?.assignmentCaption.accessibilityHidden(true)
        }
        .padding(.leading, BubbleMetrics.leadingRoom)
        .frame(maxWidth: .infinity, alignment: .trailing)
        .accessibilityElement(children: .contain)
        .accessibilityLabel(Text(voiceOverLabel), isEnabled: message.actor?.managerSessionRef == nil)
        .accessibilityIdentifier("transcript.row.user")
        .alert("Couldn’t fork this message", isPresented: Binding(
            get: { forkError != nil }, set: { if !$0 { forkError = nil } })
        ) { Button("OK") {} } message: { Text(verbatim: forkError ?? "") }
    }

    var voiceOverLabel: LocalizedStringResource {
        if let assigningAgent = message.actor?.assigningAgent {
            return LocalizedStringResource("Agent \(assigningAgent): \(message.text)", comment: "VoiceOver label of an assigned task. The placeholders are the assigning agent’s reference and the task.")
        }
        return LocalizedStringResource("You: \(message.text)", comment: "VoiceOver label of a message the person sent. The placeholder is the message.")
    }

    private var forkAction: (() -> Void)? {
        guard let scope, let sourceItemKey, !sourceItemKey.isEmpty, !forking,
              app.hub?.reach == .connected, scope.thread.model?.capabilities.forkFromTurn == true else { return nil }
        return {
            forking = true
            Task {
                defer { forking = false }
                do { try await app.fork(scope, at: sourceItemKey) }
                catch { forkError = error.localizedDescription }
            }
        }
    }
}

/// A message that has not reached the transcript yet. It is outlined, not
/// filled, and says where it stands, so nobody takes it for delivered.
struct PendingBubble: View, Equatable {
    let pending: PendingRow
    let model: ThreadModel?
    let composer: ComposerStore
    @State private var notDiscarded = false

    nonisolated static func == (lhs: PendingBubble, rhs: PendingBubble) -> Bool {
        lhs.pending == rhs.pending && lhs.model == rhs.model && lhs.composer === rhs.composer
    }

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: Radius.bubble, style: .continuous)
        // Read here, in the body, so that a change draws this equatable view again.
        let canDiscard = isLocal && composer.actions(for: pending).contains(.remove)
        VStack(alignment: .trailing, spacing: 4) {
            if let ref = pending.managerRef { ManagerSenderLink(ref: ref) }
            VStack(alignment: .leading, spacing: 5) {
                if !pending.text.isEmpty {
                    Text(verbatim: pending.text)
                        .textStyle(.message)
                        .foregroundStyle(Theme.inkSecondary)
                }
                PendingAttachmentLabels(items: pending.attachmentItems, count: pending.attachmentCount, model: model)
            }
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
                .overlay { shape.strokeBorder(Theme.edge, style: StrokeStyle(lineWidth: 1, dash: [4, 3])) }
                .contentShape(.contextMenuPreview, shape)
                .contextMenu {
                    if canDiscard {
                        Button(role: .destructive, action: discard) {
                            Label {
                                Text("Discard", comment: "Action on a message that only this phone holds: drop it.")
                            } icon: {
                                Image(systemName: "trash")
                            }
                        }
                        .accessibilityIdentifier("transcript.pending.discard")
                    }
                }
            pending.actor?.assignmentCaption
            Label {
                state
            } icon: {
                Image(systemName: symbol)
            }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
        }
        .padding(.leading, BubbleMetrics.leadingRoom)
        .frame(maxWidth: .infinity, alignment: .trailing)
        .accessibilityElement(children: pending.managerRef == nil ? .combine : .contain)
        .accessibilityIdentifier("transcript.pending")
        .alert("Couldn't save that on this iPhone", isPresented: $notDiscarded) { Button("OK") {} }
    }

    /// The message is this phone's own or the session's pending input, not an
    /// entry of the session's queue, whose actions are the dock's.
    private var isLocal: Bool {
        if case .pending = pending.origin { return true }
        return false
    }

    private func discard() {
        Task {
            do {
                try await composer.remove(pending)
            } catch WaitingMessageError.unavailable {
                // It went out before the press landed.
            } catch {
                notDiscarded = true
            }
        }
    }

    private var symbol: String {
        switch pending.state {
        case _ where pending.awaitsHistory: "clock"
        case .sending: "arrow.up.circle"
        case .queued, .nextTurn, .held: "clock"
        case .uncertain: "questionmark.circle"
        }
    }

    private var state: Text {
        let words: Text =
            switch pending.state {
            case _ where pending.awaitsHistory: Text("Conversation couldn’t load")
            case .sending: Text("Sending", comment: "Under a message on its way to the hub.")
            case .queued: Text("Queued", comment: "Under a message waiting in the session's queue for the turn to end.")
            case .nextTurn: Text("Delivers with the next turn", comment: "Under a message the session has while no turn runs.")
            case .held: Text("Queued · sends with the next turn", comment: "Under a queued message while the session rests.")
            case .uncertain: Text("Sent, not confirmed", comment: "Under a message that went out with no answer from the hub yet.")
            }
        guard pending.attachmentCount > 0 else { return words }
        return Text(
            "\(words) · ^[\(pending.attachmentCount) attachment](inflect: true)",
            comment: "Under a waiting message: its state, then how many attachments it carries.")
    }
}

/// How many queued messages wait beyond the ones shown.
struct MoreQueuedLine: View {
    let count: Int

    var body: some View {
        Text("^[\(count) more message](inflect: true) queued", comment: "Under the waiting messages: how many more are queued.")
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("transcript.moreQueued")
    }
}

/// The person's shared note as it reached the agent. Never a bubble: the
/// note is something they keep, not something they said.
struct NoteLine: View {
    let text: String

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            if text.isEmpty {
                Text("You cleared your note", comment: "Transcript caption: the person emptied their shared note.")
            } else {
                Text("You changed your note", comment: "Transcript caption: the person edited their shared note.")
                SessionMarkdownText(text, style: .caption)
                    .foregroundStyle(Theme.inkSecondary)
                    .lineLimit(4)
            }
        }
        .textStyle(.caption)
        .foregroundStyle(Theme.inkTertiary)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.note")
    }
}

extension View {
    /// The fill identifies a message the thread has recorded as delivered.
    func deliveredMessageBubble() -> some View {
        foregroundStyle(Theme.onFill)
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
            .background(Theme.accentFill, in: RoundedRectangle(cornerRadius: Radius.bubble, style: .continuous))
    }

    /// Copy and Share for a message, on touch and hold. Select text… shows
    /// the words as the row draws them: `text` read as inline Markdown, or
    /// `text` itself when the row draws it verbatim.
    func messageMenu(text: String, drawnVerbatim: Bool = false, fork: (() -> Void)? = nil) -> some View {
        contextMenu {
            MessageQuoteMenu(
                passage: { text }, source: { drawnVerbatim ? text : String(MarkdownLinks.inline(text).characters) })
            Button {
                UIPasteboard.general.string = text
            } label: {
                Label {
                    Text("Copy", comment: "Context menu on a message: copies its text.")
                } icon: {
                    Image(systemName: "square.on.square")
                }
            }
            .accessibilityIdentifier("transcript.menu.copy")
            ShareLink(item: text) {
                Label {
                    Text("Share", comment: "Context menu on a message: shares its text.")
                } icon: {
                    Image(systemName: "square.and.arrow.up")
                }
            }
            .accessibilityIdentifier("transcript.menu.share")
            if let fork {
                Button(action: fork) { Label("Fork and edit message", systemImage: "arrow.triangle.branch") }
                    .accessibilityIdentifier("transcript.menu.fork")
            }
        }
    }
}
