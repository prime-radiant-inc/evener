import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of `mobile-native/src/board/boardSearch.test.ts`.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct BoardSearchTests {
    @Test func independentPaletteSearchIncludesPastSessionsAndPreservesTheBoardsQuery() async throws {
        let (_, hub) = try await AppHarness.exploring(.idle)
        let board = hub.board.search
        board.setQuery("webhook")
        let palette = BoardSearch(session: hub.session)
        palette.connectionChanged(ready: true)
        palette.setQuery("signatures")
        let target = DemoHub.ref(of: .long)
        try await settled("the palette returns the matching session") {
            palette.sessionResults().contains { $0.result.ref == target }
        }
        palette.setQuery("")
        palette.connectionChanged(ready: false)
        #expect(board.query == "webhook")
        #expect(palette.sessionResults().isEmpty)
    }

    let calls = PendingCalls<String, SearchResponse>()
    let clock = ManualClock()

    func makeSearch(connected: Bool = true) -> BoardSearch {
        let search = BoardSearch(search: calls.handler, clock: clock)
        if connected { search.connectionChanged(ready: true) }
        return search
    }

    func answer(_ refs: String...) -> SearchResponse {
        SearchResponse(live: refs.map { SearchResult(ref: $0) })
    }

    func rest() async {
        await clock.waitForSleeper()
        clock.advance(by: BoardSearch.debounce)
    }

    @Test func asksTheHubOnceTypingRests() async {
        let search = makeSearch()
        search.setQuery("ev")
        search.setQuery("eve")
        await settle()
        #expect(calls.count == 0)
        await rest()
        await until { calls.count == 1 }
        #expect(calls.params(0) == "eve")
        #expect(search.searching)
        calls.resolve(0, answer("local:a"))
        await until { search.results != nil }
        #expect(!search.searching && !search.failed)
        await settle()
        #expect(calls.count == 1)
    }

    @Test func keepsTheNewestQuerysAnswerWhenAnOlderOneLandsLate() async {
        let search = makeSearch()
        search.setQuery("one")
        await rest()
        await until { calls.count == 1 }
        search.setQuery("two")
        await rest()
        await until { calls.count == 2 }
        calls.resolve(1, answer("local:two"))
        await until { search.results != nil }
        calls.resolve(0, answer("local:one"))
        await settle()
        #expect(search.results?.live.map(\.ref) == ["local:two"])
    }

    @Test func clearsStaleResultsTheMomentTheQueryChanges() async {
        let search = makeSearch()
        search.setQuery("one")
        await rest()
        await until { calls.count == 1 }
        calls.resolve(0, answer("local:one"))
        await until { search.results != nil }
        search.setQuery("two")
        #expect(search.results == nil)
        #expect(search.query == "two")
        await rest()
        await until { calls.count == 2 }
        calls.drain()
    }

    @Test func asksNothingForAnEmptyQueryOrTheSameQueryWithSpaces() async {
        let search = makeSearch()
        search.setQuery("   ")
        #expect(search.query.isEmpty)
        search.setQuery("eve")
        await rest()
        await until { calls.count == 1 }
        calls.resolve(0, answer())
        await until { search.results != nil }
        search.setQuery("  eve ")
        await settle()
        #expect(calls.count == 1)
        #expect(search.results != nil)
    }

    @Test func reasksAFailedSearchOnAGrowingBackoffUntilAnAnswerLands() async {
        let search = makeSearch()
        search.setQuery("eve")
        await rest()
        await until { calls.count == 1 }
        calls.reject(0)
        await until { search.failed }
        await clock.waitForSleeper()
        clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        await until { calls.count == 2 }
        calls.reject(1)
        await until { search.failed }
        await clock.waitForSleeper()
        // The second wait is longer than the first.
        clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        await settle()
        #expect(calls.count == 2)
        clock.advance(by: RetryBackoff.delay(afterFailures: 2) - RetryBackoff.delay(afterFailures: 1))
        await until { calls.count == 3 }
        calls.resolve(2, answer("local:a"))
        await until { search.results != nil }
        #expect(!search.failed)
    }

    @Test func aQueryChangeClearsThePendingReask() async {
        let search = makeSearch()
        search.setQuery("eve")
        await rest()
        await until { calls.count == 1 }
        calls.reject(0)
        await until { search.failed }
        search.setQuery("other")
        #expect(!search.failed)
        await rest()
        await until { calls.count == 2 }
        #expect(calls.params(1) == "other")
        calls.drain()
    }

    @Test func waitsForAConnectionAndAsksAgainOnANewOne() async {
        let search = makeSearch(connected: false)
        search.setQuery("eve")
        await rest()
        await settle()
        #expect(calls.count == 0)
        search.connectionChanged(ready: true)
        await until { calls.count == 1 }
        // A new connection drops the request out and asks again.
        search.connectionChanged(ready: true)
        await until { calls.count == 2 }
        calls.resolve(0, answer("local:old"))
        calls.resolve(1, answer("local:new"))
        await until { search.results != nil }
        #expect(search.results?.live.map(\.ref) == ["local:new"])
    }

    @Test func aRefreshAsksAgainAndKeepsTheResultsUntilTheNewAnswerLands() async {
        let search = makeSearch()
        search.setQuery("eve")
        await rest()
        await until { calls.count == 1 }
        calls.resolve(0, answer("local:a"))
        await until { search.results != nil }

        search.refresh()
        #expect(search.results?.live.map(\.ref) == ["local:a"])
        await rest()
        await until { calls.count == 2 }
        #expect(calls.params(1) == "eve")
        #expect(search.results?.live.map(\.ref) == ["local:a"])
        calls.resolve(1, answer("local:b"))
        await until { search.results?.live.map(\.ref) == ["local:b"] }
    }

    @Test func aRefreshWithNothingToSearchForAsksNothing() async {
        let search = makeSearch()
        search.refresh()
        await settle()
        #expect(calls.count == 0)
    }

    // MARK: Results

    func result(_ ref: String, topLevel: String? = nil, archived: Bool = false) -> SearchResult {
        SearchResult(ref: ref, archived: archived, topLevel: topLevel.map { SearchTopLevel(ref: $0) })
    }

    @Test func liveAndIndirectSearchResultsShowTheFreeFormWait() throws {
        let parent = SearchTopLevel(ref: "local:parent", state: "awaiting", awaitingAnswer: true)
        let direct = SearchResult(state: "awaiting", ref: "local:direct", awaitingAnswer: true)
        let child = SearchResult(ref: "local:child", topLevel: parent)
        let results = BoardSearch.group(live: [direct], past: [child])
        let live = try #require(results.live.first?.result)
        #expect(BoardSearch.state(of: live) == .awaitingAnswer)
        let anchor = results.past.first { $0.indirect }
        let indirect = try #require(anchor)
        #expect(indirect.result.ref == parent.ref)
        #expect(BoardSearch.state(of: indirect.result) == .awaitingAnswer)
    }

    @Test func listsAnArchivedLiveSessionAmongThePastOnesNotTheLive() async {
        let search = await searchWith(
            SearchResponse(
                live: [result("live"), result("shelved", archived: true)],
                past: [result("child", topLevel: "shelved"), result("past")]))
        #expect(rows(search.sessionResults()) == ["live", "shelved", "  child", "past"])
        #expect(rows(search.sessionResults(liveOnly: true)) == ["live"])
        #expect(search.sessionResults().first { $0.result.ref == "shelved" }?.live == false)
        #expect(search.sessionResults().first { $0.result.ref == "live" }?.live == true)
    }

    func rows(_ rows: [SearchResultRow]) -> [String] {
        rows.map { "\($0.nested ? "  " : "")\($0.result.ref)\($0.indirect ? " (indirect)" : "")" }
    }

    func searchWith(_ response: SearchResponse) async -> BoardSearch {
        let search = makeSearch()
        search.setQuery("q")
        await rest()
        await until { calls.count == 1 }
        calls.resolve(0, response)
        await until { search.results != nil }
        return search
    }

    @Test func listsLiveResultsThenPastOnesAndALiveSessionOnce() async {
        let search = await searchWith(
            SearchResponse(live: [result("live")], past: [result("past"), result("live")]))
        #expect(rows(search.sessionResults()) == ["live", "past"])
        #expect(rows(search.sessionResults(liveOnly: true)) == ["live"])
    }

    @Test func groupsAMatchingSubagentUnderAnAnchorForASessionWithNoRow() async {
        let search = await searchWith(
            SearchResponse(past: [result("flat"), result("child", topLevel: "parent"), result("other")]))
        #expect(rows(search.sessionResults()) == ["flat", "parent (indirect)", "  child", "other"])
    }

    @Test func nestsALiveParentsEndedSubagentHitsUnderItsRow() async {
        let search = await searchWith(
            SearchResponse(live: [result("parent")], past: [result("child", topLevel: "parent"), result("ended")]))
        #expect(rows(search.sessionResults()) == ["parent", "  child", "ended"])
        #expect(rows(search.sessionResults(liveOnly: true)) == ["parent"])
    }

    @Test func groupsUnderTheSessionsOwnRowWhenTheResponseCarriesIt() async {
        let search = await searchWith(
            SearchResponse(past: [result("child", topLevel: "parent"), result("parent"), result("child2", topLevel: "parent")]))
        #expect(rows(search.sessionResults()) == ["parent", "  child", "  child2"])
    }

    @Test func matchesProjectsByNameOrDirectoryIgnoringCase() async {
        let search = makeSearch()
        let projects = [
            NavigationProjectSummary(key: "a", name: "Evener", workingDir: "/src/evener"),
            NavigationProjectSummary(key: "b", name: "docs", workingDir: "/src/EVENER-docs"),
            NavigationProjectSummary(key: "c", name: "other", workingDir: "/src/other"),
        ]
        search.setQuery("EVEN")
        #expect(search.projectResults(in: projects).map(\.key) == ["a", "b"])
        for query in ["EVENER", "/SRC/EVENER"] {
            search.setQuery(query)
            #expect(search.projectResults(in: projects.reversed()).map(\.key) == ["a", "b"])
        }
        search.setQuery("nothing")
        #expect(search.projectResults(in: projects).isEmpty)
        search.setQuery("")
        #expect(search.projectResults(in: projects).isEmpty)
        calls.drain()
    }

    @Test func aResultsStateFollowsTheBoardsPrecedence() {
        #expect(BoardSearch.state(of: SearchResult(state: "errored", askPending: true, approvalPending: true)) == .failed)
        #expect(BoardSearch.state(of: SearchResult(state: "awaiting", askPending: true, approvalPending: true)) == .question)
        #expect(BoardSearch.state(of: SearchResult(state: "active", approvalPending: true)) == .approval)
        #expect(BoardSearch.state(of: SearchResult(state: "active")) == .working)
        #expect(BoardSearch.state(of: SearchResult(state: "awaiting")) == .idle)
    }
}
