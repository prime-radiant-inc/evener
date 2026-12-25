import AppWireTypes
import Foundation

func receiptDiagnostic(_ text: String?) -> String? {
    guard let text, let separator = text.range(of: "\n\n") else { return nil }
    return String(text[separator.upperBound...]).trimmed.nonEmpty
}

/// The recorded input, the material a tool returned, and the facts about its execution.
/// Code and command output stay literal. Only a tool or content envelope grants a string JSON semantics.
public struct ToolPayload: Equatable, Sendable {
    public enum Part: Equatable, Sendable {
        case text(String)
        case literal(String)
        case completionReceipt(String)
        case message(role: String, text: String)
        case value(JSONValue)
        case attachment(kind: String, mimeType: String?, uri: String?, name: String? = nil)
        case image(ItemImage)
    }

    public let input: JSONValue?
    public private(set) var outgoingMessage: [Part] = []
    public private(set) var whiteboard: String?
    public private(set) var result: [Part] = []
    public private(set) var metadata: [String: JSONValue] = [:]
    public private(set) var isError: Bool

    public init(_ item: ItemModel) {
        input = item.argumentsJSON?.nonEmpty.map { Self.boundary($0) }
        isError = hasItemFailure(item)
        let name = item.toolName ?? ""
        let mcp = MCPToolName(name) != nil || item.type == "mcpToolCall"
        let hasImages = item.outputImages?.isEmpty == false
        let diagnostic = item.error.flatMap { $0.trimmed.isEmpty ? nil : appendOutput($0, mcp: mcp, hasImages: hasImages) }
        let output = item.output == item.error ? nil : item.output?.nonEmpty
        switch name {
        case "shell", "exec_command", "run_shell_command":
            let shell = shellOutput(output ?? item.raw?["output"]?.stringValue ?? "")
            if !shell.text.isEmpty { result.append(.literal(shell.text)) }
            metadata = item.raw?.objectMembers ?? [:]
            metadata.removeValue(forKey: "output")
            if let code = toolExitCode(item) ?? shell.exitCode { metadata["exit_code"] = .int(Int64(code)) }
            if shell.stillRunning { metadata["still_running"] = true }
            if shell.timedOut { metadata["timed_out"] = true }
            if shell.windowed { metadata["windowed"] = true }
            return
        case "write_file", "edit_file":
            // A successful mutation returns a summary. The source and edits live in the arguments.
            if let output, !isBinaryPayload(output) { result.append(isError ? .literal(output) : .completionReceipt(output)) }
            return
        case "read_file", "apply_patch":
            if let output, !isBinaryPayload(output) { result.append(.literal(output)) }
            return
        case "read_transcript", "read_session_transcript":
            if let output, !isError, let envelope = toolJSONResult(output) ?? Self.boundary(output).objectMembers,
               readTranscript(envelope, requestedRef: input?["transcript_ref"]?.stringValue) { return }
        case "notes_agent_set":
            if let fields = HousekeepingEvidence(item, arguments: input?.objectMembers ?? [:]),
               case .note(let note) = fields.change {
                whiteboard = note
                if let text = fields.output { result.append(.text(text)) }
                return
            }
        case _ where toolFamily(name) == .message:
            // The retired send carries its words as `message`.
            if let text = input?[name == "delegate_send" ? "content" : "message"]?.stringValue?.nonEmpty {
                outgoingMessage = [.text(text)]
            } else if let blocks = input?["input"]?.arrayElements {
                outgoingMessage = blocks.compactMap { block in
                    guard let type = block["type"]?.stringValue else { return nil }
                    if type == "text" { return block["text"]?.stringValue.map(Part.text) }
                    let mime = block["mediaType"]?.stringValue
                    let uri = block["url"]?.stringValue
                    let name = block["name"]?.stringValue?.nonEmpty
                    let path = block["path"]?.stringValue?.nonEmpty
                    let data = block["data"]?.stringValue?.nonEmpty
                    if type == "image", let src = Self.inlineImageSource(kind: type, mime: mime, data: data, uri: uri) {
                        return .image(ItemImage(src: src, name: name, path: path))
                    }
                    return .attachment(kind: type, mimeType: mime, uri: uri, name: name ?? path)
                }
            }
            // Manager input and a message to another session return a receipt,
            // never a reply from the recipient.
            if !isError, input?["input_mode"] != nil || messagedSession(input?.objectMembers ?? [:]) != nil {
                if let receipt = item.raw?.objectMembers ?? output.flatMap({ Self.boundary($0).objectMembers }) {
                    metadata = receipt
                } else if let output { metadata["receipt"] = .string(output) }
                return
            }
            if !isError { readDelegateReply(printed: output, state: item.raw?.objectMembers); return }
        default: break
        }
        if !isError, let raw = item.raw {
            if name == "job_list", var state = raw.objectMembers, let rows = state.removeValue(forKey: "items"),
               rows.arrayElements?.allSatisfy({ $0["id"]?.stringValue != nil }) == true {
                result = [.value(rows)]
                metadata = state
                return
            }
            if (name == "task_list" && taskSnapshot(raw) != nil)
                || (name == "job_watch" && raw.objectMembers.map(isRecognizedWatchResult) == true)
                || (["job_status", "job_stop"].contains(name) && raw["id"]?.stringValue != nil) {
                result = [.value(raw)]
                return
            }
        }
        let printed = output.map { appendOutput($0, mcp: mcp, hasImages: hasImages) }
        if let raw = item.raw, !raw.isNull, raw != printed, raw != diagnostic, !result.contains(.value(raw)) {
            if result.isEmpty {
                append(raw, hasImages: hasImages)
            } else if let fields = raw.objectMembers {
                metadata.merge(fields) { first, _ in first }
            } else { metadata["state"] = raw }
        }
    }

    private mutating func readDelegateReply(printed: String?, state: [String: JSONValue]?) {
        var fields = state ?? [:]
        var earlier = fields.removeValue(forKey: "earlier_results")?.arrayElements ?? []
        for index in earlier.indices {
            guard var row = earlier[index].objectMembers else { continue }
            if let text = row.removeValue(forKey: "output")?.stringValue?.nonEmpty ?? row.string("reason")?.nonEmpty {
                result.append(.message(role: "agent", text: text))
            }
            earlier[index] = .object(row)
        }
        if !earlier.isEmpty { fields["earlier_results"] = .array(earlier) }
        if let reply = fields.removeValue(forKey: "output")?.stringValue?.nonEmpty {
            result.append(.message(role: "agent", text: reply))
        } else if earlier.isEmpty, fields["action"] != nil, let diagnostic = receiptDiagnostic(printed) {
            fields["diagnostic"] = .string(diagnostic)
        } else if earlier.isEmpty, fields["action"] == nil, fields["running_in_background"] != true, let printed {
            var text = printed
            let tail = lastLine(printed.trimmingCharacters(in: .newlines))
            if tail.hasPrefix("[delegate_id "), tail.hasSuffix("]"), tail.contains(" · "),
               let range = text.range(of: tail, options: .backwards) {
                text = String(text[..<range.lowerBound]).trimmingCharacters(in: .newlines)
                if state == nil { fields["receipt"] = .string(tail) }
            }
            if !text.isEmpty { result.append(.message(role: "agent", text: text)) }
        }
        metadata = fields
    }

    private mutating func readTranscript(_ envelope: [String: JSONValue], requestedRef: String?) -> Bool {
        var fields = envelope
        if let format = fields.string("format"), let content = fields.removeValue(forKey: "content")?.stringValue {
            let ref = fields.string("transcript_ref") ?? requestedRef
            if ref?.hasPrefix("job:") == true, content.hasPrefix("# Shell Job "),
               let start = content.range(of: "\n```text\n"),
               let end = content.range(of: "\n```\n", options: .backwards), start.upperBound <= end.lowerBound {
                result.append(.text(String(content[..<start.lowerBound])))
                result.append(.literal(String(content[start.upperBound..<end.lowerBound])))
            } else if format == "jsonl" || format == "outline" || fields.string("content_type") == "text/plain" {
                result.append(.literal(content))
            } else { result.append(.text(content)) }
            if var expansion = fields["expansion"]?.objectMembers, let part = Self.transcriptPage(&expansion) {
                result.append(part)
                fields["expansion"] = .object(expansion)
            }
        } else if fields.string("representation") == "raw_bytes",
                  var page = fields["page"]?.objectMembers, let part = Self.transcriptPage(&page) {
            result.append(part)
            fields["page"] = .object(page)
        } else { return false }
        metadata = fields
        return true
    }

    private static func transcriptPage(_ page: inout [String: JSONValue]) -> Part? {
        guard let data = page.string("data") else { return nil }
        switch page.string("encoding") {
        case "utf-8", "utf8":
            page["data"] = nil
            return .literal(data)
        case "base64":
            guard let bytes = Data(base64Encoded: data) else { return nil }
            page["data"] = nil
            if let text = String(data: bytes, encoding: .utf8) { return .literal(text) }
            return .attachment(kind: "binary", mimeType: "application/octet-stream", uri: nil)
        default: return nil
        }
    }

    /// A JSON-encoded object or array can itself have been passed through a string-valued field.
    /// Quoted prose, scalar text, and values *inside* an ordinary object keep their original spelling.
    private static func boundary(_ source: String) -> JSONValue {
        var text = source
        for _ in 0..<3 {
            guard let first = text.first(where: { !$0.isWhitespace }), "{[\"".contains(first),
                  let decoded = try? JSONDecoder().decode(JSONValue.self, from: Data(text.utf8)) else { break }
            if case .string(let inner) = decoded { text = inner; continue }
            return decoded
        }
        return .string(source)
    }

    @discardableResult private mutating func appendOutput(_ output: String, mcp: Bool, hasImages: Bool) -> JSONValue {
        var text = output
        if mcp && text.hasPrefix("[MCP Error] ") {
            isError = true
            text.removeFirst("[MCP Error] ".count)
        }
        let parsed = Self.boundary(text)
        // The Go MCP client joins plain text and individually marshaled non-text blocks with newlines.
        if mcp, case .string = parsed, text.contains("\n") {
            var prose: [Substring] = []
            for line in text.split(separator: "\n", omittingEmptySubsequences: false) {
                let block = Self.boundary(String(line))
                if Self.contentBlock(block) {
                    if !prose.isEmpty { append(Self.boundary(prose.joined(separator: "\n")), hasImages: hasImages); prose = [] }
                    append(block, hasImages: hasImages)
                } else { prose.append(line) }
            }
            if !prose.isEmpty { append(Self.boundary(prose.joined(separator: "\n")), hasImages: hasImages) }
        } else { append(parsed, hasImages: hasImages) }
        return parsed
    }

    private static func contentBlock(_ value: JSONValue) -> Bool {
        guard let kind = value["type"]?.stringValue ?? value["kind"]?.stringValue else { return false }
        switch kind {
        case "text", "input_text", "output_text": return value["text"]?.stringValue != nil
        case "image", "audio", "document":
            return value["data"]?.stringValue != nil || value["source"]?.objectMembers != nil || value[kind]?.objectMembers != nil
        case "image_url", "input_image": return value["image_url"] != nil
        case "resource": return value["resource"]?.objectMembers != nil
        case "resource_link": return value["uri"]?.stringValue != nil
        case "tool_result": return value["content"] != nil
        default: return false
        }
    }

    private static func inlineImageSource(kind: String?, mime: String?, data: String?, uri: String?) -> String? {
        if let mime, mime.hasPrefix("image/"), let data { return "data:\(mime);base64,\(data)" }
        if ["image", "image_url", "input_image"].contains(kind), let uri, uri.hasPrefix("data:image/") { return uri }
        return nil
    }

    private mutating func append(_ value: JSONValue, hasImages: Bool, depth: Int = 0) {
        guard depth < 20 else { result.append(.value(value)); return }
        if let text = value.stringValue {
            if !text.isEmpty { result.append(.text(text)) }
            return
        }
        if let values = value.arrayElements, !values.isEmpty, values.allSatisfy({ Self.contentBlock($0) || Self.messageRole($0) != nil }) {
            for block in values { append(block, hasImages: hasImages, depth: depth + 1) }
            return
        }
        guard var fields = value.objectMembers else { result.append(.value(value)); return }
        if let role = Self.messageRole(value), let content = fields["content"] {
            for block in content.arrayElements ?? [content] {
                if let text = block.stringValue ?? block["text"]?.stringValue {
                    result.append(.message(role: role, text: text))
                } else { append(block, hasImages: hasImages, depth: depth + 1) }
            }
            return
        }
        let kind = fields.string("type") ?? fields.string("kind")
        if Self.contentBlock(value) {
            switch kind {
            case "text", "input_text", "output_text":
                if let text = fields.string("text") { append(Self.boundary(text), hasImages: hasImages, depth: depth + 1) }
            case "tool_result":
                if fields["is_error"] == true { isError = true }
                if let content = fields["content"] {
                    append(content.stringValue.map(Self.boundary) ?? content, hasImages: hasImages, depth: depth + 1)
                }
            default:
                let resource = fields["resource"]?.objectMembers ?? fields["source"]?.objectMembers
                    ?? fields[kind ?? ""]?.objectMembers ?? fields
                let mime = resource.string("mimeType") ?? resource.string("media_type")
                let uri = resource.string("uri") ?? resource.string("url") ?? fields.string("image_url") ?? fields["image_url"]?["url"]?.stringValue
                let data = resource.string("data") ?? resource.string("blob")
                if let src = Self.inlineImageSource(kind: kind, mime: mime, data: data, uri: uri) {
                    if !hasImages { result.append(.image(ItemImage(src: src))) }
                } else {
                    result.append(.attachment(kind: kind ?? "resource", mimeType: mime, uri: uri))
                    if let text = resource.string("text") { result.append(.text(text)) }
                }
            }
            return
        }
        if fields.string("jsonrpc") == "2.0", let body = fields["result"] ?? fields["error"] {
            if fields["error"] != nil { isError = true }
            append(body, hasImages: hasImages, depth: depth + 1)
            return
        }
        let blocks = fields["content"]?.arrayElements
        if fields["structuredContent"] != nil || (blocks != nil && (fields["isError"] != nil ||
            blocks?.contains(where: { Self.contentBlock($0) || Self.messageRole($0) != nil }) == true)) {
            let structured = fields.removeValue(forKey: "structuredContent")
            let content = fields.removeValue(forKey: "content")
            if fields.removeValue(forKey: "isError") == true { isError = true }
            let start = result.count
            for block in content?.arrayElements ?? content.map({ [$0] }) ?? [] {
                append(block, hasImages: hasImages, depth: depth + 1)
            }
            if let structured, !result[start...].contains(.value(structured)) { result.append(.value(structured)) }
            metadata.merge(fields) { first, _ in first }
            return
        }
        result.append(.value(value))
    }

    private static func messageRole(_ value: JSONValue) -> String? {
        guard let role = value["role"]?.stringValue,
              ["user", "assistant", "agent", "system", "developer", "tool"].contains(role),
              let content = value["content"], content.stringValue != nil || content.arrayElements != nil else { return nil }
        return role
    }
}
