import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct BoardManagementTests {
    @Test func searchingWhileBrowsingArchivedProjectsFindsAndOpensAnOrdinaryProject() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let board = hub.board
        board.showProjects()
        try await settled("ordinary projects loaded") { board.projects.loaded }
        let project = try #require(board.projects.rows.first { !$0.workingDir.isEmpty && !$0.isArchived })
        board.selectCatalog(.archivedProjects)
        try await settled("archived projects loaded") { board.projects.loaded }

        board.search.setQuery(project.workingDir)
        try await settled("search found the ordinary project") {
            board.search.projectResults(in: board.projects.rows).contains { $0.key == project.key }
        }
        #expect(board.catalog == .archivedProjects)
        board.expand(projectKey: project.key)
        try await settled("matching project's sessions loaded") {
            board.projectGroups.first { $0.id == project.key }?.sessions.isEmpty == false
        }

        board.search.setQuery("")
        try await settled("the archived catalog is still selected") {
            board.catalog == .archivedProjects && board.projects.loaded
        }
        #expect(!board.projects.rows.contains { $0.key == project.key })
    }

    @Test func anOlderHubsTestRunProjectsArePlacedByArchiveStatusAndKeepTheirSourceCatalog() async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot(testRuns: 2)
        await until { board.manifest?.catalogs.testRuns.count == 2 }
        board.showProjects()

        let limit = BoardStore.projectCatalogLimit
        let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        harness.reply(await harness.read(projects), NavFixture.response(projects, projects: [project("ordinary")]))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.reply(
            await sentRead(harness, legacy),
            NavFixture.response(legacy, projects: [
                project("legacy-live"), project("legacy-archived", archived: true),
            ]))
        try await settled("legacy rows are placed by archive status") {
            board.projects.rows.map(\.key) == ["ordinary", "legacy-live"]
        }
        let live = try #require(board.projects.rows.first { $0.key == "legacy-live" })
        #expect(board.sourceCatalog(for: live) == .testRuns)
        let ordinary = try #require(board.projects.rows.first { $0.key == "ordinary" })
        #expect(board.sourceCatalog(for: ordinary) == .projects)

        board.selectCatalog(.archivedProjects)
        let archived = NavigationResourceKey.catalog(.archivedProjects, offset: 0, limit: limit)
        harness.reply(
            await harness.read(archived),
            NavFixture.response(archived, projects: [project("ordinary-archived", archived: true)]))
        try await settled("archived rows are placed by archive status") {
            board.projects.rows.map(\.key).sorted() == ["legacy-archived", "ordinary-archived"]
        }
        let legacyArchived = try #require(board.projects.rows.first { $0.key == "legacy-archived" })
        #expect(board.sourceCatalog(for: legacyArchived) == .testRuns)

        board.expand(projectKey: "legacy-archived")
        let current = NavigationResourceKey.projectPage(
            projectKey: "legacy-archived", tier: .current, offset: 0, limit: BoardStore.projectPageLimit, catalog: .testRuns)
        let recent = NavigationResourceKey.projectPage(
            projectKey: "legacy-archived", tier: .recent, offset: 0, limit: BoardStore.projectPageLimit, catalog: .testRuns)
        harness.reply(
            await harness.read(current),
            NavFixture.response(current, sessions: [projectSession("local:archived", archived: true)]))
        harness.reply(await harness.read(recent), NavFixture.response(recent))
        try await settled("the legacy project's sessions use its source catalog") {
            board.projectGroups.first { $0.id == "legacy-archived" }?.sessions.map(\.ref) == ["local:archived"]
        }
        board.stop()
        await harness.close()
    }

    @Test func aFailedCatalogReadRetriesWithoutBlockingHealthyProjects() async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        let observation = board.observe()
        defer { observation.end() }
        await harness.answerBoot(testRuns: 2)
        await until { board.manifest?.catalogs.testRuns.count == 2 }
        board.showProjects()

        let limit = BoardStore.projectCatalogLimit
        let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        harness.reply(
            await harness.read(projects),
            NavFixture.response(projects, projects: [project("ordinary")], remaining: 3))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.fail(await harness.read(legacy))
        try await settled("the healthy projects stay while the legacy read retries") {
            board.projects.rows.map(\.key) == ["ordinary"] && board.projects.failed
        }
        #expect(!board.failed)
        #expect(board.projects.loaded && board.projects.remaining == 3)
        Task { await board.loadMoreProjects() }
        let next = projects.at(offset: 1)
        harness.reply(await harness.read(next), NavFixture.response(next, projects: [project("ordinary-two")], remaining: 2))
        try await settled("the healthy catalog can page before the retry") {
            board.projects.rows.map(\.key) == ["ordinary", "ordinary-two"]
        }

        board.pause()
        board.resume()
        harness.reply(
            await harness.read(legacy),
            NavFixture.response(legacy, projects: [project("legacy-live")], remaining: 1))
        try await settled("the legacy project lands on the retry") {
            board.projects.rows.map(\.key) == ["ordinary", "ordinary-two", "legacy-live"] && !board.projects.failed
        }
        #expect(board.projects.remaining == 3)

        Task { await board.loadMoreProjects() }
        let third = projects.at(offset: 2)
        harness.reply(await harness.read(third), NavFixture.response(third, projects: [project("ordinary-three")], remaining: 1))
        try await settled("one page landed") { board.projects.remaining == 2 }
        let last = legacy.at(offset: 1)
        try #require(await sentRead(harness, last) == nil)

        let more = Task { await board.loadMoreProjects() }
        let fourth = projects.at(offset: 3)
        harness.fail(await harness.read(fourth))
        try await settled("the failed continuation stays available for retry") { board.projects.failed }
        try #require(await sentRead(harness, last) != nil)
        harness.reply(await harness.read(last), NavFixture.response(last, projects: [project("legacy-two")]))
        await more.value
        #expect(board.projects.rows.map(\.key) == ["ordinary", "ordinary-two", "ordinary-three", "legacy-live", "legacy-two"])
        #expect(board.projects.failed && board.projects.remaining == 1)

        board.retryProjectReads()
        harness.reply(await harness.read(fourth), NavFixture.response(fourth, projects: [project("ordinary-four")]))
        try await settled("retry finishes the ordinary catalog") {
            board.projects.rows.count == 6 && !board.projects.failed && board.projects.remaining == 0
        }
        board.stop()
        await harness.close()
    }

    @Test func laterLegacyTestRunPagesSurviveACatalogRefresh() async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot(testRuns: 4)
        await until { board.manifest?.catalogs.testRuns.count == 4 }
        board.selectCatalog(.archivedProjects)

        let limit = BoardStore.projectCatalogLimit
        let projects = NavigationResourceKey.catalog(.archivedProjects, offset: 0, limit: limit)
        harness.reply(await harness.read(projects), NavFixture.response(projects))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.reply(
            await harness.read(legacy),
            NavFixture.response(legacy, projects: [project("active-one")], remaining: 3))
        try await settled("the first legacy page landed") {
            board.projects.rows.isEmpty && board.projects.loaded && board.projects.remaining == 3
        }

        Task { await board.loadMoreProjects() }
        let hidden = legacy.at(offset: 1)
        harness.reply(await harness.read(hidden), NavFixture.response(hidden, projects: [project("active-two")], remaining: 2))
        try await settled("the page end advances even when the row belongs in Projects") {
            board.projects.rows.isEmpty && board.projects.loaded && board.projects.remaining == 2
        }

        Task { await board.loadMoreProjects() }
        let next = legacy.at(offset: 2)
        let archived = [project("legacy-one", archived: true), project("legacy-two", archived: true)]
        harness.reply(await harness.read(next), NavFixture.response(next, projects: archived))
        try await settled("the next visible legacy page landed") {
            board.projects.rows.map(\.key) == ["legacy-one", "legacy-two"]
        }

        harness.notify(
            .evenerNavigationInvalidated,
            NavFixture.invalidated(
                sequence: 1,
                NavigationInvalidationTarget(
                    kind: .catalog, catalog: NavigationCatalog.testRuns.rawValue, revision: 2)))
        harness.reply(
            await harness.read(legacy),
            NavFixture.response(legacy, projects: [project("active-one")], remaining: 3, revision: 2))
        harness.reply(
            await harness.read(hidden), NavFixture.response(hidden, projects: [project("active-two")], remaining: 2, revision: 2))
        harness.reply(await harness.read(next), NavFixture.response(next, projects: archived, revision: 2))
        try await settled("the refreshed legacy pages keep both projects") {
            board.projects.rows.map(\.key) == ["legacy-one", "legacy-two"]
        }

        board.selectCatalog(.projects)
        let active = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        harness.reply(await harness.read(active), NavFixture.response(active))
        try #require(await sentRead(harness, legacy) == nil)
        try await settled("the newly selected catalog finished loading") { !board.projects.loading }
        #expect(board.projects.rows.map(\.key) == ["active-one", "active-two"])
        #expect(board.projects.remaining == 0)
        board.stop()
        await harness.close()
    }

    @Test(arguments: [true, false])
    func sharedKeysKeepTheSourceOfEachShownProject(legacyArchived: Bool) async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot(testRuns: 2)
        await until { board.manifest?.catalogs.testRuns.count == 2 }
        board.showProjects()

        let limit = BoardStore.projectCatalogLimit
        let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        let ordinary = project("no-project")
        var other = project("no-project", archived: legacyArchived)
        other.name = "Other"
        harness.reply(await harness.read(projects), NavFixture.response(projects, projects: [ordinary]))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.reply(await harness.read(legacy), NavFixture.response(legacy, projects: [other], remaining: 1))
        try await settled("both catalogs settle with the shown project placed by its archive status") {
            board.projects.loaded && !board.projects.loading
        }
        let sources = board.projects.rows.map { board.sourceCatalog(for: $0) }
        #expect(sources == (legacyArchived ? [.projects] : [.projects, .testRuns]))
        #expect(board.projects.remaining == 1)

        harness.notify(
            .evenerNavigationInvalidated,
            NavFixture.invalidated(
                sequence: 1,
                NavigationInvalidationTarget(kind: .manifest, revision: 2),
                NavigationInvalidationTarget(kind: .catalog, catalog: NavigationCatalog.testRuns.rawValue, revision: 2)))
        try #require(await harness.read(legacy) != nil)
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse(revision: 2, testRuns: 0))
        try await settled("the manifest reports no legacy projects") { board.manifest?.revision == 2 }
        #expect(board.projects.rows == [ordinary])
        #expect(board.projects.remaining == 0)
        #expect(!board.projects.stale)
        board.stop()
        await harness.close()
    }

    @Test func anExpandedProjectRebindsWhenTheCatalogPageNamesItsSource() async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot(testRuns: 1)
        await until { board.manifest?.catalogs.testRuns.count == 1 }
        board.showProjects()

        board.expand(projectKey: "late-legacy")
        let current = NavigationResourceKey.projectPage(
            projectKey: "late-legacy", tier: .current, offset: 0, limit: BoardStore.projectPageLimit, catalog: .projects)
        let recent = NavigationResourceKey.projectPage(
            projectKey: "late-legacy", tier: .recent, offset: 0, limit: BoardStore.projectPageLimit, catalog: .projects)
        harness.reply(await harness.read(current), NavFixture.response(current))
        harness.reply(await harness.read(recent), NavFixture.response(recent))

        let limit = BoardStore.projectCatalogLimit
        let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        harness.reply(await harness.read(projects), NavFixture.response(projects))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.reply(await harness.read(legacy), NavFixture.response(legacy, projects: [project("late-legacy")]))
        try await settled("the legacy row lands in Projects") {
            board.projects.rows.map(\.key) == ["late-legacy"] && board.projects.loaded
        }

        let reboundCurrent = NavigationResourceKey.projectPage(
            projectKey: "late-legacy", tier: .current, offset: 0, limit: BoardStore.projectPageLimit, catalog: .testRuns)
        await settle()
        #expect(
            await harness.sentBeforeProbe().contains { $0.navigationRead == reboundCurrent.readParams() },
            "the open group kept reading the catalog it guessed before the project's page named its source")

        let servingReads = await harness.sentBeforeProbe()
            .filter { $0.navigationRead == reboundCurrent.readParams() }.count
        board.selectCatalog(.archivedProjects)
        let archived = NavigationResourceKey.catalog(.archivedProjects, offset: 0, limit: limit)
        harness.reply(await harness.read(archived), NavFixture.response(archived))
        _ = try await settled("the archived view settles") { board.projects.loaded }
        board.selectCatalog(.projects)
        harness.reply(await harness.read(projects), NavFixture.response(projects))
        _ = try await settled("the legacy row is back in Projects") {
            board.projects.rows.map(\.key) == ["late-legacy"] && board.projects.loaded
        }
        await settle()
        let switchedReads = await harness.sentBeforeProbe()
            .filter { $0.navigationRead == reboundCurrent.readParams() }.count
        #expect(switchedReads > servingReads,
                "the open legacy group read the serving catalog again after Archived and Projects")
        board.stop()
        await harness.close()
    }

    @Test(arguments: [false, true])
    func sameKeyProjectsExpandAndPageInTheirOwnCatalogs(archived: Bool) async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot(testRuns: 1)
        await until { board.manifest?.catalogs.testRuns.count == 1 }
        board.showProjects()
        if archived { board.selectCatalog(.archivedProjects) }

        let limit = BoardStore.projectCatalogLimit
        let selectedCatalog: NavigationCatalog = archived ? .archivedProjects : .projects
        let projects = NavigationResourceKey.catalog(selectedCatalog, offset: 0, limit: limit)
        var folder = project("no-project", archived: archived)
        folder.workingDir = "/tmp/no-project"
        harness.reply(await harness.read(projects), NavFixture.response(projects, projects: [folder]))
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: limit)
        harness.reply(await harness.read(legacy), NavFixture.response(legacy, projects: [folder]))
        await until { board.projects.rows.count == 2 }
        #expect(board.projects.rows.count == 2, "both identical unresolved projects are shown")
        let ordinaryRow = try #require(board.projects.rows.first { board.sourceCatalog(for: $0) == selectedCatalog })
        let legacyRow = try #require(board.projects.rows.first { board.sourceCatalog(for: $0) == .testRuns })
        #expect(ordinaryRow.key != legacyRow.key)
        #expect(Set([ordinaryRow, legacyRow]).count == 2)
        #expect(board.wireProjectKey(ordinaryRow.key) == "no-project")
        #expect(board.wireProjectKey(legacyRow.key) == "no-project")
        #expect(board.launchHost(for: ordinaryRow, on: nil) == nil)
        #expect(board.launchHost(for: legacyRow, on: nil) == nil)

        board.expand(projectKey: ordinaryRow.key)
        board.expand(projectKey: legacyRow.key)
        let ordinaryCurrent = NavigationResourceKey.projectPage(
            projectKey: "no-project", tier: .current, offset: 0, limit: BoardStore.projectPageLimit, catalog: selectedCatalog)
        let ordinaryRecent = NavigationResourceKey.projectPage(
            projectKey: "no-project", tier: .recent, offset: 0, limit: BoardStore.projectPageLimit, catalog: selectedCatalog)
        let legacyCurrent = NavigationResourceKey.projectPage(
            projectKey: "no-project", tier: .current, offset: 0, limit: BoardStore.projectPageLimit, catalog: .testRuns)
        let legacyRecent = NavigationResourceKey.projectPage(
            projectKey: "no-project", tier: .recent, offset: 0, limit: BoardStore.projectPageLimit, catalog: .testRuns)
        harness.reply(
            await harness.read(ordinaryCurrent),
            NavFixture.response(ordinaryCurrent, sessions: [projectSession("local:ordinary")], remaining: 1))
        harness.reply(await harness.read(ordinaryRecent), NavFixture.response(ordinaryRecent))
        harness.reply(
            await harness.read(legacyCurrent),
            NavFixture.response(legacyCurrent, sessions: [projectSession("local:legacy")]))
        harness.reply(await harness.read(legacyRecent), NavFixture.response(legacyRecent))
        try await settled("both same-key projects open") {
            board.projectGroups.first { $0.id == ordinaryRow.key }?.sessions.map(\.ref) == ["local:ordinary"]
                && board.projectGroups.first { $0.id == legacyRow.key }?.sessions.map(\.ref) == ["local:legacy"]
        }

        Task { await board.loadMoreSessions(projectKey: ordinaryRow.key, tier: .current) }
        let next = ordinaryCurrent.at(offset: 1)
        harness.reply(
            await harness.read(next),
            NavFixture.response(next, sessions: [projectSession("local:ordinary-two")]))
        try await settled("the ordinary project pages on its own") {
            board.projectGroups.first { $0.id == ordinaryRow.key }?.sessions.map(\.ref).sorted()
                == ["local:ordinary", "local:ordinary-two"]
        }
        #expect(board.projectGroups.first { $0.id == legacyRow.key }?.sessions.map(\.ref) == ["local:legacy"])
        board.stop()
        await harness.close()
    }

    @Test func aHubWithoutTestRunRowsNeverReadsThatCatalog() async throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        board.start()
        try await harness.connect()
        await harness.answerBoot()
        await until { board.manifest != nil }
        board.showProjects()
        let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: BoardStore.projectCatalogLimit)
        harness.reply(await harness.read(projects), NavFixture.response(projects))
        await settle()
        let legacy = NavigationResourceKey.catalog(.testRuns, offset: 0, limit: BoardStore.projectCatalogLimit)
        #expect(await sentRead(harness, legacy) == nil)
        board.stop()
        await harness.close()
    }

    @Test func theDemoSmokeProjectIsAnOrdinaryProjectAndTestRunsReadsEmpty() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let board = hub.board
        board.selectCatalog(.testRuns)
        try await settled("the retired catalog reads empty") { board.projects.loaded }
        #expect(board.projects.rows.isEmpty)
        board.selectCatalog(.projects)
        try await settled("projects loaded") { board.projects.loaded }
        let smoke = try #require(board.projects.rows.first { $0.key == DemoProjects.smokeTest.key })
        board.expand(projectKey: smoke.key)
        try await settled("the smoke project opens") {
            board.projectGroups.first { $0.id == smoke.key }?.sessions.isEmpty == false
        }
        let row = try #require(board.projectGroups.first { $0.id == smoke.key }?.sessions.first)
        #expect(try await hub.organization.location(row.ref).catalog == NavigationCatalog.projects.rawValue)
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

    @Test func aPartialTreeDeleteForgetsTheDeletedConversationsAndKeepsTheSkippedOnes() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        defer { hub.shutDown() }
        let access = cache.bind(saved)
        await cache.save(ConversationFixtures.checkpoint("local:removedChild"), for: access)
        await cache.save(ConversationFixtures.checkpoint("local:cleanupChild"), for: access)
        await cache.save(ConversationFixtures.checkpoint("local:parent"), for: access)
        let seeded = await hub.savedConversations().map(\.ref)
        #expect(seeded.contains("local:removedChild"))
        #expect(seeded.contains("local:cleanupChild"))
        #expect(seeded.contains("local:parent"))
        let revision = hub.downloadedHistoryRevision

        try await harness.connect()
        let pending = Task { try await hub.deleteSession("local:parent", includeChildren: true) }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        #expect(try request.params(as: SessionDeleteParams.self).includeChildren)
        harness.reply(request, SessionDeleteResponse(
            deleted: ["removedChild"],
            skipped: [
                DeletionSkip(id: "cleanupChild", reason: "simulated cleanup failure"),
                DeletionSkip(id: "parent", reason: "a child target was not removed"),
            ]))
        let result = try await pending.value
        #expect(result.deleted == ["removedChild"])
        #expect(result.skipped.map(\.id) == ["cleanupChild", "parent"])
        #expect(result.skipped.map(\.reason) == ["simulated cleanup failure", "a child target was not removed"])

        let remaining = await hub.savedConversations().map(\.ref)
        #expect(hub.downloadedHistoryRevision != revision)
        #expect(!remaining.contains("local:removedChild"))
        #expect(remaining.contains("local:cleanupChild"))
        #expect(remaining.contains("local:parent"))
        await harness.close()
    }

    @Test func anIdempotentEmptyDeleteForgetsTheRequestedConversation() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        defer { hub.shutDown() }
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
        await harness.close()
    }

    @Test func aSkipOnlyDeleteKeepsTheSkippedConversationAndReturnsTheSkip() async throws {
        let saved = try savedHub()
        let harness = try BoardHarness(saved: saved)
        let storage = InMemoryPersistence()
        let cache = ConversationCache(persistence: storage)
        let hub = try HubScope(hub: saved, isDemo: false, session: harness.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: cache)
        defer { hub.shutDown() }
        let access = cache.bind(saved)
        await cache.save(ConversationFixtures.checkpoint("local:live"), for: access)
        #expect(await hub.savedConversations().map(\.ref).contains("local:live"))

        try await harness.connect()
        let pending = Task { try await hub.deleteSession("local:live") }
        let request = try #require(await harness.next(WireMethod.evenerSessionDelete.name))
        harness.reply(request, SessionDeleteResponse(skipped: [DeletionSkip(id: "live", reason: "live")]))
        let result = try await pending.value
        #expect(result.deleted.isEmpty)
        #expect(result.skipped.map(\.id) == ["live"])

        let remaining = await hub.savedConversations().map(\.ref)
        #expect(remaining.contains("local:live"))
        await harness.close()
    }

    @Test func aWaitingRowResolvesThroughHubScope() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .waiting)
        let row = try #require(hub.board.bands.waiting.first { $0.ref == ref })
        #expect(row.state == .waiting)
        let found = try #require(hub.row(for: row.ref))
        #expect(found.ref == row.ref)
        #expect(found.state == .waiting)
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

    @Test func archivedSessionRowsMergeProjectAndArchivePagesOnce() {
        let classifier = BoardClassifier()
        func row(_ ref: String, host: String = "local") -> BoardRow {
            classifier.row(NavigationSessionSummary(ref: ref, hostId: host))
        }
        let localCurrent = row("local:current")
        let remoteCurrent = row("host-a:current", host: "host-a")
        let duplicate = row("host-a:current", host: "host-a")
        let archived = row("host-a:archived", host: "host-a")
        let all = ArchivedSessionRows.combined(
            projectRows: [localCurrent, remoteCurrent], archivedRows: [duplicate, archived], host: nil)
        #expect(all.map(\.ref) == ["local:current", "host-a:current", "host-a:archived"])
        let hostOnly = ArchivedSessionRows.combined(
            projectRows: [localCurrent, remoteCurrent], archivedRows: [duplicate, archived], host: "host-a")
        #expect(hostOnly.map(\.ref) == ["host-a:current", "host-a:archived"])
        let nine = classifier.row(NavigationSessionSummary(ref: "local:nine", updatedAt: "2026-12-15T09:00:00Z"))
        let noon = classifier.row(NavigationSessionSummary(ref: "local:noon", updatedAt: "2026-12-15T12:00:00Z"))
        let createdTen = classifier.row(NavigationSessionSummary(ref: "local:created", createdAt: "2026-12-15T10:00:00Z"))
        let merged = ArchivedSessionRows.combined(
            projectRows: [nine], archivedRows: [noon, createdTen], host: nil, orderedByActivity: true)
        #expect(merged.map(\.ref) == ["local:noon", "local:created", "local:nine"])
        let creationOrder = ArchivedSessionRows.combined(
            projectRows: [nine], archivedRows: [noon, createdTen], host: nil, orderedByActivity: false)
        #expect(creationOrder.map(\.ref) == ["local:nine", "local:noon", "local:created"])
    }

    @Test func archiveBucketsUseCalendarBoundaries() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try #require(TimeZone(secondsFromGMT: 0))
        calendar.firstWeekday = 2
        func date(_ month: Int, _ day: Int) throws -> Date {
            try #require(calendar.date(from: DateComponents(year: 2026, month: month, day: day)))
        }
        let now = try date(12, 16)
        let cases: [(Date?, ArchiveRecency)] = [
            (try date(12, 16), .today),
            (try date(12, 17), .today),
            (try date(12, 15), .yesterday),
            (try date(12, 14), .thisWeek),
            (try date(12, 1), .thisMonth),
            (try date(11, 30), .lastMonth),
            (try date(11, 1), .lastMonth),
            (try date(10, 31), .older),
            (nil, .undated),
        ]
        for (day, bucket) in cases {
            #expect(ArchiveRecency(date: day, now: now, calendar: calendar) == bucket)
        }

        // The first days of December belong to the week that began in November.
        let earlyDecember = try date(12, 2)
        let acrossMonth: [(Date, ArchiveRecency)] = [
            (try date(12, 2), .today),
            (try date(12, 1), .yesterday),
            (try date(11, 30), .thisWeek),
        ]
        for (day, bucket) in acrossMonth {
            #expect(ArchiveRecency(date: day, now: earlyDecember, calendar: calendar) == bucket)
        }
        #expect(
            ArchiveRecency.ordered([.undated, .older, .lastMonth, .thisMonth, .thisWeek, .yesterday, .today])
                == [.today, .yesterday, .thisWeek, .thisMonth, .lastMonth, .older, .undated])

        var havana = Calendar(identifier: .gregorian)
        havana.timeZone = try #require(TimeZone(identifier: "America/Havana"))
        havana.firstWeekday = 1
        let transitionDay = try #require(
            havana.date(from: DateComponents(year: 2026, month: 3, day: 8, hour: 12)))
        let beforeMidnight = try #require(
            havana.date(from: DateComponents(year: 2026, month: 3, day: 7, hour: 0, minute: 30)))
        #expect(ArchiveRecency(date: beforeMidnight, now: transitionDay, calendar: havana) == .yesterday)
    }

    @Test func coalescedProjectFavoriteAndArchiveAddressEachMember() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let organization = BoardOrganization(session: harness.session)
        let project = NavigationProjectSummary(
            key: "repo-synthetic", name: "evener", workingDir: "/fallback/evener",
            sources: ["local", "build-host"],
            members: [
                NavigationProjectMember(key: "evener-local", source: "local", workingDir: "/local/evener"),
                NavigationProjectMember(key: "evener-remote", source: "build-host", workingDir: "/srv/evener"),
            ])

        let favorite = Task { try await organization.setProject(project, favorite: true) }
        let localFavorite = try #require(await harness.next(WireMethod.evenerFavoriteSet.name))
        #expect(
            try localFavorite.params(as: FavoriteSetParams.self)
                == FavoriteSetParams(kind: "project", id: "evener-local", favorited: true, source: ""))
        harness.reply(localFavorite, FavoriteSetResponse(ok: true))
        let remoteFavorite = try #require(await harness.next(WireMethod.evenerFavoriteSet.name))
        #expect(
            try remoteFavorite.params(as: FavoriteSetParams.self)
                == FavoriteSetParams(kind: "project", id: "evener-remote", favorited: true, source: "build-host"))
        harness.reply(remoteFavorite, FavoriteSetResponse(ok: true))
        try await favorite.value

        let archived = Task { try await organization.setProject(project, archived: true) }
        let localArchive = try #require(await harness.next(WireMethod.evenerArchiveSet.name))
        #expect(
            try localArchive.params(as: ArchiveParams.self)
                == ArchiveParams(
                    kind: .project, id: "evener-local", workingDir: "/local/evener", archived: true, source: ""))
        harness.reply(localArchive, ArchiveResponse(ok: true))
        let remoteArchive = try #require(await harness.next(WireMethod.evenerArchiveSet.name))
        #expect(
            try remoteArchive.params(as: ArchiveParams.self)
                == ArchiveParams(
                    kind: .project, id: "evener-remote", workingDir: "", archived: true, source: "build-host"))
        harness.reply(remoteArchive, ArchiveResponse(ok: true))
        try await archived.value

        var fallback = project
        fallback.members[0].workingDir = ""
        let archivedFallback = Task { try await organization.setProject(fallback, archived: true) }
        let fallbackLocal = try #require(await harness.next(WireMethod.evenerArchiveSet.name))
        #expect(
            try fallbackLocal.params(as: ArchiveParams.self)
                == ArchiveParams(
                    kind: .project, id: "evener-local", workingDir: "/fallback/evener", archived: true, source: ""))
        harness.reply(fallbackLocal, ArchiveResponse(ok: true))
        let fallbackRemote = try #require(await harness.next(WireMethod.evenerArchiveSet.name))
        #expect(try fallbackRemote.params(as: ArchiveParams.self).id == "evener-remote")
        harness.reply(fallbackRemote, ArchiveResponse(ok: true))
        try await archivedFallback.value
        await harness.close()
    }

    @Test func coalescedProjectOwnerFailuresDedupeAndAllowOthersToSettle() async throws {
        let harness = try BoardHarness()
        try await harness.connect()
        let organization = BoardOrganization(session: harness.session)
        let project = NavigationProjectSummary(
            key: "repo-synthetic", name: "repo", workingDir: "/local/a",
            sources: ["local", "build-host"],
            members: [
                NavigationProjectMember(key: "repo-local-a", source: "local", workingDir: "/local/a"),
                NavigationProjectMember(key: "repo-build", source: "build-host", workingDir: "/srv/repo"),
                NavigationProjectMember(key: "repo-local-b", source: "local", workingDir: "/local/b"),
            ])

        let pending = Task { try await organization.setProject(project, favorite: false) }
        let first = try #require(await harness.next(WireMethod.evenerFavoriteSet.name))
        #expect(try first.params(as: FavoriteSetParams.self).id == "repo-local-a")
        harness.fail(first)
        let second = try #require(await harness.next(WireMethod.evenerFavoriteSet.name))
        #expect(
            try second.params(as: FavoriteSetParams.self)
                == FavoriteSetParams(kind: "project", id: "repo-build", favorited: false, source: "build-host"))
        harness.fail(second)
        let third = try #require(await harness.next(WireMethod.evenerFavoriteSet.name))
        #expect(
            try third.params(as: FavoriteSetParams.self)
                == FavoriteSetParams(kind: "project", id: "repo-local-b", favorited: false, source: ""))
        harness.reply(third, FavoriteSetResponse(ok: true))
        do {
            try await pending.value
            Issue.record("expected owner failure")
        } catch BoardOrganization.Failure.owners(let names) {
            #expect(names == ["local", "build-host"])
        } catch {
            Issue.record("unexpected error: \(error)")
        }
        await harness.close()
    }

    @Test func coalescedProjectLaunchUsesTheSelectedHostsWorkingDir() throws {
        let harness = try BoardHarness()
        let board = BoardStore(session: harness.session)
        let project = NavigationProjectSummary(
            key: "repo-synthetic", name: "evener", workingDir: "/fallback/evener",
            sources: ["local", "build-host"],
            members: [
                NavigationProjectMember(key: "evener-local", source: "local", workingDir: "/local/evener"),
                NavigationProjectMember(key: "evener-remote", source: "build-host", workingDir: "/srv/evener"),
            ])
        #expect(board.launchWorkingDir(for: project, on: LaunchHost.local) == "/local/evener")
        #expect(board.launchWorkingDir(for: project, on: "build-host") == "/srv/evener")
        #expect(board.launchWorkingDir(for: project, on: "missing-host") == nil)
        let ordinary = NavigationProjectSummary(key: "ordinary", name: "ordinary", workingDir: "/ordinary")
        #expect(board.launchWorkingDir(for: ordinary, on: LaunchHost.local) == "/ordinary")
        #expect(board.launchWorkingDir(for: ordinary, on: "build-host") == "/ordinary")
        let emptyLocal = NavigationProjectSummary(
            key: "repo-synthetic", name: "evener", workingDir: "/fallback/evener",
            sources: ["local", "build-host"],
            members: [
                NavigationProjectMember(key: "evener-local", source: "local"),
                NavigationProjectMember(key: "evener-remote", source: "build-host", workingDir: "/srv/evener"),
            ])
        #expect(board.launchWorkingDir(for: emptyLocal, on: LaunchHost.local) == nil)
        #expect(board.launchHost(for: emptyLocal, on: nil) == nil)
        let twoLocal = NavigationProjectSummary(
            key: "repo-synthetic", name: "evener", workingDir: "/local/z",
            sources: ["local"],
            members: [
                NavigationProjectMember(key: "evener-local-a", source: "local", workingDir: "/local/a"),
                NavigationProjectMember(key: "evener-local-z", source: "local", workingDir: "/local/z"),
            ])
        #expect(board.launchWorkingDir(for: twoLocal, on: LaunchHost.local) == "/local/z")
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
        #expect(!BoardOrganization.canDelete(
            NavigationProjectSummary(
                key: "repo", name: "repo", workingDir: "/src", sources: ["local"],
                members: [
                    NavigationProjectMember(key: "repo-local-a", source: "local", workingDir: "/src/a"),
                    NavigationProjectMember(key: "repo-local-b", source: "local", workingDir: "/src/b"),
                ])))
        #expect(BoardOrganization.canDelete(
            NavigationProjectSummary(key: "project", name: "project", workingDir: "/src", sources: ["local"])))
    }

    private func project(_ key: String, archived: Bool = false) -> NavigationProjectSummary {
        var row = NavFixture.project(key)
        row.isArchived = archived
        return row
    }

    private func projectSession(_ ref: String, archived: Bool = false) -> NavigationSessionSummary {
        NavFixture.session(ref) {
            $0.archived = archived
            $0.live = !archived
        }
    }

    /// The read of `key` the Board sent, if it did.
    private func sentRead(_ harness: BoardHarness, _ key: NavigationResourceKey) async -> SentFrame? {
        await settle()
        let params = key.readParams()
        return await harness.sentBeforeProbe().first { $0.navigationRead == params }
    }
}
