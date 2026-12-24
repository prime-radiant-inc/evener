import EvenerCore
import Foundation

/// A message that waits above the composer, by `WaitingMessages`' rules: the
/// queue's rows and this phone's uncertain ones, then what a Stop held, then
/// what the hub refused.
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
    let error: String?
    let text: String
    let images: [String]
    let mutation: String?
    /// The buttons the row offers. Edit is off while a question or an
    /// approval waits, where the draft could not be shown.
    let controls: [Control]

    static func messages(of scope: SessionScope) -> [Waiting] {
        guard Dock(scope).isShown else { return [] }
        let composer = scope.composer
        let edit: [Control] = scope.awaitsQuestionOrApproval ? [] : [.edit]
        return scope.transcript.pending.inDock.map { row in
            let allowed = composer.actions(for: row)
            var isLocal = false
            if case .pending = row.origin { isLocal = true }
            return Waiting(row, controls: (allowed.contains(.steerNow) ? [row.state == .held ? .send : .steer] : [])
                + (allowed.contains(.edit) ? edit : [])
                + (allowed.contains(.remove) ? [isLocal ? .discard : .remove] : []))
        }
        + composer.heldByStop.map { record in
            Waiting("held", record, .held(record), state: "held", controls: composer.canSendHeld(record) ? [.send, .discard] : [.discard])
        }
        + composer.refused.map { record in
            Waiting("refused", record, .refused(record),
                    state: record.settleRefusal != nil ? "failed" : record.state == .accepted ? "uncertain"
                        : record.recoveryKind == .orphaned ? "orphaned" : "failed",
                    controls: (record.canRestoreDraft ? edit : []) + [.discard])
        }
    }

    init(_ row: PendingRow, controls: [Control] = []) {
        key = row.id
        source = .row(row)
        state = "\(row.state)"
        error = nil
        text = row.text
        images = row.attachmentItems.filter { $0.type == "image" }.map { item in
            item.metadata["sha"].map { String($0.prefix(16)) } ?? (item.data.isEmpty ? item.url : digest(item.data))
        }
        mutation = row.clientMutationId
        self.controls = controls
    }

    private init(_ kind: String, _ record: MutationRecord, _ source: Source, state: String, controls: [Control]) {
        key = "\(kind):\(record.clientMutationId)"
        self.source = source
        self.state = state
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
            ("state", .string(state)),
        ]
        if let error, !error.isEmpty { members.append(("error", .string(error))) }
        if let mutation { members.append(("mutation", .string(mutation))) }
        members.append(("controls", .array(controls.map { .string($0.rawValue) })))
        return .object(members)
    }
}
