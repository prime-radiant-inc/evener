import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The first part of an expanded call. Its row opens the complete evidence.
struct InlineToolPreview: View {
    let activity: Activity
    let scope: SessionScope

    var body: some View {
        let details = InlineToolDetails(activity.item, summary: activity.summary,
                                        intent: activity.intent, completed: activity.state == .completed, scope: scope)
        if !details.outgoingMessage.isEmpty {
            ToolPreviewSection(title: nil, identifier: "transcript.outgoingMessage") {
                ToolResultContent(parts: details.outgoingMessage, compact: true, scope: scope)
            }
            .contentShape(.accessibility, Rectangle())
        }
        if let note = details.whiteboard {
            ToolPreviewSection(title: nil, identifier: "transcript.agentNote") {
                if let progress = WhiteboardProgress(note) {
                    WhiteboardRows(progress: progress, compact: true)
                } else {
                    ToolProse(source: note, compact: true)
                }
            }
        }
        if let input = details.arguments {
            ToolPreviewSection(title: Text("Arguments"), identifier: "transcript.toolInput") {
                ToolValueContent(value: input, compact: true)
            }
        }
        if let source = details.submittedSource {
            ToolPreviewSection(title: Text("Submitted source"), identifier: "transcript.writeSource") {
                if source.isEmpty {
                    Text("Empty file").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                } else {
                    ToolResultContent(parts: [.literal(source)], compact: true, scope: scope)
                }
            }
        }
        if let diff = details.diff {
            InlineDiffPreviewView(preview: diff)
        } else if let changes = details.changes {
            ToolPreviewSection(title: Text("Changes"), identifier: "transcript.toolChanges") {
                ToolResultContent(parts: [.literal(changes)], compact: true, scope: scope)
            }
        }
        if let read = details.read {
            InlineSourcePreviewView(preview: read)
        }
        if let command = details.command {
            InlineCommandPreviewView(preview: command, scope: scope)
        }
        if !details.isError, case .jobWatch = activity.summary,
           case let .watch(operation, state) = ToolEvidence(activity.item),
           let watches = WatchToolResult(operation: operation, state: state) {
            ToolPreviewSection(title: Text("Watches"), identifier: "transcript.toolOutput") {
                WatchToolRows(result: watches, scope: scope, compact: true)
            }
        } else if !details.result.isEmpty {
            ToolPreviewSection(title: details.isError ? Text("Error") : (details.arguments != nil ? Text("Output") : nil), identifier: "transcript.toolOutput") {
                ToolResultContent(parts: details.result, compact: !details.isError,
                                  rendersTerminalOutput: toolFamily(activity.toolName ?? "") == .shell, scope: scope)
            }
        }
    }
}

struct WhiteboardRows: View {
    let progress: WhiteboardProgress
    let compact: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: compact ? 6 : 12) {
            SessionMarkdownText(progress.summary, style: compact ? .rowTitle : .message)
            Grid(alignment: .leading, horizontalSpacing: 10, verticalSpacing: 6) {
                GridRow(alignment: .firstTextBaseline) {
                    Text("Now").textStyle(.caption).fontWeight(.semibold).foregroundStyle(Theme.accentInk)
                    SessionMarkdownText(progress.now, style: compact ? .supporting : .message)
                        .accessibilityIdentifier("whiteboard.now")
                }
                GridRow(alignment: .firstTextBaseline) {
                    Text("Next").textStyle(.caption).fontWeight(.semibold).foregroundStyle(Theme.inkSecondary)
                    VStack(alignment: .leading, spacing: 4) {
                        ForEach(progress.next.indices, id: \.self) { index in
                            SessionMarkdownText(progress.next[index], style: compact ? .supporting : .message)
                                .accessibilityIdentifier("whiteboard.next.\(index)")
                        }
                    }
                }
            }
        }
        .fixedSize(horizontal: false, vertical: true)
    }
}

struct InlineToolDetails {
    let arguments: JSONValue?
    let outgoingMessage: [ToolPayload.Part]
    let whiteboard: String?
    let submittedSource: String?
    private let changedLines: UnifiedDiff?
    var changes: String? { changedLines?.patchText }
    let read: InlineSourcePreview?
    let diff: InlineDiffPreview?
    let command: InlineCommandPreview?
    let result: [ToolPayload.Part]
    let isError: Bool

    @MainActor init(_ item: ItemModel, summary: ToolSummary?, intent: String?, completed: Bool, scope: SessionScope? = nil) {
        let payload = ToolPayload(item)
        outgoingMessage = payload.outgoingMessage
        whiteboard = payload.whiteboard
        if case .message = summary, outgoingMessage.isEmpty {
            arguments = payload.input
        } else {
            arguments = Self.extraInput(payload.input, summary: summary, intent: intent)
        }
        let evidence = Self.evidence(item, completed: completed, isError: payload.isError)
        read = Self.sourcePreview(evidence)
        (changedLines, diff) = Self.fileChanges(evidence)
        command = Self.commandPreview(evidence, item: item, completed: completed)
        if case .written(_, let source) = evidence { submittedSource = source } else { submittedSource = nil }
        if submittedSource != nil || changedLines != nil || read != nil || command != nil {
            result = []
        } else if let scope, item.toolName == "job_list" {
            result = payload.resultsFollowingAgentRows(in: scope, item: item)
        } else {
            result = Self.parts(payload, item: item, summary: summary)
        }
        isError = payload.isError
    }

    /// The evidence a preview can specialize. File mutations wait until they
    /// complete; a read or a command can show what it already returned.
    private static func evidence(_ item: ItemModel, completed: Bool, isError: Bool) -> ToolEvidence? {
        guard !isError else { return nil }
        switch toolFamily(item.toolName ?? "") {
        case .edit:
            return completed ? ToolEvidence(item) : nil
        case .read, .shell:
            return ToolEvidence(item)
        default:
            return nil
        }
    }

    private static func sourcePreview(_ evidence: ToolEvidence?) -> InlineSourcePreview? {
        guard case .file(_, let content?, _) = evidence else { return nil }
        // read_file returns N<TAB>text. The first non-source line ends the excerpt.
        var shown: [InlineSourcePreview.Line] = []
        var count = 0
        for line in content.utf8.lazy.split(separator: UInt8(ascii: "\n"), omittingEmptySubsequences: false) {
            guard let tab = line.firstIndex(of: UInt8(ascii: "\t")),
                let number = readFileLineNumber(String(decoding: line[...tab], as: UTF8.self)), number > 0
            else { break }
            if count < sourcePreviewLines {
                let text = String(decoding: line[line.index(after: tab)...], as: UTF8.self)
                shown.append(.init(number: number, text: compactLine(text)))
            }
            count += 1
        }
        return shown.isEmpty ? nil : InlineSourcePreview(lines: shown, hiddenCount: count - shown.count)
    }

    private static func fileChanges(_ evidence: ToolEvidence?) -> (UnifiedDiff?, InlineDiffPreview?) {
        let diff: UnifiedDiff
        let stats: DiffStats
        let keepsPaths: Bool
        switch evidence {
        case .edit(_, let edit, let editStats):
            diff = edit
            stats = editStats
            keepsPaths = false
        case .patch(let files, let patch, let patchStats):
            diff = patch
            stats = patchStats
            keepsPaths = files.count > 1 || patch.files.contains { $0.change != .modified }
        default:
            return (nil, nil)
        }
        let changed = diff.lines.filter { line in
            line.kind == .added || line.kind == .removed
                || (keepsPaths && line.kind == .fileHeader && line.text != "*** Begin Patch" && line.text != "*** End Patch")
        }
        if keepsPaths {
            guard changed.contains(where: { $0.kind == .added || $0.kind == .removed }) else { return (nil, nil) }
            return (UnifiedDiff(lines: changed), nil)
        }
        guard !changed.isEmpty else { return (nil, nil) }
        let shown = changed.prefix(diffPreviewLines).map { line in
            var preview = line
            preview.text = compactLine(line.text)
            return preview
        }
        return (UnifiedDiff(lines: changed), InlineDiffPreview(
            lines: shown, added: stats.added, removed: stats.removed, hiddenCount: changed.count - shown.count))
    }

    private static func compactLine(_ text: String) -> String {
        let excerpt = text.prefix(320)
        return excerpt.endIndex == text.endIndex ? text : String(excerpt) + "…"
    }

    private static func commandPreview(
        _ evidence: ToolEvidence?, item: ItemModel, completed: Bool
    ) -> InlineCommandPreview? {
        guard case .command(let command) = evidence else { return nil }
        guard completed || !command.output.text.isEmpty || command.exitCode != nil else { return nil }
        let duration: TimeInterval? = if let started = item.startedAt, let finished = item.completedAt, finished >= started {
            finished.timeIntervalSince(started)
        } else {
            nil
        }
        return InlineCommandPreview(
            exitCode: command.exitCode, duration: duration, completed: completed, output: command.output)
    }

    /// File operations, searches and shell commands already name their
    /// targets. For other tools, show the arguments behind the stated intent.
    private static func extraInput(_ input: JSONValue?, summary: ToolSummary?, intent: String?) -> JSONValue? {
        switch summary {
        case .mcp, .other, .job, nil:
            if case .object(var fields) = input {
                if let intent, fields["intent"]?.stringValue == intent { fields.removeValue(forKey: "intent") }
                return fields.isEmpty ? nil : .object(fields)
            }
            return input
        default:
            return nil
        }
    }

    private static func parts(_ payload: ToolPayload, item: ItemModel, summary: ToolSummary?) -> [ToolPayload.Part] {
        guard !payload.isError, payload.result.count == 1 else { return payload.result }
        switch summary {
        case .webFetch:
            if case .fetch(_, _, let text?) = ToolEvidence(item), text != item.output { return [.text(text)] }
        case .useSkill:
            if case .skill(let skill) = ToolEvidence(item) { return [.text(skill.instructions)] }
        default: break
        }
        return payload.result
    }
}

private let sourcePreviewLines = 8
private let diffPreviewLines = 8

/// A titled block of compact evidence. The step row draws the one inset
/// behind the header and its preview, so sections keep the reading edge.
struct ToolPreviewSection<Content: View>: View {
    let title: Text?
    let identifier: String
    @ViewBuilder let content: Content
    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            if let title { title.textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
            content
                .environment(\.wrapsToolContent, true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.bottom, 8)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }
}
