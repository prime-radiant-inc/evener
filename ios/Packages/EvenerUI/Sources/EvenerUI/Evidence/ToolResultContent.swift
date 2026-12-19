import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

extension ToolPayload {
    /// The dedicated agent rows already navigate to these children. Keep
    /// shell jobs, unmatched records and any other evidence in the result.
    @MainActor func resultsFollowingAgentRows(in scope: SessionScope, item: ItemModel) -> [Part] {
        guard item.toolName == "job_list", !isError,
              case .value(.array(let jobs))? = result.first,
              case .array(let recorded)? = item.raw?["items"], jobs == recorded else { return result }
        let remaining = jobs.filter { scope.inlineAgent(inJobListEntry: $0) == nil }
        var parts = Array(result.dropFirst())
        if !remaining.isEmpty { parts.insert(.value(.array(remaining)), at: 0) }
        return parts
    }
}

/// The opened call whose preview the content inside it belongs to. The
/// transcript keeps how far Show more grew that preview, so scrolling the
/// call away, leaving the conversation or a relaunch keeps it grown.
struct PreviewGrowth {
    let presentation: TranscriptPresentation
    let blockID: String
}

extension EnvironmentValues {
    @Entry var previewGrowth: PreviewGrowth?
}

/// How many times Show more was tapped in the content around it: the
/// transcript's count for an opened call's preview, else the view's own.
/// Every Show more of one preview shares the count.
private struct ShowMoreSteps: DynamicProperty {
    @Environment(\.previewGrowth) private var growth
    @State private var own = 0

    @MainActor var count: Int {
        guard let growth else { return own }
        return growth.presentation.previewGrowth[growth.blockID] ?? 0
    }

    @MainActor func grow() {
        if let growth { growth.presentation.growPreview(growth.blockID) } else { own += 1 }
    }
}

/// Recorded messages, structured values and resources from a tool. Each
/// part keeps its own reading order and uses the surrounding session's links.
struct ToolResultContent: View {
    let parts: [ToolPayload.Part]
    var compact = false
    var rendersTerminalOutput = false
    let scope: SessionScope
    private var showMore = ShowMoreSteps()

    var body: some View {
        let count = min(parts.count, compact ? 2 : 20 * (showMore.count + 1))
        VStack(alignment: .leading, spacing: compact ? 4 : 12) {
            ForEach(0..<count, id: \.self) { index in
                switch parts[index] {
                case .text(let text):
                    ToolProse(source: text, compact: compact)
                case .completionReceipt(let text):
                    if compact {
                        Text(verbatim: String(text.prefix(320))).textStyle(.supporting).lineLimit(3)
                    } else {
                        Text(verbatim: text).textStyle(.supporting).textSelection(.enabled)
                    }
                case .literal(let text):
                    if compact {
                        let preview = text.prefix(320)
                        let end = preview.lastIndex(where: { !$0.isNewline }).map { preview.index(after: $0) } ?? preview.startIndex
                        let window = String(preview[..<end])
                        let output = rendersTerminalOutput
                            ? Text(AttributedString(terminalLines: TerminalOutput(parsing: window).lines))
                            : Text(verbatim: window)
                        output.textStyle(.code).lineLimit(3)
                    } else {
                        CodeBlockView(code: text, surface: .plain)
                    }
                case .message(let role, let text):
                    VStack(alignment: .leading, spacing: 3) {
                        Text(verbatim: role.capitalized).textStyle(.state).foregroundStyle(Theme.inkSecondary)
                        ToolProse(source: text, compact: compact)
                    }
                case .value(let value):
                    ToolValueContent(value: value, compact: compact)
                case .image(let image):
                    EvidenceImages(scope: scope, images: [image])
                case .attachment(let kind, let mimeType, let uri, let name):
                    VStack(alignment: .leading, spacing: 3) {
                        Label { Text(verbatim: name ?? mimeType ?? kind.capitalized) } icon: { Image(systemName: "paperclip") }
                        if let uri, !uri.hasPrefix("data:") {
                            if let url = URL(string: uri), MarkdownLinks.isExternal(url) {
                                Link(destination: url) { Text(verbatim: uri) }
                            } else { Text(verbatim: uri).textSelection(.enabled) }
                        }
                    }.textStyle(.supporting)
                }
            }
            if count < parts.count, !compact {
                Button("Show more results") { showMore.grow() }
                    .accessibilityIdentifier("tool.showMore")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .environment(\.wrapsToolContent, true)
    }
}

/// Objects read as labelled fields. Arrays keep their original order.
/// Only visible entries are built when an external tool returns a large list.
struct ToolValueContent: View {
    let value: JSONValue
    var compact = false
    var depth = 0
    var field: String?
    private var showMore = ShowMoreSteps()

    var body: some View {
        switch value {
        case .object(let fields):
            if fields.isEmpty { Text("No fields").textStyle(.supporting) }
            else {
                let keys = Self.orderedKeys(fields)
                let context = keys.filter { Self.identityKeys.contains($0) }
                let primary = keys.filter { !Self.identityKeys.contains($0) }
                let shown = primary.isEmpty ? keys : primary
                collection(count: shown.count) {
                    ForEach(shown.prefix(visible(shown.count)), id: \.self) { key in
                        if let child = fields[key] {
                            property(key, child)
                        }
                    }
                    if !compact, !primary.isEmpty, !context.isEmpty {
                        DisclosureGroup("Identifiers") {
                            VStack(alignment: .leading, spacing: 8) {
                                ForEach(context, id: \.self) { key in
                                    if let child = fields[key] { property(key, child) }
                                }
                            }.frame(maxWidth: .infinity, alignment: .leading).padding(.vertical, 4)
                        }.tint(Theme.inkSecondary)
                    }
                }
            }
        case .array(let items):
            if items.isEmpty { Text("No items").textStyle(.supporting) }
            else { collection(count: items.count) {
                ForEach(0..<visible(items.count), id: \.self) { index in
                    if index > 0 { Divider().accessibilityHidden(true) }
                    if case .object(let fields) = items[index],
                       let heading = Self.titleKeys.first(where: { fields[$0]?.stringValue?.isEmpty == false }),
                       let title = fields[heading]?.stringValue {
                        record(title: title, heading: heading, fields: fields)
                    } else {
                        ToolValueContent(value: items[index], compact: compact, depth: depth + 1)
                    }
                }
            } }
        case .string(let text):
            if let field, ["command", "cmd", "code", "source", "patch", "diff", "file_path", "path", "cwd"].contains(field) {
                Text(verbatim: compact ? String(text.prefix(300)) : text).textStyle(.code)
                    .lineLimit(compact ? 3 : nil).textSelection(.enabled)
                    .fixedSize(horizontal: false, vertical: true)
            } else {
                ToolProse(source: text, compact: compact)
            }
        case .bool(let on):
            (on ? Text("Yes") : Text("No")).textStyle(.supporting)
        case .null:
            Text("None").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
        case .int(let number):
            Text(verbatim: String(number)).textStyle(.supporting).textSelection(.enabled)
        case .double(let number):
            Text(verbatim: String(number)).textStyle(.supporting).textSelection(.enabled)
        }
    }

    private func visible(_ count: Int) -> Int { min(count, compact ? (depth == 0 ? 3 : 1) : 12 + 20 * showMore.count) }

    private static let titleKeys = ["title", "name", "subject", "summary", "description", "task", "command"]
    private static let identityKeys: Set<String> = ["id", "job_id", "delegate_id", "work_id", "session_id", "watch_id", "transcript_ref"]

    private func property(_ key: String, _ child: JSONValue) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: Self.label(key)).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            ToolValueContent(value: child, compact: compact, depth: depth + 1, field: key)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("tool.field." + key)
    }

    /// Put what the record describes before its bookkeeping fields. Unknown
    /// keys have a stable order so the view doesn't move as the call streams.
    private static func orderedKeys(_ fields: [String: JSONValue]) -> [String] {
        let first = (titleKeys + ["prompt", "message", "status", "reason"]).filter { fields[$0] != nil }
        return first + fields.keys.filter { !first.contains($0) }.sorted()
    }

    @ViewBuilder private func record(title: String, heading: String, fields: [String: JSONValue]) -> some View {
        let status = fields["status"]?.stringValue
        let rest = fields.filter { $0.key != heading && !(status != nil && $0.key == "status") }
        let label = VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: title).textStyle(.rowTitle).lineLimit(compact ? 2 : nil)
            if let status { Text(verbatim: Self.label(status)).textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
        }
        if compact || rest.isEmpty { label }
        else {
            DisclosureGroup {
                ToolValueContent(value: .object(rest), depth: depth + 1)
                    .padding(.vertical, 4)
            } label: { label }
            .tint(Theme.inkSecondary)
        }
    }

    @ViewBuilder private func collection(count: Int, @ViewBuilder rows: () -> some View) -> some View {
        if depth >= (compact ? 2 : 3) && showMore.count == 0 {
            if compact { Text("\(count) items").textStyle(.caption) }
            else { Button("Show \(count) items") { showMore.grow() }.accessibilityIdentifier("tool.showMore") }
        } else {
            VStack(alignment: .leading, spacing: compact ? 4 : 9) {
                rows()
                if count > visible(count), !compact {
                    Button("Show more (\(count - visible(count)) remaining)") { showMore.grow() }
                        .accessibilityIdentifier("tool.showMore")
                }
            }
        }
    }

    static func label(_ key: String) -> String {
        let words = key.replacingOccurrences(of: #"([a-z0-9])([A-Z])"#, with: "$1 $2", options: .regularExpression)
            .replacingOccurrences(of: "_", with: " ")
        return words.split(separator: " ").enumerated().map { index, token in
            if ["id", "url", "uri", "pid", "mime"].contains(token.lowercased()) { return token.uppercased() }
            return index == 0 ? token.prefix(1).uppercased() + token.dropFirst() : String(token)
        }.joined(separator: " ")
    }
}

struct ToolProse: View {
    let source: String
    let compact: Bool
    @State private var content = MarkdownContent()
    private var showMore = ShowMoreSteps()

    var body: some View {
        let window = source.prefix(compact ? 320 : 8_000 * (showMore.count + 1))
        if compact {
            SessionMarkdownText(String(window), style: .supporting).lineLimit(3)
        } else {
            VStack(alignment: .leading, spacing: 8) {
                if window.contains("\n") || window.hasPrefix("#") {
                    MarkdownView(content, compactHeadings: true)
                        .task(id: window) { await content.update(String(window), isStreaming: false).value }
                } else {
                    SessionMarkdownText(String(window)).fixedSize(horizontal: false, vertical: true)
                }
                if window.endIndex < source.endIndex {
                    Button("Show more text") { showMore.grow() }
                        .accessibilityIdentifier("tool.showMore")
                }
            }
        }
    }
}
