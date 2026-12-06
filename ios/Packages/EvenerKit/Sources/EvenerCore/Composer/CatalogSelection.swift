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

    init?(_ mention: InputMention) {
        switch mention.kind {
        case "skill": self = .skill(mention.name)
        case "command": self = .command(mention.name)
        default: return nil
        }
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

extension InputMention {
    /// A pill names one occurrence of its exact literal in UTF-16, the
    /// coordinate space used by UIKit and AppWire.
    public func range(in text: String) -> Range<String.Index>? {
        let literal = "/" + name
        guard offset >= 0, !name.isEmpty,
              let range = Range(NSRange(location: offset, length: literal.utf16.count), in: text),
              text[range] == literal else { return nil }
        if range.lowerBound != text.startIndex, Self.continuesName(text[text.index(before: range.lowerBound)]) { return nil }
        if range.upperBound != text.endIndex, Self.continuesName(text[range.upperBound]) {
            let next = text.index(after: range.upperBound)
            guard ".:".contains(text[range.upperBound]),
                  next == text.endIndex || !Self.continuesName(text[next]) else { return nil }
        }
        return range
    }

    private static func continuesName(_ character: Character) -> Bool {
        character.isLetter || character.isNumber || "_./:-".contains(character)
    }

    func shifted(by delta: Int) -> Self {
        var shifted = self
        shifted.offset += delta
        return shifted
    }
}
