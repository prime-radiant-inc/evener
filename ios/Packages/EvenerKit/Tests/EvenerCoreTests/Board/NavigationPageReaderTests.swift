import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of `mobile-native/src/navigationPages.test.ts` for snapshot reads:
/// paging, the acceptance fence, rereads to depth, and pause and resume.
/// Base, delta, mutation receipt, and opt-in retry cases have no
/// counterpart, since the reader sends no base, takes no receipts, and the
/// Board owns retrying.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct NavigationPageReaderTests {
    let calls = PendingCalls<NavigationReadParams, NavigationReadResponse>()
    let key = NavigationResourceKey.catalog(.projects, offset: 0, limit: 2)

    func makeReader() -> NavigationPageReader<NavigationProjectSummary> {
        NavigationPageReader(
            key: key,
            read: calls.handler,
            materialize: { NavigationCodec.projects($0) },
            identity: \.key,
            onChange: {}
        )
    }

    func response(
        _ keys: [String], remaining: Int = 0, revision: UInt = 1, offset: Int = 0,
        generation: String = NavFixture.generation
    ) -> NavigationReadResponse {
        NavFixture.response(
            key.at(offset: offset), projects: keys.map(NavFixture.project), remaining: remaining, revision: revision,
            generation: generation)
    }

    func projects(_ target: String = "projects", revision: UInt) -> NavigationInvalidationTarget {
        NavigationInvalidationTarget(kind: .catalog, catalog: target, revision: revision)
    }

    func rows(_ reader: NavigationPageReader<NavigationProjectSummary>) -> [String] {
        reader.state.rows.map(\.key)
    }

    func offset(_ index: Int) -> UInt? {
        calls.params(index)?.offset
    }

    /// Starts a read and waits for it to reach the hub.
    func start(_ work: @escaping @MainActor () async -> Void, expecting count: Int) async -> Task<Void, Never> {
        let task = Task { await work() }
        await until { calls.count >= count }
        return task
    }

    @Test func advancesByRawRowsWhileDeduplicatingIdentities() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a", "b"], remaining: 2))
        await first.value
        let next = await start({ await reader.more() }, expecting: 2)
        // A second press while the page is out reads nothing.
        await reader.more()
        #expect(calls.count == 2)
        #expect(offset(1) == 2)
        calls.resolve(1, response(["b", "c"], offset: 2))
        await next.value
        #expect(rows(reader) == ["a", "b", "c"])
        #expect(reader.state.remaining == 0)
    }

    @Test func refusesToCombineRevisionsAndRereadsFromTheFirstPage() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"], remaining: 1))
        await first.value
        let next = await start({ await reader.more() }, expecting: 2)
        calls.resolve(1, response(["b"], revision: 2, offset: 1))
        await next.value
        #expect(rows(reader) == ["a"])
        #expect(reader.state.stale)
        await until { calls.count == 3 }
        #expect(offset(2) == 0)
        calls.resolve(2, response(["b"], revision: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["b"])
        #expect(calls.count == 3)
    }

    @Test func ignoresAnAnswerAfterCancel() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        reader.cancel()
        calls.resolve(0, response(["old"]))
        await first.value
        #expect(rows(reader).isEmpty)
        #expect(!reader.state.loading)
        #expect(!reader.state.loaded)
    }

    @Test func reportsMalformedProgressInsteadOfLoopingEmptyPages() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response([], remaining: 3))
        await first.value
        #expect(reader.state.failed)
        #expect(reader.state.remaining == 0)
        #expect(!reader.state.loaded)
    }

    @Test func goneIsAnEmptyLoadedList() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        let again = await start({ await reader.refresh() }, expecting: 2)
        calls.resolve(1, NavFixture.gone(revision: 2))
        await again.value
        #expect(reader.state.loaded)
        #expect(rows(reader).isEmpty)
        #expect(!reader.state.stale && !reader.state.failed)
    }

    // A delta answers a base this client never sent: one plain reread.
    @Test func recoversFromABaseErrorWithOnePlainReread() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        var delta = response(["a"])
        delta.representation = .delta
        calls.resolve(0, delta)
        await until { calls.count == 2 }
        #expect(calls.params(1)?.base == nil)
        calls.resolve(1, response(["a"]))
        await first.value
        #expect(rows(reader) == ["a"])
    }

    @Test func rereadsARelevantUpdateKeepingTheRowsUntilItLands() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"], remaining: 1))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects("archived_projects", revision: 2)))
        await settle()
        #expect(!reader.state.stale)
        #expect(calls.count == 1)
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 2)))
        #expect(reader.state.stale)
        #expect(rows(reader) == ["a"])
        await until { calls.count == 2 }
        #expect(offset(1) == 0)
        #expect(!reader.state.failed)
        calls.resolve(1, response(["b"], revision: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["b"])
    }

    @Test func rereadsEveryLoadedPageSoTheListKeepsItsLength() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a", "b"], remaining: 4))
        await first.value
        let more = await start({ await reader.more() }, expecting: 2)
        calls.resolve(1, response(["c", "d"], remaining: 2, offset: 2))
        await more.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await until { calls.count == 3 }
        calls.resolve(2, response(["a", "b2"], remaining: 4, revision: 2))
        await until { calls.count == 4 }
        #expect(offset(3) == 2)
        calls.resolve(3, response(["c2", "d"], remaining: 2, revision: 2, offset: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(calls.calls.map(\.params.offset) == [0, 2, 0, 2])
        #expect(rows(reader) == ["a", "b2", "c2", "d"])
        #expect(reader.state.remaining == 2)
        #expect(!reader.state.failed)
    }

    @Test func rereadsAfterAPageThatLostARaceWithAnInvalidation() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a", "b"], remaining: 2))
        await first.value
        let more = await start({ await reader.more() }, expecting: 2)
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        calls.resolve(1, response(["c", "d"], offset: 2))
        await more.value
        #expect(rows(reader) == ["a", "b"])
        await until { calls.count == 3 }
        #expect(offset(2) == 0)
        calls.resolve(2, response(["a2", "b"], remaining: 2, revision: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["a2", "b"])
        await settle()
        #expect(calls.count == 3)
    }

    // The fence: a read that an invalidation overtook is read once more.
    @Test func retriesAnInFlightReadANewerInvalidationOvertook() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 3)))
        calls.resolve(0, response(["old"], revision: 2))
        await until { calls.count == 2 }
        #expect(reader.state.stale)
        #expect(rows(reader).isEmpty)
        calls.resolve(1, response(["fresh"], revision: 3))
        await first.value
        #expect(!reader.state.stale)
        #expect(rows(reader) == ["fresh"])
        await settle()
        #expect(calls.count == 2)
    }

    @Test func aBurstOfInvalidationsCostsOneTrailingRead() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 3)))
        await until { calls.count == 2 }
        calls.resolve(1, response(["b"], revision: 2))
        await until { calls.count == 3 }
        calls.resolve(2, response(["c"], revision: 3))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["c"])
        await settle()
        #expect(calls.count == 3)
    }

    @Test func acceptsAReadThatAlreadyHoldsTheNotifiedRevision() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 3)))
        calls.resolve(0, response(["fresh"], revision: 3))
        await first.value
        #expect(rows(reader) == ["fresh"])
        #expect(!reader.state.stale)
        await settle()
        #expect(calls.count == 1)
    }

    @Test func rereadsAfterASequenceGapEvenWithUnrelatedTargets() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1))
        await settle()
        #expect(calls.count == 1)
        reader.invalidate(NavFixture.invalidated(sequence: 3))
        #expect(reader.state.stale)
        await until { calls.count == 2 }
        calls.resolve(1, response(["a"]))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["a"])
    }

    // A wildcard target announces no revision, so it is uncertain: a read
    // that was out when it came is read again.
    @Test func aTargetWithoutARevisionMakesTheReadInFlightUncertain() async {
        let page = NavigationPageReader<NavigationSessionSummary>(
            key: .projectPage(projectKey: "p", tier: .current, offset: 0, limit: 20),
            read: calls.handler,
            materialize: { NavigationCodec.sessions($0) },
            identity: \.ref,
            onChange: {})
        let key = page.resourceKey
        let first = await start({ await page.refresh() }, expecting: 1)
        page.invalidate(NavFixture.invalidated(sequence: 1, NavigationInvalidationTarget(kind: .allLoadedProjects)))
        calls.resolve(0, NavFixture.response(key, sessions: [NavFixture.session("local:old")], revision: 5))
        await until { calls.count == 2 }
        calls.resolve(1, NavFixture.response(key, sessions: [NavFixture.session("local:new")], revision: 5))
        await first.value
        #expect(page.state.rows.map(\.ref) == ["local:new"])
        #expect(!page.state.stale)
    }

    @Test func establishesARestartedHubGenerationFromTheReread() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"], revision: 10))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, generation: "restarted", projects(revision: 1)))
        await until { calls.count == 2 }
        calls.resolve(1, response(["new"], generation: "restarted"))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["new"])
    }

    @Test func doesNotRereadAnUpdateItAlreadyHolds() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"], revision: 3))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 3), projects(revision: 2)))
        await settle()
        #expect(!reader.state.stale)
        #expect(calls.count == 1)
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 4)))
        await until { calls.count == 2 }
        calls.drain()
    }

    @Test func holdsAnOwedRereadWhileCancelledAndRunsItOnResume() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await until { calls.count == 2 }
        reader.cancel()
        calls.resolve(1, response(["b"], revision: 2))
        await settle()
        #expect(reader.state.stale)
        #expect(rows(reader) == ["a"])
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 3)))
        await settle()
        #expect(calls.count == 2)
        reader.resume()
        await until { calls.count == 3 }
        calls.resolve(2, response(["c"], revision: 3))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["c"])
    }

    @Test func rereadsAfterCancelAndResumeWhenTheCancelledRereadNeverSettles() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await until { calls.count == 2 }
        // The reread in flight never answers.
        reader.cancel()
        reader.resume()
        await until { calls.count == 3 }
        calls.resolve(2, response(["b"], revision: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["b"])
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 3)))
        await until { calls.count == 4 }
        calls.resolve(3, response(["c"], revision: 3))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["c"])
        calls.drain()
    }

    @Test func anExplicitRefreshResumesACancelledListAndStandsInForTheOwedReread() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.cancel()
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await settle()
        #expect(calls.count == 1)
        let refocus = await start({ await reader.refresh() }, expecting: 2)
        calls.resolve(1, response(["b"], revision: 2))
        await refocus.value
        await settle()
        #expect(calls.count == 2)
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects(revision: 3)))
        await until { calls.count == 3 }
        calls.resolve(2, response(["c"], revision: 3))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["c"])
    }

    // A hub that served an older revision than it announced leaves the list
    // stale, rereading once per later notification and never spinning.
    @Test func rereadsAnUnderservedPageOncePerNotification() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"]))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await until { calls.count == 2 }
        calls.resolve(1, response(["a"]))
        await until { !reader.state.loading }
        await settle()
        #expect(reader.state.stale)
        #expect(calls.count == 2)
        reader.invalidate(NavFixture.invalidated(sequence: 2, projects("archived_projects", revision: 5)))
        await until { calls.count == 3 }
        #expect(offset(2) == 0)
        calls.resolve(2, response(["a"]))
        await until { !reader.state.loading }
        await settle()
        #expect(calls.count == 3)
        reader.invalidate(NavFixture.invalidated(sequence: 3, projects("archived_projects", revision: 6)))
        await until { calls.count == 4 }
        calls.resolve(3, response(["b"], revision: 2))
        await until { !reader.state.stale && !reader.state.loading }
        #expect(rows(reader) == ["b"])
    }

    @Test func loadsMoreOnAStaleIdleListByReadingFromTheTop() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a"], remaining: 1))
        await first.value
        reader.invalidate(NavFixture.invalidated(sequence: 1, projects(revision: 2)))
        await until { calls.count == 2 }
        calls.resolve(1, response(["a"], remaining: 1))
        await until { !reader.state.loading }
        await settle()
        #expect(reader.state.stale)
        let more = await start({ await reader.more() }, expecting: 3)
        #expect(offset(2) == 0)
        calls.resolve(2, response(["b"], revision: 2))
        await more.value
        #expect(!reader.state.stale)
        #expect(rows(reader) == ["b"])
    }

    @Test func retriesAReadThatPredatesAGenerationChange() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        reader.invalidate(NavFixture.invalidated(sequence: 1, generation: "restarted"))
        calls.resolve(0, response(["old"]))
        await until { calls.count == 2 }
        #expect(rows(reader).isEmpty)
        #expect(reader.state.stale)
        calls.resolve(1, response(["new"], generation: "restarted"))
        await first.value
        #expect(rows(reader) == ["new"])
        #expect(!reader.state.stale)
    }

    // A failed later page owes its depth: the next reread restores it.
    @Test func aRereadAfterAFailedPageRestoresTheDepthTheReaderHadReached() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a", "b"], remaining: 2))
        await first.value
        let more = await start({ await reader.more() }, expecting: 2)
        calls.reject(1)
        await more.value
        #expect(reader.state.failed)
        #expect(rows(reader) == ["a", "b"])
        let again = await start({ await reader.refresh() }, expecting: 3)
        #expect(offset(2) == 0)
        calls.resolve(2, response(["a", "b"], remaining: 2))
        await until { calls.count == 4 }
        #expect(offset(3) == 2)
        calls.resolve(3, response(["c"], offset: 2))
        await again.value
        #expect(rows(reader) == ["a", "b", "c"])
        #expect(!reader.state.failed)
    }

    // The Board cancels a reader and throws it away when it unbinds. A
    // refresh waiting on the recovery that cancel abandoned must return,
    // or its task stays suspended for good.
    @Test func cancellingARecoveryReturnsTheRefreshWaitingOnIt() async {
        let reader = makeReader()
        let first = await start({ await reader.refresh() }, expecting: 1)
        calls.resolve(0, response(["a", "b"], remaining: 2))
        await first.value
        let more = await start({ await reader.more() }, expecting: 2)
        calls.reject(1)
        await more.value
        var finished: Bool?
        _ = await start({ finished = await reader.refresh() }, expecting: 3)
        reader.cancel()
        await until { finished != nil }
        #expect(finished == false)
        calls.drain()
    }
}
