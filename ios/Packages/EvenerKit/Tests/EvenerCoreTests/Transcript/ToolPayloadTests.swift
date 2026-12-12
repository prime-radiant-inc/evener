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
        var sent = tool("delegate_send", output: "earlier\nlatest\n[delegate_id dlg_1 · completed]")
        sent.raw = ["delegate_id": "dlg_1", "type": "delegate", "status": "completed", "output": "latest",
                    "earlier_results": [["output": "earlier", "action": "update"]]]
        let payload = ToolPayload(sent)
        #expect(payload.result == [.message(role: "agent", text: "earlier"), .message(role: "agent", text: "latest")])
        #expect(payload.metadata["earlier_results"] == [["action": "update"]])
        #expect(payload.metadata["output"] == nil)
        sent.raw = nil
        sent.output = "latest\n[delegate_id dlg_1 · completed]"
        #expect(ToolPayload(sent).result == [.message(role: "agent", text: "latest")])
        sent.output = "[diagnostic]\n[unrelated footer]"
        #expect(ToolPayload(sent).result == [.message(role: "agent", text: "[diagnostic]\n[unrelated footer]")])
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
