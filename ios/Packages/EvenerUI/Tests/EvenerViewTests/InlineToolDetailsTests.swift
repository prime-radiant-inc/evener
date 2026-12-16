import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import SwiftUI
import Testing
@testable import EvenerUI

@MainActor
struct InlineToolDetailsTests {
    private func completedActivity(_ item: ItemModel) throws -> Activity {
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        return try #require(rows.compactMap { row -> Activity? in
            guard case .activity(let activity) = row.content else { return nil }
            return activity
        }.first)
    }

    @Test func expandedMessagesAndNotesGrowPastTheGenericPreview() throws {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        func height(_ item: ItemModel) throws -> CGFloat {
            let activity = try completedActivity(item)
            let view = VStack { InlineToolPreview(activity: activity, scope: session.scope) }
                .frame(width: 280).environment(app)
            return try #require(ImageRenderer(content: view).uiImage).size.height
        }

        var send = ItemModel(id: "send", turnId: "turn", type: "commandExecution")
        send.toolName = "delegate_send"
        send.argumentsJSON = #"{"to":"local:w","input_mode":"queue","input":[{"type":"text","text":"m"},{"type":"file","name":"a.txt"}]}"#
        let oneFile = try height(send)
        send.argumentsJSON = #"{"to":"local:w","input_mode":"queue","input":[{"type":"text","text":"m"},{"type":"file","name":"a.txt"},{"type":"file","name":"b.txt"}]}"#
        #expect(try height(send) > oneFile)

        send.argumentsJSON = #"{"to":"dlg_w","content":"m"}"#
        let updates: JSONValue = [["output": "u1", "action": "update"], ["output": "u2", "action": "update"]]
        send.raw = ["earlier_results": updates, "action": "started"]
        let twoUpdates = try height(send)
        send.raw = ["earlier_results": updates, "action": "completed", "output": "r3"]
        #expect(try height(send) > twoUpdates)

        var note = ItemModel(id: "note", turnId: "turn", type: "commandExecution")
        note.toolName = "notes_agent_set"
        let paragraph = String(repeating: "item ", count: 32)
        note.raw = ["agentNote": .string(paragraph)]
        let shortNote = try height(note)
        note.raw = ["agentNote": .string(paragraph + paragraph)]
        #expect(try height(note) > shortNote)
    }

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
            return try StepWords(completedActivity(item), cwd: "/work/app").target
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

    @Test func aFileEditPreviewsTheChangedLinesOrTheDiagnostic() throws {
        var item = ItemModel(id: "edit", turnId: "turn", type: "commandExecution")
        item.toolName = "edit_file"
        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"before","new_string":"after"}]}"#
        item.output = "Applied 1 edit to example.json."
        let finished = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(finished.changes == "-before\n+after")
        #expect(finished.result.isEmpty)
        let diff = try #require(finished.diff)
        #expect(diff.lines.map { $0.kind } == [.removed, .added])
        #expect(diff.lines.map { $0.text } == ["before", "after"])
        #expect(diff.added == 1)
        #expect(diff.removed == 1)
        #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })

        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"-- old\n","new_string":"++ new\n"}]}"#
        guard case .edit(let path, let evidence, _) = ToolEvidence(item) else { Issue.record("missing edit"); return }
        #expect(evidence.files.map(\.path) == [path])
        #expect(evidence.files.first?.rows.map(\.kind) == [.removed, .added])
        let preview = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(preview.diff?.lines.map(\.text) == ["-- old", "++ new"])

        let longLine = String(repeating: "a", count: 4096)
        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"before","new_string":"\#(longLine)"}]}"#
        let longEdit = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let added = try #require(longEdit.diff?.lines.last)
        #expect(added.text.count <= 321)
        #expect(longEdit.changes?.contains(longLine) == true)

        item.output = nil
        item.error = "The file changed before this edit."
        let failed = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: false)
        #expect(failed.changes == nil)
        #expect(failed.diff == nil)
        #expect(failed.isError)
        #expect(!failed.result.isEmpty)
    }

    @Test func aReadPreviewsTheNumberedLinesTheToolReturned() throws {
        var item = ItemModel(id: "read", turnId: "turn", type: "commandExecution")
        item.toolName = "read_file"
        item.argumentsJSON = #"{"file_path":"config/harbor.yaml"}"#
        item.output = "17\tdeadletter:\n18\t  retention: 168h\n19\t  max_per_endpoint: 5000\n\n[lines 17-19/19 (EOF)]\n"
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let read = try #require(details.read)
        #expect(read.lines.map(\.number) == [17, 18, 19])
        #expect(read.lines.map(\.text) == ["deadletter:", "  retention: 168h", "  max_per_endpoint: 5000"])
        #expect(read.hiddenCount == 0)
        #expect(read.lineRange == 17...19)
        #expect(details.result.isEmpty)

        item.output = "17\tfirst\n17\trepeated\n19\tlast\n"
        let irregular = try #require(InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true).read)
        #expect(irregular.lines.map(\.number) == [17, 17, 19])
        #expect(irregular.lineRange == nil)
    }

    @Test func anUnnumberedReadKeepsItsRecordedResultInsteadOfInventingLineNumbers() {
        var item = ItemModel(id: "read", turnId: "turn", type: "commandExecution")
        item.toolName = "read_file"
        item.argumentsJSON = #"{"file_path":"notes.md"}"#
        for output in ["alpha\nbeta\n", "+5\tnot a numbered read\n"] {
            item.output = output
            let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
            #expect(details.read == nil)
            #expect(details.result == [.literal(output)])
        }
    }

    @Test func aLongReadPreviewKeepsItsLineNumbersAndSaysHowManyLinesItHeldBack() throws {
        var item = ItemModel(id: "read", turnId: "turn", type: "commandExecution")
        item.toolName = "read_file"
        item.argumentsJSON = #"{"file_path":"long.txt"}"#
        item.output = (1...10).map { "\($0)\tline \($0)" }.joined(separator: "\n") + "\n"
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let read = try #require(details.read)
        #expect(read.lines.map(\.number) == Array(1...8))
        #expect(read.hiddenCount == 2)

        let longLine = String(repeating: "a", count: 4096)
        item.output = "1\t\(longLine)\n"
        let longRead = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let first = try #require(longRead.read?.lines.first)
        #expect(first.text.count <= 321)
        #expect(first.text.hasPrefix(longLine.prefix(300)))
    }

    @Test func aPurePatchAdditionCountsAddedLinesAcrossScopes() throws {
        var item = ItemModel(id: "patch", turnId: "turn", type: "commandExecution")
        item.toolName = "apply_patch"
        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5,0 +6,2 @@\n+one\n+two\n*** End Patch\n"}"#
        item.output = "Applied."
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let diff = try #require(details.diff)
        #expect(diff.lines.map(\.kind) == [.added, .added])
        #expect(diff.added == 2 && diff.removed == 0)
        #expect(diff.lines.allSatisfy { $0.newNumber == nil })

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5,0 +6 @@\n+first\n@@ -5,0 +6 @@\n+again\n@@ -7,0 +8 @@\n+last\n*** End Patch\n"}"#
        let hunks = try #require(InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true).diff)
        #expect(hunks.lines.map(\.text) == ["first", "again", "last"])
        #expect(hunks.added == 3 && hunks.removed == 0)
        #expect(hunks.lines.allSatisfy { $0.newNumber == nil })
    }

    @Test func aPatchReplacementKeepsAddedAndRemovedLinesDistinct() throws {
        var item = ItemModel(id: "patch", turnId: "turn", type: "commandExecution")
        item.toolName = "apply_patch"
        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5 +6 @@\n-old\n+new\n*** End Patch\n"}"#
        item.output = "Applied."
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let diff = try #require(details.diff)
        #expect(diff.lines.map(\.kind) == [.removed, .added])
        #expect(diff.added == 1 && diff.removed == 1)
        #expect(diff.lines.map(\.text) == ["old", "new"])
        #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
    }

    @Test func aPatchKeepsTheHeadersThatIdentifyItsFilesAndOperations() throws {
        var item = ItemModel(id: "patch", turnId: "turn", type: "commandExecution")
        item.toolName = "apply_patch"
        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+uno\n*** Update File: b.txt\n@@\n-two\n+dos\n*** End Patch\n"}"#
        item.output = "applied patch to:\nM a.txt\nM b.txt"
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(details.diff == nil)
        let changes = try #require(details.changes)
        #expect(changes.contains("a.txt"))
        #expect(changes.contains("b.txt"))

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Add File: created.txt\n+one\n*** End Patch\n"}"#
        item.output = "applied patch to:\nA created.txt"
        let added = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(added.diff == nil)
        #expect(added.changes == "*** Add File: created.txt\n+one")

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: before.txt\n*** Move to: after.txt\n@@\n-one\n+two\n*** End Patch\n"}"#
        item.output = "applied patch to:\nR before.txt -> after.txt"
        let moved = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(moved.diff == nil)
        #expect(moved.changes == "*** Update File: before.txt\n*** Move to: after.txt\n-one\n+two")
    }

    @Test func aShellPreviewsItsRecordedExitAndDurationWithoutTurningANonzeroExitIntoAToolFailure() throws {
        var item = ItemModel(id: "shell", turnId: "turn", type: "commandExecution")
        item.toolName = "shell"
        item.argumentsJSON = #"{"command":"test -f agent/missing.go"}"#
        item.output = "missing\n[exit 1]"
        item.exitCode = 1
        item.startedAt = Date(timeIntervalSince1970: 10)
        item.completedAt = Date(timeIntervalSince1970: 10.28)
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let command = try #require(details.command)
        #expect(command.exitCode == 1)
        #expect(command.output.text == "missing")
        #expect(abs(try #require(command.duration) - 0.28) < 0.001)
        #expect(!details.isError)
        #expect(details.result.isEmpty)
    }

    @Test func aShellPreviewKeepsItsAnsiAndLeavesAFailedCallToTheStructuredError() throws {
        var item = ItemModel(id: "shell", turnId: "turn", type: "commandExecution")
        item.toolName = "shell"
        item.argumentsJSON = #"{"command":"printf boom"}"#
        item.output = "\u{1B}[31mboom\u{1B}[0m\n[exit 0]"
        item.exitCode = 0
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        let command = try #require(details.command)
        #expect(command.output.text.contains("\u{1B}[31m"))
        #expect(command.duration == nil)
        #expect(details.result.isEmpty)

        item.error = "The command could not start."
        let failed = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        #expect(failed.command == nil)
        #expect(failed.isError)
        #expect(!failed.result.isEmpty)
    }

    @Test func aToolWithNoFriendlierTitleDoesNotRepeatItsNameAsItsTarget() throws {
        func activity(summaryTarget: String) throws -> Activity {
            var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
            item.toolName = "memory_write"
            item.outlineMeta = .init(summaryTarget: summaryTarget)
            return try completedActivity(item)
        }
        let same = try activity(summaryTarget: "memory_write")
        #expect(StepWords(same, cwd: nil).inputTarget(same) == nil)
        let different = try activity(summaryTarget: "notes/today.md")
        #expect(StepWords(different, cwd: nil).inputTarget(different) == "notes/today.md")
    }
}
