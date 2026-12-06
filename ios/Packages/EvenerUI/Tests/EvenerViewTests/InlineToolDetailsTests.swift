import AppWireTypes
import EvenerCore
import Testing
@testable import EvenerUI

@MainActor
struct InlineToolDetailsTests {
    @Test func anExpandedCallKeepsUserFieldsAndShowsTheStructuredResultOnce() {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "project__lookup"
        item.argumentsJSON = #"{"intent":"Read the record","key":"a","query":{"scope":"local"}}"#
        item.output = #"{"status":"ready","score":3}"#
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: "Read the record", completed: true)
        #expect(details.arguments == .object(["key": "a", "query": .object(["scope": "local"])]))
        #expect(details.result == [.value(.object(["status": "ready", "score": 3]))])
        #expect(details.submittedSource == nil)

        item.argumentsJSON = #"{"intent":{"action":"compare"}}"#
        let unknownIntent = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(unknownIntent.arguments == .object(["intent": .object(["action": "compare"])]))
    }

    @Test func workspacePathsDistinguishCallsOnDifferentFilesWithTheSameName() throws {
        func readTarget(_ path: String) throws -> String? {
            var item = ItemModel(id: "read", turnId: "turn", type: "commandExecution")
            item.toolName = "read_file"
            item.argumentsJSON = #"{"file_path":"\#(path)"}"#
            let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
            let activity = try #require(rows.compactMap { row -> Activity? in
                guard case .activity(let activity) = row.content else { return nil }
                return activity
            }.first)
            return StepWords(activity, cwd: "/work/app").target
        }
        #expect(try readTarget("/work/app/api/config.json") == "api/config.json")
        #expect(try readTarget("/work/app/loader/config.json") == "loader/config.json")
        #expect(try readTarget("/work/app-debug/config.json") == "/work/app-debug/config.json")
    }

    @Test func aWriteShowsItsExactSubmittedSourceOnlyWhenCompleted() {
        let source = #"{"answer":[3,1]}"# + "\n"
        var item = ItemModel(id: "write", turnId: "turn", type: "commandExecution")
        item.toolName = "write_file"
        item.argumentsJSON = #"{"file_path":"Fixtures/example.json","content":"{\"answer\":[3,1]}\n"}"#
        item.output = "Wrote Fixtures/example.json."
        let started = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: false)
        #expect(started.submittedSource == nil)
        #expect(started.arguments == nil)
        let finished = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(finished.submittedSource == source)
        #expect(finished.result.isEmpty)
    }

    @Test func aFileEditPreviewsTheChangedLinesOrTheDiagnostic() {
        var item = ItemModel(id: "edit", turnId: "turn", type: "commandExecution")
        item.toolName = "edit_file"
        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"before","new_string":"after"}]}"#
        item.output = "Applied 1 edit to example.json."
        let finished = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(finished.changes == "-before\n+after")
        #expect(finished.result.isEmpty)

        item.output = nil
        item.error = "The file changed before this edit."
        let failed = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: false)
        #expect(failed.changes == nil)
        #expect(failed.isError)
        #expect(!failed.result.isEmpty)
    }
}
