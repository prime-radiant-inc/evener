import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

@Suite(.timeLimit(.minutes(1)))
struct DemoSettingsTests {
    // MARK: Archive

    @Test func archivingASessionMovesItToItsProjectsArchivedTier() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let projects = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "catalog", catalog: "projects", offset: 0, limit: 50))
        let project = try #require(
            try projects.1.entities.map { try $0.value.decode(NavigationProjectSummary.self) }
                .first { $0.name == row.project })

        let answer = try await h.client.call(.evenerArchiveSet, ArchiveParams(
            kind: .session, id: row.ref, archived: true))

        #expect(answer.ok)
        #expect(!answer.navigationDeferred)
        #expect(answer.navigation.targets.contains { $0.kind == .section && $0.section == "live" })
        #expect(try await h.client.rows("live").contains { $0.ref == row.ref } == false)
        let archived = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "project_page", projectKey: project.key, tier: "archived",
            offset: 0, limit: 50))
        let archivedRows = try DemoClient.rows(archived.1)
        #expect(archivedRows.map(\.ref) == [row.ref])
        #expect(archivedRows.allSatisfy { $0.archived })

        // The bare session id names the same decision as its ref.
        _ = try await h.client.call(.evenerArchiveSet, ArchiveParams(
            kind: .session, id: row.sessionId, archived: false))
        #expect(try await h.client.rows("live").contains { $0.ref == row.ref })
    }

    @Test func archivingAProjectMovesItBetweenTheCatalogs() async throws {
        let h = try await DemoHarness()
        func catalog(_ name: String) async throws -> [NavigationProjectSummary] {
            let (_, snapshot) = try await h.client.navigation(NavigationReadParams(
                representationVersion: 3, resource: "catalog", catalog: name, offset: 0, limit: 50))
            return try snapshot.entities.map { try $0.value.decode(NavigationProjectSummary.self) }
        }
        let project = try #require(try await catalog("projects").first)

        let answer = try await h.client.call(.evenerArchiveSet, ArchiveParams(
            kind: .project, id: project.key, workingDir: project.workingDir, archived: true))

        #expect(answer.ok)
        #expect(try await catalog("projects").contains { $0.key == project.key } == false)
        #expect(try await catalog("archived_projects").map(\.key) == [project.key])
    }

    @Test func anArchiveThatNamesNothingIsRefused() async throws {
        let h = try await DemoHarness()
        for params in [
            ArchiveParams(kind: .session, id: "", archived: true),
            ArchiveParams(kind: ArchiveTargetKind(rawValue: "host"), id: "x", archived: true),
            ArchiveParams(kind: .project, id: "proj-unknown", archived: true),
        ] {
            do {
                _ = try await h.client.call(.evenerArchiveSet, params)
                Issue.record("an archive of nothing was accepted")
            } catch let error as WireCallError {
                #expect(error.evenerErrorInfo == ErrorInfo.invalidParams.rawValue)
            }
        }
    }

    // The Board confirms an archive by reading where the hub has the
    // session, so the demo answers that read in a form the app's own codec
    // takes.
    @Test func aLocationReadSaysWhereASessionSitsBeforeAndAfterItIsArchived() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        func location() async throws -> NavigationSessionLocation? {
            let key = NavigationResourceKey.location(ref: row.ref)
            let response = try await h.client.call(.evenerNavigationRead, key.readParams())
            guard case .snapshot(_, let graph) = try NavigationCodec.decode(key, response) else { return nil }
            return NavigationCodec.location(graph)
        }

        let before = try #require(try await location())
        #expect(before.ref == row.ref)
        #expect(before.topLevelRef == row.ref)
        #expect(before.topLevel)
        #expect(before.session?.sessionId == row.sessionId)
        #expect([NavigationProjectTier.current.rawValue, NavigationProjectTier.recent.rawValue].contains(before.tier))

        _ = try await h.client.call(.evenerArchiveSet, ArchiveParams(
            kind: .session, id: row.sessionId, archived: true))

        #expect(try await location()?.tier == BoardArchive.archivedTier)
    }

    // MARK: Search

    @Test func searchFindsALiveSessionByItsTitleWhateverTheCase() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.askPending })
        let words: [String] = row.title.components(separatedBy: " ")
        let word = try #require(words.max { $0.count < $1.count })

        let answer = try await h.client.call(.evenerSearch, SearchParams(query: "  \(word.uppercased()) "))

        let found = try #require(answer.live.first { $0.ref == row.ref })
        #expect(found.title == row.title)
        #expect(found.project == row.project)
        #expect(found.id == row.sessionId)
        // A result says what its session waits on, as its Board row does.
        #expect(found.askPending)
        #expect(answer.live.allSatisfy { $0.title.lowercased().contains(word.lowercased()) })
    }

    @Test func searchListsEndedSessionsAsPastAndLiveOnesAsLive() async throws {
        let h = try await DemoHarness()
        let live = Set(try await h.client.rows("live").map(\.ref))
        let projects = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "catalog", catalog: "projects", offset: 0, limit: 50))
        let project = try #require(
            try projects.1.entities.map { try $0.value.decode(NavigationProjectSummary.self) }
                .first { $0.name == "harbor" })

        // A project's folder matches every session that ran in it.
        let answer = try await h.client.call(.evenerSearch, SearchParams(query: project.workingDir))

        #expect(!answer.live.isEmpty)
        #expect(answer.live.allSatisfy { live.contains($0.ref) && $0.project == project.name })
        #expect(!answer.past.isEmpty)
        #expect(answer.past.allSatisfy {
            !live.contains($0.ref) && $0.state == WireSessionState.ended && !$0.age.isEmpty
        })
    }

    @Test func aSearchLeavesOutWhatIsArchivedOnlyWhenAskedForLive() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        _ = try await h.client.call(.evenerArchiveSet, ArchiveParams(kind: .session, id: row.ref, archived: true))

        let all = try await h.client.call(.evenerSearch, SearchParams(query: row.title))
        let liveOnly = try await h.client.call(.evenerSearch, SearchParams(query: row.title, scope: "live"))

        #expect(all.live.contains { $0.ref == row.ref && $0.archived })
        #expect(!liveOnly.live.contains { $0.ref == row.ref })
    }

    @Test func aSearchThatMatchesNothingAnswersEmptyAndABadScopeIsRefused() async throws {
        let h = try await DemoHarness()

        let answer = try await h.client.call(.evenerSearch, SearchParams(query: "no session says this"))
        #expect(answer.live.isEmpty)
        #expect(answer.past.isEmpty)

        do {
            _ = try await h.client.call(.evenerSearch, SearchParams(query: "harbor", scope: "everywhere"))
            Issue.record("the hub answered a scope it does not have")
        } catch let error as WireCallError {
            #expect(error.evenerErrorInfo == ErrorInfo.invalidParams.rawValue)
        }
    }

    // MARK: Rename

    @Test func renamingASessionAnnouncesTheNameAndChangesItsRow() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let read = try await h.client.history(row.ref)
        let name = "Replay signing, second pass"

        _ = try await h.client.call(.evenerThreadNameSet, ThreadNameSetParams(ref: row.ref, name: "  \(name)  "))

        let changed = try await h.client.next(.evenerThreadNameChanged) { $0.threadId == read.thread.id }
        #expect(changed.name == name)
        #expect(changed.ref == row.ref)
        #expect(try await h.client.history(row.ref).thread.name == name)
        #expect(try await h.client.rows("live").first { $0.ref == row.ref }?.title == name)
        do {
            _ = try await h.client.call(.evenerThreadNameSet, ThreadNameSetParams(ref: row.ref, name: "   "))
            Issue.record("a blank name was accepted")
        } catch let error as WireCallError {
            #expect(error.evenerErrorInfo == ErrorInfo.invalidParams.rawValue)
        }
    }

    // MARK: Model and effort

    @Test func choosingAModelAnnouncesItAndTheThreadReportsIt() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let read = try await h.client.history(row.ref)
        let models = try await h.client.call(.modelList, ModelListParams())
        let other = try #require(models.data.first {
            $0.provider != read.thread.evener.profile || $0.model != read.thread.modelProvider
        })

        _ = try await h.client.call(.threadModelSet, ThreadModelSetParams(
            ref: row.ref, modelProvider: other.provider, model: other.model))

        let changed = try await h.client.next(.threadModelChanged) { $0.threadId == read.thread.id }
        #expect(changed.model == other.model)
        #expect(changed.modelProvider == other.provider)
        #expect(changed.reasoningEffortLevels == other.reasoningEffortLevels)
        let reread = try await h.client.history(row.ref).thread
        #expect(reread.evener.profile == other.provider)
        #expect(reread.modelProvider == other.model)
        do {
            _ = try await h.client.call(.threadModelSet, ThreadModelSetParams(ref: row.ref, model: "no-such-model"))
            Issue.record("an unknown model was accepted")
        } catch let error as WireCallError {
            #expect(error.evenerErrorInfo == ErrorInfo.invalidParams.rawValue)
        }
    }

    @Test func choosingAnEffortAnnouncesItNormalized() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let read = try await h.client.history(row.ref)

        _ = try await h.client.call(.threadReasoningEffortSet, ThreadReasoningEffortSetParams(
            ref: row.ref, reasoningEffort: " LOW "))

        let changed = try await h.client.next(.threadReasoningEffortChanged) { $0.threadId == read.thread.id }
        #expect(changed.reasoningEffort == "low")
        #expect(try await h.client.history(row.ref).thread.evener.reasoningEffort == "low")
        let reportedDefault = read.thread.evener.defaultReasoningEffort
        #expect(!reportedDefault.isEmpty)
        _ = try await h.client.call(.threadReasoningEffortSet, ThreadReasoningEffortSetParams(
            ref: row.ref, reasoningEffort: reportedDefault))
        #expect(try await h.client.history(row.ref).thread.evener.reasoningEffort == reportedDefault)
        _ = try await h.client.call(.threadReasoningEffortSet, ThreadReasoningEffortSetParams(
            ref: row.ref, reasoningEffort: ""))
        let reset = try await h.client.history(row.ref).thread.evener
        #expect(reset.reasoningEffort.isEmpty)
        #expect(reset.defaultReasoningEffort == reportedDefault)
        do {
            _ = try await h.client.call(.threadReasoningEffortSet, ThreadReasoningEffortSetParams(
                ref: row.ref, reasoningEffort: "enormous"))
            Issue.record("an unknown effort was accepted")
        } catch let error as WireCallError {
            #expect(error.evenerErrorInfo == ErrorInfo.invalidParams.rawValue)
        }
    }

    // MARK: Images

    @Test func theStorysImageIsServedToAnAuthenticatedRead() async throws {
        let hub = DemoHub(clock: SteppedClock())
        let session = try await MainActor.run {
            try HubSession(
                hub: hub.savedHub, client: ClientInfo(name: "evener-ios-tests", version: "1"), dial: hub.dialer,
                http: hub.http)
        }
        let client = try await DemoClient(hub)
        let read = try await client.history(DemoHub.ref(of: .long), itemLimit: 200)
        let source = try #require(read.thread.turns.flatMap(\.items).flatMap(\.images).first?.url)

        let response = try await session.get(path: source, responseLimit: 4 * 1024 * 1024)

        #expect(response.status == 200)
        // PNG's eight-byte signature.
        #expect(response.body.prefix(8) == Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A]))
        // Without the token the route answers as a hub does.
        let bare = try await hub.http.send(
            HubHTTPRequest(method: .get, url: hub.origin.url(path: source)), responseLimit: 1024)
        #expect(bare.status == 401)
        let missing = try await session.get(path: "/s/none/images/0000", responseLimit: 1024)
        #expect(missing.status == 404)
    }

    @Test func anImageThePersonSendsIsServedBack() async throws {
        let h = try await DemoHarness()
        let row = try #require(try await h.client.rows("live").first { $0.state == "idle" })
        let read = try await h.client.history(row.ref)
        let bytes = Data([0x89, 0x50, 0x4E, 0x47, 1, 2, 3, 4])

        _ = try await h.client.call(.turnStart, TurnStartParams(
            ref: row.ref, clientMutationId: "photo-1", expectedInstanceId: read.thread.evener.instanceId,
            input: [
                InputItem(type: "text", text: "What does this show?"),
                InputItem(type: "image", mediaType: "image/png", data: bytes, name: "photo.png"),
            ]))

        let recorded = try await h.client.next(.historyUpdated) {
            $0.items.contains { $0.clientMutationId == "photo-1" }
        }
        let source = try #require(recorded.items.flatMap(\.images).first?.url)
        let response = try await h.hub.http.send(
            HubHTTPRequest(
                method: .get, url: h.hub.origin.url(path: source),
                headers: ["Authorization": "Bearer \(DemoHub.token)"]),
            responseLimit: 1024)
        #expect(response.status == 200)
        #expect(response.body == bytes)
    }

    // MARK: The socket

    @Test func theDemosSocketKeepsNoFrameItHasHandedOver() async throws {
        let socket = DemoSocket()
        for index in 0..<500 {
            try await socket.send(Data("{\"id\":\(index)}".utf8))
            #expect(await socket.nextSent() != nil)
            socket.deliver("{\"result\":\(index)}")
            _ = try await socket.receive()
        }
        #expect(socket.heldFrameCount == 0)

        await socket.close()
        #expect(await socket.nextSent() == nil)
        await #expect(throws: WireTransportError.closed) { try await socket.receive() }
    }

    // MARK: Named sessions

    @Test func everyNamedSessionExistsInTheStandardDemo() async throws {
        let h = try await DemoHarness()
        for alias in DemoSessionAlias.allCases {
            let read = try await h.client.history(DemoHub.ref(of: alias), subscribe: false)
            #expect(read.thread.evener.ref == DemoHub.ref(of: alias))
        }
        let needsYou = try await h.client.rows("needs_you")
        #expect(needsYou.first { $0.ref == DemoHub.ref(of: .question) }?.askPending == true)
        #expect(needsYou.first { $0.ref == DemoHub.ref(of: .approval) }?.approvalPending == true)
        #expect(needsYou.first?.ref == DemoHub.ref(of: .failed))
    }

    @Test func theTranscriptRowsScenarioHoldsItsUnevenSession() async throws {
        let h = try await DemoHarness(.transcriptRows)
        let read = try await h.client.history(DemoHub.transcriptRowsRef, subscribe: false)
        #expect(read.thread.evener.ref == DemoHub.transcriptRowsRef)
        let items = read.thread.turns.flatMap(\.items)
        #expect(items.contains { $0.exitCode == 127 })
        #expect(items.contains { $0.status == DemoValue.failed })
    }

    @Test func theWaitingSessionRestsOnRunningDelegatesInItsOwnBand() async throws {
        let h = try await DemoHarness()
        let live = try await h.client.rows("live")
        let row = try #require(live.first { $0.ref == DemoHub.ref(of: .waiting) })
        #expect(row.state == ThreadStatusType.idle)
        #expect((row.subagents?.running ?? 0) > 0)
        let board = BoardClassifier().bands(live: live, needsYou: [])
        #expect(board.waiting.first { $0.ref == row.ref }?.state == .waiting)
    }

    @Test func aRetriedFailureWorksThenAsksForApproval() async throws {
        let h = try await DemoHarness()
        let ref = DemoHub.ref(of: .failed)
        let read = try await h.client.history(ref)

        _ = try await h.client.send("continue", to: read.thread)

        let working = try await h.client.next(.threadStatusChanged) { $0.threadId == read.thread.id }
        #expect(working.status.type == "active")
        h.clock.advance(by: .seconds(120))
        let asked = try await h.client.next(.evenerSandboxEscalationRequested) { $0.threadId == read.thread.id }
        #expect(asked.kind == "file_tool")
        #expect(asked.tool == "edit_file")
        #expect(!asked.deniedPath.isEmpty)
        #expect(try await h.client.rows("needs_you").first { $0.ref == ref }?.approvalPending == true)
    }
}
