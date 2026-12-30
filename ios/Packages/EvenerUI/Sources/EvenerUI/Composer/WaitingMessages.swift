import EvenerCore
import EvenerDesign
import SwiftUI

/// The person's messages that have not reached the agent and can still be
/// acted on: queued behind the turn, held by a Stop, of unknown delivery,
/// waiting for a history the hub could not read, or refused by the hub. A
/// message simply on its way is the transcript's to show; it has nothing to
/// decide.
struct WaitingMessages: View {
    let scope: SessionScope
    let revealDraft: () -> Void

    static func hasEntries(in scope: SessionScope) -> Bool {
        !scope.transcript.pending.inDock.isEmpty
            || !scope.composer.heldByStop.isEmpty || !scope.composer.refused.isEmpty
    }

    /// The row an action is running for. One action runs at a time, so a
    /// second press cannot act on a queue the first is still changing.
    @State private var busy: String?
    /// What an action could not do, by row.
    @State private var problems: [String: WaitingProblem] = [:]
    @State private var queueProblem: WaitingProblem?

    @Environment(\.canRevealDraft) private var canRevealDraft

    var body: some View {
        let entries = entries
        if !entries.isEmpty {
            VStack(alignment: .leading, spacing: ConversationDock.gap) {
                ForEach(entries) { entry in
                    VStack(alignment: .leading, spacing: 0) {
                        // On the oldest card, where a list too tall for the
                        // dock still shows it.
                        if entry.id == entries.first?.id, !canRevealDraft,
                            entries.contains(where: { $0.actions.contains(.edit) })
                        {
                            Text("Editing waits until you’ve answered.", comment: "Above the waiting messages, whose Edit is off while a question or approval waits.")
                                .textStyle(.caption)
                                .foregroundStyle(Theme.inkSecondary)
                                .padding([.horizontal, .top], 16)
                                .accessibilityIdentifier("dock.waiting.editWaits")
                        }
                        WaitingRow(
                            entry: entry, problem: problems[entry.id], disabled: busy != nil,
                            model: scope.thread.model,
                            perform: { perform($0, on: entry) })
                    }
                    .dockCardSurface()
                }
                queueRow(entries)
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("dock.waiting")
        }
    }

    /// What stands for the whole queue, under its last card: steering all of
    /// it, and how many messages have no card.
    @ViewBuilder private func queueRow(_ entries: [WaitingEntry]) -> some View {
        // One message with its own Steer now needs no second way to say it.
        let queue =
            entries.count != 1 || entries[0].actions.first != .steerNow ? scope.composer.queuedSteer : nil
        if queue != nil || moreQueued > 0 {
            VStack(alignment: .leading, spacing: 0) {
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 8) {
                        if let queue { steerAll(queue) }
                        Spacer(minLength: 0)
                        moreLine
                    }
                    VStack(alignment: .leading, spacing: 0) {
                        if let queue { steerAll(queue) }
                        moreLine
                    }
                }
                if queue != nil, let queueProblem { queueProblem.words.padding(.bottom, 10) }
            }
            .padding(.horizontal, 16)
            .dockCardSurface()
        }
    }

    private func steerAll(_ queue: ComposerStore.QueuedSteer) -> some View {
        Button {
            do {
                try scope.composer.steerQueued(queue)
                queueProblem = nil
            } catch WaitingMessageError.unavailable {
                queueProblem = nil
            } catch {
                queueProblem = .notSaved
            }
        } label: {
            Label {
                if queue.parked { Text("Send all queued messages now") }
                else { Text("Steer with all queued messages") }
            } icon: {
                Image(systemName: "arrow.turn.up.right")
            }
            .frame(minHeight: Metrics.minimumTarget, alignment: .leading)
        }
        .disabled(busy != nil)
        .accessibilityIdentifier("dock.waiting.steerAll")
    }

    @ViewBuilder private var moreLine: some View {
        if moreQueued > 0 {
            Text(
                "^[\(moreQueued) more message](inflect: true) queued",
                comment: "Under the queued messages shown: how many more wait in the queue.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
                .frame(minHeight: Metrics.minimumTarget)
        }
    }

    private var moreQueued: Int { scope.transcript.pending.moreInDock }

    /// Queue rows and this phone's uncertain ones, then what a Stop held,
    /// then what the hub refused: the order they will be dealt with.
    private var entries: [WaitingEntry] {
        let composer = scope.composer
        var entries: [WaitingEntry] = []
        for row in scope.transcript.pending.inDock {
            entries.append(WaitingEntry(row: row, actions: composer.actions(for: row)))
        }
        for record in composer.heldByStop {
            entries.append(WaitingEntry(held: record, canSend: composer.canSendHeld(record)))
        }
        for record in composer.refused {
            entries.append(WaitingEntry(refused: record))
        }
        return entries
    }

    private func perform(_ action: WaitingEntry.Action, on entry: WaitingEntry) {
        guard busy == nil else { return }
        problems[entry.id] = nil
        let composer = scope.composer
        busy = entry.id
        Task {
            defer { busy = nil }
            do {
                switch (entry.source, action) {
                case (.row(let row), .steerNow): try composer.steerNow(row)
                case (.row(let row), .edit):
                    try await composer.edit(row)
                    revealDraft()
                case (.row(let row), .remove): try await composer.remove(row)
                case (.held(let id), .steerNow): try composer.sendHeld(id)
                case (.held(let id), .remove): try composer.discardHeld(id)
                case (.refused(let id), .edit):
                    try composer.restoreRefused(id)
                    revealDraft()
                case (.refused(let id), .remove): try composer.discardRefused(id)
                case (.refused(let id), .steerNow): try composer.sendUnansweredClear(id)
                case (.held, .edit): break
                }
            } catch WaitingMessageError.movedButStillQueued {
                problems[entry.id] = .movedButStillQueued
                revealDraft()
            } catch WaitingMessageError.notRemoved {
                problems[entry.id] = .notRemoved
            } catch WaitingMessageError.unavailable {
                // The message moved on before the press landed; its row
                // already shows where it is now.
            } catch {
                problems[entry.id] = .notSaved
            }
        }
    }
}

/// What an action on a waiting message could not do.
enum WaitingProblem: Hashable {
    case notRemoved
    case movedButStillQueued
    /// The phone could not write the change down.
    case notSaved

    var words: Text {
        switch self {
        case .notRemoved:
            Text("Couldn't take this out of the queue", comment: "Under a queued message: removing it failed.")
        case .movedButStillQueued:
            Text(
                "Moved to your message. It may still be queued as well.",
                comment: "Under a queued message: its text was put back in the composer, but removing it from the queue failed.")
        case .notSaved:
            Text("Couldn't save that on this iPhone", comment: "Under a waiting message: the change could not be stored.")
        }
    }
}

/// One waiting message as the dock shows it.
struct WaitingEntry: Identifiable, Hashable {
    enum Source: Hashable {
        case row(PendingRow)
        case held(clientMutationId: String)
        case refused(clientMutationId: String)
    }

    enum State: Hashable {
        case queued
        /// In the queue of a session at rest: it goes with the next turn. Whether
        /// a Stop left it there is not known here.
        case parked
        /// It went out and no read could confirm what became of it.
        case uncertain
        /// It never left the phone: the hub could not read the conversation.
        case awaitingHistory
        /// It never left the phone: a Stop came first.
        case heldByStop(canSend: Bool)
        case refused(reason: String?, sessionGone: Bool)
        /// It never left the phone: the read that would have sent it found
        /// the session could not take it.
        case notSent(SettleRefusal)
    }

    enum Action: Hashable {
        /// Steer now, or Send now for what is held or got no answer.
        case steerNow
        case edit
        /// Remove, or Discard for a message that is this phone's alone.
        case remove
    }

    var id: String
    var source: Source
    var state: State
    var text: String
    var attachmentCount: Int
    /// In the order the row offers them; the first is the row's own button.
    var actions: [Action]

    init(row: PendingRow, actions allowed: Set<WaitingMessageAction>) {
        id = row.id
        source = .row(row)
        state =
            switch row.state {
            case _ where row.awaitsHistory: .awaitingHistory
            case .queued, .sending, .nextTurn: .queued
            case .held: .parked
            case .uncertain: .uncertain
            }
        text = row.text
        attachmentCount = row.attachmentCount
        var actions: [Action] = []
        if allowed.contains(.steerNow) { actions.append(.steerNow) }
        if allowed.contains(.edit) { actions.append(.edit) }
        if allowed.contains(.remove) { actions.append(.remove) }
        self.actions = actions
    }

    init(held record: MutationRecord, canSend: Bool) {
        id = "held:\(record.clientMutationId)"
        source = .held(clientMutationId: record.clientMutationId)
        state = .heldByStop(canSend: canSend)
        text = Self.text(of: record)
        attachmentCount = record.attachments.count
        actions = canSend ? [.steerNow, .remove] : [.remove]
    }

    init(refused record: MutationRecord) {
        id = "refused:\(record.clientMutationId)"
        source = .refused(clientMutationId: record.clientMutationId)
        if let refusal = record.settleRefusal {
            state = .notSent(refusal)
        } else if record.state == .accepted || record.isUnansweredClear {
            state = .uncertain
        } else {
            state = .refused(reason: record.recoveryReason, sessionGone: record.recoveryKind == .orphaned)
        }
        text = Self.text(of: record)
        attachmentCount = record.attachments.count
        actions = record.isUnansweredClear ? [.steerNow, .remove] : record.canRestoreDraft ? [.edit, .remove] : [.remove]
    }

    /// The message as the person wrote it; a steer of queued messages shows
    /// the words it steers with.
    private static func text(of record: MutationRecord) -> String {
        if case .clear = record.payload { return String(localized: "Clear context") }
        if let text = record.composerText, !text.isEmpty { return text }
        return record.inputPreview
    }

    /// Whether the message lives only on this phone, so taking it away
    /// discards it rather than removing it from the hub's queue.
    var isLocal: Bool {
        switch source {
        case .row(let row):
            if case .pending = row.origin { return true }
            return false
        case .held, .refused:
            return true
        }
    }

    /// Whether the first action sends a held message rather than steering
    /// a queued one.
    var sendsNow: Bool {
        if case .refused = source { return actions.contains(.steerNow) }
        return switch state {
        case .parked, .heldByStop: true
        case .queued, .uncertain, .awaitingHistory, .refused, .notSent: false
        }
    }
}

private struct WaitingRow: View {
    let entry: WaitingEntry
    let problem: WaitingProblem?
    let disabled: Bool
    let model: ThreadModel?
    let perform: (WaitingEntry.Action) -> Void

    @Environment(\.canRevealDraft) private var canRevealDraft
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if case .row(let row) = entry.source, let ref = row.managerRef {
                ManagerSenderLink(ref: ref)
            }
            message
            buttons
        }
        .padding(16)
        .disabled(disabled)
    }

    private var message: some View {
        VStack(alignment: .leading, spacing: 8) {
            if case .row(let row) = entry.source, row.attachmentCount > 0 {
                if !entry.text.isEmpty { messageText.textStyle(.message).lineLimit(typeSize.isAccessibilitySize ? 4 : 2) }
                PendingAttachmentLabels(items: row.attachmentItems, count: row.attachmentCount, model: model)
            } else {
                messageText
                    .textStyle(.message)
                    .foregroundStyle(Theme.ink)
                    .lineLimit(typeSize.isAccessibilitySize ? 4 : 2)
            }
            stateWords
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
            problem?.words
                .textStyle(.caption)
                .foregroundStyle(Theme.ink)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("dock.waiting.row")
    }

    private var messageText: Text {
        if !entry.text.isEmpty { return Text(verbatim: entry.text) }
        if entry.attachmentCount > 0 {
            return Text(
                "^[\(entry.attachmentCount) attachment](inflect: true)",
                comment: "A waiting message that has no text, only attachments.")
        }
        return Text("Message", comment: "A waiting message whose text the hub did not send.")
    }

    private var stateWords: Text {
        switch entry.state {
        case .queued:
            Text("Queued · sends when this turn ends", comment: "Under a queued message.")
        case .parked:
            Text("Queued · sends with the next turn", comment: "Under a queued message while the session rests.")
        case .uncertain:
            Text("Sent · not confirmed yet", comment: "Under a message that went out with no answer back.")
        case .awaitingHistory:
            Text("Conversation couldn’t load")
        case .heldByStop(let canSend):
            if canSend {
                Text("Not sent · you stopped the turn first", comment: "Under a message a Stop held before it left the phone.")
            } else {
                Text(
                    "Not sent · the queue has changed, so this can't go as it was",
                    comment: "Under a held steer whose queued messages have since changed.")
            }
        case .refused(let reason, let sessionGone):
            if sessionGone {
                Text("Couldn't send · the session is gone", comment: "Under a message whose session no longer exists.")
            } else if let reason, !reason.isEmpty {
                Text("Couldn't send · \(reason)", comment: "Under a message the hub refused. The placeholder is the hub's reason.")
            } else {
                Text("Couldn't send", comment: "Under a message the hub refused without a reason.")
            }
        case .notSent(.instanceChanged):
            Text(
                "Not sent · the session restarted or its context was cleared",
                comment: "Under a message whose conversation a restart or a Clear has since replaced; it never left the phone.")
        case .notSent(.notAccepted(let reason)):
            Text(ComposerWords.blocked(reason))
        case .notSent(.unsupported(let input)):
            Text(ComposerWords.unsupported(input))
        }
    }

    @ViewBuilder private var buttons: some View {
        if let first = entry.actions.first {
            HStack(spacing: 0) {
                Spacer(minLength: 0)
                Button {
                    perform(first)
                } label: {
                    title(of: first)
                }
                .buttonStyle(.quiet)
                .disabled(first == .edit && !canRevealDraft)
                .accessibilityIdentifier(identifier(of: first))
                if entry.actions.count > 1 {
                    Menu {
                        ForEach(entry.actions, id: \.self) { action in
                            Button {
                                perform(action)
                            } label: {
                                Label {
                                    title(of: action)
                                } icon: {
                                    Image(systemName: symbol(of: action))
                                }
                            }
                            .disabled(action == .edit && !canRevealDraft)
                            .accessibilityIdentifier(identifier(of: action))
                        }
                    } label: {
                        Label {
                            Text("More", comment: "Button that opens the other actions for a waiting message.")
                        } icon: {
                            Image(systemName: "ellipsis")
                        }
                        .labelStyle(.iconOnly)
                        .font(.system(.body, design: .default, weight: .semibold))
                        .foregroundStyle(Theme.ink)
                        .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                        .contentShape(Rectangle())
                    }
                    .accessibilityIdentifier("dock.waiting.more")
                }
            }
        }
    }

    private func title(of action: WaitingEntry.Action) -> Text {
        switch action {
        case .steerNow:
            entry.sendsNow
                ? Text("Send now", comment: "Action on a held message: send it now.")
                : Text("Steer now", comment: "Action on a queued message: steer the running work with it now.")
        case .edit:
            Text("Edit", comment: "Action on a waiting message: bring its text back into the composer.")
        case .remove:
            entry.isLocal
                ? Text("Discard", comment: "Action on a message that only this phone holds: drop it.")
                : Text("Remove", comment: "Action on a queued message: take it out of the queue.")
        }
    }

    private func symbol(of action: WaitingEntry.Action) -> String {
        switch action {
        case .steerNow: entry.sendsNow ? "arrow.up" : "arrow.turn.up.right"
        case .edit: "pencil"
        case .remove: "trash"
        }
    }

    private func identifier(of action: WaitingEntry.Action) -> String {
        switch action {
        case .steerNow: entry.sendsNow ? "dock.waiting.sendNow" : "dock.waiting.steerNow"
        case .edit: "dock.waiting.edit"
        case .remove: entry.isLocal ? "dock.waiting.discard" : "dock.waiting.remove"
        }
    }
}
