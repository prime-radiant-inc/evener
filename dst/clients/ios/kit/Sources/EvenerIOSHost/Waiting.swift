import AppWireTypes
import EvenerCore
import Foundation

/// A message that waits above the composer, by `WaitingMessages`' rules: the
/// queue's rows and this phone's uncertain ones, then what a Stop held, then
/// what the hub refused. Or one the transcript shows on its way.
@MainActor
struct Waiting {
    enum Source {
        case row(PendingRow)
        case held(MutationRecord)
        case refused(MutationRecord)
    }

    /// Named by what the row's buttons say.
    enum Control: String {
        case steer = "Steer now"
        case send = "Send now"
        case edit = "Edit"
        case remove = "Remove"
        case discard = "Discard"
    }

    let key: String
    let source: Source
    let state: String
    /// The words under the message.
    let caption: String
    let error: String?
    let text: String
    var images: [String]
    let mutation: String?
    /// The buttons the row offers. Edit is off while a question or an
    /// approval waits, where the draft could not be shown.
    let controls: [Control]
    /// The dock only counts it, with the others behind its first cards.
    var offScreen = false

    static func messages(of scope: SessionScope) -> [Waiting] {
        guard Dock(scope).isShown else { return [] }
        let composer = scope.composer
        let edit: [Control] = scope.awaitsQuestionOrApproval ? [] : [.edit]
        return scope.transcript.pending.inDock.map { row in
            let allowed = composer.actions(for: row)
            var isLocal = false
            if case .pending = row.origin { isLocal = true }
            return Waiting(row, caption: row.awaitsHistory ? DockWords.awaitingHistory : DockWords.waiting(row.state), controls: (allowed.contains(.steerNow) ? [row.state == .held ? .send : .steer] : [])
                + (allowed.contains(.edit) ? edit : [])
                + (allowed.contains(.remove) ? [isLocal ? .discard : .remove] : []))
        }
        + composer.heldByStop.map { record in
            let canSend = composer.canSendHeld(record)
            return Waiting("held", record, .held(record), state: "held", caption: DockWords.heldByStop(canSend: canSend),
                           controls: canSend ? [.send, .discard] : [.discard])
        }
        + composer.refused.map { record in
            Waiting("refused", record, .refused(record),
                    state: record.settleRefusal != nil ? "failed" : record.state == .accepted ? "uncertain"
                        : record.recoveryKind == .orphaned ? "orphaned" : "failed",
                    caption: DockWords.refused(record),
                    controls: (record.canRestoreDraft ? edit : []) + [.discard])
        }
    }

    /// The rows of the bubbles in the transcript.
    static func bubbles(of scope: SessionScope) -> [PendingRow] {
        let presentation = scope.presentation
        return presentation.isReady
            ? presentation.blocks.compactMap { block -> PendingRow? in
                if case .pending(let row) = block.content { row } else { nil }
            }
            : scope.transcript.pending.inTranscript(dockShowsWaiting: scope.transcript.dockShowsWaiting).shown
    }

    /// The bubble in the transcript, with the images under it. Touch and hold
    /// offers Discard for what only this phone holds.
    init(bubble row: PendingRow, of scope: SessionScope, images: [String] = []) {
        var isLocal = false
        if case .pending = row.origin { isLocal = true }
        let canDiscard = isLocal && scope.composer.actions(for: row).contains(.remove)
        self.init(row, caption: BubbleWords.state(row), controls: canDiscard ? [.discard] : [])
        self.images = images
    }

    /// The queued messages without a row of their own: `PendingRows` shows the
    /// first ones and counts the rest. Each row here is the projection's own,
    /// made of the queue's one entry, or of one message of this phone that the
    /// queue does not list yet.
    static func folded(of scope: SessionScope) -> [Waiting] {
        let pending = scope.transcript.pending
        guard pending.moreQueued > 0, let model = scope.thread.model, let queue = model.queue else { return [] }
        let shown = Set(pending.shown.map(\.id))
        let local = scope.composer.pendingInputs
        var rows: [PendingRow] = []
        for index in 0..<min(max(queue.depth, 0), queue.ids.count) {
            func entry<T>(_ list: [T]) -> [T] { list.indices.contains(index) ? [list[index]] : [] }
            var one = queue
            one.depth = 1
            one.ids = entry(queue.ids)
            one.clientMutationIds = entry(queue.clientMutationIds)
            one.texts = entry(queue.texts)
            one.preview = entry(queue.preview)
            one.imageCounts = entry(queue.imageCounts)
            one.fileCounts = entry(queue.fileCounts)
            rows += PendingRows(queue: one, statusType: model.status.type, pending: local, projected: model.pendingMutations)
                .shown.filter { if case .queue = $0.origin { true } else { false } }
        }
        rows += local.filter { $0.delivery == .queued && !queue.clientMutationIds.contains($0.id) }.flatMap { input in
            PendingRows(queue: QueueState(depth: queue.depth > 0 ? 1 : 0), statusType: model.status.type, pending: [input])
                .shown.filter { $0.clientMutationId == input.id }
        }
        return rows.filter { !shown.contains($0.id) }.prefix(pending.moreQueued).map { row in
            var waiting = Waiting(row, caption: DockWords.moreQueued(pending.moreQueued), controls: [])
            waiting.offScreen = true
            return waiting
        }
    }

    private init(_ row: PendingRow, caption: String, controls: [Control]) {
        key = row.id
        source = .row(row)
        state = "\(row.state)"
        self.caption = caption
        error = nil
        text = row.text
        images = row.attachmentItems.filter { $0.type == "image" }.map { item in
            item.metadata["sha"].map { String($0.prefix(16)) } ?? (item.data.isEmpty ? item.url : digest(item.data))
        }
        mutation = row.clientMutationId
        self.controls = controls
    }

    private init(_ kind: String, _ record: MutationRecord, _ source: Source, state: String, caption: String, controls: [Control]) {
        key = "\(kind):\(record.clientMutationId)"
        self.source = source
        self.state = state
        self.caption = caption
        error = record.settleRefusal.map { "\($0)" } ?? record.recoveryReason
        if case .clear = record.payload {
            text = "Clear context"
        } else if let words = record.composerText, !words.isEmpty {
            text = words
        } else {
            text = record.inputPreview
        }
        images = (record.displayInput ?? []).filter { $0.type == "image" }.map { digest($0.data) }
        mutation = record.clientMutationId
        self.controls = controls
    }

    var json: JSON {
        var members: [(String, JSON)] = [
            ("key", .string(key)), ("text", .string(text)), ("images", .array(images.map(JSON.string))),
            ("state", .string(state)), ("caption", .string(caption)),
        ]
        if let error, !error.isEmpty { members.append(("error", .string(error))) }
        if let mutation { members.append(("mutation", .string(mutation))) }
        members.append(("controls", .array(controls.map { .string($0.rawValue) })))
        if offScreen { members.append(("offScreen", true)) }
        return .object(members)
    }
}

// The app's words live in its SwiftUI views, which Linux cannot build. These
// are copies of them.

/// `PendingBubble`'s words.
private enum BubbleWords {
    static func state(_ row: PendingRow) -> String {
        let words =
            switch row.state {
            case .sending: "Sending"
            case .queued: "Queued"
            case .nextTurn: "Delivers with the next turn"
            case .held: "Queued · sends with the next turn"
            case .uncertain: "Sent, not confirmed"
            case .ended: "Did not run"
            }
        let count = row.attachmentCount
        return count > 0 ? "\(words) · \(count) \(count == 1 ? "attachment" : "attachments")" : words
    }
}

/// `WaitingRow`'s and `WaitingMessages`' words, with `ComposerWords`' reasons.
private enum DockWords {
    static let awaitingHistory = "Conversation couldn’t load"

    static func waiting(_ state: PendingRow.State) -> String {
        switch state {
        case .queued, .sending, .nextTurn, .ended: "Queued · sends when this turn ends"
        case .held: "Held · you stopped this turn"
        case .uncertain: "Sent · not confirmed yet"
        }
    }

    static func heldByStop(canSend: Bool) -> String {
        canSend ? "Not sent · you stopped the turn first" : "Not sent · the queue has changed, so this can't go as it was"
    }

    static func refused(_ record: MutationRecord) -> String {
        switch record.settleRefusal {
        case .instanceChanged: return "Not sent · the session restarted since this iPhone last read it"
        case .notAccepted(let reason): return blocked(reason)
        case .unsupported(let input): return unsupported(input)
        case nil: break
        }
        if record.state == .accepted { return waiting(.uncertain) }
        if record.recoveryKind == .orphaned { return "Couldn't send · the session is gone" }
        if let reason = record.recoveryReason, !reason.isEmpty { return "Couldn't send · \(reason)" }
        return "Couldn't send"
    }

    static func moreQueued(_ count: Int) -> String { "\(count) more \(count == 1 ? "message" : "messages") queued" }

    private static func blocked(_ reason: SendQueueReason) -> String {
        switch reason {
        case .restartRequired: "This session needs a restart before it can take a message"
        case .recoveryFenced: "This session is recovering and can't take a message yet"
        case .pendingSendInFlight: "Your last message is still on its way"
        case .queueUnavailable: "This session can't queue a message while it works"
        case .offlineNoQueue: "Couldn't reach the hub, and this session can't hold a message until it is back"
        case .awaitingRead: "Still loading this session"
        case .sendUnavailable, .noAction, .plainSend, .shutDownSend, .resumeFolded, .recoverySend, .queue, .resume:
            "This session can't take a message right now"
        }
    }

    private static func unsupported(_ input: ComposerActions.UnsupportedInput) -> String {
        switch input {
        case .file: "This session can’t receive files. Remove the file to send the rest."
        case .attachments: "This harness accepts only text. Remove the attachments to send the rest."
        case .skill: "This session can’t use the selected skill. Remove it to send the rest."
        case .command: "This session can’t run the selected command. Remove it to send the rest."
        }
    }
}
