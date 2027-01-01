import AppWire
import AppWireTypes
import Foundation
import Observation
import Synchronization
import Testing
@testable import EvenerCore

@Suite(.timeLimit(.minutes(1)))
@MainActor
struct SessionCommandsTests {
    @Test func aModelChoiceWaitsForItsOwningHostAndRecoversOnThatSameHost() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
            "evener/host/request": try modelList([modelB]),
            "thread/model/set": "{}",
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        hub.board.start()
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope

        func publish(online: Bool, revision: UInt) async throws {
            if revision > 1 {
                wire.notify(.evenerNavigationInvalidated,
                            NavFixture.invalidated(sequence: revision - 1, NavigationInvalidationTarget(kind: .manifest, revision: revision)))
            }
            let sources = [Source(id: "builder", kind: "remote", online: online), Source(id: "other", kind: "remote", online: !online)]
            wire.reply(await wire.read(.manifest), NavFixture.manifestResponse(revision: revision, sources: sources))
            try await settled("owning source reaches the Board") { hub.board.manifest?.revision == revision }
        }

        try await publish(online: false, revision: 1)
        try await settled("the session supports model changes") { scope.supports(.model) }
        let availabilityChanged = Mutex(false)
        let unavailable = withObservationTracking { scope.unavailableModelHost } onChange: {
            availabilityChanged.withLock { $0 = true }
        }
        #expect(unavailable != nil)
        await #expect(throws: UnavailableModelHost.self) { try await scope.modelCatalog() }
        await #expect(throws: UnavailableModelHost.self) { try await scope.setModel(modelB) }

        try await publish(online: true, revision: 2)
        #expect(availabilityChanged.withLock { $0 })
        #expect(scope.unavailableModelHost == nil)
        #expect(try await scope.modelCatalog().data == [modelB])
        try await scope.setModel(modelB)
        _ = try await scope.modelCatalog()
        // An outage while the picker is closed still invalidates the next catalog read.
        try await publish(online: false, revision: 3)
        try await settled("the open session observes the outage") { scope.modelCatalogNeedsRefresh }
        try await publish(online: true, revision: 4)
        _ = try await scope.modelCatalog()
        let frames = try #require(wire.socket).sentFrames.compactMap(SentFrame.init)
        #expect(!frames.contains { $0.method == "model/list" })
        let catalogs = try frames.filter { $0.method == "evener/host/request" }.map { try $0.params(as: HostRequestParams.self) }
        let reads = catalogs.filter { $0.method == "model/list" }
        #expect(reads.map(\.host) == ["builder", "builder", "builder"])
        #expect(try reads.map { try $0.params.decode(ModelListParams.self).refresh } == [true, false, true])
        let changes = try frames.filter { $0.method == "thread/model/set" }.map { try $0.params(as: ThreadModelSetParams.self) }
        #expect(changes == [ThreadModelSetParams(ref: ref, modelProvider: modelB.provider, model: modelB.model)])
        await wire.close()
    }

    private static func compactionTurn(_ ordinal: UInt) -> Turn {
        Kit.turn("turn_\(ordinal)", ordinal + 1, [
            Kit.item("turn_\(ordinal)", ordinal) {
                $0.type = "systemMessage"
                $0.eventKind = .compaction
                $0.transcriptEntryIndex = Int(ordinal + 1)
                $0.text = "summary"
            },
        ])
    }

    private func startTimedOutCompaction(
        ref: String = "local:session",
        initial: ThreadHistoryReadResponse
    ) async throws -> (wire: BoardHarness, hub: HubScope, handle: SessionScopeHandle, task: Task<SessionCommand?, Error>) {
        let wire = try BoardHarness(results: ["ping": "{}"])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        try await answerRead(wire, initial)
        try await settled("the session supports compaction") { handle.scope.supports(.compact) }
        try handle.scope.composer.setText("/compact")
        let compacting = Task { try await handle.scope.submitComposer() }
        _ = try #require(await wire.next("thread/compact/start"))
        await until { wire.clock.hasSleeper(until: .seconds(30)) }
        wire.clock.advance(by: .seconds(20))
        await until { wire.clock.hasSleeper(until: .seconds(40)) }
        wire.clock.advance(by: .seconds(10))
        return (wire, hub, handle, compacting)
    }

    /// A timed-out compaction call rereads the latest window and succeeds only
    /// when the reread confirms the session is compacting or recorded a newer
    /// compaction entry.
    @Test(arguments: [true, false])
    func aTimedOutCompactionSucceedsWhenRereadConfirmsCompaction(stillRunning: Bool) async throws {
        let ref = "local:session"
        var initial = Kit.read([Self.compactionTurn(0)])
        initial.thread.evener.ref = ref
        initial.thread.evener.capabilities.compact = true
        let (wire, _, handle, compacting) = try await startTimedOutCompaction(ref: ref, initial: initial)
        defer { handle.release() }

        var refreshed = initial
        if stillRunning {
            refreshed.thread.status = ThreadStatus(type: ThreadStatusValue.active)
        } else {
            refreshed = Kit.read([Self.compactionTurn(0), Self.compactionTurn(1)], length: 101)
            refreshed.thread.evener.ref = ref
            refreshed.thread.evener.capabilities.compact = true
        }
        try await answerRead(wire, refreshed)

        #expect(try await compacting.value == nil)
        #expect(handle.scope.composer.draft.text.isEmpty)
        #expect(wire.session.isConnected)
        await wire.close()
    }

    enum UnconfirmedCompactionReread: CaseIterable, Sendable {
        case unchangedIdle, runningModelTurn, contextCompactionNoticeOnly, unpositionedCompactionOnly, failedRead
    }

    @Test(arguments: UnconfirmedCompactionReread.allCases)
    func aTimedOutCompactionPreservesTheDraftWhenRereadDoesNotConfirmIt(_ outcome: UnconfirmedCompactionReread) async throws {
        let ref = "local:session"
        var initial = Kit.read([Self.compactionTurn(0)])
        initial.thread.evener.ref = ref
        initial.thread.evener.capabilities.compact = true
        let (wire, _, handle, compacting) = try await startTimedOutCompaction(ref: ref, initial: initial)
        defer { handle.release() }

        switch outcome {
        case .unchangedIdle:
            try await answerRead(wire, initial)
        case .runningModelTurn:
            var runningTurn = initial
            runningTurn.thread.status = ThreadStatus(type: ThreadStatusValue.active)
            runningTurn.thread.evener.activeTurnId = "turn_9"
            runningTurn.thread.evener.capabilities.send = false
            try await answerRead(wire, runningTurn)
        case .contextCompactionNoticeOnly:
            var noticed = Kit.read([
                Self.compactionTurn(0),
                Kit.turn("turn_notice", 2, [
                    Kit.item("turn_notice", 1) {
                        $0.type = "systemMessage"
                        $0.eventKind = .contextCompaction
                        $0.transcriptEntryIndex = 2
                        $0.text = "notice"
                    },
                ]),
            ], length: 101)
            noticed.thread.evener.ref = ref
            noticed.thread.evener.capabilities.compact = true
            try await answerRead(wire, noticed)
        case .unpositionedCompactionOnly:
            var unpositioned = Kit.read([
                Self.compactionTurn(0),
                Kit.turn("turn_unpositioned", 2, [
                    Kit.item("turn_unpositioned", 1) {
                        $0.type = "systemMessage"
                        $0.eventKind = .compaction
                        $0.position = nil
                        $0.transcriptEntryIndex = 0
                        $0.text = "summary"
                    },
                ]),
            ], length: 101)
            unpositioned.thread.evener.ref = ref
            unpositioned.thread.evener.capabilities.compact = true
            try await answerRead(wire, unpositioned)
        case .failedRead:
            let readFrame = try #require(await wire.next("evener/thread/history/read"))
            wire.fail(readFrame)
        }

        await #expect(throws: HubConnectionError.timedOut) { _ = try await compacting.value }
        #expect(handle.scope.composer.draft.text == "/compact")
        #expect(wire.session.isConnected)
        await wire.close()
    }

    @Test func slashPrefixedTextGoesToALiveForeignHarnessAsAPlainPrompt() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.harness = "codex"
        history.thread.evener.capabilities = ThreadCapabilities(
            send: true, interrupt: true, shutdown: true, sharedNotes: true,
            stopSubagent: true, pageBefore: true, windowRead: true)
        history.thread.evener.pendingAcpPermissions = [
            ACPPermission(requestId: "req-1", title: "Run the build?", options: [
                ACPPermissionOption(optionId: "allow_once", name: "Allow once", kind: "allow_once"),
            ])
        ]
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the harness identity loads") { scope.thread.model?.hasForeignHarness == true }
        // The harness's own permission choice is on offer beside the native
        // approvals, and the session says it needs the person.
        try await settled("the harness permission is on offer") {
            scope.acpPermissions.pending.map(\.requestId) == ["req-1"]
        }
        // Attention follows the thread a turn after the permission does.
        try await settled("the session needs the person") { scope.attention == .approval }

        // A slash names one of the harness's own commands, never an Evener
        // session command: no Evener command completions are offered and the
        // text goes out as the prompt it is.
        #expect(SessionCommand.allCases.filter(scope.supports).isEmpty)
        try scope.composer.setText("/goal inspect the project")
        #expect(try await scope.submitComposer() == nil)
        try await settled("the prompt is on its way to the harness") {
            scope.composer.pendingInputs.contains { $0.text == "/goal inspect the project" && $0.kind == .send }
        }
        #expect(scope.composer.draft.text.isEmpty)
        await wire.close()
    }

    @Test func aSavedForeignHarnessResumesOnlyByItsOwnActionAndTheDraftWaits() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.harness = "codex"
        history.thread.evener.resumeRequired = true
        var resumed = history
        resumed.thread.evener.resumeRequired = false
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
            "thread/resume": String(decoding: try JSONEncoder().encode(ThreadResumeResponse(thread: resumed.thread)), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the harness waits for a reconnect") { scope.thread.model?.needsHarnessReconnect == true }

        // Send never resumes the harness, and neither does a slash prompt.
        try scope.composer.setText("/goal inspect the project")
        #expect(scope.composer.actions.sendDecision == SendQueueDecision(.none, .recoveryFenced))
        #expect(throws: ComposerSubmitError.unavailable) { try scope.composer.send() }
        await #expect(throws: ComposerSubmitError.unavailable) { try await scope.submitComposer() }
        #expect(scope.composer.draft.text == "/goal inspect the project")

        // The person's own Resume is the one action that reconnects it, and
        // it sends nothing: the draft waits.
        try await scope.resumeHarness()
        let frames = try #require(wire.socket).sentFrames.compactMap(SentFrame.init)
        let resumes = try frames.filter { $0.method == "thread/resume" }.map { try $0.params(as: ThreadResumeParams.self) }
        #expect(resumes == [ThreadResumeParams(ref: ref)])
        #expect(scope.composer.draft.text == "/goal inspect the project")
        #expect(scope.composer.pendingInputs.isEmpty)
        await wire.close()
    }

    /// The outbox row a Send leaves when the wire cannot dispatch it: the
    /// store's own durable write, still never attempted.
    private func waitingRow(_ hub: HubScope, ref: String, threadId: String, text: String) throws -> MutationRecord {
        let input = [InputItem(type: InputItemTypeValue.text, text: text)]
        return try hub.mutations.store.enqueue(MutationIntent(
            targetRef: ref,
            threadId: threadId,
            payload: .start(TurnStartParams(ref: ref, input: input)),
            displayInput: input,
            composerText: text))
    }

    /// Answers the next history read with `response`, echoing the request
    /// generation the read carries: the store discards an answer whose echo
    /// is older than the generation it issued.
    private func answerRead(_ wire: BoardHarness, _ response: ThreadHistoryReadResponse) async throws {
        let frame = try #require(await wire.next("evener/thread/history/read"))
        var answer = response
        answer.requestGeneration = try frame.params(as: ThreadReadParams.self).requestGeneration
        wire.reply(frame, answer)
    }

    @Test func renamingAStoppedSessionRefreshesTheHeldTitle() async throws {
        let ref = "local:session"
        let oldName = "Before rename"
        let newName = "After rename"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.name = oldName
        history.thread.status = ThreadStatus(type: ThreadStatusValue.closed)
        let wire = try BoardHarness(results: [WireMethod.evenerThreadNameSet.name: "{}"])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await answerRead(wire, history)
        try await settled("the stopped thread gets its original title") { scope.title == oldName && !scope.thread.isReading }

        // The stopped hub persists the name without a live thread event.
        try await scope.rename(newName)
        let rereading = scope.thread.isReading
        try #require(rereading, "Rename succeeded but the held title is still \(scope.title) with no read pending")
        history.thread.name = newName
        try await answerRead(wire, history)
        try await settled("the held scope gets the title from the new snapshot") { scope.title == newName }
        await wire.close()
    }

    @Test func resumingAHarnessHoldsItsWaitingRowsForAnExplicitSendNow() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.harness = "codex"
        history.thread.evener.resumeRequired = true
        var resumed = history
        resumed.thread.evener.resumeRequired = false
        let wire = try BoardHarness(results: [
            "thread/resume": String(decoding: try JSONEncoder().encode(ThreadResumeResponse(thread: resumed.thread)), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await answerRead(wire, history)
        try await settled("the harness waits for a reconnect") { scope.thread.model?.needsHarnessReconnect == true }
        let waiting = try waitingRow(hub, ref: ref, threadId: history.thread.id, text: "the queued thought")

        // The person's own Resume reconnects the harness and sends nothing.
        try await scope.resumeHarness()
        try await answerRead(wire, resumed)
        try await settled("the resumed read clears the fence") { scope.thread.model?.needsHarnessReconnect == false }

        // The scan production runs on its interval after the resume: it
        // settles the target by the resumed read, opens it, and dispatches
        // whatever the store still hands it.
        let scanning = Task { await hub.mutations.scan() }
        try await answerRead(wire, resumed)
        _ = await settled { hub.mutations.store.outbox(waiting.clientMutationId)?.attempted == true }
        let frames = await wire.sentBeforeProbe()
        // The row is held for its own Send now, and nothing fired for it.
        #expect(hub.mutations.store.outbox(waiting.clientMutationId)?.state == .canceled)
        #expect(scope.composer.heldByStop.map(\.clientMutationId) == [waiting.clientMutationId])
        #expect(!frames.contains { $0.method == "turn/start" || $0.method == "turn/queue" })
        // A run without the hold would leave its dispatched row stuck on the
        // unanswered wire; settle it so the scan can end.
        if let fired = frames.first(where: { $0.method == "turn/start" }) {
            wire.reply(fired, TurnStartResponse(receipt: receipt(waiting.clientMutationId)))
        }
        await scanning.value

        // The person's explicit Send now sends exactly that row, under the
        // key it was written with.
        let released = try scope.composer.sendHeld(waiting.clientMutationId)
        #expect(released)
        if released {
            let fired = try #require(await wire.next("turn/start"))
            #expect(try fired.params(as: TurnStartParams.self).clientMutationId == waiting.clientMutationId)
            wire.reply(fired, TurnStartResponse(receipt: receipt(waiting.clientMutationId)))
            try await settled("the sent row settles") { hub.mutations.store.outbox(waiting.clientMutationId) == nil }
        }
        await wire.close()
    }

    @Test func resumingAHarnessHoldsOnlyRowsThatNeverLeftThePhone() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.harness = "codex"
        history.thread.evener.resumeRequired = true
        var resumed = history
        resumed.thread.evener.resumeRequired = false
        let wire = try BoardHarness(results: [
            "thread/resume": String(decoding: try JSONEncoder().encode(ThreadResumeResponse(thread: resumed.thread)), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await answerRead(wire, history)
        try await settled("the harness waits for a reconnect") { scope.thread.model?.needsHarnessReconnect == true }
        let waiting = try waitingRow(hub, ref: ref, threadId: history.thread.id, text: "never left the phone")
        let attempted = try waitingRow(hub, ref: ref, threadId: history.thread.id, text: "already on its way")
        // The dispatcher's own durable write before the wire call: the row
        // went out and its receipts must keep reconciling it.
        #expect(try hub.mutations.store.markAttempted(attempted.clientMutationId))

        try await scope.resumeHarness()
        try await answerRead(wire, resumed)

        #expect(hub.mutations.store.outbox(waiting.clientMutationId)?.state == .canceled)
        #expect(hub.mutations.store.outbox(attempted.clientMutationId)?.state == .submitting)
        #expect(scope.composer.heldByStop.map(\.clientMutationId) == [waiting.clientMutationId])
        await wire.close()
    }

    @Test func submittingTypedControlsChangesTheSessionWithoutRecordingChatMessages() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the conversation loads") { scope.transcript.loaded }
        try scope.composer.setText("/effort low")
        #expect(try await scope.submitComposer() == nil)
        try await settled("the effort changes") { scope.thread.model?.reasoningEffort == "low" }
        let catalog = try await scope.modelCatalog()
        #expect(scope.knownModelCatalog == catalog)
        let initial = try #require(scope.thread.model?.catalogModelID)
        #expect(catalog.data.contains { $0.qualifiedID == initial })
        let other = try #require(catalog.data.last { $0.qualifiedID != initial })
        try scope.composer.setText("/model " + other.qualifiedID)
        #expect(try await scope.submitComposer() == nil)
        try await settled("the selected model changes") { scope.thread.model?.catalogModelID == other.qualifiedID }
        _ = try await scope.thread.readLatestWindow()
        #expect(scope.thread.model?.catalogModelID == other.qualifiedID)
        for name in ["model", "goal", "clear", "aside", "effort"] {
            try scope.composer.setText("/" + name)
            let expected: SessionCommand = name == "effort" ? .effort : try #require(SessionCommand(rawValue: name))
            #expect(try await scope.submitComposer() == expected)
            #expect(scope.composer.draft.text == "/" + name)
        }
        try scope.composer.setText("/compact")
        #expect(try await scope.submitComposer() == nil)
        #expect(scope.composer.draft.text.isEmpty)
        try scope.composer.setText("/goal Verify retry semantics")
        #expect(try await scope.submitComposer() == nil)
        try await settled("the objective changes") { scope.thread.model?.goal?.objective == "Verify retry semantics" }
        #expect(scope.composer.pendingInputs.isEmpty)
    }

    @Test(arguments: [true, false])
    func aCommandReplyKeepsNewTypingAfterReopeningTheConversation(canSave: Bool) async throws {
        let storage = FlakyPersistence { !canSave && $0 is ComposerDraft }
        let harness = try AppHarness(saved: [.standard], persistence: storage)
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        defer { hub.shutDown() }
        let ref = DemoHub.ref(of: .long)
        let other = DemoHub.ref(of: .working)
        let router = harness.app.router
        router.open(ref)
        let first = try #require(hub.conversation)
        try await settled("the command is available") { first.supports(.effort) }
        try first.composer.setText("/effort default", typing: true)
        let reply = Task.immediate { @MainActor in try await first.submitComposer() }
        try #require(first.runningComposerCommand)
        router.open(other)
        router.open(ref)
        let editor = try #require(hub.conversation?.composer)
        try editor.setText("newer draft", typing: true)
        editor.flushDraft()
        try #require(editor.draftSaveFailed == !canSave)
        _ = try await reply.value
        #expect(editor.draftSaveFailed == !canSave)
        router.open(other)
        #expect(hub.scopeIfOpen(ref) == nil)
        router.open(ref)
        #expect(hub.conversation?.composer.draft.text == "newer draft")
    }

    @Test func historyForkStopsBeforeTheChosenMessageAndOffersItsOriginalText() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        let row = try #require(scope.transcript.rows.last { if case .user = $0.content { true } else { false } })
        guard case .user(let message) = row.content else { return }
        let sourceItemKey = try #require(row.transcriptKey)
        let fork = try await scope.fork(sourceItemKey: sourceItemKey)
        #expect(fork.originalInput == message.text)
        #expect(fork.thread.evener.ref != scope.ref)
        let child = hub.open(fork.thread.evener.ref)
        defer { child.release() }
        try await settled("the child loads") { child.scope.transcript.loaded }
        #expect(child.scope.thread.model?.runningTurnId == nil)
        #expect(!child.scope.transcript.rows.contains { $0.transcriptKey == row.transcriptKey })
        #expect(scope.transcript.rows.contains { $0.transcriptKey == row.transcriptKey })
    }

    @Test func clearedSessionRereadsWithoutOldHistoryAndKeepsItsUnsentDraft() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        #expect(!scope.thread.model!.turns.isEmpty)
        try scope.composer.setText("next investigation")
        try scope.clearContext()
        try await settled("the cleared history reaches the screen") { scope.thread.model?.turns.isEmpty == true }
        #expect(scope.composer.draft.text == "next investigation")
    }
}
