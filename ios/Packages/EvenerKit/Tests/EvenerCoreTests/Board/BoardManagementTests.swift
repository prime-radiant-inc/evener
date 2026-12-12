import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct BoardManagementTests {
    @Test func searchingWhileBrowsingTestRunsFindsAndOpensAnOrdinaryProject() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let board = hub.board
        board.showProjects()
        try await settled("ordinary projects loaded") { board.projects.loaded }
        let project = try #require(board.projects.rows.first { !$0.workingDir.isEmpty })
        board.selectCatalog(.testRuns)
        try await settled("test runs loaded") { board.projects.loaded }
        let run = try #require(board.projects.rows.first)
        board.expand(projectKey: run.key)
        try await settled("test project open") { board.projectGroups.first?.current.loaded == true }

        board.search.setQuery(project.workingDir)
        try await settled("search found the ordinary project") {
            board.search.projectResults(in: board.projects.rows).contains { $0.key == project.key }
        }
        #expect(board.catalog == .testRuns)
        board.expand(projectKey: project.key)
        try await settled("matching project's sessions loaded") {
            board.projectGroups.first { $0.id == project.key }?.sessions.isEmpty == false
        }

        board.search.setQuery("")
        try await settled("the browsed test run is still open") {
            board.projectGroups.first { $0.id == run.key && $0.expanded }?.current.loaded == true
        }
        #expect(board.catalog == .testRuns)
        #expect(!board.projects.rows.contains { $0.key == project.key })
    }

    @Test func testRunsHaveTheirOwnCatalogAndOpenInTheirOwningProject() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        hub.board.selectCatalog(.testRuns)
        try await settled("test runs loaded") { hub.board.projects.loaded }
        let project = try #require(hub.board.projects.rows.first)
        hub.board.expand(projectKey: project.key)
        try await settled("test project loaded") { hub.board.projectGroups.first?.current.loaded == true }
        let row = try #require(hub.board.projectGroups.first?.sessions.first)
        #expect(try await hub.organization.location(row.ref).catalog == NavigationCatalog.testRuns.rawValue)
        hub.board.selectCatalog(.projects)
        try await settled("ordinary projects loaded") { hub.board.projects.loaded }
        #expect(!hub.board.projects.rows.contains { $0.key == project.key })
    }

    @Test func namedPinsCanBeMovedRenamedAndRemovedWithoutDeletingTheirSession() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let row = try #require(hub.board.bands.idle.first)
        let actions = hub.organization
        try await actions.setPin(ref: row.ref, newSection: UUID().uuidString)
        try await settled("the named pin joins the Board") { hub.board.pinSections.first?.page.rows.first?.ref == row.ref }
        let section = try #require(hub.board.pinSections.first?.id)
        let name = UUID().uuidString
        try await actions.renamePinSection(section, name: name)
        try await settled("rename reaches the Board") { hub.board.pinSections.first?.descriptor.name == name }
        try await actions.unpin(row.ref)
        try await actions.setPin(ref: row.ref, section: section)
        try await actions.deletePinSection(section)
        try await settled("the deleted pin section leaves the catalog") { hub.board.pinSections.isEmpty }
        #expect(try await actions.location(row.ref).session?.ref == row.ref)
    }

    @Test func renamingStoppingAndDeletingUseTheSelectedSession() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let first = try #require(hub.board.bands.idle.first)
        let second = try #require(hub.board.bands.idle.dropFirst().first)
        let name = UUID().uuidString
        try await hub.organization.rename(first.ref, name: name)
        try await settled("the renamed session is visible") { hub.row(for: first.ref)?.title == name }
        let store = hub.mutations.store
        let pending = try store.enqueue(textIntent("waiting", target: first.ref))
        try await hub.shutdown(first.ref)
        #expect(store.outbox(for: first.ref).first { $0.clientMutationId == pending.clientMutationId }?.state == .canceled)
        #expect(store.stopEpoch(of: first.ref) == 1)
        let stopped = try await hub.organization.location(first.ref)
        #expect(stopped.session?.live == false)
        let removed = try await hub.organization.deleteSession(first.ref)
        #expect(removed.deleted.contains(first.ref) || removed.deleted.contains(first.summary.sessionId))
        #expect(try await hub.organization.location(second.ref).session?.live == true)
    }

    @Test func partialTreeDeletionStillReturnsItsDeletedSessions() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let organization = BoardOrganization(session: harness.session)
        let pending = Task {
            try await organization.deleteSession("local:parent", includeChildren: true)
        }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        let params = try request.params(as: SessionDeleteParams.self)
        #expect(params.ref == "local:parent")
        #expect(params.includeChildren)
        harness.reply(request, SessionDeleteResponse(
            deleted: ["local:removedChild"], skipped: [DeletionSkip(id: "local:liveChild", reason: "live")]))
        let removed = try await pending.value
        #expect(removed.deleted == ["local:removedChild"])
        #expect(removed.skipped.map(\.id) == ["local:liveChild"])
    }

    @Test func aDeleteThatSkippedEveryTargetReturnsTheSkippedTargets() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let organization = BoardOrganization(session: harness.session)
        let pending = Task { try await organization.deleteSession("local:live") }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        harness.reply(request, SessionDeleteResponse(skipped: [DeletionSkip(id: "local:live", reason: "live")]))
        let result = try await pending.value
        #expect(result.deleted.isEmpty)
        #expect(result.skipped.map(\.id) == ["local:live"])
    }

    @Test func deletingAnAlreadyDeletedTargetIsAnEmptySuccess() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let organization = BoardOrganization(session: harness.session)
        let pending = Task { try await organization.deleteSession("local:gone") }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        harness.reply(request, SessionDeleteResponse())
        let result = try await pending.value
        #expect(result.deleted.isEmpty)
        #expect(result.skipped.isEmpty)
    }

    @Test func aPartialTreeDeleteForgetsTheDeletedConversationsAndKeepsTheSkippedOnes() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        let access = cache.bind(saved)
        await cache.save(ConversationFixtures.checkpoint("local:removedChild"), for: access)
        await cache.save(ConversationFixtures.checkpoint("local:liveChild"), for: access)

        try await harness.connect()
        let pending = Task { try await hub.deleteSession("local:parent", includeChildren: true) }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        #expect(try request.params(as: SessionDeleteParams.self).includeChildren)
        harness.reply(request, SessionDeleteResponse(
            deleted: ["local:removedChild"],
            skipped: [DeletionSkip(id: "local:liveChild", reason: "artifact cleanup failed")]))
        let result = try await pending.value
        #expect(result.deleted == ["local:removedChild"])
        #expect(result.skipped.map(\.id) == ["local:liveChild"])

        let remaining = await hub.savedConversations().map(\.ref)
        #expect(!remaining.contains("local:removedChild"))
        #expect(remaining.contains("local:liveChild"))
    }

    @Test func anIdempotentEmptyDeleteForgetsTheRequestedConversation() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        let access = cache.bind(saved)
        await cache.save(ConversationFixtures.checkpoint("local:gone"), for: access)
        #expect(await hub.savedConversations().map(\.ref).contains("local:gone"))

        try await harness.connect()
        let pending = Task { try await hub.deleteSession("local:gone") }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        harness.reply(request, SessionDeleteResponse())
        let result = try await pending.value
        #expect(result.deleted.isEmpty)
        #expect(result.skipped.isEmpty)

        let remaining = await hub.savedConversations().map(\.ref)
        #expect(!remaining.contains("local:gone"))
    }

    @Test func aSkipOnlyDeleteKeepsTheSkippedConversationAndReturnsTheSkip() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        let access = cache.bind(saved)
        await cache.save(ConversationFixtures.checkpoint("local:live"), for: access)
        #expect(await hub.savedConversations().map(\.ref).contains("local:live"))

        try await harness.connect()
        let pending = Task { try await hub.deleteSession("local:live") }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        harness.reply(request, SessionDeleteResponse(skipped: [DeletionSkip(id: "local:live", reason: "live")]))
        let result = try await pending.value
        #expect(result.deleted.isEmpty)
        #expect(result.skipped.map(\.id) == ["local:live"])

        let remaining = await hub.savedConversations().map(\.ref)
        #expect(remaining.contains("local:live"))
    }

    @Test func forceShutdownReachesTheHubWithThePrimaryConnectionSuspended() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let row = try #require(hub.board.bands.idle.first)
        await hub.session.suspend()
        let epoch = hub.mutations.store.stopEpoch(of: row.ref)
        try await hub.forceShutdown(row.ref)
        #expect(hub.mutations.store.stopEpoch(of: row.ref) == epoch + 1)
        await hub.session.resume()
        #expect(try await hub.organization.location(row.ref).session?.live == false)
    }

    @Test func archivedProjectCanBeBrowsedRestoredAndDeletedWithoutAffectingOtherProjects() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let board = hub.board
        board.showProjects()
        try await settled("projects loaded") { board.projects.rows.count >= 2 }
        let project = try #require(board.projects.rows.first)
        try await hub.organization.setProject(project, favorite: true)
        try await settled("favorite reached catalog") { board.projects.rows.first { $0.key == project.key }?.favorite == true }
        try await hub.organization.setProject(project, archived: true)
        board.selectCatalog(.archivedProjects)
        try await settled("archived project appears") { board.projects.rows.contains { $0.key == project.key && $0.isArchived } }
        let page = try await hub.organization.archivedSessions(project: project.key, catalog: .archivedProjects)
        #expect(!page.rows.isEmpty)
        #expect(page.rows.allSatisfy { $0.summary.archived && $0.project == project.name })
        try await hub.organization.setProject(project, archived: false)
        board.selectCatalog(.projects)
        try await settled("project restored") { board.projects.rows.contains { $0.key == project.key && !$0.isArchived } }
        board.expand(projectKey: project.key)
        try await settled("project sessions loaded") { board.projectGroups.first { $0.id == project.key }?.sessions.isEmpty == false }
        for row in board.projectGroups.first(where: { $0.id == project.key })?.sessions ?? [] where row.summary.live {
            try await hub.shutdown(row.ref)
        }
        #expect(!(try await hub.organization.deleteProject(project)).deleted.isEmpty)
        try await settled("deleted project leaves the catalog") { !board.projects.rows.contains { $0.key == project.key } }
        #expect(!board.projects.rows.isEmpty)
    }

    @Test func restoringASessionRefreshesAnAlreadyOpenArchive() async throws {
        let (_, hub) = try await AppHarness.exploring(.idle)
        let row = try #require(hub.board.bands.idle.first)
        let location = try await hub.organization.location(row.ref)
        let archive = ArchivedSessionList(organization: hub.organization, project: location.projectKey, catalog: .projects)
        let observation = hub.board.observe()
        defer { observation.end() }
        #expect(await hub.board.archive(row) == .confirmed)
        await archive.read(more: false)
        #expect(archive.orderedByActivity)
        let archived = try #require(archive.rows.first { $0.ref == row.ref })
        await archive.read(more: false)
        #expect(archive.rows.contains { $0.ref == row.ref })
        #expect(await hub.board.unarchive(archived) == .confirmed)
        await archive.read(more: false)
        #expect(!archive.rows.contains { $0.ref == row.ref })
        #expect(archive.error == nil)
    }

    @Test func archiveReadsOnePageAtATimeAndRestartsWhenItsRevisionChanges() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let archive = ArchivedSessionList(organization: BoardOrganization(session: harness.session), project: "project", catalog: .projects)

        func answer(cursor: String = "", revision: String, next: String, ref: String) async throws {
            let pending = Task { await archive.read(more: !cursor.isEmpty) }
            let request = try #require(await harness.next("evener/archived/list"))
            let params = try request.params(as: ArchivedListParams.self)
            #expect(params.cursor == cursor)
            #expect(params.limit == 50)
            #expect(params.sortKey == ProjectSessionOrder.lastActivity.rawValue)
            let rows = try JSONValue(encoding: [NavigationSessionSummary(ref: ref)])
            harness.reply(request, ArchivedListResponse(sessions: rows, nextCursor: next, total: 150, revision: revision))
            if cursor == "second" {
                let refresh = try #require(await harness.next("evener/archived/list"))
                #expect(try refresh.params(as: ArchivedListParams.self).cursor.isEmpty)
                let fresh = try JSONValue(encoding: [NavigationSessionSummary(ref: "local:fresh")])
                harness.reply(refresh, ArchivedListResponse(sessions: fresh, nextCursor: "restart", total: 150, revision: revision))
            }
            await pending.value
        }

        try await answer(revision: "v1", next: "first", ref: "local:a")
        #expect(archive.rows.map(\.ref) == ["local:a"])
        #expect(!archive.orderedByActivity)
        try await answer(cursor: "first", revision: "v1", next: "second", ref: "local:b")
        #expect(archive.rows.map(\.ref) == ["local:a", "local:b"])
        try await answer(cursor: "second", revision: "v2", next: "third", ref: "local:c")
        #expect(archive.rows.map(\.ref) == ["local:fresh"])
        #expect(archive.cursor == "restart")
        #expect(archive.pages == 1)
    }

    @Test func archiveBucketsUseCalendarBoundaries() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try #require(TimeZone(secondsFromGMT: 0))
        calendar.firstWeekday = 2
        func date(_ month: Int, _ day: Int) throws -> Date {
            try #require(calendar.date(from: DateComponents(year: 2026, month: month, day: day)))
        }
        let now = try date(12, 18)
        let cases: [(Date?, ArchiveRecency)] = [
            (try date(12, 18), .today), (try date(12, 17), .yesterday),
            (try date(12, 11), .pastWeek), (try date(12, 10), .pastMonth),
            (try date(11, 18), .pastMonth), (try date(11, 17), .month(try date(11, 1))),
            (try date(10, 31), .month(try date(10, 1))), (nil, .undated),
        ]
        for (day, bucket) in cases {
            #expect(ArchiveRecency(date: day, now: now, calendar: calendar) == bucket)
        }
    }

    @Test func permanentDeletionRequiresTheRightLocalOwnerAndAStoppedOrCrashedSession() {
        var row = NavigationSessionSummary(ref: "local:a", hostId: "local", state: "active", kind: "session")
        #expect(!BoardOrganization.canDelete(row))
        #expect(BoardOrganization.canForceShutdown(row))
        row.state = "closed"
        #expect(BoardOrganization.canDelete(row))
        #expect(!BoardOrganization.canForceShutdown(row))
        row.state = "errored"
        #expect(!BoardOrganization.canDelete(row))
        row.failure = NavigationFailure(causeKind: "crashed")
        #expect(BoardOrganization.canDelete(row))
        row.hostId = "build-host"
        #expect(!BoardOrganization.canDelete(row))
        #expect(!BoardOrganization.canForceShutdown(row))
        #expect(!BoardOrganization.canDelete(NavigationProjectSummary(workingDir: "/src", sources: ["local", "build-host"])))
    }
}
