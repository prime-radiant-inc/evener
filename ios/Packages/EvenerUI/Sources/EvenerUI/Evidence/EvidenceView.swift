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
    let scope: SessionScope
    let activity: Activity
    let cwd: String?

    /// The session's agents, jobs and watches the page names, read while
    /// it is up.
    @State private var observations: [ActivityObservation] = []
    /// The job the page names that the loaded pages don't hold.
    @State private var jobLookup = JobLookup()

    nonisolated static func == (lhs: EvidencePage, rhs: EvidencePage) -> Bool {
        lhs.scope === rhs.scope && lhs.activity == rhs.activity && lhs.cwd == rhs.cwd
    }

    var body: some View {
        let evidence = ToolEvidence(activity.item, cwd: cwd?.isEmpty == false ? cwd : nil)
        let summary = activity.summary ?? ToolSummary(activity.item, cwd: cwd)
        let jobs = scope.recordedJobList(for: activity.item)
        let actions = EvidenceActions(evidence, item: activity.item)
        let files: [DiffFile] = if case .patch(_, let diff, _) = evidence { diff.files } else { [] }
        let agents = scope.inlineAgents(for: activity.item)
        let launched = isLaunch ? agents.first : nil
        let rosterRows = scope.delegates.delegates.rows
        let agentState = launched?.state(in: rosterRows)
        let agentStopped = launched?.endedInStop(in: rosterRows) ?? false
        // The launched agent can be listed past the pages read so far.
        let agentScan = launched != nil && agentState == nil
            ? scope.delegates.scanID(for: scope.delegates.delegates) : nil
        let subjects = sessionSubjects(roster: rosterRows)
        let callSubject = CallSubject(summary: summary, evidence: evidence, agent: agents.first, session: subjects)
        let unloadedJob = CallSubject.unloadedJob(summary: summary, evidence: evidence, agent: agents.first,
                                                  session: subjects)
        // Asked for only once the list has answered, so a job on its first
        // page is never asked for on its own.
        let jobToRead: String? = unloadedJob.flatMap { id -> String? in
            let list = scope.activity.jobs
            let answered = list.context != nil || list.read.failure != nil
            return observedCollections.contains(.jobs) && answered && scope.activity.isConnected ? id : nil
        }
        let content = EvidenceBody(scope: scope, activity: activity, evidence: evidence, patchFiles: files,
                                   jobs: jobs, agents: agents, agentState: agentState)
        ScrollViewReader { reader in
            ScrollView {
                // The head and its rows are one short piece; the evidence
                // under them comes on screen a piece at a time.
                VStack(alignment: .leading, spacing: Space.s) {
                    VStack(alignment: .leading, spacing: 0) {
                        EvidenceHeader(activity: activity, evidence: evidence, summary: summary, callSubject: callSubject,
                                       agent: launched, agentState: agentState, agentStopped: agentStopped)
                        EvidenceDestinations(scope: scope, activity: activity, evidence: evidence)
                    }
                    LazyVStack(alignment: .leading, spacing: 16) {
                        if !content.showsAssignmentRequest { content.agentRows }
                        if let error = specializedError(for: evidence) {
                            error
                        }
                        content
                    }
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
        .navigationTitle(summary.evidencePageTitle)
        .toolbarTitleDisplayMode(.inline)
        .accessibilityIdentifier("evidence")
        // Leaving the page or finding the agent stops the walk; a reconnect
        // starts it again.
        .task(id: agentScan) {
            if agentScan != nil { await scope.delegates.loadRemaining(.delegates) }
        }
        .task(id: jobToRead) {
            if let jobToRead { await jobLookup.read(jobToRead, from: scope.activity) }
        }
        .onAppear {
            if observations.isEmpty { observations = observedCollections.map(observe) }
        }
        .onDisappear {
            observations.forEach { $0.release() }
            observations = []
        }
    }

    /// Whether the call started an agent, whose state the page shows.
    private var isLaunch: Bool { activity.toolName == "delegate" }

    /// What the page reads to name the call's subject and a launched agent's
    /// state: the session's agents for a launch, a job checked or stopped,
    /// or a watch; its jobs for a job or a watch; its watches for a watch.
    private var observedCollections: [ActivityCollectionKind] {
        switch activity.toolName {
        case "delegate": [.delegates]
        case "job_status", "job_read_output", "job_stop": [.delegates, .jobs]
        case "job_watch": [.delegates, .jobs, .watches]
        default: []
        }
    }

    /// The session's jobs and watches as the call's subject needs them.
    /// Every other page leaves them unread, so it is not redrawn when they
    /// change.
    private func sessionSubjects(roster: [SessionDelegate]) -> SessionSubjects {
        let kinds = observedCollections
        let jobs = kinds.contains(.jobs) ? scope.activity.jobs.rows + [jobLookup.job].compactMap { $0 } : []
        return SessionSubjects(jobs: jobs, delegates: roster,
                               watches: kinds.contains(.watches) ? scope.activity.watches.rows : [])
    }

    private func observe(_ kind: ActivityCollectionKind) -> ActivityObservation {
        kind == .delegates ? scope.delegates.observe(.delegates) : scope.activity.observe(kind)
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

/// The call's head: what it acted on, the agent's intent, and its outcome.
private struct EvidenceHeader: View {
    let activity: Activity
    let evidence: ToolEvidence
    let summary: ToolSummary
    /// What a job, watch or message call was about.
    let callSubject: CallSubject?
    /// The agent a launch started, when the call started one.
    let agent: InlineAgent?
    /// That agent's state as the session's roster lists it.
    let agentState: ActivityRowState?
    /// Whether that agent's run ended in a stop.
    let agentStopped: Bool

    var body: some View {
        let subject = self.subject
        EvidenceHead(
            subject: subject?.text, subjectCopyLabel: subject?.copyLabel,
            intent: intent(besides: subject?.text), state: state, facts: facts,
            // A search's pattern and where it looked are its subject and
            // facts, so its facts line holds its parameters.
            factsLineIdentifier: isSearch ? "evidence.parameters" : nil)
    }

    private var isSearch: Bool {
        if case .search = evidence { return true }
        return false
    }

    /// What the call acted on. A tool the app has no page of its own for is
    /// named by its raw name here, never in the title.
    private var subject: (text: String, copyLabel: LocalizedStringResource?)? {
        if let subject = evidence.subject(requestedBy: summary, agent: agent) {
            switch summary {
            case .useSkill, .delegate: return (subject, Self.copyName)
            default: return (subject, evidence.subjectCopyLabel)
            }
        }
        switch callSubject {
        case .command(let command)?: return (command, Self.copyCommand)
        case .agent(let name)?: return (name, Self.copyName)
        case .note(let note)?: return (note, Self.copyNote)
        case .thisSession?:
            return (String(localized: "This session", comment: "Evidence subject: the watch watches the session it belongs to."), nil)
        case .parentSession?:
            return (String(localized: "The session that started this one", comment: "Evidence subject: the watch watches the session that started this one."), nil)
        case nil: break
        }
        switch summary {
        case .job, .other, .mcp:
            guard let toolName = activity.toolName else { return nil }
            return (toolName, nil)
        default:
            return nil
        }
    }

    private static let copyName = LocalizedStringResource("Copy name", comment: "Menu item: copies the name of the skill or agent a call is about.")
    private static let copyCommand = LocalizedStringResource("Copy command", comment: "Menu item: copies the command of the job a call checked or stopped.")
    private static let copyNote = LocalizedStringResource("Copy note", comment: "Menu item: copies the note of the watch a call acted on.")

    private func intent(besides subject: String?) -> String? {
        guard let intent = activity.intent?.trimmingCharacters(in: .whitespacesAndNewlines),
              !intent.isEmpty, intent != subject else { return nil }
        return intent
    }

    /// The call's own state comes first; once a launch has run cleanly, its
    /// state is its agent's. A call whose agent the roster does not list
    /// carries no state word.
    private var state: EvidenceStateWords? {
        let pageState = launchedAgentPageState(call: activity.state, agent: agentState, agentStopped: agentStopped)
        if pageState == .callRunning {
            return EvidenceStateWords(signal: .working, word: Text("Running", comment: "Evidence state: the tool call has not finished."))
        }
        if case .command(let command) = evidence {
            if command.output.stoppedOnTimeout {
                return EvidenceStateWords(signal: .failed, word: Text("Timed out", comment: "Evidence state: the command ran out of time."))
            }
            if let code = command.exitCode, code != 0 {
                return EvidenceStateWords(signal: .failed, word: Text("Exited with status \(code)", comment: "Evidence state: the command failed. The variable is its exit status."))
            }
        }
        switch pageState {
        case .callRunning:
            return nil
        case .callFailed:
            return EvidenceStateWords(signal: .failed, word: Text("Failed", comment: "Evidence state: the tool call failed."))
        case .agentRunning:
            return EvidenceStateWords(signal: .working, word: Text("Running", comment: "Evidence state: the agent the call started is working."))
        case .agentFailed:
            return EvidenceStateWords(signal: .failed, word: Text("Failed", comment: "Evidence state: the agent the call started failed."))
        case .agentStopped:
            // A stop is neither working nor failing, so it carries no mark.
            return EvidenceStateWords(word: StateWords.agentStopped)
        case .agentFinished:
            return EvidenceStateWords(word: StateWords.agentFinished)
        case .agentUnknown:
            return nil
        }
    }

    /// The facts beside the call, joined: how many lines a read returned,
    /// how many matches a search found and where it looked, a page's size,
    /// how long it took.
    private var facts: Text? {
        var facts: [Text] = []
        var lead: String?
        switch summary {
        case .readFile(_, let lines?):
            lead = String(localized: "Lines \(lines.first)–\(lines.last)", comment: "Evidence fact: the line range a file read returned.")
        case .grep(_, _, _, let hits?), .glob(_, let hits?):
            lead = Self.inflected(AttributedString(localized: "^[\(hits) match](inflect: true)", comment: "Evidence fact: how many lines a search found."))
        case .listDir(_, _, let entries?):
            lead = Self.inflected(AttributedString(localized: "^[\(entries) entry](inflect: true)", comment: "Evidence fact: how many entries a folder listing returned."))
        case .webSearch(_, let results?):
            lead = Self.inflected(AttributedString(localized: "^[\(results) result](inflect: true)", comment: "Evidence fact: how many results a web search returned."))
        case .webFetch(_, let bytes?):
            lead = byteCount(bytes)
        default:
            break
        }
        switch (lead, searchPlace.map { Text(verbatim: $0).monospaced() }) {
        case (let lead?, let place?):
            facts.append(Text("\(lead) in \(place)", comment: "Evidence fact: what a search found, then the path it looked in."))
        case (let lead?, nil):
            facts.append(Text(verbatim: lead))
        case (nil, let place?):
            facts.append(Text("In \(place)", comment: "Evidence fact: the path a search looked in."))
        case (nil, nil):
            break
        }
        if case .command(let command) = evidence, activity.state != .running,
           let code = command.exitCode, code == 0 || command.output.stoppedOnTimeout {
            facts.append(Text("Exit \(code)", comment: "Evidence fact: a shell command's exit code."))
        }
        if let duration = activity.duration, duration >= 0, let took = elapsed(duration) {
            facts.append(Text(verbatim: took))
        }
        guard let first = facts.first else { return nil }
        return facts.dropFirst().reduce(first) { line, fact in
            Text("\(line) · \(fact)", comment: "Evidence: two facts about a call, side by side.")
        }
    }

    /// Where a search with a pattern looked. A search without one has the
    /// place as its subject instead.
    private var searchPlace: String? {
        guard case .search(let search) = evidence else { return nil }
        return search.placeBesidePattern
    }

    /// A count's words with the noun agreeing with it: 1 match, 2 matches.
    private static func inflected(_ text: AttributedString) -> String {
        String(text.characters)
    }
}

/// The error a failed call returned. The facts line above says that it
/// failed, with the diamond; the label here is a group's like any other.
struct EvidenceError: View {
    let text: String
    let parts: [ToolPayload.Part]
    let scope: SessionScope

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            GroupLabel("Error")
            ToolResultContent(parts: parts, literalSurface: .inset, scope: scope)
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
    /// The label of the action that copies the subject.
    var subjectCopyLabel: LocalizedStringResource {
        switch self {
        case .command: LocalizedStringResource("Copy command", comment: "Menu item: copies the command a tool call ran.")
        case .fetch: LocalizedStringResource("Copy address", comment: "Menu item: copies the address a tool call fetched.")
        case .search(let search) where search.pattern?.isEmpty == false:
            LocalizedStringResource("Copy pattern", comment: "Menu item: copies what a search looked for.")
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
