import AppWire
import AppWireTypes
import EvenerMarkdown
import Foundation
import Synchronization
import Testing
@testable import EvenerCore

@Suite(.timeLimit(.minutes(1)))
struct DemoHubTests {
    // MARK: Handshake

    @Test func theHandshakeAnswersWithTheCurrentProtocolAndTheHubsFeatures() async throws {
        let h = try await DemoHarness()
        let initialize = h.client.initialize
        #expect(initialize.protocolVersion == WireProtocol.version)
        #expect(initialize.features.threadStartIdempotency)
        #expect(initialize.features.mutationStatusV1)
        #expect(initialize.features.turnSteer)
        let navigation = try #require(initialize.navigation)
        #expect(navigation.version == 1)
        #expect(navigation.readVersions == [3])
        #expect(!navigation.generationId.isEmpty)
        _ = try await h.client.call(.ping, NoParams())
    }

    @Test func anUnknownMethodGetsTheHubsMethodNotFoundError() async throws {
        let h = try await DemoHarness()
        let unknown = WireMethod<NoParams, EmptyResponse>("evener/not/a/method")
        do {
            _ = try await h.client.call(unknown, NoParams())
            Issue.record("an unknown method was answered")
        } catch let error as WireCallError {
            #expect(error.code == -32601)
            #expect(error.evenerErrorInfo == ErrorInfo.methodNotFound.rawValue)
        }
    }

    // MARK: Navigation

    /// The view scope a reader keys a resource by
    /// (cmd/evener-hub/navigation_cache.go:70-89).
    private func scope(_ kind: String, projectKey: String = "", tier: String = "", offset: UInt, limit: UInt) -> String {
        func b64(_ text: String) -> String {
            Data(text.utf8).base64EncodedString().replacingOccurrences(of: "+", with: "-")
                .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        }
        return "nav3/\(kind)///\(b64(projectKey))/\(b64(tier))/\(offset)/\(limit)"
    }

    @Test func everyNavigationResourceIsASnapshotTheReaderAccepts() async throws {
        let h = try await DemoHarness()
        let generation = try #require(h.client.initialize.navigation).generationId
        let (_, catalog) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "catalog", catalog: "projects", offset: 0, limit: 100))
        let project = try #require(catalog.entities.first).value.decode(NavigationProjectSummary.self)

        let reads: [(NavigationReadParams, scope: String, slot: String, metadataKeys: Set<String>)] = [
            (NavigationReadParams(representationVersion: 3, resource: "manifest"),
             "nav3/manifest/////0/0", "manifest",
             ["generation_id", "revision", "sources", "attentionSummary", "sections", "catalogs"]),
            (NavigationReadParams(representationVersion: 3, resource: "section", section: "live", offset: 0, limit: 50),
             scope("live", offset: 0, limit: 50), "sessions",
             ["generation_id", "revision", "offset", "limit", "remaining", "truncated"]),
            (NavigationReadParams(representationVersion: 3, resource: "section", section: "needs_you", offset: 0,
                                  limit: 50),
             scope("needs_you", offset: 0, limit: 50), "sessions",
             ["generation_id", "revision", "offset", "limit", "remaining", "truncated"]),
            (NavigationReadParams(representationVersion: 3, resource: "pin_catalog", offset: 0, limit: 100),
             scope("pin_catalog", offset: 0, limit: 100), "pin_sections",
             ["generation_id", "revision", "offset", "limit", "remaining"]),
            (NavigationReadParams(representationVersion: 3, resource: "catalog", catalog: "projects", offset: 0,
                                  limit: 100),
             scope("projects", offset: 0, limit: 100), "projects",
             ["generation_id", "revision", "offset", "limit", "remaining"]),
            (NavigationReadParams(representationVersion: 3, resource: "project_page", projectKey: project.key,
                                  tier: "current", offset: 0, limit: 20),
             scope("project_page", projectKey: project.key, tier: "current", offset: 0, limit: 20), "sessions",
             ["generation_id", "revision", "key", "tier", "offset", "limit", "remaining", "truncated"]),
        ]
        for (params, expectedScope, slot, keys) in reads {
            let (response, snapshot) = try await h.client.navigation(params)
            #expect(response.status == "ok")
            #expect(response.representation == .snapshot)
            #expect(response.generationId == generation)
            #expect(response.revision >= 1)
            #expect(!response.etag.isEmpty)
            #expect(response.base == nil)

            guard case .object(let metadata) = snapshot.metadata else {
                Issue.record("metadata is not an object")
                continue
            }
            #expect(Set(metadata.keys) == keys)
            #expect(metadata["generation_id"]?.stringValue == generation)
            #expect(metadata["revision"]?.intValue == Int64(response.revision))
            if let limit = params.limit {
                #expect(metadata["limit"]?.intValue == Int64(limit))
                #expect(metadata["offset"]?.intValue == 0)
            }

            let roots = snapshot.containers.filter { $0.owner.kind == "resource_root" }
            #expect(roots.count == 1)
            #expect(roots.first?.key == "\(expectedScope)/root/\(slot)")
            #expect(roots.first?.owner.slot == slot)
            let entityKeys = Set(snapshot.entities.map(\.key))
            #expect(entityKeys.count == snapshot.entities.count)
            for entity in snapshot.entities {
                let suffix = entity.key.dropFirst("\(expectedScope)/entity/".count)
                #expect(entity.key.hasPrefix("\(expectedScope)/entity/"))
                #expect(suffix.count == 64 && suffix.allSatisfy(\.isHexDigit))
                guard entity.kind == "session" else { continue }
                let row = try entity.value.decode(NavigationSessionSummary.self)
                #expect(row.children.isEmpty)
                let owned = snapshot.containers.filter { $0.owner.entityKey == entity.key }
                #expect(owned.map(\.key) == ["\(entity.key)/children"])
                #expect(owned.first?.children.isEmpty == true)
            }
            for root in roots {
                #expect(root.children.allSatisfy(entityKeys.contains))
            }
            #expect(snapshot.containers.map(\.key) == snapshot.containers.map(\.key).sorted())
        }
    }

    @Test func pagesOfASectionShareOneRevisionAndCountWhatRemains() async throws {
        let h = try await DemoHarness()
        let all = try await h.client.rows("live")
        #expect(all.count > 4)
        let (manifestResponse, manifest) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "manifest"))
        #expect(manifestResponse.status == "ok")
        let counts = try manifest.metadata.decode(NavigationManifest.self)
        #expect(counts.sections.live.count == all.count)

        let (first, firstPage) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "section", section: "live", offset: 0, limit: 2))
        let (second, secondPage) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "section", section: "live", offset: 2, limit: 50))
        #expect(first.revision == second.revision)
        #expect(firstPage.metadata["remaining"]?.intValue == Int64(all.count - 2))
        #expect(secondPage.metadata["remaining"]?.intValue == 0)
        let refs = try DemoClient.rows(firstPage).map(\.ref) + DemoClient.rows(secondPage).map(\.ref)
        #expect(refs == all.map(\.ref))
    }

    @Test func needsYouHoldsAFailureFirstThenAQuestionAndAnApproval() async throws {
        let h = try await DemoHarness()
        let rows = try await h.client.rows("needs_you")
        let first = try #require(rows.first)
        #expect(first.state == "errored")
        #expect(first.failure != nil)
        let question = try #require(rows.first { $0.askPending })
        #expect(question.question.map { !$0.options.isEmpty } == true)
        let approval = try #require(rows.first { $0.approvalPending })
        #expect(!approval.approvalTool.isEmpty)
        #expect(!approval.approvalTarget.isEmpty)
        // Every needs-you row is also a live row.
        let live = Set(try await h.client.rows("live").map(\.ref))
        #expect(rows.allSatisfy { live.contains($0.ref) })
    }

    // MARK: Threads

    @Test func aHistoryReadEchoesItsGenerationAndPagesOlderItemsWithoutGaps() async throws {
        let h = try await DemoHarness()
        var long: ThreadHistoryReadResponse?
        for row in try await h.client.rows("live") {
            let read = try await h.client.history(row.ref, generation: 7, subscribe: false)
            #expect(read.requestGeneration == 7)
            #expect(read.authoritative)
            #expect(read.snapshot != nil)
            #expect(read.instanceId == read.thread.evener.instanceId)
            if !read.olderCursor.isEmpty { long = read }
        }
        let latest = try #require(long, "no session is long enough to page")
        var keys = latest.thread.turns.flatMap(\.items).map(\.transcriptKey)
        #expect(keys.count == 40)
        #expect(latest.thread.turns.allSatisfy { $0.itemsView == .fragment })
        var cursor = latest.olderCursor
        while !cursor.isEmpty {
            let page = try await h.client.call(.evenerThreadHistoryTurnsList, ThreadTurnsListParams(
                ref: latest.thread.evener.ref, cursor: cursor, itemsView: "full", itemLimit: 40))
            keys = page.data.flatMap(\.items).map(\.transcriptKey) + keys
            cursor = page.nextCursor
        }
        #expect(keys.count > 40)
        #expect(Set(keys).count == keys.count)
        let full = try await h.client.history(latest.thread.evener.ref, itemLimit: 200, subscribe: false)
        let all = full.thread.turns.flatMap(\.items)
        #expect(all.map(\.transcriptKey) == keys)
        let positions = all.compactMap(\.position).map { [$0.entry, $0.item] }
        #expect(positions.count == all.count)
        #expect(zip(positions, positions.dropFirst()).allSatisfy { $0.lexicographicallyPrecedes($1) })
    }

    @Test func aWebFetchReturnsTheToolsRecordSoItsSizeIsThePages() async throws {
        let h = try await DemoHarness()
        var fetches: [ItemModel] = []
        for row in try await h.client.rows("live") {
            let read = try await h.client.history(row.ref, itemLimit: 200, subscribe: false)
            fetches += read.thread.turns.flatMap(\.items).filter { $0.toolName == "web_fetch" }.map { ItemModel(wire: $0) }
        }
        #expect(!fetches.isEmpty)
        for fetch in fetches {
            // web_fetch answers with a JSON record (agent/tool_web_fetch.go).
            // Read as one, the size is the page's size_bytes and the text is
            // the answer alone; read as plain text, both are the output's own.
            guard case .fetch(_, let bytes, let text) = ToolEvidence(fetch) else {
                Issue.record("a web_fetch call is not fetch evidence")
                continue
            }
            let output = try #require(fetch.output)
            #expect(bytes != (output as NSString).length)
            #expect(text != nil && text != output)
        }
    }

    @Test(arguments: [DemoScenario.standard, .idle])
    func theWorkingSessionHasAThoughtWrittenInMarkdown(_ scenario: DemoScenario) async throws {
        let h = try await DemoHarness(scenario)
        let read = try await h.client.history(DemoHub.ref(of: .working), itemLimit: 200, subscribe: false)
        let thoughts = read.thread.turns.flatMap(\.items).filter { $0.type == "reasoning" }
        #expect(thoughts.contains { thought in
            let blocks = MarkdownDocument.parse(thought.text).blocks
            let intents = markdownInlineIntents(of: blocks)
            return blocks.contains { if case .list = $0.content { true } else { false } }
                && intents.contains(.code)
                && (intents.contains(.emphasized) || intents.contains(.stronglyEmphasized))
        })
    }

    @Test func aWorkingSessionStreamsATurnInOrderAsTheClockMoves() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first {
            $0.state == "active" && !$0.approvalPending && $0.subagents == nil
        })
        let read = try await h.client.history(row.ref)
        let turnID = read.thread.evener.activeTurnId
        #expect(!turnID.isEmpty)
        h.clock.advance(by: .seconds(120))
        let frames = try await h.client.collect(thread: read.thread.id) { notification in
            notification.decoded(.threadStatusChanged).map { $0.threadId == read.thread.id && $0.status.type == "idle" }
                ?? false
        }
        var upserted: Set<String> = []
        var versions: [String: UInt] = [:]
        var recordedRounds: Set<String> = []
        var lastLength = read.snapshot?.length ?? 0
        var sawDelta = false
        for frame in frames {
            if let upsert = frame.decoded(.overlayUpserted), upsert.threadId == read.thread.id {
                upserted.insert(upsert.item.key)
            }
            if let delta = frame.decoded(.overlayDelta), delta.threadId == read.thread.id {
                #expect(upserted.contains(delta.key), "a delta arrived before its overlay item")
                sawDelta = true
            }
            if let history = frame.decoded(.historyUpdated), history.threadId == read.thread.id {
                #expect(history.snapshot.length >= lastLength)
                lastLength = history.snapshot.length
                for item in history.items {
                    #expect(item.version >= versions[item.transcriptKey] ?? 0)
                    versions[item.transcriptKey] = item.version
                    if !item.roundId.isEmpty { recordedRounds.insert(item.roundId) }
                }
            }
            if let end = frame.decoded(.overlayEnd), end.threadId == read.thread.id {
                #expect(recordedRounds.contains(end.roundId), "a round ended before it was recorded")
            }
        }
        #expect(sawDelta)
        let ended = try #require(frames.last?.decoded(.threadStatusChanged))
        #expect(ended.endedTurnId == turnID)
        #expect(ended.capabilities?.send == true)
        let reread = try await h.client.history(row.ref)
        #expect(reread.thread.turns.last { $0.id == turnID }?.status == "completed")
        #expect(reread.overlay.isEmpty)
    }

    @Test func sendingRecordsTheMessageThenStreamsAReply() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let thread = try await h.client.history(row.ref).thread
        let id = "send-1"
        let receipt = try await h.client.send("Walk me through the retry path.", to: thread, id: id)
        #expect(receipt.receipt.clientMutationId == id)
        #expect(receipt.receipt.disposition == .applied)
        #expect(receipt.receipt.projectionState == .pending)
        #expect(!receipt.turn.id.isEmpty)
        let echo = try await h.client.next(.historyUpdated) { $0.items.contains { $0.clientMutationId == id } }
        #expect(echo.items.contains { $0.type == "userMessage" })

        h.clock.advance(by: .seconds(60))
        let stream = try await h.client.next(.overlayUpserted) { $0.threadId == thread.id }
        #expect(stream.item.turnId == receipt.turn.id)
        let ended = try await h.client.next(.threadStatusChanged) { $0.threadId == thread.id && !$0.endedTurnId.isEmpty }
        #expect(ended.endedTurnId == receipt.turn.id)

        let replay = try await h.client.send("Walk me through the retry path.", to: thread, id: id)
        #expect(replay.receipt.disposition == .replayed)
        #expect(replay.turn.id == receipt.turn.id)

        var stale = thread
        stale.evener.instanceId = "someone-else"
        do {
            _ = try await h.client.send("Hello", to: stale, id: "send-2")
            Issue.record("a stale instance was accepted")
        } catch let error as WireCallError {
            #expect(error.code == -32013)
            #expect(error.mutationOutcome == .notAccepted)
            #expect(error.clientMutationId == "send-2")
        }
    }

    @Test func stopInterruptsTheRunningTurn() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let thread = try await h.client.history(row.ref).thread
        let started = try await h.client.send("Look into the flaky test.", to: thread)
        let stop = try await h.client.call(.turnInterrupt, TurnInterruptParams(
            ref: thread.evener.ref, clientMutationId: "stop-1", expectedInstanceId: thread.id))
        #expect(stop.receipt.turnId == started.turn.id)
        #expect(stop.receipt.projectionState == .reflected)
        let idle = try await h.client.next(.threadStatusChanged) { $0.endedTurnId == started.turn.id }
        #expect(idle.status.type == "idle")
        let reread = try await h.client.history(row.ref)
        #expect(reread.thread.turns.last { $0.id == started.turn.id }?.status == "interrupted")
        do {
            _ = try await h.client.call(.turnInterrupt, TurnInterruptParams(
                ref: thread.evener.ref, clientMutationId: "stop-2", expectedInstanceId: thread.id))
            Issue.record("an idle session accepted a stop")
        } catch let error as WireCallError {
            #expect(error.code == -32013)
        }
    }

    @Test func aMessageQueuedBehindAWorkingTurnRunsNextAndCanBeCancelled() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first {
            $0.state == "active" && !$0.approvalPending && $0.subagents == nil
        })
        let thread = try await h.client.history(row.ref).thread
        #expect(thread.evener.capabilities.send == false)
        #expect(thread.evener.capabilities.queue)

        func queue(_ id: String) async throws -> TurnQueueResponse {
            try await h.client.call(.turnQueue, TurnQueueParams(
                ref: thread.evener.ref, clientMutationId: id, expectedInstanceId: thread.id,
                input: [InputItem(type: "text", text: "Then update the changelog.")]))
        }
        let first = try await queue("queue-1")
        let entry = try #require(first.receipt.queueEntryIds.first)
        let queued = try await h.client.next(.threadQueueChanged) { $0.threadId == thread.id }
        #expect(queued.queue.ids == [entry])
        let cancel = try await h.client.call(.turnCancelQueued, TurnCancelQueuedParams(
            ref: thread.evener.ref, index: 0, clientMutationId: "cancel-1", expectedInstanceId: thread.id,
            expectedEntryId: entry))
        #expect(cancel.receipt.projectionState == .removed)
        let emptied = try await h.client.next(.threadQueueChanged) { $0.threadId == thread.id }
        #expect(emptied.queue.depth == 0)

        _ = try await queue("queue-2")
        h.clock.advance(by: .seconds(120))
        let consumed = try await h.client.next(.threadQueueChanged) { $0.consumedClientMutationIds == ["queue-2"] }
        #expect(consumed.queue.depth == 0)
        let ran = try await h.client.next(.historyUpdated) { $0.items.contains { $0.clientMutationId == "queue-2" } }
        #expect(ran.threadId == thread.id)
        #expect(ran.items.first { $0.clientMutationId == "queue-2" }?.actor?.managerSessionRef == nil)
    }

    enum QueueDelivery: CaseIterable { case sendNow, steerNow, nextTurn }

    @Test(arguments: QueueDelivery.allCases)
    func aQueuedManagerMessageKeepsItsSenderInHistory(_ delivery: QueueDelivery) async throws {
        let h = try await DemoHarness(.managerMessages)
        let thread = try await h.client.history("local:worker").thread
        let queue = thread.evener.queue
        #expect(thread.turns.flatMap(\.items).contains { $0.actor?.managerSessionRef == "studio:release" })
        #expect(queue.actors.first?.managerSessionRef == "studio:release")
        if delivery != .sendNow {
            _ = try await h.client.send("Check the notes.", to: thread, id: "human")
        }

        let id: String
        if delivery == .nextTurn {
            id = try #require(queue.clientMutationIds.first)
            h.clock.advance(by: .seconds(120))
        } else {
            id = "promote"
            let entry = try #require(queue.ids.first)
            _ = try await h.client.call(.turnPromoteQueuedAsSteer, TurnPromoteQueuedAsSteerParams(
                ref: thread.evener.ref, index: 0, clientMutationId: id, expectedInstanceId: thread.id,
                expectedEntryId: entry))
        }
        let update = try await h.client.next(.historyUpdated) { $0.items.contains { $0.clientMutationId == id } }
        let item = try #require(update.items.first { $0.clientMutationId == id })
        #expect(item.actor?.managerSessionRef == "studio:release")
    }

    @Test func answeringAQuestionClearsItAndTheAgentContinues() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("needs_you").first { $0.askPending })
        let read = try await h.client.history(row.ref)
        #expect(read.thread.status.type == "awaiting")
        #expect(read.thread.evener.askPending)
        let pending = try #require(read.thread.evener.pendingAsk)
        let call = try #require(pending.calls.first)
        let ask = try #require(read.thread.turns.flatMap(\.items).first { $0.callId == call.callId })
        #expect(ask.toolName == "ask_user")
        #expect(ask.status == "completed")
        #expect(read.thread.evener.pendingQuestion?.callId == call.callId)

        _ = try await h.client.send("[answers]\n1. [Cache policy] → \"Keep the next 14 days for saved stations\"",
                                    to: read.thread)
        let resumed = try await h.client.next(.threadStatusChanged) { $0.threadId == read.thread.id }
        #expect(resumed.askPending == false)
        #expect(resumed.status.type == "active")
        h.clock.advance(by: .seconds(120))
        let done = try await h.client.next(.threadStatusChanged) { $0.threadId == read.thread.id && !$0.endedTurnId.isEmpty }
        #expect(done.status.type == "idle")
        #expect(try await h.client.rows("needs_you").contains { $0.ref == row.ref } == false)
    }

    @Test(arguments: [true, false], [true, false])
    func decidingAnEscalationRecordsOneReceiptAndTheTurnFinishes(approve: Bool, anotherPending: Bool) async throws {
        let h = try await DemoHarness(anotherPending ? .approvalTesting : .standard)
        let ref = DemoHub.ref(of: .approval)
        let row = try #require(try await h.client.rows("needs_you").first { $0.ref == ref })
        let read = try await h.client.history(row.ref)
        let escalation = try #require(read.thread.evener.pendingEscalations.last)
        let other = read.thread.evener.pendingEscalations.dropLast().first
        #expect((other != nil) == anotherPending)
        #expect(escalation.tool == row.approvalTool)
        #expect(read.overlay.contains { $0.kind == .tool })

        _ = try await h.client.call(.evenerSandboxEscalationResolve, SandboxEscalationResolveParams(
            ref: row.ref, escalationId: escalation.escalationId, approve: approve))
        let updated = try await h.client.history(row.ref).thread
        #expect(updated.evener.pendingEscalations == (other.map { [$0] } ?? []))
        let decisions = updated.turns.flatMap(\.items).compactMap { ApprovalDecision(ItemModel(wire: $0)) }
        #expect(decisions.count == 1)
        let decision = try #require(decisions.first)
        #expect(decision.escalationId == escalation.escalationId)
        #expect(decision.approved == approve)
        #expect(decision.tool == escalation.tool)
        #expect(decision.kind == escalation.kind)
        #expect(decision.deniedPath == escalation.deniedPath)
        let delta = try await h.client.next(.historyUpdated) { update in
            update.items.contains { ApprovalDecision(ItemModel(wire: $0)) == decision }
        }
        #expect(delta.threadId == read.thread.id)
        let resolved = try await h.client.next(.evenerSandboxEscalationResolved)
        #expect(resolved.escalationId == escalation.escalationId)
        if let other {
            #expect(updated.status.type == "active")
            _ = try await h.client.call(.evenerSandboxEscalationResolve, SandboxEscalationResolveParams(
                ref: row.ref, escalationId: other.escalationId, approve: !approve))
        }
        h.clock.advance(by: .seconds(120))
        let done = try await h.client.next(.threadStatusChanged) { $0.threadId == read.thread.id && !$0.endedTurnId.isEmpty }
        #expect(done.status.type == "idle")
        do {
            _ = try await h.client.call(.evenerSandboxEscalationResolve, SandboxEscalationResolveParams(
                ref: row.ref, escalationId: escalation.escalationId, approve: !approve))
            Issue.record("a resolved escalation was resolved again")
        } catch let error as WireCallError {
            #expect(error.code == -32013)
        }
        let settled = try await h.client.history(row.ref).thread
        let finalItems = try #require(settled.turns.first { $0.id == done.endedTurnId }).items
        let receipts = finalItems.compactMap { ApprovalDecision(ItemModel(wire: $0)) }
        #expect(receipts.filter { $0.escalationId == escalation.escalationId } == [decision])
        #expect(receipts.count == (anotherPending ? 2 : 1))
        #expect(settled.evener.pendingEscalations.isEmpty)
        let blockedCall = try #require(finalItems.first { $0.toolName == escalation.tool })
        #expect(blockedCall.status == (approve ? "completed" : "failed"))
        #expect(blockedCall.output.isEmpty == !approve)
        let blockedEntry = try #require(blockedCall.position).entry
        let laterItems = finalItems.filter { ($0.position?.entry ?? 0) > blockedEntry && $0.roundId != blockedCall.roundId }
        #expect(laterItems.contains { $0.type == "commandExecution" } == approve)
        #expect(laterItems.contains { $0.type == "agentMessage" } == approve)
    }

    @Test func aFailedTurnCarriesItsErrorAndARetryStartsWork() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("needs_you").first { $0.state == "errored" })
        let read = try await h.client.history(row.ref)
        #expect(read.thread.status.type == "systemError")
        #expect(read.thread.evener.failure != nil)
        let last = try #require(read.thread.turns.last)
        #expect(last.status == "failed")
        #expect(last.error != nil)
        #expect(read.thread.evener.capabilities.send)
        _ = try await h.client.send("continue", to: read.thread)
        let working = try await h.client.next(.threadStatusChanged) { $0.threadId == read.thread.id }
        #expect(working.status.type == "active")
    }

    // MARK: Starting a session

    @Test func startingTwiceWithOneKeyMakesOneSessionThatStartsWorking() async throws {
        let h = try await DemoHarness()
        let before = try await h.client.rows("live")
        let directory = try #require(try await h.client.recentProjects().first)
        let params = ThreadStartParams(cwd: directory, input: [InputItem(type: "text", text: "Add a health endpoint.")],
                                       clientMutationId: "start-1")
        let first = try await h.client.call(.threadStart, params)
        let second = try await h.client.call(.threadStart, params)
        #expect(first.disposition == .applied)
        #expect(second.disposition == .replayed)
        #expect(first.thread.id == second.thread.id)
        #expect(first.thread.status.type == "active")
        #expect(!first.turn.id.isEmpty)
        let after = try await h.client.rows("live")
        #expect(after.count == before.count + 1)
        #expect(after.filter { $0.ref == first.thread.evener.ref }.count == 1)
    }

    @Test func aProjectManagerStartProjectsItsScopeAndProjectOnlyIsRefused() async throws {
        let h = try await DemoHarness()
        let directory = try #require(try await h.client.recentProjects().first)
        let prompt = [InputItem(type: DemoValue.textInput, text: "Watch this project.")]
        let project = try await h.client.call(
            .threadStart,
            ThreadStartParams(cwd: directory, input: prompt, manager: true, projectManager: true))
        #expect(project.thread.evener.manager && project.thread.evener.projectManager)
        let global = try await h.client.call(
            .threadStart,
            ThreadStartParams(cwd: directory, input: prompt, manager: true))
        #expect(global.thread.evener.manager && !global.thread.evener.projectManager)

        let rows = try await h.client.rows("live")
        let projectRow = try #require(rows.first { $0.ref == project.thread.evener.ref })
        let globalRow = try #require(rows.first { $0.ref == global.thread.evener.ref })
        #expect(projectRow.manager && projectRow.projectManager)
        #expect(globalRow.manager && !globalRow.projectManager)

        let read = try await h.client.history(project.thread.evener.ref)
        #expect(read.thread.evener.manager && read.thread.evener.projectManager)

        do {
            _ = try await h.client.call(
                .threadStart,
                ThreadStartParams(cwd: directory, input: prompt, projectManager: true))
            Issue.record("a project-only start was accepted")
        } catch let error as WireCallError {
            #expect(error.code == DemoWireError.invalidParamsCode)
        }
    }

    @Test func theNewSessionFormHasProjectsModelsAndDefaults() async throws {
        let h = try await DemoHarness()
        let directory = try #require(try await h.client.recentProjects().first)
        let models = try await h.client.call(.modelList, ModelListParams(cwd: directory)).data
        #expect(!models.isEmpty)
        #expect(models.filter(\.instanceDefault).count == 1)
        let resolved = try await h.client.call(.evenerLaunchResolve, LaunchConfigResolveParams(cwd: directory))
        #expect(models.contains { "\($0.provider)/\($0.model)" == resolved.effective.model })
        #expect(try await h.client.call(.evenerPathValidate, PathValidateParams(path: directory, kind: "dir")).valid)
        #expect(!(try await h.client.call(.evenerPathValidate, PathValidateParams(path: "relative", kind: "dir")).valid))
        #expect(!(try await h.client.call(.evenerGitHead, GitHeadParams(cwd: directory)).head.isEmpty))
        let parent = (directory as NSString).deletingLastPathComponent + "/"
        #expect(try await h.client.call(.evenerPathsComplete, PathsCompleteParams(prefix: parent, limit: 100)).data
            .contains(directory))
        #expect(try await h.client.call(.evenerHostList, NoParams()).hosts.isEmpty)
        _ = try await h.client.call(.evenerLaunchSchema, NoParams())
    }

    // MARK: Session activity

    @Test func aSessionWithDelegatesShowsItsActivityAndAJobWhoseOutputGrows() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.subagents != nil && $0.state == "active" })
        #expect(row.runningJobCount >= 1)
        let summary = try await h.client.call(.evenerThreadActivityRead, SessionActivityReadParams(
            ref: row.ref, scope: .subtree))
        #expect(summary.delegates.known && summary.delegates.total == 2 && summary.delegates.active == 1)
        #expect(summary.jobs.active >= 1)
        #expect(summary.watches.total == 1)

        let delegates = try await h.client.call(.evenerThreadDelegatesList, SessionActivityListParams(
            ref: row.ref, scope: .subtree)).delegates
        #expect(delegates.count == 2)
        let running = try #require(delegates.first { $0.status == "running" })
        let child = try await h.client.history(running.childRef, subscribe: false)
        #expect(child.thread.evener.parentRef == row.ref)
        #expect(!child.thread.turns.isEmpty)

        let jobs = try await h.client.call(.evenerThreadJobsList, SessionActivityListParams(
            ref: row.ref, scope: .session)).jobs
        let job = try #require(jobs.first { $0.status == "running" })
        let before = try await h.client.call(.evenerJobsOutput, JobsOutputParams(ref: row.ref, jobId: job.jobId))
        h.clock.advance(by: .seconds(30))
        let after = try await h.client.call(.evenerJobsOutput, JobsOutputParams(ref: row.ref, jobId: job.jobId))
        #expect(after.data.totalBytes > before.data.totalBytes)

        let watches = try await h.client.call(.evenerThreadWatchesList, SessionActivityListParams(
            ref: row.ref, scope: .session)).watches
        #expect(watches.first?.watch.source == job.jobId)
        let tasks = try #require(try await h.client.call(.evenerTasksList, TaskListParams(ref: row.ref)).data)
        #expect(tasks.contains { $0.status == .inProgress })
        let thread = try await h.client.history(row.ref, subscribe: false).thread
        #expect(thread.evener.goal != nil)
        #expect(!thread.evener.sessionUrls.isEmpty)
        #expect(thread.evener.tasks?.total == tasks.count)

        let pulse = try await h.client.call(.evenerActivityRead, ActivityReadParams(refs: [row.ref]))
        #expect(pulse.sessions.map(\.ref) == [row.ref])
        #expect(pulse.sessions.first?.minutes.count == 7)
    }

    @Test func steeringAndQueueEditsLandInTheRunningTurn() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first {
            $0.state == "active" && !$0.approvalPending && $0.subagents == nil
        })
        let thread = try await h.client.history(row.ref).thread
        let text = [InputItem(type: "text", text: "Keep the old export behind a flag.")]

        let steer = try await h.client.call(.turnSteer, TurnSteerParams(
            ref: thread.evener.ref, clientMutationId: "steer-1", expectedInstanceId: thread.id, input: text))
        #expect(steer.receipt.turnId == thread.evener.activeTurnId)
        let steered = try await h.client.next(.historyUpdated) { $0.items.contains { $0.clientMutationId == "steer-1" } }
        #expect(steered.items.contains { $0.type == "steering" })

        let queued = try await h.client.call(.turnQueue, TurnQueueParams(
            ref: thread.evener.ref, clientMutationId: "queue-a", expectedInstanceId: thread.id, input: text))
        let entry = try #require(queued.receipt.queueEntryIds.first)
        let promote = try await h.client.call(.turnPromoteQueuedAsSteer, TurnPromoteQueuedAsSteerParams(
            ref: thread.evener.ref, index: 0, clientMutationId: "promote-a", expectedInstanceId: thread.id,
            expectedEntryId: entry))
        #expect(promote.receipt.consumedClientMutationIds == ["queue-a"])

        _ = try await h.client.call(.turnQueue, TurnQueueParams(
            ref: thread.evener.ref, clientMutationId: "queue-b", expectedInstanceId: thread.id, input: text))
        let revision = try await h.client.history(row.ref).thread.evener.queue.revision
        let drain = try await h.client.call(.turnDrainAsSteer, TurnDrainAsSteerParams(
            ref: thread.evener.ref, clientMutationId: "drain-b", expectedInstanceId: thread.id,
            expectedQueueRevision: revision))
        #expect(drain.receipt.consumedClientMutationIds == ["queue-b"])
        #expect(try await h.client.history(row.ref).thread.evener.queue.depth == 0)

        let status = try await h.client.call(.evenerMutationStatus, MutationStatusParams(
            ref: thread.evener.ref, clientMutationIds: ["steer-1", "drain-b", "never-sent"]))
        #expect(Set(status.receipts.map(\.clientMutationId)) == ["steer-1", "drain-b"])
    }

    @Test func everyChangeOfTheQueueAlsoSendsTheInputsThatStillWait() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first {
            $0.state == "active" && !$0.approvalPending && $0.subagents == nil
        })
        let thread = try await h.client.history(row.ref).thread
        func queue(_ id: String) async throws -> String {
            let answer = try await h.client.call(.turnQueue, TurnQueueParams(
                ref: thread.evener.ref, clientMutationId: id, expectedInstanceId: thread.id,
                input: [InputItem(type: "text", text: id),
                        InputItem(type: "image", mediaType: "image/png", data: Data([1]), name: "a.png")]))
            return try #require(answer.receipt.queueEntryIds.first)
        }
        _ = try await h.client.call(.turnCancelQueued, TurnCancelQueuedParams(
            ref: thread.evener.ref, index: 0, clientMutationId: "cancel", expectedInstanceId: thread.id,
            expectedEntryId: try await queue("removed")))
        _ = try await h.client.call(.turnPromoteQueuedAsSteer, TurnPromoteQueuedAsSteerParams(
            ref: thread.evener.ref, index: 0, clientMutationId: "promote", expectedInstanceId: thread.id,
            expectedEntryId: try await queue("steered")))
        _ = try await queue("drained")
        let revision = try await h.client.history(row.ref).thread.evener.queue.revision
        _ = try await h.client.call(.turnDrainAsSteer, TurnDrainAsSteerParams(
            ref: thread.evener.ref, clientMutationId: "drain", expectedInstanceId: thread.id,
            expectedQueueRevision: revision))
        _ = try await queue("run")
        h.clock.advance(by: .seconds(120))

        let sent = try await h.client.collect(thread: thread.id) {
            try $0.params(as: .historyUpdated)?.items.contains { $0.clientMutationId == "run" } ?? false
        }
        let queues = try sent.compactMap { try $0.params(as: .threadQueueChanged) }.filter { $0.threadId == thread.id }
        let waiting = try sent.compactMap { try $0.params(as: .threadPendingMutationsChanged) }
            .filter { $0.threadId == thread.id }.map(\.pendingMutations)
        #expect(queues.map(\.queue.clientMutationIds) == [["removed"], [], ["steered"], [], ["drained"], [], ["run"], []])
        #expect(waiting.map { $0.map(\.clientMutationId) } == queues.map(\.queue.clientMutationIds))
        #expect(waiting.joined().flatMap(\.input).allSatisfy { $0.data.isEmpty })
    }

    @Test func theOverviewsWritesTakeEffect() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.subagents != nil && $0.state == "active" })
        let thread = try await h.client.history(row.ref).thread
        let link = try #require(thread.evener.sessionUrls.first)

        let note = try await h.client.call(.notesHumanSet, NotesHumanSetParams(
            ref: row.ref, clientMutationId: "note-1", expectedInstanceId: thread.id,
            note: String(repeating: "n", count: 1200)))
        #expect(note.note.count == 1000)
        let notes = try await h.client.next(.evenerNotesUpdated)
        #expect(notes.humanNote == note.note)

        _ = try await h.client.call(.urlsRemove, UrlsRemoveParams(
            ref: row.ref, clientMutationId: "url-1", expectedInstanceId: thread.id, id: link.id))
        let urls = try await h.client.next(.evenerUrlsUpdated)
        #expect(!urls.urls.contains { $0.id == link.id })

        let goal = try await h.client.call(.goalSet, GoalSetParams(ref: row.ref, objective: ""))
        #expect(goal.started == false)
        #expect(try await h.client.next(.evenerGoalUpdated).goal == nil)

        let delegates = try await h.client.call(.evenerThreadDelegatesList, SessionActivityListParams(
            ref: row.ref, scope: .session)).delegates
        let running = try #require(delegates.first { $0.status == "running" })
        let stop = try await h.client.call(.evenerDelegateStop, DelegateStopParams(
            ref: row.ref, delegateId: running.delegateId))
        #expect(stop.outcome == .stopping)
        let again = try await h.client.call(.evenerDelegateStop, DelegateStopParams(
            ref: row.ref, delegateId: running.delegateId))
        #expect(again.outcome == .notRunning)
        let summary = try await h.client.call(.evenerThreadActivityRead, SessionActivityReadParams(
            ref: row.ref, scope: .session))
        #expect(summary.delegates.active == 0)
    }

    // MARK: Seen marks

    @Test func markingASessionSeenClearsItsUnreadDot() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.unseen })
        let ended = try #require(row.turnEndedAt)
        let mark = try await h.client.call(.evenerSessionSeenSet, SessionSeenSetParams(
            sessions: [SessionSeenMark(ref: row.ref, seenThrough: unixMs(ended))]))
        #expect(mark.changed)
        #expect(!mark.navigation.targets.isEmpty)
        let invalidated = try await h.client.next(.evenerNavigationInvalidated)
        #expect(invalidated.targets.contains { $0.kind == .section && $0.section == "live" })
        let reread = try #require(try await h.client.rows("live").first { $0.ref == row.ref })
        #expect(!reread.unseen)
    }

    // MARK: One world

    @Test func twoConnectionsSeeTheSameWorld() async throws {
        let h = try await DemoHarness()
        let other = try await DemoClient(h.hub)
        #expect(other.initialize.navigation?.generationId == h.client.initialize.navigation?.generationId)
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let thread = try await other.history(row.ref).thread
        _ = try await h.client.send("Summarize the open work.", to: thread, id: "shared-1")
        let echo = try await other.next(.historyUpdated) { $0.items.contains { $0.clientMutationId == "shared-1" } }
        #expect(echo.threadId == thread.id)
        let seenByOther = try await other.next(.evenerNavigationInvalidated)
        let seenBySender = try await h.client.next(.evenerNavigationInvalidated)
        #expect(seenByOther.sequence == seenBySender.sequence)
        #expect(try await other.rows("live").first { $0.ref == row.ref }?.state == "active")
    }

    @Test func aRedialedConnectionReadsTheCurrentState() async throws {
        let clock = SteppedClock()
        let hub = DemoHub(clock: clock)
        let sockets = Mutex<[any WireTransport]>([])
        let dial: WireDialer = {
            let socket = try await hub.dialer()
            sockets.withLock { $0.append(socket) }
            return socket
        }
        let client = try await DemoClient(hub, dial: dial)
        let row = try #require(try await client.rows("live").first { $0.state == "idle" })
        let thread = try await client.history(row.ref).thread
        _ = try await client.send("Check the release notes.", to: thread, id: "before-drop")
        await sockets.withLock { $0 }.last?.close()
        try await client.waitUntilReady(generation: 2)
        let reread = try await client.history(row.ref, generation: 2)
        #expect(reread.thread.turns.flatMap(\.items).contains { $0.clientMutationId == "before-drop" })
        #expect(reread.thread.status.type == "active")
    }

    // MARK: Scenarios

    @Test func theEmptyScenarioHasNoSessionsOrProjects() async throws {
        let h = try await DemoHarness(.empty)
        #expect(try await h.client.rows("live").isEmpty)
        #expect(try await h.client.rows("needs_you").isEmpty)
        let (_, catalog) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "catalog", catalog: "projects", offset: 0, limit: 100))
        #expect(catalog.entities.isEmpty)
        #expect(try await h.client.call(.evenerProjectsRecent, ProjectsRecentParams()).data.isEmpty)
    }

    @Test func theIdleScenarioHasNothingWorkingOrWaiting() async throws {
        let h = try await DemoHarness(.idle)
        let live = try await h.client.rows("live")
        #expect(!live.isEmpty)
        #expect(live.allSatisfy { $0.state == "idle" })
        #expect(try await h.client.rows("needs_you").isEmpty)
    }

    @Test func theSteadyBandsScenarioKeepsEverySessionInItsBoardBandAsTheClockRuns() async throws {
        let h = try await DemoHarness(.steadyBands)
        let working = DemoHub.ref(of: .working)
        let waiting = DemoHub.ref(of: .waiting)
        /// Each session's Board band as the Board derives it from a fresh
        /// activity read, which is where the stuck rule moves a session.
        func bandsByRef() async throws -> [String: BoardBand] {
            let live = try await h.client.rows("live")
            let needsYou = try await h.client.rows("needs_you")
            let read = try await h.client.call(.evenerActivityRead, ActivityReadParams(refs: live.map(\.ref))).sessions
            let reads = Dictionary(uniqueKeysWithValues: read.map { ($0.ref, $0) })
            let bands = BoardClassifier(needsYouSection: needsYou, activity: { reads[$0] })
                .bands(live: live, needsYou: needsYou)
            var result: [String: BoardBand] = [:]
            for band in BoardBand.allCases {
                for row in bands[band] { result[row.ref] = band }
            }
            return result
        }
        let first = try await bandsByRef()
        #expect(first.filter { $0.value == .working }.map(\.key) == [working])
        #expect(first[waiting] == .waiting)
        #expect(first.values.contains(.needsYou))
        // Past the ten minutes after which a quiet working session reads stuck.
        for _ in 0..<24 {
            h.clock.advance(by: .seconds(30))
            #expect(try await bandsByRef() == first)
        }
    }

    @Test func theBusyScenarioHasMoreWorkingAndWaitingThanTheStandardOne() async throws {
        let busy = try await DemoHarness(.busy)
        let standard = try await DemoHarness()
        func working(_ rows: [NavigationSessionSummary]) -> Int {
            rows.filter { $0.state == "active" && !$0.approvalPending }.count
        }
        #expect(working(try await busy.client.rows("live")) > working(try await standard.client.rows("live")))
        #expect(try await busy.client.rows("needs_you").count > standard.client.rows("needs_you").count)
    }
}

@Suite(.timeLimit(.minutes(1)))
struct DemoStartKeyReuseTests {
    /// A start key reused for another payload is refused the way the hub's
    /// creation store refuses it (cmd/evener-hub/internal/hubcore/creation_store.go:439):
    /// conflicting-mutation-id, marked not accepted under that key.
    @Test func aStartKeyReusedForAnotherPayloadIsAConflictingMutationId() async throws {
        let h = try await DemoHarness()
        let directory = try #require(try await h.client.recentProjects().first)
        let first = ThreadStartParams(cwd: directory, input: [InputItem(type: "text", text: "One.")],
                                      clientMutationId: "start-reused")
        var second = first
        second.input = [InputItem(type: "text", text: "Two.")]
        _ = try await h.client.call(.threadStart, first)
        do {
            _ = try await h.client.call(.threadStart, second)
            Issue.record("a reused start key was accepted for another payload")
        } catch let error as WireCallError {
            #expect(error.code == JSONRPCErrorCode.conflict)
            #expect(error.errorData?.evenerErrorInfo == .conflictingMutationId)
            #expect(error.clientMutationId == "start-reused")
            #expect(error.mutationOutcome == .notAccepted)
            #expect(error.retryDisposition == .noneValue)
        }
    }
}

private extension DemoClient {
    func recentProjects() async throws -> [String] {
        try await call(.evenerProjectsRecent, ProjectsRecentParams()).data
    }
}

/// Every inline presentation intent in `blocks`' text, however deeply it is nested.
private func markdownInlineIntents(of blocks: [MarkdownBlock]) -> Set<InlinePresentationIntent> {
    var intents = Set<InlinePresentationIntent>()
    func collect(_ text: AttributedString) {
        for run in text.runs {
            guard let intent = run.inlinePresentationIntent else { continue }
            for single in [InlinePresentationIntent.code, .emphasized, .stronglyEmphasized] where intent.contains(single) {
                intents.insert(single)
            }
        }
    }
    for block in blocks {
        switch block.content {
        case .paragraph(let text), .heading(_, let text): collect(text)
        case .blockQuote(let nested): intents.formUnion(markdownInlineIntents(of: nested))
        case .list(let list): for item in list.items { intents.formUnion(markdownInlineIntents(of: item.blocks)) }
        case .codeBlock, .table, .thematicBreak: break
        }
    }
    return intents
}
