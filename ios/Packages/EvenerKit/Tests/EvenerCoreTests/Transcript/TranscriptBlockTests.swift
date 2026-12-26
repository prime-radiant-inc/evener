import AppWireTypes
import EvenerMarkdown
import Foundation
import Testing
@testable import EvenerCore

private func tool(
    _ id: String, _ name: String = "read_file", failed: Bool = false, exitCode: Int? = nil,
    turnId: String = "turn-1"
) -> ItemModel {
    makeItem(id, "commandExecution", turnId: turnId) {
        $0.toolName = name
        $0.callId = "call-\(id)"
        if failed { $0.error = "exit status 1" }
        if let exitCode { $0.exitCode = exitCode }
    }
}

/// A settled thought, keyed by a round of its own as a recorded thought is.
private func thought(_ id: String, _ text: String = "Weighing the next step", turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "reasoning", turnId: turnId, text: text) { $0.roundId = "round-\(id)" }
}

private func user(_ id: String, turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "userMessage", turnId: turnId, text: id)
}

private func reply(_ id: String, _ text: String, turnId: String = "turn-1") -> ItemModel {
    makeItem(id, "agentMessage", turnId: turnId, text: text)
}

/// The rows a conversation shows for `turns`.
private func sessionRows(_ turns: [TurnModel], verbosity: TranscriptVerbosity = .tools) -> [TranscriptRow] {
    let timeline = TranscriptTimelineCache().timeline(turns: turns, verbosity: verbosity)
    return TranscriptRows.session(timeline, verbosity: verbosity)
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
    _ turns: [TurnModel], opened: [String: Bool] = [:], findDisclosures: [String: Bool] = [:],
    verbosity: TranscriptVerbosity = .tools, dividerTurnId: String? = nil, pending: PendingRows? = nil,
    warnings: [UnplacedWarning] = [], retryableFailureTurnId: String? = nil
) async -> [TranscriptBlock] {
    let rows = sessionRows(turns, verbosity: verbosity)
    let replies = await parsed(rows)
    return TranscriptBlock.arrange(
        rows: rows, opened: opened, findDisclosures: findDisclosures, verbosity: verbosity,
        dividerTurnId: dividerTurnId, pending: pending, warnings: warnings,
        retryableFailureTurnId: retryableFailureTurnId, reply: { replies[$0] })
}

extension TranscriptBlock {
    /// What the block's count line reports; nil for a block that is not one.
    var actionTally: ActionTally? {
        if case .actionGroup(let tally, _) = content { return tally }
        return nil
    }
}

private func actionGroup(_ blocks: [TranscriptBlock]) -> (block: TranscriptBlock, count: Int, isOpen: Bool)? {
    for block in blocks {
        if case .actionGroup(let tally, let isOpen) = block.content { return (block, tally.count, isOpen) }
    }
    return nil
}

private func groupedActions(_ blocks: [TranscriptBlock]) -> [(count: Int, isOpen: Bool)] {
    blocks.compactMap { block in
        guard case .actionGroup(let tally, let isOpen) = block.content else { return nil }
        return (tally.count, isOpen)
    }
}

private func stepBlocks(_ blocks: [TranscriptBlock]) -> [(row: TranscriptRow, isOpen: Bool)] {
    blocks.compactMap { block in
        guard case .step(let row, let isOpen) = block.content else { return nil }
        return (row, isOpen)
    }
}

private func failedRow(_ blocks: [TranscriptBlock], id: String) -> TranscriptBlock? {
    blocks.first { block in
        guard case .row(let row, _) = block.content, case .activity = row.content else { return false }
        return row.id == id
    }
}

/// What each block is, in a word, for comparing an arrangement's shape.
private func shape(_ blocks: [TranscriptBlock]) -> [String] {
    blocks.map { block in
        switch block.content {
        case .prose(let prose): "prose\(prose.index)"
        case .row(let row, _):
            switch row.content {
            case .user: "user"
            case .activity(let activity): activity.family == .reasoning ? "thought:\(row.id)" : "activity"
            case .failure(let failure):
                if case .thought = failure.kind { "thought:\(row.id)" } else { "failure" }
            default: "row"
            }
        case .actionGroup(let tally, let isOpen): "actions:\(tally.count):\(isOpen ? "open" : "closed")"
        case .step(let step, let isOpen): "step:\(step.id):\(isOpen ? "open" : "closed")"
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

    /// Each match of `words` in a sent message, as the few rendered
    /// characters before it and the characters its range holds.
    private func shown(_ words: String, in source: String) -> [String?] {
        let text = MarkdownLinks.inline(source, tracksSource: true)
        return TranscriptMatch.occurrences(of: words, in: source, block: "message").map { match in
            match.inlineRange(in: text, markdownSource: source).map {
                String(String(text.characters[..<$0.lowerBound]).suffix(4)) + "|" + String(text[$0].characters)
            }
        }
    }

    @Test(arguments: [
        ("one ledger\ntwo ledger", ["one |ledger", "two |ledger"]),
        ("ledger 2 \\* 3 ledger", ["|ledger", "* 3 |ledger"]),
        ("ledger\n2 \\\\ 3\nledger", ["|ledger", "\\ 3\n|ledger"]),
        ("ledger, fish &amp; chips, ledger", ["|ledger", "ps, |ledger"]),
        ("&#x41; &nbsp;ledger &copy; ledger", ["A \u{A0}|ledger", "r \u{A9} |ledger"]),
        ("fish &amp; chips\r\none **ledger**\r\ntwo ledger", ["one |ledger", "two |ledger"]),
        ("`a\nledger` then ledger", ["`a |ledger", "hen |ledger"].map { $0.replacingOccurrences(of: "`", with: "") }),
        ("R&D; 2 &nope; ledger", ["pe; |ledger"]),
        ("**2 \\* ledger** and `\\* ledger`", ["2 * |ledger", " \\* |ledger"]),
    ])
    func sentMatchesStayMarkedWhereTheSourceAndTheShownTextDiffer(source: String, expected: [String]) {
        #expect(shown("ledger", in: source) == expected)
    }

    /// Code loses the line endings or spaces that only fence it.
    @Test(arguments: [
        ("npm", "Run:\n```\nnpm test\nnpm build\n```", ["un: |npm", "est |npm"]),
        ("npm", "` npm ` then npm", ["|npm", "hen |npm"]),
        ("npm", "Run:\n```\nnpm test\n```\nthen npm", ["un: |npm", "hen |npm"]),
        ("foo", "AT&T foo &amp; bar", ["T&T |foo"]),
    ])
    func matchesStayMarkedPastFencesAndBareAmpersands(words: String, source: String, expected: [String]) {
        let marked = shown(words, in: source).map { $0?.replacingOccurrences(of: "\n", with: " ") }
        #expect(marked == expected)
    }

    @Test func anEntityIsMarkedAsTheCharacterItShowsAndNotByItsName() {
        #expect(shown("&", in: "fish &amp; chips") == ["ish |&"])
        #expect(shown("amp", in: "fish &amp; chips, amp") == [nil, "ps, |amp"])
    }

    @Test func aFoldedNoticesCommentaryAndCanonicalToolChangesKeepTheirOwnSearchTargets() async throws {
        let notice = makeItem("quiet", "systemMessage", text: "Yield") {
            $0.eventKind = .quietYield
            $0.raw = .object(["commentary": .string("maintenance checkpoint seven")])
        }
        var note = tool("note", "notes_agent_set")
        note.argumentsJSON = #"{"content":"requested wording"}"#
        note.raw = .object(["agentNote": .string("maintenance checkpoint eight")])
        let blocks = await arrange([makeTurn([user("input"), notice, note])])
        let hits = blocks.flatMap { TranscriptMatch.occurrences(of: "checkpoint", in: $0.searchText, block: $0.id) }
        let sourceIDs = hits.compactMap { hit -> String? in
            guard let block = blocks.first(where: { $0.id == hit.id.block }) else { return nil }
            switch block.content {
            case .row(let row, _), .step(let row, _): return row.id
            default: return nil
            }
        }
        #expect(Set(sourceIDs) == [notice.id, note.id])
        #expect(Set(hits.map(\.after)) == [" seven", " eight"])
    }

    /// The row draws the intent on one line, each line break as one space.
    @Test(arguments: ["\n", "\r\n", " \n\n  "])
    func aSpaceInFindMatchesALineBreakAnIntentDrawsAsASpace(_ lineBreak: String) async throws {
        let intent = "Read the rules\(lineBreak)for signing"
        var call = tool("call")
        call.description = intent
        let arguments = try JSONEncoder().encode(["file_path": "keys.md", "intent": intent])
        call.argumentsJSON = String(decoding: arguments, as: UTF8.self)
        let blocks = await arrange([makeTurn([call])])
        let row = try #require(stepBlocks(blocks).first?.row)
        let block = try #require(blocks.first { $0.rowKey == row.key && $0.actionTally == nil })

        #expect(TranscriptMatch.exists(for: "rules for", in: row))
        let matches = TranscriptMatch.occurrences(of: "rules for", in: block)
        #expect(matches.map(\.matched) == ["rules for"])
        let match = try #require(matches.first)
        #expect(match.before + match.matched + match.after == "Read the rules for signing")
        let parts = try #require(match.surroundingText(in: block.searchText))
        #expect(parts.before.isEmpty)
        // The intent the call's arguments repeat is found once, as it was.
        #expect(TranscriptMatch.occurrences(of: "signing", in: block).count == 1)
    }

    /// A sent message's inline code draws a line break as a space; the rest of
    /// the message draws it as a line break.
    @Test(arguments: ["\n", "\r\n"])
    func aSpaceInFindMatchesALineBreakInlineCodeDrawsAsASpace(_ lineBreak: String) async throws {
        let source = ["Please", "run `make", "lint`, not make", "lint, then ledger."].joined(separator: lineBreak)
        let blocks = await arrange([makeTurn([makeItem("sent", "userMessage", turnId: "turn-1", text: source)])])
        let block = try #require(blocks.first { $0.searchText.contains("ledger") })

        let matches = TranscriptMatch.occurrences(of: "make lint", in: block)
            + TranscriptMatch.occurrences(of: "ledger", in: block)
        try #require(matches.map(\.matched) == ["make lint", "ledger"])
        // Each is marked where it is drawn.
        let drawn = MarkdownLinks.inline(source, tracksSource: true)
        let marked = matches.map { match in
            match.inlineRange(in: drawn, markdownSource: source).map {
                String(String(drawn.characters[..<$0.lowerBound]).suffix(4)) + "|" + String(drawn[$0].characters)
            }
        }
        #expect(marked == ["run |make lint", "hen |ledger"])
    }

    @Test func findIndexesTheMessageAndRecordedRecipientTogether() async {
        var send = tool("send", "delegate_send")
        send.argumentsJSON = #"{"to":"dlg_1","content":"body-1"}"#
        send.raw = ["name": "survey-1", "delegate_id": "dlg_1"]
        let blocks = await arrange([makeTurn([user("input"), send])])
        #expect(blocks.contains { $0.searchText.contains("survey-1") && $0.searchText.contains("body-1") })
    }

    @Test func findReadsTheFullOutputOfANotificationAndShowsTheMatchingLine() async throws {
        let frame = """
            <job-notification job_id="job_9" event="completed" job_type="shell" description="Build the app" status="completed" reason="" intent="" output_bytes="40" exit_code="0">
            Job job_9 completed. Complete output below.
            excerpt:
            compiling earlier
            linked the app
            </job-notification>
            """
        let steer = makeItem("steer", "steering", text: frame) { $0.steeringKind = "notification" }
        let blocks = await arrange([makeTurn([user("u"), steer])])
        let block = try #require(blocks.first { $0.rowKey == steer.id })
        // Find reads the whole delivered output, not only the line the row
        // shows, and shows the matching line in the passage.
        #expect(block.searchText.contains("Build the app"))
        #expect(block.searchText.contains("linked the app"))
        #expect(block.searchText.contains("compiling earlier"))
        let hit = try #require(TranscriptMatch.occurrences(of: "compiling earlier", in: block).first)
        #expect(hit.before + hit.matched + hit.after == "compiling earlier")
        #expect(!(hit.before + hit.matched + hit.after).contains("\n"))
    }

    @Test func findReadsARealOutputMatchWatchFrameAndShowsTheMatchingLine() async throws {
        let match = "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)"
        let frame = """
            <job-notification job_id="job_7" event="watch" job_type="watch" description="" status="watch" reason="output_match: \(match)" intent="" output_bytes="0" watch_id="watch_1">
            Job job_7 watch. Output is available through read_transcript(transcript_ref="job:job_7") if needed.
            Note: Tell me if the race run fails
            </job-notification>
            """
        let steer = makeItem("steer", "steering", text: frame) { $0.steeringKind = "notification" }
        let blocks = await arrange([makeTurn([user("u"), steer])])
        let block = try #require(blocks.first { $0.rowKey == steer.id })
        let hit = try #require(TranscriptMatch.occurrences(of: match, in: block).first)
        #expect(hit.before + hit.matched + hit.after == match)
    }

    @Test func findShowsDecodedWatchSendRosterTitleAndQuotedArgumentsInPassage() async throws {
        let roster = #"""
            <job-notification job_id="hub:roster" event="watch_send" delivery_id="wd_roster" trigger="roster revision 12, 1 changes">
            Watch frame
            watch_id: watch_roster
            delivery_id: wd_roster
            job_id: hub:roster
            trigger: roster revision 12, 1 changes
            note: Watch the fleet roster
            provenance: external
            roster_events: [{"ref":"local:manager","title":"Build \u0026 Test","level":"needs_you"}]
            </job-notification>
            """#
        let tool = #"""
            <job-notification job_id="job_tool" event="watch_send" delivery_id="wd_tool" trigger="event: assistant.tool">
            Watch frame
            watch_id: watch_tool
            delivery_id: wd_tool
            job_id: job_tool
            trigger: event: assistant.tool
            note: Watch the build
            provenance: external
            event:
              kind: assistant.tool
              tool_name: bash
              call_id: call-1
              status: ok
              arguments_json: {"command":"echo \"READY\""}
              output: ok
              output_truncated: false
            </job-notification>
            """#
        let steer = makeItem("steer", "steering", text: roster + "\n" + tool) { $0.steeringKind = "notification" }
        let blocks = await arrange([makeTurn([user("u"), steer])])
        let block = try #require(blocks.first { $0.rowKey == steer.id })
        let titleHit = try #require(TranscriptMatch.occurrences(of: "Build & Test", in: block).first)
        #expect(titleHit.before + titleHit.matched + titleHit.after == "Build & Test")
        let argumentsHit = try #require(TranscriptMatch.occurrences(of: #"echo "READY""#, in: block).first)
        #expect(argumentsHit.before + argumentsHit.matched + argumentsHit.after == #"echo "READY""#)
        #expect(titleHit.noticeFragment != argumentsHit.noticeFragment)
    }

    @Test func findTellsEachNotificationRowOfAMultiNotificationSteerApart() async throws {
        let first = """
            <job-notification job_id="job_1" event="completed" job_type="shell" description="Build" status="completed" reason="" intent="" output_bytes="16" exit_code="0">
            Job job_1 completed. Complete output below.
            excerpt:
            first-row-output
            </job-notification>
            """
        let second = """
            <job-notification job_id="job_2" event="watch" job_type="watch" description="" status="watch" reason="output_match: SECOND_ROW_NEEDLE" intent="" output_bytes="0" watch_id="watch_2">
            Job job_2 watch. Output is available through read_transcript(transcript_ref="job:job_2") if needed.
            </job-notification>
            """
        let steer = makeItem("steer", "steering", text: first + "\n" + second) { $0.steeringKind = "notification" }
        let blocks = await arrange([makeTurn([user("u"), steer])])
        let block = try #require(blocks.first { $0.rowKey == steer.id })
        let firstHit = try #require(TranscriptMatch.occurrences(of: "first-row-output", in: block).first)
        let secondHit = try #require(TranscriptMatch.occurrences(of: "SECOND_ROW_NEEDLE", in: block).first)
        #expect(firstHit.id.block == block.id)
        #expect(secondHit.id.block == block.id)
        #expect(firstHit.sourceAnchor != secondHit.sourceAnchor)
        #expect(secondHit.before + secondHit.matched + secondHit.after == "SECOND_ROW_NEEDLE")
        let parts = try #require(secondHit.surroundingText(in: block.searchText))
        #expect(
            String(parts.before) + secondHit.before + secondHit.matched + secondHit.after + String(parts.after)
                == block.searchText)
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

    @Test func aShortRunShowsEveryCallUnderItsCountLine() async {
        let blocks = await arrange([makeTurn([user("u"), tool("a"), tool("b")])])

        #expect(shape(blocks) == ["user", "actions:2:open", "step:a:closed", "step:b:closed"])
        // Machinery keeps close to the machinery above it.
        #expect(blocks.map(\.lead) == [.first, .follows, .continues, .continues])
    }

    @Test func aStepOnlyFindRevealsLeavesItsStretchsIdAndCount() throws {
        let rows = sessionRows([makeTurn([user("u"), tool("a"), tool("b")])])
        let runIndex = try #require(rows.firstIndex { if case .run = $0.content { true } else { false } })
        guard case .run(let run) = rows[runIndex].content else { return }
        func arranged(firstStep: TranscriptRow?, keepingRest: Bool = true) -> [TranscriptBlock] {
            var shown = rows
            var steps = keepingRest ? Array(run.steps.dropFirst()) : []
            if let firstStep { steps.insert(firstStep, at: 0) }
            var content = run
            content.steps = steps
            shown[runIndex].content = .run(content)
            return TranscriptBlock.arrange(rows: shown, verbosity: .tools, reply: { _ in nil })
        }
        // The level hides the first step; Find shows it because it holds
        // the words.
        var revealed = run.steps[0]
        revealed.revealedByFind = true
        let hidden = try #require(actionGroup(arranged(firstStep: nil)))
        let found = arranged(firstStep: revealed)
        let group = try #require(actionGroup(found))
        // The reader's open or closed state is kept under the group's id.
        #expect(group.block.id == hidden.block.id)
        #expect(group.count == hidden.count)
        #expect(found.first { $0.rowKey == revealed.key }?.memberOf == group.block.id)
        // With nothing counted beside it, the revealed call stands as a call
        // under no count line.
        let alone = arranged(firstStep: revealed, keepingRest: false)
        #expect(actionGroup(alone) == nil)
        #expect(stepBlocks(alone).map(\.row.key) == [revealed.key])
    }

    @Test func findOnlyNoticesBetweenTurnsLeaveAdjacentActionsTogether() throws {
        var level = TranscriptVerbosity.tools
        level.advanced.roundTimings = true
        let timing = makeItem("timing", "systemMessage", text: "needle") { $0.eventKind = .roundTimings }
        let first = makeTurn([tool("a"), timing])
        let second = makeTurn([tool("b", turnId: "turn-2")], id: "turn-2")
        var rows = sessionRows([first, second], verbosity: level)
        let index = try #require(rows.firstIndex { $0.id == timing.id })
        rows[index].revealedByFind = true
        func shown(_ rows: [TranscriptRow], divider: String? = nil, warnings: [UnplacedWarning] = []) -> [TranscriptBlock] {
            TranscriptBlock.arrange(rows: rows, verbosity: .tools, dividerTurnId: divider, warnings: warnings, reply: { _ in nil })
        }

        let group = try #require(actionGroup(shown(sessionRows([first, second])))?.block)
        for turn in [first.id, second.id] {
            rows[index].turnId = turn
            let found = shown(rows)
            #expect(shape(found) == ["actions:2:open", "step:a:closed", "row", "step:b:closed"])
            #expect(found.first?.actionFoldIDs == group.actionFoldIDs)
            #expect(found.first { $0.rowKey == rows[index].key }?.memberOf == group.id)
        }

        rows[index].turnId = first.id
        let end = shown(Array(rows.prefix(through: index)))
        #expect(shape(end) == ["actions:1:open", "step:a:closed", "row"])
        #expect(end.last?.memberOf == nil)
        var separated = rows
        separated.insert(contentsOf: sessionRows([makeTurn([user("u", turnId: second.id)], id: second.id)]), at: index + 1)
        #expect(shape(shown(separated)) == [
            "actions:1:open", "step:a:closed", "row", "user", "actions:1:open", "step:b:closed",
        ])
        let warning = UnplacedWarning(id: 1, text: "Warning", warning: ItemWarning(), afterItem: timing.id)
        #expect(shape(shown(rows, warnings: [warning])) == [
            "actions:1:open", "step:a:closed", "row", "warning", "actions:1:open", "step:b:closed",
        ])
        #expect(shape(shown(rows, divider: second.id)) == [
            "actions:1:open", "step:a:closed", "row", "seen", "actions:1:open", "step:b:closed",
        ])
    }

    @Test func whatComesUnderMachinerySaysSo() async {
        // A machinery line brings its own space, so what follows one stands
        // closer than what follows prose.
        let first = makeTurn([user("u1"), tool("a"), reply("r", "Done.")], id: "turn-1")
        let second = makeTurn([user("u2", turnId: "turn-2"), tool("b", turnId: "turn-2")], id: "turn-2")

        let blocks = await arrange([first, second])

        #expect(shape(blocks) == [
            "user", "actions:1:open", "step:a:closed", "prose0", "user", "actions:1:open", "step:b:closed",
        ])
        #expect(blocks.map(\.lead) == [
            .first, .follows, .continues, .followsRow, .follows, .follows, .continues,
        ])
    }

    @Test func aTurnsFirstBlockStartsATurnWhateverStandsAboveIt() async {
        func notice(_ id: String, turnId: String) -> TranscriptRow {
            TranscriptRow(
                id: id, content: .notice(Notice(
                    origin: .system, family: .informational, tone: .system, steeringKind: nil,
                    labelledSteeringKind: nil, fromParent: false, eventKind: nil, exitCode: nil, text: "notice",
                    event: nil, notifications: nil, hint: nil, decidedAt: nil)),
                turnId: turnId)
        }
        // A job's ending can reach the agent as a turn of its own, whose
        // first block is a row straight under the last turn's reply.
        let rows = sessionRows([makeTurn([user("u"), reply("r1", "Checking on the run.")])], verbosity: .intent)
            + [notice("watch", turnId: "turn-1")]
            + sessionRows([makeTurn([reply("r2", "The run failed.")])], verbosity: .intent)
            + [notice("job", turnId: "turn-2")]
            + sessionRows([makeTurn([reply("r3", "It ended.", turnId: "turn-2")], id: "turn-2")], verbosity: .intent)
            + [notice("late", turnId: "turn-2")]
            + sessionRows([makeTurn([reply("r4", "Next.", turnId: "turn-3")], id: "turn-3")], verbosity: .intent)
        let replies = await parsed(rows)

        let blocks = TranscriptBlock.arrange(rows: rows, verbosity: .intent, reply: { replies[$0] })

        #expect(shape(blocks) == ["user", "prose0", "row", "prose0", "row", "prose0", "row", "prose0"])
        #expect(blocks.map(\.lead) == [
            .first, .follows, .follows, .followsRow, .follows, .followsRow, .follows, .followsRow,
        ])
        // Inside a turn a row stands close under its reply, and a reply
        // close under a row. A turn's first block stands a turn's gap from
        // the turn before: a row under a reply, and a reply under a row.
        #expect(blocks.map(\.startsTurn) == [false, false, false, false, true, false, false, true])
    }

    @Test func noticesThatFoldSitAsCloseAsMachineryDoes() async {
        func foldingNotice(_ id: String) -> TranscriptRow {
            TranscriptRow(
                id: id, content: .notice(Notice(
                    origin: .steering, family: .informational, tone: .info, steeringKind: "goal-objective",
                    labelledSteeringKind: .goalObjective, fromParent: false, eventKind: nil, exitCode: nil,
                    text: "Ship the replay fix.", event: nil, notifications: nil, hint: nil, decidedAt: nil)),
                turnId: "turn-1")
        }
        let thoughts = sessionRows([makeTurn([thought("t")])], verbosity: .intent)
        let rows = [foldingNotice("n1"), foldingNotice("n2")] + thoughts
        let replies = await parsed(rows)

        let blocks = TranscriptBlock.arrange(rows: rows, verbosity: .intent, reply: { replies[$0] })

        // Each line's own tap target is the gap; no notice or thought adds
        // a paragraph's worth.
        #expect(blocks.map(\.lead) == [.first, .besideRow, .besideRow])
    }

    @Test func aNoticeIsARowWhetherOrNotItFolds() async {
        func notice(_ id: String) -> TranscriptRow {
            TranscriptRow(
                id: id, content: .notice(Notice(
                    origin: .system, family: .informational, tone: .system, steeringKind: nil,
                    labelledSteeringKind: nil, fromParent: false, eventKind: nil, exitCode: nil, text: "notice",
                    event: nil, notifications: nil, hint: nil, decidedAt: nil)),
                turnId: "turn-1")
        }
        let conversation = sessionRows([makeTurn([reply("r", "Done.")])], verbosity: .intent)
        let rows = [notice("n1"), notice("n2")] + conversation
        let replies = await parsed(rows)

        let blocks = TranscriptBlock.arrange(rows: rows, verbosity: .intent, reply: { replies[$0] })

        // A notice with nothing to open takes a row's slot as a call does:
        // two of them touch, and the reply under them stands as close as it
        // would under a call.
        #expect(shape(blocks) == ["row", "row", "prose0"])
        #expect(blocks.map(\.lead) == [.first, .besideRow, .followsRow])
    }

    @Test func smallThingsInARowSitCloseAndADifferentKindStandsApart() async {
        let notice = TranscriptRow(
            id: "notice", content: .notice(Notice(
                origin: .system, family: .informational, tone: .system, steeringKind: nil, labelledSteeringKind: nil,
                fromParent: false, eventKind: nil, exitCode: nil, text: "notice", event: nil, notifications: nil,
                hint: nil, decidedAt: nil)),
            turnId: "turn-1")
        func small(_ id: String, _ content: TranscriptRow.Content, turnId: String) -> TranscriptRow {
            TranscriptRow(id: id, content: content, turnId: turnId)
        }
        let first = sessionRows(
            [makeTurn([user("u"), reply("r1", "Planned."), thought("t"), tool("a"), tool("b")])], verbosity: .intent)
        let second = sessionRows(
            [makeTurn([tool("c", turnId: "turn-2"), tool("d", turnId: "turn-2")], id: "turn-2")], verbosity: .intent)
        let third = sessionRows(
            [makeTurn([user("u3", turnId: "turn-3"), reply("r3", "Again.", turnId: "turn-3")], id: "turn-3")],
            verbosity: .intent)
        var later = notice
        later.id = "notice-2"
        later.turnId = "turn-2"
        let rows = first + [
            notice,
            small("note", .note(text: "Ship it"), turnId: "turn-1"),
            small("metrics", .metrics(durationMs: 1_000, usage: nil, cost: nil), turnId: "turn-1"),
            later,
        ] + second + third
        let replies = await parsed(rows)

        let blocks = TranscriptBlock.arrange(rows: rows, verbosity: .intent, reply: { replies[$0] })

        #expect(shape(blocks) == [
            "user", "prose0", "actions:2:open", "thought:t", "step:a:closed", "step:b:closed",
            "row", "row", "row", "row", "actions:2:open", "step:c:closed", "step:d:closed",
            "user", "prose0",
        ])
        #expect(blocks.map(\.lead) == [
            .first, .follows, .follows, .continues, .continues, .continues,
            // The second notice starts a turn after the metrics.
            .besideRow, .besideRow, .followsAside, .follows, .besideRow,
            .continues, .continues,
            .followsRow, .follows,
        ])

        // A warning is a row like any notice, and so is a warning the thread
        // could not place: each sits close beside the small things around it.
        var chip = notice
        chip.id = "chip"
        if case .notice(var words) = chip.content {
            words.tone = .warning
            chip.content = .notice(words)
        }
        let unplaced = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "note")
        let chips = TranscriptBlock.arrange(
            rows: [notice, chip, small("note", .note(text: ""), turnId: "turn-1"),
                   small("metrics", .metrics(durationMs: 1_000, usage: nil, cost: nil), turnId: "turn-1")],
            verbosity: .intent, warnings: [unplaced], reply: { _ in nil })
        #expect(shape(chips) == ["row", "row", "row", "warning", "row"])
        #expect(chips.map(\.lead) == [.first, .besideRow, .besideRow, .besideRow, .besideRow])
        // The warning notice and the placed warning each take a row's slot.
        #expect(chips[1].content.takesSlot)
        #expect(chips[3].content.takesSlot)
    }

    @Test func aWarningItemIsARowAsAWarningNoticeIs() async throws {
        let warning = makeItem("w", "warning", text: "Rate limited")
        let blocks = await arrange([makeTurn([user("u"), tool("a"), warning])], verbosity: .intent)
        let row = try #require(blocks.first { $0.rowKey == "w" })
        guard case .row(let content, _) = row.content, case .failure(let failure) = content.content,
              case .warning = failure.kind else {
            Issue.record("the warning item is not a warning failure")
            return
        }
        #expect(row.content.takesSlot)
        // Under the call's row it sits close beside it, as notices do.
        #expect(row.lead == .besideRow)
    }

    @Test func aWarningWithNoPlaceIsARowBesideTheRowsAroundIt() async throws {
        func lead(ofWarningIn blocks: [TranscriptBlock]) -> TranscriptBlock.Lead? {
            blocks.first { if case .warning = $0.content { true } else { false } }?.lead
        }
        let nowhere = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "gone")

        // With no place of its own it closes the transcript, a row touching
        // the call above it.
        let underCall = await arrange([makeTurn([user("u"), tool("a")])], warnings: [nowhere])
        #expect(shape(underCall) == ["user", "actions:1:open", "step:a:closed", "warning"])
        #expect(lead(ofWarningIn: underCall) == .besideRow)

        // Under a reply it stands as a row under prose does.
        let underReply = await arrange([makeTurn([user("u"), reply("r", "Done.")])], warnings: [nowhere])
        #expect(lead(ofWarningIn: underReply) == .follows)

        // Placed between two of an open group's members, it is a row among
        // them, touching the rows on either side.
        let between = UnplacedWarning(id: 2, text: "Rate limited", warning: ItemWarning(), afterItem: "a")
        let amongMembers = await arrange([makeTurn([tool("a"), tool("b")])], verbosity: .intent, warnings: [between])
        #expect(shape(amongMembers) == ["actions:2:open", "step:a:closed", "warning", "step:b:closed"])
        #expect(amongMembers.map(\.lead) == [.first, .continues, .besideRow, .besideRow])
        #expect(amongMembers[2].content.takesSlot)
    }

    @Test func aQuietNoteShowsAtEveryLevelAndStandsAsAReplyDoes() async throws {
        let quiet = makeItem("quiet", "systemMessage", text: "Nothing to do yet.") {
            $0.eventKind = .quietYield
            $0.raw = ["commentary": "The race run is at 40 of 100."]
        }
        let silent = makeItem("silent", "systemMessage") { $0.eventKind = .quietYield }
        var custom = TranscriptVerbosity.tools
        custom.content = .init(kind: .custom, custom: .init())
        for level in TranscriptVerbosity.allCases + [custom] {
            let blocks = await arrange([makeTurn([user("u"), tool("a"), quiet, user("u2"), silent])], verbosity: level)
            let notes = blocks.compactMap { block -> (TranscriptBlock, Notice)? in
                guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return nil }
                return (block, notice)
            }
            #expect(notes.map(\.0.id) == ["quiet", "silent"])
            // The note with words is the agent speaking; the quiet end is a row.
            #expect(notes.map(\.1.isQuietNote) == [true, false])
            let note = try #require(notes.first?.0)
            // It stands as a reply does: apart from the row above it, and
            // what follows stands apart from it as from prose.
            #expect(note.lead == .followsRow)
            #expect(!note.content.takesSlot)
            let next = try #require(blocks.first { $0.rowKey == "u2" })
            #expect(next.lead == .follows)
        }
    }

    @Test func aCallIsAStepWhetherOrNotItFailedAndAThoughtIsNot() async throws {
        let blocks = await arrange(
            [makeTurn([user("u"), tool("a"), thought("t"), tool("b", failed: true), reply("r", "Done.")])],
            verbosity: .intent)

        #expect(shape(blocks) == ["user", "actions:2:open", "step:a:closed", "thought:t", "activity", "prose0"])
        #expect(blocks.map(\.isCall) == [false, false, true, false, true, false])
    }

    @Test func anOpenGroupSaysWhichMemberIsItsLast() async throws {
        let turn = makeTurn([user("u"), tool("a"), thought("t"), tool("b"), reply("r", "Done.")])

        let open = await arrange([turn], verbosity: .intent)
        #expect(shape(open) == ["user", "actions:2:open", "step:a:closed", "thought:t", "step:b:closed", "prose0"])
        #expect(open.map(\.isLastMember) == [false, false, false, false, true, false])

        // A thought can be the last thing a group lists.
        let endsInThought = await arrange(
            [makeTurn([tool("a"), tool("b"), thought("t"), reply("r", "Done.")])], verbosity: .intent)
        #expect(shape(endsInThought) == ["actions:2:open", "step:a:closed", "step:b:closed", "thought:t", "prose0"])
        #expect(endsInThought.map(\.isLastMember) == [false, false, false, true, false])

        let group = try #require(actionGroup(open))
        let closed = await arrange([turn], opened: [group.block.id: false], verbosity: .intent)
        #expect(closed.allSatisfy { !$0.isLastMember })
    }

    @Test func aRunShowsEveryCallOfItsOwn() async {
        let steps = [tool("a"), tool("b"), tool("c", failed: true)]
        let blocks = await arrange([makeTurn([user("u")] + steps)])

        #expect(shape(blocks) == ["user", "actions:3:open", "step:a:closed", "step:b:closed", "activity"])
        #expect(failedRow(blocks, id: "c") != nil)
        let failures = ["a", "b", "c"].map { tool($0, failed: true) }
        let allFailed = await arrange([makeTurn(failures)])
        #expect(shape(allFailed) == ["actions:3:open", "activity", "activity", "activity"])
        #expect(["a", "b", "c"].allSatisfy { failedRow(allFailed, id: $0) != nil })
    }

    @Test func theSeenDividerStandsBeforeEverythingOfItsTurn() async {
        let first = makeTurn([user("u1"), reply("r1", "Done.")], id: "turn-1")
        let second = makeTurn([user("u2", turnId: "turn-2"), reply("r2", "Again.", turnId: "turn-2")], id: "turn-2")

        let blocks = await arrange([first, second], dividerTurnId: "turn-2")

        #expect(shape(blocks) == ["user", "prose0", "seen", "user", "prose0"])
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

    @Test func aNoticeOfSomethingThatFailedIsAFailureAndAConcernIsNot() {
        func system(_ id: String, _ kind: ThreadItemEventKind, exitCode: Int? = nil) -> ItemModel {
            makeItem(id, "systemMessage", text: "\(id) happened") {
                $0.eventKind = kind
                $0.exitCode = exitCode
            }
        }
        let items = [
            system("error", .error),
            system("hook-failed", .hookCompleted, exitCode: 127),
            system("attention", .warning),
            system("loop", .loopDetection),
            system("turn-limit", .turnLimit),
            system("hook-ran", .hookCompleted, exitCode: 0),
        ]
        var everything = TranscriptVerbosity.full
        everything.advanced.hookExits = .all
        everything.advanced.systemEvents = true
        let notices = Dictionary(uniqueKeysWithValues: sessionRows([makeTurn(items)], verbosity: everything).compactMap {
            row -> (String, Notice)? in
            guard case .notice(let notice) = row.content else { return nil }
            return (row.id, notice)
        })

        // What failed: an error event and a hook that exited nonzero.
        #expect(notices["error"]?.reportsFailure == true)
        #expect(notices["hook-failed"]?.reportsFailure == true)
        // A concern, where nothing has failed yet, needs the person and is
        // not a failure.
        for id in ["attention", "loop", "turn-limit"] {
            #expect(notices[id]?.needsAttention == true, "\(id) does not need attention")
            #expect(notices[id]?.reportsFailure == false, "\(id) reports a failure")
        }
        #expect(notices["hook-ran"]?.reportsFailure == false)
    }

    @Test(arguments: [TranscriptVerbosity.chat, .intent, .full])
    func aFailedTurnStatesItsErrorOnce(_ level: TranscriptVerbosity) {
        func error(_ id: String, _ text: String, turnId: String) -> ItemModel {
            makeItem(id, "systemMessage", turnId: turnId, text: text) {
                $0.eventKind = .error
                $0.status = "failed"
            }
        }
        func errorNotices(_ turns: [TurnModel]) -> [String] {
            sessionRows(turns, verbosity: level).compactMap { row in
                guard case .notice(let notice) = row.content, notice.eventKind == .error else { return nil }
                return row.id
            }
        }
        func turnFailures(_ turns: [TurnModel]) -> Int {
            sessionRows(turns, verbosity: level).filter { row in
                guard case .failure(let failure) = row.content, case .turn = failure.kind else { return false }
                return true
            }.count
        }
        let failure = TurnError(message: "The model provider is overloaded")

        // The notice of the same error that failed the turn: one entry.
        let echoed = [makeTurn([user("u"), error("e", failure.message, turnId: "turn-1")], status: "failed", error: failure)]
        #expect(errorNotices(echoed) == [])
        #expect(turnFailures(echoed) == 1)

        // An earlier, different error in the failed turn is news of its own.
        let both = [makeTurn(
            [user("u"), error("earlier", "The relay dropped a frame", turnId: "turn-1"),
             error("e", failure.message, turnId: "turn-1")], status: "failed", error: failure)]
        #expect(errorNotices(both) == ["earlier"])
        #expect(turnFailures(both) == 1)

        // A failed turn with no error notice keeps its failure.
        let alone = [makeTurn([user("u")], status: "failed", error: failure)]
        #expect(turnFailures(alone) == 1)

        // An error notice in a turn that did not fail stays.
        let completed = [makeTurn([user("u"), error("e", failure.message, turnId: "turn-1")])]
        #expect(errorNotices(completed) == ["e"])
        #expect(turnFailures(completed) == 0)
    }

    @Test func anOlderFailedTurnIsARowAndTheRetryableOneIsACard() async throws {
        let error = TurnError(message: "The model provider is overloaded")
        let afterCall = makeTurn(
            [user("u1", turnId: "turn-1"), tool("a", turnId: "turn-1")], id: "turn-1", status: "failed", error: error)
        let afterReply = makeTurn(
            [user("u2", turnId: "turn-2"), reply("r2", "Trying.", turnId: "turn-2")], id: "turn-2", status: "failed",
            error: error)
        let latest = makeTurn(
            [user("u3", turnId: "turn-3"), tool("c", turnId: "turn-3")], id: "turn-3", status: "failed", error: error)

        let blocks = await arrange([afterCall, afterReply, latest], verbosity: .intent, retryableFailureTurnId: "turn-3")
        let failures = blocks.filter { shape([$0]) == ["failure"] }
        #expect(failures.map(\.turnId) == ["turn-1", "turn-2", "turn-3"])
        // An older failure is a row: it touches a row above it and stands a
        // row's small gap under prose.
        #expect(failures.map(\.content.takesSlot) == [true, true, false])
        #expect(failures[0].lead == .besideRow)
        #expect(failures[1].lead == .follows)
        // The card Retry acts on stands apart, as a card does.
        #expect(failures[2].lead == .followsRow)
    }

    @Test func aWarningNoticeIsFoundByTheTitleItsLineShows() async throws {
        let warning = makeItem("n", "systemMessage", text: "MCP server down") {
            $0.eventKind = .warning
            $0.raw = ["warning": ["title": "Lost the tools", "hint": "Restart it"]]
        }
        let blocks = await arrange([makeTurn([user("u"), warning])], verbosity: .intent)
        let row = try #require(blocks.first { $0.rowKey == "n" })
        #expect(!TranscriptMatch.occurrences(of: "lost the tools", in: row).isEmpty)
    }

    @Test func aWarningWithNoPlaceOpensLikeARow() async throws {
        let turns = [makeTurn([user("u"), reply("r", "Done.")])]
        let placed = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "u")
        let trailing = UnplacedWarning(id: 2, text: "Slow provider", warning: ItemWarning(), afterItem: "gone")
        func openness(_ blocks: [TranscriptBlock]) -> [Bool] {
            blocks.compactMap { if case .warning(_, let isOpen) = $0.content { isOpen } else { nil } }
        }

        let folded = await arrange(turns, warnings: [placed, trailing])
        #expect(openness(folded) == [false, false])
        let ids = folded.filter { if case .warning = $0.content { true } else { false } }.map(\.id)
        #expect(ids.count == 2)

        let opened = await arrange(turns, opened: [ids[0]: true, ids[1]: true], warnings: [placed, trailing])
        #expect(openness(opened) == [true, true])

        // Find opens one as it opens any fold, and may fold it again.
        let found = await arrange(turns, opened: [ids[1]: true], findDisclosures: [ids[0]: true, ids[1]: false],
                                  warnings: [placed, trailing])
        #expect(openness(found) == [true, false])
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

    @Test func aBlocksSearchTextIsWhatItShows() async throws {
        let blocks = await arrange([
            makeTurn([user("where is the budget"), reply("r", "The **budget** lives in `dispatch`.\n\n```go\nfunc Allow() {}\n```")])
        ])

        #expect(blocks[0].searchText == "where is the budget")
        #expect(blocks[1].searchText == "The budget lives in dispatch.")
        #expect(blocks[2].searchText.contains("func Allow()"))

        // An opened thought is set as Markdown, whether it settled or its turn cut it short.
        let thought = "Check the *existing* `budget` call:\n\n- first\n- second"
        for turn in [
            makeTurn([makeItem("t", "reasoning", text: thought)]),
            makeTurn([makeItem("t", "reasoning", text: thought, status: "inProgress")], status: "interrupted"),
        ] {
            let id = try #require(await arrange([turn]).first?.id)
            let opened = try #require(await arrange([turn], findDisclosures: [id: true]).first)
            #expect(opened.searchText == "Check the existing budget call:\n\nfirst\n\nsecond")
        }
    }

    @Test func everyLevelGroupsOrdinaryCallsFromTheFirst() async throws {
        var custom = TranscriptVerbosity.tools
        custom.content = .init(kind: .custom, custom: .init(toolIntent: true, toolCalls: true))
        for level in TranscriptVerbosity.allCases + [custom] {
            for count in [1, 2, 5] {
                let calls = (0..<count).map { tool("call-\($0)") }
                let blocks = await arrange([makeTurn(calls)], verbosity: level)
                let groups = groupedActions(blocks)

                // A lone call has its count line too, so a second call
                // changes only the count.
                #expect(groups.count == 1)
                #expect(groups.first?.count == count)
                // Chat arrives closed; every other level arrives open.
                #expect(groups.first?.isOpen == (level != .chat))
                if level == .chat {
                    #expect(stepBlocks(blocks).isEmpty)
                } else {
                    #expect(stepBlocks(blocks).count == count)
                    #expect(blocks.dropFirst().allSatisfy { $0.memberOf == blocks.first?.id })
                    // Activity and Full arrive with each step opened.
                    #expect(stepBlocks(blocks).allSatisfy { $0.isOpen == level.stepDetailsOpenByDefault })
                }
            }
        }
    }

    @Test func chatShowsOneClosedGroupAndOpensItOnDemand() async throws {
        let calls = (0..<5).map { tool("call-\($0)") }
        let turn = makeTurn([user("u")] + calls + [reply("r", "Done.")])

        let closed = await arrange([turn], verbosity: .chat)

        #expect(shape(closed) == ["user", "actions:5:closed", "prose0"])
        let group = try #require(actionGroup(closed))
        #expect(group.block.id == "action-group:step:call-call-0")
        #expect(group.block.rowKey == "step:call-call-0")
        #expect(group.block.turnId == "turn-1")

        let opened = await arrange([turn], opened: [group.block.id: true], verbosity: .chat)

        #expect(shape(opened) == [
            "user", "actions:5:open", "step:call-0:closed", "step:call-1:closed", "step:call-2:closed",
            "step:call-3:closed", "step:call-4:closed", "prose0",
        ])
        #expect(stepBlocks(opened).map { $0.row.id } == calls.map(\.id))
        #expect(stepBlocks(opened).allSatisfy { !$0.isOpen })
    }

    @Test func intentShowsIntentLinesWithEveryCallClosedUntilToggled() async throws {
        let calls = [tool("a"), tool("b"), tool("c")]
        let turn = makeTurn(calls)

        let blocks = await arrange([turn], verbosity: .intent)
        let group = try #require(actionGroup(blocks))
        #expect(group.isOpen)
        #expect(stepBlocks(blocks).map { $0.row.id } == ["a", "b", "c"])
        #expect(stepBlocks(blocks).allSatisfy { !$0.isOpen })

        let member = try #require(stepBlocks(blocks).dropFirst().first)
        let toggled = await arrange([turn], opened: [member.row.key: true], verbosity: .intent)
        #expect(stepBlocks(toggled).map { $0.isOpen } == [false, true, false])

        let closed = await arrange([turn], opened: [group.block.id: false], verbosity: .intent)
        let closedGroups = groupedActions(closed)
        #expect(closedGroups.count == 1)
        #expect(closedGroups.first?.count == 3)
        #expect(closedGroups.first?.isOpen == false)
        #expect(stepBlocks(closed).isEmpty)
    }

    @Test func leadingMessagesPausesAndDayChangesKeepTheirOwnTimesWithoutExtraRows() async {
        let times = [1_000_000, 1_001_500, 1_086_400].map { Date(timeIntervalSince1970: $0) }
        let turns = times.enumerated().map { index, time in
            let id = "turn-\(index)"
            var turn = makeTurn([user("u\(index)", turnId: id)], id: id)
            turn.startedAt = time
            turn.items[0].startedAt = time
            return turn
        }
        let messages = await arrange(turns)
        #expect(shape(messages) == ["user", "user", "user"])
        #expect(messages.map(\.timestamp) == times)
    }

    @Test func groupsBreakAtProseAndDecisions() async throws {
        let first = makeTurn([tool("a"), tool("b"), reply("r", "Between."), tool("c")], id: "turn-1")
        let second = makeTurn([tool("d", turnId: "turn-2")], id: "turn-2")

        let chat = await arrange([first, second], verbosity: .chat)

        #expect(shape(chat) == [
            "actions:2:closed", "prose0", "actions:2:closed",
        ])

        let decision = makeItem("decision", "systemMessage") { $0.eventKind = .approvalDecision }
        let withDecision = makeTurn([tool("e"), decision, tool("f")])
        let intent = await arrange([withDecision], verbosity: .intent)

        #expect(shape(intent) == ["actions:1:open", "step:e:closed", "row", "actions:1:open", "step:f:closed"])
    }

    @Test func adjacentActionsShareOneDisclosureAcrossTurnsUntilTheUnreadDivider() async throws {
        func timedTurn(_ id: String, _ calls: ClosedRange<Int>, start: TimeInterval, end: TimeInterval) -> TurnModel {
            var turn = makeTurn(calls.map { tool("t\($0)", turnId: id) }, id: id)
            turn.startedAt = Date(timeIntervalSince1970: start)
            for index in turn.items.indices {
                turn.items[index].startedAt = Date(timeIntervalSince1970: start + TimeInterval(index + 1))
            }
            turn.completedAt = Date(timeIntervalSince1970: end)
            return turn
        }
        var third = timedTurn("turn-3", 6...8, start: 1_003_000, end: 1_003_300)
        third.items[0].output = "far side needle"
        let turns = [
            timedTurn("turn-1", 1...3, start: 1_000_000, end: 1_000_300),
            timedTurn("turn-2", 4...5, start: 1_001_500, end: 1_001_800),
            third,
        ]

        let whole = await arrange(turns, verbosity: .chat)
        #expect(shape(whole) == ["actions:8:closed"])
        let first = try #require(actionGroup(whole)?.block)
        let opened = await arrange(turns, opened: [first.id: true], verbosity: .chat)
        #expect(stepBlocks(opened).map(\.row.id) == (1...8).map { "t\($0)" })
        for blocks in [opened, await arrange(turns, verbosity: .intent)] {
            #expect(blocks.compactMap(\.timestamp) == turns.compactMap { $0.items.first?.startedAt })
            #expect(blocks.dropFirst().allSatisfy { $0.lead == .continues })
        }

        // The unread divider stands between two turns' stretches.
        let split = await arrange(turns, verbosity: .chat, dividerTurnId: "turn-3")
        let groups = split.compactMap { block -> (id: String, count: Int)? in
            guard let tally = block.actionTally else { return nil }
            return (block.id, tally.count)
        }
        try #require(shape(split) == ["actions:5:closed", "seen", "actions:3:closed"])
        #expect(groups[0].id == first.id)

        // Find opens the far group, which hides the matching call, and only it.
        let farGroupID = groups[1].id
        #expect(farGroupID == actionGroupID("step:call-t6"))
        let found = await arrange(turns, findDisclosures: [farGroupID: true], verbosity: .chat, dividerTurnId: "turn-3")
        #expect(found.first { $0.id == farGroupID }?.content
            == .actionGroup(ActionTally(count: 3, failed: 0, isRunning: false), isOpen: true))
        let farMembers = found.filter { $0.memberOf == farGroupID }
        #expect(stepBlocks(farMembers).map { $0.row.id } == ["t6", "t7", "t8"])
        #expect(farMembers.contains { $0.searchText.contains("far side needle") })
        #expect(!found.contains { $0.memberOf == groups[0].id })
    }

    @Test func recordedTimesArriveOnceOnTheMessageTheSplitReplyAndTheGroup() async throws {
        let sent = Date(timeIntervalSince1970: 1_000_000)
        let replied = Date(timeIntervalSince1970: 1_000_100)
        let firstCall = Date(timeIntervalSince1970: 1_000_200)
        var message = user("u")
        // Only the record's end is known for the person's message.
        message.completedAt = sent
        var answer = reply("r", "First paragraph.\n\nSecond paragraph.")
        answer.startedAt = replied
        var a = tool("a")
        a.startedAt = firstCall
        a.completedAt = firstCall.addingTimeInterval(30)
        var b = tool("b")
        b.startedAt = firstCall.addingTimeInterval(60)
        b.completedAt = firstCall.addingTimeInterval(90)

        let blocks = await arrange(
            [makeTurn([message, answer, a, b, makeItem("undated", "userMessage", text: "Later")])], verbosity: .chat)

        #expect(blocks.compactMap(\.timestamp) == [sent, replied, firstCall])
        // A reply split into Markdown rows carries its one recorded time once.
        #expect(blocks.filter { $0.timestamp == replied }.count == 1)
        let group = try #require(actionGroup(blocks))
        #expect(group.block.timestamp == firstCall)
        let undated = try #require(blocks.first { $0.rowKey == "undated" })
        #expect(undated.timestamp == nil)
    }

    @Test func membersAfterTheFirstKeepTheirClocksWhereCallsStoodAlone() async throws {
        let firstCall = Date(timeIntervalSince1970: 1_000_200)
        let secondCall = firstCall.addingTimeInterval(60)
        var a = tool("a")
        a.startedAt = firstCall
        var b = tool("b")
        b.startedAt = secondCall
        let turn = makeTurn([user("u"), a, b])

        // Tools, Activity and Full showed every call with its own clock.
        // The count line carries the first call's, so its line does not.
        for level in [TranscriptVerbosity.tools, .activity, .full] {
            let blocks = await arrange([turn], verbosity: level)
            let group = try #require(actionGroup(blocks), "\(level.rawValue)")
            #expect(group.block.timestamp == firstCall, "\(level.rawValue)")
            let members = blocks.filter { $0.memberOf == group.block.id }
            #expect(stepBlocks(members).map(\.row.id) == ["a", "b"], "\(level.rawValue)")
            #expect(members.map(\.timestamp) == [nil, secondCall], "\(level.rawValue)")
        }

        // A thought ahead of the first call keeps its own clock at Full, and
        // the first call still leaves its clock to the count line.
        let thoughtAt = firstCall.addingTimeInterval(-30)
        var ahead = thought("t")
        ahead.startedAt = thoughtAt
        let full = await arrange([makeTurn([user("u"), ahead, a, b])], verbosity: .full)
        let fullGroup = try #require(actionGroup(full))
        #expect(fullGroup.block.timestamp == firstCall)
        let fullMembers = full.filter { $0.memberOf == fullGroup.block.id }
        #expect(fullMembers.count == 3)
        #expect(!fullMembers[0].isCall)
        #expect(stepBlocks(fullMembers).map(\.row.id) == ["a", "b"])
        #expect(fullMembers.map(\.timestamp) == [thoughtAt, nil, secondCall])

        // Intent lists its calls under their count line with no clock of
        // their own.
        let blocks = await arrange([turn], verbosity: .intent)
        let group = try #require(actionGroup(blocks))
        #expect(group.block.timestamp == firstCall)
        let members = blocks.filter { $0.memberOf == group.block.id }
        #expect(members.count == 2)
        #expect(members.allSatisfy { $0.timestamp == nil })
    }

    @Test func aPlacedWarningKeepsTheClockOfTheRowItStandsOver() async throws {
        let sent = Date(timeIntervalSince1970: 1_000_000)
        let replied = Date(timeIntervalSince1970: 1_000_100)
        var message = user("u")
        message.completedAt = sent
        var answer = reply("r", "First paragraph.\n\nSecond paragraph.")
        answer.startedAt = replied
        let warning = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "u")

        let blocks = await arrange([makeTurn([message, answer])], verbosity: .chat, warnings: [warning])

        #expect(shape(blocks) == ["user", "warning", "prose0", "prose1"])
        #expect(blocks.first { $0.rowKey == "u" }?.timestamp == sent)
        #expect(blocks.first { $0.rowKey == "r" }?.timestamp == replied)
    }

    @Test func theCountLineSaysHowManyFailedAndWhetherWorkStillRuns() async throws {
        var running = tool("c")
        running.status = "inProgress"
        let working = makeTurn([user("u"), tool("a"), tool("b", failed: true), running], status: "inProgress")
        let done = makeTurn([user("u"), tool("a"), tool("b", failed: true), tool("c"), tool("d", exitCode: 1)])

        for level in TranscriptVerbosity.allCases {
            let live = try #require(actionGroup(await arrange([working], verbosity: level))?.block.actionTally)
            #expect(live == ActionTally(count: 3, failed: 1, isRunning: true))
            // A nonzero exit alone is not a failure.
            let settled = try #require(actionGroup(await arrange([done], verbosity: level))?.block.actionTally)
            #expect(settled == ActionTally(count: 4, failed: 1, isRunning: false))
        }
        // Only a group's count line has a tally.
        let blocks = await arrange([done], verbosity: .intent)
        #expect(blocks.filter { $0.actionTally != nil }.count == 1)
    }

    @Test func hookResultsAndHandedOverNotesAreCountedMembersOfTheirStretch() async throws {
        func steer(_ id: String, _ kind: SteeringKind) -> ItemModel {
            makeItem(id, "steering", text: "Keep it short.") { $0.steeringKind = kind.rawValue }
        }
        func hook(_ id: String, exitCode: Int) -> ItemModel {
            makeItem(id, "systemMessage", text: "hook output") {
                $0.eventKind = .hookCompleted
                $0.exitCode = exitCode
            }
        }
        let turn = makeTurn([
            user("u"), tool("a"), hook("hook-failed", exitCode: 127), steer("context", .hookContext),
            steer("nudge", .noToolCalls), hook("hook", exitCode: 0), steer("handoff", .noteHandoff),
            steer("reminder", .tasksDone), thought("t"), tool("b"), reply("r", "Done."),
        ])
        var level = TranscriptVerbosity.intent
        level.advanced.hookExits = .all

        let blocks = await arrange([turn], verbosity: level)

        let group = try #require(actionGroup(blocks))
        let members = blocks.filter { $0.memberOf == group.block.id }
        // Every hook result and the notes hand-over are listed among the
        // calls, in order; so are the nudge, the reminder and the thought.
        #expect(members.map(\.id) == [
            "step:call-a", "hook-failed", "context", "nudge", "hook", "handoff", "reminder", "round:round-t:reasoning",
            "step:call-b",
        ])
        // Counted: the two calls, both hook results, the hook context and the
        // notes hand-over. The failed hook counts as a failure.
        #expect(group.block.actionTally == ActionTally(count: 6, failed: 1, isRunning: false))
        #expect(blocks.last.map { shape([$0]) } == ["prose0"])

        // Closed, the group still counts them.
        let closed = await arrange([turn], opened: [group.block.id: false], verbosity: level)
        #expect(shape(closed) == ["user", "actions:6:closed", "prose0"])
    }

    @Test func aGroupKeepsItsIdWhenAnUnknownItemBeforeItsFirstCallSettles() async throws {
        // An item of a type this build does not know waits in the liveness
        // line while it runs, then settles ahead of the call.
        let running = makeItem("future", "futureItem", status: "inProgress") { $0.callId = "call-future" }
        var settled = running
        settled.status = "completed"
        for level in TranscriptVerbosity.allCases {
            let live = await arrange([makeTurn([user("u"), running, tool("b")], status: "inProgress")], verbosity: level)
            let done = await arrange([makeTurn([user("u"), settled, tool("b")])], verbosity: level)
            let before = try #require(actionGroup(live), "at \(level.rawValue)")
            let after = try #require(actionGroup(done), "at \(level.rawValue)")
            #expect(before.block.id == after.block.id, "at \(level.rawValue)")
        }
    }

    @Test func hookResultsAloneMakeAStretch() async throws {
        let turn = makeTurn([
            user("u"),
            makeItem("context", "steering", text: "Run make lint.") { $0.steeringKind = SteeringKind.hookContext.rawValue },
            makeItem("handoff", "steering", text: "Keep it short.") { $0.steeringKind = SteeringKind.noteHandoff.rawValue },
            reply("r", "Done."),
        ])

        let blocks = await arrange([turn], verbosity: .intent)

        #expect(shape(blocks) == ["user", "actions:2:open", "row", "row", "prose0"])
        let group = try #require(actionGroup(blocks))
        #expect(group.block.rowKey == "context")
        #expect(group.block.actionTally == ActionTally(count: 2, failed: 0, isRunning: false))

        // A nudge alone is no action, so it stays a row of its own.
        let nudged = makeTurn([
            user("u"),
            makeItem("nudge", "steering", text: "Keep going.") { $0.steeringKind = SteeringKind.noToolCalls.rawValue },
            reply("r", "Done."),
        ])
        #expect(shape(await arrange([nudged], verbosity: .intent)) == ["user", "row", "prose0"])
    }

    @Test func failedCallsStayInsideActionGroups() async throws {
        let calls = [tool("a"), tool("b", failed: true), tool("c")]

        let closed = await arrange([makeTurn(calls)], verbosity: .chat)
        let closedGroup = try #require(actionGroup(closed))
        #expect(closedGroup.count == 3)
        #expect(!closedGroup.isOpen)
        #expect(stepBlocks(closed).isEmpty)
        #expect(failedRow(closed, id: "b") == nil)

        let opened = await arrange([makeTurn(calls)], verbosity: .intent)
        let openedGroup = try #require(actionGroup(opened))
        #expect(openedGroup.count == 3)
        #expect(openedGroup.isOpen)
        let failed = try #require(failedRow(opened, id: "b"))
        guard case .row(_, let failedOpen) = failed.content else {
            Issue.record("the failed call stopped being its own row")
            return
        }
        #expect(!failedOpen)
        #expect(failed.memberOf == openedGroup.block.id)
        #expect(stepBlocks(opened).map { $0.row.id } == ["a", "c"])

        for (level, opens) in [(TranscriptVerbosity.tools, false), (.activity, true), (.full, true)] {
            let blocks = await arrange([makeTurn(calls)], verbosity: level)
            let group = try #require(actionGroup(blocks))
            #expect(group.count == 3 && group.isOpen)
            let failed = try #require(failedRow(blocks, id: "b"))
            #expect(failed.memberOf == group.block.id)
            guard case .row(_, let failedOpen) = failed.content else {
                Issue.record("the failed call stopped being its own row")
                return
            }
            #expect(failedOpen == opens)
            #expect(stepBlocks(blocks).map { $0.row.id } == ["a", "c"])
            #expect(stepBlocks(blocks).allSatisfy { $0.isOpen == opens })
        }

        let exitOnly = [tool("x", exitCode: 7), tool("y", exitCode: 1)]
        let grouped = await arrange([makeTurn(exitOnly)], verbosity: .chat)
        let group = try #require(actionGroup(grouped))
        #expect(group.count == 2)
        #expect(failedRow(grouped, id: "x") == nil && failedRow(grouped, id: "y") == nil)
    }

    @Test func atChatAnAgentStartThatFailedIsTheRowIntentShows() async throws {
        let turn = makeTurn([tool("a"), tool("start", "delegate", failed: true), tool("b"), tool("c")])

        let chat = await arrange([turn], verbosity: .chat)
        // It stands between two stretches and neither counts it.
        #expect(shape(chat) == ["actions:1:closed", "activity", "actions:2:closed"])
        let start = try #require(failedRow(chat, id: "start"))
        let intent = try #require(failedRow(await arrange([turn], verbosity: .intent), id: "start"))
        #expect(start.content == intent.content)
    }

    @Test(arguments: ["completed", "inProgress"])
    func atChatAHiddenAgentStartLeavesItsStretchWhole(_ status: String) async throws {
        var start = tool("start", "delegate")
        start.status = status
        let blocks = await arrange([makeTurn([tool("a"), start, tool("b")])], verbosity: .chat)
        #expect(shape(blocks) == ["actions:2:closed"])
    }

    @Test func standaloneToolRowsFollowTheirPresetDetail() async throws {
        let delegate = tool("delegate", "delegate")
        for (level, opens) in [
            (TranscriptVerbosity.tools, false), (.intent, false), (.activity, true), (.full, true),
        ] {
            let blocks = await arrange([makeTurn([delegate])], verbosity: level)
            let row = try #require(blocks.first { block in
                guard case .row(let row, _) = block.content, case .activity(let activity) = row.content
                else { return false }
                return activity.toolName == "delegate"
            })
            guard case .row(_, let open) = row.content else {
                Issue.record("the delegate stopped being its own row")
                return
            }
            #expect(open == opens)
        }
    }

    @Test func aStandaloneStepAfterAGroupDoesNotJoinItsCount() async throws {
        let unknown = makeItem("future", "futureItem")
        let calls = [tool("a"), tool("b"), unknown, tool("c")]

        let blocks = await arrange([makeTurn(calls)], verbosity: .intent)

        #expect(groupedActions(blocks).map(\.count) == [2, 1])
        #expect(stepBlocks(blocks).map { $0.row.id } == ["a", "b", "future", "c"])
    }

    @Test func theActionGroupKeepsItsIdentityWhileTheRunGrows() async throws {
        let calls = [tool("a"), tool("b"), tool("c"), tool("d"), tool("e")]
        let two = await arrange([makeTurn(Array(calls.prefix(2)))], verbosity: .chat)
        let five = await arrange([makeTurn(calls)], verbosity: .chat)

        #expect(actionGroup(two)?.block.id == actionGroup(five)?.block.id)
        #expect(actionGroup(two)?.count == 2)
        #expect(actionGroup(five)?.count == 5)
    }

    @Test func aStretchOfThoughtsAndCallsIsOneActionGroup() async throws {
        let turn = makeTurn([user("u"), thought("t1"), tool("a"), tool("b"), thought("t2"), tool("c"), reply("r", "Done.")])

        let open = await arrange([turn], verbosity: .intent)

        // The count is the calls; the thoughts are listed among them in order.
        #expect(shape(open) == [
            "user", "actions:3:open", "thought:t1", "step:a:closed", "step:b:closed", "thought:t2", "step:c:closed",
            "prose0",
        ])
        #expect(open.map(\.lead) == [
            .first, .follows, .continues, .continues, .continues, .continues, .continues, .followsRow,
        ])
        let group = try #require(actionGroup(open))
        // The header stands for its first call, whether or not a thought is shown before it.
        #expect(group.block.rowKey == stepBlocks(open).first?.row.key)
        let thoughts = open.filter { shape([$0]).first?.hasPrefix("thought") == true }
        #expect(thoughts.allSatisfy { if case .row(_, false) = $0.content { true } else { false } })

        let second = try #require(thoughts.last)
        let opened = await arrange([turn], opened: [second.id: true], verbosity: .intent)
        #expect(opened.compactMap { block -> Bool? in
            guard case .row(let row, let isOpen) = block.content, case .activity = row.content else { return nil }
            return isOpen
        } == [false, true])

        let closed = await arrange([turn], opened: [group.block.id: false], verbosity: .intent)
        #expect(shape(closed) == ["user", "actions:3:closed", "prose0"])

        // Chat shows no thoughts at all, so its group is the calls alone.
        let chat = await arrange([turn], verbosity: .chat)
        #expect(shape(chat) == ["user", "actions:3:closed", "prose0"])
        let chatOpen = await arrange([turn], opened: [try #require(actionGroup(chat)).block.id: true], verbosity: .chat)
        #expect(shape(chatOpen) == ["user", "actions:3:open", "step:a:closed", "step:b:closed", "step:c:closed", "prose0"])

        // Tools lists the same stretch under the same opened count line.
        let tools = await arrange([turn], verbosity: .tools)
        #expect(shape(tools) == shape(open))
    }

    @Test func aStretchEndsAtAnythingButAThoughtOrAnOrdinaryCall() async throws {
        let first = makeTurn([
            thought("t1"), tool("a"), reply("r", "Between."),
            thought("t2"), tool("b"), tool("f", failed: true),
            thought("t3"), tool("c"), tool("d", "delegate"),
            thought("t4"), tool("e"), makeItem("future", "futureItem"),
            thought("t5"), tool("g"), thought("t6"),
        ], id: "turn-1")
        let second = makeTurn([thought("t7", turnId: "turn-2"), tool("h", turnId: "turn-2")], id: "turn-2")
        let third = makeTurn([thought("t8", turnId: "turn-3"), reply("r3", "Thought it over.", turnId: "turn-3")], id: "turn-3")

        let blocks = await arrange([first, second, third], verbosity: .intent)

        #expect(shape(blocks) == [
            "actions:1:open", "thought:t1", "step:a:closed", "prose0",
            "actions:3:open", "thought:t2", "step:b:closed", "activity", "thought:t3", "step:c:closed", "activity",
            "actions:1:open", "thought:t4", "step:e:closed", "step:future:closed",
            "actions:2:open", "thought:t5", "step:g:closed", "thought:t6", "thought:t7", "step:h:closed",
            "thought:t8", "prose0",
        ])
        #expect(Set(blocks.map(\.id)).count == blocks.count)

        // The next turn's thought has no action and stays visible on its own.
        let group = try #require(blocks.last { $0.actionTally != nil })
        let closed = await arrange([first, second, third], opened: [group.id: false], verbosity: .intent)
        #expect(Array(shape(closed).suffix(3)) == ["actions:2:closed", "thought:t8", "prose0"])
    }

    @Test func aRedactedThoughtOfAFailedTurnJoinsItsGroup() async throws {
        let turn = makeTurn(
            [thought("t1"), tool("a"), thought("t2"), tool("b")], status: "failed", error: TurnError(message: "model call failed"))
        let blocks = await arrange([turn], verbosity: .intent)
        let thoughts = blocks.filter { block in
            guard case .row(let row, _) = block.content, case .failure(let failure) = row.content,
                  case .thought = failure.kind else { return false }
            return true
        }

        #expect(thoughts.count == 2)
        #expect(Array(shape(blocks).prefix(5)) == [
            "actions:2:open", "thought:t1", "step:a:closed", "thought:t2", "step:b:closed",
        ])
    }

    @Test func aStretchKeepsItsIdsAndWhatThePersonOpenedAsItArrives() async throws {
        func running(_ item: ItemModel) -> ItemModel {
            var item = item
            item.status = "inProgress"
            return item
        }
        let u = user("u"), t1 = thought("t1"), a = tool("a"), b = tool("b"), t2 = thought("t2"), c = tool("c")
        let arrivals: [(items: [ItemModel], shape: [String])] = [
            ([u, running(t1)], ["user"]),
            ([u, t1], ["user", "thought:t1"]),
            // A call is listed, and counted, from its start.
            ([u, t1, running(a)], ["user", "actions:1:open", "thought:t1", "step:a:closed"]),
            ([u, t1, a], ["user", "actions:1:open", "thought:t1", "step:a:closed"]),
            ([u, t1, a, b], ["user", "actions:2:open", "thought:t1", "step:a:closed", "step:b:closed"]),
            ([u, t1, a, b, running(t2)], ["user", "actions:2:open", "thought:t1", "step:a:closed", "step:b:closed"]),
            ([u, t1, a, b, t2], [
                "user", "actions:2:open", "thought:t1", "step:a:closed", "step:b:closed", "thought:t2",
            ]),
            ([u, t1, a, b, t2, running(c)], [
                "user", "actions:3:open", "thought:t1", "step:a:closed", "step:b:closed", "thought:t2", "step:c:closed",
            ]),
            ([u, t1, a, b, t2, c], [
                "user", "actions:3:open", "thought:t1", "step:a:closed", "step:b:closed", "thought:t2", "step:c:closed",
            ]),
        ]
        // The person opened the first thought as soon as it showed.
        let openedThought = try #require(sessionRows([makeTurn([t1])], verbosity: .intent).first?.key)
        // Each block's id, by what it shows, from the arrival it first showed.
        var ids: [String: String] = [:]
        var groupID: String?
        for arrival in arrivals {
            let turn = makeTurn(arrival.items, status: "inProgress")
            let blocks = await arrange([turn], opened: [openedThought: true], verbosity: .intent)
            #expect(shape(blocks) == arrival.shape)
            for (block, what) in zip(blocks, shape(blocks)) {
                let kind = what.hasPrefix("actions") ? "actions" : what
                #expect(ids[kind, default: block.id] == block.id, "\(kind) changed its id")
                ids[kind] = block.id
                if what == "thought:t1", case .row(_, let isOpen) = block.content { #expect(isOpen) }
            }
            if let group = actionGroup(blocks) {
                groupID = group.block.id
                // A group the person closed stays closed as more arrives.
                let closed = await arrange([turn], opened: [group.block.id: false], verbosity: .intent)
                #expect(actionGroup(closed)?.isOpen == false)
                #expect(shape(closed).count == 2)
            }
        }
        #expect(groupID != nil)
    }

    @Test func warningsBetweenActionGroupsStayAheadOfLaterTurns() async throws {
        let turns = [
            makeTurn([tool("a")]),
            makeTurn([tool("b", turnId: "turn-2")], id: "turn-2"),
            makeTurn([tool("c", turnId: "turn-3")], id: "turn-3"),
        ]
        let warnings = [
            UnplacedWarning(id: 1, text: "First", warning: ItemWarning(), afterItem: "a"),
            UnplacedWarning(id: 2, text: "Second", warning: ItemWarning(), afterItem: "a"),
        ]
        let closed = await arrange(turns, verbosity: .chat, warnings: warnings)
        #expect(shape(closed) == ["actions:1:closed", "warning", "warning", "actions:2:closed"])
        #expect(closed.dropFirst().prefix(2).map(\.id) == warnings.map(\.blockID))

        let open = await arrange(turns, verbosity: .intent, warnings: warnings)
        #expect(shape(open) == [
            "actions:1:open", "step:a:closed", "warning", "warning", "actions:2:open", "step:b:closed", "step:c:closed",
        ])
    }

    @Test func aWarningAfterAThoughtFollowsItOrTheGroupThatHidesIt() async throws {
        var b = tool("b")
        b.position = ThreadItemPosition(entry: 5)
        let turn = makeTurn([user("u"), thought("t1"), tool("a"), thought("t2"), b, reply("r", "Done.")])
        let warning = UnplacedWarning(id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: "t2")

        let open = await arrange([turn], verbosity: .intent, warnings: [warning])
        #expect(shape(open) == [
            "user", "actions:2:open", "thought:t1", "step:a:closed", "thought:t2", "warning", "step:b:closed", "prose0",
        ])
        // The call under the warning keeps where it came from.
        #expect(open.first { shape([$0]) == ["step:b:closed"] }?.position == b.position)

        let group = try #require(actionGroup(open))
        // Between two of the group's members, the warning stands among them.
        #expect(open[5].memberOf == group.block.id)

        let closed = await arrange([turn], opened: [group.block.id: false], verbosity: .intent, warnings: [warning])
        #expect(shape(closed) == ["user", "actions:2:closed", "warning", "prose0"])
        #expect(closed[2].memberOf == nil)
    }

    @Test func findOpensTheGroupThatHidesItsMatch() async throws {
        let calls = [tool("a"), tool("b"), tool("c")]
        let closed = await arrange([makeTurn(calls)], verbosity: .chat)
        let group = try #require(actionGroup(closed))
        #expect(group.block.searchText.isEmpty)

        let found = await arrange(
            [makeTurn(calls)], findDisclosures: [group.block.id: true], verbosity: .chat)

        #expect(actionGroup(found)?.isOpen == true)
        #expect(stepBlocks(found).count == 3)
    }

    @Test func toolsActivityAndFullKeepTheCountLineOpened() async throws {
        let calls = [tool("a"), tool("b"), tool("c"), tool("d"), tool("e")]
        let thought = makeItem("thought", "reasoning", text: "Check the parser") { $0.roundId = "round-1" }
        let turn = makeTurn([thought] + calls)

        for (level, open) in [
            (TranscriptVerbosity.tools, false), (.activity, true), (.full, true),
        ] {
            let blocks = await arrange([turn], verbosity: level)
            #expect(groupedActions(blocks).map(\.count) == [5])
            #expect(groupedActions(blocks).allSatisfy { $0.isOpen })
            #expect(stepBlocks(blocks).map { $0.row.id } == calls.map(\.id))
            #expect(stepBlocks(blocks).allSatisfy { $0.isOpen == open })
        }

        let full = await arrange([turn], verbosity: .full)
        let reasoning = full.first { block in
            guard case .row(let row, _) = block.content, case .activity(let activity) = row.content else {
                return false
            }
            return activity.family == .reasoning
        }
        guard case .row(_, let reasoningOpen) = reasoning?.content else {
            Issue.record("Full did not show the recorded reasoning")
            return
        }
        #expect(reasoningOpen)
    }

    @Test func customToolLevelsKeepTheStepsTheyAskedFor() async throws {
        let calls = [tool("a"), tool("b"), tool("c")]
        var custom = TranscriptVerbosity.tools
        custom.content = .init(kind: .custom, custom: .init())
        custom.content.custom?.toolIntent = true

        let closed = await arrange([makeTurn(calls)], verbosity: custom)
        #expect(groupedActions(closed).map(\.count) == [3])
        #expect(groupedActions(closed).allSatisfy { $0.isOpen })
        #expect(stepBlocks(closed).map { $0.row.id } == ["a", "b", "c"])
        #expect(stepBlocks(closed).allSatisfy { !$0.isOpen })

        custom.content.custom?.expandByDefault = true
        let open = await arrange([makeTurn(calls)], verbosity: custom)
        #expect(stepBlocks(open).allSatisfy { $0.isOpen })
    }

    @Test func aFailedCallAtCustomWithIntentAndCallsOffIsTheCountedRowIntentShows() async throws {
        var custom = TranscriptVerbosity.tools
        custom.content = .init(kind: .custom, custom: .init(toolIntent: false, toolCalls: false))
        var settled = tool("settled")
        settled.description = "Read the notes"
        var failed = tool("failed", "shell", failed: true)
        failed.description = "Run the checks"
        let unstated = tool("unstated")
        let turn = makeTurn([settled, failed, unstated])

        let blocks = await arrange([turn], verbosity: custom)

        // The settled call with an intent stays hidden; the one that states
        // none stays the bare call.
        #expect(actionGroup(blocks)?.block.actionTally == ActionTally(count: 2, failed: 1, isRunning: false))
        #expect(stepBlocks(blocks).map { $0.row.id } == ["unstated"])
        guard case .activity(let bare)? = stepBlocks(blocks).first?.row.content else { Issue.record(); return }
        #expect(!bare.intentOnly)
        let shown = try #require(failedRow(blocks, id: "failed"))
        let intent = try #require(failedRow(await arrange([turn], verbosity: .intent), id: "failed"))
        #expect(shown.content == intent.content)
    }

    @Test func imagesFromACallDoNotBecomeExtraActions() async throws {
        var screenshot = tool("shot", "screenshot")
        screenshot.outputImages = [ItemImage(src: "/doc/image?1")]
        let blocks = await arrange([makeTurn([screenshot, tool("read")])], verbosity: .chat)

        #expect(actionGroup(blocks)?.count == 2)
    }
}
