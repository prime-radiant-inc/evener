import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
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
        guard case .activity(let activity)? = scope.transcript.row(forKey: rowKey)?.content else { return nil }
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
        let actions = EvidenceActions(evidence)
        let files: [DiffFile] = if case .patch(_, let diff, _) = evidence { diff.files } else { [] }
        ScrollViewReader { reader in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 20) {
                    EvidenceHeader(activity: activity, evidence: evidence, summary: summary)
                    let agents = scope.inlineAgents(for: activity.item)
                    if !agents.isEmpty {
                        VStack(alignment: .leading, spacing: 0) {
                            AgentTranscriptRows(agents: agents, identifier: "evidence.agent") { agent in
                                Task { await app.router.open(agent, from: scope) }
                            }
                        }
                    }
                    if let error = activity.item.error?.trimmingCharacters(in: .whitespacesAndNewlines), !error.isEmpty {
                        EvidenceError(text: error, parts: errorParts(evidence), scope: scope)
                    }
                    EvidenceBody(scope: scope, activity: activity, evidence: evidence, patchFiles: files)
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

    /// Specialized bodies already show the command's output, file or diff.
    /// A generic failure can carry its partial result in this same section.
    private func errorParts(_ evidence: ToolEvidence) -> [ToolPayload.Part] {
        var item = activity.item
        if case .raw = evidence { return ToolPayload(item).result }
        item.output = nil
        item.raw = nil
        return ToolPayload(item).result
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

/// The leading shell input to show above its output. Short commands stay in full.
func shellCommandPreview(_ command: String) -> String? {
    let prefix = command.prefix(80)
    let lines = prefix.split(maxSplits: 2, omittingEmptySubsequences: false, whereSeparator: \.isNewline)
    guard prefix.endIndex != command.endIndex || lines.count > 2 else { return nil }
    return lines.prefix(2).joined(separator: "\n") + "…"
}

/// The top of the page: the call's state when it is not a plain success,
/// what the agent said it was doing, what it acted on, and the facts.
private struct EvidenceHeader: View {
    let activity: Activity
    let evidence: ToolEvidence
    let summary: ToolSummary
    @State private var showsFullCommand = false

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let state {
                EvidenceState(signal: state.signal, word: state.word)
            }
            Group {
                if let intent = activity.intent {
                    Text(verbatim: intent)
                } else {
                    summary.evidenceTitle
                }
            }
            .textStyle(.sectionTitle)
            .foregroundStyle(Theme.ink)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityAddTraits(.isHeader)
            // The heading says what kind of thing the call did.
            .accessibilityIdentifier("evidence.kind")
            if let subject = evidence.subject {
                let fullSubject = Text(verbatim: subject)
                    .textStyle(.code)
                    .foregroundStyle(Theme.inkSecondary)
                    .textSelection(.enabled)
                    .fixedSize(horizontal: false, vertical: true)
                    .contextMenu {
                        CopyMenuItem(evidence.subjectCopyLabel, text: subject)
                    }
                    .accessibilityIdentifier("evidence.subject")
                if case .command = evidence, let preview = shellCommandPreview(subject) {
                    Button { showsFullCommand.toggle() } label: {
                        HStack(spacing: 8) {
                            VStack(alignment: .leading, spacing: 3) {
                                Text("Full command").textStyle(.caption)
                                if !showsFullCommand {
                                    Text(verbatim: preview)
                                        .textStyle(.code)
                                        .foregroundStyle(Theme.inkSecondary)
                                        .lineLimit(2)
                                }
                            }
                            Spacer(minLength: 0)
                            Image(systemName: showsFullCommand ? "chevron.down" : "chevron.right")
                                .font(.caption.weight(.semibold))
                                .accessibilityHidden(true)
                        }
                        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .foregroundStyle(Theme.accentInk)
                    .accessibilityValue(showsFullCommand ? Text("Expanded") : Text("Collapsed"))
                    .accessibilityIdentifier("evidence.commandDisclosure")
                    .contextMenu { CopyMenuItem(evidence.subjectCopyLabel, text: subject) }
                    if showsFullCommand { fullSubject }
                } else {
                    fullSubject
                }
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
        if activity.state == .failed {
            return (.failed, Text("Failed", comment: "Evidence state: the tool call failed."))
        }
        return nil
    }

    /// The facts beside the call, joined: how many lines a read returned,
    /// how many matches a search found, a page's size, how long it took.
    private var facts: String? {
        var facts: [String] = []
        switch summary {
        case .applyPatch(let files, let diff):
            facts.append(Self.inflected(AttributedString(localized: "^[\(files.count) file](inflect: true)", comment: "Number of files in a patch.")))
            facts.append("+\(diff.added)  −\(diff.removed)")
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
        if let duration = activity.duration, duration >= 0 {
            facts.append(String(localized: "Took \(elapsed(duration))", comment: "Evidence fact: how long the tool call took."))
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
private struct EvidenceError: View {
    let text: String
    let parts: [ToolPayload.Part]
    let scope: SessionScope

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .firstTextBaseline, spacing: 7) {
                FirstLineMark(signal: .failed)
                Text("The tool returned an error", comment: "Heading over the error a failed tool call returned.")
                    .textStyle(.state)
                    .foregroundStyle(Signal.failed.ink)
            }
            ToolResultContent(parts: parts, scope: scope)
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Signal.failed.tint, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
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
