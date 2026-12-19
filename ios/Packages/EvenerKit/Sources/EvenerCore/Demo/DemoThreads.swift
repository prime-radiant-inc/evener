import AppWireTypes
import Foundation

extension DemoWorld {
    // MARK: initialize

    /// The hub's handshake answer (internal/appserver/server.go:382-408,
    /// cmd/evener-hub/app_rpc.go:1170-1184, 1277-1300): the features a
    /// current hub with an id sets, and the navigation capability
    /// (navigation_service.go:323-330).
    func initialize(_ params: InitializeParams, _ connection: Int) throws -> InitializeResponse {
        guard params.protocolVersion == protocolVersion else {
            let older = Self.protocolNumber(params.protocolVersion) < Self.protocolNumber(protocolVersion)
            throw DemoWireError(
                code: DemoWireError.invalidRequestCode,
                message: "unsupported protocol version \(params.protocolVersion)",
                data: ErrorData(evenerErrorInfo: older ? .upgradeRequired : .invalidParams))
        }
        connections[connection]?.initialized = true
        return InitializeResponse(
            serverInfo: ServerInfo(name: "evener-hub", version: "demo", buildVersion: "demo", os: "darwin",
                                   arch: "arm64", roots: ["/Users/demo"]),
            protocolVersion: protocolVersion, sourceId: DemoValue.localSource,
            features: FeatureSet(
                voicePresentationContextV1: true, voiceArmV1: true, voice: true, sessionTools: true, threadList: true,
                threadTurnsList: true, turnStart: true, turnSteer: true, threadClear: true, threadShutdown: true,
                forkFromTurn: true, tasks: true, transcriptList: true, modelList: true, directoryComplete: true,
                auth: true, transcriptDisplaySettings: true, keybindingsSettings: true, threadStartIdempotency: true,
                fileInput: true, mutationStatusV1: true, historyOutlineV1: true, navigationProjectSort: true),
            navigation: NavigationCapability(version: 1, generationId: navigation.generationID,
                                             sequence: navigation.sequence, readVersions: [3]))
    }

    /// The number after the last "v" of a protocol version, such as 7 in
    /// "evener-appwire-v7".
    static func protocolNumber(_ version: String) -> Int {
        Int(version.split(separator: "v").last ?? "") ?? 0
    }

    // MARK: Thread projection

    /// What the session can do now, by the daemon's rules: only `send`
    /// follows the status; the rest say what the harness supports
    /// (server/appwire_thread_projection.go:465-536). The demo claims only
    /// the verbs it answers.
    func capabilities(_ session: DemoSession) -> ThreadCapabilities {
        let open = session.isLive
        return ThreadCapabilities(
            send: open && session.status != .working, steer: open, interrupt: open, compact: open, clear: open,
            forkFromTurn: open && session.isTopLevel, changeModel: open && session.isTopLevel, queue: open, goal: open,
            sharedNotes: open, skillInput: open, commandInput: open, fileInput: open, stopSubagent: open,
            pageBefore: true)
    }

    func queueState(_ session: DemoSession) -> QueueState {
        QueueState(
            depth: session.queue.count, revision: session.queueRevision,
            preview: session.queue.map { String($0.text.prefix(80)) }, ids: session.queue.map(\.id),
            clientMutationIds: session.queue.map(\.clientMutationId), texts: session.queue.map(\.text),
            skillNames: session.queue.map { $0.input.filter { $0.type == "skill" }.map(\.name) },
            commandNames: session.queue.map { $0.input.filter { $0.type == "command" }.map(\.name) },
            mentions: session.queue.map { $0.input.flatMap(\.mentions) },
            imageCounts: session.queue.map { $0.input.count { $0.type == "image" } },
            fileCounts: session.queue.map { $0.input.count { $0.type == "file" } })
    }

    /// The thread as a live daemon projects it
    /// (server/appwire_thread_projection.go:117-174).
    func wireThread(_ session: DemoSession, turns: [Turn] = []) -> WireThread {
        let preview = session.turns.lazy.flatMap(\.items).first { $0.type == DemoValue.userMessage }?.text
        let tasks = session.tasks.map { tasks in
            let current = tasks.first { $0.status == .inProgress }
            return TaskAggregate(
                total: tasks.count, done: tasks.filter { $0.status == .done }.count,
                cancelled: tasks.filter { $0.status == .cancelled }.count,
                remaining: tasks.filter { $0.status == .open || $0.status == .inProgress }.count,
                current: current.map { TaskSummary(id: $0.id, description: $0.description) })
        }
        let running = session.delegates.filter { $0.row.status == DelegatePhase.running.rawValue }.count
        let failed = session.delegates.filter { $0.row.outcome == DelegateOutcome.failed.rawValue }.count
        let activeTurn = session.turns.last { $0.id == session.activeTurnID }
        return WireThread(
            id: session.id, sessionId: session.id, preview: String((preview ?? session.id).prefix(200)),
            modelProvider: session.model.model, status: ThreadStatus(type: session.status.threadStatus),
            path: (session.cwd as NSString).lastPathComponent, cwd: session.cwd, source: DemoValue.localSource,
            name: session.title, turns: turns,
            evener: EvenerThread(
                pendingAsk: session.askPending
                    ? PendingAskState(version: 1, instanceId: session.id, revision: session.askRevision,
                                      calls: session.pendingAskCalls, bootGeneration: session.bootGeneration)
                    : nil,
                manager: session.manager, ref: session.ref, instanceId: session.instanceID,
                parentRef: (session.parentID ?? session.forkedFromID).map { "\(DemoValue.localSource):\($0)" } ?? "",
                kind: session.threadKind,
                profile: session.model.provider,
                turnCount: session.turns.count, activeTurnId: session.activeTurnID ?? "",
                contextPressure: Double(session.contextUsed) / 200_000, contextUsed: session.contextUsed,
                contextWindow: 200_000, contextRemaining: 200_000 - session.contextUsed,
                compactionThreshold: 160_000, capabilities: capabilities(session),
                diagnostics: demoCatalog(session), queue: queueState(session),
                pendingMutations: session.queue.map {
                    PendingMutation(clientMutationId: $0.clientMutationId, method: WireMethod.turnQueue.name,
                                    input: $0.input, queueEntryIds: [$0.id])
                }, mutationStateAuthoritative: true, tasks: tasks, goal: session.goal,
                humanNote: session.humanNote, agentNote: session.agentNote, sessionUrls: session.urls,
                workMillis: session.workMillis, activeTurnStartedAt: activeTurn?.startedAt ?? 0,
                failedToolCalls: 0, askPending: session.askPending, pendingQuestion: session.pendingQuestion,
                failure: session.status == .failed ? session.failure : nil,
                pendingEscalations: session.escalations,
                reasoningEffort: session.reasoningEffort ?? "",
                reasoningEffortLevels: session.model.effortLevels, supportsReasoning: true,
                defaultReasoningEffort: session.model.defaultEffort, lastTurnEndedAt: session.turnEndedAt ?? 0,
                lastMessage: session.lastMessage,
                subagents: session.delegates.isEmpty
                    ? nil : SubagentTally(running: running, failed: failed, done: session.delegates.count - running - failed),
                access: ThreadAccess(sandbox: "workspace-write", network: false)))
    }

    // MARK: Item windows

    /// Every recorded item with its turn, oldest first.
    private func flattened(_ session: DemoSession) -> [(turnIndex: Int, item: ThreadItem)] {
        session.turns.enumerated().flatMap { index, turn in turn.items.map { (index, $0) } }
    }

    /// Groups a run of items back into one fragment per adjacent turn, with
    /// whether each fragment's turn holds items outside it
    /// (internal/appitempaging/page.go:81-105, 168-197).
    private func fragments(_ selected: ArraySlice<(turnIndex: Int, item: ThreadItem)>, of session: DemoSession) -> [Turn] {
        var turns: [Turn] = []
        var index = selected.startIndex
        while index < selected.endIndex {
            let turnIndex = selected[index].turnIndex
            var end = index
            while end < selected.endIndex, selected[end].turnIndex == turnIndex { end += 1 }
            let source = session.turns[turnIndex]
            var turn = source
            turn.items = selected[index..<end].map(\.item)
            turn.itemsView = .fragment
            turn.hasEarlierItems = source.items.first?.transcriptKey != turn.items.first?.transcriptKey
            turn.hasLaterItems = source.items.last?.transcriptKey != turn.items.last?.transcriptKey
            turns.append(turn)
            index = end
        }
        return turns
    }

    /// The newest `limit` items before `before` (all items when nil).
    private func window(_ session: DemoSession, before: ThreadItemPosition?, limit: Int)
        -> (turns: [Turn], olderCursor: String)
    {
        let all = flattened(session)
        var end = all.count
        if let before {
            end = all.firstIndex { Self.compare($0.item.position, before) >= 0 } ?? all.count
        }
        let start = max(0, end - limit)
        let cursor = start > 0
            ? DemoCursor(thread: session.ref, incarnation: session.incarnation,
                         before: all[start].item.position ?? ThreadItemPosition()).encoded
            : ""
        return (fragments(all[start..<end], of: session), cursor)
    }

    private static func compare(_ a: ThreadItemPosition?, _ b: ThreadItemPosition) -> Int {
        let a = a ?? ThreadItemPosition()
        if a.entry != b.entry { return a.entry < b.entry ? -1 : 1 }
        if a.item != b.item { return a.item < b.item ? -1 : 1 }
        return 0
    }

    /// `itemLimit` for a full view defaults to 40 and may not pass 200
    /// (appwire/paging.go:47-68).
    private static func itemLimit(_ requested: Int, view: String) throws -> Int {
        let maximum = view == "outline" ? 1000 : 200
        guard requested >= 0, requested <= maximum else {
            throw DemoWireError.invalidParams("itemLimit exceeds the requested view")
        }
        return requested == 0 ? 40 : requested
    }

    // MARK: thread/read and evener/thread/history/read

    /// server/appwire_read_handlers.go:260-305 with the hub's serving facts
    /// (appwire/types_history_serving.go:22-92): a live daemon serves every
    /// demo session, so the read is authoritative.
    func historyRead(_ params: ThreadReadParams, _ connection: Int) throws -> ThreadHistoryReadResponse {
        let read = try threadRead(params, connection)
        return ThreadHistoryReadResponse(
            thread: read.thread, latestExecutionTurnId: read.latestExecutionTurnId, olderCursor: read.olderCursor,
            requestGeneration: read.requestGeneration, bootGeneration: read.bootGeneration, epoch: read.epoch,
            snapshot: read.snapshot, overlay: read.overlay, authoritative: true, servedFrom: DemoValue.liveDaemon,
            asOf: DemoTime.rfc3339(nowMs), instanceId: read.thread.evener.instanceId)
    }

    func threadRead(_ params: ThreadReadParams, _ connection: Int) throws -> ThreadReadResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        if params.subscribe {
            if params.replaceSubscription { connections[connection]?.subscriptions = [] }
            let subscribed = connections[connection]?.subscriptions.insert(session.id).inserted ?? false
            // A new subscriber hears the session's standing warning once,
            // after this read's answer.
            if subscribed, let warning = session.standingWarning {
                outbox.append((connection, DemoWire.notification(.warning, warning)))
            }
        }
        var response = ThreadReadResponse(
            thread: wireThread(session), latestExecutionTurnId: session.turns.last?.id ?? "",
            requestGeneration: params.requestGeneration, bootGeneration: session.bootGeneration, epoch: 0,
            authoritative: true)
        if params.includeTurns {
            // The demo's short authored histories exercise the same older-page
            // path as a hub whose first response reaches its payload budget.
            let limit = try Self.itemLimit(params.itemLimit, view: params.itemsView)
            let page = window(session, before: nil, limit: params.itemsView == "outline" ? min(limit, 40) : limit)
            response.thread.turns = Self.turns(page.turns, view: params.itemsView)
            response.olderCursor = page.olderCursor
            response.snapshot = snapshot(session)
            response.overlay = session.overlay
        }
        return response
    }

    // MARK: Older pages

    /// server/history_read.go:488-517: items strictly older than the cursor,
    /// oldest first, as fragments; no next cursor on the last page.
    func turnsList(_ params: ThreadTurnsListParams) throws -> ThreadTurnsListResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        let before: ThreadItemPosition
        if !params.cursor.isEmpty {
            guard let cursor = DemoCursor(decoding: params.cursor), cursor.thread == session.ref,
                  cursor.incarnation == session.incarnation
            else { throw DemoWireError.transcriptCursorStale }
            before = cursor.before
        } else if let position = params.before {
            guard flattened(session).contains(where: { $0.item.position == position }) else {
                throw DemoWireError.transcriptCursorStale
            }
            before = position
        } else {
            // appwire/paging.go:177-182.
            throw DemoWireError.invalidParams("cursor or before is required for thread/turns/list")
        }
        let page = window(session, before: before, limit: try Self.itemLimit(params.itemLimit, view: params.itemsView))
        return ThreadTurnsListResponse(
            data: Self.turns(page.turns, view: params.itemsView), nextCursor: page.olderCursor, bootGeneration: session.bootGeneration, epoch: 0,
            snapshot: snapshot(session), authoritative: true)
    }

    func historyTurnsList(_ params: ThreadTurnsListParams) throws -> ThreadHistoryTurnsListResponse {
        let page = try turnsList(params)
        let session = try session(ref: params.ref, threadID: params.threadId)
        return ThreadHistoryTurnsListResponse(
            data: page.data, nextCursor: page.nextCursor, bootGeneration: page.bootGeneration, epoch: 0,
            snapshot: page.snapshot, authoritative: true, servedFrom: DemoValue.liveDaemon,
            asOf: DemoTime.rfc3339(nowMs), instanceId: session.instanceID, latestExecutionTurnId: session.turns.last?.id ?? "")
    }

    private static func turns(_ turns: [Turn], view: String) -> [Turn] {
        guard view == "outline" else { return turns }
        return turns.map { turn in
            var result = turn
            result.items = turn.items.map { item in
                var outline = item
                if item.type == "commandExecution", item.output.utf8.count > 512 {
                    outline.bodyBytes = item.output.utf8.count
                    outline.output = ""
                    outline.bodyOmitted = true
                } else if item.text.utf8.count > 16_384 {
                    outline.bodyBytes = item.text.utf8.count
                    outline.text = String(item.text.prefix(512))
                    outline.bodyOmitted = true
                }
                return outline
            }
            return result
        }
    }

    func historyItemsFetch(_ params: ThreadHistoryItemsFetchParams) throws -> ThreadHistoryItemsFetchResponse {
        let session = try session(ref: params.ref, threadID: "")
        guard params.incarnation == session.incarnation else { throw DemoWireError.transcriptCursorStale }
        let wanted = Set(params.positions)
        let items = flattened(session).map(\.item).filter { $0.position.map(wanted.contains) == true }
        return ThreadHistoryItemsFetchResponse(items: items,
            missingPositions: Array(wanted.subtracting(items.compactMap(\.position))),
            snapshot: snapshot(session), bootGeneration: session.bootGeneration)
    }

    /// Idempotent and scoped to the connection; an unknown ref still succeeds
    /// (cmd/evener-hub/app_rpc.go:1528-1546).
    func unsubscribe(_ params: ThreadUnsubscribeParams, _ connection: Int) -> EmptyResponse {
        if let session = try? session(ref: params.ref, threadID: params.threadId) {
            connections[connection]?.subscriptions.remove(session.id)
        }
        return EmptyResponse()
    }
}

/// An opaque older-page cursor: which history it belongs to and the position
/// it pages before. Clients only hand it back.
struct DemoCursor: Codable {
    let thread: String
    let incarnation: String
    let before: ThreadItemPosition

    init(thread: String, incarnation: String, before: ThreadItemPosition) {
        self.thread = thread
        self.incarnation = incarnation
        self.before = before
    }

    init?(decoding text: String) {
        var base64 = text.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        base64 += String(repeating: "=", count: (4 - base64.count % 4) % 4)
        guard let data = Data(base64Encoded: base64),
              let cursor = try? JSONDecoder().decode(DemoCursor.self, from: data)
        else { return nil }
        self = cursor
    }

    var encoded: String {
        DemoWire.encode(self).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }
}
