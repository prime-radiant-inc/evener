import AppWireTypes
import EvenerMarkdown
import Foundation
import Testing
@testable import EvenerCore

private var utc: Calendar {
    var calendar = Calendar(identifier: .gregorian)
    calendar.timeZone = TimeZone(identifier: "UTC")!
    return calendar
}

private func tool(_ id: String, _ name: String = "read_file", failed: Bool = false, turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "commandExecution", turnId: turnId) {
        $0.toolName = name
        $0.callId = "call-\(id)"
        if failed { $0.error = "exit status 1" }
    }
}

private func user(_ id: String, turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "userMessage", turnId: turnId, text: id)
}

private func reply(_ id: String, _ text: String, turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "agentMessage", turnId: turnId, text: text)
}

/// The rows a conversation shows for `turns`.
private func sessionRows(_ turns: [TurnModel]) -> [TranscriptRow] {
    TranscriptRows.session(TranscriptRows.timeline(turns: turns), turns: turns, calendar: utc)
}

/// The parsed Markdown of every reply among `rows`, by row key.
@MainActor
private func parsed(_ rows: [TranscriptRow]) async -> [String: MarkdownContent] {
    var replies: [String: MarkdownContent] = [:]
    for row in rows {
        guard case .assistant(let message) = row.content else { continue }
        let content = MarkdownContent()
        await content.update(message.markdown, isStreaming: message.streaming).value
        replies[row.key] = content
    }
    return replies
}

@MainActor
private func arrange(
    _ turns: [TurnModel], liveRunID: String? = nil, opened: Set<String> = [], dividerTurnId: String? = nil,
    pending: PendingRows? = nil, warnings: [UnplacedWarning] = []
) async -> [TranscriptBlock] {
    let rows = sessionRows(turns)
    let replies = await parsed(rows)
    return TranscriptBlock.arrange(
        rows: rows, liveRunID: liveRunID, opened: opened, dividerTurnId: dividerTurnId, pending: pending,
        warnings: warnings, reply: { replies[$0] })
}

/// What each block is, in a word, for comparing an arrangement's shape.
private func shape(_ blocks: [TranscriptBlock]) -> [String] {
    blocks.map { block in
        switch block.content {
        case .prose(let prose): "prose\(prose.index)"
        case .row(let row, _):
            switch row.content {
            case .user: "user"
            case .time: "time"
            case .activity: "activity"
            case .failure: "failure"
            default: "row"
            }
        case .fold(let fold): fold.isOpen ? "fold-open" : "fold"
        case .step(let step): "step:\(step.id)"
        case .seenDivider: "seen"
        case .pending: "pending"
        case .moreQueued(let count): "more:\(count)"
        case .warning: "warning"
        }
    }
}

@MainActor
@Suite struct TranscriptBlockTests {
    @Test func aDelegateReceiptsValueHasItsOwnPassageWithoutChangingWhatFindCanReach() async throws {
        let call = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json").step("call_delegate_1")
        let receipt = try #require(parseJSONObject(call.output))
        let name = try #require(receipt.string("name"))
        let id = try #require(receipt.string("delegate_id"))
        let tool = try #require(receipt["tools"]?.arrayElements?.first?.stringValue)
        let block = try #require(await arrange([makeTurn([call])]).first { $0.searchText.contains(id) })
        for (field, value) in [("name", name), ("delegate_id", id), ("tools", tool)] {
            let raw = TranscriptMatch.occurrences(of: value, in: block.searchText, block: block.id)
            let hits = TranscriptMatch.occurrences(of: value, in: block)
            #expect(hits.map(\.id) == raw.map(\.id))
            let last = try #require(hits.last)
            #expect(last.agentReceiptField == field)
            #expect(last.before.isEmpty && last.after.isEmpty)
        }
        let repeated = TranscriptMatch.occurrences(of: "delegate", in: block)
        #expect(repeated.contains { $0.agentReceiptField == "type" })
        #expect(repeated.contains { $0.agentReceiptField == "tools" })
        #expect(repeated.contains { $0.agentReceiptField == nil })
        let nameHits = TranscriptMatch.occurrences(of: name, in: block)
        #expect(nameHits.map(\.agentReceiptField) == [nil, "name"])
        let quotedID = "\"" + id + "\""
        let syntaxHit = try #require(TranscriptMatch.occurrences(of: quotedID, in: block).first)
        #expect(syntaxHit.matched == quotedID)
        #expect(syntaxHit.agentReceiptField == nil)
        #expect(!syntaxHit.before.isEmpty)
        var file = call
        file.toolName = "read_file"
        let literal = try #require(await arrange([makeTurn([file])]).first { $0.searchText.contains(id) })
        #expect(TranscriptMatch.occurrences(of: name, in: literal) ==
            TranscriptMatch.occurrences(of: name, in: literal.searchText, block: literal.id))
    }

    @Test func onlyAStatusReadOfADelegatePresentsItsNameAsAnAgentReceipt() async throws {
        let shellStatus = try ToolWire.load(path: "agent/testdata/toolwire/calls.json").step("call_job_status")
        let shellOutput = try #require(shellStatus.output)
        let shellID = try #require(parseJSONObject(shellOutput)?.string("id"))
        let name = "review-fixture"
        let receipt = #"{"id":"dlg_fixture","type":"delegate","status":"running","name":"review-fixture","tools":["read_file"]}"#
        let cases: [(String, String, String, String?)] = [
            ("job_status", receipt, name, "name"),
            ("job_status", shellOutput, shellID, nil),
            ("shell", receipt, name, nil),
            ("delegate_send", receipt, name, nil)
        ]
        for (toolName, output, query, expectedField) in cases {
            var call = shellStatus
            call.toolName = toolName
            call.output = output
            let block = try #require(await arrange([makeTurn([call])]).first { $0.searchText.contains(query) })
            let hits = TranscriptMatch.occurrences(of: query, in: block)
            let raw = TranscriptMatch.occurrences(of: query, in: block.searchText, block: block.id)
            #expect(hits.map(\.id) == raw.map(\.id))
            let hit = try #require(hits.last)
            #expect(hit.agentReceiptField == expectedField)
            if expectedField != nil { #expect(hit.before.isEmpty && hit.after.isEmpty) }
            else { #expect(hits == raw) }
        }
    }

    @Test func eachOccurrenceRevealsItsOwnPassageWithinATallCodeBlock() async throws {
        let line = "👩🏽‍💻 rerun café"
        let content = [line] + (1...250).map { "verify(\($0))" } + ["👩🏽‍💻 after retry: CAFÉ"]
        let source = content.joined(separator: "\n")
        let blocks = await arrange([makeTurn([reply("result", "```txt\n\(source)\n```")])])
        let block = try #require(blocks.first { $0.searchText.contains(line) })
        let results = TranscriptMatch.occurrences(of: "cafe", in: block.searchText, block: block.id)
        try #require(results.count == 2)
        #expect(results.map(\.line) == [1, 252])
        #expect(results[0].anchor != results[1].anchor)
        for result in results {
            let parts = try #require(result.surroundingText(in: block.searchText))
            #expect(String(parts.before) + result.before + result.matched + result.after + String(parts.after) == block.searchText)
        }
    }

    @Test func repeatedFindWordsSelectTheirOwnAttributedText() async throws {
        let source = "👩🏽‍💻 **café** and [CAFÉ](https://example.com)"
        let blocks = await arrange([makeTurn([reply("result", source)])])
        let block = try #require(blocks.first { $0.searchText.contains("café") })
        guard case .prose(let prose) = block.content, case .paragraph(let text)? = prose.row?.content else {
            Issue.record("Expected a paragraph for the Markdown reply")
            return
        }
        let matches = TranscriptMatch.occurrences(of: "cafe", in: block.searchText, block: block.id)
        try #require(matches.count == 2)
        let first = try #require(matches[0].inlineRange(in: text))
        let second = try #require(matches[1].inlineRange(in: text))
        #expect(first.upperBound < second.lowerBound)
        #expect(text[first].runs.first?.link == nil)
        #expect(text[second].runs.first?.link?.host == "example.com")
    }

    @Test func sentMarkdownMatchesKeepTheirVisibleOccurrences() throws {
        let source = "👩🏽‍💻 [Ledger](https://example.com/ledger) then ledger.\n\nRead the continuation."
        let text = MarkdownLinks.inline(source, tracksSource: true)
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "message")
        try #require(matches.count == 3)
        let link = try #require(matches[0].inlineRange(in: text, markdownSource: source))
        #expect(text[link].runs.first?.link?.host == "example.com")
        #expect(matches[1].inlineRange(in: text, markdownSource: source) == nil)
        let plain = try #require(matches[2].inlineRange(in: text, markdownSource: source))
        #expect(link.upperBound < plain.lowerBound)
        #expect(text[plain].runs.first?.link == nil)
    }

    @Test func aFoldedNoticesCommentaryAndCanonicalToolChangesKeepTheirOwnSearchTargets() async throws {
        let notice = makeItem("quiet", "systemMessage", text: "Yield") {
            $0.eventKind = .quietYield
            $0.raw = .object(["commentary": .string("maintenance checkpoint seven")])
        }
        var note = tool("note", "notes_agent_set")
        note.argumentsJSON = #"{"note":"requested wording"}"#
        note.raw = .object(["agentNote": .string("maintenance checkpoint eight")])
        let blocks = await arrange([makeTurn([user("input"), notice, note])])
        let hits = blocks.flatMap { TranscriptMatch.occurrences(of: "checkpoint", in: $0.searchText, block: $0.id) }
        let sourceIDs = hits.compactMap { hit -> String? in
            guard let block = blocks.first(where: { $0.id == hit.id.block }) else { return nil }
            switch block.content {
            case .row(let row, _), .step(let row): return row.id
            default: return nil
            }
        }
        #expect(Set(sourceIDs) == [notice.id, note.id])
        #expect(Set(hits.map(\.after)) == [" seven", " eight"])
    }

    @Test func aReplyIsOneBlockForEachRowOfItsMarkdown() async {
        let blocks = await arrange([makeTurn([user("u"), reply("r", "First paragraph.\n\nSecond paragraph.")])])

        #expect(shape(blocks) == ["user", "prose0", "prose1"])
        #expect(blocks.map(\.lead) == [.first, .follows, .continues])
        // Every block of the reply names the reply's row, and each has an
        // identity of its own.
        #expect(blocks[1].rowKey == blocks[2].rowKey)
        #expect(Set(blocks.map(\.id)).count == blocks.count)
        guard case .prose(let last) = blocks[2].content else {
            Issue.record("the last block is not prose")
            return
        }
        #expect(last.isLast)
    }

    @Test func aReplyNotYetParsedHasNoBlocks() {
        let rows = sessionRows([makeTurn([user("u"), reply("r", "Words.")])])
        let unparsed = MarkdownContent()

        let blocks = TranscriptBlock.arrange(rows: rows, reply: { _ in unparsed })

        #expect(shape(blocks) == ["user"])
    }

    @Test func aShortRunShowsEveryCall() async {
        let blocks = await arrange([makeTurn([user("u"), tool("a"), tool("b")])])

        #expect(shape(blocks) == ["user", "step:a", "step:b"])
        // Machinery keeps close to the machinery above it.
        #expect(blocks.map(\.lead) == [.first, .follows, .continues])
    }

    @Test func whatComesUnderMachinerySaysSo() async {
        // A machinery line brings its own space, so what follows one stands
        // closer than what follows prose.
        var first = makeTurn([user("u1"), tool("a"), reply("r", "Done.")], id: "turn-1")
        first.startedAt = Date(timeIntervalSince1970: 1_000_000)
        first.completedAt = Date(timeIntervalSince1970: 1_000_060)
        var second = makeTurn([user("u2", turnId: "turn-2"), tool("b", turnId: "turn-2")], id: "turn-2")
        second.startedAt = Date(timeIntervalSince1970: 1_000_120)

        let blocks = await arrange([first, second])

        #expect(shape(blocks) == ["time", "user", "step:a", "prose0", "user", "step:b"])
        #expect(blocks.map(\.lead) == [.first, .follows, .follows, .followsMachinery, .follows, .follows])
    }

    @Test func aLongSettledRunFoldsAndNeverHidesAFailedCall() async {
        let steps = [tool("a"), tool("b"), tool("c", failed: true)]
        let blocks = await arrange([makeTurn([user("u")] + steps)])

        #expect(shape(blocks) == ["user", "fold", "step:c"])
        guard case .fold(let fold) = blocks[1].content else {
            Issue.record("the run did not fold")
            return
        }
        #expect(fold.summary.steps == 3)
        #expect(fold.summary.failed == 1)
        let failures = ["a", "b", "c"].map { tool($0, failed: true) }
        let allFailed = await arrange([makeTurn(failures)])
        #expect(shape(allFailed) == ["step:a", "step:b", "step:c"])
    }

    @Test func anOpenedFoldShowsEveryCallInPlace() async {
        let steps = [tool("a"), tool("b"), tool("c"), tool("d"), tool("e")]
        let turns = [makeTurn([user("u")] + steps)]
        let folded = await arrange(turns)
        #expect(shape(folded) == ["user", "fold"])

        let opened = await arrange(turns, opened: [folded[1].id])

        #expect(shape(opened) == ["user", "fold-open", "step:a", "step:b", "step:c", "step:d", "step:e"])
        // The fold keeps its identity, so it opens where it stands.
        #expect(opened[1].id == folded[1].id)
    }

    @Test func theRunStillGrowingNeverFolds() async {
        let steps = [tool("a"), tool("b"), tool("c"), tool("d"), tool("e")]
        let turns = [makeTurn([user("u")] + steps)]
        let live = sessionRows(turns).first { row in
            if case .run = row.content { return true }
            return false
        }

        let blocks = await arrange(turns, liveRunID: live?.id)

        #expect(shape(blocks) == ["user", "step:a", "step:b", "step:c", "step:d", "step:e"])
    }

    @Test func theSeenDividerStandsBeforeEverythingOfItsTurn() async {
        var first = makeTurn([user("u1"), reply("r1", "Done.")], id: "turn-1")
        first.startedAt = Date(timeIntervalSince1970: 1_000_000)
        first.completedAt = Date(timeIntervalSince1970: 1_000_060)
        var second = makeTurn([user("u2", turnId: "turn-2"), reply("r2", "Again.", turnId: "turn-2")], id: "turn-2")
        // Late enough for a time marker of its own.
        second.startedAt = Date(timeIntervalSince1970: 1_003_600)

        let blocks = await arrange([first, second], dividerTurnId: "turn-2")

        #expect(shape(blocks) == ["time", "user", "prose0", "seen", "time", "user", "prose0"])
    }

    @Test func whatWaitsToBeSentClosesTheTranscript() async {
        let pending = PendingRows(
            queue: nil, statusType: "active",
            pending: (1...5).map {
                PendingInput(id: "m\($0)", text: "message \($0)", attachmentCount: 0, delivery: .queued, kind: .queue)
            })

        let blocks = await arrange([makeTurn([user("u"), reply("r", "Working on it.")])], pending: pending)

        #expect(shape(blocks) == ["user", "prose0", "pending", "pending", "pending", "more:2"])
        #expect(blocks.suffix(4).map(\.lead) == [.follows, .continues, .continues, .continues])
    }

    @Test func aWarningWithNoPlaceFollowsTheItemItArrivedAfter() async {
        let turns = [makeTurn([user("u"), reply("r", "One.\n\nTwo.")])]
        let placed = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "u")
        let unplaced = UnplacedWarning(id: 2, text: "Slow provider", warning: ItemWarning(), afterItem: "gone")

        let blocks = await arrange(turns, warnings: [placed, unplaced])

        #expect(shape(blocks) == ["user", "warning", "prose0", "prose1", "warning"])
    }

    @Test func shellSearchMatchesAcrossTerminalColorChanges() async {
        let phrase = "failure in phase two"
        var command = tool("colored", "shell")
        command.output = "failure\u{1b}[31m in phase\u{1b}[0m two"
        var file = tool("source", "read_file")
        file.output = command.output
        let rows = await arrange([makeTurn([command, file])])
        let matches = rows.flatMap { TranscriptMatch.occurrences(of: phrase, in: $0.searchText, block: $0.id) }
        #expect(matches.count == 1)
        #expect(rows.first { $0.id == matches.first?.id.block }?.searchText.contains(phrase) == true)
    }

    @Test func aBlocksSearchTextIsWhatItShows() async {
        let blocks = await arrange([
            makeTurn([user("where is the budget"), reply("r", "The **budget** lives in `dispatch`.\n\n```go\nfunc Allow() {}\n```")])
        ])

        #expect(blocks[0].searchText == "where is the budget")
        #expect(blocks[1].searchText == "The budget lives in dispatch.")
        #expect(blocks[2].searchText.contains("func Allow()"))
    }
}
