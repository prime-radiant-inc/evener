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

/// The opened call whose preview the content inside it belongs to, and the
/// content's place in that preview. The transcript keeps how far each Show
/// more of the preview grew, so scrolling the call away, leaving the
/// conversation or a relaunch keeps it grown. Content anywhere else, such
/// as Full details, has none and keeps its own counts.
struct PreviewGrowth {
    let presentation: TranscriptPresentation
    let blockID: String
    let place: String

    init(presentation: TranscriptPresentation, blockID: String, place: String = "") {
        self.presentation = presentation
        self.blockID = blockID
        self.place = place
    }

    func at(_ part: String) -> PreviewGrowth {
        PreviewGrowth(presentation: presentation, blockID: blockID, place: Self.place(place, then: part))
    }

    /// `part` inside `place`. A part's own "/" and "%" are escaped, so a
    /// key holding a slash never reads as two nested parts.
    static func place(_ place: String, then part: String) -> String {
        let escaped = part.replacingOccurrences(of: "%", with: "%25").replacingOccurrences(of: "/", with: "%2F")
        return place.isEmpty ? escaped : place + "/" + escaped
    }
}

extension EnvironmentValues {
    @Entry var previewGrowth: PreviewGrowth?
}

extension View {
    /// Puts what this view holds at `part` of an opened call's preview, so
    /// each Show more inside it grows on its own.
    func previewPlace(_ part: String) -> some View {
        transformEnvironment(\.previewGrowth) { $0 = $0?.at(part) }
    }
}

/// How many times one Show more was tapped: the transcript's count for its
/// place in an opened call's preview, else the view's own.
private struct ShowMoreSteps: DynamicProperty {
    /// Which of a view's controls this is, where a view holds more than one.
    let control: String
    @Environment(\.previewGrowth) private var growth
    @State private var own = 0

    init(_ control: String = "more") { self.control = control }

    @MainActor var count: Int {
        guard let growth else { return own }
        let place = growth.at(control)
        return growth.presentation.previewGrowth(of: place.blockID, at: place.place)
    }

    @MainActor func grow() {
        guard let growth else { own += 1; return }
        let place = growth.at(control)
        growth.presentation.growPreview(place.blockID, at: place.place)
    }
}

/// How much of a tool's content a view shows before and after Show more.
enum ShowMoreWindow {
    /// The parts of a result shown after `taps` of its Show more.
    static func parts(after taps: Int) -> Int { 20 + 20 * taps }
    /// The characters of a tool's prose shown after `taps` of its Show more.
    static func characters(after taps: Int) -> Int { 8_000 * (taps + 1) }
}

/// What a structured value lists of a collection. Showing a nested
/// collection's items and showing more of them are two controls, each with
/// its own count.
struct EntryWindow {
    let compact: Bool
    let depth: Int
    /// "Show N items" was tapped.
    let expanded: Bool
    /// How many times "Show more" was tapped.
    let more: Int
    /// The collection is a list that holds no object or list.
    var isPlainList = false

    /// A nested collection stands as its count until its items are shown.
    var collapsed: Bool { depth >= (compact ? 2 : 3) && !expanded }

    /// How many of `count` entries are listed.
    func visible(_ count: Int) -> Int {
        min(count, compact ? (depth == 0 || isPlainList ? 3 : 1) : 12 + 20 * more)
    }

    /// How many of `count` entries are left out.
    func hidden(_ count: Int) -> Int { count - visible(count) }
}

extension EntryWindow {
    /// The window on `value`, which sits inside `depth` other collections.
    init(of value: JSONValue, compact: Bool, depth: Int, expanded: Bool = false, more: Int = 0) {
        self.init(compact: compact, depth: depth, expanded: expanded, more: more, isPlainList: Self.isPlainList(value))
    }

    private static func isPlainList(_ value: JSONValue) -> Bool {
        guard case .array(let items) = value else { return false }
        return items.allSatisfy { item in
            switch item {
            case .array, .object: false
            default: true
            }
        }
    }
}

/// How much a compact preview leaves out, by what it is.
enum PreviewLeftOut {
    case items(Int), fields(Int), results(Int)
}

/// The line that ends a compact preview which leaves something out. The
/// whole of it is on the call's Full details.
private struct PreviewLeftOutLine: View {
    let leftOut: PreviewLeftOut

    var body: some View {
        words
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityIdentifier("tool.more")
    }

    private var words: Text {
        switch leftOut {
        case .items(let count):
            Text("^[\(count) more item](inflect: true)", comment: "On an opened tool call: how many of a list's items its preview leaves out.")
        case .fields(let count):
            Text("^[\(count) more field](inflect: true)", comment: "On an opened tool call: how many of an object's fields its preview leaves out.")
        case .results(let count):
            Text("^[\(count) more result](inflect: true)", comment: "On an opened tool call: how many of the call's results its preview leaves out.")
        }
    }
}

/// Recorded messages, structured values and resources from a tool. Each
/// part keeps its own reading order and uses the surrounding session's links.
struct ToolResultContent: View {
    let parts: [ToolPayload.Part]
    var compact = false
    /// The call failed, so a compact preview shows what went wrong: the last
    /// lines of its words, and a structured value's errors first, however
    /// deep they stand.
    var failed = false
    var rendersTerminalOutput = false
    /// How a literal result sits in the page. The conversation's opened step
    /// keeps it plain; an evidence page sets it in an inset block.
    var literalSurface: BlockSurfaceStyle = .plain
    let scope: SessionScope
    private var showMore = ShowMoreSteps()

    var body: some View {
        let count = min(parts.count, compact ? 2 : ShowMoreWindow.parts(after: showMore.count))
        VStack(alignment: .leading, spacing: compact ? 4 : 12) {
            ForEach(0..<count, id: \.self) { index in
                switch parts[index] {
                case .text(let text) where compact && failed, .literal(let text) where compact && failed:
                    CallPreviewLinesView(
                        preview: CallPreviewLines(text: text, of: .error, rendersTerminalOutput: true),
                        identifier: "tool.errorLines")
                case .text(let text):
                    ToolProse(source: text, compact: compact).previewPlace(String(index))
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
                        CodeBlockView(code: text, surface: literalSurface)
                    }
                case .message(let role, let text):
                    VStack(alignment: .leading, spacing: 3) {
                        Text(verbatim: role.capitalized).textStyle(.state).foregroundStyle(Theme.inkSecondary)
                        ToolProse(source: text, compact: compact)
                    }
                    .previewPlace(String(index))
                case .value(let value):
                    ToolValueContent(value: value, compact: compact, errorFirst: compact && failed).previewPlace(String(index))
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
            if count < parts.count {
                if compact {
                    PreviewLeftOutLine(leftOut: .results(parts.count - count))
                } else {
                    Button("Show more results") { showMore.grow() }
                        .accessibilityIdentifier("tool.showMore")
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// One labelled field of an object.
struct ToolField: View {
    let key: String
    let value: JSONValue
    var compact = false
    var depth = 0

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: ToolValueContent.label(key)).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            ToolValueContent(value: value, compact: compact, depth: depth + 1, field: key).previewPlace(key)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("tool.field." + key)
    }
}

/// Objects read as labelled fields. Arrays keep their original order.
/// Only visible entries are built when an external tool returns a large list.
struct ToolValueContent: View {
    let value: JSONValue
    var compact = false
    /// A failed call's preview: what says what went wrong is listed first,
    /// and a field or item holding a nested error shows that error's words.
    var errorFirst = false
    var depth = 0
    var field: String?
    private var showMore = ShowMoreSteps("more")
    private var showAll = ShowMoreSteps("all")

    var body: some View {
        switch value {
        case .object(let fields):
            if fields.isEmpty { Text("No fields").textStyle(.supporting) }
            else {
                let listed = Self.listedKeys(fields)
                let shown = errorFirst ? FailedResult.orderedKeys(listed, in: fields) : listed
                let context = shown.count == fields.count ? [] : fields.keys.filter { Self.identityKeys.contains($0) }.sorted()
                collection(count: shown.count, leftOut: PreviewLeftOut.fields) { visible in
                    ForEach(shown.prefix(visible), id: \.self) { key in
                        if let child = fields[key] {
                            if errorFirst, let words = FailedResult.errorWords(in: child) {
                                failedField(key, words)
                            } else {
                                property(key, child)
                            }
                        }
                    }
                    if !compact, !context.isEmpty {
                        DisclosureGroup("Identifiers") {
                            VStack(alignment: .leading, spacing: 8) {
                                ForEach(context, id: \.self) { key in
                                    if let child = fields[key] { property(key, child) }
                                }
                            }.frame(maxWidth: .infinity, alignment: .leading).padding(.vertical, 4)
                        }.tint(Theme.inkSecondary)
                            .accessibilityIdentifier("tool.identifiers")
                    }
                }
            }
        case .array(let items):
            if items.isEmpty { Text("No items").textStyle(.supporting) }
            else { collection(count: items.count, leftOut: PreviewLeftOut.items) { visible in
                let entries = errorFirst ? FailedResult.listed(items, limit: visible) : Array(0..<visible)
                ForEach(entries, id: \.self) { index in
                    if index != entries.first { Divider().accessibilityHidden(true) }
                    let words = errorFirst ? FailedResult.errorWords(in: items[index]) : nil
                    if case .object(let fields) = items[index],
                       let heading = Self.titleKeys.first(where: { fields[$0]?.stringValue?.isEmpty == false }),
                       let title = fields[heading]?.stringValue {
                        if let words {
                            VStack(alignment: .leading, spacing: 2) {
                                recordLabel(title: title, status: fields["status"]?.stringValue)
                                errorLines(words)
                            }
                        } else {
                            record(title: title, heading: heading, fields: fields).previewPlace(String(index))
                        }
                    } else if let words {
                        errorLines(words)
                    } else {
                        ToolValueContent(value: items[index], compact: compact, depth: depth + 1).previewPlace(String(index))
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

    private static let titleKeys = ["title", "name", "subject", "summary", "description", "task", "command"]
    static let identityKeys = LaunchReceiptFields.recordIdentityKeys

    private func property(_ key: String, _ child: JSONValue) -> some View {
        ToolField(key: key, value: child, compact: compact, depth: depth)
    }

    /// Put what the record describes before its bookkeeping fields. Unknown
    /// keys have a stable order so the view doesn't move as the call streams.
    private static func orderedKeys(_ fields: [String: JSONValue]) -> [String] {
        let first = (titleKeys + ["prompt", "message", "status", "reason"]).filter { fields[$0] != nil }
        return first + fields.keys.filter { !first.contains($0) }.sorted()
    }

    /// The fields an object lists: its identifiers only when it has no others.
    static func listedKeys(_ fields: [String: JSONValue]) -> [String] {
        let keys = orderedKeys(fields)
        let primary = keys.filter { !identityKeys.contains($0) }
        return primary.isEmpty ? keys : primary
    }

    /// A field that holds a nested error, as its name and that error's words.
    private func failedField(_ key: String, _ words: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: Self.label(key)).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            errorLines(words)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("tool.field." + key)
    }

    private func errorLines(_ words: String) -> some View {
        CallPreviewLinesView(
            preview: CallPreviewLines(text: words, of: .error, rendersTerminalOutput: true),
            identifier: "tool.errorLines")
    }

    private func recordLabel(title: String, status: String?) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: title).textStyle(.rowTitle).lineLimit(compact ? 2 : nil)
            if let status { Text(verbatim: Self.label(status)).textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
        }
    }

    @ViewBuilder private func record(title: String, heading: String, fields: [String: JSONValue]) -> some View {
        let status = fields["status"]?.stringValue
        let rest = fields.filter { $0.key != heading && !(status != nil && $0.key == "status") }
        let label = recordLabel(title: title, status: status)
        if compact || rest.isEmpty { label }
        else {
            DisclosureGroup {
                ToolValueContent(value: .object(rest), depth: depth + 1)
                    .padding(.vertical, 4)
            } label: { label }
            .tint(Theme.inkSecondary)
        }
    }

    /// A collection of `count` entries: `rows` draws as many of the first as
    /// it is given, and `leftOut` names the rest in a compact preview.
    @ViewBuilder private func collection(
        count: Int, leftOut: (Int) -> PreviewLeftOut, @ViewBuilder rows: (Int) -> some View
    ) -> some View {
        let window = EntryWindow(
            of: value, compact: compact, depth: depth, expanded: showAll.count > 0, more: showMore.count)
        if window.collapsed {
            if compact { Text("\(count) items").textStyle(.caption) }
            else { Button("Show \(count) items") { showAll.grow() }.accessibilityIdentifier("tool.showMore") }
        } else {
            VStack(alignment: .leading, spacing: compact ? 4 : 9) {
                rows(window.visible(count))
                let hidden = window.hidden(count)
                if hidden > 0 {
                    if compact {
                        PreviewLeftOutLine(leftOut: leftOut(hidden))
                    } else {
                        Button("Show more (\(hidden) remaining)") { showMore.grow() }
                            .accessibilityIdentifier("tool.showMore")
                    }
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
        let window = source.prefix(compact ? 320 : ShowMoreWindow.characters(after: showMore.count))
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
