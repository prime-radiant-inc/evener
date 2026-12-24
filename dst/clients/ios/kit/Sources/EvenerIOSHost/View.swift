import AppWire
import AppWireTypes
import CryptoKit
import EvenerCore
import Foundation

// What is on screen, read from the values the app's views draw: the Board's
// bands, `TranscriptPresentation.blocks`, the waiting messages and the dock.

extension Phone {
    func view() -> JSON {
        let hub = app.hub
        var view: [(String, JSON)] = [
            ("connected", .bool(hub?.session.isReady == true)),
            ("phase", .string(phase)),
            ("sessions", .array(hub.map(sessions) ?? [])),
        ]
        view.append(("open", screen.conversation.map(open) ?? .null))
        // A closed form that holds a message shows it again when it opens.
        if let launch = hub?.launch {
            let onScreen = app.router.sheet == .newSession
            if onScreen || !launch.prompt.isEmpty || !launch.stagedAttachments.isEmpty {
                view.append(("starting", form(launch, onScreen: onScreen)))
            }
        }
        if !starts.isEmpty { view.append(("starts", .object(starts.map { ($0.slot, $0.result) }))) }
        return .object(view)
    }

    private var phase: String {
        guard let hub = app.hub else { return app.hubs.phase == .loading ? "loading" : "unpaired" }
        switch hub.reach {
        case .connected: return "live"
        case .connecting, .unreachable: return "reconnecting"
        case .paused: return "paused"
        case .credentialRefused: return "unauthorized"
        case .appNeedsUpdate, .hubNeedsUpdate: return "incompatible"
        }
    }

    private func sessions(of hub: HubScope) -> [JSON] {
        let bands = hub.board.bands
        return (bands.needsYou + bands.working + bands.waiting + bands.idle).map { row in
            [
                "ref": .string(row.ref), "title": .string(row.title), "status": .string(row.summary.state),
                "needsYou": .bool(row.band == .needsYou), "band": .string(row.band.map { "\($0)" } ?? ""),
            ]
        }
    }

    // MARK: The open session

    private func open(_ scope: SessionScope) -> JSON {
        let presentation = scope.presentation
        let composer = scope.composer
        let dock = Dock(scope)
        let actions = composer.actions
        let model = scope.thread.model
        let sending = presentation.isReady
            ? presentation.blocks.compactMap { block -> PendingRow? in
                if case .pending(let row) = block.content { row } else { nil }
            }
            : scope.transcript.pending.inTranscript(dockShowsWaiting: scope.transcript.dockShowsWaiting).shown
        let pending = sending.map(Waiting.init(sending:)) + Waiting.messages(of: scope) + Waiting.folded(of: scope)
        return [
            "ref": .string(scope.ref),
            "title": .string(scope.title),
            "status": .string(model?.status.type ?? ""),
            "loading": .bool(!presentation.isReady),
            "error": .optional(scope.thread.readFailure.map { $0.errorInfo ?? ($0.permanent ? "permanent" : "read failed") }),
            "saved": .bool(scope.transcript.showingSavedHistory),
            "rows": .array(rows(of: scope)),
            "pending": .array(pending.map(\.json)),
            "moreQueued": .int(scope.transcript.pending.moreQueued),
            "questions": .array(questions(of: scope)),
            "draft": [
                "text": .string(composer.draft.text),
                "images": .array(composer.draft.attachments.map { .string(digest($0.data)) }),
            ],
            "canSend": .bool(dock.showsComposer && actions.primary == .send && actions.send.isAvailable
                && composer.readIssue == nil && !scope.runningComposerCommand),
            "canSteer": .bool(dock.showsComposer && actions.primary == .send && actions.steer.isAvailable),
            "canStop": .bool(dock.showsStop),
            "hasOlder": .bool(model.map { $0.olderFrontier != .none } ?? scope.transcript.savedHistoryHasEarlierTurns),
        ]
    }

    /// What asks for a decision, in the driver's one shape: a batch of
    /// questions with the labels of their options.
    private func questions(of scope: SessionScope) -> [JSON] {
        func batch(_ id: String, _ kind: String, busy: Bool, _ questions: [JSON]) -> JSON {
            ["batch": .string(id), "kind": .string(kind), "sending": .bool(busy), "questions": .array(questions)]
        }
        if let request = scope.approvals.pending.first {
            return [batch(request.escalationId, "approval", busy: scope.approvals.inFlight != nil, [[
                "key": "approval", "header": "", "question": .string(request.tool), "options": ["Approve", "Deny"],
            ]])]
        }
        let permissions = scope.acpPermissions.pending.map { request in
            batch(request.requestId, "permission", busy: scope.acpPermissions.inFlight != nil, [[
                "key": .string(request.requestId), "header": "", "question": .string(request.title),
                "options": .array(request.options.map { .string($0.name) }),
            ]])
        }
        return permissions + scope.questions.batches.map { asked in
            batch(asked.id, "question", busy: asked.sending, asked.questions.map { question in
                [
                    "key": .string(questionKey(question)), "header": .optional(question.header),
                    "question": .string(question.question),
                    "options": .array(question.options.map { .string($0.label) }),
                ]
            })
        }
    }

    // MARK: The transcript

    /// One entry for each message, call or notice the transcript draws. A
    /// reply's blocks are one entry; images stand with the row they came
    /// from; clocks, turn numbers and the unread divider are left out.
    private func rows(of scope: SessionScope) -> [JSON] {
        let presentation = scope.presentation
        guard presentation.isReady else { return [] }
        let mutations = MutationIndex(scope.thread.model)
        let sources = Dictionary(
            scope.transcript.rows.map { ($0.key, $0) }, uniquingKeysWith: { first, _ in first })
        var rows: [Shown] = []
        for block in presentation.blocks {
            switch block.content {
            case .prose(let reply):
                if let last = rows.last, last.kind == "assistant", last.key == block.rowKey { continue }
                var streaming = false
                if case .assistant(let message)? = block.rowKey.flatMap({ sources[$0] })?.content {
                    streaming = message.streaming
                }
                rows.append(Shown(
                    key: block.rowKey ?? block.id, kind: "assistant", text: reply.reply.source,
                    status: streaming ? "inProgress" : "completed"))
            case .row(let row, let isOpen):
                if case .attachments(let attachments) = row.content {
                    let images = attachments.images.map { shaOfSource($0.image.src) }
                    if let index = rows.lastIndex(where: { $0.source != nil && $0.source == attachments.sourceTranscriptKey }) {
                        rows[index].images += images
                    } else {
                        let user = attachments.sourceTranscriptKey.map(mutations.isUserMessage) ?? false
                        rows.append(Shown(
                            key: row.key, kind: user ? "user" : "tool", images: images, status: "completed",
                            mutation: attachments.sourceTranscriptKey.flatMap(mutations.id)))
                    }
                } else if let shown = shown(row, isOpen: isOpen, mutations) {
                    rows.append(shown)
                }
            case .step(let row, let isOpen):
                if let shown = shown(row, isOpen: isOpen, mutations) { rows.append(shown) }
            case .actionGroup(let tally, let isOpen):
                rows.append(Shown(
                    key: block.id, kind: "tool", text: "\(tally.count) actions",
                    status: tally.isRunning ? "inProgress" : tally.failed > 0 ? "failed" : "completed",
                    collapsed: isOpen ? nil : tally.count))
            case .warning(let warning, _):
                rows.append(Shown(key: block.id, kind: "system", text: warning.text, status: "warning"))
            case .seenDivider, .pending, .moreQueued:
                continue
            }
        }
        return rows.map(\.json)
    }

    private struct Shown {
        var key: String
        var kind: String
        var text = ""
        var images: [String] = []
        var status: String
        var mutation: String?
        var source: String?
        var collapsed: Int?
        var turn: String?
        /// Whether a row that folds is open.
        var isOpen: Bool?
        var tool: String?
        var call: String?
        var output: String?
        var error: String?

        var json: JSON {
            var members: [(String, JSON)] = [
                ("key", .string(key)), ("kind", .string(kind)), ("text", .string(text)),
                ("images", .array(images.map(JSON.string))), ("status", .string(status)), ("pending", false),
            ]
            for (name, value) in [("turn", turn), ("mutation", mutation), ("tool", tool), ("call", call),
                                  ("output", output), ("error", error)] {
                if let value, !value.isEmpty { members.append((name, .string(value))) }
            }
            if let isOpen { members.append(("open", .bool(isOpen))) }
            if let collapsed { members.append(("collapsed", .int(collapsed))) }
            return .object(members)
        }
    }

    private func shown(_ row: TranscriptRow, isOpen: Bool, _ mutations: MutationIndex) -> Shown? {
        var shown = Shown(key: row.key, kind: "system", status: "completed", source: row.transcriptKey, turn: row.turnId)
        switch row.content {
        case .user(let message):
            shown.kind = message.steered ? "steering" : "user"
            shown.text = message.text
            shown.mutation = row.transcriptKey.flatMap(mutations.id) ?? mutations.id(row.id)
        case .note(let text): shown.text = text
        case .assistant(let message):
            shown.kind = "assistant"
            shown.text = message.markdown
            shown.status = message.streaming ? "inProgress" : "completed"
        case .activity(let activity):
            shown.kind = activity.family == .reasoning ? "reasoning" : "tool"
            shown.isOpen = isOpen
            shown.text = activity.family == .reasoning
                ? isOpen ? activity.thought ?? "" : "" : activity.intent ?? activity.toolName ?? activity.item.type
            shown.status = activity.state == .running ? "inProgress" : "\(activity.state)"
            shown.tool = activity.item.toolName
            shown.call = activity.item.callId
            // A closed call shows none of what it returned, and the phone
            // may not have fetched it.
            if isOpen {
                shown.output = activity.item.output
                shown.error = activity.item.error
            }
            // Images an open call shows are its own.
            shown.images = activity.images.map { shaOfSource($0.image.src) }
        case .notice(let notice):
            if notice.origin == .steering { shown.kind = "steering" }
            shown.text = notice.text
        case .failure(let failure):
            shown.kind = "error"
            switch failure.kind {
            case .turn(let error):
                shown.text = error.message
                shown.status = failure.isRetryable ? "retryable" : "failed"
            case .warning: shown.status = "warning"
            case .thought(let text, _, let preview, _):
                shown.kind = "reasoning"
                shown.text = text.isEmpty ? preview ?? "" : text
                shown.status = "failed"
            }
        case .question, .attachments, .run, .time, .metrics: return nil
        }
        return shown
    }

    /// Which message each recorded user item is, by the id its sender gave it.
    @MainActor
    private final class MutationIndex {
        private let turns: [TurnModel]
        private lazy var items: [String: ItemModel] = {
            var items: [String: ItemModel] = [:]
            for turn in turns {
                for item in turn.items where item.type == "userMessage" || item.clientMutationId != nil {
                    if let key = item.transcriptKey { items[key] = item }
                    items[item.id] = item
                }
            }
            return items
        }()

        init(_ model: ThreadModel?) { turns = model?.turns ?? [] }

        func id(_ key: String) -> String? { items[key]?.clientMutationId }
        func isUserMessage(_ key: String) -> Bool { items[key]?.type == "userMessage" }
    }

    // MARK: The New session form

    private func form(_ launch: LaunchStore, onScreen: Bool) -> JSON {
        [
            "onScreen": .bool(onScreen),
            "draft": [
                "text": .string(launch.prompt),
                "images": .array(launch.stagedAttachments.map { .string(digest($0.data)) }),
            ],
            "error": .string(launch.problem.map(problem) ?? ""),
            "cwd": .string(launch.cwd), "model": .optional(launch.model?.qualifiedID),
            "submitting": .bool(launch.submitting), "canStart": .bool(launch.startBlockReason == nil),
        ]
    }

    private func problem(_ problem: LaunchProblem) -> String {
        switch problem {
        case .notStarted(let message, _, _): "not started: \(message)"
        case .uncertain(_, let retrySafe, _, _): retrySafe ? "uncertain, safe to retry" : "uncertain"
        case .earlierUnconfirmed: "earlier start unconfirmed"
        case .createdButDraftKept: "created, draft kept"
        }
    }
}

extension HubSession {
    /// The socket is open and the hub has answered the handshake.
    var isReady: Bool { if case .ready = connectionState { true } else { false } }
}

func questionKey(_ question: AskQuestion) -> String { "\(question.key.call.callId)#\(question.key.index)" }

/// An image's short name: the first 16 digits of its sha256.
func digest(_ data: Data) -> String {
    let hex = Array("0123456789abcdef")
    return SHA256.hash(data: data).prefix(8).map { byte in
        String([hex[Int(byte >> 4)], hex[Int(byte & 15)]])
    }.joined()
}

/// The digest of an image the transcript draws: from its own bytes, or from
/// the hub's address for it, which ends in the hash.
private func shaOfSource(_ source: String) -> String {
    if source.hasPrefix("data:"), let comma = source.firstIndex(of: ","),
       let data = Data(base64Encoded: String(source[source.index(after: comma)...])) {
        return digest(data)
    }
    let last = source.split(separator: "?").first?.split(separator: "/").last.map(String.init) ?? source
    return last.utf8.count == 64 ? String(last.prefix(16)) : source
}
