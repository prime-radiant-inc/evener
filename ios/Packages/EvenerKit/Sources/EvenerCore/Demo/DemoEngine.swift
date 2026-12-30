import AppWireTypes
import Foundation

// How a session's turn unfolds on the wire. The order follows the daemon's
// recorder and overlay (internal/appoverlay/overlay.go:406-696,
// server/appwire_record_events.go): status active, the input entry, streamed
// prose, the assistant entry with its tool calls in progress, each tool's
// overlay, the tool-results entry, overlay/end, and at the end the turn's
// final form and the resting status.

extension DemoWorld {
    // MARK: Driving time

    /// When the next beat, job line or self-started turn is due.
    func nextDue() -> Duration? {
        var due: Duration?
        func consider(_ instant: Duration?) {
            guard let instant else { return }
            due = min(due ?? instant, instant)
        }
        for session in sessions.values {
            if let playback = session.playback, !playback.blocked, !playback.isFinished { consider(playback.nextDue) }
            consider(cycleDue[session.id])
            for job in session.jobs where job.isRunning { consider(job.nextLineDue) }
        }
        return due
    }

    /// Plays everything due by now, in time order, then publishes the
    /// navigation changes it made.
    func advance() {
        let now = self.now
        while let due = nextDue(), due <= now {
            fireOne(at: due)
        }
        publish()
    }

    private func fireOne(at due: Duration) {
        let ordered = sessions.values.sorted { $0.id < $1.id }
        for session in ordered {
            if var playback = session.playback, !playback.blocked, !playback.isFinished, playback.nextDue == due {
                let beat = playback.beats[playback.index].beat
                playback.index += 1
                if !playback.isFinished { playback.nextDue = due + playback.beats[playback.index].delay }
                session.playback = playback
                apply(beat, to: session, at: wallMs(at: due))
                if session.playback?.isFinished == true { session.playback = nil }
                return
            }
            if cycleDue[session.id] == due {
                cycleDue[session.id] = nil
                startNextCycleTurn(session)
                return
            }
            for job in session.jobs where job.isRunning && job.nextLineDue == due {
                writeJobLine(job, of: session, at: wallMs(at: due))
                if job.isRunning { job.nextLineDue = due + job.lineInterval }
                return
            }
        }
    }

    // MARK: Starting turns

    /// Starts `script` now: its first beat (the turn and its input) is
    /// applied at once, so a mutation's answer already reflects it, and the
    /// rest plays on the clock.
    func play(_ script: DemoTurnScript, on session: DemoSession, clientMutationId: String = "") {
        var playback = DemoPlayback(script, clientMutationId: clientMutationId, startingAt: now)
        let first = playback.beats[0].beat
        playback.index = 1
        playback.nextDue = now + playback.beats[1].delay
        session.playback = playback
        apply(first, to: session, at: nowMs)
    }

    /// Records `script` as history that happened from `startMs`, with no
    /// notifications. Stops early, leaving the rest to play, when the turn
    /// blocks on an escalation. Returns the wall time it reached.
    @discardableResult
    func record(_ script: DemoTurnScript, on session: DemoSession, startMs: Int) -> Int {
        var playback = DemoPlayback(script, startingAt: .zero)
        var ms = startMs
        session.playback = playback
        while !playback.isFinished {
            let (delay, beat) = playback.beats[playback.index]
            ms += Int(delay.components.seconds) * 1000 + Int(delay.components.attoseconds / 1_000_000_000_000_000)
            playback.index += 1
            session.playback = playback
            apply(beat, to: session, at: ms)
            guard let current = session.playback else { break }
            playback = current
            if playback.blocked { return ms }
        }
        session.playback = nil
        return ms
    }

    func startNextCycleTurn(_ session: DemoSession) {
        guard var cycle = session.cycle, session.status != .working, !cycle.scripts.isEmpty else { return }
        let script = cycle.scripts[cycle.next % cycle.scripts.count]
        cycle.next += 1
        session.cycle = cycle
        play(script, on: session)
    }

    // MARK: Beats

    func apply(_ beat: DemoBeat, to session: DemoSession, at ms: Int) {
        noteActivity(session, at: ms)
        switch beat {
        case .beginTurn(let input, let clientMutationId):
            beginTurn(session, input: input, clientMutationId: clientMutationId, at: ms)
        case .beginRound(let round):
            let roundID = "r\(nextRoundNumber)"
            nextRoundNumber += 1
            session.playback?.round = DemoLiveRound(round: round, roundID: roundID)
            for item in round.preface {
                let prefix = item.type == DemoValue.steering ? "item_steering" : "item_compaction"
                emitTurn(session, items: recordEntry(session, [item], prefix: prefix, at: ms))
            }
        case .prose(let chunk):
            streamProse(chunk, in: session)
        case .recordAssistant:
            recordAssistant(session, at: ms)
        case .toolStart(let index):
            startTool(index, in: session, at: ms)
        case .escalate(let index):
            escalate(index, in: session)
        case .toolOutput(let index, let line):
            guard let key = toolOverlayKey(index, in: session) else { return }
            session.playback?.round?.toolOutput[index] += line
            appendOverlay(key, field: .output, line, in: session)
        case .toolEnd(let index):
            endTool(index, in: session, at: ms)
        case .recordResults:
            recordResults(session, at: ms)
        case .endRound:
            endRound(session)
        case .endTurn(let ending):
            endTurn(session, ending: ending, at: ms)
        }
    }

    private func beginTurn(_ session: DemoSession, input: DemoInput, clientMutationId: String, at ms: Int) {
        let turnID = "turn_m\(session.nextTurnNumber)"
        session.nextTurnNumber += 1
        session.turns.append(Turn(id: turnID, itemsView: .full, status: DemoValue.inProgress, startedAt: ms))
        session.activeTurnID = turnID
        session.status = .working
        session.failure = nil
        session.updatedAt = ms
        sendStatus(session)
        switch input {
        case .none:
            emitTurn(session, items: [])
        case .user(let text, let images, let actor):
            recordInput(session, text: text, images: images, actor: actor, clientMutationId: clientMutationId, at: ms)
        case .steering(let text, let kind):
            let items = recordEntry(session, [
                ThreadItem(type: DemoValue.steering, text: text, status: DemoValue.completed,
                           steeringKind: kind.rawValue),
            ], prefix: "item_steering", at: ms)
            emitTurn(session, items: items)
        }
    }

    /// Records the message as the turn's input entry.
    func recordInput(_ session: DemoSession, text: String, images: [InputItem], actor: SessionActor?,
                     clientMutationId: String, at ms: Int) {
        let items = recordEntry(session, [
            ThreadItem(actor: actor, type: DemoValue.userMessage, text: text, images: images, status: DemoValue.completed,
                       clientMutationId: clientMutationId),
        ], prefix: "item_user", at: ms)
        emitTurn(session, items: items)
    }

    /// Records the steering message into the running turn.
    func recordSteer(_ session: DemoSession, text: String, actor: SessionActor?, clientMutationId: String, at ms: Int) {
        let items = recordEntry(session, [
            ThreadItem(actor: actor, type: DemoValue.steering, text: text, status: DemoValue.completed,
                       source: DemoValue.userSource, clientMutationId: clientMutationId),
        ], prefix: "item_steering", at: ms)
        emitTurn(session, items: items)
    }

    private func streamProse(_ chunk: String, in session: DemoSession) {
        guard var round = session.playback?.round else { return }
        let key = "stream:\(round.roundID)/1:agentMessage"
        round.streamText += chunk
        if round.proseKey == nil {
            round.proseKey = key
            session.playback?.round = round
            let item = OverlayItem(
                key: key, kind: .stream, turnId: session.activeTurnID ?? "", roundId: round.roundID,
                streamId: "\(round.roundID)/1",
                item: ThreadItem(type: DemoValue.agentMessage, id: key, turnId: session.activeTurnID ?? "",
                                 text: chunk, status: DemoValue.inProgress, roundId: round.roundID))
            upsertOverlay(item, in: session)
        } else {
            session.playback?.round = round
            appendOverlay(key, field: .text, chunk, in: session)
        }
    }

    private func recordAssistant(_ session: DemoSession, at ms: Int) {
        guard var round = session.playback?.round else { return }
        var items: [ThreadItem] = []
        if let thinking = round.round.thinking {
            items.append(ThreadItem(type: DemoValue.reasoning, text: thinking, status: DemoValue.completed,
                                    roundId: round.roundID))
        }
        if let prose = round.round.prose {
            items.append(ThreadItem(type: DemoValue.agentMessage, text: prose, status: DemoValue.completed,
                                    roundId: round.roundID))
            session.lastMessage = String(prose.prefix(160))
        }
        let toolStart = items.count
        for (index, tool) in round.round.tools.enumerated() {
            items.append(ThreadItem(
                type: DemoValue.commandExecution, toolName: tool.name, callId: callID(round, index),
                argumentsJson: tool.arguments, description: tool.intent, status: DemoValue.inProgress, startedAt: ms,
                roundId: round.roundID))
        }
        guard !items.isEmpty else { return }
        let recorded = recordEntry(session, items, prefix: "item_assistant", at: ms) { item in
            item.type == DemoValue.commandExecution ? "item_tool" : item.type == DemoValue.reasoning
                ? "item_reasoning" : "item_assistant"
        }
        round.toolKeys = recorded[toolStart...].map(\.transcriptKey)
        round.toolOutput = Array(repeating: "", count: round.toolKeys.count)
        session.playback?.round = round
        emitTurn(session, items: recorded)
    }

    private func callID(_ round: DemoLiveRound, _ index: Int) -> String {
        "call_\(DemoIDs.hex(of: "\(round.roundID):\(index)", count: 20))"
    }

    private func toolOverlayKey(_ index: Int, in session: DemoSession) -> String? {
        guard let round = session.playback?.round, round.toolKeys.indices.contains(index) else { return nil }
        return "tool:\(round.toolKeys[index])"
    }

    private func startTool(_ index: Int, in session: DemoSession, at ms: Int) {
        guard let round = session.playback?.round, let key = toolOverlayKey(index, in: session) else { return }
        let tool = round.round.tools[index]
        session.latestIntent = tool.intent
        upsertOverlay(OverlayItem(
            key: key, kind: .tool, turnId: session.activeTurnID ?? "", roundId: round.roundID,
            callId: callID(round, index), historyKey: round.toolKeys[index],
            item: ThreadItem(type: DemoValue.commandExecution, id: key, turnId: session.activeTurnID ?? "",
                             toolName: tool.name, callId: callID(round, index), argumentsJson: tool.arguments,
                             description: tool.intent, status: DemoValue.inProgress, startedAt: ms,
                             roundId: round.roundID)), in: session)
    }

    /// The call is blocked by the sandbox until the person decides
    /// (agent/session_escalation.go:335-358).
    private func escalate(_ index: Int, in session: DemoSession) {
        guard let tool = session.playback?.round?.round.tools[index], let escalation = tool.escalation else { return }
        let number = nextEscalationNumber
        nextEscalationNumber += 1
        let request = SandboxEscalationRequested(
            threadId: session.id, ref: session.ref,
            escalationId: "esc_\(number)_\(DemoIDs.hex(of: "escalation:\(session.id):\(number)", count: 24))",
            mode: "workspace-write", tool: tool.name, kind: escalation.kind, deniedPath: escalation.deniedPath,
            requestedPath: escalation.deniedPath, command: escalation.command)
        session.escalations.append(request)
        session.playback?.blockingApproval = (request.escalationId, index, false)
        emit(.evenerSandboxEscalationRequested, request, toSubscribersOf: session.id)
    }

    /// Once the requests clear, only the blocked tool's decision controls playback.
    func settlePlaybackApproval(_ session: DemoSession, escalationID: String, approved: Bool) {
        guard var playback = session.playback, var blocked = playback.blockingApproval else { return }
        if blocked.id == escalationID { blocked.denied = !approved }
        if !session.escalations.isEmpty {
            playback.blockingApproval = blocked
            session.playback = playback
            return
        }
        if blocked.denied {
            // The remaining script assumes this action succeeded.
            recordResults(session, at: nowMs, deniedToolIndex: blocked.toolIndex)
            endRound(session)
            session.playback = nil
            endTurn(session, ending: .completed, at: nowMs)
            return
        }
        playback.blockingApproval = nil
        if !playback.isFinished { playback.nextDue = now + playback.beats[playback.index].delay }
        session.playback = playback
    }

    private func endTool(_ index: Int, in session: DemoSession, at ms: Int) {
        guard let round = session.playback?.round, let key = toolOverlayKey(index, in: session) else { return }
        let tool = round.round.tools[index]
        let failed = tool.error != nil
        var item = ThreadItem(type: DemoValue.commandExecution, id: key, turnId: session.activeTurnID ?? "",
                              toolName: tool.name, callId: callID(round, index), argumentsJson: tool.arguments,
                              description: tool.intent, output: failed ? "" : round.toolOutput[index], error: tool.error ?? "",
                              status: failed ? DemoValue.failed : DemoValue.completed, exitCode: tool.exitCode,
                              roundId: round.roundID)
        item.outputImages = failed || tool.outputImages.isEmpty ? nil : tool.outputImages
        upsertOverlay(OverlayItem(
            key: key, kind: .tool, turnId: session.activeTurnID ?? "", roundId: round.roundID,
            callId: callID(round, index), historyKey: round.toolKeys[index], item: item), in: session)
        if !failed, let job = tool.job { startJob(job, in: session, at: ms) }
    }

    private func recordResults(_ session: DemoSession, at ms: Int, deniedToolIndex: Int? = nil) {
        guard let round = session.playback?.round, !round.toolKeys.isEmpty else { return }
        let entry = takeEntry(session, at: ms)
        var updated: [ThreadItem] = []
        for (index, key) in round.toolKeys.enumerated() {
            let tool = round.round.tools[index]
            if tool.stillRunning { continue }
            let denied = index == deniedToolIndex
            let skipped = deniedToolIndex.map { index > $0 } ?? false
            let failed = tool.error != nil || denied
            let succeeded = !failed && !skipped
            updated += updateItem(key, in: session) { item in
                item.status = skipped ? DemoValue.interrupted : failed ? DemoValue.failed : DemoValue.completed
                item.output = succeeded ? tool.output : ""
                item.outputImages = succeeded && !tool.outputImages.isEmpty ? tool.outputImages : nil
                item.raw = succeeded ? tool.raw : .null
                item.error = skipped ? "" : denied ? tool.deniedError : tool.error ?? ""
                item.exitCode = denied || skipped ? nil : tool.exitCode
                item.outlineMeta = tool.summaryTarget.map { ThreadItemOutlineMeta(summaryTarget: $0) }
                item.completedAt = ms
                item.durationMs = ms - (item.startedAt ?? ms)
                item.completedAtEntry = entry
                item.version = entry
            }
            if let question = tool.question, succeeded {
                session.pendingAskCalls.append(PendingAskCall(turnId: session.activeTurnID ?? "",
                                                              callId: callID(round, index)))
                session.postedQuestions.append(question)
            }
        }
        emitTurn(session, items: updated)
    }

    private func endRound(_ session: DemoSession) {
        guard let round = session.playback?.round else { return }
        session.overlay.removeAll { $0.roundId == round.roundID && $0.kind != .notice }
        emit(.overlayEnd, OverlayEndParams(threadId: session.id, ref: session.ref, roundId: round.roundID),
             toSubscribersOf: session.id)
        session.playback?.round = nil
    }

    private func endTurn(_ session: DemoSession, ending: DemoEnding, at ms: Int) {
        guard let index = session.turns.lastIndex(where: { $0.id == session.activeTurnID }) else { return }
        var items: [ThreadItem] = []
        session.turns[index].completedAt = ms
        session.turns[index].durationMs = ms - (session.turns[index].startedAt ?? ms)
        session.workMillis += session.turns[index].durationMs ?? 0
        switch ending {
        case .completed, .awaitingAnswer:
            session.turns[index].status = DemoValue.completed
        case .failed(let failure):
            // A failed turn carries its error and a systemMessage item
            // (internal/apptranscript/apptranscript.go:333-360, 707-728).
            items = recordEntry(session, [
                ThreadItem(type: DemoValue.systemMessage, text: failure.message, description: failure.title,
                           error: failure.message, status: DemoValue.failed, eventKind: .error),
            ], prefix: "item_turn_failure", at: ms)
            session.turns[index].status = DemoValue.failed
            session.turns[index].error = TurnError(
                message: failure.message, title: failure.title, hint: failure.hint,
                cause: DiagnosticCause(kind: "provider", provider: failure.provider, status: failure.status))
        }
        emitTurn(session, items: items)

        let ended = session.activeTurnID ?? ""
        session.activeTurnID = nil
        session.turnEndedAt = ms
        session.updatedAt = ms
        switch ending {
        case .completed:
            session.status = .idle
            session.pendingAskCalls = []
            session.postedQuestions = []
        case .awaitingAnswer:
            session.status = .awaiting
            session.askRevision += 1
            // The first pending question, as thread.evener.pendingQuestion
            // names it (appwire/types_thread.go:387).
            if let call = session.pendingAskCalls.first, let question = session.postedQuestions.first {
                session.pendingQuestion = PendingQuestion(
                    question: question.question, options: question.options, count: session.postedQuestions.count,
                    turnId: call.turnId, callId: call.callId, complete: true)
            }
        case .failed(let failure):
            session.status = .failed
            session.failure = ThreadFailure(
                title: failure.title,
                cause: DiagnosticCause(kind: "provider", provider: failure.provider, status: failure.status))
        }
        sendStatus(session, endedTurnID: ended)
        afterTurnEnded(session)
    }

    /// Runs the next queued message, or schedules the session's next
    /// self-started turn.
    func afterTurnEnded(_ session: DemoSession) {
        if session.status == .idle, !session.queue.isEmpty {
            let entry = session.queue.removeFirst()
            session.queueRevision += 1
            sendQueue(session, consumed: [entry.clientMutationId])
            let input = DemoInput.user(entry.text, actor: entry.actor)
            let script = replyScript(for: session, to: entry.text, input: input)
            play(script, on: session, clientMutationId: entry.clientMutationId)
            return
        }
        if session.status == .idle, let cycle = session.cycle {
            cycleDue[session.id] = now + cycle.idleGap
        }
    }

    // MARK: Interrupting

    /// Ends the running turn as interrupted: unfinished calls are
    /// interrupted, the round's overlay ends, and the session rests idle.
    func interrupt(_ session: DemoSession, at ms: Int) -> String {
        let turnID = session.activeTurnID ?? ""
        if let round = session.playback?.round {
            let entry = takeEntry(session, at: ms)
            var updated: [ThreadItem] = []
            for key in round.toolKeys {
                updated += updateItem(key, in: session) { item in
                    guard item.status == DemoValue.inProgress else { return }
                    item.status = DemoValue.interrupted
                    item.version = entry
                }
            }
            emitTurn(session, items: updated)
            endRound(session)
        }
        for escalation in session.escalations {
            emit(.evenerSandboxEscalationResolved, SandboxEscalationResolved(
                threadId: session.id, ref: session.ref, escalationId: escalation.escalationId),
                 toSubscribersOf: session.id)
        }
        session.escalations = []
        session.playback = nil
        session.cycle = nil
        cycleDue[session.id] = nil
        if let index = session.turns.lastIndex(where: { $0.id == turnID }) {
            session.turns[index].status = DemoValue.interrupted
            session.turns[index].completedAt = ms
            session.turns[index].durationMs = ms - (session.turns[index].startedAt ?? ms)
            emitTurn(session, items: [])
        }
        session.activeTurnID = nil
        session.status = .idle
        session.turnEndedAt = ms
        session.updatedAt = ms
        sendStatus(session, endedTurnID: turnID)
        return turnID
    }

    // MARK: Recording

    /// Takes the next transcript entry number for an entry that only updates
    /// items already recorded, such as tool results.
    private func takeEntry(_ session: DemoSession, at ms: Int) -> UInt {
        session.entryCount += 1
        let entry = UInt(session.entryCount)
        if let index = session.turns.lastIndex(where: { $0.id == session.activeTurnID }) {
            session.turns[index].version = entry
        }
        return entry
    }

    /// Records one transcript entry in the running turn and returns its
    /// items as recorded: keyed `apptranscript-item-v2:<turn>:<ordinal>:<part>`
    /// at position {entry: ordinal + 1, item: part}
    /// (internal/transcriptindex/key.go:33-38), with the producer's
    /// `<prefix>_<entry>[_<part>]` id (internal/apptranscript/apptranscript.go:646-1062).
    @discardableResult
    func recordEntry(_ session: DemoSession, _ items: [ThreadItem], prefix: String, at ms: Int,
                     prefixFor: ((ThreadItem) -> String)? = nil) -> [ThreadItem] {
        guard let turnIndex = session.turns.lastIndex(where: { $0.id == session.activeTurnID }) else { return [] }
        let ordinal = session.entryCount
        let entry = UInt(ordinal + 1)
        session.entryCount += 1
        let turnID = session.turns[turnIndex].id
        let single = items.count == 1 && prefixFor == nil
        let recorded = items.enumerated().map { part, original in
            var item = original
            let itemPrefix = prefixFor?(item) ?? prefix
            item.id = single && prefix != "item_assistant" ? "\(itemPrefix)_\(entry)" : "\(itemPrefix)_\(entry)_\(part)"
            item.transcriptKey = "apptranscript-item-v2:\(turnID):\(ordinal):\(part)"
            item.position = ThreadItemPosition(entry: entry, item: UInt(part))
            item.turnId = turnID
            item.version = entry
            if item.startedAt == nil, item.type != DemoValue.commandExecution { item.startedAt = ms }
            return item
        }
        session.turns[turnIndex].items += recorded
        session.turns[turnIndex].version = entry
        session.snapshotLength += recorded.reduce(0) { $0 + DemoWire.encode($1).count }
        return recorded
    }

    /// Changes one recorded item in place and returns its new form.
    private func updateItem(_ key: String, in session: DemoSession, _ change: (inout ThreadItem) -> Void)
        -> [ThreadItem]
    {
        for turnIndex in session.turns.indices.reversed() {
            if let itemIndex = session.turns[turnIndex].items.firstIndex(where: { $0.transcriptKey == key }) {
                change(&session.turns[turnIndex].items[itemIndex])
                session.snapshotLength += 64
                return [session.turns[turnIndex].items[itemIndex]]
            }
        }
        return []
    }

    // MARK: Notifications

    /// `history/updated` with the running turn's scalars and the changed
    /// items (appwire/types_turn.go:596-607).
    func emitTurn(_ session: DemoSession, items: [ThreadItem]) {
        let turnID = session.activeTurnID ?? session.turns.last?.id
        guard let turn = session.turns.last(where: { $0.id == turnID }) else { return }
        var scalars = turn
        scalars.items = []
        scalars.itemsView = .full
        emit(.historyUpdated, HistoryUpdatedParams(
            threadId: session.id, ref: session.ref, bootGeneration: session.bootGeneration, epoch: 0,
            snapshot: snapshot(session), turns: [scalars], items: items), toSubscribersOf: session.id)
    }

    func snapshot(_ session: DemoSession) -> SnapshotIdentity {
        SnapshotIdentity(incarnation: session.incarnation, length: session.snapshotLength)
    }

    private func upsertOverlay(_ item: OverlayItem, in session: DemoSession) {
        if let index = session.overlay.firstIndex(where: { $0.key == item.key }) {
            session.overlay[index] = item
        } else {
            session.overlay.append(item)
        }
        emit(.overlayUpserted, OverlayUpsertedParams(
            threadId: session.id, ref: session.ref, bootGeneration: session.bootGeneration, item: item),
             toSubscribersOf: session.id)
    }

    private func appendOverlay(_ key: String, field: OverlayDeltaField, _ delta: String, in session: DemoSession) {
        if let index = session.overlay.firstIndex(where: { $0.key == key }) {
            if field == .output {
                session.overlay[index].item.output += delta
            } else {
                session.overlay[index].item.text += delta
            }
        }
        emit(.overlayDelta, OverlayDeltaParams(threadId: session.id, ref: session.ref, key: key, field: field,
                                               delta: delta), toSubscribersOf: session.id)
    }

    /// `thread/status/changed` as a root frame carries it: the status, the
    /// capabilities computed from it, and askPending
    /// (server/appwire_status_stamps.go, appwire_record_events.go:255-300).
    func sendStatus(_ session: DemoSession, endedTurnID: String = "") {
        emit(.threadStatusChanged, ThreadStatusChangedParams(
            threadId: session.id, ref: session.ref, status: ThreadStatus(type: session.status.threadStatus),
            askPending: session.askPending, capabilities: capabilities(session),
            activeTurnId: session.activeTurnID ?? "", endedTurnId: endedTurnID), toSubscribersOf: session.id)
    }

    /// `thread/queueChanged`, and the whole set of inputs that still wait, which
    /// goes without the bytes of its images.
    func sendQueue(_ session: DemoSession, consumed: [String] = []) {
        emit(.threadQueueChanged, ThreadQueueChangedParams(
            threadId: session.id, ref: session.ref, queue: queueState(session),
            consumedClientMutationIds: consumed), toSubscribersOf: session.id)
        var waiting = pendingMutations(session)
        for index in waiting.indices {
            for item in waiting[index].input.indices { waiting[index].input[item].data = Data() }
        }
        emit(.threadPendingMutationsChanged, PendingMutationsChangedParams(
            threadId: session.id, ref: session.ref, pendingMutations: waiting), toSubscribersOf: session.id)
    }

    private func noteActivity(_ session: DemoSession, at ms: Int) {
        var target: DemoSession? = session
        while let current = target {
            current.activity.append(ms)
            current.activity.removeAll { $0 < ms - 7 * 60_000 }
            target = current.parentID.flatMap { sessions[$0] }
        }
    }

    // MARK: Jobs

    private func startJob(_ script: DemoJobScript, in session: DemoSession, at ms: Int) {
        let jobID = "job_\(DemoIDs.hex(of: "job:\(session.id):\(session.jobs.count)", count: 12))"
        let row = JobActivityJob(
            jobId: jobID, ownerSessionId: session.id, ownerRef: session.ref, transcriptRef: "job:\(jobID)",
            type: "shell", status: JobStatus.running.rawValue, background: true, hasOutput: false,
            description: script.intent, command: script.command, startedAt: DemoTime.rfc3339Seconds(ms))
        let job = DemoJob(row: row, intent: script.intent, lines: script.lines, startsAt: now + script.interval,
                          lineInterval: script.interval, exitCode: script.exitCode)
        session.jobs.append(job)
        emit(.evenerJobStarted, EvenerJobParams(threadId: session.id, ref: session.ref, job: jobInfo(job)),
             toSubscribersOf: session.id)
        activityChanged(session, .jobs)
    }

    private func writeJobLine(_ job: DemoJob, of session: DemoSession, at ms: Int) {
        noteActivity(session, at: ms)
        guard !job.pendingLines.isEmpty else { return }
        job.output += job.pendingLines.removeFirst()
        job.row.outputBytes = job.output.utf8.count
        job.row.hasOutput = true
        job.row.lastOutputAt = DemoTime.rfc3339Seconds(ms)
        guard job.pendingLines.isEmpty else { return }
        // A finished job (agent/jobs_activity.go:1856-1896; appwire/lifecycle.go:232-239, 749-752).
        let succeeded = job.finalExitCode == 0
        job.row.status = succeeded ? JobStatus.completed.rawValue : JobStatus.commandExitedNonzero.rawValue
        job.row.outcome = succeeded ? "success" : "failure"
        job.row.terminal = true
        job.row.exitCode = job.finalExitCode
        job.row.endedAt = DemoTime.rfc3339Seconds(ms)
        emit(.evenerJobFinished, EvenerJobParams(threadId: session.id, ref: session.ref, job: jobInfo(job)),
             toSubscribersOf: session.id)
        activityChanged(session, .jobs)
    }

    /// The job as `evener/job/started` and `/finished` carry it
    /// (appwire/types_thread.go:810-835).
    func jobInfo(_ job: DemoJob) -> EvenerJobInfo {
        EvenerJobInfo(
            jobId: job.row.jobId, jobType: job.row.type, status: job.row.status, exitCode: job.row.exitCode,
            outputBytes: job.row.outputBytes, transcriptRef: job.row.transcriptRef, background: true,
            command: job.row.command, intent: job.intent)
    }

    /// `evener/thread/activity/changed`, once per session from the owner up
    /// to its root (server/appwire_session_activity.go:135-154).
    func activityChanged(_ owner: DemoSession, _ resource: SessionActivityResource) {
        var target: DemoSession? = owner
        while let current = target {
            emit(.evenerThreadActivityChanged, SessionActivityChangedParams(
                threadId: current.id, ref: current.ref, sessionId: owner.id, resources: [.summary, resource]),
                 toSubscribersOf: current.id)
            target = current.parentID.flatMap { sessions[$0] }
        }
    }
}
