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
        let skills = selections.compactMap { if case .skill(let name) = $0 { name } else { nil as String? } }
        let commands = selections.compactMap { if case .command(let name) = $0 { name } else { nil as String? } }
        return ComposerInput.build(text: "", skillNames: skills, commandNames: commands)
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
