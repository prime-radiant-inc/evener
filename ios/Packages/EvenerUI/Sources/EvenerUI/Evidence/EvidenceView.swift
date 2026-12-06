import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import HighlightSwift
import SwiftUI

/// What one tool call did, shown so the person can check it: the diff, the
/// command and its output, the file, the search and what it found. Pushed
/// inside the conversation's stack.
///
/// It follows the call's row while the call runs, and keeps showing the
/// last row it had if a reread drops it.
struct EvidenceView: View {
    let scope: SessionScope
    /// The call's `TranscriptRow.key`.
    let rowKey: String

    /// The call as last seen, so the page stays put if a reread drops it.
    @State private var lastSeen: Activity?
    @State private var loadFailed = false
    @State private var attempts = 0

    var body: some View {
        let current = activity
        Group {
            if let shown = current ?? lastSeen {
                EvidencePage(scope: scope, activity: shown, cwd: scope.thread.model?.cwd)
                    .equatable()
            } else if scope.transcript.loaded {
                EvidenceMissing()
            } else {
                Theme.paper.ignoresSafeArea(edges: .all)
            }
        }
        .onChange(of: current, initial: true) {
            if let current { lastSeen = current }
        }
        .safeAreaInset(edge: .bottom) {
            if (current ?? lastSeen)?.item.bodyOmitted == true {
                if loadFailed {
                    Button { attempts += 1 } label: {
                        Label("Load full step", systemImage: "arrow.clockwise")
                    }
                    .buttonStyle(.bordered)
                } else {
                    ProgressView().accessibilityLabel("Loading step")
                }
            }
        }
        .task(id: LoadRequest(version: current?.item.version, connected: scope.thread.canReadBodies, attempts: attempts)) {
            guard let item = current?.item, item.bodyOmitted == true, let position = item.position else { return }
            loadFailed = false
            do { try await scope.thread.hydrateBodies(at: [position]) }
            catch { if !Task.isCancelled { loadFailed = true } }
        }
        .sessionMarkdownLinks(scope: scope)
    }

    private struct LoadRequest: Hashable {
        let version: UInt?
        let connected: Bool
        let attempts: Int
    }

    private var activity: Activity? {
        let row = scope.transcript.row(forKey: rowKey) ?? scope.presentation.locatedHistoryRow(forKey: rowKey)
        guard case .activity(let activity)? = row?.content else { return nil }
        return activity
    }
}

/// A call the transcript no longer holds.
private struct EvidenceMissing: View {
    var body: some View {
        Text("This step is no longer in the transcript", comment: "Shown on the evidence screen when the tool call it was opened for is gone.")
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .multilineTextAlignment(.center)
            .padding(Metrics.pageMargin)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Theme.paper, ignoresSafeAreaEdges: .all)
            .accessibilityIdentifier("evidence.missing")
    }
}

/// The evidence of one call. It is drawn again only when the call changes,
/// not on every frame the conversation streams.
private struct EvidencePage: View, Equatable {
    @Environment(AppModel.self) private var app
    let scope: SessionScope
    let activity: Activity
    let cwd: String?

    nonisolated static func == (lhs: EvidencePage, rhs: EvidencePage) -> Bool {
        lhs.scope === rhs.scope && lhs.activity == rhs.activity && lhs.cwd == rhs.cwd
    }

    var body: some View {
        let evidence = ToolEvidence(activity.item, cwd: cwd?.isEmpty == false ? cwd : nil)
        let summary = activity.summary ?? ToolSummary(activity.item, cwd: cwd)
        let jobs = scope.recordedJobList(for: activity.item)
        let actions = EvidenceActions(evidence, item: activity.item)
        let files: [DiffFile] = if case .patch(_, let diff, _) = evidence { diff.files } else { [] }
        ScrollViewReader { reader in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 16) {
                    EvidenceHeader(activity: activity, evidence: evidence, summary: summary)
                    let agents = scope.inlineAgents(for: activity.item)
                    if jobs == nil, !agents.isEmpty {
                        VStack(alignment: .leading, spacing: 0) {
                            AgentTranscriptRows(agents: agents, identifier: "evidence.agent") { agent in
                                Task { await app.router.open(agent, from: scope) }
                            }
                        }
                    }
                    if let error = specializedError(for: evidence) {
                        error
                    }
                    EvidenceBody(scope: scope, activity: activity, evidence: evidence, patchFiles: files, jobs: jobs)
                }
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.top, 8)
                .padding(.bottom, 24)
            }
            .toolbar {
                if files.count > 1 {
                    ToolbarItem(placement: .primaryAction) {
                        PatchFileMenu(files: files) { index in
                            reader.scrollTo(index, anchor: .top)
                        }
                    }
                }
                EvidenceToolbar(actions: actions)
            }
        }
        .blocksShowEveryLine()
        .environment(\.wrapsToolContent, true)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(summary.evidenceTitle)
        .toolbarTitleDisplayMode(.inline)
        .accessibilityIdentifier("evidence")
    }

    /// Generic evidence places the error after the recorded arguments.
    private func specializedError(for evidence: ToolEvidence) -> EvidenceError? {
        if case .raw = evidence { return nil }
        guard let text = activity.item.error?.trimmingCharacters(in: .whitespacesAndNewlines), !text.isEmpty else { return nil }
        var item = activity.item
        item.output = nil
        item.raw = nil
        return EvidenceError(text: text, parts: ToolPayload(item).result, scope: scope)
    }
}

private struct PatchFileMenu: View {
    let files: [DiffFile]
    let jump: (Int) -> Void

    var body: some View {
        Menu {
            ForEach(files.indices, id: \.self) { index in
                let file = files[index]
                Button {
                    jump(index)
                } label: {
                    if let path = file.path {
                        Text(verbatim: path)
                    } else {
                        Text("File \(index + 1)", comment: "A file whose patch had no path.")
                    }
                    Text("+\(file.additions)  −\(file.deletions)", comment: "Added and removed lines in this file.")
                }
                .accessibilityIdentifier("evidence.jump.file.\(index)")
            }
        } label: {
            Label("Changed files", systemImage: "list.bullet")
        }
        .accessibilityIdentifier("evidence.files")
    }
}

// MARK: Header

/// The exact input, followed by the agent's context and the call's outcome.
private struct EvidenceHeader: View {
    let activity: Activity
    let evidence: ToolEvidence
    let summary: ToolSummary
    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let subject = evidence.subject {
                if case .command = evidence {
                    CodeText(subject)
                        .highlightLanguage(.bash)
                        .textStyle(.code)
                        .textSelection(.enabled)
                        .fixedSize(horizontal: false, vertical: true)
                        .contextMenu {
                            CopyMenuItem(evidence.subjectCopyLabel, text: subject)
                        }
                        .accessibilityIdentifier("evidence.subject")
                } else {
                    Text(verbatim: subject)
                        .textStyle(.code)
                        .foregroundStyle(Theme.ink)
                        .textSelection(.enabled)
                        .fixedSize(horizontal: false, vertical: true)
                        .contextMenu {
                            CopyMenuItem(evidence.subjectCopyLabel, text: subject)
                        }
                        .accessibilityIdentifier("evidence.subject")
                }
            }
            if let intent = activity.intent?.trimmingCharacters(in: .whitespacesAndNewlines),
               !intent.isEmpty, intent != evidence.subject {
                Text(verbatim: intent)
                    .font(.subheadline)
                    .foregroundStyle(Theme.inkSecondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("evidence.intent")
            }
            if let state {
                EvidenceState(signal: state.signal, word: state.word)
            }
            if let facts {
                Text(verbatim: facts)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityIdentifier("evidence.facts")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("evidence.header")
    }

    /// A call that ran cleanly carries no state word.
    private var state: (signal: Signal, word: Text)? {
        if activity.state == .running {
            return (.working, Text("Running", comment: "Evidence state: the tool call has not finished."))
        }
        if case .command(let command) = evidence {
            if command.output.timedOut {
                return (.failed, Text("Timed out", comment: "Evidence state: the command ran out of time."))
            }
            if let code = command.exitCode, code != 0 {
                return (.failed, Text("Exited with status \(code)", comment: "Evidence state: the command failed. The variable is its exit status."))
            }
        }
        if activity.state == .failed, activity.item.error?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ?? true {
            return (.failed, Text("Failed", comment: "Evidence state: the tool call failed."))
        }
        return nil
    }

    /// The facts beside the call, joined: how many lines a read returned,
    /// how many matches a search found, a page's size, how long it took.
    private var facts: String? {
        var facts: [String] = []
        switch summary {
        case .readFile(_, let lines?):
            facts.append(String(localized: "Lines \(lines.first)–\(lines.last)", comment: "Evidence fact: the line range a file read returned."))
        case .grep(_, _, _, let hits?), .glob(_, let hits?):
            facts.append(Self.inflected(AttributedString(localized: "^[\(hits) match](inflect: true)", comment: "Evidence fact: how many lines a search found.")))
        case .listDir(_, _, let entries?):
            facts.append(Self.inflected(AttributedString(localized: "^[\(entries) entry](inflect: true)", comment: "Evidence fact: how many entries a folder listing returned.")))
        case .webSearch(_, let results?):
            facts.append(Self.inflected(AttributedString(localized: "^[\(results) result](inflect: true)", comment: "Evidence fact: how many results a web search returned.")))
        case .webFetch(_, let bytes?):
            facts.append(byteCount(bytes))
        default:
            break
        }
        if case .command(let command) = evidence, activity.state != .running,
           let code = command.exitCode, code == 0 || command.output.timedOut {
            facts.append(String(localized: "Exit \(code)", comment: "Evidence fact: a shell command's exit code."))
        }
        if let duration = activity.duration, duration >= 0 {
            facts.append(elapsed(duration))
        }
        return facts.isEmpty ? nil : facts.joined(separator: " · ")
    }

    /// A count's words with the noun agreeing with it: 1 match, 2 matches.
    private static func inflected(_ text: AttributedString) -> String {
        String(text.characters)
    }
}

/// A call's state: its mark and its word, in the signal's ink.
struct EvidenceState: View {
    let signal: Signal
    let word: Text

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 7) {
            FirstLineMark(signal: signal)
            word
                .textStyle(.state)
                .foregroundStyle(signal.ink)
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("evidence.state")
    }
}

/// A status mark centred on the first line of words in `TextStyle.state`
/// beside it, so it stays with that line when the words wrap at large text
/// sizes. Set it in an `HStack` aligned on `.firstTextBaseline`.
private struct FirstLineMark: View {
    let signal: Signal

    var body: some View {
        // The hidden letter gives the stack one line's height and its
        // baseline; the mark, which has no baseline, is centred on it.
        ZStack(alignment: .leading) {
            Text(verbatim: "X")
                .textStyle(.state)
                .hidden()
            StatusMark(signal)
        }
    }
}

/// The error a failed call returned, set apart so it cannot be missed.
struct EvidenceError: View {
    let text: String
    let parts: [ToolPayload.Part]
    let scope: SessionScope

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text("Error", comment: "Heading over the error a tool call returned.")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(Signal.failed.ink)
                .accessibilityAddTraits(.isHeader)
            ToolResultContent(parts: parts, scope: scope)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .contextMenu {
            CopyMenuItem(LocalizedStringResource("Copy error", comment: "Menu item: copies a tool call's error."), text: text)
        }
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("evidence.error")
    }
}

extension ToolEvidence {
    /// What the call acted on, in full: a path, a command, an address.
    var subject: String? {
        switch self {
        case .edit(let path, _, _): path
        case .patch(let files, _, _): files.count == 1 ? files.first : nil
        case .written(let path, _): path
        case .command(let command): command.command.isEmpty ? nil : command.command
        case .file(let path, _, _): path
        case .fetch(let url, _, _): url
        // A search's parameters are listed with its results.
        case .search, .skill, .taskList, .questions, .watch, .housekeeping, .raw: nil
        }
    }

    /// The label of the action that copies the subject.
    var subjectCopyLabel: LocalizedStringResource {
        switch self {
        case .command: LocalizedStringResource("Copy command", comment: "Menu item: copies the command a tool call ran.")
        case .fetch: LocalizedStringResource("Copy address", comment: "Menu item: copies the address a tool call fetched.")
        default: LocalizedStringResource("Copy path", comment: "Menu item: copies the path of the file a tool call acted on.")
        }
    }
}

/// A menu item that puts text on the pasteboard.
struct CopyMenuItem: View {
    let label: LocalizedStringResource
    let text: String

    init(_ label: LocalizedStringResource, text: String) {
        self.label = label
        self.text = text
    }

    var body: some View {
        Button {
            UIPasteboard.general.string = text
        } label: {
            Label { Text(label) } icon: { Image(systemName: "doc.on.doc") }
        }
        .accessibilityIdentifier("evidence.copyItem")
    }
}
