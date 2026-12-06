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

    @Test func slashPrefixedTextGoesToALiveForeignHarnessAsAPlainPrompt() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.harness = "codex"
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
        #expect(scope.attention == .approval)

        // A slash names one of the harness's own commands, never an Evener
        // session command: the text goes out as the prompt it is.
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

    @Test func submittingTypedControlsChangesTheSessionWithoutRecordingChatMessages() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the conversation loads") { scope.transcript.loaded }
        try scope.composer.setText("/effort low")
        #expect(try await scope.submitComposer() == nil)
        try await settled("the effort changes") { scope.thread.model?.reasoningEffort == "low" }
        let catalog = try await scope.modelCatalog()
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

    @Test func historyForkStopsBeforeTheChosenMessageAndOffersItsOriginalText() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        let row = try #require(scope.transcript.rows.last { if case .user = $0.content { true } else { false } })
        guard case .user(let message) = row.content else { return }
        let fork = try await scope.fork(sourceItemKey: try #require(row.transcriptKey))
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
