import EvenerCore
import Testing
@testable import EvenerUI

struct EvidenceActionsTests {
    @Test(arguments: [true, false], [#"\n"#, #"\r\n"#])
    func copyingANewlineOnlyEditIdentifiesTheUnterminatedSide(_ addsNewline: Bool, escapedEnding: String) throws {
        var item = ItemModel(id: "edit", turnId: "turn", type: "commandExecution")
        item.toolName = "edit_file"
        item.argumentsJSON = addsNewline
            ? #"{"file_path":"a.txt","edits":[{"old_string":"line","new_string":"line\#(escapedEnding)"}]}"#
            : #"{"file_path":"a.txt","edits":[{"old_string":"line\#(escapedEnding)","new_string":"line"}]}"#
        let evidence = ToolEvidence(item)
        guard case .edit(_, let diff, let stats) = evidence else { Issue.record("missing edit evidence"); return }
        #expect(stats == DiffStats(added: 1, removed: 1))
        let note = try #require(diff.lines.first { $0.kind == .noNewlineMarker })
        let actions = EvidenceActions(evidence, item: item)
        let shared = try #require(actions.share)
        #expect(actions.copies.contains { $0.text == shared })
        let rows = shared.split(separator: "\n").dropFirst(2).map(String.init)
        #expect(rows == (addsNewline ? ["-line", note.text, "+line"] : ["-line", "+line", note.text]))
    }

    @Test func aRecordedWriteCopiesItsReceiptVerbatim() {
        let path = "notes.md"
        let content = "# Notes\n"
        let receipt = "Wrote notes.md.\n"
        var item = ItemModel(id: "write", turnId: "turn", type: "commandExecution")
        item.toolName = "write_file"
        item.output = receipt
        let evidence = ToolEvidence.written(path: path, content: content)
        let actions = EvidenceActions(evidence, item: item)
        #expect(actions.copies.map(\.text) == [path, content, receipt])
        #expect(actions.share == content)

        item.error = "The write failed."
        let failed = EvidenceActions(evidence, item: item)
        #expect(!failed.copies.map(\.text).contains(receipt))
    }

    @Test func aPatternedSearchOffersItsFolderToCopy() {
        func copies(tool: String, arguments: String) -> [String] {
            var item = ItemModel(id: "search", turnId: "turn", type: "commandExecution")
            item.toolName = tool
            item.argumentsJSON = arguments
            item.output = "a.go:1:TODO\n"
            return EvidenceActions(ToolEvidence(item), item: item).copies.map(\.text)
        }
        #expect(copies(tool: "grep", arguments: #"{"pattern":"TODO","path":"agent"}"#) == ["TODO", "agent", "a.go:1:TODO"])
        // With no pattern the folder is the page's subject, copied from there.
        #expect(copies(tool: "list_dir", arguments: #"{"path":"agent"}"#) == ["a.go:1:TODO"])
    }
}
