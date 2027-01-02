import AppWire
import EvenerCore
import EvenerDesign
import SwiftUI

/// Starting a session, as a sheet: the fastest path from an idea to an agent
/// working on it.
///
/// The prompt is first and largest, and has the keyboard as the sheet opens.
/// Under it, one row each, the host (only when the hub has more than one),
/// the project, the model, the effort, the access mode, and the rest of the
/// options; each opens its picker inside the sheet. Start needs a prompt and
/// a project.
///
/// Everything here is `hub.launch`'s: the form, what the hub offers, the
/// start gate and the start itself. The store saves the draft as it changes,
/// so closing the sheet or the app keeps it, and it holds a start's
/// idempotency key, so pressing Start again can never make a second session.
struct NewSessionSheet: View {
    let hub: HubScope

    @Environment(AppModel.self) private var app
    @State private var promptFocused = false
    @State private var confirmingCancel = false
    @State private var focusedOnOpen = false
    /// A start has been out long enough to say so. Most land before.
    @State private var slowStart = false
    @State private var harnessError: String?

    var body: some View {
        let launch = hub.launch
        NavigationStack {
            PaperForm {
                // The store takes no edits to a draft it could not read, nor
                // while that draft's start is out; a field that looked
                // editable then would show text the draft never got.
                let editable = launch.storageLoaded && !launch.submitting
                PromptSection(launch: launch, focused: $promptFocused, start: start, startHint: startHint)
                    .disabled(!editable)
                LaunchStatusSection(launch: launch, slowStart: slowStart)
                // A picker that opens takes the prompt's focus away. Otherwise
                // the system gives the prompt its keyboard back on the way
                // back, over the rows the person came back to read.
                SetupSection(launch: launch, hubName: app.hubName, harnessError: harnessError, openingPicker: { promptFocused = false })
                    .disabled(!editable)
            }
            .listSectionSpacing(.compact)
            .scrollDismissesKeyboard(.interactively)
            .task(id: [launch.source, String(launch.isReady)]) {
                harnessError = nil
                guard launch.isReady else { return }
                do { try await launch.loadHarnesses() }
                catch { if !Task.isCancelled { harnessError = error.localizedDescription } }
            }
            .task(id: launch.submitting) {
                slowStart = false
                guard launch.submitting else { return }
                try? await Task.sleep(for: .seconds(1))
                if !Task.isCancelled { slowStart = true }
            }
            .navigationTitle(Text("New session", comment: "Title of the New session sheet."))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(role: .cancel) {
                        if hasTypedDraft { confirmingCancel = true } else { app.router.dismissSheet() }
                    } label: {
                        Label {
                            Text("Cancel", comment: "Button that closes the New session sheet.")
                        } icon: {
                            Image(systemName: "xmark")
                        }
                    }
                    .accessibilityIdentifier("sheet.newSession.cancel")
                    .confirmationDialog(
                        Text("Keep this draft?", comment: "Title of the choice shown when closing New session with a prompt typed."),
                        isPresented: $confirmingCancel,
                        titleVisibility: .hidden
                    ) {
                        Button {
                            app.router.dismissSheet()
                        } label: {
                            Text("Keep draft", comment: "Closes New session and keeps what was typed for next time.")
                        }
                        .accessibilityIdentifier("newSession.keepDraft")
                        Button(role: .destructive) {
                            launch.discard()
                            app.router.dismissSheet()
                        } label: {
                            Text("Delete draft", comment: "Closes New session and deletes what was typed.")
                        }
                        .accessibilityIdentifier("newSession.deleteDraft")
                    }
                }
            }
        }
        .accessibilityIdentifier("sheet.newSession")
        .onAppear {
            // The keyboard comes up once, as the sheet opens; coming back
            // from a picker leaves it where the person left it.
            guard !focusedOnOpen else { return }
            focusedOnOpen = true
            promptFocused = true
        }
        .task {
            // A draft that could not be read is read again each time the
            // sheet opens, so nobody has to ask for it.
            if launch.storageProblem == .cannotLoad { await launch.retryStorage() }
            await launch.open()
            await launch.run()
        }
    }

    /// Something the person typed would be lost by deleting the draft. The
    /// project and the pickers are not: the next sheet opens on the newest
    /// start's setup anyway.
    private var hasTypedDraft: Bool {
        let launch = hub.launch
        return !launch.prompt.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || !launch.stagedAttachments.isEmpty || launch.preparingAttachments > 0 || !launch.selections.isEmpty || launch.hasAdvancedOptions
    }

    /// What a dimmed Start is waiting for, said to VoiceOver. On screen the
    /// empty prompt and the unchosen project say it; the other reasons have
    /// their own words on the form.
    private var startHint: Text? {
        switch hub.launch.startBlockReason {
        case .needsPrompt:
            Text("Needs a prompt.", comment: "VoiceOver hint of a dimmed Start while the prompt is empty.")
        case .needsProject:
            Text("Needs a project.", comment: "VoiceOver hint of a dimmed Start while no project is chosen.")
        case .harnessConfinement:
            Text("Clear the access choice to start.",
                 comment: "VoiceOver hint of a dimmed Start while a remembered confinement holds it on an installed harness.")
        default: nil
        }
    }

    /// Starts the session in a task of its own, so it lands in the store even
    /// if the sheet closes first. The store refuses a second start while one
    /// is out and reuses the first one's key for a retry, so this keeps no
    /// state of its own about starting.
    private func start() {
        let launch = hub.launch
        let router = app.router
        Task {
            guard case .created(let thread) = await launch.start() else { return }
            // Someone who closed the sheet while it started has moved on;
            // the new session waits on the Board instead of taking over.
            guard router.sheet == .newSession else { return }
            router.dismissSheet()
            router.open(thread.evener.ref)
        }
    }
}

// MARK: Prompt

/// The first message, as the regular composer: one glass capsule with the
/// "+" menu, the prompt that grows with its text, Start at its trailing
/// edge, and the model one tap away in its footer. Under it, the staged
/// attachments as chips.
private struct PromptSection: View {
    let launch: LaunchStore
    @Binding var focused: Bool
    let start: () -> Void
    let startHint: Text?

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @State private var selection = ComposerSelection()
    @State private var completionProblem: ComposerProblem?
    @State private var attachmentProblem: String?

    var body: some View {
        let mentions = launch.promptMentions
        let attachmentRanges = launch.promptAttachmentAnchors.compactMap { anchor -> NSRange? in
            guard let item = launch.stagedAttachments.first(where: { $0.marker == anchor.marker }),
                  let range = anchor.range(in: launch.prompt, attachment: item) else { return nil }
            return NSRange(range, in: launch.prompt)
        }
        Section {
            VStack(alignment: .leading, spacing: 8) {
                // The prompt is a field of several lines, so the capsule stays
                // open: the prompt above, the model and Start on the row under it.
                ComposerCapsule(stacksField: true) {
                    LaunchAddMenu(launch: launch, selection: $selection.target, problem: $attachmentProblem) { symbol in
                        insert(symbol)
                        focused = true
                    }
                } field: {
                    // One column, as in the conversation's composer: the strip
                    // above the text, or the capsule would stack one over the other.
                    VStack(alignment: .leading, spacing: 8) {
                        CompletionStrip(target: .launch(launch), selection: $selection.target, focused: focused,
                                        problem: $completionProblem)
                        ComposerTextView(
                            text: { launch.prompt }, didEdit: { launch.setPrompt($0, replacing: $1, typing: true) },
                            selection: $selection,
                            focused: $focused,
                            mentions: { mentions },
                            attachmentRanges: { attachmentRanges },
                            accessibilityIdentifier: "newSession.prompt",
                            accessibilityLabel: String(localized: "Prompt", comment: "Accessibility label of the New session prompt."),
                            minLines: dynamicTypeSize.isAccessibilitySize ? 2 : 3,
                            lines: dynamicTypeSize.isAccessibilitySize ? 4 : 8,
                            enterToSend: false, send: {}, steer: {}, commandReturn: start
                        )
                        .overlay(alignment: .topLeading) {
                            if launch.prompt.isEmpty {
                                Text("What should the agent do?", comment: "Placeholder of the New session prompt.")
                                    .textStyle(.message)
                                    .foregroundStyle(.placeholder)
                                    .allowsHitTesting(false)
                                    .accessibilityHidden(true)
                            }
                        }
                    }
                } action: {
                    InkIconButton("Start", systemImage: "paperplane.fill") {
                        start()
                    }
                    .disabled(launch.startBlockReason != nil)
                    .keyboardShortcut(.return, modifiers: .command)
                    .accessibilityHint(startHint ?? Text(verbatim: ""))
                    .accessibilityIdentifier("newSession.start")
                } footer: {
                    LaunchModelEntry(launch: launch, openingPicker: { focused = false })
                }
                LaunchAttachmentChips(launch: launch, problem: attachmentProblem)
            }
            .listRowInsets(EdgeInsets())
            .listRowBackground(Color.clear)
        }
    }

    private func insert(_ text: String) {
        let prompt = launch.prompt
        let range = composerInsertionRange(selection.current, in: prompt)
        let offset = prompt.distance(from: prompt.startIndex, to: range.lowerBound) + text.count
        let next = prompt.replacingCharacters(in: range, with: text)
        launch.setPrompt(next, replacing: NSRange(range, in: prompt))
        selection.target = TextSelection(insertionPoint: next.index(next.startIndex, offsetBy: offset))
    }
}

/// The model the session would start on, as one quiet entry in the composer's
/// footer; it opens the catalog. An installed harness brings its own model,
/// and the hub refuses a chosen one there, so the entry is not offered.
private struct LaunchModelEntry: View {
    let launch: LaunchStore
    let openingPicker: () -> Void

    var body: some View {
        if !launch.knownForeignHarness {
            NavigationLink {
                ModelPicker(launch: launch)
                    .onAppear(perform: openingPicker)
            } label: {
                HStack(alignment: .center, spacing: 3) {
                    if let model = launch.model {
                        LaunchWords.model(model)
                    } else {
                        LaunchWords.hubDefault
                    }
                    Image(systemName: "chevron.up.chevron.down")
                        .font(.system(.caption2, design: .default, weight: .semibold))
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(1)
                .truncationMode(.tail)
                .frame(minHeight: Metrics.minimumTarget, alignment: .leading)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            // The label names the model, so a change is heard and read back.
            .accessibilityLabel(modelName)
            .accessibilityIdentifier("newSession.model")
        }
    }

    /// The model the session would start on, for VoiceOver.
    private var modelName: Text {
        let name = launch.model.map(LaunchWords.modelName) ?? String(localized: "Hub default", comment: "Value of a New session row left to the hub's default.")
        return Text("Model, \(name)")
    }
}

// MARK: Status

/// What happened to the last start, or to the draft on this iPhone. Absent
/// when there is nothing to say.
private struct LaunchStatusSection: View {
    let launch: LaunchStore
    let slowStart: Bool

    var body: some View {
        if launch.problem != nil || launch.storageProblem != nil || slowStart {
            Section {
                if let problem = launch.problem {
                    StatusLine(text: Self.words(for: problem), detail: Self.hubMessage(problem))
                        .accessibilityIdentifier("newSession.problem")
                    if let diagnosticView = Self.harnessDiagnosticView(problem) {
                        diagnosticView
                    }
                }
                if let storage = launch.storageProblem {
                    StatusLine(text: Self.words(for: storage), detail: nil)
                        .accessibilityIdentifier("newSession.storageProblem")
                }
                if slowStart {
                    HStack(spacing: 10) {
                        ProgressView()
                        Text("Starting", comment: "Shown while the hub starts a new session.")
                            .textStyle(.supporting)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("newSession.starting")
                }
            }
        }
    }

    private static func words(for problem: LaunchProblem) -> Text {
        switch problem {
        case .notStarted:
            Text("The hub didn't start the session. Everything you typed is still here.",
                 comment: "Shown when the hub refused a start before any session existed.")
        case .uncertain(_, retrySafe: true, _, _):
            Text("The hub didn't confirm the start. Starting again can't make a second session.",
                 comment: "Shown when a start's outcome is unknown and pressing Start again is safe.")
        case .uncertain(_, retrySafe: false, _, _):
            Text("The hub didn't confirm the start, so it may have run. Check the Board before starting again; any change to this draft makes it a new start.",
                 comment: "Shown when a start's outcome is unknown and starting it again could make a second session.")
        case .earlierUnconfirmed:
            Text("An earlier start of this draft was never confirmed and may have run. Check the Board before starting again; any change to this draft makes it a new start.",
                 comment: "Shown when the draft reopened with a start that was never confirmed.")
        case .createdButDraftKept:
            Text("The session started, but this iPhone couldn't clear the draft. It stays here so it isn't started twice.",
                 comment: "Shown when a session started but its draft could not be deleted.")
        }
    }

    private static func hubMessage(_ problem: LaunchProblem) -> String? {
        switch problem {
        case .notStarted(let message, _, _): message.isEmpty ? nil : message
        case .uncertain(let message, _, _, _): message.flatMap { $0.isEmpty ? nil : $0 }
        case .earlierUnconfirmed, .createdButDraftKept: nil
        }
    }

    /// Why the harness the start needed failed to launch, when the hub said.
    private static func harnessDiagnosticView(_ problem: LaunchProblem) -> HarnessDiagnosticView? {
        switch problem {
        case .notStarted(_, let diagnostic, let text), .uncertain(_, _, let diagnostic, let text):
            diagnostic.map { HarnessDiagnosticView(diagnostic: $0, text: text) }
        case .earlierUnconfirmed, .createdButDraftKept: nil
        }
    }

    private static func words(for problem: LaunchStorageProblem) -> Text {
        switch problem {
        case .cannotLoad:
            Text("Couldn't read the saved draft on this iPhone. It's read again each time New session opens.",
                 comment: "Shown when the saved New session draft could not be read.")
        case .cannotSave:
            Text("Couldn't save this draft on this iPhone. Start waits until it can.",
                 comment: "Shown when the New session draft could not be saved.")
        }
    }
}

/// One thing that went wrong: what happened, and the hub's own words when it
/// sent some. Ink, not red: red means an agent failed, and none has.
private struct StatusLine: View {
    let text: Text
    let detail: String?

    var body: some View {
        Label {
            VStack(alignment: .leading, spacing: 4) {
                text
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                if let detail {
                    Text(verbatim: detail)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
        } icon: {
            Image(systemName: "exclamationmark.circle")
                .foregroundStyle(Theme.ink)
        }
        .accessibilityElement(children: .combine)
    }
}

// MARK: Setup

/// Everything besides the prompt, one row each: the host when there is a
/// choice, the project, the model, the effort, the access mode, and the rest
/// of the options.
private struct SetupSection: View {
    let launch: LaunchStore
    let hubName: String?
    let harnessError: String?
    let openingPicker: () -> Void

    var body: some View {
        Section {
            if launch.offersHostChoice {
                NavigationLink {
                    HostPicker(launch: launch, hubName: hubName)
                        .onAppear(perform: openingPicker)
                } label: {
                    LabeledContent {
                        HStack(spacing: 6) {
                            HostName(host: launch.source, hubName: hubName)
                                .foregroundStyle(Theme.ink)
                            if let reach = HostReachWords.state(launch.hostReach) {
                                reach.foregroundStyle(Theme.inkSecondary)
                            }
                        }
                    } label: {
                        Label {
                            Text("Host", comment: "Label of the New session row for the computer a session runs on.")
                        } icon: {
                            Image(systemName: "desktopcomputer")
                        }
                    }
                }
                .accessibilityIdentifier("newSession.host")
            }
            NavigationLink {
                ProjectPicker(launch: launch)
                    .onAppear(perform: openingPicker)
            } label: {
                LabeledContent {
                    ProjectValue(launch: launch)
                } label: {
                    Label {
                        Text("Project", comment: "Label of the New session row for the session's working folder.")
                    } icon: {
                        Image(systemName: "folder")
                    }
                }
            }
            .accessibilityIdentifier("newSession.project")
            // The model is a native launch option; an installed harness
            // brings its own, and the hub refuses a chosen one there. The
            // model is chosen from the composer's footer, beside the prompt.
            // The effort is its own row while the chosen model offers one,
            // so it changes without reopening the catalog.
            if !launch.knownForeignHarness, !launch.efforts.isEmpty {
                NavigationLink {
                    EffortPicker(launch: launch)
                        .onAppear(perform: openingPicker)
                } label: {
                    LabeledContent {
                        if launch.reasoning.isEmpty {
                            Text("Model default", comment: "Value of the New session effort row while the model's own default effort is used.")
                                .foregroundStyle(Theme.inkSecondary)
                        } else {
                            LaunchWords.effort(launch.reasoning).foregroundStyle(Theme.ink)
                        }
                    } label: {
                        Label {
                            Text("Effort", comment: "Label of the New session row for the model's reasoning effort.")
                        } icon: {
                            Image(systemName: "dial.medium")
                        }
                    }
                }
                .accessibilityIdentifier("newSession.effort")
            }
            // The Access row stays for an installed harness while a
            // confinement is held, so the remembered choice stays visible
            // and can be cleared; nothing else about access applies there.
            if !launch.knownForeignHarness || launch.heldHarnessConfinement != nil {
                NavigationLink {
                    AccessPicker(launch: launch)
                        .onAppear(perform: openingPicker)
                } label: {
                    LabeledContent {
                        if let mode = launch.knownAccessMode {
                            LaunchWords.title(mode).foregroundStyle(Theme.ink)
                        } else {
                            LaunchWords.hubDefault.foregroundStyle(Theme.inkSecondary)
                        }
                    } label: {
                        Label {
                            Text("Access", comment: "Label of the New session row for the agent's access mode.")
                        } icon: {
                            Image(systemName: "lock.shield")
                        }
                    }
                }
                .accessibilityIdentifier("newSession.access")
            }
            NavigationLink {
                LaunchOptionsView(launch: launch, harnessError: harnessError)
                    .onAppear(perform: openingPicker)
            } label: {
                LabeledContent {
                    OptionsValue(launch: launch)
                } label: {
                    Label {
                        Text("Options", comment: "Label of the New session row for the harness, Manager, plugins and advanced overrides.")
                    } icon: {
                        Image(systemName: "slider.horizontal.3")
                    }
                }
            }
            .accessibilityIdentifier("newSession.options")
        } footer: {
            SetupFooter(launch: launch)
        }
        // A row's glyph is never the accent: blue is for what acts.
        .listItemTint(Theme.inkTertiary)
    }
}

/// The project's name, and under it, quietly, the branch it is on.
private struct ProjectValue: View {
    let launch: LaunchStore

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let cwd = launch.cwd.trimmingCharacters(in: .whitespacesAndNewlines)
        // At the accessibility sizes the row stacks its value under its
        // label, flush with the leading edge; the value follows suit.
        let stacked = dynamicTypeSize.isAccessibilitySize
        if cwd.isEmpty {
            Text("Choose", comment: "Value of the New session project row before a project is chosen.")
                .foregroundStyle(Theme.inkSecondary)
        } else {
            VStack(alignment: stacked ? .leading : .trailing, spacing: 2) {
                Text(verbatim: FolderPaths.projectName(cwd))
                    .foregroundStyle(Theme.ink)
                if let branch = launch.branch {
                    HStack(alignment: .firstTextBaseline, spacing: 3) {
                        Image(systemName: "arrow.triangle.branch")
                            .imageScale(.small)
                        Text(verbatim: branch)
                    }
                    .textStyle(.code)
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel(Text("on branch \(branch)", comment: "Accessibility text for the branch of the chosen project. The placeholder is the branch name."))
                }
            }
            .multilineTextAlignment(stacked ? .leading : .trailing)
        }
    }
}

/// What the person needs to know about the setup rows: a host that cannot
/// take the session, a project that moved with the host, or a choice that
/// holds Start.
private struct SetupFooter: View {
    let launch: LaunchStore

    var body: some View {
        Group {
            switch launch.startBlockReason {
            case .hostOffline:
                Text("\(launch.source) is offline. Start waits until it's back, or choose another host.",
                     comment: "Shown when the chosen host is offline. The placeholder is the host's name.")
            case .hostMissing:
                Text("\(launch.source) is no longer one of this hub's hosts. Choose another.",
                     comment: "Shown when the chosen host was removed from the hub. The placeholder is the host's name.")
            case .harnessConfinement:
                Text("An installed harness runs outside the sandbox, so this access choice can't be applied to it. Clear it in Access to start.",
                     comment: "Shown under the New session rows while a remembered confinement holds Start on an installed harness.")
            case .modelUnconfirmed(let model):
                Text("Couldn't load this host's models, so \(LaunchWords.model(model)) can't be checked. The hub default still starts.",
                     comment: "Shown when the chosen model cannot be confirmed. The placeholder is the model's name.")
            default:
                switch launch.hostMove {
                case .projectChanged(let from, let to):
                    Text("\(from) isn't on this host, so the project is now \(to).",
                         comment: "Shown after a host change moved the project. The placeholders are the old and new project names.")
                case .projectMissing(let project):
                    Text("\(project) isn't on this host. Choose a project there.",
                         comment: "Shown after a host change left no project. The placeholder is the old project's name.")
                case nil:
                    EmptyView()
                }
            }
        }
        .textStyle(.caption)
        .foregroundStyle(Theme.inkSecondary)
    }
}

/// What the Options row summarizes: the parts of the setup moved off the
/// hub's default, joined by a dot. Nothing when everything is default.
private struct OptionsValue: View {
    let launch: LaunchStore

    var body: some View {
        let parts = Self.parts(launch)
        if parts.isEmpty {
            EmptyView()
        } else {
            parts.dropFirst().reduce(parts[0]) { Text("\($0) · \($1)") }
                .foregroundStyle(Theme.ink)
        }
    }

    private static func parts(_ launch: LaunchStore) -> [Text] {
        var parts: [Text] = []
        if !launch.harness.isEmpty && !launch.usesEvenerHarness {
            parts.append(Text(verbatim: launch.harness))
        }
        if let manager = StateWords.managerRole(
            manager: launch.startsAsManager, projectManager: launch.startsAsProjectManager) {
            parts.append(manager)
        }
        if let plugins = launch.enabledPlugins, !plugins.isEmpty {
            parts.append(Text("\(plugins.count) plugins", comment: "Part of the New session options summary. The placeholder is a count."))
        }
        return parts
    }
}
