import EvenerCore
import SwiftUI
import UIKit

extension View {
    /// Native command equivalents belong to the visible screen. A key that
    /// has no command there remains available to iOS and its text editors.
    func shortcutCommands(_ actions: [ShortcutAction: () -> Void]) -> some View {
        background { ShortcutCommands(actions: actions) }
    }

    /// Let SwiftUI's actual toolbar button own the standard sheet cancel
    /// action when the shared binding includes an unmodified Escape.
    func cancelShortcut(_ action: ShortcutAction, in store: KeyboardShortcuts?) -> some View {
        let enabled = store?.sequences(for: action).contains { sequence in
            sequence.count == 1 && sequence[0].matches("Escape", modifiers: [])
        } == true
        return keyboardShortcut(enabled ? .cancelAction : nil)
    }
}

extension EnvironmentValues {
    @Entry var editingShortcutField = false
    @Entry var shortcutPresentationActive = true
    @Entry var shortcutMarkedText = ShortcutComposition()
}

struct ShortcutComposition: Equatable {
    fileprivate final class Input { weak var view: UIView? }
    fileprivate var input: Input?
    fileprivate var marked = false

    @MainActor func callAsFunction() -> Bool { marked || (input?.view as? any UITextInput)?.markedTextRange != nil }
    static func == (lhs: Self, rhs: Self) -> Bool { lhs.input === rhs.input && lhs.marked == rhs.marked }
}

struct ShortcutEditingFocus: ViewModifier {
    @State private var input: ObjectIdentifier?
    @State private var composing = false
    @State private var active = ShortcutComposition.Input()

    func body(content: Content) -> some View {
        content
            .environment(\.editingShortcutField, input != nil)
            .environment(\.shortcutMarkedText, ShortcutComposition(input: active, marked: composing))
            .onReceive(NotificationCenter.default.publisher(for: UITextField.textDidBeginEditingNotification)) { began($0) }
            .onReceive(NotificationCenter.default.publisher(for: UITextView.textDidBeginEditingNotification)) { began($0) }
            .onReceive(NotificationCenter.default.publisher(for: UITextField.textDidEndEditingNotification)) { ended($0) }
            .onReceive(NotificationCenter.default.publisher(for: UITextView.textDidEndEditingNotification)) { ended($0) }
            .onReceive(NotificationCenter.default.publisher(for: UITextField.textDidChangeNotification)) { changed($0) }
            .onReceive(NotificationCenter.default.publisher(for: UITextView.textDidChangeNotification)) { changed($0) }
    }

    private func began(_ notification: Notification) {
        if let view = notification.object as? UIView {
            active.view = view
            input = ObjectIdentifier(view)
            changed(notification)
        }
    }

    private func ended(_ notification: Notification) {
        if let view = notification.object as? UIView, input == ObjectIdentifier(view) {
            active.view = nil
            input = nil
            composing = false
        }
    }

    private func changed(_ notification: Notification) {
        if let view = notification.object as? UIView, view === active.view {
            composing = (view as? any UITextInput)?.markedTextRange != nil
        }
    }
}

private struct ShortcutCommands: View {
    let actions: [ShortcutAction: () -> Void]
    @Environment(AppModel.self) private var app
    @Environment(\.editingShortcutField) private var editing
    @Environment(\.shortcutPresentationActive) private var presentationActive
    @Environment(\.shortcutMarkedText) private var hasMarkedText
    @State private var prefix: [Stroke] = []
    private struct Choice {
        let action: ShortcutAction
        let last: Bool
    }

    var body: some View {
        let commands = choices()
        CommandRegistration(titles: commands.compactMapValues { $0.first?.action.title }) { stroke in
            guard !hasMarkedText(), let choices = commands[stroke] else { prefix = []; return }
            if let finished = choices.first(where: \.last) {
                prefix = []
                actions[finished.action]?()
            } else {
                prefix.append(stroke)
            }
        }
        .frame(width: 0, height: 0)
        .accessibilityHidden(true)
        .allowsHitTesting(false)
        .task(id: prefix) {
            guard !prefix.isEmpty else { return }
            do { try await Task.sleep(for: .seconds(1)); prefix = [] } catch {}
        }
    }

    private func choices() -> [Stroke: [Choice]] {
        guard presentationActive, let store = app.hub?.keyboardShortcuts else { return [:] }
        var result: [Stroke: [Choice]] = [:]
        for action in ShortcutAction.allCases where actions[action] != nil && (!editing || action.allowsEditing) {
            for sequence in store.sequences(for: action) where sequence.count > prefix.count {
                guard zip(sequence, prefix).allSatisfy({ $0.matches($1.key, modifiers: $1.modifiers) }) else { continue }
                let next = sequence[prefix.count]
                for key in next.keys {
                    if editing, action == .shortcuts, !store.customized(action), key == "?" { continue }
                    for raw in 0..<16 {
                        let modifiers = ShortcutPress.Modifiers(rawValue: raw)
                        if next.matches(key, modifiers: modifiers) {
                            result[Stroke(key: key, modifiers: modifiers), default: []]
                                .append(Choice(action: action, last: sequence.count == prefix.count + 1))
                        }
                    }
                }
            }
        }
        return result
    }
}

private struct Stroke: Hashable {
    let key: String
    let modifiers: ShortcutPress.Modifiers
}

/// Register on the containing presentation's responder chain. In particular,
/// a UIKit text input can own first responder while Find or the palette runs.
private struct CommandRegistration: UIViewRepresentable {
    @Environment(\.shortcutMarkedText) private var hasMarkedText
    let titles: [Stroke: String]
    let perform: (Stroke) -> Void

    init(titles: [Stroke: String], perform: @escaping (Stroke) -> Void) { self.titles = titles; self.perform = perform }

    func makeUIView(context: Context) -> CommandAnchor { CommandAnchor() }

    func updateUIView(_ view: CommandAnchor, context: Context) {
        view.perform = perform
        // Leave Return and the other keys in the text system's hands for the
        // entire marked passage, including the keystroke accepting a candidate.
        view.setTitles(hasMarkedText() ? [:] : titles)
    }

    static func dismantleUIView(_ view: CommandAnchor, coordinator: ()) { view.unregister() }
}

private final class CommandAnchor: UIView {
    private static let anchors = NSMapTable<NSString, CommandAnchor>.strongToWeakObjects()
    private let identifier = UUID().uuidString
    private weak var owner: UIViewController?
    private var titles: [Stroke: String] = [:]
    private var commands: [UIKeyCommand] = []
    var perform: ((Stroke) -> Void)?

    override var canBecomeFirstResponder: Bool { true }

    override init(frame: CGRect) {
        super.init(frame: frame)
        NotificationCenter.default.addObserver(self, selector: #selector(windowBecameKey(_:)),
            name: UIWindow.didBecomeKeyNotification, object: nil)
    }

    required init?(coder: NSCoder) { nil }

    @objc private func windowBecameKey(_ note: Notification) {
        if note.object as? UIWindow === window { takeUnclaimedFocus() }
    }

    override func didMoveToWindow() {
        super.didMoveToWindow()
        register()
        takeUnclaimedFocus()
    }

    func setTitles(_ titles: [Stroke: String]) {
        guard titles != self.titles else { return }
        unregister()
        self.titles = titles
        register()
        takeUnclaimedFocus()
    }

    /// A newly shown Board can have no first responder. Give its presentation
    /// a command target while leaving every existing control's focus intact.
    private func takeUnclaimedFocus() {
        guard !titles.isEmpty, window != nil else { return }
        Task { @MainActor [weak self] in
            guard let self, let window, window.isKeyWindow, let owner, owner.presentedViewController == nil,
                  let visible = owner.viewIfLoaded, !visible.containsFirstResponder else { return }
            becomeFirstResponder()
        }
    }

    private func register() {
        var responder = next
        while let current = responder, !(current is UIViewController) { responder = current.next }
        var controller = window == nil ? nil : responder as? UIViewController
        // Navigation and split-view siblings share this presentation. A sheet
        // is its own presentation; never cross back into its presenting owner.
        while let parent = controller?.parent { controller = parent }
        guard owner !== controller else { return }
        unregister()
        guard let controller else { return }
        owner = controller
        Self.anchors.setObject(self, forKey: identifier as NSString)
        for (stroke, title) in titles {
            let pad = ShortcutPress.numpadKeys[stroke.key]
            guard let input = UIKeyCommand.evenerInput(pad ?? stroke.key) else { continue }
            var flags = UIKeyModifierFlags(stroke.modifiers)
            if pad != nil { flags.insert(.numericPad) }
            let command = UIKeyCommand(title: title, action: #selector(UIViewController.evenerPerformShortcut(_:)),
                input: input, modifierFlags: flags,
                propertyList: [identifier, stroke.key, String(stroke.modifiers.rawValue)])
            command.wantsPriorityOverSystemBehavior = true
            command.allowsAutomaticLocalization = false
            command.allowsAutomaticMirroring = false
            controller.addKeyCommand(command)
            commands.append(command)
        }
        UIMenuSystem.main.setNeedsRebuild()
    }

    func unregister() {
        let hadCommands = !commands.isEmpty
        if let owner { commands.forEach { owner.removeKeyCommand($0) } }
        commands = []
        owner = nil
        Self.anchors.removeObject(forKey: identifier as NSString)
        if hadCommands { UIMenuSystem.main.setNeedsRebuild() }
    }

    static func perform(_ command: UIKeyCommand) {
        guard let parts = command.propertyList as? [String], parts.count == 3, let modifiers = Int(parts[2]),
              let anchor = anchors.object(forKey: parts[0] as NSString), anchor.window != nil,
              let owner = anchor.owner, owner.presentedViewController == nil else { return }
        anchor.perform?(Stroke(key: parts[1], modifiers: .init(rawValue: modifiers)))
    }

    static var foregroundCommands: [UIKeyCommand] {
        anchors.objectEnumerator()?.allObjects.compactMap { $0 as? CommandAnchor }.flatMap { anchor in
            guard anchor.window?.isKeyWindow == true, let owner = anchor.owner,
                  owner.presentedViewController == nil else { return [UIKeyCommand]() }
            return anchor.commands
        } ?? []
    }
}

private extension UIView {
    var containsFirstResponder: Bool { isFirstResponder || subviews.contains(where: \.containsFirstResponder) }
}

private extension UIViewController {
    @objc func evenerPerformShortcut(_ command: UIKeyCommand) { CommandAnchor.perform(command) }
}

/// The application is the final responder when the Board has no text field
/// or focused control. Expose only commands from the visible presentation.
public final class KeyboardCommandDelegate: UIResponder, UIApplicationDelegate {
    public override var keyCommands: [UIKeyCommand]? { CommandAnchor.foregroundCommands }
    public override func buildMenu(with builder: any UIMenuBuilder) {
        super.buildMenu(with: builder)
        guard builder.system == .main else { return }
        // The menu describes each action once. Alternate platform spellings
        // and optional modifiers still work through the responder chain.
        let ordered = CommandAnchor.foregroundCommands.sorted { a, b in
            if a.title != b.title { return a.title.localizedStandardCompare(b.title) == .orderedAscending }
            let aCount = a.modifierFlags.rawValue.nonzeroBitCount
            let bCount = b.modifierFlags.rawValue.nonzeroBitCount
            if aCount != bCount { return aCount < bCount }
            return a.modifierFlags.contains(.command) && !b.modifierFlags.contains(.command)
        }
        var seen = Set<String>()
        let commands = ordered.filter { seen.insert($0.title).inserted }
        if !commands.isEmpty {
            // UIKit's stock preferences command opens Settings.app. Evener's
            // own Settings action uses the hub's current assignment instead.
            builder.remove(menu: .preferences)
            builder.insertSibling(UIMenu(title: "Evener", children: commands), afterMenu: .edit)
        }
    }
    @objc private func evenerPerformShortcut(_ command: UIKeyCommand) { CommandAnchor.perform(command) }
}

private extension UIKeyModifierFlags {
    init(_ modifiers: ShortcutPress.Modifiers) {
        self = []
        if modifiers.contains(.command) { insert(.command) }
        if modifiers.contains(.option) { insert(.alternate) }
        if modifiers.contains(.shift) { insert(.shift) }
        if modifiers.contains(.control) { insert(.control) }
    }
}

private extension UIKeyCommand {
    static func evenerInput(_ shortcut: String) -> String? {
        switch shortcut {
        case "ArrowUp": return inputUpArrow
        case "ArrowDown": return inputDownArrow
        case "ArrowLeft": return inputLeftArrow
        case "ArrowRight": return inputRightArrow
        case "Escape": return inputEscape
        case "Enter": return "\r"
        case "Space": return " "
        case "Tab": return "\t"
        case "Home": return inputHome
        case "End": return inputEnd
        case "PageUp": return inputPageUp
        case "PageDown": return inputPageDown
        case "Backspace": return inputDelete
        case "Delete": return "\u{7f}"
        default:
            if shortcut.first == "F", let number = Int(shortcut.dropFirst()) {
                let functionKeys = [f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12]
                return (1...functionKeys.count).contains(number) ? functionKeys[number - 1] : nil
            }
            return shortcut.count == 1 ? shortcut : nil
        }
    }
}
