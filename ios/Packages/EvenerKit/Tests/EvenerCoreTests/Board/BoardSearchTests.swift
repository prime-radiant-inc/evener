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

    private func preview(of parts: [SearchSnippetPart]) throws -> AttributedString {
        let hit = SearchHit(transcriptKey: "item", snippet: parts)
        let row = SearchResultRow(result: SearchResult(hits: [hit]), nested: false, indirect: false)
        let preview = try #require(row.hitPreview)
        #expect(!hasFenceScalar(preview))
        return preview
    }

    private func hasFenceScalar(_ preview: AttributedString) -> Bool {
        String(preview.characters).unicodeScalars.contains { $0 == "\u{E000}" || $0 == "\u{E001}" }
    }

    /// Where each tagged run starts and ends, in characters of the preview.
    private func taggedOffsets(_ preview: AttributedString) -> [Range<Int>] {
        preview.runs.compactMap { run in
            guard run[SearchMatchAttribute.self] == true else { return nil }
            let start = preview.characters.distance(from: preview.startIndex, to: run.range.lowerBound)
            let end = preview.characters.distance(from: preview.startIndex, to: run.range.upperBound)
            return start..<end
        }
    }

    @Test func everyMatchedPartOfAPreviewIsTaggedAtItsOwnPlace() throws {
        let parts = [
            SearchSnippetPart(text: "lead ", match: false),
            SearchSnippetPart(text: "word", match: true),
            SearchSnippetPart(text: " between ", match: false),
            SearchSnippetPart(text: "word", match: true),
            SearchSnippetPart(text: " trail", match: false),
        ]
        let preview = try preview(of: parts)
        let first = parts[0].text.count
        let second = first + parts[1].text.count + parts[2].text.count
        #expect(taggedOffsets(preview) == [first..<(first + 4), second..<(second + 4)])
        #expect(preview.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func aMatchedPartIsNotTaggedInsideAnEarlierWordThatContainsIt() throws {
        let parts = [
            SearchSnippetPart(text: "often needs ", match: false),
            SearchSnippetPart(text: "ten", match: true),
            SearchSnippetPart(text: " more", match: false),
        ]
        let preview = try preview(of: parts)
        let start = parts[0].text.count
        #expect(taggedOffsets(preview) == [start..<(start + 3)])
    }

    private func taggedTexts(_ preview: AttributedString) -> [String] {
        preview.runs.compactMap { run in
            run[SearchMatchAttribute.self] == true ? String(preview[run.range].characters) : nil
        }
    }

    @Test func aMatchedPartTagsItsWordAndNotTheSpacesAroundIt() throws {
        let word = "ledger"
        let spaced = try preview(of: [
            SearchSnippetPart(text: "a", match: false),
            SearchSnippetPart(text: " \(word) ", match: true),
            SearchSnippetPart(text: "b", match: false),
        ])
        #expect(taggedTexts(spaced) == [word])

        let doubled = try preview(of: [
            SearchSnippetPart(text: "a ", match: false),
            SearchSnippetPart(text: " b", match: true),
        ])
        #expect(!String(doubled.characters).contains("  "))
        #expect(taggedTexts(doubled) == ["b"])
    }

    @Test func aMatchedPartBeforeACombiningAccentTagsTheWholeAccentedCharacter() throws {
        let word = "cafe\u{301}"
        let preview = try preview(of: [
            SearchSnippetPart(text: "a ", match: false),
            SearchSnippetPart(text: "cafe", match: true),
            SearchSnippetPart(text: "\u{301} b", match: false),
        ])
        #expect(taggedTexts(preview) == [word])
        #expect(String(preview.characters).unicodeScalars.map(\.value) == "a \(word) b".unicodeScalars.map(\.value))
    }

    @Test func aMatchedAddressInsideAngleBracketsStillShowsAsTheParserWouldShowIt() throws {
        let preview = try preview(of: [
            SearchSnippetPart(text: "see <", match: false),
            SearchSnippetPart(text: "https", match: true),
            SearchSnippetPart(text: "://example.com> now", match: false),
        ])
        #expect(!String(preview.characters).contains("<"))
    }

    /// An address in angle brackets sends the preview to its fallback, which
    /// must mark whole words only, as the hub does.
    private func fallbackTags(_ before: String, _ word: String, _ after: String) throws -> [Range<Int>] {
        let preview = try preview(of: [
            SearchSnippetPart(text: before, match: false),
            SearchSnippetPart(text: word, match: true),
            SearchSnippetPart(text: " with libhttps. See <", match: false),
            SearchSnippetPart(text: word.lowercased(), match: true),
            SearchSnippetPart(text: after, match: false),
        ])
        return taggedOffsets(preview)
    }

    @Test func theFallbackMarksWholeWordsNotTheTailOfALongerOne() throws {
        // "Use HTTPS with libhttps. See https://example.com."
        #expect(try fallbackTags("Use ", "HTTPS", "://example.com>.") == [4..<9, 29..<34])
    }

    @Test func theFallbackSkipsAWordInsideLargerWordsBeforeItsOwnPlace() throws {
        let before = "libhttps and httpsd and xhttps2. See "
        let preview = try preview(of: [
            SearchSnippetPart(text: before + "<", match: false),
            SearchSnippetPart(text: "https", match: true),
            SearchSnippetPart(text: "://example.com>.", match: false),
        ])
        // The window keeps 16 characters before the first match, behind an ellipsis.
        #expect(taggedOffsets(preview) == [17..<22])
        #expect(taggedTexts(preview) == ["https"])
    }

    @Test func theFallbackMarksAWordFollowedByACombiningAccentWhole() throws {
        let preview = try preview(of: [
            SearchSnippetPart(text: "cafe\u{301} <", match: false),
            SearchSnippetPart(text: "https", match: true),
            SearchSnippetPart(text: "://example.com> ", match: false),
            SearchSnippetPart(text: "cafe", match: true),
            SearchSnippetPart(text: "\u{301} end", match: false),
        ])
        #expect(taggedTexts(preview) == ["https", "cafe\u{301}"])
        #expect(taggedOffsets(preview).last?.lowerBound == "cafe\u{301} https://example.com ".count)
    }

    @Test func aPreviewCutBeforeItsFirstMatchTagsExactlyTheMatchedWord() throws {
        let word = "needle"
        let preview = try preview(of: [
            SearchSnippetPart(text: String(repeating: "lead ", count: 12), match: false),
            SearchSnippetPart(text: word, match: true),
            SearchSnippetPart(text: " tail", match: false),
        ])
        #expect(String(preview.characters).hasPrefix("…"))
        #expect(taggedTexts(preview) == [word])
    }

    @Test func aMatchCrossingTheEndOfThePreviewIsTaggedUpToTheCutOnly() throws {
        let first = "first"
        let filler = String(repeating: "a", count: 100)
        let crossing = String(repeating: "z", count: 40)
        let preview = try preview(of: [
            SearchSnippetPart(text: first, match: true),
            SearchSnippetPart(text: " " + filler + " ", match: false),
            SearchSnippetPart(text: crossing, match: true),
        ])
        let tagged = taggedTexts(preview)
        #expect(tagged.first == first)
        #expect(tagged.count == 2)
        #expect(tagged.last.map { !$0.isEmpty && $0.count < crossing.count && crossing.hasPrefix($0) } == true)
        let ranges = taggedOffsets(preview)
        #expect(String(preview.characters).hasSuffix("…"))
        #expect(ranges.last?.upperBound == String(preview.characters).count - 1)
    }

    @Test func aPreviewFromARealSearchTagsOnlyTheQueryWords() async throws {
        let (_, hub) = try await AppHarness.exploring(.idle)
        let search = hub.board.search
        let query = "sliding ten-minute window"
        search.setQuery(query)
        try await settled("the root transcript search answered") { search.results?.sessionKind == "root" }
        let rootRef = DemoHub.ref(of: .working)
        let result = try #require(search.sessionResults().first { $0.result.ref == rootRef })
        let preview = try #require(result.hitPreview)

        #expect(!hasFenceScalar(preview))
        let words = Set(query.lowercased().split(separator: " ").map(String.init))
        let tagged = taggedTexts(preview)
        #expect(!tagged.isEmpty)
        for text in tagged {
            for piece in text.lowercased().split(separator: " ") { #expect(words.contains(String(piece))) }
        }
    }

    @Test func opensTheIndexedMessageAndRequiresOptInForChildTranscriptHits() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        let search = hub.board.search
        let rootQuery = "sliding ten-minute window"
        search.setQuery(rootQuery)
        try await settled("the root transcript search answered") { search.results?.sessionKind == "root" }
        let rootRef = DemoHub.ref(of: .working)
        let result = try #require(search.sessionResults().first { $0.result.ref == rootRef })
        let hit = try #require(result.firstHit)
        let preview = try #require(result.hitPreview)
        #expect(String(preview.characters).contains(rootQuery))
        #expect(!String(preview.characters).contains("(task:4)"))
        harness.app.openSearchResult(ref: rootRef, hit: hit, query: rootQuery)
        let presentation = try #require(hub.conversation?.presentation)
        try await settled("the indexed item is revealed") { presentation.boardHitAnchor != nil }
        let block = try #require(presentation.blocks.first { $0.id == presentation.boardHitAnchor })
        #expect(block.position == hit.position)
        #expect(block.searchText.contains(rootQuery))

        search.setQuery("12 attempts")
        try await settled("the root-only answer landed") { search.results?.sessionKind == "root" }
        #expect(search.sessionResults().isEmpty)
        search.setIncludesSubagents(true)
        try await settled("the all-session answer landed") { search.results?.sessionKind == "all" }
        #expect(search.sessionResults().contains { $0.nested && $0.firstHit != nil })
    }

    @Test func aMissingIndexedMessageHandsTheOriginalQueryToFindWithoutSelectingAnotherMatch() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        let ref = DemoHub.ref(of: .working)
        let query = "sliding ten-minute window"
        let hit = SearchHit(transcriptKey: "missing-item", snippet: [SearchSnippetPart(text: "window", match: true)])
        harness.app.openSearchResult(ref: ref, hit: hit, query: query)
        let presentation = try #require(hub.conversation?.presentation)
        try await settled("Find explains the unavailable indexed hit") { presentation.boardHitUnavailable }
        try await settled("the fallback matches land") { presentation.find?.results.isEmpty == false }
        #expect(presentation.find?.query == query)
        #expect(presentation.find?.results.isEmpty == false)
        #expect(presentation.find?.selected == nil)
        #expect(presentation.boardHitAnchor == nil)
    }

    /// Find's bar keeps the words it was typed; it is rebuilt from the
    /// presentation's words only when the presentation opens Find with them
    /// itself, as an unavailable hit does while Find is already open.
    @Test func anUnavailableHitOpeningFindWithItsWordsIsCountedButTheBarsOwnQueriesAreNot() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        let ref = DemoHub.ref(of: .working)
        harness.app.openSearchResult(ref: ref, hit: nil, query: "")
        let presentation = try #require(hub.conversation?.presentation)
        try await settled("the conversation is arranged") { presentation.isReady }
        presentation.beginFind()
        presentation.setFindQuery("budget", near: nil)
        let opened = presentation.findsOpenedWithOwnWords
        presentation.beginFind()
        presentation.setFindQuery("budget window", near: nil)
        #expect(presentation.findsOpenedWithOwnWords == opened)

        let query = "sliding ten-minute window"
        let hit = SearchHit(transcriptKey: "missing-item", snippet: [SearchSnippetPart(text: "window", match: true)])
        harness.app.openSearchResult(ref: ref, hit: hit, query: query)
        try await settled("Find opens with the unavailable hit's words") { presentation.boardHitUnavailable }
        #expect(presentation.find?.query == query)
        #expect(presentation.findsOpenedWithOwnWords == opened + 1)
    }

    @Test func coldDemoSearchLandsOnAMarkdownListItemFromEarlierHistory() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        let ref = DemoHub.ref(of: .long)
        let query = "cmd/harbor"
        hub.board.search.setQuery(query)
        try await settled("the earlier transcript search answered") { hub.board.search.results != nil }
        let row = try #require(hub.board.search.sessionResults().first { $0.result.ref == ref })
        let hit = try #require(row.firstHit)
        harness.app.openSearchResult(ref: ref, hit: hit, query: query)
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the exact seek resolves") { presentation.boardHitAnchor != nil || presentation.boardHitUnavailable }
        let arrived = scope.thread.model?.history?.turns.lazy.flatMap(\.items).first { $0.transcriptKey == hit.transcriptKey }
        #expect(presentation.boardHitAnchor != nil,
                "Indexed item \(String(describing: arrived?.position)); omitted \(String(describing: arrived?.bodyOmitted)); cursor \(String(describing: scope.thread.model?.olderCursor))")
        #expect(presentation.blocks.first { $0.id == presentation.boardHitAnchor }?.searchText.contains(query) == true)
    }

    let calls = PendingCalls<SearchParams, SearchResponse>()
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
        #expect(calls.params(0)?.query == "eve")
        #expect(calls.params(0)?.sessionKind == "root")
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
        #expect(calls.params(1)?.query == "other")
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
        #expect(calls.params(1)?.query == "eve")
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

    func searchWith(_ response: SearchResponse, includingSubagents: Bool = true) async -> BoardSearch {
        let search = makeSearch()
        search.setIncludesSubagents(includingSubagents)
        search.setQuery("q")
        await rest()
        await until { calls.count == 1 }
        calls.resolve(0, response)
        await until { search.results != nil }
        return search
    }

    @Test func appliesScopeBeforeShowingResultsAndFencesLateScopeReplies() async {
        let search = makeSearch()
        search.setQuery("release")
        await rest()
        await until { calls.count == 1 }
        search.setIncludesSubagents(true)
        #expect(search.results == nil)
        await rest()
        await until { calls.count == 2 }
        #expect(calls.params(1)?.sessionKind == "all")
        let hit = SearchHit(transcriptKey: "message", snippet: [SearchSnippetPart(text: "release", match: true)])
        let child = SearchResult(ref: "local:child", hits: [hit], topLevel: SearchTopLevel(ref: "local:parent"))
        calls.resolve(1, SearchResponse(inSessions: [child], sessionKind: "all"))
        await until { search.results != nil }
        calls.resolve(0, SearchResponse(sessionKind: "root"))
        await settle()
        #expect(search.sessionResults().last?.firstHit == hit)
        #expect(search.sessionResults().last?.nested == true)
    }

    @Test func mergesTitleAndMessageHitsAndKeepsUnknownLegacyMatchesOutOfRootScope() async {
        let hit = SearchHit(transcriptKey: "message", snippet: [SearchSnippetPart(text: "release", match: true)])
        let response = SearchResponse(
            live: [SearchResult(title: "Release", ref: "local:live")],
            inSessions: [
                SearchResult(ref: "local:live", hits: [hit]),
                SearchResult(ref: "local:cold", hits: [hit]),
                SearchResult(ref: "local:unclassified", hits: [hit]),
            ])
        let search = await searchWith(response, includingSubagents: false)
        let rows = search.sessionResults(knownRoots: ["local:cold"])
        #expect(rows.map(\.result.ref) == ["local:live", "local:cold"])
        #expect(rows.first?.result.title == "Release")
        #expect(rows.map(\.firstHit) == [hit, hit])
        #expect(search.hasUnconfirmedRootScope(knownRoots: ["local:cold"]))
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
        let hit = SearchHit(transcriptKey: "live-child-message")
        let search = await searchWith(
            SearchResponse(live: [result("parent"), result("running", topLevel: "parent"),
                                  result("runner", topLevel: "unmatched")],
                           past: [result("child", topLevel: "parent"), result("ended")],
                           inSessions: [SearchResult(ref: "running", hits: [hit])]))
        #expect(rows(search.sessionResults()) == ["parent", "  running", "  child", "unmatched (indirect)", "  runner", "ended"])
        let live = search.sessionResults(liveOnly: true)
        #expect(rows(live) == ["parent", "  running", "unmatched (indirect)", "  runner"])
        #expect(live.first { $0.result.ref == "running" }?.live == true)
        #expect(live.first { $0.result.ref == "running" }?.firstHit == hit)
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

    @Test func matchesCoalescedProjectMemberDirectories() async {
        let search = makeSearch()
        let project = NavigationProjectSummary(
            key: "repo", name: "evener", workingDir: "/local/evener",
            members: [
                NavigationProjectMember(key: "repo-local", source: "local", workingDir: "/local/evener"),
                NavigationProjectMember(key: "repo-host", source: "build-host", workingDir: "/srv/work/evener"),
            ])
        let decoy = NavigationProjectSummary(key: "decoy", name: "other", workingDir: "/src/evener")
        for query in ["/srv/work/evener", "/SRV/WORK/EVENER"] {
            search.setQuery(query)
            #expect(search.projectResults(in: [decoy, project]).map(\.key) == ["repo"])
            #expect(search.isExactMatch(project))
        }
        search.setQuery("/srv/work")
        #expect(search.projectResults(in: [decoy, project]).map(\.key) == ["repo"])
        #expect(!search.isExactMatch(project))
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
