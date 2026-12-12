import AppWire
import AppWireTypes
import Foundation
import Observation

/// IDs are the shared AppWire action IDs. Desktop-only commands participate
/// in conflict checks because the same override document is used by the web.
public enum ShortcutAction: String, CaseIterable, Identifiable, Sendable {
    case palette = "palette.open", sidebar = "rail.toggle", composer = "composer.focus", attention = "next-needs-you"
    case quote = "selection.quote", nextPane = "session.next", previousPane = "session.previous"
    case nextLive = "session.liveNext", previousLive = "session.livePrevious"
    case lineUp = "transcript.lineUp", lineDown = "transcript.lineDown"
    case pageUp = "transcript.pageUp", pageDown = "transcript.pageDown"
    case top = "transcript.scrollTop", bottom = "transcript.scrollBottom", find = "transcript.find"
    case settings, closeSettings = "settings.close", shortcuts = "cheatsheet.toggle", closeShortcuts = "cheatsheet.close"
    public var id: Self { self }

    public var title: String {
        switch self {
        case .palette: String(localized: "Command palette")
        case .sidebar: String(localized: "Toggle sidebar")
        case .composer: String(localized: "Focus message field")
        case .attention: String(localized: "Next session needing you")
        case .quote: String(localized: "Quote selected text")
        case .nextPane: String(localized: "Next session pane")
        case .previousPane: String(localized: "Previous session pane")
        case .nextLive: String(localized: "Next live session")
        case .previousLive: String(localized: "Previous live session")
        case .lineUp: String(localized: "Scroll up one line")
        case .lineDown: String(localized: "Scroll down one line")
        case .pageUp: String(localized: "Scroll up one page")
        case .pageDown: String(localized: "Scroll down one page")
        case .top: String(localized: "Top of conversation")
        case .bottom: String(localized: "Bottom of conversation")
        case .find: String(localized: "Find in conversation")
        case .settings: String(localized: "Open settings")
        case .closeSettings: String(localized: "Close settings")
        case .shortcuts: String(localized: "Show keyboard shortcuts")
        case .closeShortcuts: String(localized: "Close keyboard shortcuts")
        }
    }

    public var defaultChord: String {
        switch self {
        case .palette: "$mod+K"
        case .sidebar: "$mod+B"
        case .composer: "$mod+I"
        case .attention: "$mod+J"
        case .quote: "$mod+[Shift]+'"
        case .nextPane: "Alt+ArrowRight"
        case .previousPane: "Alt+ArrowLeft"
        case .nextLive: "Alt+Shift+ArrowRight"
        case .previousLive: "Alt+Shift+ArrowLeft"
        case .lineUp: "Alt+ArrowUp"
        case .lineDown: "Alt+ArrowDown"
        case .pageUp: "Alt+Shift+ArrowUp"
        case .pageDown: "Alt+Shift+ArrowDown"
        case .top: "Alt+Home"
        case .bottom: "Alt+End"
        case .find: "$mod+F"
        case .settings: "$mod+,"
        case .closeSettings, .closeShortcuts: "[Control]+[Alt]+[Shift]+[Meta]+Escape"
        case .shortcuts: "$mod+/"
        }
    }

    public var desktopOnly: Bool { self == .nextPane || self == .previousPane }
    public var allowsEditing: Bool {
        switch self {
        case .composer, .attention, .find, .settings, .quote, .shortcuts, .closeSettings, .closeShortcuts, .palette: true
        default: false
        }
    }

    var scope: String {
        switch self { case .closeSettings: "settings"; case .closeShortcuts: "cheatsheet"; default: "global" }
    }
}

public struct ShortcutPress: Hashable, Sendable {
    public struct Modifiers: OptionSet, Hashable, Sendable {
        public let rawValue: Int
        public init(rawValue: Int) { self.rawValue = rawValue }
        public static let control = Self(rawValue: 1), option = Self(rawValue: 2)
        public static let shift = Self(rawValue: 4), command = Self(rawValue: 8)
    }
    public let keys: [String]
    private let pattern: Bool
    public let modifiers: Modifiers
    public let optional: Modifiers

    public init?(_ source: String) {
        // A literal plus and a regex quantifier belong to the key, after the
        // zero or more modifier tokens.
        var tokens: [String] = [], rest = source[...]
        while let separator = rest.firstIndex(of: "+"), !rest.hasPrefix("("), separator != rest.startIndex {
            tokens.append(String(rest[..<separator]))
            rest = rest[rest.index(after: separator)...]
        }
        tokens.append(String(rest))
        guard let last = tokens.last, !last.isEmpty else { return nil }
        var required: Modifiers = [], optional: Modifiers = []
        for token in tokens.dropLast() {
            let soft = token.hasPrefix("[") && token.hasSuffix("]")
            let name = soft ? String(token.dropFirst().dropLast()) : token
            let modifier: Modifiers
            switch name.lowercased() {
            case "meta", "$mod": modifier = .command
            case "control": modifier = .control
            case "shift": modifier = .shift
            case "alt": modifier = .option
            default: return nil
            }
            if soft { optional.insert(modifier) } else { required.insert(modifier) }
        }
        pattern = last.hasPrefix("(") && last.hasSuffix(")")
        if pattern {
            let expression = "^(?:" + String(last.dropFirst().dropLast()) + ")$"
            guard let regex = try? NSRegularExpression(pattern: expression, options: .caseInsensitive) else { return nil }
            keys = Self.spellings.compactMap { native, spellings in
                spellings.contains { spelling in
                    regex.firstMatch(in: spelling, range: NSRange(spelling.startIndex..., in: spelling)) != nil
                } ? native : nil
            }.sorted()
        } else {
            let normalized = last.lowercased()
            let supported = Self.spellings.compactMap { native, spellings in
                spellings.contains { $0.caseInsensitiveCompare(last) == .orderedSame } ? native : nil
            }.sorted()
            keys = supported.isEmpty && last.count == 1 ? [normalized] : supported
        }
        guard !keys.isEmpty else { return nil }
        modifiers = required
        self.optional = optional.subtracting(required)
    }

    public func matches(_ key: String, modifiers actual: Modifiers) -> Bool {
        keys.contains(key) && actual.isSuperset(of: modifiers) && modifiers.union(optional).isSuperset(of: actual)
    }

    func overlaps(_ other: Self) -> Bool {
        let sameKey = (pattern && other.pattern) || keys.contains(where: other.keys.contains)
        return sameKey && modifiers.union(optional).isSuperset(of: other.modifiers)
            && other.modifiers.union(other.optional).isSuperset(of: modifiers)
    }

    var reserved: Bool {
        keys.contains(where: isReserved)
    }

    private func isReserved(_ key: String) -> Bool {
        if key == "F11" && modifiers.isEmpty { return true }
        let common = ["w", "n", "t", "1", "2", "3", "4", "5", "6", "7", "8", "9"]
        if modifiers == .control { return common.contains(key) || key == "Tab" }
        if modifiers == [.control, .shift] { return key == "Tab" }
        if modifiers == .command { return common.contains(key) || key == "q" }
        return modifiers == [.command, .shift] && ["n", "t"].contains(key)
    }

    /// Each deliverable key and its KeyboardEvent.key/code spellings. Numpad
    /// events can be bound independently via UIKit's numericPad modifier.
    private static let spellings: [String: [String]] = {
        var result: [String: [String]] = [:]
        for scalar in UInt8(33)...126 {
            let key = String(UnicodeScalar(scalar)).lowercased()
            result[key] = [key]
        }
        for letter in "abcdefghijklmnopqrstuvwxyz" {
            result[String(letter)]?.append("Key" + String(letter).uppercased())
        }
        for digit in 0...9 { result[String(digit)]?.append("Digit\(digit)") }
        for (key, code) in ["/": "Slash", "'": "Quote", ",": "Comma", ".": "Period", ";": "Semicolon",
                            "`": "Backquote", "-": "Minus", "=": "Equal", "[": "BracketLeft", "]": "BracketRight", "\\": "Backslash"] {
            result[key]?.append(code)
        }
        for key in ["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End", "PageUp", "PageDown", "Enter",
                    "Escape", "Space", "Tab", "Backspace", "Delete"] + (1...12).map({ "F\($0)" }) { result[key] = [key] }
        for (code, key) in numpadKeys { result[code] = [code, key] }
        return result
    }()

    public static let numpadKeys = Dictionary(uniqueKeysWithValues:
        (0...9).map { ("Numpad\($0)", String($0)) } +
        [("NumpadDecimal", "."), ("NumpadAdd", "+"), ("NumpadSubtract", "-"), ("NumpadMultiply", "*"),
         ("NumpadDivide", "/"), ("NumpadEnter", "Enter")])
}

public enum ShortcutEdit: Sendable { case set(String), unbind, reset }

public enum ShortcutError: LocalizedError {
    case unavailable, revision, unknownChord, reserved, conflict(ShortcutAction)
    public var errorDescription: String? {
        switch self {
        case .unavailable: String(localized: "Reconnect to the hub to save shortcuts.")
        case .revision: String(localized: "Shortcuts changed on the hub. Review the current shortcut and save again.")
        case .unknownChord: String(localized: "Enter a key with modifiers, such as Meta+Shift+F.")
        case .reserved: String(localized: "The system reserves that shortcut.")
        case .conflict(let other): String(localized: "That shortcut already runs \(other.title).")
        }
    }
}

/// The executable projection is separate from the verbatim revision that
/// must go back to the hub. A bad incoming rule cannot steal another action.
private struct ShortcutBindings {
    typealias Sequence = [ShortcutPress]
    var actions: [ShortcutAction: [Sequence]] = [:]
    var problems: [ShortcutAction: ShortcutError] = [:]

    init(_ rules: [KeybindingsRule], characterKeys: Bool) {
        var defaults: [ShortcutAction: [Sequence]] = [:]
        for action in ShortcutAction.allCases {
            let text = action.defaultChord
            let legacy = [ShortcutAction.palette, .sidebar, .composer, .attention, .quote].contains(action)
            let spellings = text.contains("$mod")
                ? [text.replacingOccurrences(of: "$mod", with: legacy ? "Meta+[Control]" : "Meta"),
                   text.replacingOccurrences(of: "$mod", with: legacy ? "Control+[Meta]" : "Control")]
                : [text]
            defaults[action] = spellings.compactMap(Self.parse)
        }
        if characterKeys, let question = Self.parse("[Shift]+?") { defaults[.shortcuts, default: []].append(question) }
        actions = defaults
        var candidates: [ShortcutAction: Int] = [:]
        for (index, rule) in rules.enumerated() {
            guard let action = ShortcutAction(rawValue: rule.action) else { continue }
            if let chord = rule.chord {
                guard let sequence = Self.parse(chord) else { problems[action] = .unknownChord; continue }
                guard sequence.count != 1 || !sequence[0].reserved else { problems[action] = .reserved; continue }
                actions[action] = [sequence]
            } else {
                actions[action] = []
            }
            problems.removeValue(forKey: action)
            candidates[action] = index
        }
        // Restore a conflicting override's defaults and check again, since
        // that restoration can expose another collision. Defaults win over
        // overrides and the first of two conflicting valid rules wins.
        while let (first, second) = Self.collision(actions) {
            let a = candidates[first], b = candidates[second]
            guard a != nil || b != nil else { break }
            let loser = (a ?? -1) > (b ?? -1) ? first : second
            candidates.removeValue(forKey: loser)
            actions[loser] = defaults[loser]
            problems[loser] = .conflict(loser == first ? second : first)
        }
    }

    static func parse(_ chord: String) -> Sequence? {
        let tokens = chord.split(separator: " ")
        let sequence = tokens.compactMap { ShortcutPress(String($0)) }
        return sequence.count == tokens.count && !sequence.isEmpty ? sequence : nil
    }

    private static func collision(_ actions: [ShortcutAction: [Sequence]]) -> (ShortcutAction, ShortcutAction)? {
        var claimed: [(ShortcutAction, Sequence)] = []
        for action in ShortcutAction.allCases {
            for sequence in actions[action] ?? [] {
                if let earlier = claimed.first(where: { other, keys in
                    other != action && action.scope == other.scope
                        && zip(sequence, keys).allSatisfy { $0.overlaps($1) }
                }) { return (earlier.0, action) }
                claimed.append((action, sequence))
            }
        }
        return nil
    }
}

@MainActor @Observable
public final class KeyboardShortcuts {
    private let session: HubSession
    private let settings: AppSettings
    public private(set) var overrides: KeybindingsOverrides?
    public private(set) var saving = false
    public private(set) var problem: String?
    private var generation: Int?
    private var lastSeenGeneration: Int?
    @ObservationIgnored private var detach: (() -> Void)?
    @ObservationIgnored private var reading: Task<Void, Never>?
    @ObservationIgnored private var cached: (rules: [KeybindingsRule], characterKeys: Bool, value: ShortcutBindings)?

    init(session: HubSession, settings: AppSettings) { self.session = session; self.settings = settings }

    public var canEdit: Bool {
        guard case .ready = session.connectionState, session.features.keybindingsSettings else { return false }
        return generation == session.generation && overrides?.version == 1 && overrides?.loadError.isEmpty == true && !saving
    }

    func start() {
        detach = session.listen { [weak self] event in
            guard let self else { return }
            switch event {
            case .connected:
                generation = nil
                if !session.features.keybindingsSettings { overrides = nil; problem = nil }
                reload()
            case .missed: generation = nil; reload()
            case .notification(let notice):
                if let value = try? notice.params(as: .evenerSettingsKeybindingsChanged) { accept(value, at: session.generation) }
            }
        }
        if case .ready = session.connectionState { reload() }
    }

    func close() { detach?(); detach = nil; reading?.cancel(); generation = nil }

    public func reload() {
        reading?.cancel()
        guard session.features.keybindingsSettings, case .ready = session.connectionState else { return }
        let epoch = session.generation
        reading = Task { [weak self, session] in
            guard let self else { return }
            do {
                try await session.call(.evenerSettingsKeybindingsGet, NoParams()) { value in
                    if !Task.isCancelled { self.accept(value, at: epoch) }
                }
            } catch {
                if !Task.isCancelled && session.generation == epoch { self.problem = error.localizedDescription }
            }
        }
    }

    private func accept(_ value: KeybindingsOverrides, at epoch: Int) {
        guard detach != nil, session.generation == epoch, case .ready = session.connectionState else { return }
        if let overrides, lastSeenGeneration == epoch, overrides.revision > value.revision { return }
        guard value.version == 1 else {
            problem = String(localized: "Update Evener to edit this version of the shortcut settings.")
            generation = nil
            return
        }
        overrides = value
        generation = epoch
        lastSeenGeneration = epoch
        problem = value.loadError.isEmpty ? nil : value.loadError
    }

    public func customized(_ action: ShortcutAction) -> Bool { overrides?.rules.contains { $0.action == action.rawValue } == true }

    public func chord(for action: ShortcutAction) -> String? {
        if let rule = overrides?.rules.last(where: { $0.action == action.rawValue }) { return rule.chord }
        return action.defaultChord
    }

    private var bindings: ShortcutBindings {
        let rules = overrides?.rules ?? []
        let characters = settings.characterKeyShortcuts
        if let cached, cached.rules == rules, cached.characterKeys == characters { return cached.value }
        let value = ShortcutBindings(rules, characterKeys: characters)
        cached = (rules, characters, value)
        return value
    }
    public func sequences(for action: ShortcutAction) -> [[ShortcutPress]] { bindings.actions[action] ?? [] }
    public func issue(for action: ShortcutAction) -> String? { bindings.problems[action]?.errorDescription }

    /// The hub replaces its entire revision. Edit just this action’s entries
    /// against the snapshot the person saw, preserving even unknown rules.
    public func save(_ edit: ShortcutEdit, for action: ShortcutAction, revision: UInt) async throws {
        guard canEdit, let base = overrides else { throw ShortcutError.unavailable }
        guard base.revision == revision else { throw ShortcutError.revision }
        var rules = base.rules.filter { $0.action != action.rawValue }
        switch edit {
        case .reset: break
        case .unbind: rules.append(KeybindingsRule(action: action.rawValue))
        case .set(let chord):
            rules.append(KeybindingsRule(action: action.rawValue, chord: chord))
        }
        let proposed = ShortcutBindings(rules, characterKeys: settings.characterKeyShortcuts)
        if let issue = proposed.problems[action] { throw issue }
        if let displaced = proposed.problems.keys.first(where: { bindings.problems[$0] == nil }) {
            throw ShortcutError.conflict(displaced)
        }
        let epoch = session.generation
        saving = true
        defer { saving = false }
        do {
            try await session.call(.evenerSettingsKeybindingsPatch,
                KeybindingsPatchParams(expectedRevision: revision, config: KeybindingsConfig(version: 1, rules: rules))
            ) { value in self.accept(value, at: epoch) }
        } catch let error as WireCallError {
            if error.evenerErrorInfo == ErrorInfo.conflict.rawValue,
               let data = try? error.data?.decode(KeybindingsConflictData.self) {
                accept(data.current, at: epoch)
                throw ShortcutError.revision
            }
            if error.evenerErrorInfo == ErrorInfo.keybindingsPostRename.rawValue,
               let data = try? error.data?.decode(KeybindingsPostRenameData.self) {
                accept(data.applied, at: epoch)
                problem = error.message
                return
            }
            throw error
        } catch {
            if generation == epoch { generation = nil; reload() }
            throw error
        }
        guard session.generation == epoch, detach != nil else { throw ShortcutError.unavailable }
    }
}
