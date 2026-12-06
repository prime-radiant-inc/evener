import EvenerCore
import EvenerDesign
import SwiftUI

struct KeyboardSettings: View {
    @Environment(AppModel.self) private var app

    var body: some View {
        @Bindable var settings = app.settings
        PaperForm {
            Section("On this device") {
                Toggle("Return sends a message", isOn: $settings.enterToSend)
                    .accessibilityIdentifier("keyboard.enterToSend")
                Toggle("Question mark opens shortcuts", isOn: $settings.characterKeyShortcuts)
                    .accessibilityIdentifier("keyboard.characterKeys")
            }
            if let hub = app.hub {
                let store = hub.keyboardShortcuts
                Section("Keyboard shortcuts") {
                    if let problem = store.problem {
                        Text(verbatim: problem).foregroundStyle(Theme.inkSecondary)
                        Button("Check current shortcuts") { store.reload() }
                    } else if !store.canEdit && !store.saving {
                        Text(hub.reach == .connected && !hub.session.features.keybindingsSettings
                             ? "This hub uses the default shortcuts." : "Shortcuts can be edited when synced with the hub.")
                            .textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                    }
                    rows(ShortcutAction.allCases.filter { !$0.desktopOnly }, store: store)
                }
                Section("Desktop workspace") {
                    rows(ShortcutAction.allCases.filter(\.desktopOnly), store: store)
                }
            }
        }
        .navigationTitle("Keyboard shortcuts")
        .toolbarTitleDisplayMode(.inline)
    }

    private func rows(_ actions: [ShortcutAction], store: KeyboardShortcuts) -> some View {
        ForEach(actions) { action in
            NavigationLink {
                ShortcutEditor(action: action, store: store)
            } label: {
                LabeledContent(action.title) {
                    Text(verbatim: displayedChord(store, for: action))
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
            .accessibilityIdentifier("keyboard.action." + action.rawValue)
        }
    }
}

@MainActor private func displayedChord(_ store: KeyboardShortcuts, for action: ShortcutAction) -> String {
    guard let source = store.chord(for: action) else { return String(localized: "Unassigned") }
    if action == .settings && !store.customized(action) { return "⌃, / ⌘," }
    return source.replacingOccurrences(of: "[Control]+[Alt]+[Shift]+[Meta]+Escape", with: "Esc")
        .replacingOccurrences(of: "$mod+", with: "⌘").replacingOccurrences(of: "Meta+", with: "⌘")
        .replacingOccurrences(of: "Control+", with: "⌃").replacingOccurrences(of: "Alt+", with: "⌥")
        .replacingOccurrences(of: "[Shift]+", with: "(⇧)").replacingOccurrences(of: "Shift+", with: "⇧")
        .replacingOccurrences(of: "ArrowLeft", with: "←").replacingOccurrences(of: "ArrowRight", with: "→")
        .replacingOccurrences(of: "ArrowUp", with: "↑").replacingOccurrences(of: "ArrowDown", with: "↓")
}

private struct ShortcutEditor: View {
    let action: ShortcutAction
    let store: KeyboardShortcuts
    @Environment(\.dismiss) private var dismiss
    @State private var chord: String
    @State private var revision: UInt?
    @State private var problem: String?
    @State private var recording = false
    @FocusState private var recorderFocused: Bool

    init(action: ShortcutAction, store: KeyboardShortcuts) {
        self.action = action
        self.store = store
        _chord = State(initialValue: store.chord(for: action) ?? "")
        _revision = State(initialValue: store.overrides?.revision)
    }

    var body: some View {
        PaperForm {
            Section {
                LabeledContent("Current shortcut", value: displayedChord(store, for: action))
                HStack {
                    TextField("Shortcut", text: $chord, prompt: Text("Meta+Shift+F"))
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                        .accessibilityIdentifier("keyboard.chord")
                    if !chord.isEmpty {
                        Button("Clear shortcut", systemImage: "xmark.circle.fill") { chord = "" }
                            .labelStyle(.iconOnly).buttonStyle(.borderless)
                            .foregroundStyle(Theme.inkSecondary)
                            .accessibilityIdentifier("keyboard.clear")
                    }
                }
                if recording {
                    Text("Press a shortcut on your keyboard")
                        .focusable().focused($recorderFocused)
                        .onKeyPress(phases: .down) { press in
                            if press.key == .escape { recording = false; return .handled }
                            guard let recorded = Self.spelling(press) else { return .ignored }
                            chord = recorded
                            recording = false
                            return .handled
                        }
                        .onAppear { recorderFocused = true }
                } else {
                    Button("Record shortcut", systemImage: "keyboard") { recording = true }
                        .accessibilityIdentifier("keyboard.record")
                }
            } footer: {
                Text("Use Meta for Command, Alt for Option, Control or Shift. Separate keys with +.")
            }
            if let current = store.overrides?.revision, revision != current {
                Section {
                    Text("The shortcuts on the hub changed. Review the current shortcut before applying your edit.")
                    Button("Use current revision") { revision = current; problem = nil }
                        .accessibilityIdentifier("keyboard.review")
                }
            }
            Section {
                Button("Save shortcut") { save(.set(chord.trimmingCharacters(in: .whitespacesAndNewlines))) }
                    .disabled(chord.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                    .accessibilityIdentifier("keyboard.save")
                Button("Remove shortcut") { save(.unbind) }
                    .disabled(store.chord(for: action) == nil)
                    .accessibilityIdentifier("keyboard.unbind")
                Button("Restore default") { save(.reset) }
                    .disabled(!store.customized(action))
                    .accessibilityIdentifier("keyboard.reset")
            }
            .disabled(!store.canEdit || revision != store.overrides?.revision || recording)
            if let error = problem ?? store.problem ?? store.issue(for: action) {
                Text(verbatim: error).foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("keyboard.error")
            }
        }
        .navigationTitle(action.title)
        .toolbarTitleDisplayMode(.inline)
        .onChange(of: store.overrides?.revision) { _, value in
            if revision == nil { revision = value }
        }
    }

    private func save(_ edit: ShortcutEdit) {
        guard let revision else { return }
        problem = nil
        Task {
            do { try await store.save(edit, for: action, revision: revision); dismiss() }
            catch { problem = error.localizedDescription }
        }
    }

    private static func spelling(_ press: KeyPress) -> String? {
        let names: [KeyEquivalent: String] = [.upArrow: "ArrowUp", .downArrow: "ArrowDown",
            .leftArrow: "ArrowLeft", .rightArrow: "ArrowRight", .return: "Enter", .tab: "Tab", .space: "Space",
            .home: "Home", .end: "End", .pageUp: "PageUp", .pageDown: "PageDown", .delete: "Backspace", .deleteForward: "Delete"]
        let raw = String(press.key.character)
        let key = names[press.key] ?? (raw.count == 1 && raw.utf8.count == 1 ? raw.uppercased() : raw)
        let parts: [(EventModifiers, String)] = [(.control, "Control"), (.option, "Alt"), (.shift, "Shift"), (.command, "Meta")]
        let chord = (parts.compactMap { press.modifiers.contains($0.0) ? $0.1 : nil } + [key]).joined(separator: "+")
        return ShortcutPress(chord) == nil ? nil : chord
    }
}

struct KeyboardShortcutSheet: View {
    @Environment(\.dismiss) private var dismiss
    @Environment(AppModel.self) private var app
    var body: some View {
        NavigationStack {
            KeyboardSettings()
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button { dismiss() } label: { Label("Done", systemImage: "checkmark") }
                            .cancelShortcut(.closeShortcuts, in: app.hub?.keyboardShortcuts)
                    }
                }
        }
        .shortcutCommands([.closeShortcuts: { dismiss() }, .shortcuts: { dismiss() }])
    }
}
