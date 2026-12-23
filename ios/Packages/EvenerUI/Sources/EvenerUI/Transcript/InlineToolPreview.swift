import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// What an opened call shows of what it did, between its own line and the
/// row to its full details: a glance. A file's lines, a diff, command
/// output, a search's lines and any other machine text are a few lines in
/// the code style; prose (a fetched answer, a skill's instructions, a
/// tool's words) is a few wrapped lines of rendered text; a message, a
/// whiteboard and a watch call's watches are drawn as themselves.
struct InlineToolPreview: View {
    let activity: Activity
    let details: InlineToolDetails
    let scope: SessionScope

    var body: some View {
        if !details.payload.outgoingMessage.isEmpty {
            ToolPreviewSection(title: nil, identifier: "transcript.outgoingMessage") {
                ToolResultContent(parts: details.payload.outgoingMessage, scope: scope)
                    .previewPlace("message")
            }
            .contentShape(.accessibility, Rectangle())
        }
        if let note = details.payload.whiteboard {
            ToolPreviewSection(title: nil, identifier: "transcript.agentNote") {
                if let progress = WhiteboardProgress(note) {
                    WhiteboardRows(progress: progress, compact: true)
                } else {
                    ToolProse(source: note, compact: false).previewPlace("note")
                }
            }
        }
        InlineToolArguments(arguments: details.arguments)
        if details.wroteNothing {
            ToolPreviewSection(title: nil, identifier: details.previewIdentifier) {
                Text("Empty file").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            }
        }
        if let preview = details.preview {
            CallPreviewLinesView(preview: preview, identifier: details.previewIdentifier)
        }
        if !details.isError, case .jobWatch = activity.summary,
           case let .watch(operation, state) = ToolEvidence(activity.item),
           let watches = WatchToolResult(operation: operation, state: state) {
            ToolPreviewSection(title: Text("Watches"), identifier: "transcript.toolOutput") {
                WatchToolRows(result: watches, scope: scope, compact: true)
            }
        } else if !details.result.isEmpty {
            ToolPreviewSection(title: nil, identifier: "transcript.toolOutput") {
                ToolResultContent(parts: details.result, compact: activity.toolName != "delegate_send", failed: details.isError,
                                  rendersTerminalOutput: toolFamily(activity.toolName ?? "") == .shell, scope: scope)
                    .previewPlace("result")
            }
        }
    }
}

/// The arguments an opened call's own line leaves out.
struct InlineToolArguments: View {
    let arguments: JSONValue?

    var body: some View {
        if let arguments {
            ToolPreviewSection(title: Text("Arguments"), identifier: "transcript.toolInput") {
                ToolValueContent(value: arguments, compact: true)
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
    /// What a message call carried, when it recorded no message to show.
    let arguments: JSONValue?
    let payload: ToolPayload
    /// The lines of what the call read, changed, wrote or printed.
    let preview: CallPreviewLines?
    /// What the preview shows, as a test finds it.
    let previewIdentifier: String
    /// The call wrote a file with nothing in it.
    let wroteNothing: Bool
    let command: InlineCommandPreview?
    /// What the call returned, when it does not read as lines.
    let result: [ToolPayload.Part]
    let isError: Bool

    /// What the row under an opened call says beside its words.
    enum Fact: Equatable {
        /// How many lines the preview left out.
        case moreLines(Int)
        /// A command that has not finished.
        case running
        case timedOut
        /// A command that outlived the wait and kept running as a job.
        case stillRunning
        case exit(Int)
        case duration(TimeInterval)
        /// The call failed.
        case error
    }

    /// The call's facts, in the order the row says them: how much the
    /// preview left out, how a command ended and how long it took, that the
    /// call failed.
    var facts: [Fact] {
        var facts: [Fact] = []
        if let hidden = preview?.hidden, hidden > 0 { facts.append(.moreLines(hidden)) }
        if let command {
            if !command.completed {
                facts.append(.running)
            } else if command.output.stoppedOnTimeout {
                facts.append(.timedOut)
            } else if command.output.stillRunning {
                facts.append(.stillRunning)
            } else if let code = command.exitCode {
                facts.append(.exit(code))
            }
            if let duration = command.duration { facts.append(.duration(duration)) }
        }
        if isError { facts.append(.error) }
        return facts
    }

    /// `intent` is the words the call's row states, which its arguments
    /// leave out. `cwd` is the session's working directory, which a patch's
    /// file paths are named from.
    @MainActor init(
        _ item: ItemModel, summary: ToolSummary?, intent: String?, completed: Bool, cwd: String? = nil,
        scope: SessionScope? = nil
    ) {
        payload = ToolPayload(item)
        isError = payload.isError
        if case .message = summary, payload.outgoingMessage.isEmpty {
            arguments = payload.input
        } else {
            arguments = Self.extraInput(payload.input, summary: summary, intent: intent)
        }
        let evidence = Self.evidence(item, completed: completed, isError: payload.isError)
        command = Self.commandPreview(evidence, item: item, completed: completed)
        var lines: CallPreviewLines?
        var identifier = "transcript.toolOutput"
        var wroteNothing = false
        switch evidence {
        case .file(_, let content?, _):
            // A read that numbered its lines shows them behind their
            // numbers; one that did not is still a file's lines.
            let body = Self.unnumberedLines(content)
            lines = Self.sourcePreview(content) ?? (body.isEmpty ? nil : CallPreviewLines(text: body, of: .code))
        case .edit, .patch:
            lines = Self.changedLines(evidence, cwd: cwd)
            identifier = "transcript.toolChanges"
        case .written(_, let source?):
            lines = source.isEmpty ? nil : CallPreviewLines(text: source, of: .code)
            identifier = "transcript.writeSource"
            wroteNothing = source.isEmpty
        case .command:
            if let command, !command.output.text.isEmpty {
                lines = CallPreviewLines(text: command.output.text, of: .commandOutput, rendersTerminalOutput: true)
            }
        default:
            break
        }
        self.wroteNothing = wroteNothing
        var parts: [ToolPayload.Part]
        // Evidence a preview shows itself leaves nothing for the result.
        if command != nil || lines != nil || wroteNothing {
            parts = []
        } else if let scope, item.toolName == "job_list" {
            parts = payload.resultsFollowingAgentRows(in: scope, item: item)
        } else {
            parts = Self.parts(payload, item: item, summary: summary)
        }
        // What a failed call said went wrong is machine text, windowed like
        // output: a long failure keeps its last lines.
        if isError, let error = Self.errorText(parts) {
            lines = CallPreviewLines(text: error, of: .error, rendersTerminalOutput: true)
            parts = []
        }
        // A result that is one run of machine text reads as lines of it, and
        // so does a search's, whose text is lines of matches or entries. Any
        // other text is prose, which keeps its own preview. A search's full
        // details set its lines as terminal output, and so does its preview.
        let family = toolFamily(item.toolName ?? "")
        if lines == nil, !isError, parts.count == 1 {
            let lineText: String? =
                switch parts[0] {
                case .literal(let text): text
                case .text(let text) where family == .search: text
                default: nil
                }
            if let lineText {
                lines = CallPreviewLines(
                    text: lineText, of: .result, rendersTerminalOutput: family == .shell || family == .search)
                parts = []
            }
        }
        preview = lines
        previewIdentifier = identifier
        result = parts
    }

    /// File operations, searches and shell commands name their targets on
    /// the call's line. Any other call shows the arguments behind the
    /// intent its row states.
    private static func extraInput(_ input: JSONValue?, summary: ToolSummary?, intent: String?) -> JSONValue? {
        switch summary {
        case .mcp, .other, .job, .jobList, nil:
            if case .object(var fields) = input {
                if let intent, fields["intent"]?.stringValue == intent { fields.removeValue(forKey: "intent") }
                return fields.isEmpty ? nil : .object(fields)
            }
            return input
        default:
            return nil
        }
    }

    /// What a failed call said went wrong, when every part of it is words.
    private static func errorText(_ parts: [ToolPayload.Part]) -> String? {
        guard !parts.isEmpty else { return nil }
        var texts: [String] = []
        for part in parts {
            switch part {
            case .text(let text), .literal(let text): texts.append(text)
            default: return nil
            }
        }
        return texts.joined(separator: "\n")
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

    /// A read's lines behind the numbers the tool gave them.
    private static func sourcePreview(_ content: String) -> CallPreviewLines? {
        // read_file returns N<TAB>text, or N:text on every line of a window
        // that holds a tab-indented line. The first line's separator is the
        // window's; the first line without it ends the excerpt, which leaves
        // out the tool's note after the source.
        var numbered: [(number: Int, text: Substring)] = []
        var separator: Character?
        for line in content.splitLines() {
            guard let (number, mark, text) = numberedSourceLine(line), number > 0,
                mark == (separator ?? mark)
            else { break }
            separator = mark
            numbered.append((number, text))
        }
        guard !numbered.isEmpty else { return nil }
        return CallPreviewLines(numbered) { line in
            CallPreviewLines.Line(number: line.number, text: AttributedString(CallPreviewLines.cut(String(line.text))))
        }
    }

    /// A line's number, the separator after it and the source behind it.
    private static func numberedSourceLine(_ line: Substring) -> (Int, Character, Substring)? {
        if let tab = line.firstIndex(of: "\t"), let number = readFileLineNumber(String(line[...tab])) {
            return (number, "\t", line[line.index(after: tab)...])
        }
        let digits = line.prefix { $0.isASCII && $0.isNumber }
        guard let number = Int(digits), digits.endIndex < line.endIndex, line[digits.endIndex] == ":" else { return nil }
        return (number, ":", line[line.index(after: digits.endIndex)...])
    }

    /// A read without line numbers, less the notes read_file puts around the
    /// tail of a file too big to number: a first line naming the tail, and
    /// last lines saying how much is left, that its last line was too long,
    /// or how many of its lines were cut.
    private static func unnumberedLines(_ content: String) -> String {
        var body = Substring(content)
        if let end = body.firstIndex(of: "\n"), body.hasPrefix("[tail "), body[..<end].hasSuffix("unnumbered)]") {
            body = body[body.index(after: end)...]
            while let start = body.lastIndex(of: "\n"), isTailNote(body[body.index(after: start)...]) {
                body = body[..<start]
            }
        }
        return String(body)
    }

    private static func isTailNote(_ line: Substring) -> Bool {
        guard line.hasPrefix("["), line.hasSuffix("]") else { return false }
        return line.hasPrefix("[tail line is ") || line.contains(" more tail lines; offset=-")
            || line.contains(" line(s) truncated at ")
    }

    /// The lines an edit or a patch added and removed. A patch that changes
    /// several files, or adds, deletes or moves one, names each file by its
    /// path in the workspace, as the call's line does, on a line ahead of
    /// its changes.
    private static func changedLines(_ evidence: ToolEvidence?, cwd: String?) -> CallPreviewLines? {
        let diff: UnifiedDiff
        let keepsPaths: Bool
        switch evidence {
        case .edit(_, let edit, _):
            diff = edit
            keepsPaths = false
        case .patch(let files, let patch, _):
            diff = patch
            keepsPaths = files.count > 1 || patch.files.contains { $0.change != .modified }
        default:
            return nil
        }
        var changed: [(kind: CallPreviewLines.Line.Kind, text: String)] = []
        for file in diff.files {
            if keepsPaths, let path = StepWords.workspacePath(file.path, cwd: cwd) {
                changed.append((file.change == .deleted ? .deletedFile : .file, path))
            }
            for row in file.rows {
                switch row.kind {
                case .added: changed.append((.added, row.text))
                case .removed: changed.append((.removed, row.text))
                default: break
                }
            }
        }
        // A patch that only deletes a file has a file's line and no changed
        // lines, and still previews that line.
        guard !changed.isEmpty else { return nil }
        return CallPreviewLines(changed) { line in
            CallPreviewLines.Line(
                kind: line.kind, text: AttributedString(CallPreviewLines.cut(line.text)),
                path: line.kind.namesFile ? line.text : nil)
        }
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
