import EvenerCore
import AppWireTypes
import EvenerDesign
import SwiftUI
import UIKit

/// Commands use the same router and session editors as their on-screen controls.
struct CommandPalette: View {
    let app: AppModel
    let hub: HubScope
    let scope: SessionScope?
    let showShortcuts: () -> Void
    let nextNeedsYou: () -> Void
    let finish: (@escaping () -> Void) -> Void

    @State private var search: BoardSearch
    @State private var query = ""
    @State private var sessionsOnly = false
    @State private var selection: String?
    @State private var editor: SessionCommand?
    @State private var focused = true
    @Environment(\.dismiss) private var dismiss

    init(app: AppModel, hub: HubScope, scope: SessionScope?, showShortcuts: @escaping () -> Void,
         nextNeedsYou: @escaping () -> Void, finish: @escaping (@escaping () -> Void) -> Void) {
        self.app = app
        self.hub = hub
        self.scope = scope
        self.showShortcuts = showShortcuts
        self.nextNeedsYou = nextNeedsYou
        self.finish = finish
        _search = State(initialValue: BoardSearch(session: hub.session))
    }

    private struct Choice: Identifiable {
        let id: String
        let title: String
        let detail: String
        let icon: String
        let run: () -> Void

        init(_ id: String, _ title: String, _ icon: String, detail: String = "", run: @escaping () -> Void) {
            self.id = id
            self.title = title
            self.icon = icon
            self.detail = detail
            self.run = run
        }
    }

    var body: some View {
        let commands = sessionsOnly ? [] : self.commands.filter { matches($0.title) }
        let sessions = sessionChoices
        let choices = commands + sessions
        let selected = choices.first(where: { $0.id == selection }) ?? choices.first
        NavigationStack {
            VStack(spacing: 0) {
                HStack {
                    Image(systemName: "magnifyingglass").foregroundStyle(Theme.inkSecondary)
                    PaletteField(text: $query, focused: focused, sessionsOnly: sessionsOnly) { key in
                        switch key {
                        case .submit: selected?.run()
                        case .up: move(-1, among: choices, from: selected?.id)
                        case .down: move(1, among: choices, from: selected?.id)
                        case .escape: dismiss()
                        }
                    }
                    .frame(maxWidth: .infinity)
                    if !query.isEmpty {
                        Button("Clear search", systemImage: "xmark.circle.fill") { query = ""; focused = true }
                            .labelStyle(.iconOnly).foregroundStyle(Theme.inkSecondary)
                    }
                }
                .padding(12).background(Theme.inset, in: RoundedRectangle(cornerRadius: Radius.block))
                .padding(.horizontal).padding(.vertical, 6)
                ScrollViewReader { proxy in
                    PaperList {
                        if !query.isEmpty {
                            Toggle("Include subagents", isOn: Binding(get: { search.includesSubagents }, set: search.setIncludesSubagents))
                                .accessibilityIdentifier("palette.includeSubagents")
                        }
                        section("Commands", commands, selected: selected?.id)
                        section("Sessions", sessions, selected: selected?.id)
                        if !query.isEmpty && hub.session.isConnected && search.results == nil {
                            if search.failed {
                                Text("Session search is retrying.").foregroundStyle(Theme.inkSecondary)
                            } else { ProgressView("Searching the hub") }
                        } else if choices.isEmpty {
                            Text("No matches").foregroundStyle(Theme.inkSecondary)
                        }
                        if !hub.session.isConnected {
                            Text("Showing sessions already on this iPhone.").foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    .onChange(of: selection) { _, id in if let id { proxy.scrollTo(id) } }
                }
            }
            .background(Theme.paper)
            .navigationTitle(sessionsOnly ? "Sessions" : "Command palette")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Close", systemImage: "xmark") { dismiss() }
                        .keyboardShortcut(.cancelAction).accessibilityIdentifier("palette.close")
                }
            }
            .navigationDestination(item: $editor) { command in
                if let scope {
                    SessionCommandEditor(command: command, scope: scope, close: { dismiss() })
                }
            }
            .onAppear { focused = true }
        }
        .onChange(of: query) { _, query in selection = nil; search.setQuery(query) }
        .task(id: hub.session.isConnected ? hub.session.generation : -1) {
            search.connectionChanged(ready: hub.session.isConnected)
        }
        .onDisappear { search.setQuery(""); search.connectionChanged(ready: false) }
        .presentationDetents([.large])
    }

    @ViewBuilder private func section(_ heading: LocalizedStringKey, _ choices: [Choice], selected: String?) -> some View {
        if !choices.isEmpty {
            Section(heading) {
                ForEach(choices) { choice in
                    Button(action: choice.run) {
                        Label {
                            VStack(alignment: .leading, spacing: 2) {
                                Text(verbatim: choice.title).foregroundStyle(Theme.ink)
                                if !choice.detail.isEmpty { Text(verbatim: choice.detail).textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
                            }
                        } icon: { Image(systemName: choice.icon) }
                    }
                    .id(choice.id)
                    .listRowBackground(selected == choice.id ? Theme.inset : Theme.raised)
                    .accessibilityAddTraits(selected == choice.id ? .isSelected : [])
                    .accessibilityIdentifier("palette." + choice.id)
                }
            }
        }
    }

    private func move(_ step: Int, among choices: [Choice], from id: String?) {
        guard !choices.isEmpty else { return }
        let index = choices.firstIndex { $0.id == id } ?? 0
        selection = choices[(index + step + choices.count) % choices.count].id
    }

    private func matches(_ text: String) -> Bool {
        query.split(whereSeparator: \.isWhitespace).allSatisfy { text.localizedCaseInsensitiveContains(String($0)) }
    }

    private var commands: [Choice] {
        var choices = [
            Choice("new", String(localized: "New session"), "square.and.pencil") {
                finish { app.router.present(.newSession) }
            },
            Choice("sessions", String(localized: "Search sessions"), "magnifyingglass") {
                sessionsOnly = true; query = ""; focused = true
            },
            Choice("settings", String(localized: "Open settings"), "gearshape") {
                finish { app.router.present(.settings) }
            },
            Choice("help", String(localized: "Show keyboard shortcuts"), "keyboard") {
                finish(showShortcuts)
            }
        ]
        if app.router.selectedSession != nil {
            choices.append(Choice("board", String(localized: "Go to Board"), "rectangle.grid.1x2") {
                finish { app.router.closeConversation() }
            })
        }
        if !hub.board.bands.needsYou.isEmpty {
            choices.append(Choice("attention", String(localized: "Next session needing you"), "bell") { finish(nextNeedsYou) })
        }
        guard let scope else { return choices }
        if let workspace = FileWorkspace(scope.thread.model) {
            choices.append(Choice("files", String(localized: "Browse workspace files"), "folder") {
                finish { app.router.push(.files(workspace)) }
            })
        }
        choices.append(Choice("find", String(localized: "Find in conversation"), "magnifyingglass") {
            finish { scope.presentation.beginFind() }
        })
        for (section, title, icon) in [
            (OverviewSection.info, String(localized: "Session info"), "info.circle"),
            (.tasks, String(localized: "Show tasks"), "checklist"),
            (.notes, String(localized: "Open session notes"), "note.text"),
            (.agents, String(localized: "Show agents"), "person.2"),
            (.jobs, String(localized: "Show jobs"), "terminal"),
            (.watches, String(localized: "Show watches"), "eye"),
            (.links, String(localized: "Show session links"), "link")
        ] {
            choices.append(Choice(section.rawValue, title, icon) {
                finish { app.router.present(.overview(ref: scope.ref, section: section)) }
            })
        }
        for (command, title) in [
            (SessionCommand.model, String(localized: "Change model")), (.effort, String(localized: "Change reasoning effort")),
            (.goal, String(localized: "Set session goal")), (.compact, String(localized: "Compact context")),
            (.clear, String(localized: "Clear context")), (.aside, String(localized: "Fork a side session"))
        ] where scope.supports(command) {
            choices.append(Choice(command.rawValue, title, command.icon) { focused = false; editor = command })
        }
        return choices
    }

    private var sessionChoices: [Choice] {
        var seen = Set<String>()
        var choices: [Choice] = []
        let needle = query.trimmingCharacters(in: .whitespacesAndNewlines)
        func add(ref: String, title: String, detail: String, hit: SearchHit? = nil) {
            guard !ref.isEmpty, seen.insert(ref).inserted else { return }
            choices.append(Choice("session." + ref, title.isEmpty ? ref : title, "bubble.left", detail: detail) {
                finish { app.openSearchResult(ref: ref, hit: hit, query: needle) }
            })
        }
        if !needle.isEmpty, search.query == needle, search.results != nil {
            for row in search.sessionResults(knownRoots: hub.board.knownSearchRoots) where !row.indirect {
                let detail = row.hitPreview.map { String($0.characters) } ?? row.result.project
                add(ref: row.result.ref, title: row.result.title, detail: detail, hit: row.firstHit)
            }
        } else {
            for recent in hub.recentConversations where matches(recent.title + " " + recent.ref) {
                add(ref: recent.ref, title: recent.title, detail: "")
            }
            for row in hub.board.live.rows where matches([row.title, row.project, row.ref].joined(separator: " ")) {
                add(ref: row.ref, title: row.title, detail: row.project)
            }
        }
        return choices
    }
}

/// The field is first responder while typing. It owns the result navigation
/// keys so a composer underneath the sheet cannot claim Return.
private struct PaletteField: UIViewControllerRepresentable {
    enum Key { case submit, up, down, escape }
    @Binding var text: String
    let focused: Bool
    let sessionsOnly: Bool
    let handle: (Key) -> Void

    func makeUIViewController(context: Context) -> FieldController {
        let controller = FieldController()
        let field = controller.field
        field.delegate = field
        field.addTarget(field, action: #selector(Input.changed), for: .editingChanged)
        field.autocapitalizationType = .none
        field.autocorrectionType = .no
        field.returnKeyType = .go
        field.textColor = UIColor(Theme.ink)
        field.setContentHuggingPriority(.defaultLow, for: .horizontal)
        field.accessibilityIdentifier = "palette.query"
        return controller
    }

    func updateUIViewController(_ controller: FieldController, context: Context) {
        let field = controller.field
        let font = context.environment.readingBodyFont
        if field.font != font { field.font = font }
        field.onChange = { text = $0 }
        field.handle = handle
        field.placeholder = sessionsOnly ? String(localized: "Search sessions") : String(localized: "Search commands and sessions")
        if field.text != text, field.markedTextRange == nil { field.text = text }
        if controller.wantsFocus != focused {
            controller.wantsFocus = focused
            if focused, controller.appeared { field.becomeFirstResponder() }
            else if !focused { field.resignFirstResponder() }
        }
    }

    func sizeThatFits(_ proposal: ProposedViewSize, uiViewController: FieldController, context: Context) -> CGSize? {
        guard let width = proposal.width, let font = uiViewController.field.font else { return nil }
        return CGSize(width: width, height: ceil(font.lineHeight))
    }

    final class FieldController: UIViewController {
        let field = Input()
        var wantsFocus = false
        private(set) var appeared = false

        override func loadView() { view = field }
        override func viewDidAppear(_ animated: Bool) {
            super.viewDidAppear(animated)
            appeared = true
            if wantsFocus { field.becomeFirstResponder() }
        }
        override func viewWillDisappear(_ animated: Bool) {
            super.viewWillDisappear(animated)
            appeared = false
        }
    }

    final class Input: UITextField, UITextFieldDelegate {
        var onChange: ((String) -> Void)?
        var handle: ((Key) -> Void)?

        @objc func changed() { onChange?(text ?? "") }

        func textFieldShouldReturn(_ textField: UITextField) -> Bool {
            if markedTextRange == nil { handle?(.submit) }
            return false
        }

        override var keyCommands: [UIKeyCommand]? {
            guard markedTextRange == nil else { return super.keyCommands }
            return [("\r", #selector(submit)), (UIKeyCommand.inputUpArrow, #selector(up)),
                    (UIKeyCommand.inputDownArrow, #selector(down)), (UIKeyCommand.inputEscape, #selector(escape))].map { input, action in
                let command = UIKeyCommand(input: input, modifierFlags: [], action: action)
                command.wantsPriorityOverSystemBehavior = true
                return command
            } + (super.keyCommands ?? [])
        }

        @objc private func submit() { handle?(.submit) }
        @objc private func up() { handle?(.up) }
        @objc private func down() { handle?(.down) }
        @objc private func escape() { handle?(.escape) }
    }
}
