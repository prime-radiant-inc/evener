import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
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

    private func details(_ item: ItemModel, completed: Bool = true, intent: String? = nil) -> InlineToolDetails {
        InlineToolDetails(item, summary: ToolSummary(item), intent: intent, completed: completed)
    }

    /// The words of each line a preview shows.
    private func texts(_ preview: CallPreviewLines?) -> [String]? {
        preview?.lines.map { String($0.text.characters) }
    }

    private func call(_ toolName: String, arguments: String? = nil, output: String? = nil) -> ItemModel {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = toolName
        item.argumentsJSON = arguments
        item.output = output
        return item
    }

    /// An MCP call that returned `result`, or failed with it.
    private func lookup(_ result: String, failed: Bool) -> ItemModel {
        guard failed else { return call("project__lookup", output: result) }
        var item = call("project__lookup")
        item.error = "[MCP Error] " + result
        return item
    }

    /// How tall an opened call's preview is drawn.
    private func height(_ item: ItemModel) throws -> CGFloat {
        try picture(item).size.height
    }

    /// How far down two calls' previews are first drawn differently; nil
    /// when they are drawn alike.
    private func firstDifference(_ first: ItemModel, _ second: ItemModel) throws -> Int? {
        let a = try #require(picture(first).cgImage)
        let b = try #require(picture(second).cgImage)
        try #require(a.width == b.width && a.height == b.height && a.bytesPerRow == b.bytesPerRow)
        let aPixels = try #require(a.dataProvider?.data as Data?)
        let bPixels = try #require(b.dataProvider?.data as Data?)
        return zip(aPixels, bPixels).enumerated().first { $0.element.0 != $0.element.1 }.map { $0.offset / a.bytesPerRow }
    }

    /// An opened call's preview as it is drawn.
    private func picture(_ item: ItemModel) throws -> UIImage {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        let activity = try completedActivity(item)
        let details = InlineToolDetails(
            activity.item, summary: activity.summary, intent: activity.intent,
            completed: activity.state == .completed, scope: session.scope)
        let view = VStack { InlineToolPreview(activity: activity, details: details, scope: session.scope) }
            .frame(width: 280).environment(app)
        return try drawnPicture(of: view)
    }

    @Test func expandedMessagesAndNotesGrowPastTheGenericPreview() throws {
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

    @Test func aPreviewCutToTwoResultsHasOneMoreLineThanOneThatFits() throws {
        // What an MCP tool returns: one block of text for each result.
        func result(_ words: [String]) -> ItemModel {
            let blocks = words.map { #"{"type":"text","text":"\#($0)"}"# }.joined(separator: ",")
            return call("project__lookup", output: #"{"content":[\#(blocks)],"isError":false}"#)
        }
        let cut = result(["one", "two", "three"])
        #expect(details(cut).result.count == 3)
        let fits = try height(result(["one", "two"]))
        #expect(try height(cut) > fits)
        // However many it leaves out, one line says so.
        #expect(try height(result(["one", "two", "three", "four", "five"])) == height(cut))
    }

    /// The entries past the third are not drawn, so a preview cut to three
    /// is taller than one that holds just three only by the line that says so.
    @Test(arguments: [
        (fits: #"{"a":1,"b":2,"c":3}"#, cut: #"{"a":1,"b":2,"c":3,"d":4}"#),
        (fits: #"{"counts":[1,2,3]}"#, cut: #"{"counts":[1,2,3,4]}"#),
    ])
    func onlyAPreviewThatLeavesEntriesOutDrawsALineForThem(_ output: (fits: String, cut: String)) throws {
        let fits = try height(call("project__lookup", output: output.fits))
        #expect(try height(call("project__lookup", output: output.cut)) > fits)
    }

    /// A failure that is not all words, as the MCP client records a tool
    /// error whose text is an object, is cut where a success is.
    @Test func aFailedResultThatIsNotWordsIsCutAsASuccessIs() throws {
        func fields(_ count: Int) -> String {
            "{" + (1...count).map { #""f\#($0)":\#($0)"# }.joined(separator: ",") + "}"
        }
        func failure(_ count: Int) -> ItemModel {
            var item = call("project__lookup")
            item.error = "[MCP Error] " + fields(count)
            return item
        }
        let failed = details(failure(4))
        #expect(failed.isError)
        #expect(failed.preview == nil)
        #expect(failed.result.count == 1)
        let cut = try height(failure(4))
        #expect(try height(failure(3)) < cut)
        // However many it leaves out, one line says so.
        #expect(try height(failure(12)) == cut)
        #expect(try height(call("project__lookup", output: fields(4))) == cut)
    }

    /// A report and a link to its file are not all words. Changing a line
    /// changes the drawn preview only if the preview shows that line.
    @Test func aFailedCallsReportBesideAFileShowsItsEndAndASuccessfulCallsItsStart() throws {
        func report(first: String = "opening", last: String = "closing", failed: Bool) -> ItemModel {
            let lines = [first] + (2...39).map { "line \($0) of the report" } + [last]
            let file = #"{"type":"resource_link","uri":"file:///tmp/report.txt"}"#
            return lookup((lines + [file]).joined(separator: "\n"), failed: failed)
        }
        for failed in [true, false] {
            let opened = details(report(failed: failed))
            #expect(opened.isError == failed)
            #expect(opened.preview == nil)
            #expect(opened.result.count == 2)
        }
        let failure = report(failed: true)
        #expect(try firstDifference(failure, report(first: "changed", failed: true)) == nil)
        #expect(try firstDifference(failure, report(last: "changed", failed: true)) != nil)
        let success = report(failed: false)
        #expect(try firstDifference(success, report(first: "changed", failed: false)) != nil)
        #expect(try firstDifference(success, report(last: "changed", failed: false)) == nil)
    }

    /// Each error stands where the preview would otherwise leave it out, so
    /// changing its words changes what is drawn. A call that did not fail
    /// leaves it out as before.
    @Test(arguments: [
        #"{"results":[{"title":"a"},{"title":"b"},{"title":"c"},{"title":"d","error":"WORDS"}]}"#,
        #"{"results":[{"title":"a","status":"failed","error":"WORDS"}]}"#,
        // The item that holds the error keeps its name.
        #"{"results":[{"title":"a"},{"title":"b"},{"title":"c"},{"title":"WORDS","error":"d"}]}"#,
        #"{"outer":{"a":1,"inner":{"stderr":"WORDS"}}}"#,
        #"[{"title":"a"},{"title":"b"},{"title":"c"},{"title":"d","message":"WORDS"}]"#,
    ])
    func aFailedCallsNestedErrorIsDrawn(_ result: String) throws {
        func item(_ words: String, failed: Bool) -> ItemModel {
            lookup(result.replacingOccurrences(of: "WORDS", with: words), failed: failed)
        }
        #expect(try firstDifference(item("first", failed: true), item("other", failed: true)) != nil)
        #expect(try firstDifference(item("first", failed: false), item("other", failed: false)) == nil)
    }

    /// Changing a field's value changes the drawn preview from the field's
    /// own place down, and not at all when the preview leaves the field out.
    @Test func aFailedCallsStructuredResultShowsWhatWentWrongFirst() throws {
        func place(of field: String, in fields: [String: String], failed: Bool) throws -> Int? {
            func result(_ fields: [String: String]) throws -> ItemModel {
                lookup(String(decoding: try JSONEncoder().encode(fields), as: UTF8.self), failed: failed)
            }
            var changed = fields
            changed[field] = "changed"
            return try firstDifference(result(fields), result(changed))
        }
        let one = ["attempt": "1", "code": "500", "duration": "3", "error": "disk full"]
        let failedError = try #require(try place(of: "error", in: one, failed: true))
        let failedAttempt = try #require(try place(of: "attempt", in: one, failed: true))
        #expect(failedError < failedAttempt)
        #expect(try place(of: "duration", in: one, failed: true) == nil)
        #expect(try place(of: "duration", in: one, failed: false) != nil)
        #expect(try place(of: "error", in: one, failed: false) == nil)

        let all = ["attempt": "1", "error": "disk full", "message": "not saved", "stderr": "no space"]
        let error = try #require(try place(of: "error", in: all, failed: true))
        let stderr = try #require(try place(of: "stderr", in: all, failed: true))
        let message = try #require(try place(of: "message", in: all, failed: true))
        #expect(error < stderr)
        #expect(stderr < message)
        let recordedMessage = try #require(try place(of: "message", in: all, failed: false))
        let recordedError = try #require(try place(of: "error", in: all, failed: false))
        #expect(recordedMessage < recordedError)
        #expect(try place(of: "stderr", in: all, failed: false) == nil)
    }

    @Test func anExpandedCallShowsTheStructuredResultOnce() {
        let item = call(
            "project__lookup", arguments: #"{"intent":"Read the record","key":"a","query":{"scope":"local"}}"#,
            output: #"{"status":"ready","score":3}"#)
        let lookup = details(item, intent: "Read the record")
        #expect(lookup.result == [.value(.object(["status": "ready", "score": 3]))])
        #expect(lookup.preview == nil)
    }

    @Test func aCallWithNoFileOrCommandToNameKeepsTheArgumentsItsLineDoesNotGive() {
        // An MCP tool's arguments, less the intent its row already states.
        let mcp = call(
            "project__lookup", arguments: #"{"intent":"Read the record","key":"a","query":{"scope":"local"}}"#,
            output: #"{"status":"ready"}"#)
        #expect(details(mcp, intent: "Read the record").arguments
            == .object(["key": "a", "query": .object(["scope": "local"])]))
        // An intent that is not the row's words is an argument like any other.
        let structured = call("project__lookup", arguments: #"{"intent":{"action":"compare"}}"#)
        #expect(details(structured).arguments == .object(["intent": .object(["action": "compare"])]))
        // A job call and a tool the app does not know keep theirs too.
        let job = call("job_signal", arguments: #"{"job_id":"job_3","signal":"TERM"}"#, output: "sent")
        #expect(details(job).arguments == .object(["job_id": "job_3", "signal": "TERM"]))
        let unknown = call("lookup_record", arguments: #"{"key":"a"}"#, output: "one")
        #expect(details(unknown).arguments == .object(["key": "a"]))
    }

    @Test func aCallThatNamesAFileOrACommandShowsNoArguments() {
        let read = call(
            "read_file", arguments: #"{"file_path":"config/harbor.yaml"}"#, output: "1\tdeadletter:\n")
        #expect(details(read).arguments == nil)
        var shell = call("shell", arguments: #"{"command":"seq 3"}"#, output: "1\n2\n3\n[exit 0]")
        shell.exitCode = 0
        #expect(details(shell).arguments == nil)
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

    @Test func aPatchOfSeveralFilesKeepsItsFirstPathApartFromTheWordsThatCountTheOthers() throws {
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Update File: /work/app/internal/a.go\n@@\n-one\n+uno\n*** Update File: /work/app/internal/b.go\n@@\n-two\n+dos\n*** End Patch\n"}"#)
        let words = try StepWords(completedActivity(item), cwd: "/work/app")
        let several = try #require(words.severalFiles)
        #expect(several.firstPath == "internal/a.go")
        let target = try #require(words.target)
        #expect(target.hasPrefix(several.firstPath))
        #expect(target.hasSuffix(several.others))
    }

    @Test func aPatchOfOneFileIsTargetedByItsPathAlone() throws {
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Update File: /work/app/internal/a.go\n@@\n-one\n+uno\n*** End Patch\n"}"#)
        let words = try StepWords(completedActivity(item), cwd: "/work/app")
        #expect(words.severalFiles == nil)
        #expect(words.target == "internal/a.go")
    }

    @Test func aWriteShowsTheLinesOfItsSubmittedSourceOnlyWhenCompleted() {
        let item = call(
            "write_file", arguments: #"{"file_path":"Fixtures/example.json","content":"{\"answer\":[3,1]}\n"}"#,
            output: "Wrote Fixtures/example.json.")
        let started = details(item, completed: false)
        #expect(started.preview == nil)
        #expect(!started.wroteNothing)
        #expect(started.arguments == nil)
        let finished = details(item)
        #expect(texts(finished.preview) == [#"{"answer":[3,1]}"#])
        #expect(finished.preview?.hidden == 0)
        #expect(finished.result.isEmpty)
    }

    @Test func aFileEditPreviewsTheChangedLinesOrTheDiagnostic() throws {
        var item = call(
            "edit_file", arguments: #"{"file_path":"example.json","edits":[{"old_string":"before","new_string":"after"}]}"#,
            output: "Applied 1 edit to example.json.")
        let finished = details(item)
        #expect(finished.result.isEmpty)
        let preview = try #require(finished.preview)
        #expect(preview.lines.map(\.kind) == [.removed, .added])
        #expect(texts(preview) == ["before", "after"])
        #expect(preview.lines.allSatisfy { $0.number == nil })
        #expect(preview.hidden == 0)

        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"-- old\n","new_string":"++ new\n"}]}"#
        guard case .edit(let path, let evidence, _) = ToolEvidence(item) else { Issue.record("missing edit"); return }
        #expect(evidence.files.map(\.path) == [path])
        #expect(evidence.files.first?.rows.map(\.kind) == [.removed, .added])
        #expect(texts(details(item).preview) == ["-- old", "++ new"])

        // The preview holds a line's first 320 characters; the call's full
        // details hold all of it.
        let longLine = String(repeating: "a", count: 4096)
        item.argumentsJSON = #"{"file_path":"example.json","edits":[{"old_string":"before","new_string":"\#(longLine)"}]}"#
        let added = try #require(texts(details(item).preview)?.last)
        #expect(added == String(longLine.prefix(320)))

        item.output = nil
        item.error = "The file changed before this edit."
        // A failed edit shows what went wrong, not changed lines.
        let failed = details(item, completed: false)
        #expect(texts(failed.preview) == ["The file changed before this edit."])
        #expect(failed.isError)
        #expect(failed.result.isEmpty)
    }

    @Test func aReadPreviewsTheNumberedLinesTheToolReturned() throws {
        var item = call(
            "read_file", arguments: #"{"file_path":"config/harbor.yaml"}"#,
            output: "17\tdeadletter:\n18\t  retention: 168h\n19\t  max_per_endpoint: 5000\n\n[lines 17-19/19 (EOF)]\n")
        let read = details(item)
        let preview = try #require(read.preview)
        #expect(preview.lines.map(\.number) == [17, 18, 19])
        #expect(texts(preview) == ["deadletter:", "  retention: 168h", "  max_per_endpoint: 5000"])
        #expect(preview.hidden == 0)
        #expect(read.result.isEmpty)

        item.output = "17\tfirst\n17\trepeated\n19\tlast\n"
        #expect(details(item).preview?.lines.map(\.number) == [17, 17, 19])
    }

    /// read_file numbers a window holding a tab-indented line as `N:` on
    /// every line (agent/execenv/read_window.go, renderPreparedRows).
    @Test func aReadOfTabIndentedLinesPreviewsTheLinesBehindTheirColonNumbers() throws {
        let item = call(
            "read_file", arguments: #"{"file_path":"main.go","limit":6}"#,
            output: "1:package main\n2:\n3:func main() {\n4:\tif ok {\n5:\t\treturn\n6:\t}\n\n[lines 1-6/40; offset=7]")
        let read = details(item)
        let preview = try #require(read.preview)
        #expect(preview.lines.map(\.number) == Array(1...6))
        #expect(texts(preview) == ["package main", "", "func main() {", "\tif ok {", "\t\treturn", "\t}"])
        #expect(preview.hidden == 0)
        #expect(read.result.isEmpty)
    }

    /// Every shape read_file returns, as agent/execenv/read_window.go writes
    /// it (renderPreparedRows, finalizeReadOutput, formatTailHeader,
    /// formatSingleLineOverflowFooter, emptyFileNotice, pastEOFNotice): the
    /// preview shows the file's lines, behind their numbers when the tool
    /// numbered them, and counts none of the tool's notes as lines.
    @Test func everyShapeOfAReadPreviewsOnlyTheFilesLines() {
        let long = String(repeating: "a", count: 2000)
        let clamped = long + "... [line truncated: 2500 chars total]"
        let numberedClamped = long + "... [line truncated: 2500 chars total; read with offset=1 limit=1 for full line]"
        let cases: [(shape: String, output: String, numbers: [Int?], texts: [String])] = [
            ("whole file, tab", "1\tdeadletter:\n2\t  retention: 168h\n", [1, 2], ["deadletter:", "  retention: 168h"]),
            ("whole file, colon", "1:func main() {\n2:\treturn\n3:}\n", [1, 2, 3], ["func main() {", "\treturn", "}"]),
            ("window, more follows", "7\tg\n8\th\n\n[lines 7-8/40; offset=9]", [7, 8], ["g", "h"]),
            ("window, byte cap", "7\tg\n8\th\n\n[lines 7-8/40 (48000B cap); offset=9]", [7, 8], ["g", "h"]),
            ("window to the end", "39\ty\n40\tz\n\n[lines 39-40/40 (EOF)]", [39, 40], ["y", "z"]),
            ("window of a file over 2 MiB", "7\tg\n8\th\n\n[lines 7-8 (>2 MiB); offset=9]", [7, 8], ["g", "h"]),
            ("numbered tail, stopped",
             "39\ty\n40\tz\n\n[last 2 lines (39-40/40; 2000-line limit); earlier: offset=37 limit=2]", [39, 40], ["y", "z"]),
            ("numbered, a line clamped",
             "1\t\(numberedClamped)\n2\tb\n\n[1 line(s) truncated at 2000 chars; offset=N limit=1 reads uncut]",
             [1, 2], [String(numberedClamped.prefix(320)), "b"]),
            ("numbered, one line over the byte cap", "1\t\(long)\n\n[line 1 is 60000B (>48000B cap)]",
             [1], [String(long.prefix(320))]),
            ("unnumbered tail", "[tail big.log: last 2 lines (>2 MiB, unnumbered)]\ny\nz\n", [nil, nil], ["y", "z"]),
            ("unnumbered tail, more follows",
             "[tail big.log: 2 lines from -5 (>2 MiB, unnumbered)]\ny\nz\n\n[3 more tail lines; offset=-3]",
             [nil, nil], ["y", "z"]),
            ("unnumbered tail, more follows, a line clamped",
             "[tail big.log: 2 lines from -5 (>2 MiB, unnumbered)]\n\(clamped)\nz\n\n[3 more tail lines; offset=-3]\n[1 line(s) truncated at 2000 chars]",
             [nil, nil], [String(clamped.prefix(320)), "z"]),
            ("unnumbered tail, a line clamped",
             "[tail big.log: last 2 lines (>2 MiB, unnumbered)]\n\(clamped)\nz\n\n[1 line(s) truncated at 2000 chars]",
             [nil, nil], [String(clamped.prefix(320)), "z"]),
            ("unnumbered tail, one line over the byte cap",
             "[tail big.log: last 1 lines (>2 MiB, 48000B cap, unnumbered)]\n\(long)\n\n[tail line is 60000B (>48000B cap)]",
             [nil], [String(long.prefix(320))]),
        ]
        for (shape, output, numbers, lines) in cases {
            let read = details(call("read_file", arguments: #"{"file_path":"big.log"}"#, output: output))
            #expect(read.preview?.lines.map(\.number) == numbers, "\(shape)")
            #expect(texts(read.preview) == lines, "\(shape)")
            #expect(read.preview?.hidden == 0, "\(shape)")
            #expect(read.result.isEmpty, "\(shape)")
        }

        // An empty file or a read past its end returns only the tool's note:
        // no line of it is numbered and nothing is left out.
        for output in ["[notes.md: empty (0B)]", "[notes.md: offset=50 past EOF (40 lines)]"] {
            let read = details(call("read_file", arguments: #"{"file_path":"notes.md"}"#, output: output))
            #expect(read.preview?.lines.allSatisfy { $0.number == nil } != false, "\(output)")
            #expect((read.preview?.hidden ?? 0) == 0, "\(output)")
        }
    }

    /// The history outline leaves out arguments over 2 KiB and output over
    /// 512 bytes (internal/apptranscript/outline.go, stripCommandToOutline)
    /// until the body is read. Until then a preview shows nothing it would
    /// have to make up from what is missing.
    @Test func aCallWhoseBodyTheOutlineLeftOutPreviewsNothingItCannotRead() {
        for tool in ["read_file", "edit_file", "apply_patch", "write_file", "grep", "web_fetch", "some_mcp_tool"] {
            var item = call(tool, arguments: "", output: "")
            item.bodyOmitted = true
            let opened = details(item)
            #expect(opened.preview == nil, "\(tool)")
            #expect(!opened.wroteNothing, "\(tool)")
            #expect(opened.arguments == nil, "\(tool)")
            #expect(opened.result.isEmpty, "\(tool)")
            #expect(opened.facts.isEmpty, "\(tool)")
        }
    }

    @Test func voiceOverReadsALinesNumberBeforeItsWords() {
        let item = call(
            "read_file", arguments: #"{"file_path":"config/harbor.yaml"}"#,
            output: "17\tdeadletter:\n18\t  retention: 168h\n")
        #expect(details(item).preview?.lines.map(\.spoken) == ["17 deadletter:", "18   retention: 168h"])

        let changed = CallPreviewLines.Line(kind: .added, number: 3, text: "added")
        #expect(changed.spoken.hasPrefix("3 "))
        #expect(changed.spoken.hasSuffix(" added"))
        #expect(changed.spoken.count > "3 added".count)
        #expect(CallPreviewLines.Line(text: "plain").spoken == "plain")
    }

    /// A preview's line holds the first 320 characters of its words. The
    /// path a file's line copies, and what VoiceOver reads, are whole.
    @Test(arguments: ["Add", "Delete"])
    func aFilesLineKeepsItsWholePathHoweverLong(change: String) throws {
        let path = String(repeating: "folder/", count: 60) + "replay_test.go"
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** \#(change) File: \#(path)\n\#(change == "Add" ? #"+x\n"# : "")*** End Patch\n"}"#,
            output: "Applied.")
        let line = try #require(details(item).preview?.lines.first)
        #expect(line.path == path)
        #expect(line.spoken.hasSuffix(path))
    }

    /// The spaces around a header's path are not the path's, so it still
    /// shortens against the working directory. Spaces inside a name are.
    @Test(arguments: ["Add", "Delete"])
    func aFilesLineLeavesOutTheSpacesAroundItsHeadersPath(change: String) throws {
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** \#(change) File:   /work/app/release notes.md  \n\#(change == "Add" ? #"+x\n"# : "")*** End Patch\n"}"#,
            output: "Applied.")
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true, cwd: "/work/app")
        let line = try #require(details.preview?.lines.first)
        #expect(line.path == "release notes.md")
        #expect(String(line.text.characters) == "release notes.md")
    }

    @Test func anUnnumberedReadShowsItsLinesWithoutInventingLineNumbers() {
        var item = call("read_file", arguments: #"{"file_path":"notes.md"}"#)
        for (output, lines) in [("alpha\nbeta\n", ["alpha", "beta"]), ("+5\tnot a numbered read\n", ["+5\tnot a numbered read"])] {
            item.output = output
            let read = details(item)
            #expect(texts(read.preview) == lines)
            #expect(read.preview?.lines.allSatisfy { $0.number == nil } == true)
            #expect(read.result.isEmpty)
        }
    }

    @Test func aLongReadShowsItsFirstSixLinesBehindTheirNumbersAndCountsTheRest() throws {
        var item = call("read_file", arguments: #"{"file_path":"long.txt"}"#)
        item.output = (1...10).map { "\($0)\tline \($0)" }.joined(separator: "\n") + "\n"
        let preview = try #require(details(item).preview)
        #expect(preview.lines.map(\.number) == Array(1...6))
        #expect(texts(preview) == (1...6).map { "line \($0)" })
        #expect(preview.hidden == 4)

        let longLine = String(repeating: "a", count: 4096)
        item.output = "1\t\(longLine)\n"
        #expect(texts(details(item).preview) == [String(longLine.prefix(320))])
    }

    @Test func anUnnumberedLongReadShowsItsFirstSixLines() throws {
        let item = call(
            "read_file", arguments: #"{"file_path":"notes.md"}"#,
            output: (1...10).map { "note \($0)" }.joined(separator: "\n") + "\n")
        let preview = try #require(details(item).preview)
        #expect(texts(preview) == (1...6).map { "note \($0)" })
        #expect(preview.lines.allSatisfy { $0.number == nil })
        #expect(preview.hidden == 4)
    }

    @Test func aPurePatchAdditionCountsAddedLinesAcrossScopes() throws {
        var item = call(
            "apply_patch", arguments: #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5,0 +6,2 @@\n+one\n+two\n*** End Patch\n"}"#,
            output: "Applied.")
        let preview = try #require(details(item).preview)
        #expect(preview.lines.map(\.kind) == [.added, .added])
        #expect(texts(preview) == ["one", "two"])
        #expect(ToolSummary(item) == .applyPatch(files: ["a.txt"], diff: DiffStats(added: 2, removed: 0)))

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5,0 +6 @@\n+first\n@@ -5,0 +6 @@\n+again\n@@ -7,0 +8 @@\n+last\n*** End Patch\n"}"#
        let hunks = try #require(details(item).preview)
        #expect(texts(hunks) == ["first", "again", "last"])
        #expect(hunks.lines.allSatisfy { $0.kind == .added && $0.number == nil })
        #expect(ToolSummary(item) == .applyPatch(files: ["a.txt"], diff: DiffStats(added: 3, removed: 0)))
    }

    @Test func aPatchReplacementKeepsAddedAndRemovedLinesDistinct() throws {
        let item = call(
            "apply_patch", arguments: #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@ -5 +6 @@\n-old\n+new\n*** End Patch\n"}"#,
            output: "Applied.")
        let preview = try #require(details(item).preview)
        #expect(preview.lines.map(\.kind) == [.removed, .added])
        #expect(texts(preview) == ["old", "new"])
        #expect(preview.lines.allSatisfy { $0.number == nil })
        #expect(ToolSummary(item) == .applyPatch(files: ["a.txt"], diff: DiffStats(added: 1, removed: 1)))
    }

    @Test func aPatchNamesEachFileByItsPathInTheWorkspace() throws {
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Update File: /work/app/internal/a.go\n@@\n-one\n+uno\n*** Update File: /elsewhere/b.go\n@@\n-two\n+dos\n*** End Patch\n"}"#,
            output: "applied patch to:\nM /work/app/internal/a.go\nM /elsewhere/b.go")
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true, cwd: "/work/app")
        let preview = try #require(details.preview)
        let files: [CallPreviewLines.Line] = preview.lines.filter { $0.kind == .file }
        let paths: [String] = files.map(\.spoken)
        #expect(paths == ["internal/a.go", "/elsewhere/b.go"])
    }

    @Test func aPatchThatOnlyDeletesAFileNamesTheFileInItsPreview() throws {
        let item = call(
            "apply_patch", arguments: #"{"patch":"*** Begin Patch\n*** Delete File: /work/app/internal/old.go\n*** End Patch\n"}"#,
            output: "applied patch to:\nD /work/app/internal/old.go")
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true, cwd: "/work/app")
        let preview = try #require(details.preview)
        let paths: [String] = preview.lines.map { String($0.text.characters) }
        #expect(paths == ["internal/old.go"])
        #expect(details.result.isEmpty)
    }

    @Test func aDeletedFilesLineCarriesAMarkAnEditedFilesLineDoesNot() throws {
        let item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Delete File: old.go\n*** Update File: kept.go\n@@\n-one\n+uno\n*** End Patch\n"}"#,
            output: "applied patch to:\nD old.go\nM kept.go")
        let preview = try #require(details(item).preview)
        let fileLines = preview.lines.filter { $0.kind != .added && $0.kind != .removed && $0.kind != .plain }
        let deleted = try #require(fileLines.first { String($0.text.characters) == "old.go" })
        let edited = try #require(fileLines.first { String($0.text.characters) == "kept.go" })
        #expect(deleted.kind != edited.kind)
        #expect(deleted.kind.marker != nil)
        #expect(edited.kind.marker == nil)
    }

    @Test func theTailOfAHugeFileShowsItsLinesAndNotTheToolsNotesAboutThem() throws {
        let log = (1...10).map { "entry \($0)" }
        let output = "[tail big.log: last 10 lines (>2 MiB, unnumbered)]\n" + log.joined(separator: "\n")
            + "\n[3 more tail lines; offset=-3]"
        let preview = try #require(details(call("read_file", arguments: #"{"file_path":"big.log"}"#, output: output)).preview)
        #expect(texts(preview) == Array(log.prefix(6)))
        #expect(preview.hidden == 4)
    }

    @Test func aPatchOfSeveralFilesOrAnAddedOrMovedFileNamesEachFileByItsPathAlone() throws {
        var item = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+uno\n*** Update File: b.txt\n@@\n-two\n+dos\n+tres\n*** End Patch\n"}"#,
            output: "applied patch to:\nM a.txt\nM b.txt")
        let twoFiles = try #require(details(item).preview)
        #expect(twoFiles.lines.map(\.kind) == [.file, .removed, .added, .file, .removed, .added])
        #expect(texts(twoFiles) == ["a.txt", "one", "uno", "b.txt", "two", "dos"])
        // A file's line is one of the six; the rest are counted.
        #expect(twoFiles.hidden == 1)
        #expect(twoFiles.lines.filter { $0.kind == .file }.map(\.spoken) == ["a.txt", "b.txt"])

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Add File: created.txt\n+one\n*** End Patch\n"}"#
        item.output = "applied patch to:\nA created.txt"
        let added = try #require(details(item).preview)
        #expect(added.lines.map(\.kind) == [.file, .added])
        #expect(texts(added) == ["created.txt", "one"])

        item.argumentsJSON = #"{"patch":"*** Begin Patch\n*** Update File: before.txt\n*** Move to: after.txt\n@@\n-one\n+two\n*** End Patch\n"}"#
        item.output = "applied patch to:\nR before.txt -> after.txt"
        let moved = try #require(details(item).preview)
        #expect(moved.lines.map(\.kind) == [.file, .removed, .added])
        #expect(texts(moved) == ["after.txt", "one", "two"])

        // No line carries the patch format's own markers.
        for preview in [twoFiles, added, moved] {
            #expect(texts(preview)?.contains { $0.contains("***") } == false)
        }
    }

    @Test func anEditAndAPatchShowTheirFirstSixChangedLinesAndCountTheRest() throws {
        let edit = call(
            "edit_file", arguments: #"{"file_path":"a.txt","edits":[{"old_string":"a1\na2\na3","new_string":"b1\nb2\nb3\nb4"}]}"#,
            output: "Applied 1 edit to a.txt.")
        let patch = call(
            "apply_patch",
            arguments: #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@\n-a1\n-a2\n-a3\n+b1\n+b2\n+b3\n+b4\n*** End Patch\n"}"#,
            output: "Applied.")
        for item in [edit, patch] {
            let preview = try #require(details(item).preview)
            #expect(preview.lines.map(\.kind) == [.removed, .removed, .removed, .added, .added, .added])
            #expect(texts(preview) == ["a1", "a2", "a3", "b1", "b2", "b3"])
            #expect(preview.hidden == 1)
        }
    }

    @Test func aWriteShowsTheFirstSixLinesOfItsSource() throws {
        let source = (1...10).map { "line \($0)" }.joined(separator: "\\n")
        let item = call("write_file", arguments: #"{"file_path":"a.txt","content":"\#(source)\n"}"#, output: "Wrote a.txt.")
        let write = details(item)
        let preview = try #require(write.preview)
        #expect(texts(preview) == (1...6).map { "line \($0)" })
        #expect(preview.hidden == 4)
        #expect(!write.wroteNothing)
    }

    @Test func aWriteOfNothingShowsNoLines() {
        let write = details(call("write_file", arguments: #"{"file_path":"empty.txt","content":""}"#, output: "Wrote empty.txt."))
        #expect(write.wroteNothing)
        #expect(write.preview == nil)
        #expect(write.result.isEmpty)
    }

    @Test func aShellPreviewsItsRecordedExitAndDurationWithoutTurningANonzeroExitIntoAToolFailure() throws {
        var item = call("shell", arguments: #"{"command":"test -f agent/missing.go"}"#, output: "missing\n[exit 1]")
        item.exitCode = 1
        item.startedAt = Date(timeIntervalSince1970: 10)
        item.completedAt = Date(timeIntervalSince1970: 10.28)
        let shell = details(item)
        let command = try #require(shell.command)
        #expect(command.exitCode == 1)
        #expect(command.output.text == "missing")
        #expect(abs(try #require(command.duration) - 0.28) < 0.001)
        #expect(texts(shell.preview) == ["missing"])
        #expect(!shell.isError)
        #expect(shell.result.isEmpty)
    }

    @Test func aShellPreviewKeepsItsAnsiAndLeavesAFailedCallToTheStructuredError() throws {
        var item = call("shell", arguments: #"{"command":"printf boom"}"#, output: "\u{1B}[31mboom\u{1B}[0m\n[exit 0]")
        item.exitCode = 0
        let shell = details(item)
        let command = try #require(shell.command)
        #expect(command.output.text.contains("\u{1B}[31m"))
        #expect(command.duration == nil)
        // The preview draws the escapes; its words hold none of them.
        #expect(texts(shell.preview) == ["boom"])
        #expect(shell.result.isEmpty)

        item.error = "The command could not start."
        let failed = details(item)
        #expect(failed.command == nil)
        #expect(texts(failed.preview)?.first == "The command could not start.")
        #expect(failed.isError)
        #expect(failed.result.isEmpty)
    }

    private func shell(_ output: String, exitCode: Int? = nil, seconds: Double? = nil) -> ItemModel {
        var item = call("shell", arguments: #"{"command":"go test ./..."}"#, output: output)
        item.exitCode = exitCode
        if let seconds {
            item.startedAt = Date(timeIntervalSince1970: 10)
            item.completedAt = Date(timeIntervalSince1970: 10 + seconds)
        }
        return item
    }

    @Test func aFinishedCommandsFactsAreTheLinesLeftItsExitAndItsDuration() {
        let output = (1...10).map(String.init).joined(separator: "\n") + "\n[exit 1]"
        #expect(details(shell(output, exitCode: 1, seconds: 3)).facts == [.moreLines(7), .exit(1), .duration(3)])
    }

    @Test func aCommandStillGoingSaysItIsRunningAndNoExit() {
        #expect(details(shell("partial", exitCode: nil), completed: false).facts == [.running])
    }

    @Test func aCommandThatRanOutOfTimeSaysSoInsteadOfItsExit() {
        #expect(details(shell("hello\n[exit 2 · timed out]", exitCode: 2)).facts == [.timedOut])
    }

    @Test func aCommandThatOutlivedTheWaitSaysItIsStillRunning() {
        #expect(details(shell("partial\n[still running as job_3]")).facts == [.stillRunning])
    }

    @Test func aFailedCallsLastFactIsItsError() {
        var item = call("lookup_record", arguments: #"{"key":"a"}"#)
        item.error = (1...8).map { "line \($0)" }.joined(separator: "\n")
        #expect(details(item).facts == [.moreLines(5), .error])
    }

    @Test func aCallWithNothingLeftOutHasNoFacts() {
        #expect(details(call("lookup_record", arguments: #"{"key":"a"}"#, output: "one")).facts.isEmpty)
    }

    @Test func outputThatRedrawsALineWithCarriageReturnsIsReadAsTheTerminalReadsIt() {
        let preview = CallPreviewLines(
            text: "10%\r55%\r100%\ndone", of: .commandOutput, rendersTerminalOutput: true)
        #expect(preview.lines.count == 2)
        #expect(preview.lines.allSatisfy { !String($0.text.characters).contains("\r") })
    }

    /// `go test` sets its package lines with tabs (docs/superpowers/issue-3689-evidence.md).
    @Test func tabbedOutputKeepsTheTerminalsColumnStopsWithOrWithoutColor() throws {
        let line = "ok  \tprimeradiant.com/evener/agent/skill\t0.176s"
        let colored = "\u{1B}[32mok\u{1B}[0m  \tprimeradiant.com/evener/agent/skill\t0.176s"
        let plain = CallPreviewLines(text: line, of: .commandOutput, rendersTerminalOutput: true)
        let painted = CallPreviewLines(text: colored, of: .commandOutput, rendersTerminalOutput: true)
        let plainText = try #require(texts(plain)?.first)
        #expect(!plainText.contains("\t"))
        #expect(texts(plain) == texts(painted))

        let shell = try #require(details(call(
            "shell", arguments: #"{"command":"go test ./..."}"#,
            output: Array(repeating: line, count: 5).joined(separator: "\n") + "\n")).preview)
        #expect(shell.lines.count == 3)
        #expect(shell.hidden == 2)
        #expect(texts(shell)?.allSatisfy { !$0.contains("\t") } == true)
    }

    /// A command's or a search's preview is a window on the lines its full
    /// details show (`CommandOutputView` over `TerminalOutput`): the same
    /// lines, styled the same, whatever controls the text holds.
    @Test func aTerminalPreviewIsAWindowOnTheLinesItsFullDetailsShow() throws {
        // list_dir ends its entries with a blank line and their count.
        let tools: [(name: String, arguments: String, footer: String)] = [
            ("shell", #"{"command":"make"}"#, ""),
            ("grep", #"{"pattern":"one"}"#, ""),
            ("glob", #"{"pattern":"*.go"}"#, ""),
            ("list_dir", #"{"path":"a"}"#, "\n5 entries"),
        ]
        let controls: [(name: String, line: (Int) -> String)] = [
            ("carriage return", { "10%\r55%\r\($0)00%" }),
            ("tab", { "ok  \tagent/skill\($0)\t0.176s" }),
            ("escape sequence", { "\u{1B}[31mred \($0)\u{1B}[0m plain" }),
            ("C1 control sequence", { "\u{9B}31mred \($0)\u{9B}0m plain" }),
            ("backspace", { "abc\u{8}\($0)" }),
        ]
        for tool in tools {
            for control in controls {
                let output = (1...5).map(control.line).joined(separator: "\n") + "\n" + tool.footer
                let item = call(tool.name, arguments: tool.arguments, output: output)
                let fullText: String
                let content: PreviewWindow.Content
                switch ToolEvidence(item) {
                case .command(let command):
                    fullText = command.output.text
                    content = .commandOutput
                case .search(let search):
                    fullText = search.lines.joined(separator: "\n")
                    content = .result
                default:
                    Issue.record("\(tool.name) is not a command or a search")
                    continue
                }
                let full = TerminalOutput(parsing: fullText).lines
                let window = PreviewWindow(lines: full.count, of: content)
                let shown = full[window.shown].map { AttributedString(terminalLines: CollectionOfOne($0)) }
                let preview = try #require(details(item).preview, "\(tool.name), \(control.name)")
                #expect(preview.lines.map(\.text) == shown, "\(tool.name), \(control.name)")
                #expect(preview.hidden == window.hidden, "\(tool.name), \(control.name)")
            }
        }
    }

    /// A file's source and a diff's lines preview verbatim, as their full
    /// details set them (`CodeBlockView`, `DiffView`): a tab stays a tab.
    @Test func aTabbedLineOfSourcePreviewsVerbatim() throws {
        let cases: [(tool: String, arguments: String, output: String, line: String)] = [
            ("read_file", #"{"file_path":"a.go"}"#, "1\tfunc a() {\n2\t\treturn\n", "\treturn"),
            ("write_file", #"{"file_path":"a.go","content":"func a() {\n\treturn\n"}"#, "Wrote a.go.", "\treturn"),
            ("apply_patch", #"{"patch":"*** Begin Patch\n*** Update File: a.go\n@@\n-one\n+\tuno\n*** End Patch\n"}"#,
             "Done.", "\tuno"),
        ]
        for fixture in cases {
            let item = call(fixture.tool, arguments: fixture.arguments, output: fixture.output)
            #expect(texts(details(item).preview)?.contains(fixture.line) == true, "\(fixture.tool)")
        }
    }

    @Test func aWrittenFilesBlankLastLineIsOneOfItsLines() throws {
        let source = (1...6).map(String.init).joined(separator: "\n") + "\n\n"
        let item = call(
            "write_file", arguments: #"{"file_path":"notes.txt","content":"\#(source.replacingOccurrences(of: "\n", with: "\\n"))"}"#,
            output: "Wrote notes.txt.")
        let preview = try #require(details(item).preview)
        #expect(texts(preview) == (1...6).map(String.init))
        #expect(preview.hidden == 1)
    }

    @Test func aColorSetOnOneLineOfOutputStaysOnUntilItIsReset() throws {
        let preview = CallPreviewLines(
            text: "\u{1B}[31mone\ntwo\u{1B}[0m\nthree", of: .commandOutput, rendersTerminalOutput: true)
        let colors = preview.lines.map { $0.text.runs.first?.foregroundColor }
        #expect(colors.count == 3)
        #expect(colors[0] != nil)
        #expect(colors[1] == colors[0])
        #expect(colors[2] == nil)
    }

    @Test func outputEndingInABareEscapeKeepsItsLastLinesOfText() {
        let preview = CallPreviewLines(text: "a\nb\nc\nd\n\u{1B}[0m", of: .commandOutput, rendersTerminalOutput: true)
        #expect(texts(preview) == ["b", "c", "d"])
        #expect(preview.hidden == 1)
    }

    @Test func aColoredLineHoldsItsFirst320CharactersOfText() throws {
        let long = String(repeating: "x", count: 400)
        let preview = CallPreviewLines(
            text: "\u{1B}[31m\(long)\u{1B}[0m", of: .commandOutput, rendersTerminalOutput: true)
        #expect(try #require(texts(preview)?.first) == String(long.prefix(320)))
    }

    @Test func commandOutputShowsItsLastThreeLinesAndCountsTheRest() throws {
        var item = call(
            "shell", arguments: #"{"command":"seq 10"}"#, output: (1...10).map(String.init).joined(separator: "\n") + "\n[exit 0]")
        item.exitCode = 0
        let preview = try #require(details(item).preview)
        #expect(texts(preview) == ["8", "9", "10"])
        #expect(preview.hidden == 7)
    }

    @Test func aSearchResultShowsItsFirstThreeLinesAndCountsTheRest() throws {
        let list = details(call("list_dir", arguments: #"{"path":"."}"#, output: "a.go\nb.go\nc.go\nd.go\ne.go\n"))
        let preview = try #require(list.preview)
        #expect(texts(preview) == ["a.go", "b.go", "c.go"])
        #expect(preview.hidden == 2)
        #expect(list.result.isEmpty)
    }

    @Test func aProseResultIsKeptWholeForItsOwnPreview() {
        let answer = "The signature covers the timestamp.\nReceivers reject old ones.\nFive minutes.\nAt most."
        let fetch = details(call(
            "web_fetch", arguments: #"{"url":"https://docs.example/signing","prompt":"How old?"}"#, output: answer))
        #expect(fetch.preview == nil)
        #expect(fetch.result.count == 1)
        guard case .text = fetch.result.first else { Issue.record("not prose: \(fetch.result)"); return }
    }

    @Test func machineTextFromAnyToolReadsAsItsFirstThreeLines() throws {
        let transcript = details(call(
            "read_transcript", arguments: #"{"transcript_ref":"local:a"}"#,
            output: #"{"format":"jsonl","content":"{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n{\"d\":4}"}"#))
        let preview = try #require(transcript.preview)
        #expect(texts(preview) == [#"{"a":1}"#, #"{"b":2}"#, #"{"c":3}"#])
        #expect(preview.hidden == 1)
        #expect(transcript.result.isEmpty)
    }

    @Test func aLineLongerThanTheBlockKeepsItsFirst320Characters() {
        let long = String(repeating: "x", count: 400)
        let list = details(call("list_dir", arguments: #"{"path":"."}"#, output: "\(long)\nshort\n"))
        #expect(texts(list.preview) == [String(long.prefix(320)), "short"])
    }

    @Test func textWithWindowsLineEndingsIsSplitAtEachOne() {
        let text = "one\r\ntwo\r\nthree\r\n"
        let read = details(call("read_file", arguments: #"{"file_path":"notes.txt"}"#, output: text))
        let list = details(call("list_dir", arguments: #"{"path":"."}"#, output: text))
        for preview in [CallPreviewLines(text: text, of: .code), read.preview, list.preview] {
            #expect(texts(preview) == ["one", "two", "three"])
            #expect(preview?.hidden == 0)
        }
    }

    @Test func aNumberedReadWithWindowsLineEndingsKeepsItsNumbersAndNoCarriageReturns() throws {
        let read = details(call(
            "read_file", arguments: #"{"file_path":"notes.txt"}"#, output: "4\tone\r\n5\ttwo\r\n6\tthree\r\n"))
        let preview = try #require(read.preview)
        #expect(preview.lines.map(\.number) == [4, 5, 6])
        #expect(texts(preview) == ["one", "two", "three"])
    }

    @Test func aMessageToADelegateIsNotTurnedIntoLines() {
        var item = call("delegate_send", arguments: #"{"to":"dlg_w","content":"m"}"#)
        item.raw = ["action": "completed", "output": "r1\nr2\nr3\nr4"]
        let send = details(item)
        #expect(send.preview == nil)
        #expect(!send.result.isEmpty)
    }

    @Test func aWatchCallIsNotTurnedIntoLines() {
        let watch = details(call("job_watch", arguments: #"{"operation":"list"}"#, output: "w1\nw2\nw3\nw4"))
        #expect(watch.preview == nil)
        #expect(watch.result == [.text("w1\nw2\nw3\nw4")])
    }

    @Test func aShortErrorIsShownWholeAsLinesOfEveryTextPart() throws {
        var item = call("lookup_record", arguments: #"{"key":"a"}"#, output: "second")
        item.error = "first"
        let failed = details(item)
        #expect(failed.isError)
        let preview = try #require(failed.preview)
        #expect(texts(preview) == ["first", "second"])
        #expect(preview.hidden == 0)
        #expect(failed.result.isEmpty)
    }

    @Test func aLongErrorKeepsItsLastLinesWithItsEscapesDrawnAndCountsTheRest() throws {
        let lines = (1...40).map { "\u{1B}[31mline \($0)\u{1B}[0m" }
        var item = call("shell", arguments: #"{"command":"go test ./..."}"#)
        item.error = lines.joined(separator: "\n")
        let preview = try #require(details(item).preview)
        #expect(preview.lines.count <= 6)
        #expect(texts(preview) == ["line 38", "line 39", "line 40"])
        #expect(preview.hidden == 37)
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
