import AppWireTypes
import EvenerCore
import Foundation

// What a person changes about a session besides its messages. The pages that
// offer it are SwiftUI; the conditions that show and enable their controls,
// and the calls those make, stand here as they stand there.

/// Session info (`OverviewInfo`) of one session, for as long as it is held.
@MainActor
final class SessionInfo {
    let hub: HubScope
    private let handle: SessionScopeHandle
    /// Where the hub lists the session, once it has said so.
    private(set) var location: NavigationSessionLocation?
    private(set) var hasRead = false

    var scope: SessionScope { handle.scope }
    var row: NavigationSessionSummary? { scope.boardRow?.summary ?? location?.session }

    init(of ref: String, on hub: HubScope) {
        self.hub = hub
        handle = hub.open(ref)
        Task {
            if hub.reach == .connected { location = try? await hub.organization.location(ref) }
            hasRead = true
        }
    }
}

private struct Kept: Error, CustomStringConvertible {
    let skipped: [DeletionSkip]
    var description: String { "kept " + skipped.map { "\($0.id): \($0.reason)" }.joined(separator: ", ") }
}

/// What a control started. It goes on whether or not the person stays.
@MainActor
private final class Pressed {
    private(set) var end: Result<Void, any Error>?

    init(_ work: @escaping @MainActor () async throws -> Void) {
        Task {
            do {
                try await work()
                end = .success(())
            } catch { end = .failure(error) }
        }
    }
}

extension Phone {
    /// Runs what a control starts, as the app does once it is pressed. The
    /// result says how it ended if that shows while the person watches.
    private func press(_ work: @escaping @MainActor () async throws -> Void) async -> JSON {
        let pressed = Pressed(work)
        _ = try? await see { pressed.end != nil }
        guard case .failure(let error)? = pressed.end else { return taken }
        return ["taken": true, "failed": .string(describe(error))]
    }

    /// Opens Session info of the open session, or of the one the action
    /// names from its row on the Board, and waits until it knows the session.
    private func info(_ action: JSON) async throws -> SessionInfo {
        guard let hub = app.hub else { throw Refused("no hub") }
        let info: SessionInfo
        if let ref = action["session"]?.string, ref != screen.conversation?.ref {
            guard screen.boardIsShown, app.router.sheet == nil else { throw Refused("the session list is not on screen") }
            guard hub.row(for: ref) != nil else { throw Refused("the Board does not show the session") }
            info = SessionInfo(of: ref, on: hub)
        } else {
            info = SessionInfo(of: try onScreen().ref, on: hub)
        }
        _ = try await see { info.hasRead }
        return info
    }

    // MARK: Permissions

    /// Presses a button of one request, the first one without an `id`:
    /// the button named by `choice`, else the first that allows or refuses.
    func decide(_ action: JSON, allow: Bool) throws -> JSON {
        let id = action["id"]?.string, wanted = action["choice"]?.string
        guard let request = PermissionRequest.all(of: try onScreen()).first(where: { id == nil || $0.id == id }) else {
            throw Refused("no such request waits")
        }
        guard request.isInFront else { throw Refused("the request is not in front") }
        guard !request.isBusy else { throw Refused("a decision is on its way") }
        guard let choice = request.choices.first(where: { wanted == nil ? $0.allows == allow : $0.text == wanted }) else {
            throw Refused("the request does not offer it")
        }
        Task { await choice.decide() }
        return taken
    }

    // MARK: Turns

    /// Fork, from the menu of the message whose row has this key, the last
    /// one without a key; `aside` is Session info's fork of the session as it
    /// stands. The new session opens in this one's place with the message as
    /// its draft, and `text` is sent there instead.
    func fork(_ action: JSON) async throws -> JSON {
        let scope = try onScreen(), aside = action["aside"]?.bool == true
        var source: String?
        if aside {
            guard scope.supports(.aside) else { throw Refused("a side session is not on offer") }
        } else {
            let key = action["key"]?.string
            func message(_ block: TranscriptBlock) -> TranscriptRow? {
                guard case .row(let row, _) = block.content, case .user = row.content else { return nil }
                return key == nil || row.key == key ? row : nil
            }
            guard scope.presentation.isReady, let chosen = scope.presentation.blocks.reversed().lazy.compactMap(message).first
            else { throw Refused("no such message") }
            source = chosen.transcriptKey
            guard source?.isEmpty == false, app.hub?.reach == .connected,
                  scope.thread.model?.capabilities.forkFromTurn == true
            else { throw Refused("the message does not offer it") }
        }
        let bubble = "\(scope.ref) \(source ?? "")"
        guard forking.insert(bubble).inserted else { throw Refused("the message is being forked") }
        let work: @MainActor () async throws -> Void = { [app] in
            defer { self.forking.remove(bubble) }
            try await app.fork(scope, at: source)
        }
        guard let text = action["text"]?.string else { return await press(work) }
        // Edit and resend is taken once the text is sent.
        let pressed = Pressed(work)
        guard try await see({ pressed.end != nil }) else { throw Refused("the fork did not come") }
        if case .failure(let error)? = pressed.end { throw Refused("the fork failed: \(describe(error))") }
        guard try await see({
            self.screen.conversation.map { $0.ref != scope.ref && $0.presentation.isReady && Dock($0).showsComposer } == true
        }) else { throw Refused("the new session did not open") }
        return try await send(["text": .string(text)])
    }

    /// Retry, on the card of the turn that failed last.
    func retryTurn(_ key: String?) throws -> JSON {
        let scope = try onScreen()
        guard scope.presentation.isReady, scope.presentation.blocks.contains(where: { block in
            guard block.isRetryableFailure, case .row(let row, _) = block.content else { return false }
            return key == nil || row.key == key
        }) else { throw Refused("no failure offers it") }
        guard scope.failedTurnOffersRetry, scope.retry() else { throw Refused("Retry is not on offer") }
        return taken
    }

    // MARK: Model and effort

    /// Chooses a model on the page behind the composer's, which lists what
    /// the session's host offers.
    func model(_ name: String) async throws -> JSON {
        let scope = try onScreen()
        guard scope.supports(.model), scope.unavailableModelHost == nil else {
            throw Refused("the model cannot be changed now")
        }
        var catalog: Result<ModelListResponse, any Error>?
        Task {
            do { catalog = .success(try await scope.modelCatalog()) } catch { catalog = .failure(error) }
        }
        guard try await see({ catalog != nil }), let offered = try catalog?.get().data else {
            throw Refused("the models did not load")
        }
        guard let model = offered.first(where: { $0.qualifiedID == name }) ?? offered.first(where: { $0.model == name }) else {
            throw Refused("the model is not offered")
        }
        guard scope.supports(.model) else { throw Refused("the model cannot be changed now") }
        return await press { try await scope.setModel(model) }
    }

    func effort(_ level: String) async throws -> JSON {
        let scope = try onScreen()
        guard scope.supports(.effort) else { throw Refused("the effort cannot be changed now") }
        guard level.isEmpty || scope.thread.model?.reasoningEffortLevels.contains(level) == true else {
            throw Refused("the level is not offered")
        }
        return await press { try await scope.setEffort(level) }
    }

    // MARK: Session info

    func goal(_ objective: String) async throws -> JSON {
        let scope = try onScreen()
        let objective = objective.trimmingCharacters(in: .whitespacesAndNewlines)
        guard scope.supports(.goal) else { throw Refused("the goal cannot be changed now") }
        guard objective != scope.thread.model?.goal?.objective ?? "" else { throw Refused("the goal is unchanged") }
        return await press { try await scope.setGoal(objective) }
    }

    func compact() async throws -> JSON {
        let scope = try onScreen()
        guard scope.supports(.compact) else { throw Refused("Compact is not on offer") }
        return await press { try await scope.compact() }
    }

    func clear() throws -> JSON {
        let scope = try onScreen()
        guard scope.supports(.clear) else { throw Refused("Clear is not on offer") }
        try scope.clearContext()
        return taken
    }

    func rename(_ action: JSON) async throws -> JSON {
        let info = try await info(action), scope = info.scope
        let title = action["title"]?.string?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        guard info.row?.rename == true, info.row?.offline == false else { throw Refused("the session cannot be renamed") }
        guard !title.isEmpty, title != (scope.title.isEmpty ? info.row?.title : scope.title) else {
            throw Refused("the name is empty or unchanged")
        }
        return await press { try await scope.rename(title) }
    }

    /// Shut down session.
    func end(_ action: JSON) async throws -> JSON {
        let info = try await info(action)
        guard let row = info.row, row.live, !row.offline, row.state != "restartRequired" else {
            throw Refused("the session cannot be shut down now")
        }
        return await press { try await info.hub.shutdown(info.scope.ref) }
    }

    /// Delete session permanently. A session that is not open is opened for
    /// it, since the Board lists few that have ended.
    func delete(_ action: JSON) async throws -> JSON {
        if let ref = action["session"]?.string, ref != screen.conversation?.ref {
            _ = try open(ref)
            guard try await see({ self.screen.conversation?.ref == ref }) else { throw Refused("the session did not open") }
        }
        let info = try await info([:])
        guard let row = info.row, BoardOrganization.canDelete(row) else {
            throw Refused("the session cannot be deleted now")
        }
        return await press { [app] in
            let ref = info.scope.ref
            let result = try await info.hub.deleteSession(ref, includeChildren: row.deletesChildren)
            guard result.skipped.isEmpty else { throw Kept(skipped: result.skipped) }
            app.router.closeConversation(ifDeleted: result.deleted.isEmpty ? [ref] : result.deleted)
        }
    }

    /// Pins in the section with this name, a new one when none has it.
    func pin(_ action: JSON) async throws -> JSON {
        let info = try await info(action)
        let name = action["section"]?.string?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        guard info.row?.kind == "session" else { throw Refused("the session cannot be pinned") }
        guard !name.isEmpty else { throw Refused("the section has no name") }
        let ref = info.scope.ref
        let known = info.hub.board.pinSections.first { $0.descriptor.name == name }
        return await press {
            if let known {
                try await info.hub.organization.setPin(ref: ref, section: known.id)
            } else {
                try await info.hub.organization.setPin(ref: ref, newSection: name)
            }
        }
    }

    func unpin(_ action: JSON) async throws -> JSON {
        let info = try await info(action)
        guard info.row?.kind == "session", info.location?.pinSectionId.isEmpty == false else {
            throw Refused("the session is not shown as pinned")
        }
        return await press { try await info.hub.organization.unpin(info.scope.ref) }
    }

    // MARK: The Board

    /// Adds a project to the favorites on its page, or takes it out.
    func favorite(_ key: String, _ on: Bool) async throws -> JSON {
        guard let hub = app.hub, screen.boardIsShown, app.router.sheet == nil else {
            throw Refused("the session list is not on screen")
        }
        let board = hub.board
        func row() -> NavigationProjectSummary? { board.projects.rows.first { $0.key == key } }
        while row() == nil {
            guard try await see({ row() != nil || (board.projects.loaded && !board.projects.loading) }) else { break }
            let left = board.projects.remaining
            guard row() == nil, left > 0 else { break }
            Task { await board.loadMoreProjects() }
            guard try await see({ row() != nil || board.projects.remaining < left }) else { break }
        }
        guard let project = row() else { throw Refused("the Board does not show the project") }
        guard board.wireProjectKey(key) != "no-project" else { throw Refused("the project has no page") }
        guard project.favorite != on else { throw Refused("the project's page does not offer it") }
        return await press { try await hub.organization.setProject(project, favorite: on) }
    }

    // MARK: Helpers

    /// Stops the helper whose session this is, the first that runs without
    /// one, from the list of agents behind the open session.
    func stopHelper(_ ref: String?) async throws -> JSON {
        let scope = try onScreen(), store = scope.delegates
        let shown = [store.observeSummary(), store.observe(.delegates)]
        defer { for observation in shown { observation.release() } }
        func running() -> SubagentRow? {
            let rows = store.presentation.root.map(DelegateTriage.init)?.priority ?? []
            return rows.first {
                $0.state == .running && $0.delegate.phase != DelegatePhase.stopping.rawValue && (ref == nil || $0.childRef == ref)
            }
        }
        // The list held from the last time it was open is read again first.
        _ = try await see {
            let read = store.delegates.read
            return !read.pending && !read.loading && (store.delegates.complete || running() != nil)
        }
        guard let helper = running() else { throw Refused("no such helper runs") }
        guard scope.thread.model?.capabilities.stopSubagent == true else { throw Refused("the hub cannot stop a helper") }
        return await press {
            switch await store.stopDelegate(helper.delegateId) {
            case .stopping, .notRunning, .notFound: break
            case .unsupported: throw Refused("the hub cannot stop a helper")
            case .failed(let failure): throw Refused("the stop was not taken: \(failure)")
            }
        }
    }
}
