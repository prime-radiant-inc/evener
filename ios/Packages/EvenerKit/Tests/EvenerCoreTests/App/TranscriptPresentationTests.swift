import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The demo's long conversation, open, with its transcript arranged.
@MainActor
private func longConversation() async throws -> (AppHarness, SessionScope) {
    let (harness, hub) = try await AppHarness.exploring()
    harness.app.router.open(DemoHub.ref(of: .long))
    let scope = try #require(hub.conversation)
    try await settled("the transcript is arranged") { scope.presentation.isReady }
    return (harness, scope)
}

private func isProse(_ block: TranscriptBlock) -> Bool {
    if case .prose = block.content { return true }
    return false
}

private let denseFindPhrase = "The request needs a response from the server before proceeding. "

private func denseFindItems() -> [ThreadItem] {
    let text = String(repeating: denseFindPhrase, count: 8)
    return (0..<64).map { ordinal in
        Kit.item("dense", UInt(ordinal)) { item in
            item.type = "userMessage"
            item.text = text
        }
    }
}

private func stepIsOpen(_ block: TranscriptBlock) -> Bool? {
    if case .step(_, let open) = block.content { return open }
    return nil
}

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct TranscriptPresentationTests {
    @Test func aLoadedConversationIsArrangedIntoBlocksWithIdentitiesOfTheirOwn() async throws {
        let (_, scope) = try await longConversation()
        let blocks = scope.presentation.blocks

        #expect(blocks.contains(where: isProse))
        #expect(Set(blocks.map(\.id)).count == blocks.count)
        // Every reply the transcript holds is on the page.
        let replies = scope.transcript.rows.filter { row in
            if case .assistant = row.content { return true }
            return false
        }
        #expect(Set(blocks.filter(isProse).compactMap(\.rowKey)) == Set(replies.map(\.key)))
    }

    @Test func aStreamingReplyKeepsItsBlocksFromItsFirstWordsToItsRecording() async throws {
        let (harness, scope) = try await longConversation()
        let presentation = scope.presentation
        let before = Set(presentation.blocks.map(\.id))
        try scope.composer.setText("Does the replay also cover batch deliveries?")
        try scope.composer.send()

        // The first block of the reply, taken while it still streams.
        var streamed: String?
        try await harness.advancing(until: "a reply streams", step: .milliseconds(200)) {
            let fresh = presentation.blocks.first { block in
                guard case .prose(let prose) = block.content else { return false }
                return prose.reply.isStreaming && !before.contains(block.id)
            }
            streamed = fresh?.id
            return fresh != nil
        }
        try await harness.advancing(until: "the turn ends") {
            scope.thread.model?.runningTurnId == nil && scope.transcript.pending.shown.isEmpty
        }
        try await settled("the recorded reply is arranged") {
            presentation.blocks.contains { block in
                guard case .prose(let prose) = block.content else { return false }
                return block.id == streamed && !prose.reply.isStreaming
            }
        }
    }

    @Test func aThoughtOpensAndClosesWhereItStands() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        func thought() -> (id: String, isOpen: Bool)? {
            for block in presentation.blocks {
                guard case .row(let row, let isOpen) = block.content, case .activity(let activity) = row.content,
                    activity.family == .reasoning
                else { continue }
                return (block.id, isOpen)
            }
            return nil
        }
        let folded = try #require(thought())
        #expect(!folded.isOpen)
        let count = presentation.blocks.count

        presentation.toggle(folded.id)

        #expect(thought()?.isOpen == true)
        #expect(thought()?.id == folded.id)
        #expect(presentation.blocks.count == count)

        presentation.toggle(folded.id)

        #expect(thought()?.isOpen == false)
    }

    @Test(arguments: [TranscriptVerbosity.chat, .intent])
    func closingAnActionGroupKeepsWhatWasOpenInside(_ level: TranscriptVerbosity) async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }

        let group = try #require(presentation.blocks.first { block in
            if case .actionGroup = block.content { return true }
            return false
        })
        if case .actionGroup(_, let open) = group.content, !open { presentation.toggle(group.id) }

        func groupBlock() -> TranscriptBlock? {
            presentation.blocks.first { $0.id == group.id }
        }
        /// The calls the group lists; its thoughts are listed among them.
        func members() -> [TranscriptBlock] {
            presentation.blocks.filter { $0.memberOf == group.id && stepIsOpen($0) != nil }
        }
        let member = try #require(members().first)
        #expect(stepIsOpen(member) == false)
        presentation.toggle(member.id)
        #expect(members().first.flatMap(stepIsOpen) == true)

        presentation.toggle(group.id)
        guard case .actionGroup(_, let closed) = try #require(groupBlock()).content else {
            Issue.record("the group stopped being an action group")
            return
        }
        #expect(!closed)
        #expect(members().isEmpty)

        presentation.toggle(group.id)
        #expect(members().first?.id == member.id)
        #expect(members().first.flatMap(stepIsOpen) == true)
    }

    @Test func findOpensOnlyTheMatchingToolStepAtTools() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("the transcript uses Tools") { presentation.arrangedVerbosity == .tools }

        func uniqueToken(in text: String) -> String? {
            let tokens = text.split(whereSeparator: { !$0.isLetter && !$0.isNumber && $0 != "_" })
                .map(String.init)
                .filter { $0.count >= 8 }
            for token in tokens.sorted(by: { $0.count > $1.count }) {
                let hits = presentation.blocks.filter {
                    $0.searchText.localizedCaseInsensitiveContains(token)
                }
                if hits.count == 1 { return token }
            }
            return nil
        }

        var target: (block: TranscriptBlock, token: String)?
        for block in presentation.blocks {
            guard case .step(let row, false) = block.content, case .activity(let activity) = row.content,
                  let text = activity.item.output ?? activity.item.text.nonEmpty, let token = uniqueToken(in: text)
            else { continue }
            target = (block, token)
            break
        }
        let (block, token) = try #require(target, "no tool step has a unique output token")
        presentation.beginFind()
        presentation.setFindQuery(token, near: nil)
        try await settled("the matching tool step is found") {
            presentation.find?.matches.contains(block.id) == true
        }

        #expect(presentation.find?.matches.contains(block.id) == true)
        let targetNow = try #require(presentation.blocks.first { $0.id == block.id })
        #expect(stepIsOpen(targetNow) == true)
        let index = try #require(presentation.blocks.firstIndex { $0.id == block.id })
        var start = index
        while start > 0, stepIsOpen(presentation.blocks[start - 1]) != nil { start -= 1 }
        var end = index
        while end + 1 < presentation.blocks.count, stepIsOpen(presentation.blocks[end + 1]) != nil { end += 1 }
        let siblings = presentation.blocks[start...end].filter { $0.id != block.id }
        #expect(siblings.allSatisfy { stepIsOpen($0) == false })

        let selected = try #require(presentation.find?.selected)
        presentation.settled(on: selected.sourceAnchor)
        #expect(scope.transcript.readingBlock == block.id)
        presentation.toggle(block.id)
        #expect(stepIsOpen(try #require(presentation.blocks.first { $0.id == block.id })) == false)
        #expect(presentation.find?.currentBlockID == block.id)
        presentation.endFind()
        #expect(stepIsOpen(try #require(presentation.blocks.first { $0.id == block.id })) == false)

        presentation.beginFind()
        presentation.setFindQuery(token, near: nil)
        #expect(stepIsOpen(try #require(presentation.blocks.first { $0.id == block.id })) == true)
        presentation.endFind()
        #expect(stepIsOpen(try #require(presentation.blocks.first { $0.id == block.id })) == false)
    }

    @Test func findStepsThroughTheBlocksThatHoldTheWords() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        #expect(presentation.find == nil)

        presentation.beginFind()
        presentation.setFindQuery("BUDGET", near: nil)
        try await settled("the budget matches land") { presentation.find?.results.isEmpty == false }

        let find = try #require(presentation.find)
        #expect(find.matches.count > 1)
        let byID = Dictionary(uniqueKeysWithValues: presentation.blocks.map { ($0.id, $0) })
        for match in find.matches {
            #expect(byID[match]?.searchText.localizedCaseInsensitiveContains("budget") == true)
        }
        // With no place to start from, the newest match is the current one.
        #expect(find.current == find.matches.count - 1)

        presentation.findNext()
        try await settled("forward wrap reaches the earliest match across pages") { !presentation.searchingEarlier }
        #expect(presentation.find?.current == 0)
        presentation.findNext()
        #expect(presentation.find?.current == 1)
        presentation.findPrevious()
        #expect(presentation.find?.current == 0)

        presentation.setFindQuery("no such words anywhere", near: nil)
        try await settled("the empty scan finishes") { !presentation.findSearching }
        #expect(presentation.find?.matches.isEmpty == true)
        #expect(presentation.find?.current == nil)

        presentation.endFind()
        #expect(presentation.find == nil)
    }

    @Test func findKeepsTheScrollTargetWhileTheNextQueryIsPending() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("budg", near: nil)
        try await settled("the first passage lands") { presentation.find?.selected != nil }
        let match = try #require(presentation.find?.selected)
        presentation.leftEnd()
        presentation.settled(on: match.anchor)

        for query in ["budge", "budget"] {
            presentation.setFindQuery(query, near: match.anchor)
            #expect(presentation.findPending)
            #expect(presentation.find?.results.isEmpty == true)
            #expect(presentation.find?.selected == nil)
            #expect(presentation.startBlockID == match.anchor)
        }
        try await settled("the refined matches land") { !presentation.findPending }
        #expect(presentation.find?.selected?.anchor == match.anchor)

        presentation.setFindQuery("no such words anywhere", near: match.anchor)
        try await settled("the miss lands") { !presentation.findPending }
        #expect(presentation.startBlockID == match.id.block)
    }

    /// Typing a common word over a dense conversation gives the query back
    /// immediately. The scan and its passages land later.
    @Test func findBindsTheQueryBeforeADenseScanLands() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        presentation.beginFind()

        presentation.setFindQuery("e", near: nil)

        #expect(presentation.find?.query == "e")
        #expect(
            presentation.find?.results.isEmpty == true,
            "setFindQuery returned only after scanning the dense transcript")
        try await settled("the dense scan publishes its matches") {
            presentation.find?.results.count == 7168
        }
    }

    @Test func findBindsTheLatestQueryAndDropsAnEarlierScansMatches() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        #expect(presentation.findPending)
        #expect(presentation.find?.results.isEmpty == true)

        presentation.setFindQuery("no such words", near: nil)
        #expect(presentation.find?.query == "no such words")
        #expect(presentation.findPending)
        try await settled("the latest query settles") {
            presentation.find?.query == "no such words" && !presentation.findPending
                && !presentation.findSearching
        }
        for _ in 0..<20 { await Task.yield() }
        #expect(presentation.find?.query == "no such words")
        #expect(presentation.find?.results.isEmpty == true)
        #expect(presentation.find?.current == nil)
    }

    @Test func endingOrClosingFindDropsAPendingDenseScan() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        #expect(presentation.findPending)
        presentation.endFind()
        #expect(presentation.find == nil)
        #expect(!presentation.findPending)
        for _ in 0..<20 { await Task.yield() }
        #expect(presentation.find == nil)

        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        #expect(presentation.findPending)
        presentation.close()
        #expect(!presentation.findPending)
        for _ in 0..<20 { await Task.yield() }
        #expect(presentation.find?.query == "e")
        #expect(presentation.find?.results.isEmpty == true)
    }

    @Test func findRapidNavigationWhileTheFirstScanRunsLandsOnPublishedMatches() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        presentation.beginFind()
        #expect(!presentation.canNavigateFind)
        presentation.setFindQuery("e", near: nil)
        #expect(presentation.find?.results.isEmpty == true)
        #expect(presentation.canNavigateFind)
        presentation.findPrevious()
        presentation.findPrevious()
        #expect(presentation.findPending)

        try await settled("the scan publishes and both moves land") {
            presentation.find?.results.count == 7168 && !presentation.findPending
                && presentation.find?.current == 7165
        }
        #expect(presentation.find?.current == 7165)
        presentation.setFindQuery("no such words", near: nil)
        try await settled("the local search finishes") { !presentation.findPending }
        #expect(!presentation.canNavigateFind)
    }

    @Test func findKeepsItsMatchesAndFindsAStreamingRowDuringARefresh() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        try await settled("the first dense scan lands") {
            presentation.find?.results.count == 7168 && !presentation.findPending
        }
        let before = try #require(presentation.find?.results)
        let selected = try #require(presentation.find?.selected?.id)

        let item = Kit.item("dense", 64) { item in
            item.type = "userMessage"
            item.text = "streamneedle arrives while Find refreshes"
        }
        scope.thread.receive(Kit.updated([item], [Kit.turn("dense", 65)], length: 100))
        try await settled("the streaming row is arranged") {
            presentation.blocks.contains { $0.searchText.contains("streamneedle") }
        }
        #expect(!presentation.findPending)
        #expect((presentation.find?.results.count ?? 0) >= before.count)
        try await settled("the streaming row is searchable") {
            presentation.find?.results.contains { match in
                presentation.blocks.first { $0.id == match.id.block }?.searchText.contains("streamneedle") == true
            } == true && !presentation.findSearching
        }
        #expect(presentation.find?.selected?.id == selected)
    }

    @Test(arguments: [false, true])
    func findRefreshKeepsAnExplicitResultSelection(_ missingBoardHit: Bool) async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        if missingBoardHit {
            presentation.revealBoardHit(SearchHit(transcriptKey: "missing-item"), query: "e")
            try #require(presentation.boardHitUnavailable)
        } else {
            presentation.beginFind()
            presentation.setFindQuery("e", near: nil)
            presentation.findNext()
        }
        #expect(presentation.findPending)

        let streamed = Kit.item("dense", 64) { item in
            item.type = "userMessage"
            item.text = "floofmark alpha e"
        }
        scope.thread.receive(Kit.updated([streamed], [Kit.turn("dense", 65)], length: 100))
        try await settled("the streaming row is arranged") {
            presentation.blocks.contains { $0.searchText.contains("floofmark alpha") }
        }
        try await settled("the first publication shows the old snapshot's hits") {
            presentation.find?.results.count == 7168
        }
        try #require(presentation.findSearching)
        let results = try #require(presentation.find?.results)
        let chosen = results[500].id
        presentation.selectMatch(chosen)
        #expect(presentation.find?.current == 500)
        try await settled("the refresh settles") {
            !presentation.findSearching && !presentation.findPending
        }
        for _ in 0..<20 { await Task.yield() }
        #expect(presentation.find?.selected?.id == chosen)
    }

    @Test func findNextQueuedBeforeHitsPlaysWhileStreamingAdvancesBlocks() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        presentation.findNext()

        let first = Kit.item("dense", 64) { item in
            item.type = "userMessage"
            item.text = "floofmark alpha e"
        }
        scope.thread.receive(Kit.updated([first], [Kit.turn("dense", 65)], length: 100))
        try await settled("the first streamed row is arranged") {
            presentation.blocks.contains { $0.searchText.contains("floofmark alpha") }
        }
        try await settled("the first publication shows the old snapshot's hits") {
            presentation.find?.results.count == 7168
        }
        let second = Kit.item("dense", 65) { item in
            item.type = "userMessage"
            item.text = "floofmark sigma e"
        }
        scope.thread.receive(Kit.updated([second], [Kit.turn("dense", 66)], length: 100))
        try await settled("the second streamed row is arranged") {
            presentation.blocks.contains { $0.searchText.contains("floofmark sigma") }
        }
        try await settled("the second publication includes the first streamed row") {
            presentation.find?.results.count == 7169
        }
        let selected = try #require(presentation.find?.selected)
        let text = presentation.blocks.first { $0.id == selected.id.block }?.searchText ?? ""
        #expect(text.contains("floofmark alpha"))
        try await settled("the scan settles") {
            !presentation.findSearching && !presentation.findPending
        }
    }

    @Test func findPreviousDuringAPagePrependUsesTheNewOlderMatch() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        try await settled("the dense matches land") {
            presentation.find?.results.count == 7168 && !presentation.findPending
        }
        let first = try #require(presentation.find?.results.first)
        presentation.selectMatch(first.id)
        #expect(presentation.find?.current == 0)

        let older = Kit.turn("older", 1, [Kit.item("older", 0) { item in
            item.type = "userMessage"
            item.text = "floofmark alpha e"
        }])
        let leave = scope.thread.olderPages.activate("reader")
        defer { leave() }
        let request = scope.thread.olderPages.request("reader")
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        wire.reply(frame, Kit.page([older], nextCursor: ""))
        try await request.value
        try await settled("the older page refresh starts") {
            presentation.blocks.contains { $0.turnId == "older" } && presentation.findSearching
        }
        presentation.findPrevious()
        try await settled("the older page refresh settles") {
            !presentation.findSearching && !presentation.findPending
        }
        for _ in 0..<20 { await Task.yield() }
        let selected = try #require(presentation.find?.selected)
        let text = presentation.blocks.first { $0.id == selected.id.block }?.searchText ?? ""
        #expect(text.contains("floofmark alpha"))
    }

    @Test func findNextDuringAStreamedAppendUsesTheNewMatch() async throws {
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        try await settled("the dense matches land") {
            presentation.find?.results.count == 7168 && !presentation.findPending
        }
        #expect(presentation.find?.current == 7167)

        let streamed = Kit.item("dense", 64) { item in
            item.type = "userMessage"
            item.text = "floofmark alpha e"
        }
        scope.thread.receive(Kit.updated([streamed], [Kit.turn("dense", 65)], length: 100))
        try await settled("the streamed row refresh starts") {
            presentation.blocks.contains { $0.searchText.contains("floofmark alpha") }
                && presentation.findSearching
        }
        presentation.findNext()
        try await settled("the streamed row refresh settles") {
            !presentation.findSearching && !presentation.findPending
        }
        for _ in 0..<20 { await Task.yield() }
        let selected = try #require(presentation.find?.selected)
        let text = presentation.blocks.first { $0.id == selected.id.block }?.searchText ?? ""
        #expect(text.contains("floofmark alpha"))
    }

    @Test func findRefreshesWhenATextUpdateGrowsTheSameAssistantParagraph() async throws {
        let message = Kit.item("paragraph", 0) {
            $0.type = "agentMessage"
            $0.text = "alpha"
        }
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("paragraph", 1, [message]), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        try await settled("the alpha paragraph is shown") {
            presentation.blocks.contains { block in
                guard case .prose(let prose) = block.content else { return false }
                return prose.row?.plainText == "alpha"
            }
        }
        let before = try #require(presentation.blocks.first {
            if case .prose = $0.content { return true }
            return false
        })
        presentation.beginFind()
        presentation.setFindQuery("needle", near: nil)
        try await settled("the zero-hit search settles") {
            presentation.find?.query == "needle" && !presentation.findPending
                && !presentation.findSearching
        }
        #expect(presentation.find?.results.isEmpty == true)

        var updated = message
        updated.text = "alpha needle"
        updated.status = "completed"
        updated.version = 2
        scope.thread.receive(Kit.updated(
            [updated], [Kit.turn("paragraph", 2, status: "inProgress")], length: 100))
        try await settled("the appended paragraph is searched") {
            presentation.find?.matches.contains(before.id) == true
        }
        let after = try #require(presentation.blocks.first { $0.id == before.id })
        #expect(after.id == before.id)
        #expect(after.timestamp == before.timestamp)
        #expect(after.searchText == "alpha needle")
    }

    @Test func findKeepsAnEmptyResultPendingWhileSearchingNewRows() async throws {
        let thought = Kit.item("reply", 0) { $0.type = "reasoning"; $0.text = "alpha" }
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("reply", 1, [thought]), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("needle", near: nil)
        try await settled("the first scan completes") { !presentation.findSearching && !presentation.findPending }
        try #require(presentation.find?.results.isEmpty == true)
        let disclosure = try #require(presentation.blocks.first { $0.position == thought.position })

        let message = Kit.item("reply", 1) { $0.type = "userMessage"; $0.text = "needle" }
        scope.thread.receive(Kit.updated([message], [Kit.turn("reply", 2)], length: 100))
        // Opening the thought arranges the new row in this turn, before the scan can publish.
        scope.transcript.project()
        presentation.toggle(disclosure.id)
        try #require(presentation.blocks.contains { $0.searchText.contains("needle") })
        try #require(presentation.findSearching)
        #expect(presentation.findPending)
        try await settled("the matching message lands") { !presentation.findSearching }
        #expect(!presentation.findPending)
        #expect(presentation.find?.results.count == 1)
    }

    @Test func findFindsNeedleStreamingIntoTheSameAssistantParagraph() async throws {
        let message = Kit.item("paragraph", 0) {
            $0.type = "agentMessage"
            $0.text = "alpha"
        }
        let (_, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("paragraph", 1, [message]), olderCursor: "")
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        try await settled("the alpha paragraph is shown") {
            presentation.blocks.contains { block in
                guard case .prose(let prose) = block.content else { return false }
                return prose.row?.plainText == "alpha"
            }
        }
        let before = try #require(presentation.blocks.first {
            if case .prose = $0.content { return true }
            return false
        })
        presentation.beginFind()
        presentation.setFindQuery("needle", near: nil)
        try await settled("the zero-hit search settles") {
            presentation.find?.query == "needle" && !presentation.findPending
                && !presentation.findSearching
        }
        #expect(presentation.find?.results.isEmpty == true)

        var streaming = message
        streaming.text = "alpha needle"
        streaming.status = "inProgress"
        streaming.version = 2
        scope.thread.receive(Kit.updated(
            [streaming], [Kit.turn("paragraph", 2, status: "inProgress")], length: 100))
        try await settled("the streamed paragraph is searched") {
            presentation.find?.matches.contains(before.id) == true
        }
        let after = try #require(presentation.blocks.first { $0.id == before.id })
        #expect(after.searchText == "alpha needle")
    }

    @Test(arguments: [false, true], ["userMessage", "agentMessage"])
    func findEarlierPagingContinuesWhileStreamingAdvancesBlocks(_ streamFirst: Bool, _ type: String) async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        try await settled("the dense matches land") {
            presentation.find?.results.count == 7168 && !presentation.findPending
        }
        let first = try #require(presentation.find?.results.first)
        presentation.selectMatch(first.id)
        #expect(presentation.find?.current == 0)

        presentation.findPrevious()
        #expect(presentation.searchingEarlier)
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        let older = Kit.turn("older", 1, [
            Kit.item("older", 0) {
                $0.type = "userMessage"
                $0.text = "floofmark alpha e"
            },
            Kit.item("older", 1) {
                $0.type = type
                $0.text = "floofmark sigma e"
                if type == "agentMessage" {
                    // Keep the reply parsing past the scan without adding more hits.
                    $0.text += "\n\n" + String(repeating: "- **task** `swift` [ok](#ok)\n", count: 3000)
                }
            },
        ])
        func deliverPage() async throws {
            wire.reply(frame, Kit.page([older], nextCursor: ""))
            try await settled("the older page refresh starts") {
                presentation.blocks.contains { $0.turnId == "older" } && presentation.findSearching
            }
        }
        if !streamFirst { try await deliverPage() }
        let streamedTexts = ["floofmark uno e", "floofmark dos e", "floofmark sol e"]
        for (index, text) in streamedTexts.enumerated() {
            let item = Kit.item("dense", UInt(64 + index)) { item in
                item.type = "userMessage"
                item.text = text
            }
            scope.thread.receive(Kit.updated(
                [item], [Kit.turn("dense", 65 + UInt(index), status: "inProgress")], length: 100))
            try await settled("the streamed row \(index) is arranged") {
                presentation.blocks.contains { $0.searchText.contains(text) }
            }
            let pageDuringScan = streamFirst && index == 0
            if pageDuringScan {
                try #require(presentation.findSearching)
                try await deliverPage()
            }
            let expected = pageDuringScan ? 7169 : 7170 + index
            try await settled("the publication \(index) lands") {
                presentation.find?.results.count == expected
            }
        }
        let selected = try #require(presentation.find?.selected)
        let block = try #require(presentation.blocks.first { $0.id == selected.id.block })
        #expect(!presentation.searchingEarlier)
        #expect(block.turnId == "older")
    }

    @Test func findTwoPreviousTapsDuringARefreshBothLandOnOlderMatches() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(
            latestTurn: Kit.turn("dense", 31, denseFindItems()))
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("e", near: nil)
        try await settled("the dense matches land") {
            presentation.find?.results.count == 7168 && !presentation.findPending
        }
        let first = try #require(presentation.find?.results.first)
        presentation.selectMatch(first.id)
        #expect(presentation.find?.current == 0)

        let streamed = Kit.item("dense", 64) { item in
            item.type = "userMessage"
            item.text = "floofmark uno e"
        }
        scope.thread.receive(Kit.updated(
            [streamed], [Kit.turn("dense", 65, status: "inProgress")], length: 100))
        try await settled("the streamed row refresh starts") {
            presentation.blocks.contains { $0.searchText.contains("floofmark uno") }
                && presentation.findSearching
        }
        presentation.findPrevious()
        presentation.findPrevious()

        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        let older = Kit.turn("older", 1, [
            Kit.item("older", 0) {
                $0.type = "userMessage"
                $0.text = "floofmark alpha e"
            },
            Kit.item("older", 1) {
                $0.type = "userMessage"
                $0.text = "floofmark sigma e"
            },
        ])
        wire.reply(frame, Kit.page([older], nextCursor: ""))
        try await settled("the older page lands") {
            presentation.blocks.contains { $0.turnId == "older" }
                && !presentation.findSearching
        }
        #expect(!presentation.searchingEarlier)
        let selected = try #require(presentation.find?.selected)
        let text = presentation.blocks.first { $0.id == selected.id.block }?.searchText ?? ""
        #expect(text.contains("floofmark alpha"))
    }

    @Test func findDropsItsMatchesWhenTheHistoryIncarnationChanges() async throws {
        let old = Kit.turn("old", 1, [Kit.item("old", 0) {
            $0.type = "userMessage"
            $0.text = "oldtoken stays in the old incarnation"
        }])
        let (wire, hub, handle) = try await indexedSearchConversation(latestTurn: old)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("oldtoken", near: nil)
        #expect(presentation.findPending)

        scope.thread.receive(Kit.updated([], [], incarnation: "inc_b"))
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try frame.params(as: ThreadReadParams.self)
        let fresh = Kit.turn("fresh", 2, [Kit.item("fresh", 1) {
            $0.type = "userMessage"
            $0.text = "fresh words"
        }])
        var read = Kit.read([fresh], incarnation: "inc_b", requestGeneration: params.requestGeneration)
        read.thread.evener.ref = Kit.ref
        wire.reply(frame, read)
        try await settled("the new incarnation is arranged") {
            presentation.blocks.contains { $0.turnId == "fresh" }
        }
        try await settled("the query settles on the new incarnation") {
            presentation.find?.query == "oldtoken" && !presentation.findPending
                && !presentation.findSearching
        }
        for _ in 0..<20 { await Task.yield() }
        #expect(presentation.find?.results.isEmpty == true)
        #expect(presentation.find?.current == nil)

        presentation.setFindQuery("fresh", near: nil)
        try await settled("the new incarnation is searchable") {
            presentation.find?.results.count == 1 && !presentation.findPending
        }
    }

    @Test func findStartsAtTheMatchNearestWhereThePersonIsReading() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("budget", near: nil)
        try await settled("the budget matches land") { (presentation.find?.matches.count ?? 0) > 1 }
        let matches = try #require(presentation.find?.matches)
        try #require(matches.count > 1)

        presentation.setFindQuery("budget", near: matches[0])
        try await settled("the search starts from the chosen match") { presentation.find?.current == 0 }

        #expect(presentation.find?.current == 0)
    }

    @Test func findSelectsAndLandsOnANotificationRowThatHoldsTheFullOutputMatch() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("rotateKeys", near: nil)
        try await settled("the notification match lands") { presentation.find?.selected != nil }

        let match = try #require(presentation.find?.selected)
        let block = try #require(presentation.blocks.first { $0.id == match.id.block })
        guard case .row(let row, _) = block.content, case .notice(let notice) = row.content,
              notice.notifications != nil else {
            Issue.record("Find did not land on a notification row")
            return
        }
        #expect(presentation.find?.results.count == 1)
        #expect(presentation.find?.currentBlockID == block.id)
        let line = match.before + match.matched + match.after
        #expect(line == "internal/signing/keys.go:18:6: func rotateKeys is unused (unused)")

        presentation.selectMatch(match.id)
        #expect(presentation.find?.currentBlockID == block.id)
        #expect(presentation.find?.selected?.id == match.id)
        presentation.settled(on: match.sourceAnchor)
        #expect(scope.transcript.readingBlock == block.id)
        #expect(presentation.startBlockID == match.anchor)
    }

    @Test func findSelectsAndLandsOnTheMatchingRowOfAMultiNotificationSteer() async throws {
        let (harness, hub) = try await AppHarness.exploring(.transcriptRows)
        harness.app.router.open("local:56cebc86a2563f2e8ba968")
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the transcript uses Intent") { presentation.arrangedVerbosity == .intent }
        presentation.beginFind()

        presentation.setFindQuery("xcrun simctl launch", near: nil)
        try await settled("the first notification query lands") { presentation.find?.selected != nil }
        let second = try #require(presentation.find?.selected)
        let block = try #require(presentation.blocks.first { $0.id == second.id.block })
        presentation.setFindQuery("Launch_Tidewater", near: nil)
        try await settled("the notification body match lands") {
            presentation.find?.results.contains { $0.id.block == block.id } == true
        }
        let first = try #require(presentation.find?.results.first { $0.id.block == block.id })
        // Two notifications in one steer hold different Find rows.
        #expect(first.sourceAnchor != second.sourceAnchor)
        #expect((second.before + second.matched + second.after).contains("xcrun simctl launch"))

        presentation.setFindQuery("xcrun simctl launch", near: nil)
        try await settled("the second notification query lands") { presentation.find?.selected != nil }
        let selected = try #require(presentation.find?.selected)
        presentation.selectMatch(selected.id)
        presentation.settled(on: selected.sourceAnchor)
        #expect(scope.transcript.readingBlock == block.id)
        #expect(presentation.startBlockID == selected.anchor)
    }

    @Test func findWaitsForAnOlderCursorBeforeOfferingToSearchEarlier() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("cmd/harbor", near: nil)
        try await settled("the first search finishes") { !presentation.findSearching }
        #expect(!presentation.canSearchEarlier)
        presentation.findPrevious()
        #expect(!presentation.searchingEarlier)
        try await settled("a known cursor enables search") { presentation.canSearchEarlier }
    }

    @Test(arguments: ["userMessage", "agentMessage"], [false, true])
    func findSelectsTheEarlierMatchWithOneDownloadedHit(_ type: String, _ forward: Bool) async throws {
        let (wire, hub, handle) = try await indexedSearchConversation()
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("entry", near: nil)
        try await settled("the downloaded match is selected") { presentation.find?.current == 0 }

        if forward { presentation.findNext() } else { presentation.findPrevious() }
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        let item = Kit.item("older", 0) { $0.type = type }
        wire.reply(frame, Kit.page([Kit.turn("older", 1, [item])]))
        try await settled("both matches land and paging stops") {
            presentation.find?.results.count == 2 && !presentation.searchingEarlier
        }
        let selected = try #require(presentation.find?.selected)
        let block = try #require(presentation.blocks.first { $0.id == selected.id.block })
        #expect(block.turnId == item.turnId)
    }

    @Test func findReadsEarlierPagesAndLandsOnTheMatchingBlock() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        let before = try #require(scope.thread.model?.olderCursor)
        presentation.beginFind()
        presentation.setFindQuery("cmd/harbor", near: nil)
        try await settled("the first search finishes") { !presentation.findSearching }
        #expect(presentation.find?.currentBlockID == nil)
        presentation.findPrevious()
        try await settled("a match is found in older history") {
            !presentation.searchingEarlier && presentation.find?.currentBlockID != nil
        }
        let match = try #require(presentation.find?.currentBlockID)
        #expect(scope.thread.model?.olderCursor != before)
        #expect(presentation.blocks.contains { $0.id == match && $0.searchText.contains("cmd/harbor") })

        let passage = try #require(presentation.find?.selected)
        presentation.leftEnd()
        presentation.settled(on: passage.anchor)
        presentation.endFind()
        #expect(presentation.startBlockID == passage.anchor)
        #expect(scope.transcript.readingBlock == passage.id.block)
    }

    @Test func closingFindKeepsTheSelectedPassageInALongUserMessage() async throws {
        let (harness, scope) = try await longConversation()
        let presentation = scope.presentation
        let needle = "Keep the final paragraph in view"
        let message = String(repeating: "Earlier context for this request.\n\n", count: 80) + needle
        try scope.composer.setText(message)
        try scope.composer.send()
        try await harness.advancing(until: "the recorded user message is arranged") {
            scope.transcript.pending.shown.isEmpty && presentation.blocks.contains { block in
                guard case .row(let row, _) = block.content, case .user = row.content else { return false }
                return block.searchText == message
            }
        }

        presentation.beginFind()
        presentation.setFindQuery(needle, near: nil)
        try await settled("the needle match lands") { presentation.find?.selected != nil }
        let passage = try #require(presentation.find?.selected)
        let block = try #require(presentation.blocks.first { $0.id == passage.id.block })
        #expect(block.searchText == message)
        presentation.leftEnd()
        presentation.settled(on: passage.anchor)
        presentation.endFind()

        #expect(presentation.startBlockID == passage.anchor)
        #expect(presentation.readingPassage == passage)
        #expect(scope.transcript.readingBlock == block.id)
    }

    @Test func indexedSearchFollowsEveryPageToTheExactItemAndHydratesOnlyItsBody() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation()
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let body = Kit.item("target", 2) { $0.text = String(repeating: "A long quoted paragraph. ", count: 30) + "the indexed message" }
        let position = try #require(body.position)
        let match = SearchHit(transcriptKey: body.transcriptKey, position: position,
                              snippet: [SearchSnippetPart(text: "indexed message", match: true)])
        presentation.revealBoardHit(match, query: "indexed message")
        let pageMethod = WireMethod.evenerThreadHistoryTurnsList.name
        for (offset, (cursor, entry)) in [("page-0", UInt(29)), ("page-1", 20), ("page-2", 11), ("page-3", 5)].enumerated() {
            let frame = try #require(await wire.next(pageMethod))
            #expect(try frame.params(as: ThreadTurnsListParams.self).cursor == cursor)
            let decoy = Kit.item("intermediate", entry) { $0.text = "an unrelated indexed message" }
            wire.reply(frame, Kit.page([Kit.turn("intermediate", entry, [decoy])], nextCursor: "page-\(offset + 1)"))
        }
        let frame = try #require(await wire.next(pageMethod))
        #expect(try frame.params(as: ThreadTurnsListParams.self).cursor == "page-4")
        var outline = body
        outline.text = ""
        outline.bodyOmitted = true
        let other = Kit.item("target", 1) { $0.bodyOmitted = true; $0.text = "" }
        wire.reply(frame, Kit.page([Kit.turn("target", 7, [other, outline])], nextCursor: "earlier-than-match"))
        let fetch = try #require(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name))
        #expect(try fetch.params(as: ThreadHistoryItemsFetchParams.self).positions == [position])
        #expect(presentation.boardHitAnchor == nil)
        wire.reply(fetch, ThreadHistoryItemsFetchResponse(
            items: [body], snapshot: SnapshotIdentity(incarnation: "inc_a", length: 100), bootGeneration: "1"))
        try await settled("the indexed message is shown") { presentation.boardHitAnchor != nil }
        let block = try #require(presentation.blocks.first { $0.id == presentation.boardHitAnchor })
        #expect(block.position == position)
        #expect(block.searchText == body.text)
        let passage = try #require(presentation.readingPassage)
        #expect(passage.matched == "indexed message")
        #expect(presentation.startBlockID == passage.anchor)
        #expect(!presentation.isSeekingBoardHit)
        #expect(handle.scope.thread.model?.olderCursor == "earlier-than-match")
    }

    @Test(arguments: [false, true])
    func indexedSearchDoesNotLandOnAnUnverifiedOrCancelledTarget(_ cancelled: Bool) async throws {
        let (wire, hub, handle) = try await indexedSearchConversation()
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let indexed = Kit.item("target", 2)
        let position = try #require(indexed.position)
        presentation.revealBoardHit(SearchHit(transcriptKey: indexed.transcriptKey, position: position), query: "entry")
        let page = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        if cancelled { presentation.cancelBoardHit() }
        let item = cancelled ? indexed : Kit.item("replacement-at-same-position", 2)
        wire.reply(page, Kit.page([Kit.turn(item.turnId, 9, [item])], nextCursor: "earlier-than-match"))
        try await settled("the search demand is released") {
            !presentation.isSeekingBoardHit && !handle.scope.thread.olderPages.state.loading
        }
        #expect(presentation.boardHitAnchor == nil)
        #expect(presentation.boardHitUnavailable == !cancelled)
        #expect(presentation.find?.selected == nil)
        #expect(!handle.scope.thread.olderPages.state.pending)
    }

    @Test func aPositionedHitKeepsAContiguousWindowAndPreservesLiveHistory() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true, turnWindows: true)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        let saved = try #require(presentation.blocks.last(where: isProse))
        presentation.leftEnd()
        presentation.settled(on: saved.id)
        let canonicalAnchor = scope.transcript.readingAnchor
        let body = Kit.item("target", 2)
        let hit = SearchHit(transcriptKey: body.transcriptKey, position: try #require(body.position))
        let query = "entry 2"
        presentation.revealBoardHit(hit, query: query)
        let method = WireMethod.evenerThreadHistoryTurnsList.name
        let positioned = try #require(await wire.next(method))
        let request = try positioned.params(as: ThreadTurnsListParams.self)
        #expect(request.cursor.isEmpty)
        try #require(request.before == hit.position)
        let preceding = Kit.item("preceding", 1)
        wire.reply(positioned, Kit.page([Kit.turn("preceding", 2, [preceding])], nextCursor: "window-older"))
        try await answerIndexedItem(body, on: wire)
        try await settled("the exact positioned result is displayed") { presentation.boardHitAnchor != nil }
        let passage = try #require(presentation.readingPassage)
        #expect(passage.matched == query)
        #expect(presentation.boardHitScrollID == passage.anchor)
        #expect(presentation.showingLocatedHistory)
        #expect(presentation.blocks.contains { $0.position == hit.position })
        #expect(presentation.blocks.contains { $0.position == preceding.position })
        #expect(!presentation.blocks.contains { $0.id == saved.id })
        #expect(scope.transcript.readingAnchor == canonicalAnchor)
        #expect(scope.thread.model?.olderCursor == "page-0")

        presentation.pageLocatedHistory(earlier: true)
        let earlier = try #require(await wire.next(method))
        #expect(try earlier.params(as: ThreadTurnsListParams.self).cursor == "window-older")
        let first = Kit.item("first", 0)
        wire.reply(earlier, Kit.page([Kit.turn("first", 1, [first])]))
        try await settled("the preceding page is visible") { presentation.blocks.contains { $0.position == first.position } }

        let start = try #require(presentation.blocks.first { $0.position == first.position })
        presentation.beginFind()
        presentation.setFindQuery("entry", near: start.id)
        presentation.findNext()
        presentation.findNext()
        try await settled("the indexed window is searched") { !presentation.findSearching && !presentation.findPending }
        #expect(presentation.find?.results.count == 3)
        #expect(presentation.find?.current == 2)
        presentation.endFind()

        presentation.pageLocatedHistory(earlier: false)
        let hint = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let following = Kit.item("target", 4)
        let boundary = Kit.item("target", 6)
        let relayedIncarnation = Data(turnWindowIncarnation.utf8).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
        let wrapped = "window1.\(String(repeating: "A", count: 43)):\(relayedIncarnation)"
        wire.reply(hint, Kit.read([Kit.turn("target", 7, [body, following, boundary])], incarnation: wrapped))
        // The relay's real newer boundary is requested first.
        let unjoined = try #require(await wire.next(method))
        #expect(try unjoined.params(as: ThreadTurnsListParams.self).before == boundary.position)
        let unrelated = Kit.item("gap", 15)
        wire.reply(unjoined, Kit.page([Kit.turn("gap", 16, [unrelated])]))
        let later = try #require(await wire.next(method))
        #expect(try later.params(as: ThreadTurnsListParams.self).before == following.position)
        wire.reply(later, Kit.page([Kit.turn("target", 4, [body])]))
        try await settled("the overlapping continuation is visible") { presentation.blocks.contains { $0.position == following.position } }
        #expect(!presentation.blocks.contains { $0.position == unrelated.position })
        #expect(scope.thread.model?.olderCursor == "page-0")

        presentation.leaveLocatedHistory()
        try await settled("the canonical reader is restored") { presentation.startBlockID == saved.id }
        #expect(scope.transcript.readingAnchor == canonicalAnchor)
        #expect(!presentation.showingLocatedHistory)
        #expect(!presentation.blocks.contains { $0.position == hit.position })
    }

    @Test(arguments: [false, true])
    func anObsoletePositionedResultDoesNotTakeOverTheConversation(_ replace: Bool) async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let target = Kit.item("target", 2)
        let latest = Kit.item("latest", 30)
        let method = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey,
                                              position: try #require(target.position)), query: "entry 2")
        let pending = try #require(await wire.next(method))
        if replace {
            presentation.revealBoardHit(SearchHit(transcriptKey: latest.transcriptKey,
                                                  position: try #require(latest.position)), query: "entry 30")
        } else {
            presentation.cancelBoardHit()
        }
        wire.reply(pending, Kit.page([Kit.turn("target", 4, [target])]))
        try await settled("the conversation resolves the current selection") {
            !presentation.isSeekingBoardHit && (!replace || presentation.boardHitAnchor != nil)
        }
        #expect(!presentation.showingLocatedHistory)
        #expect(!presentation.blocks.contains { $0.position == target.position })
        #expect(presentation.boardHitAnchor == (replace ? presentation.blocks.first(where: { $0.position == latest.position })?.id : nil))
    }

    @Test func aPositionedReadRejectsTheSameItemInAnotherIncarnation() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let target = Kit.item("target", 2)
        let position = try #require(target.position)
        let method = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: position), query: "entry 2")
        let firstProbe = try #require(await wire.next(method))
        wire.reply(firstProbe, Kit.page([]))
        let fetch = try #require(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name))
        wire.reply(fetch, ThreadHistoryItemsFetchResponse(items: [target],
            snapshot: SnapshotIdentity(incarnation: "inc_other", length: 100), bootGeneration: "1"))
        let fallback = try #require(await wire.next(method))
        #expect(!presentation.showingLocatedHistory)
        #expect(try fallback.params(as: ThreadTurnsListParams.self).cursor == "page-0")
        wire.reply(fallback, Kit.page([]))
        try await settled("the other incarnation is unavailable") { presentation.boardHitUnavailable }
        #expect(!presentation.showingLocatedHistory)
    }

    @Test func aWarmRefreshReissuesThePositionProbeForTheNewRead() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        let target = Kit.item("target", 2)
        let position = try #require(target.position)
        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: position), query: "entry 2")
        let obsolete = try #require(await wire.next(pages))

        scope.thread.requestRead()
        let refresh = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try refresh.params(as: ThreadReadParams.self)
        var latest = Kit.read([Kit.turn("latest", 31, [Kit.item("latest", 30)])],
                              requestGeneration: params.requestGeneration, olderCursor: "page-0")
        latest.thread.evener.capabilities.pageBefore = true
        wire.reply(refresh, latest)
        try await settled("the live refresh is applied") { !scope.thread.isReading }
        wire.reply(obsolete, Kit.page([Kit.turn("target", 4, [target])]))

        let current = try #require(await wire.next(pages))
        let request = try current.params(as: ThreadTurnsListParams.self)
        #expect(request.cursor.isEmpty)
        #expect(request.before == position)
        #expect(!presentation.showingLocatedHistory)
        wire.reply(current, Kit.page([]))
        try await answerIndexedItem(target, on: wire)
        try await settled("the current positioned read is displayed") { presentation.boardHitAnchor != nil }
        #expect(presentation.showingLocatedHistory)
    }

    @Test(arguments: [false, true])
    func followingHistoryUsesTurnHintsOnlyToReadAnOverlappingItemPage(_ outlineUnsupported: Bool) async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true, turnWindows: true)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let target = Kit.item("target", 2)
        let next = Kit.item("following", 7)
        let boundary = Kit.item("following", 10)
        let position = try #require(target.position)
        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: position), query: "entry 2")
        wire.reply(await wire.next(pages), Kit.page([]))
        // Old peers expose a named turn even when the separate item RPC is absent.
        let fetch = try #require(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name))
        if outlineUnsupported {
            let id = try #require(fetch.id)
            wire.socket?.deliver(#"{"id":\#(id),"error":{"code":-32602,"message":"unsupported","data":{"evenerErrorInfo":"\#(ErrorInfo.outlineUnsupported.rawValue)"}}}"#)
        } else {
            wire.fail(fetch, code: -32601)
        }
        let targetTurn = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        #expect(try targetTurn.params(as: ThreadReadParams.self).turnWindow?.turn == target.turnId)
        wire.reply(targetTurn, Kit.read([Kit.turn("target", 3, [target])], incarnation: turnWindowIncarnation))
        try await settled("the historical reader is ready") { presentation.boardHitAnchor != nil }
        presentation.pageLocatedHistory(earlier: false)
        let hints = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        #expect(try hints.params(as: ThreadReadParams.self).turnWindow?.since == target.turnId)
        let response = Kit.read([Kit.turn("following", 11, [next, boundary])], incarnation: turnWindowIncarnation)
        #expect(response.window == nil)
        wire.reply(hints, response)

        let following = try #require(await wire.next(pages))
        #expect(try following.params(as: ThreadTurnsListParams.self).before == boundary.position)
        #expect(!presentation.blocks.contains { $0.position == next.position })
        wire.reply(following, Kit.page([Kit.turn("target", 3, [target]), Kit.turn("following", 11, [next])]))
        try await settled("the overlapping page extends the reader") { presentation.blocks.contains { $0.position == next.position } }
        #expect(presentation.blocks.contains { $0.position == boundary.position })
    }

    /// Find opens a folded warning with no place in a turn when the words it
    /// hides match, and folds it again when Find ends.
    @Test func findOpensAWarningWithNoPlaceToTheWordsItHides() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation()
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        wire.notify(.warning, WarningParams(threadId: Kit.threadId, ref: Kit.ref, message: "The disk is nearly full",
                                            title: "Low disk space", hint: "Free space on the host"))
        func warning() -> (id: String, isOpen: Bool)? {
            for block in presentation.blocks {
                if case .warning(_, let isOpen) = block.content { return (block.id, isOpen) }
            }
            return nil
        }
        try await settled("the warning is arranged") { warning() != nil }
        #expect(warning()?.isOpen == false)

        presentation.beginFind()
        presentation.setFindQuery("free space", near: nil)
        let id = try #require(warning()?.id)
        try await settled("the warning match lands") { presentation.find?.matches.contains(id) == true }
        #expect(warning()?.isOpen == true)
        #expect(presentation.find?.matches.contains(id) == true)

        presentation.endFind()
        #expect(warning()?.isOpen == false)
    }

    /// A located window paged later to the conversation's end shows its
    /// failed latest turn as the failure Retry acts on, on its card.
    @Test(arguments: [TranscriptVerbosity.chat, .tools])
    func aLocatedWindowAtTheEndKeepsTheRetryableFailure(_ level: TranscriptVerbosity) async throws {
        let latest = Kit.item("latest", 30)
        var failed = Kit.turn("latest", 31, [latest], status: "failed")
        failed.error = TurnError(message: "model call failed")
        let (wire, hub, handle) = try await indexedSearchConversation(
            positioned: true, turnWindows: true, latestTurn: failed)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }
        func retryable() -> [TranscriptBlock] { presentation.blocks.filter(\.isRetryableFailure) }
        try #require(retryable().count == 1, "the live transcript offers no Retry")

        let target = Kit.item("target", 2)
        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: try #require(target.position)),
                                    query: "entry 2")
        wire.reply(await wire.next(pages), Kit.page([]))
        wire.fail(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name), code: -32601)
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name),
                   Kit.read([Kit.turn("target", 3, [target])], incarnation: turnWindowIncarnation))
        try await settled("the located window is open") { presentation.boardHitAnchor != nil }
        #expect(presentation.showingLocatedHistory)
        #expect(retryable().isEmpty)

        presentation.pageLocatedHistory(earlier: false)
        let middle = Kit.item("latest", 20)
        var reaching = Kit.turn("latest", 31, [middle, latest], status: "failed")
        reaching.error = failed.error
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name),
                   Kit.read([reaching], incarnation: turnWindowIncarnation))
        var head = reaching
        head.items = [middle]
        wire.reply(await wire.next(pages), Kit.page([Kit.turn("target", 3, [target]), head]))
        try await settled("the window reaches the end") {
            presentation.blocks.contains { $0.position == latest.position } && !presentation.locatedHistoryHasLater
        }
        #expect(presentation.showingLocatedHistory)
        #expect(retryable().count == 1)
        #expect(retryable().first?.turnId == failed.id)
    }

    /// At Chat, Find hides the failed turn's Retry with the composer, and
    /// closing Find brings it back. At every other level the card keeps it
    /// while Find is open.
    @Test(arguments: [TranscriptVerbosity.chat, .intent])
    func findHidesTheFailedTurnsRetryOnlyAtChat(_ level: TranscriptVerbosity) async throws {
        let latest = Kit.item("latest", 30)
        var failed = Kit.turn("latest", 31, [latest], status: "failed")
        failed.error = TurnError(message: "model call failed")
        let (_, hub, handle) = try await indexedSearchConversation(
            positioned: true, turnWindows: true, latestTurn: failed)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }
        try #require(presentation.blocks.contains { $0.isRetryableFailure }, "the live transcript holds no card")
        #expect(handle.scope.failedTurnOffersRetry)

        presentation.beginFind()
        #expect(handle.scope.failedTurnOffersRetry == (level != .chat))

        presentation.endFind()
        #expect(handle.scope.failedTurnOffersRetry)
    }

    /// A located window whose hit lies partway through the failed latest
    /// turn shows that turn's failure on its card. At Chat the card offers
    /// Retry only with the composer on screen, so not in the window, even
    /// paged to the live end, and again once located history is left. At
    /// every other level the card offers it throughout.
    @Test(arguments: [TranscriptVerbosity.chat, .tools])
    func aLocatedWindowInsideTheFailedTurnOffersRetryAtChatOnlyWithTheComposer(
        _ level: TranscriptVerbosity
    ) async throws {
        let middle = Kit.item("latest", 20)
        let latest = Kit.item("latest", 30)
        var failed = Kit.turn("latest", 31, [middle, latest], status: "failed")
        failed.error = TurnError(message: "model call failed")
        // The live read holds only the failed turn's tail, so the hit in its
        // middle opens in a located window.
        var tail = failed
        tail.items = [latest]
        tail.hasEarlierItems = true
        let (wire, hub, handle) = try await indexedSearchConversation(
            positioned: true, turnWindows: true, latestTurn: tail)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }
        func cards() -> [TranscriptBlock] { presentation.blocks.filter(\.isRetryableFailure) }
        try #require(cards().count == 1, "the live transcript holds no card")
        #expect(handle.scope.failedTurnOffersRetry)

        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        presentation.revealBoardHit(SearchHit(transcriptKey: middle.transcriptKey, position: try #require(middle.position)),
                                    query: "entry 20")
        wire.reply(await wire.next(pages), Kit.page([]))
        wire.fail(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name), code: -32601)
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name),
                   Kit.read([failed], incarnation: turnWindowIncarnation))
        try await settled("the located window is open") { presentation.boardHitAnchor != nil }
        #expect(presentation.showingLocatedHistory && presentation.locatedHistoryHasLater)
        #expect(cards().map(\.turnId) == [failed.id])
        #expect(handle.scope.failedTurnOffersRetry == (level != .chat))

        presentation.pageLocatedHistory(earlier: false)
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name),
                   Kit.read([failed], incarnation: turnWindowIncarnation))
        var head = failed
        head.items = [middle]
        wire.reply(await wire.next(pages), Kit.page([head]))
        try await settled("the window reaches the end") {
            presentation.blocks.contains { $0.position == latest.position } && !presentation.locatedHistoryHasLater
        }
        #expect(presentation.showingLocatedHistory)
        #expect(cards().map(\.turnId) == [failed.id])
        #expect(handle.scope.failedTurnOffersRetry == (level != .chat))

        presentation.leaveLocatedHistory()
        #expect(!presentation.showingLocatedHistory)
        #expect(cards().map(\.turnId) == [failed.id])
        #expect(handle.scope.failedTurnOffersRetry)
    }

    /// At Chat the failed turn's card offers no Retry while the conversation
    /// waits on its own approval, as the composer is away; at every other
    /// level it keeps it.
    @Test(arguments: [TranscriptVerbosity.chat, .intent])
    func anApprovalWaitingHidesTheFailedTurnsRetryOnlyAtChat(_ level: TranscriptVerbosity) async throws {
        var failed = Kit.turn("latest", 31, [Kit.item("latest", 30)], status: "failed")
        failed.error = TurnError(message: "model call failed")
        let (wire, hub, handle) = try await indexedSearchConversation(latestTurn: failed)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the requested level") { scope.presentation.arrangedVerbosity == level }
        try #require(scope.presentation.blocks.contains { $0.isRetryableFailure }, "the live transcript holds no card")
        #expect(scope.failedTurnOffersRetry)

        var approval = SandboxEscalationRequested()
        approval.threadId = Kit.threadId
        approval.ref = Kit.ref
        approval.escalationId = "approval"
        approval.tool = "exec"
        approval.command = "cat /outside"
        wire.notify(.evenerSandboxEscalationRequested, approval)
        try await settled("the approval waits") { scope.awaitsQuestionOrApproval }
        #expect(scope.presentation.blocks.contains { $0.isRetryableFailure })
        #expect(scope.failedTurnOffersRetry == (level != .chat))
    }

    private func unreadActionGroups() async throws -> (HubScope, SessionScope, TranscriptBlock, TranscriptBlock) {
        let wire = try BoardHarness()
        let storage = InMemoryPersistence()
        let hubID = wire.session.hub.id.uuidString.lowercased()
        struct Seen: Encodable { var seenTurnId: String }
        try storage.save(Seen(seenTurnId: "turn-1"), forKey: "reading.\(hubID).\(Kit.ref)")
        let hub = HubScope(
            hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
            settings: AppSettings(persistence: storage),
            conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        hub.show(Kit.ref)
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation

        let calls = (0..<14).map { ordinal -> ThreadItem in
            let turnId = ordinal < 6 ? "turn-1" : ordinal < 11 ? "turn-2" : "turn-3"
            return Kit.item(turnId, UInt(ordinal)) {
                $0.type = "commandExecution"
                $0.toolName = "read_file"
                $0.callId = "call-\(ordinal)"
                if ordinal == 11 { $0.output = "far side needle" }
            }
        }
        let turns = [
            Kit.turn("turn-1", 6, Array(calls[0..<6])),
            Kit.turn("turn-2", 11, Array(calls[6..<11])),
            Kit.turn("turn-3", 14, Array(calls[11..<14])),
        ]
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try frame.params(as: ThreadReadParams.self)
        wire.reply(frame, Kit.read(turns, requestGeneration: params.requestGeneration))
        try await settled("the conversation is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.chat)
        try await settled("the conversation groups actions") { presentation.arrangedVerbosity == .chat }

        let groups = presentation.blocks.filter { block in
            if case .actionGroup = block.content { true } else { false }
        }
        // The divider separates the first turn from the two unread turns.
        #expect(groups.map(\.turnId) == ["turn-1", "turn-2"])
        return (hub, scope, try #require(groups.first), try #require(groups.last))
    }

    @Test func aNewCallInsideTheLastClosedGroupCountsAsNewBelow() async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        presentation.leftEnd()
        presentation.settled(on: near.id)
        #expect(!presentation.hasNewBelow)

        let call = Kit.item("turn-3", 14) {
            $0.type = "commandExecution"
            $0.toolName = "read_file"
            $0.callId = "call-14"
        }
        scope.thread.receive(Kit.updated([call], [Kit.turn("turn-3", 15)]))
        try await settled("the last group gains the call") {
            presentation.blocks.last?.content == .actionGroup(ActionTally(count: 9, failed: 0, isRunning: false), isOpen: false)
        }
        #expect(presentation.blocks.last?.id == far.id)
        #expect(presentation.hasNewBelow)
        presentation.reachedEnd()
        #expect(!presentation.hasNewBelow)
    }

    @Test func findOpensTheUnreadActionGroupThatHoldsTheMatch() async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation

        func group(_ id: String) -> (count: Int, isOpen: Bool)? {
            guard let block = presentation.blocks.first(where: { $0.id == id }),
                case .actionGroup(let tally, let isOpen) = block.content
            else { return nil }
            return (tally.count, isOpen)
        }
        #expect(group(near.id)?.count == 6)
        #expect(group(far.id)?.count == 8)
        #expect(presentation.blocks.contains { block in
            if case .seenDivider = block.content { true } else { false }
        })

        presentation.beginFind()
        presentation.setFindQuery("far side needle", near: nil)
        try await settled("the group match lands") {
            presentation.find?.matches.contains { match in
                presentation.blocks.first { $0.id == match }?.memberOf == far.id
            } == true
        }

        #expect(group(far.id)?.isOpen == true)
        #expect(group(near.id)?.isOpen == false)
        #expect(presentation.find?.matches.contains { match in
            presentation.blocks.first { $0.id == match }?.memberOf == far.id
        } == true)
        presentation.endFind()
    }

    @Test func aPlaceOnAGroupStaysThereWhenTheDividerMoves() async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        presentation.leftEnd()
        presentation.settled(on: far.id)
        #expect(presentation.startBlockID == far.id)
        #expect(scope.transcript.readingAnchor == far.rowKey)

        // The person leaves and comes back to a conversation that stays open,
        // as a background and foreground do. The turns they have now seen move
        // the unread boundary past the far group, joining the two groups.
        scope.transcript.leftFront()
        scope.transcript.cameToFront(openAtUnread: false)
        try await settled("the divider is gone and the groups have joined") {
            presentation.isReady && presentation.blocks.count == 1
        }
        #expect(presentation.blocks.first?.id == near.id)
        #expect(presentation.startBlockID == near.id)
        #expect(!presentation.hasNewBelow)
    }

    @Test func aSavedTimeAnchorOpensAtTheGroupHoldingItsTurn() async throws {
        let (hub, scope, _, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        scope.transcript.setReadingPlace(row: "time:turn-3", block: "time:turn-3")
        #expect(scope.presentation.startBlockID == far.id)

        scope.thread.receive(Kit.updated([Kit.item("turn-3", 14)], [Kit.turn("turn-3", 15)]))
        try await settled("the turn ends in a reply") { scope.presentation.blocks.contains(where: isProse) }
        #expect(scope.presentation.startBlockID == far.id)

        hub.transcriptDisplay.setLocal(.tools)
        try await settled("Tools shows individual actions") { scope.presentation.arrangedVerbosity == .tools }
        let step = try #require(scope.presentation.blocks.first { $0.turnId == "turn-3" && $0.memberOf == far.id })
        #expect(scope.presentation.startBlockID == step.id)
    }

    @Test(arguments: ["older", "latest"])
    func loadingOlderActionsKeepsTheGroupFolded(olderTurnID: String) async throws {
        func actionTurn(_ id: String, _ ordinal: UInt) -> Turn {
            let call = Kit.item(id, ordinal) {
                $0.type = "commandExecution"
                $0.toolName = "read_file"
                $0.callId = "call-\(ordinal)"
            }
            return Kit.turn(id, ordinal + 1, [call])
        }
        let (wire, hub, handle) = try await indexedSearchConversation(latestTurn: actionTurn("latest", 30))
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("Tools shows individual actions") { presentation.arrangedVerbosity == .tools }
        let group = try #require(presentation.blocks.first)
        presentation.toggle(group.id)
        try #require(presentation.blocks.map(\.id) == [group.id])

        let pages = handle.scope.thread.olderPages
        let leave = pages.activate("reader")
        defer { leave() }
        pages.request("reader")
        let page = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        wire.reply(page, Kit.page([actionTurn(olderTurnID, 15)]))
        try await settled("the older action leads the group") { presentation.blocks.first?.position?.entry == 16 }
        let joined = try #require(presentation.blocks.first)
        #expect(joined.content == .actionGroup(ActionTally(count: 2, failed: 0, isRunning: false), isOpen: false))
        #expect(presentation.blocks.map(\.id) == [joined.id])

        presentation.toggle(joined.id)
        let actions = presentation.blocks.filter { $0.memberOf == joined.id }
        #expect(actions.map(\.turnId) == [olderTurnID, "latest"])
        #expect(actions.map(\.position?.entry) == [16, 31])
        presentation.toggle(joined.id)
        #expect(presentation.blocks.map(\.id) == [joined.id])
    }

    @Test func aFoldSavedBeforeUnreadWorkDoesNotHideTheStepBeingRead() async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("Tools shows individual actions") { scope.presentation.arrangedVerbosity == .tools }
        scope.transcript.folds = .init(phoneLevelChanges: scope.transcript.phoneLevelChanges, opened: [near.id: false])
        let presentation = TranscriptPresentation(transcript: scope.transcript, thread: scope.thread)
        #expect(!presentation.blocks.contains { $0.memberOf == near.id })
        let step = try #require(presentation.blocks.last { $0.memberOf == far.id })
        presentation.leftEnd()
        presentation.settled(on: step.id)
        scope.transcript.leftFront()
        scope.transcript.cameToFront(openAtUnread: false)
        try await settled("the groups join") { !presentation.blocks.contains { $0.id == far.id } }
        #expect(presentation.blocks.contains { $0.id == step.id && $0.memberOf == near.id })
        #expect(presentation.startBlockID == step.id)
    }

    @Test(arguments: [true, false], [true, false])
    func anOpenActionStaysVisibleWhenTheDividerMoves(openByDefault: Bool, toggleFar: Bool) async throws {
        try await checkActionAfterDividerMoves(openByDefault: openByDefault, toggleFar: toggleFar, inFind: false)
    }

    @Test func closingAGroupInFindKeepsTheOtherOpenWhenTheDividerMoves() async throws {
        try await checkActionAfterDividerMoves(openByDefault: true, toggleFar: false, inFind: true)
    }

    private func checkActionAfterDividerMoves(openByDefault: Bool, toggleFar: Bool, inFind: Bool) async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        if openByDefault {
            hub.transcriptDisplay.setLocal(.tools)
            try await settled("Tools shows individual actions") { presentation.arrangedVerbosity == .tools }
        }
        if inFind { presentation.beginFind() }
        presentation.toggle(toggleFar ? far.id : near.id)
        if inFind { presentation.endFind() }
        let reading = openByDefault == toggleFar ? near : far
        let action = try #require(presentation.blocks.last { $0.memberOf == reading.id })
        presentation.leftEnd()
        presentation.settled(on: action.id)

        scope.transcript.leftFront()
        scope.transcript.cameToFront(openAtUnread: false)
        try await settled("the divider is gone") {
            presentation.isReady && !presentation.blocks.contains { $0.id == far.id }
        }
        #expect(presentation.blocks.contains { $0.id == action.id && $0.memberOf == near.id })
        #expect(presentation.startBlockID == action.id)

        presentation.toggle(near.id)
        #expect(presentation.blocks.map(\.id) == [near.id])
        #expect(scope.transcript.folds?.opened[far.id] == false)
        presentation.toggle(near.id)
        #expect(scope.transcript.folds?.opened[far.id] == true)
    }

    @Test func closingAGroupDuringFindDoesNotSaveAnAutomaticReveal() async throws {
        let (hub, scope, near, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("Tools shows individual actions") { presentation.arrangedVerbosity == .tools }
        presentation.toggle(far.id)
        presentation.beginFind()
        presentation.setFindQuery("far side needle", near: nil)
        #expect(presentation.blocks.contains { $0.memberOf == far.id })
        presentation.toggle(near.id)
        presentation.endFind()
        #expect(!presentation.blocks.contains { $0.memberOf == far.id })
    }

    @Test(arguments: [true, false])
    func aSavedActionOpensAtItsGroupAcrossTurns(reading: Bool) async throws {
        let (hub, scope, _, far) = try await unreadActionGroups()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("Tools shows individual actions") { presentation.arrangedVerbosity == .tools }
        let action = try #require(presentation.blocks.first { $0.turnId == "turn-3" && $0.memberOf == far.id })
        if reading {
            presentation.leftEnd()
            presentation.settled(on: action.id)
            #expect(presentation.startBlockID == action.id)
        }
        hub.transcriptDisplay.setLocal(.chat)
        try await settled("Chat folds the actions") { presentation.arrangedVerbosity == .chat }
        #expect(!presentation.blocks.contains { $0.id == action.id })
        if !reading { scope.transcript.setReadingPlace(row: action.rowKey, block: action.id) }
        #expect(presentation.startBlockID == far.id)
    }

    private func answerIndexedItem(_ item: ThreadItem, on wire: BoardHarness) async throws {
        let fetch = try #require(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name))
        #expect(try fetch.params(as: ThreadHistoryItemsFetchParams.self).positions == [try #require(item.position)])
        wire.reply(fetch, ThreadHistoryItemsFetchResponse(items: [item],
            snapshot: SnapshotIdentity(incarnation: "inc_a", length: 100), bootGeneration: "1"))
    }

    private var turnWindowIncarnation: String {
        "window1.\(String(repeating: "A", count: 43)):aW5jX2E"
    }

    @Test func laterExtendsAStoppedSessionsSavedHistoryWithoutTheWindowFlag() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true, saved: true)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let target = Kit.item("target", 2)
        let newer = Kit.item("target", 7) { $0.text = "Start of reply. End of recorded reply." }
        var preview = newer
        preview.text = "Start of reply."
        preview.truncated = true
        let boot = BootGeneration.daemonless
        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        let reads = WireMethod.evenerThreadHistoryRead.name
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: try #require(target.position)),
                                    query: "entry 2")
        wire.reply(await wire.next(pages), Kit.page([], bootGeneration: boot))
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name),
                   ThreadHistoryItemsFetchResponse(items: [target],
                    snapshot: SnapshotIdentity(incarnation: "inc_a", length: 100), bootGeneration: boot))
        try await settled("the indexed message is open") { presentation.boardHitAnchor != nil }
        try #require(presentation.locatedHistoryHasLater)
        presentation.pageLocatedHistory(earlier: false)

        let sent = await wire.sentBeforeProbe()
        try #require(sent.contains { $0.method == reads })
        let hints = try #require(await wire.next(reads))
        #expect(try hints.params(as: ThreadReadParams.self).turnWindow?.turn == target.turnId)
        wire.reply(hints, Kit.read([Kit.turn("target", 8, [target, preview])],
                                   bootGeneration: boot, incarnation: turnWindowIncarnation))
        let page = try #require(await wire.next(pages))
        #expect(try page.params(as: ThreadTurnsListParams.self).before == newer.position)
        let bodyMethod = WireMethod.evenerThreadHistoryItemsFetch.name
        wire.reply(page, Kit.page([Kit.turn("target", 3, [target])], bootGeneration: boot))
        // The client asks for the complete boundary.
        let body = try #require(await wire.next(bodyMethod))
        #expect(!presentation.blocks.contains { $0.position == newer.position })
        #expect(try body.params(as: ThreadHistoryItemsFetchParams.self).positions == [try #require(newer.position)])
        wire.reply(body, ThreadHistoryItemsFetchResponse(items: [newer],
                   snapshot: SnapshotIdentity(incarnation: "inc_a", length: 100), bootGeneration: boot))
        try await settled("the complete newer message is displayed") {
            presentation.blocks.contains { $0.position == newer.position && $0.searchText.contains("End of recorded reply.") }
        }
        #expect(!presentation.locatedHistoryFailed)
    }

    @Test func aTruncatedIndexedTurnFallsBackToOrdinaryHistoryWhenItemFetchIsUnavailable() async throws {
        let (wire, hub, handle) = try await indexedSearchConversation(positioned: true, turnWindows: true)
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let target = Kit.item("target", 2) { $0.text = "Opening statement. The indexed phrase." }
        var preview = target
        preview.text = "Opening statement."
        preview.truncated = true
        let pages = WireMethod.evenerThreadHistoryTurnsList.name
        let position = try #require(target.position)
        presentation.revealBoardHit(SearchHit(transcriptKey: target.transcriptKey, position: position), query: "indexed phrase")
        wire.reply(await wire.next(pages), Kit.page([]))
        wire.fail(await wire.next(WireMethod.evenerThreadHistoryItemsFetch.name), code: -32601)
        wire.reply(await wire.next(WireMethod.evenerThreadHistoryRead.name),
                   Kit.read([Kit.turn("target", 3, [preview])], incarnation: turnWindowIncarnation))

        // The client asks for the ordinary older page.
        let older = try #require(await wire.next(pages))
        #expect(try older.params(as: ThreadTurnsListParams.self).cursor == "page-0")
        #expect(presentation.boardHitAnchor == nil)
        wire.reply(older, Kit.page([Kit.turn("target", 3, [target])]))
        try await settled("the full indexed message is shown") {
            presentation.boardHitAnchor != nil
                && presentation.blocks.contains { $0.position == position && $0.searchText.contains("The indexed phrase.") }
        }
        #expect(!presentation.showingLocatedHistory)
    }

    /// A row that goes to an agent never opens, so what it says of a message
    /// is read while the row is in view. A folded step shows nothing of its
    /// body, and one that failed is a step.
    @Test func aRowThatGoesToAnAgentAsksForTheBodyItsOutlineLeftOut() async throws {
        func call(_ tool: String, _ ordinal: UInt, status: String = "completed") -> ThreadItem {
            Kit.item("latest", ordinal) {
                $0.type = "commandExecution"
                $0.text = ""
                $0.toolName = tool
                $0.callId = "call_\(ordinal)"
                $0.status = status
                $0.bodyOmitted = true
                if AgentLink.covers(tool) {
                    $0.outlineMeta = ThreadItemOutlineMeta(delegate: OutlineDelegateMeta(
                        delegateId: "dlg_02wMz5TxvSettleRace001", transcriptRef: "local:02wMz5TxvChildSession1"))
                }
            }
        }
        let calls = [call("delegate", 1), call("delegate_send", 3), call("shell", 5), call("delegate_send", 7, status: "failed")]
        let (_, hub, handle) = try await indexedSearchConversation(ref: "local:parent", latestTurn: Kit.turn("latest", 31, [
            calls[0], Kit.item("latest", 2), calls[1], Kit.item("latest", 4), calls[2], Kit.item("latest", 6), calls[3],
            Kit.item("latest", 8),
        ]))
        defer { handle.release(); hub.shutDown() }
        let presentation = handle.scope.presentation
        let folded = presentation.blocks.filter { $0.callDetailsOpen == false }
        try #require(folded.compactMap(\.position) == calls.compactMap(\.position))
        let asked = presentation.visibleDemand(for: folded.map(\.id)).map(\.position)
        #expect(asked == calls.prefix(2).compactMap(\.position))
    }

    private func indexedSearchConversation(
        ref: String = Kit.ref, positioned: Bool = false, turnWindows: Bool = false, saved: Bool = false,
        latestTurn: Turn = Kit.turn("latest", 31, [Kit.item("latest", 30)]),
        olderCursor: String = "page-0"
    ) async throws -> (BoardHarness, HubScope, SessionScopeHandle) {
        let wire = try BoardHarness()
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try frame.params(as: ThreadReadParams.self)
        var read = Kit.read([latestTurn], requestGeneration: params.requestGeneration, olderCursor: olderCursor)
        read.thread.evener.ref = ref
        read.thread.evener.capabilities.pageBefore = positioned
        read.thread.evener.capabilities.windowRead = turnWindows
        if saved {
            read.bootGeneration = BootGeneration.daemonless
            read.servedFrom = ThreadWireValues.ServedFrom.savedIndex
        }
        wire.reply(frame, read)
        try await settled("the latest history is arranged") { handle.scope.presentation.isReady }
        return (wire, hub, handle)
    }

    @Test(arguments: [false, true])
    func aDisconnectedFindWrapsDownloadedMatchesAndReleasesOnlyItsOwnPage(_ anotherReader: Bool) async throws {
        let latest = Kit.turn("latest", 9, [Kit.item("latest", 5), Kit.item("latest", 8)])
        let wire = try BoardHarness(connectionClock: ManualClock())
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(Kit.ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        let presentation = scope.presentation
        func answerLatest() async throws {
            let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
            let params = try frame.params(as: ThreadReadParams.self)
            wire.reply(frame, Kit.read([latest], requestGeneration: params.requestGeneration, olderCursor: "previous"))
        }
        try await answerLatest()
        try await settled("two downloaded items are ready") { presentation.isReady }
        presentation.beginFind()
        presentation.setFindQuery("entry", near: nil)
        try await settled("the downloaded matches land") { presentation.find?.results.count == 2 }
        try #require(presentation.find?.results.count == 2)
        let pages = scope.thread.olderPages
        let leave = pages.activate("reader")
        defer { leave() }
        presentation.findNext()
        let pageMethod = WireMethod.evenerThreadHistoryTurnsList.name
        _ = try #require(await wire.next(pageMethod))
        if anotherReader { pages.request("reader") }
        await wire.drop()
        try await settled("the disconnected search returns to its downloaded matches") {
            !presentation.searchingEarlier && !pages.state.loading
        }
        #expect(pages.state.pending == anotherReader)
        #expect(presentation.earlierSearchIncomplete)
        #expect(!presentation.canSearchEarlier)
        #expect(presentation.find?.current == 0)
        presentation.findPrevious()
        #expect(presentation.find?.current == 1)
        presentation.findNext()
        #expect(presentation.find?.current == 0)
        presentation.setFindQuery("undownloaded phrase", near: nil)
        try await settled("the undownloaded phrase finishes") {
            presentation.find?.query == "undownloaded phrase" && !presentation.findSearching
        }
        presentation.searchEntireConversation()
        #expect(presentation.find?.current == nil)
        #expect(presentation.earlierSearchIncomplete)
        #expect(!presentation.searchingEarlier)
        #expect(pages.state.pending == anotherReader)

        presentation.setFindQuery("entry", near: nil)
        try await settled("the entry matches return") { presentation.find?.results.count == 2 }
        try await wire.connect()
        try await answerLatest()
        try await settled("whole conversation search is available again") { presentation.canSearchEarlier && !scope.thread.isReading }
        presentation.setFindQuery("entr", near: nil)
        presentation.findPrevious()
        presentation.searchEntireConversation()
        presentation.stopSearchingEarlier()
        try await settled("the local scan finishes after the results sheet closes") { !presentation.findSearching }
        #expect(presentation.find?.current == 0)
        #expect(!pages.state.loading)
        #expect(pages.state.pending == anotherReader)
        let searchingAfterDismissal = presentation.searchingEarlier
        try #require(!searchingAfterDismissal)

        presentation.setFindQuery("entry", near: nil)
        presentation.findPrevious()
        presentation.searchEntireConversation()
        try await settled("the local scan finishes with results open") { !presentation.findSearching }
        try #require(presentation.searchingEarlier)
        wire.clock.advance(by: .seconds(30))
        let page = try #require(await wire.next(pageMethod))
        wire.reply(page, Kit.page([Kit.turn("older", 3, [Kit.item("older", 1)])]))
        try await settled("the online search includes the earlier item") {
            !presentation.searchingEarlier && presentation.find?.results.count == 3
        }
        #expect(!presentation.earlierSearchIncomplete)
        #expect(!pages.state.pending)
    }

    @Test func findRevealsTheThoughtThatMatchedAndRestoresItsFold() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        let thought = try #require(presentation.blocks.first {
            if case .row(let row, false) = $0.content, case .activity(let activity) = row.content {
                return activity.family == .reasoning && activity.thought?.isEmpty == false
            }
            return false
        })
        guard case .row(let row, _) = thought.content, case .activity(let activity) = row.content else { return }
        let needle = try #require(activity.thought)
        presentation.beginFind()
        presentation.setFindQuery(needle, near: thought.id)
        try await settled("the thought is the current match") { presentation.find?.currentBlockID == thought.id }
        #expect(presentation.find?.currentBlockID == thought.id)
        #expect(presentation.blocks.first { $0.id == thought.id }?.searchText == needle)
        let passage = try #require(presentation.find?.selected)
        presentation.leftEnd()
        presentation.settled(on: passage.anchor)
        presentation.endFind()
        #expect(presentation.blocks.first { $0.id == thought.id }?.searchText.isEmpty == true)
        #expect(presentation.readingPassage == nil)
    }

    @Test func findOpensTheClosedGroupThatHidesAMatchingThoughtAndFoldsItAgain() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the transcript uses Intent") { presentation.arrangedVerbosity == .intent }

        func block(_ id: String) -> TranscriptBlock? { presentation.blocks.first { $0.id == id } }
        func isOpen(_ id: String) -> Bool? {
            switch block(id)?.content {
            case .actionGroup(_, let open), .row(_, let open): open
            default: nil
            }
        }
        // A thought the demo's working session lists inside an action group.
        let member = try #require(presentation.blocks.first { block in
            guard block.memberOf != nil, case .row(let row, _) = block.content, case .activity(let activity) = row.content
            else { return false }
            return activity.family == .reasoning && activity.thought?.isEmpty == false
        })
        let group = try #require(member.memberOf)
        let needle = try #require({ () -> String? in
            guard case .row(let row, _) = member.content, case .activity(let activity) = row.content else { return nil }
            return activity.thought
        }())
        presentation.toggle(group)
        #expect(isOpen(group) == false)
        #expect(block(member.id) == nil)

        presentation.beginFind()
        presentation.setFindQuery(needle, near: group)
        try await settled("the thought inside the group is the current match") {
            presentation.find?.currentBlockID == member.id
        }

        #expect(isOpen(group) == true)
        #expect(isOpen(member.id) == true)
        #expect(presentation.find?.currentBlockID == member.id)
        presentation.endFind(keepingPassage: false)
        #expect(isOpen(group) == false)
        #expect(block(member.id) == nil)
    }

    @Test func thePlaceThePersonSettledOnIsRememberedAndTheEndForgetsIt() async throws {
        let (harness, scope) = try await longConversation()
        let presentation = scope.presentation
        #expect(presentation.isFollowing)
        #expect(presentation.startBlockID == nil)
        let place = try #require(presentation.blocks.first(where: isProse))

        presentation.leftEnd()
        presentation.settled(on: place.id)

        #expect(!presentation.isFollowing)
        #expect(presentation.startBlockID == place.id)
        #expect(scope.transcript.readingAnchor == place.rowKey)
        #expect(!presentation.hasNewBelow)

        // Something arrives at the end while the person reads further up.
        try scope.composer.setText("One more thing about replays")
        try scope.composer.send()
        try await harness.advancing(until: "the message is recorded") {
            scope.recordedMessages.contains("One more thing about replays")
        }
        try await settled("the new blocks are noticed") { presentation.hasNewBelow }

        presentation.reachedEnd()

        #expect(presentation.isFollowing)
        #expect(!presentation.hasNewBelow)
        #expect(presentation.startBlockID == nil)
        #expect(scope.transcript.readingAnchor == nil)
    }

    @Test func growingAPreviewLeavesTheLiveEnd() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let presentation = try #require(hub.conversation).presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("the transcript uses Tools") { presentation.arrangedVerbosity == .tools }
        let call = try #require(presentation.blocks.last { $0.isCall })
        presentation.toggle(call.id)
        try #require(presentation.isFollowing)

        presentation.growPreview(call.id, at: "result/0")

        #expect(!presentation.isFollowing)
    }

    /// What the scroll position names once Find has closed on a match.
    enum NamedRow: CaseIterable { case none, theMatch, aCardBelowTheBlocks }

    @Test(arguments: NamedRow.allCases)
    func aNewSearchStartsWhereThePersonIsReading(positionNames named: NamedRow) async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        presentation.beginFind()
        presentation.setFindQuery("signature", near: nil)
        try await settled("the signature match lands") { presentation.find?.selected != nil }
        let last = try #require(presentation.find?.selected)
        let match = try #require(presentation.find?.results.first { match in
            presentation.blocks.contains { $0.id == match.id.block && isProse($0) }
        })
        try #require(match.id.block != last.id.block)
        while presentation.find?.selected != match { presentation.findPrevious() }
        presentation.leftEnd()
        presentation.settled(on: match.anchor)
        presentation.endFind()

        presentation.beginFind()
        let id: String? = switch named {
        case .none: nil
        case .theMatch: match.anchor
        case .aCardBelowTheBlocks: "card"
        }
        let start = named == .aCardBelowTheBlocks ? last : match
        presentation.setFindQuery("signature", near: id)
        try await settled("the search starts from the named place") {
            presentation.find?.selected?.id.block == start.id.block
        }
        #expect(presentation.find?.selected?.id.block == start.id.block)
    }

    @Test func thePageIsToldBeforeWhatThePersonOpensFoldsOrGrows() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let presentation = try #require(hub.conversation).presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        var toldOfLevel = false
        presentation.rowsWillChange = { toldOfLevel = true }
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("the transcript uses Tools") { presentation.arrangedVerbosity == .tools }
        #expect(!toldOfLevel)
        let call = try #require(presentation.blocks.last { $0.isCall })
        func isOpen() -> Bool? { presentation.blocks.first { $0.id == call.id }.flatMap(stepIsOpen) }
        try #require(isOpen() == false)
        // How the call stood each time the page was told.
        var told: [Bool?] = []
        var grown: [Int] = []
        presentation.rowsWillChange = {
            told.append(isOpen())
            grown.append(presentation.previewGrowth(of: call.id, at: "result/0"))
        }

        // The last call's own output holds these words.
        presentation.beginFind()
        presentation.setFindQuery("create mode", near: nil)
        #expect(isOpen() == true)
        presentation.endFind(keepingPassage: false)
        #expect(isOpen() == false)
        #expect(told.isEmpty)

        presentation.toggle(call.id)
        #expect(told == [false])
        presentation.growPreview(call.id, at: "result/0")
        #expect(told == [false, true])
        presentation.toggle(call.id)
        #expect(told == [false, true, true])
        #expect(grown == [0, 0, 1])
    }

    @Test func aCodeBlockOpenedInFullStaysOpenUntilFoldedAndCountsAsNoRowChange() async throws {
        let (_, scope) = try await longConversation()
        let presentation = scope.presentation
        let ids = presentation.blocks.filter(isProse).map(\.id)
        try #require(ids.count > 1)
        var told = 0
        presentation.rowsWillChange = { told += 1 }

        presentation.showCodeBlock(ids[0], inFull: true)
        #expect(presentation.openCodeBlocks.contains(ids[0]))
        #expect(!presentation.openCodeBlocks.contains(ids[1]))
        presentation.showCodeBlock(ids[0], inFull: false)
        #expect(!presentation.openCodeBlocks.contains(ids[0]))
        #expect(told == 0)
        #expect(presentation.isFollowing)
    }

    @Test func aMessageThePersonSendsIsCountedOnce() async throws {
        let (harness, scope) = try await longConversation()
        let presentation = scope.presentation
        let before = presentation.sends

        try scope.composer.setText("Show me the replay path again")
        try scope.composer.send()

        try await settled("the send is counted") { presentation.sends == before + 1 }
        // Its recording, and the reply that follows, are not sends.
        try await harness.advancing(until: "the turn ends") {
            scope.thread.model?.runningTurnId == nil && scope.transcript.pending.shown.isEmpty
                && scope.recordedMessages.contains("Show me the replay path again")
        }
        try await settled("the transcript is arranged") {
            presentation.blocks.allSatisfy { block in
                if case .pending = block.content { return false }
                return true
            }
        }
        #expect(presentation.sends == before + 1)
    }

    @Test func aSavedPlaceIsWhereTheConversationOpensAgain() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .long)
        harness.app.router.open(ref)
        var scope = try #require(hub.conversation)
        try await settled("the transcript is arranged") { scope.presentation.isReady }
        let place = try #require(scope.presentation.blocks.first(where: isProse))
        scope.presentation.leftEnd()
        scope.presentation.settled(on: place.id)

        // Closing the conversation closes its scope; opening it again builds
        // a new one from what was saved.
        harness.app.router.closeConversation()
        harness.app.router.open(ref)
        scope = try #require(hub.conversation)
        try await settled("the transcript is arranged again") { scope.presentation.isReady }

        #expect(!scope.presentation.isFollowing)
        let start = try #require(scope.presentation.startBlockID)
        #expect(scope.presentation.blocks.first { $0.id == start }?.rowKey == place.rowKey)
    }

    @Test func aPlaceInsideALongReplyOpensAtThatBlockAgain() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .long)
        harness.app.router.open(ref)
        var scope = try #require(hub.conversation)
        try await settled("the transcript is arranged") { scope.presentation.isReady }
        // A block of a reply that is not the reply's first.
        let blocks = scope.presentation.blocks
        let place = try #require(
            blocks.indices.dropFirst().first { index in
                isProse(blocks[index]) && blocks[index - 1].rowKey == blocks[index].rowKey
            }.map { blocks[$0] })
        scope.presentation.leftEnd()
        scope.presentation.settled(on: place.id)

        harness.app.router.closeConversation()
        harness.app.router.open(ref)
        scope = try #require(hub.conversation)
        try await settled("the transcript is arranged again") { scope.presentation.isReady }

        #expect(scope.presentation.startBlockID == place.id)
    }
}
