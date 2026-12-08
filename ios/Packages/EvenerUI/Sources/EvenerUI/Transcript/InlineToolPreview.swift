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
        let needsResultLabel = details.arguments != nil || details.submittedSource != nil || details.changes != nil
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
        if let changes = details.changes {
            if let diff = details.diff {
                InlineDiffPreviewView(preview: diff)
            } else {
                ToolPreviewSection(title: Text("Changes"), identifier: "transcript.toolChanges") {
                    ToolResultContent(parts: [.literal(changes)], compact: true, scope: scope)
                }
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
            ToolPreviewSection(title: details.isError ? Text("Error") : (needsResultLabel ? Text("Output") : nil), identifier: "transcript.toolOutput") {
                ToolResultContent(parts: details.result, compact: true,
                                  rendersTerminalOutput: toolFamily(activity.toolName ?? "") == .shell, scope: scope)
            }
        }
    }
}

struct InlineToolDetails {
    let arguments: JSONValue?
    let submittedSource: String?
    let changes: String?
    let read: InlineSourcePreview?
    let diff: InlineDiffPreview?
    let command: InlineCommandPreview?
    let result: [ToolPayload.Part]
    let isError: Bool

    @MainActor init(_ item: ItemModel, summary: ToolSummary?, intent: String?, completed: Bool, scope: SessionScope? = nil) {
        let payload = ToolPayload(item)
        arguments = Self.extraInput(payload.input, summary: summary, intent: intent)
        let evidence = Self.evidence(item, completed: completed, isError: payload.isError)
        read = Self.sourcePreview(evidence)
        diff = Self.diffPreview(evidence)
        command = Self.commandPreview(evidence, item: item, completed: completed)
        switch evidence {
        case .written(_, let source):
            submittedSource = source
            changes = nil
        case .edit(_, let diff, _):
            submittedSource = nil
            changes = Self.changedText(diff, keepsPaths: false)
        case .patch(_, let diff, _):
            submittedSource = nil
            changes = Self.changedText(diff, keepsPaths: true)
        default:
            submittedSource = nil
            changes = nil
        }
        if submittedSource != nil || changes != nil || read != nil || command != nil {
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
        switch item.toolName {
        case "write_file", "edit_file", "apply_patch":
            return completed && !isError ? ToolEvidence(item) : nil
        case "read_file", "shell", "exec_command", "run_shell_command":
            return isError ? nil : ToolEvidence(item)
        default:
            return nil
        }
    }

    private static func sourcePreview(_ evidence: ToolEvidence?) -> InlineSourcePreview? {
        guard case .file(_, let content?, _) = evidence else { return nil }
        let parsed = numberedLines(content)
        guard !parsed.isEmpty else { return nil }
        let shown = Array(parsed.prefix(sourcePreviewLines))
        return InlineSourcePreview(lines: shown, hiddenCount: parsed.count - shown.count)
    }

    /// read_file numbers every line it returns as "N<TAB>text". A footer or
    /// any other line after the numbered block is not source, so it ends the
    /// excerpt instead of becoming a line of code.
    private static func numberedLines(_ content: String) -> [InlineSourcePreview.Line] {
        var raw = content.components(separatedBy: "\n")
        if raw.last == "" { raw.removeLast() }
        var lines: [InlineSourcePreview.Line] = []
        for line in raw {
            guard let tab = line.firstIndex(of: "\t"),
                let number = Int(line[..<tab].trimmingCharacters(in: .whitespaces)), number > 0
            else { break }
            lines.append(InlineSourcePreview.Line(number: number, text: String(line[line.index(after: tab)...])))
        }
        return lines
    }

    private static func diffPreview(_ evidence: ToolEvidence?) -> InlineDiffPreview? {
        let diff: UnifiedDiff
        let stats: DiffStats
        switch evidence {
        case .edit(_, let edit, let editStats):
            diff = edit
            stats = editStats
        case .patch(let files, let patch, let patchStats):
            // A multi-file patch names its files in headers the grouped
            // preview omits; keep the path-bearing text instead.
            guard files.count <= 1 else { return nil }
            diff = patch
            stats = patchStats
        default:
            return nil
        }
        let changed = diff.lines.filter { $0.kind == .added || $0.kind == .removed }
        guard !changed.isEmpty else { return nil }
        let shown = Array(changed.prefix(diffPreviewLines))
        return InlineDiffPreview(
            lines: shown, added: stats.added, removed: stats.removed, hiddenCount: changed.count - shown.count)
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

    private static func changedText(_ diff: UnifiedDiff, keepsPaths: Bool) -> String? {
        let lines = diff.lines.filter { line in
            line.kind == .added || line.kind == .removed
                || (keepsPaths && line.kind == .fileHeader && line.text != "*** Begin Patch" && line.text != "*** End Patch")
        }
        guard lines.contains(where: { $0.kind == .added || $0.kind == .removed }) else { return nil }
        return UnifiedDiff(lines: lines).patchText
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
