import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

struct ToolPayloadTests {
    @Test func aStructuredMCPResultAndItsTextMirrorAppearOnce() throws {
        let value: JSONValue = ["issues": [["id": 82, "open": true]]]
        let json = try encoded(value)
        let wrapper: JSONValue = [
            "content": [["type": "text", "text": "Updated issue"], ["type": "text", "text": .string(json)]],
            "structuredContent": value, "_meta": ["page": 1], "isError": false,
        ]
        var item = tool("tracker__update", input: try encoded(.string(#"{"id":82}"#)),
                        output: try encoded(.string(try encoded(wrapper))))
        item.raw = wrapper
        let payload = ToolPayload(item)
        #expect(payload.input == ["id": 82])
        #expect(payload.result == [.text("Updated issue"), .value(value)])
        #expect(payload.metadata["_meta"] == ["page": 1])
        #expect(payload.metadata["content"] == nil)
        #expect(!payload.isError)
    }

    @Test func chatMessagesAndMediaSurviveAContentEnvelope() throws {
        let block: JSONValue = ["type": "image", "mimeType": "image/png", "data": "AQID"]
        let message: JSONValue = ["role": "assistant", "content": [["type": "text", "text": "Checked it"]]]
        let item = tool("review__read", output: try encoded(["content": [message, block]]))
        let image = ItemImage(src: "data:image/png;base64,AQID")
        #expect(ToolPayload(item).result == [.message(role: "assistant", text: "Checked it"), .image(image)])
        var projected = item
        projected.outputImages = [image]
        #expect(ToolPayload(projected).result == [.message(role: "assistant", text: "Checked it")])

        // The Go MCP manager joins each unwrapped text part and each serialized non-text part with a newline.
        let flattened = tool("review__read", output: "Part one\nPart two\n" + (try encoded(block)))
        #expect(ToolPayload(flattened).result == [.text("Part one\nPart two"), .image(image)])
        let resource: JSONValue = ["type": "resource", "resource": ["uri": "demo://chart", "mimeType": "image/png", "blob": "AQID"]]
        #expect(ToolPayload(tool("review__read", output: try encoded(resource))).result == [.image(image)])
        let record: JSONValue = ["type": "image", "id": "asset-1", "width": 640]
        #expect(ToolPayload(tool("review__list", output: try encoded(record))).result == [.value(record)])
    }

    @Test func fileDataAndCommandOutputCannotMasqueradeAsResultEnvelopes() throws {
        let literal = #"{"content":[{"type":"text","text":"file content"}],"isError":true}"#
        let file = ToolPayload(tool("read_file", input: #"{"path":"data.json"}"#, output: literal))
        #expect(file.result == [.literal(literal)])
        #expect(!file.isError)
        let shell = ToolPayload(tool("shell", output: literal + "\n\n[exit 17]"))
        #expect(shell.result == [.literal(literal)])
        #expect(shell.metadata["exit_code"] == 17)
        let written = ToolPayload(tool("write_file", input: try encoded(["content": .string(literal)])))
        #expect(written.input?["content"] == .string(literal))
        let wire = try ToolWire.load()
        let read = try wire.step("call_read_file")
        #expect(ToolPayload(read).result == [.literal(try #require(read.output))])
    }

    @Test func successfulWritesAndEditsReturnReceiptsAndPatchesKeepTheirFileListLiteral() throws {
        let wire = try ToolWire.load()
        for id in ["call_write_file", "call_edit_file"] {
            let item = try wire.step(id)
            let recorded = try #require(item.output)
            #expect(ToolPayload(item).result == [.completionReceipt(recorded)])

            var failed = item
            failed.status = "failed"
            #expect(ToolPayload(failed).result == [.literal(recorded)])
        }
        let patch = try wire.step("call_apply_patch")
        #expect(ToolPayload(patch).result == [.literal(try #require(patch.output))])
    }

    @Test func transcriptReadsPrioritizeTheRequestedRepresentationAndMovePagingFactsIntoMetadata() throws {
        let source = #"{"role":"user","content":"literal log"}"#
        for name in ["read_transcript", "read_session_transcript"] {
            for format in ["markdown", "outline", "jsonl"] {
                let envelope: JSONValue = ["format": .string(format), "content": .string(source),
                                           "transcript_ref": "local:subject", "meta": ["truncated": true]]
                let payload = ToolPayload(tool(name, output: try encoded(envelope)))
                #expect(payload.result == [format == "markdown" ? .text(source) : .literal(source)])
                #expect(payload.metadata["meta"]?["truncated"] == true)
                #expect(payload.metadata["content"] == nil)
            }
        }
        let content = "# Shell Job job_1\n\n- total_bytes: 3\n\n```text\n*x*\n```\n"
        let job: JSONValue = ["transcript_ref": "job:job_1", "format": "markdown", "content": .string(content),
                              "content_type": "text/markdown", "meta": ["range": "shell-log"]]
        #expect(ToolPayload(tool("read_transcript", output: try encoded(job))).result.last == .literal("*x*"))
        let page: JSONValue = ["representation": "raw_bytes", "content_type": "text/plain", "transcript_ref": "job:job_1",
                               "page": ["encoding": "base64", "data": "Kngq", "offset_bytes": 42]]
        let paged = ToolPayload(tool("read_session_transcript", output: try encoded(page)))
        #expect(paged.result == [.literal("*x*")])
        #expect(paged.metadata["page"] == ["offset_bytes": 42, "encoding": "base64"])
        let binary: JSONValue = ["representation": "raw_bytes", "page": ["encoding": "base64", "data": "/w=="]]
        let attachment = ToolPayload(tool("read_transcript", output: try encoded(binary)))
        #expect(attachment.result == [.attachment(kind: "binary", mimeType: "application/octet-stream", uri: nil)])
        #expect(attachment.metadata["page"]?["data"] == nil)
    }

    @Test func jobsAndTasksUseTheirCanonicalState() throws {
        let jobs: JSONValue = [["id": "job_1", "type": "shell", "status": "running"]]
        var list = tool("job_list", output: "job_1  shell  running")
        list.raw = ["items": jobs, "count": 1, "total": 4]
        let payload = ToolPayload(list)
        #expect(payload.result == [.value(jobs)])
        #expect(payload.metadata == ["count": 1, "total": 4])
        let wire = try ToolWire.load()
        let task = try wire.step("call_task_list_add")
        #expect(ToolPayload(task).result == [.value(try #require(task.raw))])
        let status = ToolPayload(try wire.step("call_job_status"))
        guard case .value(let state) = status.result.first else { Issue.record("missing job record"); return }
        #expect(state["id"] == "job_fixture_1")
    }

    @Test func repliesUseCanonicalReportsAndRetainEarlierUpdatesInOrder() throws {
        var sent = tool("delegate_send", input: #"{"to":"dlg_1","content":"md-1"}"#, output: "earlier\nlatest\n[delegate_id dlg_1 · completed]")
        sent.raw = ["delegate_id": "dlg_1", "type": "delegate", "status": "completed", "output": "latest",
                    "earlier_results": [["output": "earlier", "action": "update"]]]
        let payload = ToolPayload(sent)
        #expect(payload.outgoingMessage == [.text("md-1")])
        #expect(payload.result == [.message(role: "agent", text: "earlier"), .message(role: "agent", text: "latest")])
        #expect(payload.metadata["earlier_results"] == [["action": "update"]])
        #expect(payload.metadata["output"] == nil)
        sent.raw = nil
        sent.output = "latest\n[delegate_id dlg_1 · completed]"
        #expect(ToolPayload(sent).result == [.message(role: "agent", text: "latest")])
        sent.output = "[diagnostic]\n[unrelated footer]"
        #expect(ToolPayload(sent).result == [.message(role: "agent", text: "[diagnostic]\n[unrelated footer]")])
    }

    @Test func jobArgumentsDoNotAlsoBecomeAnOutgoingMessage() {
        let item = tool("job_send_message", input: #"{"content":"md-1"}"#, output: "reply-1")
        let payload = ToolPayload(item)
        #expect(payload.input?["content"] == "md-1")
        #expect(payload.outgoingMessage.isEmpty)
        #expect(payload.result == [.message(role: "agent", text: "reply-1")])
    }

    @Test func aManagerInputReceiptIsNotAReply() throws {
        let png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
        let input: JSONValue = ["to": "local:worker", "input_mode": "queue", "input": [
            ["type": "text", "text": "part-1"],
            ["type": "image", "mediaType": "image/png", "data": .string(png), "name": "map.png", "path": "out/map.png"],
            ["type": "text", "text": "part-2"],
            ["type": "image", "url": "https://example.test/route.png"],
            ["type": "image", "url": .string("data:image/png;base64,\(png)")],
            ["type": "image", "mediaType": "image/png"],
        ]]
        let receipt: JSONValue = ["queue": ["receipt": ["clientMutationId": "m1"]]]
        let item = tool("delegate_send", input: try encoded(input), output: try encoded(receipt))
        let payload = ToolPayload(item)
        #expect(payload.input == input)
        #expect(ToolSummary(item) == .message(to: "local:worker"))
        #expect(payload.outgoingMessage == [
            .text("part-1"), .image(ItemImage(src: "data:image/png;base64,\(png)", name: "map.png", path: "out/map.png")),
            .text("part-2"), .attachment(kind: "image", mimeType: nil, uri: "https://example.test/route.png"),
            .image(ItemImage(src: "data:image/png;base64,\(png)")),
            .attachment(kind: "image", mimeType: "image/png", uri: nil),
        ])
        #expect(payload.result.isEmpty)
        #expect(payload.metadata["queue"] == receipt["queue"])
    }

    @Test func outgoingFilesOfTheSameTypeKeepTheirIdentities() throws {
        let input: JSONValue = ["to": "local:worker", "input_mode": "start", "input": [
            ["type": "file", "mediaType": "text/plain", "name": "a.txt", "data": "YQ=="],
            ["type": "file", "mediaType": "text/plain", "name": "b.txt", "data": "Yg=="],
        ]]
        let parts = ToolPayload(tool("delegate_send", input: try encoded(input))).outgoingMessage
        #expect(parts == [
            .attachment(kind: "file", mimeType: "text/plain", uri: nil, name: "a.txt"),
            .attachment(kind: "file", mimeType: "text/plain", uri: nil, name: "b.txt"),
        ])
    }

    @Test func aBackgroundHandoffKeepsWarningsOutOfTheAgentsVoice() {
        let footer = "[delegate_id dlg_1 · steered · running in background]\nwarning: diagnostic-1"
        var item = tool("delegate_send", input: #"{"to":"dlg_1","content":"md-1"}"#, output: footer)
        item.raw = ["delegate_id": "dlg_1", "name": "survey", "running_in_background": true, "action": "steered", "warnings": ["diagnostic-1"]]
        let payload = ToolPayload(item)
        #expect(ToolSummary(item) == .message(to: "survey"))
        #expect(payload.outgoingMessage == [.text("md-1")])
        #expect(payload.result.isEmpty)
        #expect(payload.metadata["warnings"] == ["diagnostic-1"])
        #expect(payload.metadata["diagnostic"] == nil)
        item.output = footer + "\n\ndiagnostic-3"
        let repeated = ToolPayload(item)
        #expect(repeated.result.isEmpty)
        #expect(repeated.metadata["warnings"] == ["diagnostic-1"])
        #expect(repeated.metadata["diagnostic"] == "diagnostic-3")
        item.error = "diagnostic-2"
        item.output = nil
        #expect(ToolPayload(item).outgoingMessage == [.text("md-1")])
        #expect(ToolPayload(item).result == [.text("diagnostic-2")])
    }

    @Test func aWhiteboardWriteKeepsOnlyTheDiagnosticAfterItsReceipt() {
        var item = tool("notes_agent_set", input: #"{"content":"attempt-1"}"#, output: "receipt-1\n\ndiagnostic-1")
        item.raw = ["agentNote": "stored-1"]
        #expect(ToolPayload(item).whiteboard == "stored-1")
        #expect(ToolPayload(item).result == [.text("diagnostic-1")])
        item.raw = ["agentNote": ""]
        item.output = "receipt-2"
        #expect(ToolPayload(item).whiteboard == nil)
        #expect(ToolSummary(item) == .housekeeping(.clearNote, target: nil))
        #expect(ToolPayload(item).result.isEmpty)
        item.raw = nil
        item.error = "diagnostic-2"
        item.output = nil
        #expect(ToolPayload(item).whiteboard == nil)
        #expect(ToolPayload(item).result == [.text("diagnostic-2")])
    }

    @Test func aWhiteboardClearNeedsConfirmation() {
        var item = tool("notes_agent_set", input: #"{"content":""}"#)
        #expect(ToolSummary(item) == .housekeeping(.updateNote, target: nil))
        item.status = "inProgress"
        #expect(ToolSummary(item) == .housekeeping(.updateNote, target: nil))
        #expect(ToolEvidence(item) == .raw(argumentsJSON: item.argumentsJSON, output: nil))
        item.status = "completed"
        #expect(ToolSummary(item) == .housekeeping(.clearNote, target: nil))
    }

    @Test func oversizedWhiteboardRequestsKeepTheExpandableMarkdownPath() throws {
        let note = "m\nNow: x\nNext: " + String(repeating: "n", count: 8_001)
        var item = tool("notes_agent_set", input: try encoded(["content": .string(note)]))
        item.status = "inProgress"
        let source = try #require(ToolPayload(item).whiteboard)
        #expect(source == note)
        #expect(WhiteboardProgress(source) == nil)
    }

    @Test func onlyCompleteWhiteboardProgressGetsSplitIntoRows() throws {
        let long = String(repeating: "a", count: 340)
        let note = "**m1**\nNow: \(long)\nNext: n1"
        let progress = try #require(WhiteboardProgress(note + "\nNext: n2"))
        #expect(progress.summary == "**m1**")
        #expect(progress.now == long)
        #expect(progress.next == ["n1", "n2"])
        #expect(WhiteboardProgress(note)?.next == ["n1"])
        for other in ["# abc\n\n* item", "m\nNow: x", note + "\nmore", "m\nNow: \nNext: n"] {
            #expect(WhiteboardProgress(other) == nil)
        }
    }

    @Test func searchResultsKeepStructureAndWatchStateDoesNotRepeatItsFormattedOutput() throws {
        let rows: JSONValue = [["title": "Guide", "url": "https://example.test/guide"]]
        #expect(ToolPayload(tool("web_search", output: try encoded(rows))).result == [.value(rows)])
        let call = try ToolWire.load().step("call_watch_inspect")
        #expect(ToolPayload(call).result == [.value(try #require(call.raw))])
    }

    @Test func aToolFailureKeepsItsMessageAndDistinctPartialOutput() throws {
        var item = tool("build__run", output: "line before failure")
        item.error = "[MCP Error] " + (try encoded(["content": [["type": "text", "text": "quota"]], "isError": true]))
        let payload = ToolPayload(item)
        #expect(payload.isError)
        #expect(payload.result == [.text("quota"), .text("line before failure")])
        item.error = nil
        item.output = #"{"isError":true,"content":[{"type":"text","text":"quota"}]}"#
        #expect(ToolPayload(item).isError)
        #expect(ToolPayload(item).result == [.text("quota")])
    }

    private func encoded(_ value: JSONValue) throws -> String {
        String(decoding: try JSONEncoder().encode(value), as: UTF8.self)
    }

    private func tool(_ name: String, input: String? = nil, output: String? = nil) -> ItemModel {
        var item = ItemModel(id: "call", turnId: "turn", type: "toolCall")
        item.toolName = name
        item.argumentsJSON = input
        item.output = output
        return item
    }
}
