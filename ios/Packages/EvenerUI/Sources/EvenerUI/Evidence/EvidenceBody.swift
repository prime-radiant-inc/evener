import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The evidence itself, by kind. Each piece is its own child of the page's
/// lazy stack, so a patch's files and a call's sections come on screen one
/// at a time.
struct EvidenceBody: View {
    let scope: SessionScope
    let activity: Activity
    let evidence: ToolEvidence
    let patchFiles: [DiffFile]
    let jobs: RecordedJobList?
    let agents: [InlineAgent]
    /// The state of the agent a launch started, which the head shows.
    let agentState: ActivityRowState?
    @Environment(AppModel.self) private var app

    var showsAssignmentRequest: Bool {
        if case .raw = evidence { return activity.toolName == "delegate" }
        return false
    }

    /// The agents the call names, under the agents' glyph in the mark
    /// column.
    @ViewBuilder var agentRows: some View {
        if jobs == nil, !agents.isEmpty {
            HStack(alignment: .firstTextBaseline, spacing: 0) {
                RowMarkColumn {
                    RowGlyph(symbol: OverviewSection.agents.symbol)
                }
                VStack(alignment: .leading, spacing: 0) {
                    AgentTranscriptRows(agents: agents, area: "evidence") { agent in
                        Task { await app.router.open(agent, from: scope) }
                    }
                }
            }
        }
    }

    var body: some View {
        switch evidence {
        case .edit(_, let diff, _):
            // The subject line above is the edit's one path.
            DiffView(diff, showsPaths: false)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.diff")
            fileReceipt()
        case .patch:
            ForEach(patchFiles.indices, id: \.self) { index in
                VStack(alignment: .leading, spacing: Space.s) {
                    OpenWorkingFileRow(scope: scope, path: patchFiles[index].path)
                    DiffFileView(patchFiles[index], showsPath: !patchFiles[index].isNamed(by: evidence.subject))
                }
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("evidence.diff.file.\(index)")
                    .id(index)
            }
            fileReceipt()
        case .written(let path, let content):
            if activity.state == .completed, let content {
                EvidenceSection(Text("Submitted source")) {
                    if content.isEmpty { Text("Empty file") }
                    else {
                        let preview = content.prefix(8_001)
                        CodeBlockView(code: String(preview.prefix(8_000)), language: codeLanguage(of: path))
                        if preview.count > 8_000 { Text("Showing the first 8,000 characters. Copy the contents for the full source.").textStyle(.caption) }
                    }
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.writeSource")
            } else if activity.state == .completed && activity.item.bodyOmitted != true {
                EvidenceNote(Text("The call carried no content", comment: "Evidence: a file write whose arguments held no text."))
            }
            fileReceipt(identifier: "evidence.writeReceipt")
        case .command(let command):
            CommandEvidenceView(command: command, running: activity.state == .running)
        case .file(let path, let content, let images):
            if let content, !content.isEmpty {
                CodeBlockView(code: content, language: codeLanguage(of: path))
                    .accessibilityIdentifier("evidence.code")
            } else if images.isEmpty, activity.images.isEmpty, activity.state != .running {
                EvidenceNote(Text("The file is empty", comment: "Evidence: a file read that returned nothing."))
            }
            EvidenceImages(scope: scope, images: Self.uniqueImages(images + activity.images.map(\.image)))
        case .search(let search):
            SearchEvidenceView(search: search)
        case .fetch(_, _, let text):
            FetchEvidenceView(text: text)
        case .skill(let skill):
            SkillEvidenceView(skill: skill)
        case .taskList(let touches, let tasks):
            TaskListEvidenceView(touches: touches, tasks: tasks)
        case .questions(let questions):
            ForEach(questions.indices, id: \.self) { index in
                QuestionEvidenceView(question: questions[index], position: index + 1)
            }
        case .watch(let operation, let state):
            EvidenceSection(Text("Watches")) {
                if let watches = WatchToolResult(operation: operation, state: state) {
                    WatchToolRows(result: watches, scope: scope, area: "evidence")
                    recordedResult(state)
                } else {
                    ToolValueContent(value: state)
                }
            }
        case .raw:
            recordedCall
        case .housekeeping(let fields):
            housekeeping(fields)
        }
    }

    @ViewBuilder private func fileReceipt(identifier: String = "evidence.fileReceipt") -> some View {
        if activity.item.error?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty != false {
            let parts = ToolPayload(activity.item).result
            if !parts.isEmpty {
                EvidenceSection(Text("Recorded result")) { ToolResultContent(parts: parts, literalSurface: .inset, scope: scope) }
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier(identifier)
            }
        }
    }

    @ViewBuilder private var recordedCall: some View {
        let payload = ToolPayload(activity.item)
        let parts = payload.resultsFollowingAgentRows(in: scope, item: activity.item)
        if let input = payload.input, input != .object([:]) {
            if !payload.outgoingMessage.isEmpty {
                VStack(alignment: .leading, spacing: 8) {
                    if agents.isEmpty, case .message(let to?) = activity.summary {
                        Text("To \(to)").textStyle(.rowTitle).textSelection(.enabled)
                    }
                    ToolResultContent(parts: payload.outgoingMessage, literalSurface: .inset, scope: scope)
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.outgoingMessage")
            } else if showsAssignmentRequest, case .object(let fields) = input,
               let prompt = fields["prompt"]?.stringValue, !prompt.isEmpty {
                EvidenceMarkdown(title: Text("Assignment"), source: prompt)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("evidence.assignment")
                let names = agents.map(\.name)
                let other = fields.filter { key, value in
                    key != "prompt" && !(key == "name" && value.stringValue.map(names.contains) == true)
                }
                if !other.isEmpty { arguments(.object(other)) }
            } else {
                arguments(input)
            }
        }
        if showsAssignmentRequest { agentRows }
        if let error = activity.item.error?.trimmingCharacters(in: .whitespacesAndNewlines), !error.isEmpty {
            EvidenceError(text: error, parts: payload.result, scope: scope)
        } else if let jobs {
            RecordedJobRows(list: jobs, scope: scope)
            if let raw = activity.item.raw { recordedResult(raw) }
        } else if showsAssignmentRequest, !payload.isError, parts.count == 1,
                  case .value(.object(let receipt)) = parts[0] {
            launchReceipt(receipt)
        } else if !parts.isEmpty, activity.item.error?.isEmpty != false {
            EvidenceSection(payload.isError ? Text("Error") : Text("Result")) {
                ToolResultContent(parts: parts, literalSurface: .inset, scope: scope)
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("evidence.output")
        } else if payload.outgoingMessage.isEmpty && payload.result.isEmpty && activity.state != .running && activity.item.error?.isEmpty != false && activity.images.isEmpty {
            EvidenceNote(Text("No output"))
        }
        EvidenceImages(scope: scope, images: Self.uniqueImages((activity.item.outputImages ?? []) + activity.images.map(\.image)))
        if !payload.outgoingMessage.isEmpty, let input = payload.input {
            EvidenceFold(Text("Arguments")) { ToolValueContent(value: input) }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.arguments")
        }
        if jobs == nil, !payload.metadata.isEmpty {
            EvidenceFold(Text("Result details")) { ToolValueContent(value: .object(payload.metadata)) }
        }
    }

    /// What a launch recorded: its ids folded under one row, and anything
    /// else it said as its result. The agent's status is the head's once
    /// the roster lists the agent.
    @ViewBuilder private func launchReceipt(_ receipt: [String: JSONValue]) -> some View {
        let fields = LaunchReceiptFields(receipt: receipt, hidesStatus: agentState != nil)
        if !fields.identifiers.isEmpty { IdentifiersFold(fields: fields.identifiers) }
        if !fields.result.isEmpty {
            EvidenceSection(Text("Result")) { ToolValueContent(value: .object(fields.result)) }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.output")
        }
    }

    private func recordedResult(_ value: JSONValue) -> some View {
        EvidenceFold(Text("Recorded result"), toggleIdentifier: "evidence.recordedResult") {
            ToolValueContent(value: value)
        }
    }

    private func arguments(_ input: JSONValue) -> some View {
        EvidenceSection(Text("Arguments")) { ToolValueContent(value: input) }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("evidence.arguments")
    }

    @ViewBuilder private func housekeeping(_ fields: HousekeepingEvidence) -> some View {
        switch fields.change {
        case .note(let note):
            if let note {
                Group {
                    if let progress = WhiteboardProgress(note) {
                        WhiteboardRows(progress: progress, compact: false)
                    } else {
                        EvidenceMarkdown(title: Text("Agent note"), source: note)
                    }
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("evidence.agentNote")
            } else { EvidenceNote(Text("Whiteboard cleared")) }
        case .addedURL(let destination, let label, let id):
            EvidenceSection(Text("Added link")) {
                if let label { Text(verbatim: label).textStyle(.rowTitle) }
                if let url = URL(string: destination),
                   (["https", "http"].contains(url.scheme?.lowercased() ?? "") && url.host?.isEmpty == false)
                    || (url.isFileURL && scope.thread.model.flatMap({ WorkingFile(url: url, model: $0) }) != nil) {
                    // A web page leaves Evener; a working file opens a page here.
                    Link(destination: url) {
                        EvidenceLinkRow(symbol: OverviewSection.links.symbol, words: Text(verbatim: destination),
                                        end: url.isFileURL ? .push : .leaves)
                    }
                    .buttonStyle(.plain)
                } else { Text(verbatim: destination).textStyle(.message).textSelection(.enabled) }
                if let id { EvidenceParameter(name: Text("Entry ID"), value: id) }
            }
        case .removedURL(let id):
            EvidenceParameter(name: Text("Removed entry"), value: id)
        case .compaction(let note, let instructions, let skills):
            if let note { EvidenceMarkdown(title: Text("Note to self"), source: note) }
            if let instructions { EvidenceMarkdown(title: Text("Compaction instructions"), source: instructions) }
            if let skills {
                EvidenceSection(Text("Skills to reload")) {
                    if skills.isEmpty { EvidenceNote(Text("None")) }
                    else { Text(verbatim: skills.joined(separator: ", ")).textStyle(.message).textSelection(.enabled) }
                }
            }
        }
        if let intent = fields.intent { EvidenceMarkdown(title: Text("Intent"), source: intent) }
        if !fields.additionalArguments.isEmpty {
            EvidenceSection(Text("Additional arguments")) {
                ToolValueContent(value: .object(fields.additionalArguments))
            }
        }
        if let raw = fields.rawArguments {
            EvidenceSection(Text("Arguments")) { ToolProse(source: raw, compact: false) }
        }
        if fields.output != nil, activity.item.error?.isEmpty != false {
            EvidenceSection(Text("Result")) { ToolResultContent(parts: ToolPayload(activity.item).result, literalSurface: .inset, scope: scope) }
        }
    }

    /// Images in their first order, each once.
    private static func uniqueImages(_ images: [ItemImage]) -> [ItemImage] {
        var seen: Set<String> = []
        return images.filter { seen.insert($0.src).inserted }
    }
}

private struct EvidenceMarkdown: View {
    let title: Text
    let source: String
    @State private var content = MarkdownContent()
    @State private var expanded = false

    var body: some View {
        let preview = HousekeepingEvidence.preview(source)
        let shown = expanded ? source : preview
        EvidenceSection(title) {
            MarkdownView(content, compactHeadings: true)
                .task(id: shown) { await content.update(shown, isStreaming: false).value }
            if !expanded, preview != source { Button("Show full text") { expanded = true } }
        }
    }
}

// MARK: Destinations

/// The rows under the head that go where the call's subject lives: the
/// working file, the fetched page, the job's log.
struct EvidenceDestinations: View {
    let scope: SessionScope
    let activity: Activity
    let evidence: ToolEvidence
    @Environment(AppModel.self) private var app

    var body: some View {
        switch evidence {
        case .edit(let path, _, _):
            OpenWorkingFileRow(scope: scope, path: path)
        case .written(let path, _), .file(let path, _, _):
            OpenWorkingFileRow(scope: scope, path: path)
        case .fetch(let url?, _, _):
            if let link = URL(string: url), link.scheme?.hasPrefix("http") == true {
                Link(destination: link) {
                    EvidenceLinkRow(
                        symbol: "safari",
                        words: Text("Open in Safari", comment: "Row on a fetch's evidence: opens the fetched page in the browser."),
                        end: .leaves)
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("evidence.openPage")
            }
        case .raw:
            if let job = scope.recordedJobStatus(for: activity.item), let destination = job.destination, case .log = destination {
                Button {
                    Task { await app.router.open(destination, from: scope) }
                } label: {
                    EvidenceLinkRow(symbol: OverviewSection.jobs.symbol, words: Text("Open job log"))
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("evidence.job.\(job.id)")
            }
        default:
            EmptyView()
        }
    }
}

/// The row that opens the current working file at `path`, when the session
/// can read it.
private struct OpenWorkingFileRow: View {
    let scope: SessionScope
    let path: String?
    @Environment(AppModel.self) private var app

    var body: some View {
        if let path, let model = scope.thread.model, let file = WorkingFile(path: path, model: model) {
            Button { app.router.push(.document(file)) } label: {
                EvidenceLinkRow(symbol: "doc.text", words: Text("Open working file"))
            }
            .buttonStyle(.plain)
            .accessibilityIdentifier("evidence.openFile")
        }
    }
}

/// The ids a launch recorded, folded under one row until asked for. They
/// unfold in place, so the chevron follows the words.
private struct IdentifiersFold: View {
    let fields: [String: JSONValue]
    @State private var isOpen = false
    private let column = MarkColumn()

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Button {
                isOpen.toggle()
            } label: {
                EvidenceRow(symbol: "info.circle") {
                    FoldLine(words: Text("Identifiers"), isOpen: isOpen)
                }
            }
            .buttonStyle(.plain)
            .accessibilityValue(isOpen ? Text("Expanded") : Text("Collapsed"))
            .accessibilityIdentifier("evidence.identifiers")
            if isOpen {
                // Every field here is an identifier, so each is drawn as a
                // field of its own; ToolValueContent would fold some of them again.
                VStack(alignment: .leading, spacing: 9) {
                    ForEach(fields.keys.sorted(), id: \.self) { key in
                        if let value = fields[key] { ToolField(key: key, value: value) }
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.leading, column.width)
                .padding(.bottom, Space.m)
            }
        }
    }
}

// MARK: Parts

/// A part of the evidence folded until asked for: its words in secondary
/// ink with the fold's chevron after them, and what it holds under them
/// once open. It stays as it was left while the page is up.
struct EvidenceFold<Content: View>: View {
    let title: Text
    /// The identifier of the row that opens and closes the fold.
    var toggleIdentifier: String?
    @ViewBuilder let content: Content
    @State private var isOpen = false

    init(_ title: Text, toggleIdentifier: String? = nil, @ViewBuilder content: () -> Content) {
        self.title = title
        self.toggleIdentifier = toggleIdentifier
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            if let toggleIdentifier {
                toggle.accessibilityIdentifier(toggleIdentifier)
            } else {
                toggle
            }
            if isOpen { content }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var toggle: some View {
        Button {
            isOpen.toggle()
        } label: {
            FoldLine(words: title, isOpen: isOpen)
                .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityValue(isOpen ? Text("Expanded") : Text("Collapsed"))
    }
}

/// A quiet line that says what there is not: no output, no matches.
struct EvidenceNote: View {
    let text: Text

    init(_ text: Text) {
        self.text = text
    }

    var body: some View {
        text
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("evidence.note")
    }
}

/// A labelled part of the evidence: Arguments, Output, Results.
struct EvidenceSection<Content: View>: View {
    let title: Text
    @ViewBuilder let content: Content

    init(_ title: Text, @ViewBuilder content: () -> Content) {
        self.title = title
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            title
                .textStyle(.groupLabel)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityAddTraits(.isHeader)
            content
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// One parameter of a call: its name above its value, so a long value has
/// the width it needs at every text size.
struct EvidenceParameter: View {
    let name: Text
    let value: String

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            name
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
            Text(verbatim: value)
                .textStyle(.code)
                .foregroundStyle(Theme.ink)
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .contextMenu {
            CopyMenuItem(LocalizedStringResource("Copy", comment: "Menu item: copies the value it was opened on."), text: value)
        }
    }
}

// MARK: Command

/// A command's output with its exit status, and what the shell tool said
/// about it: that it timed out, kept running, or was cut to its two ends.
private struct CommandEvidenceView: View {
    let command: CommandEvidence
    let running: Bool

    var body: some View {
        if command.output.text.isEmpty {
            if !running {
                EvidenceNote(Text("No output"))
            }
        } else {
            EvidenceSection(Text("Output")) {
                CommandOutputView(TerminalOutput(parsing: command.output.text))
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("evidence.output")
        }
        if command.output.windowed {
            EvidenceNote(Text("The output was long, so only its start and end were kept", comment: "Evidence: the shell tool kept only the two ends of a command's output."))
        }
        if command.output.stillRunning {
            EvidenceNote(Text("The command kept running as a background job", comment: "Evidence: the command outlived the call and became a background job."))
        }
    }
}

// MARK: Search

/// What a search found. Its pattern and where it looked are on the head.
private struct SearchEvidenceView: View {
    let search: SearchEvidence

    var body: some View {
        if let glob = search.globFilter, !glob.isEmpty {
            EvidenceParameter(name: Text("Files matching", comment: "Evidence: the file filter a search used."), value: glob)
        }
        if search.lines.isEmpty {
            EvidenceNote(Text("Nothing found", comment: "Evidence: a search that returned nothing."))
        } else if search.tool == .webSearch {
            EvidenceSection(Text("Results")) {
                // Prose, so its Markdown links stay; the block is the page's own.
                ToolProse(source: search.lines.joined(separator: "\n"), compact: false)
                    .padding(.horizontal, Space.m)
                    .padding(.vertical, Space.s)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Theme.inset, in: RoundedRectangle(cornerRadius: Radius.block, style: .continuous))
            }
                .accessibilityIdentifier("evidence.output")
        } else {
            EvidenceSection(Text("Results")) {
                CommandOutputView(TerminalOutput(parsing: search.lines.joined(separator: "\n")))
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("evidence.output")
        }
    }
}

// MARK: Fetch

private struct FetchEvidenceView: View {
    let text: String?

    @State private var content = MarkdownContent()

    var body: some View {
        if let text, !text.isEmpty {
            EvidenceSection(Text("What it read", comment: "Evidence: heading over the text a web fetch returned.")) {
                MarkdownView(content)
                    .task(id: text) { await content.update(text, isStreaming: false).value }
            }
            .accessibilityIdentifier("evidence.page")
        } else {
            EvidenceNote(Text("The page returned nothing", comment: "Evidence: a web fetch with no text."))
        }
    }
}

// MARK: Skill

private struct SkillEvidenceView: View {
    let skill: SkillContext

    @State private var content = MarkdownContent()

    var body: some View {
        // The skill's name is the head's subject.
        if let description = skill.description {
            Text(verbatim: description)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        }
        MarkdownView(content)
            .task(id: skill.instructions) { await content.update(skill.instructions, isStreaming: false).value }
            .accessibilityIdentifier("evidence.page")
    }
}

// MARK: Task list

private struct TaskListEvidenceView: View {
    let touches: [TaskTouch]
    let tasks: [TaskSnapshotRow]?

    var body: some View {
        if !touches.isEmpty {
            EvidenceSection(Text("Changes", comment: "Evidence: heading over what a task list call changed.")) {
                ForEach(touches.indices, id: \.self) { index in
                    TaskTouchRow(touch: touches[index])
                }
            }
        }
        if let tasks, !tasks.isEmpty {
            EvidenceSection(Text("Plan", comment: "Evidence: heading over the task list a call returned.")) {
                ForEach(tasks, id: \.id) { task in
                    TaskRow(task: task)
                }
            }
        }
        if touches.isEmpty, tasks?.isEmpty ?? true {
            EvidenceNote(Text("No tasks", comment: "Evidence: a task list call that touched and returned no tasks."))
        }
    }
}

private struct TaskTouchRow: View {
    let touch: TaskTouch

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Image(systemName: symbol)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text("\(Text(verbatim: word).fontWeight(.semibold)) \(name)", comment: "Evidence: what a task list call did to a task, then the task. The variables are the change and the task.")
                    .textStyle(.message)
                    .foregroundStyle(Theme.ink)
                if let note = touch.note, !note.isEmpty {
                    Text(verbatim: note)
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
        }
        .accessibilityElement(children: .combine)
    }

    private var name: Text {
        if let description = touch.description { return Text(verbatim: description) }
        if let id = touch.id { return Text("Task \(id)", comment: "Evidence: a task named by its number.") }
        return Text(verbatim: "")
    }

    private var word: String {
        switch touch.change {
        case .added: String(localized: "Added", comment: "Evidence: a task list call added this task.")
        case .done: String(localized: "Done", comment: "Evidence: a task list call marked this task done.")
        case .cancelled: String(localized: "Cancelled", comment: "Evidence: a task list call cancelled this task.")
        case .started: String(localized: "Started", comment: "Evidence: a task list call started this task.")
        }
    }

    private var symbol: String {
        switch touch.change {
        case .added: "plus"
        case .done: "checkmark"
        case .cancelled: "xmark"
        case .started: "arrow.right"
        }
    }
}

private struct TaskRow: View {
    let task: TaskSnapshotRow

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Image(systemName: symbol)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityHidden(true)
            Text(verbatim: task.description)
                .textStyle(.message)
                .foregroundStyle(task.status == "done" || task.status == "cancelled" ? Theme.inkSecondary : Theme.ink)
                .strikethrough(task.status == "cancelled")
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Text(verbatim: task.description))
        .accessibilityValue(statusWord)
    }

    // Task statuses are an open set (agent/tasks): a status this build does
    // not know shows as an open task.
    private var symbol: String {
        switch task.status {
        case "done": "checkmark.circle.fill"
        case "in_progress": "circle.lefthalf.filled"
        case "cancelled": "xmark.circle"
        default: "circle"
        }
    }

    private var statusWord: Text {
        switch task.status {
        case "done": Text("Done", comment: "VoiceOver: a task's status.")
        case "in_progress": Text("In progress", comment: "VoiceOver: a task's status.")
        case "cancelled": Text("Cancelled", comment: "VoiceOver: a task's status.")
        default: Text("Open", comment: "VoiceOver: a task's status.")
        }
    }
}

// MARK: Questions

private struct QuestionEvidenceView: View {
    let question: AskUserQuestion
    let position: Int

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Group {
                if let header = question.header, !header.isEmpty {
                    Text(verbatim: header)
                } else {
                    Text("Question \(position)", comment: "Evidence: a question the agent asked, named by its place.")
                }
            }
            .textStyle(.state)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityAddTraits(.isHeader)
            QuestionProse(question: question.question, why: question.why, fallback: question.ifUnanswered)
            ForEach(question.options.indices, id: \.self) { index in
                let option = question.options[index]
                VStack(alignment: .leading, spacing: 2) {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(verbatim: option.label)
                            .textStyle(.rowTitle)
                            .foregroundStyle(Theme.ink)
                        if option.recommended {
                            Text("Recommended", comment: "Evidence: the agent recommended this answer.")
                                .textStyle(.caption)
                                .foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    if !option.detail.isEmpty {
                        Text(verbatim: option.detail)
                            .textStyle(.supporting)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                }
                .padding(.leading, 12)
                .overlay(alignment: .leading) { Theme.hairline.frame(width: 2) }
                .accessibilityElement(children: .combine)
            }
            if question.multiSelect {
                EvidenceNote(Text("More than one answer allowed", comment: "Evidence: the question allowed several answers."))
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}
