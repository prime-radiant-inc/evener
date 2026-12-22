import AppWire
import AppWireTypes
import Testing
@testable import EvenerCore

@MainActor
struct SessionObjectSearchTests {
    let hub = activityHub()
    let clock = ManualClock()

    func store(_ scope: SessionActivityScope) -> SessionActivityStore {
        SessionActivityStore(hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef, scope: scope, clock: clock)
    }

    @Test func searchesFinishedAgentsOnTheLastSubtreePageByNameIDAndParent() async throws {
        var rows = (0..<1000).map { activityDelegate("agent-\($0)") }
        rows[998].name = "Compiler review"
        rows[999].name = "Release notes"
        rows[999].ownerRef = rows[998].childRef
        rows[999].parentDelegateId = rows[998].delegateId
        let delegates = rows
        hub.on(.evenerThreadDelegatesList) { params in
            let start = Int(params.cursor) ?? 0
            let end = min(start + 100, delegates.count)
            return delegatesPage(Array(delegates[start..<end]), next: end == delegates.count ? nil : String(end), scope: .subtree)
        }
        let store = store(.subtree)
        await store.load(.delegates)
        #expect(store.delegates.rows.count == 100)
        await store.loadRemaining(.delegates)
        #expect(store.delegates.complete)
        let root = try #require(store.presentation.root)
        let agents = DelegateTriage(root).finished
        #expect(agents.count == 1000)
        #expect(agents.filter(SessionObjectQuery("release NOTES").matches).map(\.delegateId) == ["agent-999"])
        #expect(agents.filter(SessionObjectQuery(" agent-999 ").matches).map(\.delegateId) == ["agent-999"])
        let nested = try #require(agents.first { $0.delegateId == "agent-999" })
        #expect(SessionObjectQuery("Compiler review").matches(nested))
        #expect(SessionObjectQuery("agent-998").matches(nested))
        #expect(hub.sent(.evenerThreadDelegatesList).count == 10)
        #expect(hub.sent(.evenerThreadDelegatesList).allSatisfy { $0.ref == activityRef && $0.scope == .subtree })
    }

    @Test func searchesJobsByDescriptionCommandAndIDAcrossSessionPages() async throws {
        var rows = (0..<350).map { activityJob("shell-\($0)", status: "completed") }
        rows[349].description = "Build distribution"
        rows[349].command = "swift build --configuration release"
        let jobs = rows
        hub.on(.evenerThreadJobsList) { params in
            let start = Int(params.cursor) ?? 0
            let end = min(start + 50, jobs.count)
            return jobsPage(Array(jobs[start..<end]), next: end == jobs.count ? nil : String(end))
        }
        let store = store(.session)
        await store.loadRemaining(.jobs)
        #expect(store.jobs.complete)
        let root = try #require(store.presentation.root)
        let listedJobs = flattenActivity(root).compactMap { row -> ShellJobRow? in
            if case .job(let job) = row { return job }
            return nil
        }
        for term in ["distribution", "--configuration release", "shell-349"] {
            #expect(listedJobs.filter(SessionObjectQuery(term).matches).map(\.job.jobId) == ["shell-349"])
        }
        #expect(hub.sent(.evenerThreadJobsList).count == 7)
        #expect(hub.sent(.evenerThreadJobsList).allSatisfy { $0.ref == activityRef && $0.scope == .session })
    }

    @Test func searchesSavedLinksByTitleAndURL() {
        var links = (0..<50).map { index in
            SessionURL(id: String(index), url: "https://example.test/items/\(index)", label: "Item \(index)")
        }
        links[49].label = "Release notes"
        #expect(links.filter(SessionObjectQuery("Release notes").matches).map(\.id) == ["49"])
        #expect(links.filter(SessionObjectQuery("items/49").matches).map(\.id) == ["49"])
        #expect(links.filter(SessionObjectQuery("missing").matches).isEmpty)
        #expect(!SessionObjectQuery(" \n ").isActive)
    }

    @Test func cancellationDoesNotRequestAnotherPageAfterTheInFlightReply() async {
        let held = Held<SessionJobsResponse>()
        hub.on(.evenerThreadJobsList) { params in
            if params.cursor.isEmpty { return jobsPage([activityJob("a")], next: "page-2") }
            return try await held.value()
        }
        let store = store(.session)
        let search = Task { await store.loadRemaining(.jobs) }
        await eventually { held.entered == 1 }
        search.cancel()
        held.resolve(jobsPage([activityJob("b")], next: "page-3"))
        await search.value
        #expect(hub.sent(.evenerThreadJobsList).map(\.cursor) == ["", "page-2"])
        #expect(!store.jobs.complete)
    }

    enum PagingInterruption: CaseIterable {
        case reconnect, resync
    }

    @Test(arguments: PagingInterruption.allCases)
    func anActiveSearchResumesAfterRefreshingTheSameCollection(_ interruption: PagingInterruption) async throws {
        let stalePage = Held<SessionJobsResponse>()
        var firstContinuation = true
        hub.on(.evenerThreadJobsList) { [hub] params in
            if params.cursor.isEmpty { return jobsPage([activityJob("release-1")], next: "page-2") }
            if firstContinuation {
                firstContinuation = false
                switch interruption {
                case .reconnect:
                    hub.isConnected = false
                    throw HubConnectionError.connectionLost
                case .resync:
                    return try await stalePage.value()
                }
            }
            return jobsPage([activityJob("release-2")])
        }
        let subscriptions = FakeSubscriptions()
        let store = SessionActivityStore(hub: hub, subscriptions: subscriptions, ref: activityRef, scope: .session, clock: clock)
        let observation = store.observe(.jobs)
        defer { observation.release() }
        hub.emit(.connected(generation: 1))
        await eventually { store.jobs.hasMore && !store.jobs.read.loading }
        let query = SessionObjectQuery("release")
        let originalContext = try #require(store.jobs.context)
        let originalScan = try #require(store.searchScanID(for: store.jobs, matching: query))
        let originalWalk = try #require(store.scanID(for: store.jobs))

        let search = Task { await store.loadRemaining(.jobs) }
        switch interruption {
        case .reconnect:
            await search.value
            #expect(store.jobs.rows.map(\.jobId) == ["release-1"])
            #expect(!store.jobs.complete)
            hub.generation = 2
            hub.isConnected = true
            hub.emit(.connected(generation: 2))
        case .resync:
            await eventually { stalePage.entered == 1 }
            hub.emit(.resync(ThreadResyncParams(threadId: "wire-root", ref: activityRef)))
            await eventually { subscriptions.reads.count == 1 }
            stalePage.resolve(jobsPage([activityJob("stale-page")]))
            await search.value
        }
        await eventually { hub.count(.evenerThreadJobsList) == 3 && !store.jobs.read.loading }
        #expect(store.jobs.context == originalContext)
        #expect(store.jobs.rows.map(\.jobId) == ["release-1"])
        // A walk no query asked for is renamed too, so its view starts it again.
        #expect(store.scanID(for: store.jobs) != originalWalk)
        if store.searchScanID(for: store.jobs, matching: query) != originalScan {
            await store.loadRemaining(.jobs)
        }
        #expect(store.jobs.complete)
        #expect(store.jobs.rows.map(\.jobId) == ["release-1", "release-2"])
        #expect(store.scanID(for: store.jobs) == nil)
        #expect(hub.sent(.evenerThreadJobsList).map(\.cursor) == ["", "page-2", "", "page-2"])
    }

    @Test func theFirstConnectAfterAnOfflineStartRenamesTheWalk() async throws {
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("release-1")], next: "page-2") }
        let store = store(.session)
        let first = store.observe(.jobs)
        await eventually { store.jobs.hasMore && !store.jobs.read.loading }
        first.release()

        hub.isConnected = false
        let second = store.observe(.jobs)
        defer { second.release() }
        let walk = try #require(store.scanID(for: store.jobs))
        hub.isConnected = true
        hub.emit(.connected(generation: 1))
        await eventually { hub.count(.evenerThreadJobsList) == 2 && !store.jobs.read.loading }
        // The walk that stopped for want of a connection starts again.
        #expect(store.scanID(for: store.jobs) != walk)
        #expect(hub.count(.evenerThreadJobsList) == 2)
    }

    @Test func aFailedPageRetainsMatchesAndCompletenessRecoversOnRetry() async {
        hub.on(.evenerThreadJobsList) { params in
            if params.cursor.isEmpty { return jobsPage([activityJob("a")], next: "page-2") }
            throw TransientError()
        }
        let store = store(.session)
        let observation = store.observe(.jobs)
        await store.loadRemaining(.jobs)
        #expect(store.jobs.rows.map(\.jobId) == ["a"])
        #expect(store.jobs.read.failure != nil)
        #expect(!store.jobs.complete)
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("b")]) }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { store.jobs.complete }
        #expect(store.jobs.rows.map(\.jobId) == ["a", "b"])
        observation.release()
    }
}
