import AppWireTypes
import CryptoKit
import Foundation

/// A mutation answer that carries a receipt, so a replay can say so.
protocol DemoReceipted: Codable {
    var receipt: MutationReceipt { get set }
}

extension TurnStartResponse: DemoReceipted {}
extension TurnSteerResponse: DemoReceipted {}
extension TurnQueueResponse: DemoReceipted {}
extension TurnDrainAsSteerResponse: DemoReceipted {}
extension TurnPromoteQueuedAsSteerResponse: DemoReceipted {}
extension TurnCancelQueuedResponse: DemoReceipted {}
extension TurnInterruptResponse: DemoReceipted {}
extension ThreadClearResponse: DemoReceipted {}

// The retry-safe turn mutations. Admission follows the daemon: both ids are
// required (server/appwire_thread_settings.go:170-185), a resent id replays
// its stored answer as `replayed` and a reused id with another payload is
// refused (agent/session_client_mutation.go:25-71,
// session_client_mutation_queue.go:1492-1499), and a refusal the session
// journals carries `cause` (session_client_mutation_queue.go:581-606).
extension DemoWorld {
    private func admit<R: DemoReceipted>(
        _ method: String, _ params: some Encodable, clientMutationId: String, expectedInstanceId: String,
        session: DemoSession, _ body: () throws -> R
    ) throws -> R {
        let id = clientMutationId.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !id.isEmpty, !expectedInstanceId.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw DemoWireError.invalidParams("clientMutationId and expectedInstanceId are required")
        }
        let fingerprint = DemoWire.fingerprint(params)
        if let stored = session.mutations[clientMutationId] {
            guard stored.method == method, stored.fingerprint == fingerprint else {
                throw DemoWireError.mutationIDReused
            }
            var replay = try stored.result.decode(R.self)
            replay.receipt.disposition = .replayed
            return replay
        }
        guard expectedInstanceId == session.instanceID else {
            throw DemoWireError.mutationRefused("thread instance is stale", clientMutationId: clientMutationId,
                                                journaled: false)
        }
        let result = try body()
        session.mutations[clientMutationId] = DemoStoredMutation(
            method: method, fingerprint: fingerprint, result: try JSONValue(encoding: result), receipt: result.receipt)
        return result
    }

    private func receipt(_ session: DemoSession, _ clientMutationId: String, turnID: String = "",
                         queueEntryIDs: [String] = [], state: MutationProjectionState,
                         consumed: [String] = []) -> MutationReceipt {
        MutationReceipt(
            clientMutationId: clientMutationId, disposition: .applied, threadId: session.id, instanceId: session.instanceID,
            turnId: turnID, queueEntryIds: queueEntryIDs, projectionState: state, consumedClientMutationIds: consumed)
    }

    /// The text and images of a client's input items.
    func content(of input: [InputItem], in session: DemoSession) -> (text: String, images: [InputItem]) {
        let text = input.compactMap { item -> String? in
            switch item.type {
            case DemoValue.textInput: item.text
            case InputItemTypeValue.command, InputItemTypeValue.skill: "/" + item.name
            case InputItemTypeValue.file: item.name
            default: nil
            }
        }.joined(separator: "\n")
        // Images arrive as "image" or "input_image" (cmd/evener-hub/appwire_validation.go:56)
        // and are recorded by reference to the session's image route
        // (cmd/evener-hub/output_images.go:314-342).
        let images = input.filter { $0.type == "image" || $0.type == DemoValue.imageInput }.map { item in
            let sha = SHA256.hash(data: item.data).map { String(format: "%02x", $0) }.joined()
            let path = "/s/\(session.id)/images/\(sha)"
            // The hub keeps the bytes and serves them back at the route it
            // recorded (cmd/evener-hub/web_workspace.go:29-34).
            self.images[path] = item.data
            return InputItem(type: DemoValue.imageInput, url: path, mediaType: item.mediaType, name: item.name)
        }
        return (text, images)
    }

    /// Starts a turn for the person's words: the answer to a pending
    /// question, a retry after a failure, or a new request.
    private func startTurn(_ session: DemoSession, text: String, images: [InputItem], clientMutationId: String) {
        var script = replyScript(for: session, to: text, input: .user(text, images: images))
        if session.status == .failed, var retry = session.afterRetry {
            retry.input = .user(text, images: images)
            script = retry
            session.afterRetry = nil
        }
        if session.askPending {
            // Admitting the person's message clears the pending ask
            // (agent/session_tools_ask.go:240-338).
            session.pendingQuestion = nil
            session.pendingAskCalls = []
            session.postedQuestions = []
            session.askRevision += 1
            if var answer = session.afterAnswer {
                answer.input = .user(text, images: images)
                script = answer
                session.afterAnswer = nil
            }
        }
        play(script, on: session, clientMutationId: clientMutationId)
    }

    func clearThread(_ params: ThreadClearParams) throws -> ThreadClearResponse {
        let session = try session(ref: params.ref)
        return try admit(WireMethod.threadClear.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            guard session.isLive, session.activeTurnID == nil, session.queue.isEmpty,
                  !session.askPending, !session.approvalPending else {
                throw DemoWireError.mutationRefused("Thread has unresolved work", clientMutationId: params.clientMutationId, journaled: true)
            }
            session.clearCount += 1
            session.incarnation = DemoIDs.hex(of: session.instanceID, count: 16)
            session.turns = []
            session.overlay = []
            session.contextUsed = 0
            session.entryCount = 0
            session.snapshotLength = 0
            session.lastMessage = ""
            session.goal = nil
            return ThreadClearResponse(thread: wireThread(session), ref: session.ref,
                                       receipt: receipt(session, params.clientMutationId, state: .reflected))
        }
    }

    // MARK: turn/start, turn/steer, turn/queue

    func turnStart(_ params: TurnStartParams) throws -> TurnStartResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        return try admit(WireMethod.turnStart.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            guard session.status != .working, session.isLive else {
                throw DemoWireError.mutationRefused("turn is already active",
                                                    clientMutationId: params.clientMutationId, journaled: true)
            }
            let (text, images) = content(of: params.input, in: session)
            startTurn(session, text: text, images: images, clientMutationId: params.clientMutationId)
            let turnID = session.activeTurnID ?? ""
            // The turn in a start receipt has an empty itemsView
            // (agent/session_client_mutation.go:695-817).
            return TurnStartResponse(
                turn: Turn(id: turnID, itemsView: TurnItemsView(rawValue: ""), status: DemoValue.inProgress),
                receipt: receipt(session, params.clientMutationId, turnID: turnID, state: .pending))
        }
    }

    /// Steering lands in the running turn. With no turn running, the demo
    /// starts one with it.
    func turnSteer(_ params: TurnSteerParams) throws -> TurnSteerResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        return try admit(WireMethod.turnSteer.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            let (text, images) = content(of: params.input, in: session)
            steer(session, text: text, images: images, clientMutationId: params.clientMutationId)
            return TurnSteerResponse(receipt: receipt(
                session, params.clientMutationId, turnID: session.activeTurnID ?? "", state: .pending))
        }
    }

    private func steer(_ session: DemoSession, text: String, images: [InputItem], clientMutationId: String) {
        if session.status == .working {
            recordSteer(session, text: text, clientMutationId: clientMutationId, at: nowMs)
        } else {
            startTurn(session, text: text, images: images, clientMutationId: clientMutationId)
        }
    }

    func turnQueue(_ params: TurnQueueParams) throws -> TurnQueueResponse {
        let session = try session(ref: params.ref, threadID: "")
        return try admit(WireMethod.turnQueue.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            let entryID = "queue_\(session.nextQueueNumber)"
            session.nextQueueNumber += 1
            session.queue.append(DemoQueueEntry(
                id: entryID, clientMutationId: params.clientMutationId,
                text: content(of: params.input, in: session).text, input: params.input))
            session.queueRevision += 1
            emit(.threadQueueChanged, ThreadQueueChangedParams(
                threadId: session.id, ref: session.ref, queue: queueState(session)), toSubscribersOf: session.id)
            if session.status != .working { afterTurnEnded(session) }
            return TurnQueueResponse(receipt: receipt(
                session, params.clientMutationId, queueEntryIDs: [entryID], state: .pending))
        }
    }

    // MARK: Queue edits

    func turnDrainAsSteer(_ params: TurnDrainAsSteerParams) throws -> TurnDrainAsSteerResponse {
        let session = try session(ref: params.ref, threadID: "")
        return try admit(WireMethod.turnDrainAsSteer.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            guard params.expectedQueueRevision == session.queueRevision else {
                throw DemoWireError.mutationRefused("queue revision changed",
                                                    clientMutationId: params.clientMutationId, journaled: true)
            }
            let extra = content(of: params.input, in: session)
            guard !session.queue.isEmpty || !extra.text.isEmpty else {
                throw DemoWireError.mutationRefused("queue is empty", clientMutationId: params.clientMutationId,
                                                    journaled: true)
            }
            let consumed = session.queue.map(\.clientMutationId)
            // Entries join with a blank line (docs/appwire-protocol.md,
            // "Explicit skill and command input").
            let text = (session.queue.map(\.text) + (extra.text.isEmpty ? [] : [extra.text])).joined(separator: "\n\n")
            session.queue = []
            session.queueRevision += 1
            emit(.threadQueueChanged, ThreadQueueChangedParams(
                threadId: session.id, ref: session.ref, queue: queueState(session),
                consumedClientMutationIds: consumed), toSubscribersOf: session.id)
            steer(session, text: text, images: extra.images, clientMutationId: params.clientMutationId)
            return TurnDrainAsSteerResponse(receipt: receipt(
                session, params.clientMutationId, turnID: session.activeTurnID ?? "", state: .pending,
                consumed: consumed))
        }
    }

    private func queueEntry(_ session: DemoSession, index: Int, expectedEntryID: String, clientMutationId: String)
        throws -> DemoQueueEntry
    {
        guard session.queue.indices.contains(index), session.queue[index].id == expectedEntryID else {
            throw DemoWireError.mutationRefused("queued entry changed", clientMutationId: clientMutationId,
                                                journaled: true)
        }
        return session.queue[index]
    }

    func turnPromoteQueuedAsSteer(_ params: TurnPromoteQueuedAsSteerParams) throws
        -> TurnPromoteQueuedAsSteerResponse
    {
        let session = try session(ref: params.ref, threadID: "")
        return try admit(WireMethod.turnPromoteQueuedAsSteer.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            let entry = try queueEntry(session, index: params.index, expectedEntryID: params.expectedEntryId,
                                       clientMutationId: params.clientMutationId)
            session.queue.remove(at: params.index)
            session.queueRevision += 1
            emit(.threadQueueChanged, ThreadQueueChangedParams(
                threadId: session.id, ref: session.ref, queue: queueState(session),
                consumedClientMutationIds: [entry.clientMutationId]), toSubscribersOf: session.id)
            steer(session, text: entry.text, images: [], clientMutationId: params.clientMutationId)
            return TurnPromoteQueuedAsSteerResponse(receipt: receipt(
                session, params.clientMutationId, turnID: session.activeTurnID ?? "", state: .pending,
                consumed: [entry.clientMutationId]))
        }
    }

    func turnCancelQueued(_ params: TurnCancelQueuedParams) throws -> TurnCancelQueuedResponse {
        let session = try session(ref: params.ref, threadID: "")
        return try admit(WireMethod.turnCancelQueued.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            let entry = try queueEntry(session, index: params.index, expectedEntryID: params.expectedEntryId,
                                       clientMutationId: params.clientMutationId)
            session.queue.remove(at: params.index)
            session.queueRevision += 1
            emit(.threadQueueChanged, ThreadQueueChangedParams(
                threadId: session.id, ref: session.ref, queue: queueState(session)), toSubscribersOf: session.id)
            // The receipt names the entry that left
            // (agent/session_client_mutation_queue.go AcceptClientMutationCancelQueued).
            return TurnCancelQueuedResponse(
                removedText: entry.text,
                receipt: receipt(session, params.clientMutationId, queueEntryIDs: [entry.id], state: .removed))
        }
    }

    // MARK: turn/interrupt

    func turnInterrupt(_ params: TurnInterruptParams) throws -> TurnInterruptResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        return try admit(WireMethod.turnInterrupt.name, params, clientMutationId: params.clientMutationId,
                         expectedInstanceId: params.expectedInstanceId, session: session) {
            guard session.status == .working else {
                // agent/session_client_mutation.go:1401.
                throw DemoWireError.mutationRefused("session is not processing",
                                                    clientMutationId: params.clientMutationId, journaled: true)
            }
            let turnID = interrupt(session, at: nowMs)
            return TurnInterruptResponse(receipt: receipt(
                session, params.clientMutationId, turnID: turnID, state: .reflected))
        }
    }

    // MARK: Approvals

    /// The accepted decision becomes history before the waiting call resumes.
    func escalationResolve(_ params: SandboxEscalationResolveParams) throws -> EmptyResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        guard let index = session.escalations.firstIndex(where: { $0.escalationId == params.escalationId }) else {
            throw DemoWireError(
                code: DemoWireError.conflictCode,
                message: "sandbox escalation \"\(params.escalationId)\" is not pending (unknown or already resolved)",
                data: ErrorData(evenerErrorInfo: .conflict))
        }
        let request = session.escalations.remove(at: index)
        let text = params.approve
            ? "Allowed \(request.tool) to access \(request.deniedPath)"
            : "Denied \(request.tool) access to \(request.deniedPath)"
        let decision = ThreadItem(
            type: DemoValue.systemMessage, text: text, description: "Approval", status: DemoValue.completed,
            raw: .object(["approvalDecision": .object([
                "escalationId": .string(request.escalationId),
                "approved": .bool(params.approve),
                "tool": .string(request.tool),
                "kind": .string(request.kind),
                "deniedPath": .string(request.deniedPath),
            ])]), eventKind: .approvalDecision)
        emitTurn(session, items: recordEntry(session, [decision], prefix: "item_approval_decision", at: nowMs))
        emit(.evenerSandboxEscalationResolved, SandboxEscalationResolved(
            threadId: session.id, ref: session.ref, escalationId: params.escalationId), toSubscribersOf: session.id)
        if session.escalations.isEmpty {
            resumeAfterEscalation(session, approved: params.approve)
        }
        return EmptyResponse()
    }

    // MARK: evener/mutation/status

    /// Receipts of the named mutations the session settled, always as
    /// applied; unknown ids are left out (agent/session_client_mutation.go:641-676,
    /// cmd/evener-hub/app_mutation_status.go:23-53).
    func mutationStatus(_ params: MutationStatusParams) throws -> MutationStatusResponse {
        let session = try session(ref: params.ref, threadID: params.threadId)
        guard params.clientMutationIds.count <= 64 else {
            throw DemoWireError.invalidParams("at most 64 clientMutationIds")
        }
        return MutationStatusResponse(receipts: params.clientMutationIds.compactMap { session.mutations[$0]?.receipt })
    }
}
