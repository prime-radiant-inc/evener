import AppWire
import AppWireTypes
import EvenerCore
import Foundation

// What a person can do, through the calls the app's controls make and behind
// the conditions that show, enable and arm them. An action whose control is
// not on offer reports `taken: false` and changes nothing.

private struct Refused: Error {
    let reason: String
    init(_ reason: String) { self.reason = reason }
}

private let taken: JSON = ["taken": true]

extension Phone {
    func perform(_ action: JSON) async -> JSON {
        do {
            guard device.alive, !device.frozen else { throw Refused("the app is not running") }
            switch action["do"]?.string {
            case "start": return try await start(action)
            case "open": return try open(action["session"]?.string ?? "")
            case "leave": return leave()
            case "send": return try await send(action)
            case "draft": return try draft(action)
            case "stop": return try stop()
            case "answer": return try await answer(action["answers"] ?? .null)
            case "edit-pending": return try await waiting(action, [.edit])
            case "remove-pending": return try await waiting(action, [.remove, .discard])
            case "steer-pending", "retry-pending": return try await waiting(action, [.steer, .send])
            case "steer-queue": return try steerQueue()
            case "retry-turn": return try retryTurn()
            case "rename": return try await rename(action["title"]?.string ?? "")
            case "archive": return try await archive(action["session"]?.string ?? "")
            case "clear": return try clear()
            case "load-older": return try loadOlder()
            case "new-session":
                _ = try await openForm()
                return taken
            case "expand": return try expand(action["key"]?.string ?? "")
            case let other: throw Refused("no action \(other ?? "")")
            }
        } catch let refusal as Refused {
            return ["taken": false, "reason": .string(refusal.reason)]
        } catch is Abandoned {
            return ["taken": false, "reason": "abandoned"]
        } catch {
            return ["taken": false, "reason": .string("\(error)")]
        }
    }

    private func onScreen() throws -> SessionScope {
        guard let scope = screen.conversation, app.router.sheet == nil else { throw Refused("no session is open") }
        return scope
    }

    // MARK: Moving about

    private func open(_ ref: String) throws -> JSON {
        guard let hub = app.hub, !ref.isEmpty else { throw Refused("no hub") }
        app.router.dismissSheet()
        let listed = hub.row(for: ref) != nil
        app.router.open(ref)
        return ["taken": true, "listed": .bool(listed)]
    }

    private func leave() -> JSON {
        app.router.dismissSheet()
        app.router.closeConversation()
        return taken
    }

    private func loadOlder() throws -> JSON {
        let scope = try onScreen()
        guard scope.presentation.isReady else { throw Refused("the transcript is not loaded") }
        guard screen.scrollToTop() else { throw Refused("nothing older") }
        return taken
    }

    /// Taps a row that folds, which opens or closes it.
    private func expand(_ key: String) throws -> JSON {
        let presentation = try onScreen().presentation
        guard presentation.isReady, let block = presentation.blocks.first(where: { $0.id == key }) else {
            throw Refused("no such row")
        }
        switch block.content {
        case .row(_, let open), .step(_, let open), .actionGroup(_, let open), .warning(_, let open):
            presentation.toggle(key)
            return ["taken": true, "open": .bool(!open)]
        default: throw Refused("the row does not fold")
        }
    }

    // MARK: Composing

    /// The composer, when its field takes typing.
    private func composer(of scope: SessionScope) throws -> ComposerStore {
        guard Dock(scope).showsComposer else { throw Refused("the composer is not on screen") }
        guard scope.composer.readIssue == nil else { throw Refused("the draft cannot be read") }
        return scope.composer
    }

    /// Makes the draft hold exactly this message, keeping what it already
    /// holds of it.
    private func compose(_ action: JSON, in composer: ComposerStore) throws {
        guard action["text"] != nil || action["images"] != nil else { return }
        let text = action["text"]?.string ?? ""
        let images = try Picked.list(action["images"])
        do {
            if composer.draft.attachments.map(\.data) != images.map(\.data) {
                for attachment in composer.draft.attachments {
                    try composer.removeAttachment(marker: attachment.marker)
                }
                try composer.setText(text)
                for image in images {
                    let end = composer.draft.text.endIndex
                    try composer.addAttachment(
                        kind: .image, mediaType: image.mediaType, data: image.data, name: image.name,
                        insertingAt: end..<end)
                }
            } else if images.isEmpty, composer.draft.text != text {
                try composer.setText(text)
            }
        } catch ComposerSubmitError.attachments(let rejection) {
            throw Refused("attachment refused: \(rejection)")
        } catch {
            throw Refused("the draft was not saved")
        }
    }

    private func draft(_ action: JSON) throws -> JSON {
        try compose(["text": action["text"] ?? "", "images": action["images"] ?? []], in: composer(of: onScreen()))
        return taken
    }

    private func send(_ action: JSON) async throws -> JSON {
        let scope = try onScreen()
        let composer = try composer(of: scope)
        try compose(action, in: composer)
        let actions = composer.actions
        guard actions.primary == .send, !scope.runningComposerCommand else {
            throw Refused("Send is not on offer")
        }
        do {
            if action["mode"]?.string == "steer" {
                guard actions.steer.isAvailable else { throw Refused("Steer is not on offer: \(actions.steer)") }
                return accepted(try composer.steer())
            }
            guard actions.send.isAvailable else { throw Refused("Send is disabled: \(actions.send)") }
            let draft = composer.draft
            guard draft.text.hasPrefix("/"), draft.attachments.isEmpty, draft.selections.isEmpty else {
                return accepted(try composer.send())
            }
            guard let command = try await scope.submitComposer() else { return taken }
            return ["taken": true, "opens": .string(command.rawValue)]
        } catch let refusal as Refused {
            throw refusal
        } catch ComposerSubmitError.attachments(let rejection) {
            throw Refused("attachment refused: \(rejection)")
        } catch ComposerSubmitError.unavailable, ComposerSubmitError.threadUnknown {
            throw Refused("Send was not on offer any more")
        } catch {
            throw Refused("the draft was not saved")
        }
    }

    private func accepted(_ record: MutationRecord) -> JSON {
        [
            "taken": true, "mutation": .string(record.clientMutationId), "wireId": .string(record.wireId),
            "method": .string(record.payload.methodName),
        ]
    }

    private func stop() throws -> JSON {
        let scope = try onScreen()
        guard Dock(scope).showsStop else { throw Refused("Stop is not on screen") }
        guard screen.stopIsArmed else { throw Refused("Stop has just appeared or was pressed") }
        do {
            let record = try scope.composer.stop()
            screen.stopPressed = true
            return accepted(record)
        } catch {
            throw Refused("Stop was not taken: \(error)")
        }
    }

    // MARK: Decisions

    /// Answers what the session waits on: an approval first, then a
    /// harness's permission, then the question card. `answers` is a list in
    /// question order, or an object by question key or header. Each entry is
    /// an option's label, a list of labels, or `{"text"}` for the person's
    /// own words. An approval's options are Approve and Deny.
    private func answer(_ answers: JSON) async throws -> JSON {
        let scope = try onScreen()
        func given(_ index: Int, _ names: String...) -> JSON? {
            if let list = answers.array { return index < list.count && !list[index].isNull ? list[index] : nil }
            return names.lazy.compactMap { answers[$0] }.first { !$0.isNull }
        }
        if let request = scope.approvals.pending.first {
            guard scope.approvals.inFlight == nil, !scope.approvals.refreshing else { throw Refused("a decision is out") }
            let choice = given(0, "approval")?.string
            guard choice == "Approve" || choice == "Deny" else { throw Refused("no option \(choice ?? "")") }
            await scope.approvals.resolve(request, approve: choice == "Approve")
            return taken
        }
        if let request = scope.acpPermissions.pending.first {
            guard scope.acpPermissions.inFlight == nil, !scope.acpPermissions.refreshing else {
                throw Refused("a decision is out")
            }
            let choice = given(0, request.requestId)?.string
            guard let option = request.options.first(where: { $0.name == choice || $0.optionId == choice }) else {
                throw Refused("no option \(choice ?? "")")
            }
            await scope.acpPermissions.resolve(request, optionId: option.optionId)
            return taken
        }
        let store = scope.questions
        guard scope.presentation.isReady, scope.presentation.find == nil,
              let batch = store.batches.first(where: { !$0.sending })
        else { throw Refused("no question is on screen") }
        for (index, question) in batch.questions.enumerated() {
            guard let answer = given(index, questionKey(question), question.header) else { continue }
            if let text = answer["text"]?.string ?? (question.options.isEmpty ? answer.string : nil) {
                store.setResolution(.free(text: text), for: question.key)
                continue
            }
            let labels = answer.array?.compactMap(\.string) ?? answer.string.map { [$0] } ?? []
            if let unknown = labels.first(where: { label in !question.options.contains { $0.label == label } }) {
                throw Refused("no option \(unknown)")
            }
            guard question.multiSelect || labels.count == 1 else { throw Refused("the question takes one option") }
            store.setResolution(.option(labels: labels), for: question.key)
        }
        guard store.reply(for: batch.id) != nil,
              batch.questions.allSatisfy({ store.answers[$0.key]?.resolution != nil })
        else { throw Refused("the answers are not complete") }
        let known = Set(scope.composer.pendingInputs.map(\.id))
        switch store.send(batch.id) {
        case .sent:
            let sent = scope.composer.pendingInputs.first { !known.contains($0.id) }
            return ["taken": true, "mutation": .optional(sent?.id)]
        case .failed: throw Refused("the answer could not be sent")
        case .notReady, .stale: throw Refused("the question is not ready")
        }
    }

    // MARK: Waiting messages

    /// The buttons on a message that waits above the composer. One runs at a
    /// time. Edit, and putting back a refused message, leave the text in the
    /// draft for the person to send.
    private func waiting(_ action: JSON, _ wanted: [Waiting.Control]) async throws -> JSON {
        let scope = try onScreen()
        let composer = scope.composer, key = action["key"]?.string ?? ""
        guard let message = Waiting.messages(of: scope).first(where: { $0.key == key }) else {
            throw Refused("no such waiting message")
        }
        guard let control = message.controls.first(where: wanted.contains) else {
            throw Refused("the message offers only \(message.controls.map(\.rawValue))")
        }
        guard !waitingBusy else { throw Refused("another waiting message's action is running") }
        waitingBusy = true
        defer { waitingBusy = false }
        do {
            switch (message.source, control) {
            case (.row(let row), .steer), (.row(let row), .send): return accepted(try composer.steerNow(row))
            case (.row(let row), .edit): try await composer.edit(row)
            case (.row(let row), _): try await composer.remove(row)
            case (.held(let record), .send):
                guard try composer.sendHeld(record.clientMutationId) else { throw Refused("no longer held") }
            case (.held(let record), _):
                guard try composer.discardHeld(record.clientMutationId) else { throw Refused("no longer held") }
            case (.refused(let record), .edit): try composer.restoreRefused(record.clientMutationId)
            case (.refused(let record), _): try composer.discardRefused(record.clientMutationId)
            }
        } catch let problem as WaitingMessageError {
            // What the row tells the person: the message stands where it was.
            throw Refused("\(problem)")
        }
        guard control == .edit else { return taken }
        if let text = action["text"]?.string { try self.composer(of: scope).setText(text) }
        return ["taken": true, "in": "draft"]
    }

    /// "Steer with all queued messages", or "Send all queued messages now".
    private func steerQueue() throws -> JSON {
        let scope = try onScreen()
        let messages = Waiting.messages(of: scope)
        guard !messages.isEmpty, messages.count != 1 || messages[0].controls.first != .steer,
              !waitingBusy, let queue = scope.composer.queuedSteer
        else { throw Refused("steering the queue is not on offer") }
        return accepted(try scope.composer.steerQueued(queue))
    }

    private func retryTurn() throws -> JSON {
        let scope = try onScreen()
        guard scope.failedTurnOffersRetry, scope.retry() else { throw Refused("Retry is not on offer") }
        return taken
    }

    // MARK: The session

    private func rename(_ title: String) async throws -> JSON {
        let scope = try onScreen()
        let title = title.trimmingCharacters(in: .whitespacesAndNewlines)
        var row = scope.boardRow?.summary
        if row == nil, let hub = app.hub { row = try? await hub.organization.location(scope.ref).session }
        guard row?.rename == true, row?.offline == false else { throw Refused("the session cannot be renamed") }
        guard !title.isEmpty, title != (scope.title.isEmpty ? row?.title : scope.title) else {
            throw Refused("the name is empty or unchanged")
        }
        do {
            try await scope.rename(title)
        } catch {
            return ["taken": true, "failed": .string(describe(error))]
        }
        return taken
    }

    /// Archives a stopped session from its own Info, and any other from its
    /// row on the Board, for which an open conversation closes.
    private func archive(_ ref: String) async throws -> JSON {
        guard let hub = app.hub, app.router.sheet == nil else { throw Refused("no hub") }
        func offeredHere() -> Bool {
            guard app.router.selectedSession == ref, hub.reach == .connected,
                  let status = screen.conversation?.thread.model?.status.type else { return false }
            return status == ThreadStatusType.closed || status == ThreadStatusType.notLoaded
        }
        let outcome: BoardArchiveOutcome
        if offeredHere(), let row = await hub.board.stoppedSessionToArchive(ref), offeredHere() {
            outcome = await hub.board.archive(row)
            if outcome != .notTaken, app.router.selectedSession == ref { app.router.closeConversation() }
        } else {
            app.router.closeConversation()
            func row() -> BoardRow? {
                hub.row(for: ref).flatMap { hub.board.canArchive($0) && !hub.board.isArchiving($0) ? $0 : nil }
            }
            guard try await see(within: 1, { self.screen.boardIsShown && row() != nil }), let row = row() else {
                throw Refused("the session cannot be archived from the Board")
            }
            outcome = await hub.board.archive(row)
        }
        guard outcome != .notTaken else { throw Refused("the archive was not taken") }
        return ["taken": true, "confirmed": .bool(outcome == .confirmed)]
    }

    private func clear() throws -> JSON {
        let scope = try onScreen()
        guard scope.supports(.clear) else { throw Refused("Clear is not on offer") }
        try scope.clearContext()
        return taken
    }

    // MARK: New session

    private func start(_ action: JSON) async throws -> JSON {
        let launch = try await openForm()
        guard try await see({ !launch.submitting && launch.isReady }) else { throw Refused("the form is not ready") }
        if let host = action["host"]?.string, host != launch.source {
            // The form lists the hub's other machines once the hub has said
            // which it has, and an offline one cannot be chosen.
            _ = try await see(within: 5) { launch.hosts != nil }
            switch HostReach(host: host, rows: launch.hosts) {
            case .offline, .missing: throw Refused("the host is offline")
            case .local, .connected, .pending: break
            }
            Task { await launch.changeHost(host) }
            guard try await see({ launch.source == host && !launch.movingHost }) else {
                throw Refused("the host was not taken")
            }
        }
        if let cwd = action["cwd"]?.string, cwd != launch.cwd { try await choose(folder: cwd, in: launch) }
        // The form offers the hub's default model whether or not the hub has
        // one, so a person who names no model looks for one when it has not.
        let named = action["model"]?.string
        _ = try await see(within: 2) { launch.launchDefaults != nil }
        if named != nil || (launch.model == nil && launch.launchDefaults?.model.isEmpty != false) {
            func offered() -> ModelDescriptor? {
                launch.models.first { named == nil || $0.model == named || $0.qualifiedID == named }
            }
            guard try await see({ !launch.loadingModels && offered() != nil }) else { throw Refused("the model is not offered") }
            if launch.model?.qualifiedID != offered()?.qualifiedID { launch.selectModel(offered()) }
        }
        try await compose(action, in: launch)
        guard try await see({ launch.startBlockReason == nil }) else {
            throw Refused("Start is disabled: \(launch.startBlockReason.map { "\($0)" } ?? "")")
        }

        let slot = action["ref"]?.string ?? ""
        var outcome: LaunchOutcome?
        Task { [app] in
            let end = await launch.start()
            outcome = end
            starts.removeAll { $0.slot == slot }
            guard case .created(let thread) = end else {
                starts.append((slot, ["outcome": .string("\(end)")]))
                return
            }
            starts.append((slot, ["outcome": "created", "session": .string(thread.evener.ref)]))
            if app.router.sheet == .newSession {
                app.router.dismissSheet()
                app.router.open(thread.evener.ref)
            }
        }
        _ = try? await see { launch.submitting || outcome != nil }
        if outcome == .blocked { throw Refused("the start was not saved") }
        return ["taken": true, "slot": .string(slot)]
    }

    /// Opens the New session form from its button on the Board. The form
    /// still holds a message whose start did not go through.
    private func openForm() async throws -> LaunchStore {
        guard let launch = app.hub?.launch else { throw Refused("no hub") }
        app.router.closeConversation()
        app.router.present(.newSession)
        guard try await see({ launch.storageLoaded && self.screen.formDrawn }) else { throw Refused("the form did not load") }
        return launch
    }

    /// Chooses a recent project, or types the path and uses the folder the
    /// host lists for it.
    private func choose(folder: String, in launch: LaunchStore) async throws {
        if !launch.projects.contains(folder) {
            let slash = folder.lastIndex(of: "/")
            let parent = slash.map { $0 == folder.startIndex ? "/" : String(folder[..<$0]) } ?? ""
            Task { await launch.browseFolder(parent) }
            guard try await see({
                launch.folderListing?.dir == parent && launch.folderListing?.folders?.contains(folder) == true
            }) else { throw Refused("the host does not list the folder") }
        }
        Task { await launch.setCwd(folder) }
        guard try await see({ launch.cwd == folder }) else { throw Refused("the folder was not taken") }
    }

    private func compose(_ action: JSON, in launch: LaunchStore) async throws {
        guard action["text"] != nil || action["images"] != nil else { return }
        let text = action["text"]?.string ?? "", images = try Picked.list(action["images"])
        if launch.stagedAttachments.map(\.data) == images.map(\.data) {
            if images.isEmpty, launch.prompt != text { launch.setPrompt(text) }
            return
        }
        for attachment in launch.stagedAttachments { launch.removeAttachment(marker: attachment.marker) }
        launch.setPrompt(text)
        for image in images {
            let read = launch.prepareAttachment(insertingAt: { $0.endIndex..<$0.endIndex }) {
                ComposerAttachment(marker: 0, kind: .image, mediaType: image.mediaType, data: image.data, name: image.name)
            }
            do { try await read.value } catch { throw Refused("attachment refused: \(error)") }
        }
    }

    private func describe(_ error: any Error) -> String {
        (error as? WireCallError)?.message ?? "\(error)"
    }
}

/// An image the person picked. Its bytes stand for what the app's own
/// preparation of a photo hands the composer.
struct Picked {
    let name: String
    let data: Data

    var mediaType: String {
        switch name.split(separator: ".").last?.lowercased() {
        case "jpg", "jpeg": "image/jpeg"
        case "gif": "image/gif"
        case "webp": "image/webp"
        default: "image/png"
        }
    }

    static func list(_ value: JSON?) throws -> [Picked] {
        try (value?.array ?? []).map { image in
            guard let data = Data(base64Encoded: image["bytes"]?.string ?? "") else {
                throw Refused("an image's bytes are not base64")
            }
            return Picked(name: image["name"]?.string ?? "image.png", data: data)
        }
    }
}
