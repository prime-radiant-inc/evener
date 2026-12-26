import AppWire
import AppWireTypes
import Foundation

public enum SessionCommand: String, CaseIterable, Identifiable, Sendable {
    case model, effort = "reasoning-effort", goal, compact, clear, aside

    public var id: String { rawValue }
    public var acceptsArgument: Bool {
        switch self {
        case .model, .effort, .goal: true
        case .compact, .clear, .aside: false
        }
    }
}

extension ComposerDraft {
    /// A built-in command consumes the draft itself, so the draft must hold
    /// a leading slash without any separate input to deliver.
    public var acceptsSessionCommand: Bool {
        text.first == "/" && selections.isEmpty && attachments.isEmpty
    }

    /// The Evener session command the draft invokes, when it invokes one; a
    /// live foreign harness takes the same text as its own prompt instead.
    var sessionCommand: SessionCommand? {
        let words = text.split(maxSplits: 1, whereSeparator: \.isWhitespace)
        guard acceptsSessionCommand, let first = words.first,
              let action = first == "/effort" ? .effort : SessionCommand(rawValue: String(first.dropFirst())),
              words.count == 1 || action.acceptsArgument else { return nil }
        return action
    }
}

enum SessionCommandError: LocalizedError {
    case unavailable
    case modelUnknown
    case effortUnknown

    var errorDescription: String? {
        switch self {
        case .unavailable: String(localized: "This command is unavailable in this session.")
        case .modelUnknown: String(localized: "Choose a model offered by this host. Enter /model to see the list.")
        case .effortUnknown: String(localized: "Choose a reasoning effort offered by this model. Enter /effort to see the list.")
        }
    }
}

public struct UnavailableModelHost: LocalizedError, Equatable {
    let name: String

    public var errorDescription: String? {
        String(localized: "The session’s host \(name) is offline. Its models will reload when it reconnects.")
    }
}

extension SessionScope {
    /// A typed command consumes only the draft it ran against. A control requiring
    /// a choice leaves its invocation in place until the user confirms that choice.
    public func submitComposer() async throws -> SessionCommand? {
        let draft = composer.draft
        let words = draft.text.split(maxSplits: 1, whereSeparator: \.isWhitespace)
        // A live foreign harness takes slash-prefixed text as its own prompt;
        // Evener session commands belong to native sessions.
        guard thread.model?.hasForeignHarness != true, let action = draft.sessionCommand else {
            try composer.send()
            return nil
        }
        guard supports(action) else { throw SessionCommandError.unavailable }
        guard !runningComposerCommand else { return nil }
        runningComposerCommand = true
        defer { runningComposerCommand = false }
        let argument = words.dropFirst().first?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        switch action {
        case .model:
            guard !argument.isEmpty else { return action }
            guard let model = try await modelCatalog().model(named: argument) else { throw SessionCommandError.modelUnknown }
            try await setModel(model)
        case .effort:
            guard !argument.isEmpty else { return action }
            let level = argument == "default" ? "" : argument.lowercased()
            guard level.isEmpty || thread.model?.reasoningEffortLevels.contains(level) == true else {
                throw SessionCommandError.effortUnknown
            }
            try await setEffort(level)
        case .goal:
            guard !argument.isEmpty else { return action }
            try await setGoal(argument)
        case .compact:
            try await compact()
        case .clear, .aside:
            return action
        }
        if composer.draft == draft { try composer.setText("") }
        return nil
    }

    var host: String {
        if let index = ref.firstIndex(of: ":"), index > ref.startIndex { return String(ref[..<index]) }
        return LaunchHost.local
    }

    public func supports(_ command: SessionCommand) -> Bool {
        // A live foreign harness runs its own commands; Evener session
        // commands, and their completions, belong to native sessions.
        guard let model = thread.model, context.session.isConnected,
              !model.retainedByParent, !model.hasForeignHarness else { return false }
        switch command {
        case .model: return model.capabilities.changeModel
        case .effort: return model.supportsReasoning && !model.reasoningEffortLevels.isEmpty
        case .goal: return model.capabilities.goal
        case .compact: return model.capabilities.compact && !model.resumeRequired
        case .clear: return model.capabilities.clear && !model.resumeRequired && model.runningTurnId == nil
            && model.status.type != ThreadStatusValue.active && (model.queue?.depth ?? 0) == 0
            && model.pendingMutations.isEmpty && !model.askPending && model.pendingEscalations.isEmpty
        case .aside: return model.capabilities.forkFromTurn && LaunchHost.isLocal(host)
        }
    }

    /// Only the owning remote source can veto a read. An unknown source may still be reachable.
    public var unavailableModelHost: UnavailableModelHost? {
        guard !LaunchHost.isLocal(host), let source = context.hostSource(host), !source.online else { return nil }
        return UnavailableModelHost(name: source.label.isEmpty ? source.id : source.label)
    }

    public func followModelCatalogChanges(_ refresh: () async -> Void) async {
        await HostSettings(session: context.session, host: host)
            .followChanges([WireNotification<EvenerAuthUpdatedParams>.evenerAuthUpdated.name], refresh: refresh)
    }

    public func modelCatalog(refresh: Bool = false) async throws -> ModelListResponse {
        if let unavailableModelHost {
            modelCatalogNeedsRefresh = true
            throw unavailableModelHost
        }
        // The owning host may return with a different provider inventory. Bypass its
        // cache once even when its outage ended while the picker was closed.
        let params = ModelListParams(cwd: thread.model?.cwd ?? "", refresh: refresh || modelCatalogNeedsRefresh)
        modelCatalogNeedsRefresh = false
        do {
            let response = try await context.session.call(.modelList, onHost: host, params)
            knownModelCatalog = response
            return response
        } catch {
            if params.refresh { modelCatalogNeedsRefresh = true }
            throw error
        }
    }

    public func rename(_ name: String) async throws {
        try await BoardOrganization(session: context.session).rename(ref, name: name)
        // A stopped session's rename updates navigation without a thread event.
        thread.requestRead()
    }

    public func setModel(_ model: ModelDescriptor) async throws {
        if let unavailableModelHost { throw unavailableModelHost }
        guard supports(.model) else { throw ComposerSubmitError.unavailable }
        _ = try await context.session.call(.threadModelSet, ThreadModelSetParams(ref: ref, modelProvider: model.provider, model: model.model))
        thread.requestRead()
    }

    public func setEffort(_ effort: String) async throws {
        guard supports(.effort), effort.isEmpty || thread.model?.reasoningEffortLevels.contains(effort) == true
        else { throw ComposerSubmitError.unavailable }
        _ = try await context.session.call(.threadReasoningEffortSet, ThreadReasoningEffortSetParams(ref: ref, reasoningEffort: effort))
        thread.requestRead()
    }

    public func setGoal(_ objective: String) async throws {
        guard supports(.goal) else { throw ComposerSubmitError.unavailable }
        _ = try await notes.setGoal(objective.trimmingCharacters(in: .whitespacesAndNewlines))
        thread.requestRead()
    }

    public func compact() async throws {
        guard supports(.compact) else { throw ComposerSubmitError.unavailable }
        let baseline = CompactionBaseline(thread.model)
        do {
            _ = try await context.session.call(.threadCompactStart, ThreadCompactStartParams(ref: ref))
        } catch let timeout as HubConnectionError where timeout == .timedOut {
            // An older daemon answers only when compaction ends, while a dead
            // link or lost request leaves the session untouched. Re-read the
            // latest window and succeed only when compaction is running or
            // landed a newer compaction entry.
            do {
                _ = try await thread.readLatestWindow()
            } catch {
                throw timeout
            }
            guard baseline.compactionObserved(in: thread.model) else { throw timeout }
            return
        }
        thread.requestRead()
    }

    /// Resumes a saved foreign harness: the person's own explicit Resume,
    /// never part of a send. It sends nothing — the draft waits, and the
    /// messages that never left the phone are held for their own explicit
    /// Send now, so nothing rides into the resumed harness unbidden. A row
    /// that already went out keeps its receipt reconciliation.
    public func resumeHarness() async throws {
        guard context.session.isConnected, let model = thread.model, model.needsHarnessReconnect else {
            throw ComposerSubmitError.unavailable
        }
        try context.mutations.store.cancelUnattempted(ref)
        _ = try await context.session.call(.threadResume, ThreadResumeParams(ref: ref))
        thread.requestRead()
    }

    public func clearContext() throws {
        guard supports(.clear), let model = thread.model else { throw ComposerSubmitError.unavailable }
        try context.mutations.clear(MutationTarget(model))
    }

    public func fork(sourceItemKey: String?) async throws -> ThreadForkResponse {
        let params: ThreadForkParams
        if let sourceItemKey {
            guard thread.model?.capabilities.forkFromTurn == true, !sourceItemKey.isEmpty,
                  context.session.isConnected else { throw ComposerSubmitError.unavailable }
            params = ThreadForkParams(ref: ref, deferInput: true, sourceItemKey: sourceItemKey)
        } else {
            guard supports(.aside) else { throw ComposerSubmitError.unavailable }
            params = ThreadForkParams(ref: ref, aside: true)
        }
        return try await context.forks.send(params, from: thread.model, over: context.session)
    }

    public func fileMatches(_ query: String) async throws -> [FileSearchItem] {
        try await context.session.call(.evenerFilesSearch, FilesSearchParams(ref: ref, query: query, limit: 15)).items
    }
}

private struct CompactionBaseline {
    private var instanceId: String?
    private var incarnation: String?
    private var newestPosition: ThreadItemPosition?
    private var maxEntryIndex: Int?
    private var compactionKeys: Set<String> = []
    private let captured: Bool

    init(_ model: ThreadModel?) {
        guard let model else {
            captured = false
            return
        }
        captured = true
        instanceId = model.instanceId
        incarnation = model.history?.incarnation
        for item in Self.items(in: model) {
            if item.overlayKey == nil, let position = item.position,
               newestPosition == nil || comparePositions(position, newestPosition) == .orderedDescending {
                newestPosition = position
            }
            if let index = item.transcriptEntryIndex, maxEntryIndex == nil || index > (maxEntryIndex ?? 0) {
                maxEntryIndex = index
            }
            if Self.isCompaction(item) { compactionKeys.insert(Self.key(of: item)) }
        }
    }

    func compactionObserved(in after: ThreadModel?) -> Bool {
        guard let after else { return false }
        if let instanceId, let afterInstance = after.instanceId, instanceId != afterInstance { return false }
        if let incarnation, let afterIncarnation = after.history?.incarnation, !incarnation.isEmpty,
           !afterIncarnation.isEmpty, incarnation != afterIncarnation {
            return false
        }
        if after.status.type == ThreadStatusValue.active,
           after.runningTurnId == nil,
           after.activeTurnId == nil,
           after.capabilities.send {
            return true
        }
        guard captured else { return false }
        for item in Self.items(in: after) where Self.isCompaction(item) {
            if let overlayKey = item.overlayKey {
                if !compactionKeys.contains(overlayKey) { return true }
                continue
            }
            if let position = item.position, let newestPosition {
                if comparePositions(position, newestPosition) == .orderedDescending { return true }
                continue
            }
            if let index = item.transcriptEntryIndex, let maxEntryIndex {
                if index > maxEntryIndex { return true }
                continue
            }
            if !compactionKeys.contains(Self.key(of: item)) { return true }
        }
        return false
    }

    private static func items(in model: ThreadModel) -> [ItemModel] {
        var all = model.turns.flatMap(\.items)
        if let historyTurns = model.history?.turns { all.append(contentsOf: historyTurns.flatMap(\.items)) }
        return all
    }

    private static func isCompaction(_ item: ItemModel) -> Bool {
        item.eventKind == .compaction
            || item.eventKind == .contextCompaction
            || item.type == "compaction"
            || item.type == "contextCompaction"
    }

    private static func key(of item: ItemModel) -> String {
        item.overlayKey ?? item.transcriptKey ?? item.id
    }
}
