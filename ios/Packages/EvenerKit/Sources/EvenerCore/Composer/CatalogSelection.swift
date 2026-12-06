import AppWireTypes
import Foundation

public enum CatalogSelection: Codable, Hashable, Sendable {
    case skill(String)
    case command(String)

    public var name: String {
        switch self {
        case .skill(let name), .command(let name): name
        }
    }

    /// Exact slash references in text order. A catalog selection activates
    /// once, even when the draft repeats its visible reference.
    public static func references(in text: String, selections: [Self]) -> [(selection: Self, range: Range<String.Index>)] {
        let candidates = selections.sorted { $0.name.count > $1.name.count }
        guard !candidates.isEmpty else { return [] }
        return text.indices.compactMap { start in
            guard text[start] == "/", start == text.startIndex || !continuesReference(text[text.index(before: start)]) else { return nil }
            let nameStart = text.index(after: start)
            for candidate in candidates where !candidate.name.isEmpty && text[nameStart...].hasPrefix(candidate.name) {
                let end = text.index(nameStart, offsetBy: candidate.name.count)
                if end == text.endIndex || !continuesReference(text[end]) {
                    return (candidate, start..<end)
                }
                let following = text.index(after: end)
                if ".:".contains(text[end]), following == text.endIndex || !continuesReference(text[following]) {
                    return (candidate, start..<end)
                }
            }
            return nil
        }
    }

    private static func continuesReference(_ character: Character) -> Bool {
        character.isLetter || character.isNumber || "_./:-".contains(character)
    }

    var mentionKind: String {
        switch self {
        case .skill: "skill"
        case .command: "command"
        }
    }

    public static func offered(skills: [EvenerSkillInfo], commands: [CommandDescriptor]) -> [Self] {
        var offered = skills.filter { $0.available && $0.userInvocable }.map { Self.skill($0.name) }
        offered += commands.map { command in
            let qualified = command.source == "plugin" && !command.pluginName.isEmpty
            return .command(qualified ? command.pluginName + ":" + command.name : command.name)
        }
        var seen: Set<Self> = []
        return offered.filter { !$0.name.isEmpty && seen.insert($0).inserted }
    }

    static func inputs(_ selections: [Self]) -> [InputItem] {
        ComposerInput.build(text: "", catalog: selections)
    }

    static func from(_ item: InputItem) -> Self? {
        switch item.type {
        case InputItemTypeValue.skill: .skill(item.name)
        case InputItemTypeValue.command: .command(item.name)
        default: nil
        }
    }

    func supported(by capabilities: ThreadCapabilities) -> Bool {
        switch self {
        case .skill: capabilities.skillInput
        case .command: capabilities.commandInput
        }
    }
}
