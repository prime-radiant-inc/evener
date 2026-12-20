import AppWireTypes
import EvenerCore
import EvenerDesign
import Testing
@testable import EvenerUI

struct NoticeWordsTests {
    /// A system notice, as the transcript's rows make it from the item.
    private func notice(_ kind: ThreadItemEventKind, text: String, exitCode: Int? = nil) throws -> Notice {
        var item = ItemModel(id: "notice", turnId: "turn", type: "systemMessage")
        item.eventKind = kind
        item.exitCode = exitCode
        item.text = text
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        return try #require(rows.compactMap { row -> Notice? in
            guard case .notice(let notice) = row.content else { return nil }
            return notice
        }.first)
    }

    /// A failed hook carries the failed mark whether or not it printed
    /// anything, so its stretch's count of failures matches its members.
    @Test func aFailedHookCarriesTheFailedMarkWhetherOrNotItPrinted() throws {
        let printed = NoticeWords(try notice(.hookCompleted, text: "PostToolUse hook x command exit 127", exitCode: 127))
        #expect(printed.opens)
        #expect(printed.mark == .failed)

        let silent = NoticeWords(try notice(.hookCompleted, text: "", exitCode: 1))
        #expect(!silent.opens)
        #expect(silent.mark == .failed)

        // A notice that reports no failure has no mark.
        #expect(NoticeWords(try notice(.interrupted, text: "Stopped by the person.")).mark == nil)
    }

    /// A long system prompt opens its text under the line that names it; a
    /// long notice of another kind opens in its own line.
    @Test func aLongPromptOpensUnderItsLine() throws {
        let long = String(repeating: "word ", count: 40)
        // The rows leave a prompt out unless the person shows prompt events,
        // so one is made from a notice they keep.
        var promptNotice = try notice(.turnUncertain, text: long)
        promptNotice.eventKind = .systemPrompt
        promptNotice.event = .other(kind: .systemPrompt, text: long)
        let prompt = NoticeWords(promptNotice)
        #expect(prompt.opens)
        #expect(!prompt.opensInPlace)
        #expect(prompt.folded != nil)

        let other = NoticeWords(try notice(.turnUncertain, text: long))
        #expect(other.opensInPlace)
        #expect(other.folded == nil)
    }

    /// The menu on a long notice that opens in its own line is given the
    /// whole notice, trimmed and word for word; a short notice and a notice
    /// whose text opens under its line give it nothing.
    @Test func onlyALongNoticeOpeningInItsLineGivesItsWholeTextToTheMenu() throws {
        let words = String(repeating: "Run `make lint` on **every** file. ", count: 8)
            .trimmingCharacters(in: .whitespaces)
        let long = NoticeWords(try notice(.turnUncertain, text: "\n  " + words + "  \n"))
        #expect(long.wholeText == words)

        #expect(NoticeWords(try notice(.interrupted, text: "Stopped by the person.")).wholeText == nil)

        var promptNotice = try notice(.turnUncertain, text: words)
        promptNotice.eventKind = .systemPrompt
        promptNotice.event = .other(kind: .systemPrompt, text: words)
        #expect(NoticeWords(promptNotice).wholeText == nil)

        let hook = NoticeWords(try notice(.hookCompleted, text: "PostToolUse hook x command exit 127", exitCode: 127))
        #expect(hook.opens)
        #expect(hook.wholeText == nil)
    }
}
