import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct AppModelTests {
    @Test func aSendCannotEnterARemovingPairingWhileTheKeychainIsBusy() async throws {
        let wire = try BoardHarness()
        let credentials = FailingCredentialStore(hubs: [wire.session.hub])
        var dependencies = AppDependencies(
            credentials: credentials, keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]),
            persistence: InMemoryPersistence(), http: RecordingHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: wire.clock)
        dependencies.connect = { _, _ in wire.session }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let hub = try #require(app.hub)
        defer { hub.shutDown() }
        let gate = Gate()
        await credentials.holdRemoval(on: gate)
        let removal = Task { try await app.hubs.remove(hub.hub.id) }
        try await settled("the Keychain is processing the removal") { gate.arrivals == 1 }
        #expect(throws: MutationOutboxStore.StoreError.pairingBeingRemoved) {
            try hub.mutations.store.enqueue(textIntent("submitted while removing"))
        }
        gate.open()
        try await removal.value
        #expect(try await credentials.hubs().isEmpty)
    }

    @Test func removingAPairingPreservesAnOfflineSubmissionUntilItsDiscardIsConfirmed() async throws {
        let harness = try AppHarness(saved: [.standard])
        let app = harness.app
        await app.start()
        let hub = try #require(app.hub)
        app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the live conversation loads") { scope.transcript.loaded }
        await app.sceneChanged(to: .background)
        let bytes = Data([0, 1, 2, 254])
        try scope.composer.setText("Review the trace")
        _ = try scope.composer.addAttachment(kind: .file, mediaType: "application/octet-stream", data: bytes, name: "trace.bin")
        let record = try scope.composer.send()
        try #require(scope.composer.draft.isEmpty)
        try #require(record.displayInput?.contains { $0.data == bytes } == true)

        let reviewed = try app.hubs.removalWork(for: hub.hub.id)
        #expect(reviewed.count == 1)
        #expect(!reviewed.deliveryUncertain)
        await #expect(throws: HubRemovalError.needsConfirmation(reviewed)) { try await app.hubs.remove(hub.hub.id) }
        #expect(try await harness.credentials.hubs().contains(hub.hub))
        let key = MutationOutboxStore.key(for: hub.hub.id)
        let reopened = MutationOutboxStore(persistence: harness.persistence, key: key, now: Date.init)
        #expect(reopened.outbox(record.clientMutationId) == record)

        // One submission was acknowledged and a different one arrived while the dialog was open.
        try hub.mutations.store.settleReceipt(record.clientMutationId, projectionState: .pending)
        try #require(try app.hubs.removalWork(for: hub.hub.id).count == 0)
        let second = try hub.mutations.store.enqueue(textIntent(UUID().uuidString, target: scope.ref))
        let replacement = try app.hubs.removalWork(for: hub.hub.id)
        #expect(replacement.count == reviewed.count)
        await #expect(throws: HubRemovalError.needsConfirmation(replacement)) {
            try await app.hubs.remove(hub.hub.id, discarding: reviewed)
        }

        try hub.mutations.store.markAttempted(second.clientMutationId)
        let attempted = try app.hubs.removalWork(for: hub.hub.id)
        #expect(attempted.deliveryUncertain)
        try hub.mutations.store.transferToRecovery(second.clientMutationId, kind: .rejected, deliveryUncertain: true)
        #expect(try app.hubs.removalWork(for: hub.hub.id) == attempted)
        let launchKey = LaunchStore.draftKey(hubID: hub.hub.id)
        hub.launch.setPrompt(UUID().uuidString)
        try #require(try harness.persistence.load(SavedLaunchDraft.self, forKey: launchKey) != nil)
        try await app.hubs.remove(hub.hub.id, discarding: attempted)
        hub.launch.setPrompt(UUID().uuidString)
        #expect(try harness.persistence.load(SavedLaunchDraft.self, forKey: launchKey) == nil)
        #expect(try await harness.credentials.hubs().isEmpty)
        #expect(try harness.persistence.load(MutationOutboxStore.Snapshot.self, forKey: key) == nil)
        #expect(throws: MutationOutboxStore.StoreError.pairingBeingRemoved) {
            try hub.mutations.store.enqueue(textIntent("late", target: scope.ref))
        }
    }

    @Test func aRemoteLaunchRecoversItsOriginalKeyFromTheHostsCurrentManifest() async throws {
        let wire = try BoardHarness(results: ["evener/host/request": "{}"], features: idempotentHub)
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [wire.session.hub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: InMemoryPersistence(),
            http: RecordingHTTPClient(), client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: wire.clock)
        dependencies.connect = { _, _ in wire.session }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let hub = try #require(app.hub)
        defer { hub.shutDown() }
        try await wire.connect()
        app.router.present(.newSession)
        let form = hub.launch
        await form.applySetup(LaunchSetup(host: "builder", cwd: "/repo", model: nil, effort: "", accessMode: nil))

        func start() async throws -> (Task<LaunchOutcome, Never>, SentFrame, String) {
            try #require(form.startBlockReason == nil)
            let attempt = Task { await form.start() }
            let frame = try #require(await wire.next("thread/start"))
            let params = try frame.params(as: ThreadStartParams.self)
            #expect(params.source == "builder")
            return (attempt, frame, params.clientMutationId)
        }

        form.setPrompt("Before sources load")
        let (unknown, first, unknownKey) = try await start()
        #expect(unknownKey.isEmpty)
        wire.fail(first)
        _ = await unknown.value

        let unsupported = Source(id: "builder", kind: "appwire", online: true)
        let other = Source(id: "other", kind: "appwire", online: true, threadStartIdempotency: true)
        wire.reply(await wire.read(.manifest), NavFixture.manifestResponse(revision: 1, sources: [unsupported, other]))
        try await settled("the first manifest arrives") { hub.board.manifest?.revision == 1 }
        form.setPrompt("Host without retry support")
        let (unkeyed, second, unsupportedKey) = try await start()
        #expect(unsupportedKey.isEmpty)
        wire.fail(second)
        _ = await unkeyed.value

        var capable = unsupported
        capable.threadStartIdempotency = true
        wire.notify(.evenerNavigationInvalidated,
                    NavFixture.invalidated(sequence: 1, NavigationInvalidationTarget(kind: .manifest, revision: 2)))
        wire.reply(await wire.read(.manifest), NavFixture.manifestResponse(revision: 2, sources: [capable]))
        try await settled("the manifest updates") { hub.board.manifest?.revision == 2 }
        form.setPrompt("Recover this session")
        let (interrupted, _, key) = try await start()
        await wire.drop()
        _ = await interrupted.value
        try #require(!key.isEmpty)

        try await wire.connect()
        let freshRead = await wire.read(.manifest)
        #expect(form.startMayRepeat)
        wire.reply(freshRead, NavFixture.manifestResponse(revision: 1, sources: [capable]))
        try await settled("the unchanged remote draft is safe to retry") { !form.startMayRepeat }
        let (retried, retry, retryKey) = try await start()
        #expect(retryKey == key)
        let response = try JSONDecoder().decode(ThreadStartResponse.self, from: Data(startedThread("builder:one").utf8))
        wire.reply(retry, response)
        #expect(createdRef(await retried.value) == "builder:one")
    }

    // MARK: Booting

    @Test func anAppWithNoHubStartsAtFirstRunAndTheDemoLoadsABoard() async throws {
        let harness = try AppHarness()
        await harness.app.start()
        #expect(harness.app.hubs.phase == .ready)
        #expect(harness.app.hub == nil)

        harness.app.exploreDemo()

        let hub = try #require(harness.app.hub)
        #expect(hub.isDemo)
        try await settled("the Board loads") { hub.board.loaded }
        #expect(!hub.board.bands.needsYou.isEmpty)
        #expect(!hub.board.bands.working.isEmpty)
        #expect(!hub.board.bands.idle.isEmpty)
        #expect(hub.reach == .connected)
        try await settled("the deck holds the Board's Needs-you rows") {
            hub.deck.cards.map(\.ref) == hub.board.bands.needsYou.map(\.ref)
        }
    }

    @Test func aSavedHubIsConnectedAtLaunch() async throws {
        let harness = try AppHarness(saved: [.standard])
        await harness.app.start()

        let hub = try #require(harness.app.hub)
        #expect(!hub.isDemo)
        #expect(hub.hub.id == harness.saved[0].id)
        try await settled("the Board loads") { hub.board.loaded }
        #expect(!hub.board.bands.working.isEmpty)
    }

    @Test func aRelaunchShowsTheBoardItLastHadBeforeTheHubAnswers() async throws {
        let wire = try BoardHarness()
        let appClock = wire.clock
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [wire.session.hub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: InMemoryPersistence(),
            http: RecordingHTTPClient(), client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: appClock)
        dependencies.connect = { _, _ in wire.session }
        let first = AppModel(dependencies: dependencies)
        await first.start()
        let shown = try #require(first.hub)
        try await wire.connect()
        let live = NavigationResourceKey.section(.live, offset: 0, limit: NavigationResourceKey.sectionLimit)
        let liveRows = [
            NavFixture.session("local:working", state: "active") { $0.live = true },
            NavFixture.session("local:asking", state: "awaiting") {
                $0.live = true
                $0.askPending = true
            },
            NavFixture.session("local:idle") { $0.live = true },
        ]
        wire.reply(await wire.read(live), NavFixture.response(live, sessions: liveRows))
        try await settled("the Board loads") {
            shown.board.loaded && !shown.board.bands.needsYou.isEmpty && !shown.board.bands.working.isEmpty
        }
        // Live can populate every band before the independent Needs You read
        // arrives. A row unique to that second read identifies the complete Board.
        let needsYou = NavigationResourceKey.section(.needsYou, offset: 0, limit: NavigationResourceKey.sectionLimit)
        let waiting = NavFixture.session("local:waiting", state: "awaiting") { $0.askPending = true }
        wire.reply(await wire.read(needsYou), NavFixture.response(needsYou, sessions: [waiting]))
        try await settled("the Needs You page joins the Board") { shown.board.bands.needsYou.contains { $0.ref == waiting.ref } }
        let bands = shown.board.bands
        shown.shutDown()
        await wire.close()

        // The next launch reads what the first one saved, from a hub that
        // has not answered yet.
        struct NoAnswerYet: Error {}
        dependencies.connect = { hub, client in
            try HubSession(
                hub: hub, client: client, dial: { throw NoAnswerYet() }, http: RecordingHTTPClient(), clock: appClock)
        }
        let relaunched = AppModel(dependencies: dependencies)
        await relaunched.start()
        let hub = try #require(relaunched.hub)
        try await settled("the last Board shows") {
            hub.board.bands.needsYou.map(\.ref) == bands.needsYou.map(\.ref)
                && hub.board.bands.working.map(\.ref) == bands.working.map(\.ref)
                && hub.board.bands.idle.map(\.ref) == bands.idle.map(\.ref)
        }
        #expect(!hub.board.loaded)
        #expect(hub.board.retained)
        try await settled("the deck holds the last Board's cards") {
            hub.deck.cards.map(\.ref) == bands.needsYou.map(\.ref)
        }
        #expect(!hub.board.loaded)
    }

    // MARK: A conversation

    @Test func switchingBackKeepsOtherRecentConversationsOnThisHub() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let refs = (hub.board.bands.working + hub.board.bands.idle).prefix(5).map(\.ref)
        try #require(refs.count == 5)
        for ref in refs { harness.app.router.open(ref) }
        harness.app.router.open(refs[2])

        #expect(hub.recentConversations.map(\.ref) == [refs[4], refs[3], refs[1], refs[0]])
        harness.app.router.closeConversation()
        #expect(hub.recentConversations.first?.ref == refs[2])
    }

    @Test func aSharedConversationOpensOneRouteOnThePairedHub() async throws {
        let harness = try AppHarness(saved: [.standard])
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        let ref = "worker:topic/a?draft#2"
        let link = try #require(hub.conversationURL(for: ref))
        #expect(link.deletingLastPathComponent() == hub.hub.origin.url(path: "/thread/"))
        #expect(link.lastPathComponent == ref)
        #expect(link.query() == nil && link.fragment() == nil)

        harness.app.exploreDemo()
        let demo = try #require(harness.app.hub)
        #expect(demo.conversationURL(for: ref) == nil)
    }

    @Test func openingASessionYieldsItsTranscriptRows() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .long)

        harness.app.router.open(ref)

        let scope = try #require(hub.conversation)
        #expect(scope.ref == ref)
        try await settled("the transcript loads") { scope.transcript.loaded }
        #expect(!scope.transcript.rows.isEmpty)
        #expect(!scope.recordedMessages.isEmpty)
        #expect(scope.transcript.rows.contains { row in
            if case .assistant = row.content { return true }
            return false
        })
        // Every row a list would key by is unique.
        let keys = scope.transcript.rows.map(\.key)
        #expect(Set(keys).count == keys.count)
    }

    @Test func aSentMessageIsAPendingRowAndThenARecordedOneExactlyOnce() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        let text = "Does the replay also cover batch deliveries?"
        #expect(!scope.recordedMessages.contains(text))

        try scope.composer.setText(text)
        let record = try scope.composer.send()

        // Pending at once, before the hub has heard anything.
        #expect(scope.transcript.pending.shown.map(\.clientMutationId) == [record.clientMutationId])
        #expect(scope.composer.draft.text.isEmpty)

        var most = 0
        try await settled("the message is recorded") {
            let pending = scope.transcript.pending.shown.filter { $0.clientMutationId == record.clientMutationId }.count
            let recorded = scope.recordedMessages.filter { $0 == text }.count
            most = max(most, pending + recorded)
            return pending == 0 && recorded == 1
        }
        #expect(most == 1)
    }

    @Test func aPendingInputTheThreadHasRecordedIsNotShownTwice() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        try scope.composer.setText("One more thing about replays")
        let record = try scope.composer.send()
        try await settled("the message is recorded") {
            scope.thread.model?.turns.contains { $0.items.contains { $0.clientMutationId == record.clientMutationId } }
                == true
        }

        // The outbox still names the message, as it does until its own
        // settling catches up, and another one waits behind it.
        let transcript = SessionTranscript(
            thread: scope.thread,
            pendingInputs: {
                [
                    PendingInput(id: record.clientMutationId, text: "recorded", attachmentCount: 0, delivery: .sending),
                    PendingInput(id: "not-recorded", text: "waiting", attachmentCount: 0, delivery: .sending),
                ]
            },
            persistence: InMemoryPersistence(), readingKey: "reading.test")
        transcript.project()

        #expect(transcript.pending.shown.map(\.clientMutationId) == ["not-recorded"])
    }

    // A frame rebuilds only the turns it changed: the rows of turns before
    // it are the ones the last projection handed out.
    @Test func aNewTurnLeavesTheEarlierTurnsRowsAsTheyWere() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        func activities(_ rows: [TranscriptRow], in turns: Set<String>) -> [String: Activity] {
            var found: [String: Activity] = [:]
            for row in TranscriptRows.unrolled(rows) {
                guard let turn = row.turnId, turns.contains(turn), case .activity(let activity) = row.content else {
                    continue
                }
                found[row.key] = activity
            }
            return found
        }
        let earlierTurns = Set(scope.thread.model?.turns.map(\.id) ?? [])
        let before = activities(scope.transcript.timeline, in: earlierTurns)
        #expect(!before.isEmpty)

        try scope.composer.setText("And what about retries after a restart?")
        let record = try scope.composer.send()
        try await settled("the message is recorded") {
            scope.thread.model?.turns.contains { $0.items.contains { $0.clientMutationId == record.clientMutationId } }
                == true && scope.recordedMessages.contains("And what about retries after a restart?")
        }

        let after = activities(scope.transcript.timeline, in: earlierTurns)
        #expect(Set(after.keys) == Set(before.keys))
        #expect(before.allSatisfy { key, activity in after[key]?.sharesItem(with: activity) == true })
    }

    @Test func rereadingAThreadFoldsTheAnswerItReturns() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .approval))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }

        let response = try await scope.thread.reread()

        #expect(response.thread.evener.ref == scope.ref)
        #expect(scope.thread.model?.pendingEscalations == response.thread.evener.pendingEscalations)
        #expect(scope.thread.model?.history?.appliedGeneration == response.requestGeneration)
    }

    // MARK: Sharing

    @Test func aSessionScopeHeldByTwoHoldersIsOneScope() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .question)

        let first = hub.open(ref)
        let second = hub.open(ref)
        #expect(first.scope === second.scope)
        #expect(first.scope.thread === hub.threads.store(for: ref))

        first.release()
        // The other holder still has the scope and its subscription.
        #expect(hub.threads.store(for: ref) === second.scope.thread)
        #expect(hub.open(ref).scope === second.scope)
    }

    @Test func theLastHolderLeavingClosesTheScope() async throws {
        let (_, hub) = try await AppHarness.exploring(.idle)
        let ref = try #require(hub.board.bands.idle.first?.ref)

        let first = hub.open(ref)
        let second = hub.open(ref)
        let scope = first.scope
        first.release()
        second.release()
        // Releasing twice gives nothing up twice.
        second.release()

        #expect(hub.threads.store(for: ref) == nil)
        #expect(hub.open(ref).scope !== scope)
    }

    @Test func aHandleThatIsDroppedReleasesItsShare() async throws {
        let (_, hub) = try await AppHarness.exploring(.idle)
        let ref = try #require(hub.board.bands.idle.first?.ref)

        var handle: SessionScopeHandle? = hub.open(ref)
        #expect(handle?.scope.ref == ref)
        handle = nil

        try await settled("the dropped handle's scope closes") { hub.threads.store(for: ref) == nil }
    }

    // MARK: The Board

    // An archive is journaled in the app's own storage before it goes out,
    // so one whose outcome was never learned is still known after a
    // relaunch, and settled then.
    @Test func anArchiveInFlightIsKnownToTheNextLaunch() async throws {
        final class Scripted { var board: BoardHarness? }
        let scripted = Scripted()
        let harness = try AppHarness(saved: [.standard]) { hub, _ in
            let board = try BoardHarness(saved: hub)
            scripted.board = board
            return board.session
        }
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        let board = try #require(scripted.board)
        try await board.connect()
        let sessionID = "abcdefghijklmnopqrstuv"
        await board.answerBoot(live: [
            NavFixture.session("local:\(sessionID)") { row in
                row.sessionId = sessionID
                row.live = true
            }
        ])
        try await settled("the Board loads") { hub.board.loaded && !hub.board.bands.idle.isEmpty }
        let shown = hub.board.observe()
        let row = try #require(hub.board.bands.idle.first)
        #expect(hub.board.canArchive(row))

        let archiving = Task { await hub.board.archive(row) }
        #expect(await board.next(WireMethod.evenerArchiveSet.name) != nil)

        let relaunched = BoardStore(session: hub.session, persistence: harness.persistence)
        #expect(relaunched.isArchiving(row))
        shown.end()
        await board.close()
        _ = await archiving.value
    }

    // The demo's sessions carry ids shaped like a hub's own, so a row of the
    // demo's Board is archived the way any hub's row is.
    @Test func aDemoSessionIsArchivedFromTheBoard() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let shown = hub.board.observe()
        defer { shown.end() }
        let row = try #require(hub.board.bands.idle.first)
        let next = try #require(hub.board.bands.idle.dropFirst().first)
        let delegates = try await hub.session.call(
            .evenerThreadDelegatesList, SessionActivityListParams(ref: DemoHub.ref(of: .working), scope: .session))
        let offBoard = try #require(delegates.delegates.first?.childRef)
        #expect(!offBoard.isEmpty && hub.row(for: offBoard) == nil)
        harness.app.router.open(offBoard)
        harness.app.router.open(row.ref)
        harness.app.router.open(next.ref)
        #expect(hub.board.canArchive(row))

        // The Board can archive an earlier visit while a different conversation is open.
        #expect(await hub.board.archive(row) == .confirmed)
        try await settled("the row leaves Recent") { !hub.board.bands.idle.contains { $0.ref == row.ref } }
        #expect(hub.recentConversations.map(\.ref) == [offBoard])

        // Archiving from the conversation closes it after the Board takes the change.
        #expect(await hub.board.archive(next) == .confirmed)
        harness.app.router.closeConversation()
        #expect(hub.recentConversations.map(\.ref) == [offBoard])
    }

    // Search shows an archived session for what the hub says it is, and
    // what it shows is current after an archive.
    @Test func aSessionArchivedWhileSearchedForIsListedAsArchived() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let shown = hub.board.observe()
        let row = try #require(hub.board.bands.idle.first)
        let search = hub.board.search
        search.setQuery(row.title)
        func found() -> SearchResultRow? { search.sessionResults().first { $0.result.ref == row.ref } }
        try await settled("the session is found among the live ones") { found()?.live == true }

        #expect(await hub.board.archive(row) == .confirmed)
        try await settled("the session is found as archived") {
            found().map { !$0.live && $0.result.archived } == true
        }
        #expect(search.sessionResults(liveOnly: true).allSatisfy { $0.result.ref != row.ref })
        shown.end()
    }

    // MARK: The Needs-you deck

    @Test func answeringACardClearsItAndAdvancesTheDeck() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let before = hub.deck.cards.map(\.ref)
        let card = try #require(hub.deck.cards.first { $0.row.state == .question })
        // The card shows the question from the Board's row at once.
        #expect(card.row.question?.options.isEmpty == false)
        let following = try #require(before.drop { $0 != card.ref }.dropFirst().first)

        try await settled("the card becomes answerable") { card.isAnswerable }
        let question = try #require(card.question)
        #expect(question.options.map(\.label) == card.row.question?.options)
        // Choosing only chooses; Send sends.
        card.choose(question.options[0])
        #expect(card.answer?.resolution == .option(labels: [question.options[0].label]))
        #expect(card.scope?.questions.questions.isEmpty == false)
        #expect(card.sendAnswers() == .sent)

        try await settled("the card leaves the deck") { !hub.deck.cards.contains { $0.ref == card.ref } }
        // It left on the person's answer, before the Board heard of it.
        #expect(hub.board.bands.needsYou.contains { $0.ref == card.ref })
        #expect(hub.deck.cards.map(\.ref) == before.filter { $0 != card.ref })
        #expect(hub.deck.next(after: card.ref)?.ref == before.first { $0 != card.ref })
        #expect(hub.deck.cards.contains { $0.ref == following })
        // The answer went through the session's own scope, to the hub.
        let scope = hub.open(card.ref).scope
        try await settled("the hub has the answer") { scope.thread.model?.askPending == false }
        try await settled("the Board row leaves Needs you") {
            !hub.board.bands.needsYou.contains { $0.ref == card.ref }
        }
    }

    // A session that asked two questions shows them on its card one after
    // another: choosing an answer to the first moves on to the second, whose
    // options combine, and Send sends both.
    @Test func aCardAnswersSeveralQuestionsOneAfterAnother() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let card = try #require(hub.deck.cards.first { ($0.row.question?.count ?? 0) > 1 })
        hub.deck.prepare(card.ref)
        try await settled("the card becomes answerable") { card.isAnswerable }

        let first = try #require(card.question)
        #expect(!first.multiSelect)
        // The second question has not been on show, so Send cannot answer it.
        #expect(card.sendAnswers() == .notReady)
        card.choose(first.options[0])
        let second = try #require(card.question)
        #expect(second.key != first.key)
        #expect(second.multiSelect)
        card.choose(second.options[0])
        card.choose(second.options[1])
        #expect(card.answer?.resolution == .option(labels: [second.options[0].label, second.options[1].label]))
        #expect(card.sendAnswers() == .sent)

        try await settled("the card leaves the deck") { !hub.deck.cards.contains { $0.ref == card.ref } }
    }

    @Test func resolvingAnApprovalFromItsCardClearsIt() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let card = try #require(hub.deck.cards.first { $0.row.state == .approval })
        #expect(card.row.approval != nil)

        try await settled("the card becomes answerable") { card.isAnswerable }
        let approval = try #require(card.approval)
        #expect(approval.tool == card.row.approval?.tool)
        await card.resolve(approval, approve: true)

        try await settled("the card leaves the deck") { !hub.deck.cards.contains { $0.ref == card.ref } }
        let scope = hub.open(card.ref).scope
        try await settled("the hub has the decision") { scope.thread.model?.pendingEscalations.isEmpty == true }
        try await settled("the Board row leaves Needs you") {
            !hub.board.bands.needsYou.contains { $0.ref == card.ref }
        }
    }

    @Test(arguments: [false, true])
    func aBoardDecisionCannotActOnTheApprovalThatReplacedItsDisplayedRequest(_ approve: Bool) async throws {
        let first = SandboxEscalationRequested(threadId: Kit.threadId, ref: Kit.ref, escalationId: "first",
                                               tool: "read_file", deniedPath: "/outside/instructions.md")
        let second = SandboxEscalationRequested(threadId: Kit.threadId, ref: Kit.ref, escalationId: "second",
                                                tool: "write_file", deniedPath: "/outside/settings.json")
        let summary = NavFixture.session(Kit.ref, state: "approval") {
            $0.approvalTool = first.tool
            $0.approvalTarget = first.deniedPath
        }
        let card = NeedsYouCard(row: BoardRow(summary: summary, state: .approval, unseen: false, reason: nil, pulse: nil))
        #expect(card.approval == nil)
        #expect(!card.isAnswerable)
        let method = WireMethod.evenerSandboxEscalationResolve.name
        let wire = try BoardHarness(results: [method: "{}"])
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        card.prepare { hub.open($0) }
        defer { card.release(); hub.shutDown() }
        func answerRead(pending: [SandboxEscalationRequested]) async throws {
            let read = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
            let params = try read.params(as: ThreadReadParams.self)
            var history = Kit.read([], requestGeneration: params.requestGeneration)
            history.thread.evener.pendingEscalations = pending
            wire.reply(read, history)
        }
        try await answerRead(pending: [first])
        try await settled("the card displays the first live request") { card.approval == first && card.isAnswerable }
        let displayed = try #require(card.approval)
        wire.notify(.evenerSandboxEscalationRequested, second)
        wire.notify(.evenerSandboxEscalationResolved, SandboxEscalationResolved(threadId: Kit.threadId, ref: Kit.ref,
                                                                                 escalationId: displayed.escalationId))
        try await settled("the live target changes before navigation refreshes") { card.approval == second }
        #expect(card.row.approval?.target == displayed.deniedPath)

        func decisions() throws -> [SandboxEscalationResolveParams] {
            try (wire.socket?.sentFrames ?? []).compactMap(SentFrame.init).filter { $0.method == method }
                .map { try $0.params(as: SandboxEscalationResolveParams.self) }
        }
        var staleResult: Bool?
        Task { staleResult = await card.resolve(displayed, approve: approve) }
        try await settled("the stale tap is handled") { staleResult != nil || (try? decisions().isEmpty) == false }
        try #require(try decisions().isEmpty)
        #expect(staleResult == false)
        let replacement = try #require(card.approval)
        #expect(replacement.tool == second.tool && replacement.deniedPath == second.deniedPath)
        let fresh = Task { await card.resolve(replacement, approve: approve) }
        _ = try #require(await wire.next(method))
        wire.notify(.evenerSandboxEscalationResolved, SandboxEscalationResolved(threadId: Kit.threadId, ref: Kit.ref,
                                                                                 escalationId: second.escalationId))
        try await answerRead(pending: [])
        #expect(await fresh.value)
        #expect(try decisions() == [SandboxEscalationResolveParams(ref: Kit.ref, escalationId: second.escalationId, approve: approve)])
    }

    @Test func aCardAndAConversationShareOneScope() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let card = try #require(hub.deck.cards.first { $0.row.state == .question })
        try await settled("the card becomes answerable") { card.isAnswerable }

        harness.app.router.open(card.ref)

        let scope = try #require(hub.conversation)
        #expect(scope.questions.questions.map(\.key) == card.question.map { [$0.key] })
        #expect(scope.thread === hub.threads.store(for: card.ref))
    }

    @Test func retryingAFailedCardStartsWorkAndClearsIt() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let card = try #require(hub.deck.cards.first { $0.row.state == .failed })
        #expect(hub.deck.cards.first?.ref == card.ref)

        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())

        try await settled("the card leaves the deck") { !hub.deck.cards.contains { $0.ref == card.ref } }
    }

    // MARK: Alerts

    // The demo's failed session, once retried, works for a while and then
    // asks to run a command outside its sandbox: a session that starts
    // needing the person while the app is open.

    enum AlertSituation: CaseIterable { case immediate, editing, openDocument, resolved, muted, holdingDisabled }

    @Test(arguments: AlertSituation.allCases)
    func aSessionThatStartsNeedingThePersonRaisesAnAlert(_ situation: AlertSituation) async throws {
        let (harness, hub) = try await AppHarness.exploring()
        #expect(harness.app.alert == nil)
        let ref = DemoHub.ref(of: .failed)
        // Another session is on screen.
        harness.app.router.open(DemoHub.ref(of: .long))
        let owner = UUID()
        if [.editing, .resolved, .holdingDisabled].contains(situation) {
            harness.app.setAlertEditing(owner, active: true)
        }
        if situation == .openDocument {
            try await settled("the open conversation has a working directory") { hub.conversation?.thread.model != nil }
            let model = try #require(hub.conversation?.thread.model)
            harness.app.router.push(.document(try #require(WorkingFile(path: "README.md", model: model))))
        }
        if situation == .muted { harness.app.settings.questionAlerts = false }
        if situation == .holdingDisabled { harness.app.settings.holdAlerts = false }
        let card = try #require(hub.deck.cards.first { $0.ref == ref })
        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())
        try await settled("the retried session is working") {
            hub.board.bands.working.contains { $0.ref == ref }
        }
        #expect(harness.app.alert == nil)

        try await harness.advancing(until: "the session asks for approval") {
            hub.deck.cards.contains { $0.ref == ref && $0.row.state == .approval }
        }

        switch situation {
        case .muted:
            #expect(harness.app.alert == nil && harness.app.alertsRaised == 0)
            return
        case .resolved:
            #expect(harness.app.alert == nil && harness.app.alertsRaised == 0)
            let approval = try #require(hub.deck.cards.first { $0.ref == ref })
            try await settled("approval is actionable") { approval.isAnswerable }
            await approval.resolve(try #require(approval.approval), approve: true)
            try await settled("the Board has withdrawn the answered approval") {
                !hub.board.bands.needsYou.contains { $0.ref == ref && $0.state == .approval }
            }
            harness.app.setAlertEditing(owner, active: false)
            #expect(harness.app.alert == nil)
            #expect(harness.app.alertsRaised == 0)
            return
        case .editing, .openDocument:
            #expect(harness.app.alert == nil && harness.app.alertsRaised == 0)
            if situation == .editing { harness.app.setAlertEditing(owner, active: false) }
            else { harness.app.router.path.removeLast() }
            try await settled("the deferred alert appears") { harness.app.alert?.ref == ref }
        case .immediate, .holdingDisabled: break
        }
        let alert = try #require(harness.app.alert)
        #expect(alert.ref == ref)
        #expect(alert.row.state == .approval)
        #expect(alert.row.approval != nil)
        harness.app.open(alert)
        #expect(harness.app.router.selectedSession == ref)
        #expect(harness.app.alert == nil)
    }

    @Test func theSessionOnScreenRaisesNoAlert() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .failed)
        harness.app.router.open(ref)
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        #expect(scope.retry())

        try await harness.advancing(until: "the session asks for approval") {
            hub.deck.cards.contains { $0.ref == ref && $0.row.state == .approval }
        }

        #expect(harness.app.alert == nil)
    }

    @Test func anAlertLeavesByItself() async throws {
        let appClock = ManualClock()
        let (harness, hub) = try await AppHarness.exploring(appClock: appClock)
        let ref = DemoHub.ref(of: .failed)
        let card = try #require(hub.deck.cards.first { $0.ref == ref })
        try await settled("the card becomes answerable") { card.isAnswerable }
        #expect(card.retry())
        try await harness.advancing(until: "the alert is raised") { harness.app.alert?.ref == ref }

        // The alert's timer may not be asleep yet when time first moves, so
        // time keeps moving until the alert has gone.
        try await settled("the alert leaves") {
            if harness.app.alert == nil { return true }
            appClock.advance(by: AppModel.alertDuration)
            return false
        }
    }

    // MARK: The scene

    @Test func aSuspendAndResumeLeavesTheStateCurrent() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        try await settled("the transcript loads") { scope.transcript.loaded }
        let before = scope.recordedItemCount
        let generation = hub.session.generation

        await harness.app.sceneChanged(to: .background)
        #expect(hub.reach == .paused)
        // The agent keeps working while the app is away.
        for _ in 0..<24 { harness.clock.advance(by: .seconds(5)) }

        await harness.app.sceneChanged(to: .active)

        try await settled("the connection is back") { hub.reach == .connected && hub.session.generation > generation }
        try await settled("the Board is current") { hub.board.loaded && !hub.board.retained }
        try await settled("the transcript caught up") { scope.recordedItemCount > before }
        #expect(hub.conversation === scope)
        #expect(harness.app.router.selectedSession == scope.ref)
    }

    // MARK: A hub the app cannot talk to

    @Test func aHubOnAnotherProtocolIsToldApartByWhoMustUpdate() async throws {
        for (speaking, expected) in [(DemoProtocol.newer, HubReach.appNeedsUpdate), (.older, .hubNeedsUpdate)] {
            let demo = DemoHub(scenario: .empty, clock: SteppedClock(), speaking: speaking)
            let appClock = ManualClock()
            let harness = try AppHarness(
                saved: [.empty], appClock: appClock,
                connect: { hub, client in
                    try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http, clock: appClock)
                })
            await harness.app.start()
            let hub = try #require(harness.app.hub)

            try await settled("the handshake is refused") { hub.reach == expected }
        }
    }

    @Test func aRefusedCredentialIsSaidAsOne() async throws {
        let appClock = ManualClock()
        let harness = try AppHarness(
            saved: [.empty], appClock: appClock,
            connect: { hub, client in
                try HubSession(
                    hub: hub, client: client, dial: { throw WireTransportError.unauthorized },
                    http: RecordingHTTPClient(), clock: appClock)
            })
        await harness.app.start()
        let hub = try #require(harness.app.hub)

        try await settled("the credential is refused") { hub.reach == .credentialRefused }
    }

    @Test func aHubThatDoesNotAnswerIsUnreachableOnlyAfterAMoment() async throws {
        struct NoAnswer: Error {}
        let appClock = ManualClock()
        let harness = try AppHarness(
            saved: [.empty], appClock: appClock,
            connect: { hub, client in
                try HubSession(
                    hub: hub, client: client, dial: { throw NoAnswer() }, http: RecordingHTTPClient(),
                    clock: appClock)
            })
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        // The first failed attempts are not worth a word.
        #expect(hub.reach == .connecting)

        try await settled("the hub is said to be out of reach") {
            if hub.reach == .unreachable { return true }
            appClock.advance(by: HubScope.unreachableNoticeDelay)
            return false
        }
        // Nothing takes over: the Board is still the Board.
        #expect(harness.app.hub === hub)
    }

    @Test func aHubThatNeedsAnUpdateIsTriedAgainByItself() async throws {
        let updated = Mutex(false)
        // A hub that answers the handshake with another protocol until it
        // is updated, and with this app's own from then on.
        let scripted = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, frame.method == WireMethod.initialize.name else {
                return []
            }
            let version = updated.withLock { $0 } ? WireProtocol.version : "\(WireProtocol.version)-older"
            let answer = try! JSONEncoder().encode(InitializeResponse(protocolVersion: version))
            return [#"{"id":\#(id),"result":\#(String(decoding: answer, as: UTF8.self))}"#]
        })
        let appClock = ManualClock()
        let harness = try AppHarness(
            saved: [.empty], appClock: appClock,
            connect: { hub, client in
                try HubSession(
                    hub: hub, client: client, dial: scripted.dialer, http: RecordingHTTPClient(), clock: appClock)
            })
        await harness.app.start()
        let first = try #require(harness.app.hub)
        try await settled("the hub is found to need an update") { first.reach == .hubNeedsUpdate }
        harness.app.router.present(.settings)

        // While the hub stays as it is, each new try says the same thing:
        // the screen that explains it never gives way to an empty Board.
        var saidOtherwise = false
        try await settled("the app tries again") {
            if harness.app.hub?.reach != .hubNeedsUpdate { saidOtherwise = true }
            if harness.app.hub !== first { return true }
            appClock.advance(by: .seconds(1))
            return false
        }
        #expect(!saidOtherwise)
        #expect(harness.app.hub?.reach == .hubNeedsUpdate)

        updated.withLock { $0 = true }

        try await settled("the app connects by itself") {
            if harness.app.hub?.reach == .connected { return true }
            appClock.advance(by: .seconds(1))
            return false
        }
        #expect(harness.app.hub !== first)
        // What the person had open is still open.
        #expect(harness.app.router.sheet == .settings)
    }

    // MARK: Switching hubs

    @Test func choosingAnotherHubForAShareKeepsTheChooserOnItsNewBoard() async throws {
        let harness = try AppHarness(saved: [.standard, .empty])
        let app = harness.app
        await app.start()
        let first = try #require(app.hub)
        try await settled("first hub has destinations") { !first.board.bands.working.isEmpty }
        app.router.open(DemoHub.ref(of: .working))
        app.router.present(.sharedItems)
        let otherID = harness.saved[1].id
        app.chooseShareHub(otherID)
        try await settled("destination hub is loaded") { app.hub?.hub.id == otherID && app.hub?.board.loaded == true }
        #expect(app.router.sheet == .sharedItems)
        #expect(app.router.selectedSession == nil)
        #expect(app.hub?.board.live.rows.isEmpty == true)
        #expect(first.conversation == nil)

        app.router.present(.sharedItems)
        app.hubs.activate(harness.saved[0].id)
        try await settled("ordinary switch returns to the first hub") { app.hub?.hub.id == first.hub.id }
        #expect(app.router.sheet == nil)
    }

    @Test func switchingHubsTearsTheOldScopeDown() async throws {
        let harness = try AppHarness(saved: [.standard, .empty])
        await harness.app.start()
        let old = try #require(harness.app.hub)
        try await settled("the first Board loads") { old.board.loaded }
        harness.app.router.open(DemoHub.ref(of: .working))
        let conversation = try #require(old.conversation)
        try await settled("the transcript loads") { conversation.transcript.loaded }
        harness.app.router.present(.overview(ref: conversation.ref))

        harness.app.hubs.activate(harness.saved[1].id)

        try await settled("the app moves to the other hub") { harness.app.hub?.hub.id == harness.saved[1].id }
        let new = try #require(harness.app.hub)
        #expect(new !== old)
        // Nothing of the old hub is still selected or presented.
        #expect(harness.app.router.selectedSession == nil)
        #expect(harness.app.router.sheet == nil)
        #expect(harness.app.router.path.isEmpty)
        #expect(old.conversation == nil)
        #expect(old.threads.store(for: conversation.ref) == nil)
        try await settled("the old connection closes") {
            if case .closed = old.session.connectionState { return true }
            return false
        }
        try await settled("the new Board loads") { new.board.loaded }
        #expect(new.board.bands.needsYou.isEmpty)
        #expect(new.board.bands.working.isEmpty)
    }

    // A debug launch starts the demo before the saved hubs are read. The
    // saved hub that loads then is the one the demo began over, not one the
    // person picked, so the demo stays and the saved hub is kept.
    @Test func aDemoStartedBeforeLaunchOutlastsTheSavedHubsLoading() async throws {
        let harness = try AppHarness(saved: [.standard])
        harness.app.exploreDemo()

        await harness.app.start()

        let hub = try #require(harness.app.hub)
        #expect(hub.isDemo)
        #expect(harness.app.hubs.hubs.map(\.id) == harness.saved.map(\.id))
        #expect(harness.app.hubs.activeHub?.id == harness.saved[0].id)
    }

    @Test func pickingASavedHubEndsTheDemo() async throws {
        let harness = try AppHarness(saved: [.standard, .idle])
        await harness.app.start()
        harness.app.exploreDemo()
        #expect(harness.app.hub?.isDemo == true)

        harness.app.hubs.activate(harness.saved[1].id)

        try await settled("the picked hub replaces the demo") {
            harness.app.hub?.hub.id == harness.saved[1].id
        }
        #expect(harness.app.hub?.isDemo == false)
    }

    @Test func leavingTheDemoReturnsToFirstRun() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .working))

        harness.app.leaveDemo()

        #expect(harness.app.hub == nil)
        #expect(harness.app.router.selectedSession == nil)
        try await settled("the demo's connection closes") {
            if case .closed = hub.session.connectionState { return true }
            return false
        }
    }

    // MARK: Settings

    @Test func theAlertCategoriesAreIndependentOfEachOtherAndHaptics() throws {
        let settings = try AppHarness().app.settings
        settings.alertHaptics = false
        settings.failureAlerts = false
        #expect(!settings.wantsAlert(for: .failed))
        #expect(settings.wantsAlert(for: .question))
        #expect(settings.wantsAlert(for: .approval))
        #expect(settings.wantsAlert(for: .awaitingAnswer))
        settings.failureAlerts = true
        settings.questionAlerts = false
        #expect(!settings.wantsAlert(for: .awaitingAnswer))
        #expect(settings.wantsAlert(for: .failed))
        #expect(!settings.wantsAlert(for: .question))
        #expect(!settings.wantsAlert(for: .approval))
        #expect(settings.wantsAlert(for: .warning))
        #expect(settings.wantsAlert(for: .restartNeeded))
        #expect(!settings.wantsAlert(for: .idle))
    }

    @Test func settingsStartAtTheDesignsDefaultsAndPersist() async throws {
        let harness = try AppHarness()
        let settings = harness.app.settings
        #expect(settings.openAtUnread)
        #expect(settings.alertHaptics)
        #expect(settings.failureAlerts && settings.questionAlerts && settings.holdAlerts)
        #expect(settings.appearance == .system)
        #expect(settings.textSize == .system)
        #expect(settings.codeSize == .followText)
        #expect(settings.spacing == .comfortable)

        settings.openAtUnread = false
        settings.alertHaptics = false
        settings.failureAlerts = false
        settings.questionAlerts = false
        settings.holdAlerts = false
        settings.appearance = .dark
        settings.textSize = .larger
        settings.codeSize = .extraLarge
        settings.spacing = .compact

        let relaunched = AppSettings(persistence: harness.persistence)
        #expect(!relaunched.openAtUnread)
        #expect(!relaunched.alertHaptics)
        #expect(!relaunched.failureAlerts && !relaunched.questionAlerts && !relaunched.holdAlerts)
        #expect(relaunched.appearance == .dark)
        #expect(relaunched.textSize == .larger)
        #expect(relaunched.codeSize == .extraLarge)
        #expect(relaunched.spacing == .compact)
    }

    @Test func readingPreferencesKeepExistingChoicesWhenAFieldIsMissingOrUnknown() throws {
        struct Saved: Encodable {
            var openAtUnread = false
            var alertHaptics = true
            var appearance: String?
            var codeSize: String?
        }
        let harness = try AppHarness()
        try harness.persistence.save(Saved(), forKey: "app.settings")
        let original = AppSettings(persistence: harness.persistence)
        #expect(!original.openAtUnread)
        #expect(original.failureAlerts && original.questionAlerts && original.holdAlerts)
        #expect(original.spacing == .comfortable)

        try harness.persistence.save(Saved(appearance: "unknown", codeSize: "smaller"), forKey: "app.settings")
        let settings = AppSettings(persistence: harness.persistence)
        #expect(!settings.openAtUnread)
        #expect(settings.appearance == .system)
        #expect(settings.codeSize == .smaller)
    }
}

@MainActor
private final class Announced {
    var selections: [String?] = []
}

@MainActor
@Suite struct AppRouterTests {
    @Test func inspectingADelegateKeepsTheParentConversationMounted() {
        let router = AppRouter()
        router.open("root")
        router.present(.overview(ref: "root", section: .agents))
        router.push(.delegate(ref: "child"))
        router.present(.overview(ref: "child", section: .jobs))
        router.push(.jobLog(ownerRef: "child", jobId: "build"))

        #expect(router.selectedSession == "root")
        #expect(router.path.isEmpty)
        #expect(router.sheet == .overview(ref: "root", section: .agents))
        #expect(router.inspectorPath == [
            .overview(ref: "root", section: .agents), .conversation(.delegate(ref: "child")),
            .overview(ref: "child", section: .jobs), .conversation(.jobLog(ownerRef: "child", jobId: "build"))
        ])
        router.inspectorPath.removeLast()
        #expect(router.inspectorPath.last == .overview(ref: "child", section: .jobs))
        router.inspectorPath.removeLast(2)
        #expect(router.inspectorPath.last == .overview(ref: "root", section: .agents))
        router.open("other")
        #expect(router.inspectorPath.isEmpty)
        #expect(router.sheet == nil)
    }

    @Test func aResumedInspectorKeepsChildNavigationAndDropsEvidenceFromTheReplacedSession() {
        let router = AppRouter()
        router.open("root")
        router.present(.overview(ref: "root", section: .agents))
        router.push(.delegate(ref: "child"))
        router.present(.overview(ref: "child", section: .jobs))
        router.push(.jobLog(ownerRef: "child", jobId: "old"))

        router.followResume(from: "root", to: "resumed-root")
        #expect(router.sheet == .overview(ref: "resumed-root", section: .agents))
        #expect(router.inspectorPath.last == .conversation(.jobLog(ownerRef: "child", jobId: "old")))
        router.followResume(from: "child", to: "resumed-child")
        #expect(router.inspectorPath == [
            .overview(ref: "resumed-root", section: .agents), .conversation(.delegate(ref: "resumed-child")),
            .overview(ref: "resumed-child", section: .jobs)
        ])
        #expect(router.selectedSession == "resumed-root")
        #expect(router.path.isEmpty)
    }

    @Test func swipingTheInspectorAwayDropsItsPathAndTranscriptActionsUseTheConversationStack() {
        let router = AppRouter()
        router.open("root")
        router.present(.overview(ref: "root", section: .agents))
        router.push(.delegate(ref: "child"))

        // The system writes nil through the sheet's binding on interactive dismissal.
        router.sheet = nil
        #expect(router.inspectorPath.isEmpty)
        router.push(.evidence(ref: "root", rowKey: "call"))
        #expect(router.path == [.evidence(ref: "root", rowKey: "call")])
        router.present(.overview(ref: "root"))
        #expect(router.inspectorPath.isEmpty)
    }

    @Test func choosingTheSelectedParentFromANestedInspectorReturnsToItsTranscript() {
        let router = AppRouter()
        router.open("parent")
        router.push(.delegate(ref: "child"))
        router.present(.overview(ref: "child", section: .agents))
        router.push(.delegate(ref: "grandchild"))

        router.open("parent")
        #expect(router.selectedSession == "parent")
        #expect(router.path.isEmpty)
        #expect(router.inspectorPath.isEmpty)
        #expect(router.sheet == nil)
    }

    @Test func openingASessionSelectsItAndClearsWhatWasPushed() {
        let router = AppRouter()
        let announced = Announced()
        router.selectionChanged = { announced.selections.append($0) }

        router.open("local:a")
        router.push(.delegate(ref: "local:child"))
        router.push(.jobLog(ownerRef: "local:a", jobId: "job_1"))
        #expect(router.selectedSession == "local:a")
        #expect(router.path.count == 2)

        router.open("local:b")
        #expect(router.selectedSession == "local:b")
        #expect(router.path.isEmpty)
        // Opening the session already open changes nothing.
        router.push(.evidence(ref: "local:b", rowKey: "call_1"))
        router.open("local:b")
        #expect(router.path.count == 1)
        #expect(announced.selections == ["local:a", "local:b"])
    }

    @Test func aSheetIsPresentedOneAtATimeAndResetClearsEverything() {
        let router = AppRouter()
        router.open("local:a")
        router.present(.newSession)
        router.present(.overview(ref: "local:a"))
        #expect(router.sheet == .overview(ref: "local:a"))

        router.reset()

        #expect(router.selectedSession == nil)
        #expect(router.sheet == nil)
        #expect(router.path.isEmpty)
    }

    @Test func resumingFollowsTheReplacedSessionWithoutPullingSomeoneOutOfTheirCurrentConversation() {
        let router = AppRouter()
        router.open("parent")
        router.push(.delegate(ref: "child"))
        router.followResume(from: "parent", to: "new-parent")
        #expect(router.selectedSession == "new-parent")
        #expect(router.path == [.delegate(ref: "child")])
        router.present(.overview(ref: "child"))
        router.followResume(from: "child", to: "new-child")
        #expect(router.path == [.delegate(ref: "new-child")])
        #expect(router.sheet == .overview(ref: "new-child"))
        router.open("another")
        router.followResume(from: "new-parent", to: "replaced-again")
        #expect(router.selectedSession == "another")
    }
}
