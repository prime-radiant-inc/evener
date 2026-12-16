import AppWireTypes
import Foundation

public enum HousekeepingAction: CaseIterable, Hashable, Sendable {
    case updateNote, clearNote, readNotes, addLink, removeLink, updateGoal, completeGoal, blockGoal, unchangedGoal
    case compact, clearCompactionNote, listModels, listMoreModels, checkRecords, report

    init?(_ item: ItemModel, args: [String: JSONValue]) {
        switch item.toolName {
        case "notes_agent_set":
            let stored = item.raw?["agentNote"]?.stringValue ?? args.string("content") ?? args.string("note")
            self = item.error == nil && !hasItemFailure(item) && stored?.trimmed == "" ? .clearNote : .updateNote
        case "notes_read": self = .readNotes
        case "urls_add": self = .addLink
        case "urls_remove": self = .removeLink
        case "update_goal":
            if let output = item.output, output.hasPrefix("No goal is active") || output.hasPrefix("The goal for this session is already terminal") {
                self = .unchangedGoal
                return
            }
            switch args.string("status") {
            case "complete": self = .completeGoal
            case "blocked": self = .blockGoal
            default: self = .updateGoal
            }
        case "compact_context":
            if let output = item.output?.trimmed.nonEmpty {
                self = output.hasPrefix("Note cleared. No compaction requested.") ? .clearCompactionNote : .compact
            } else {
                func emptyArgument(_ key: String) -> Bool { args[key] == nil || args[key] == .null || args.string(key) == "" }
                let clear = item.argumentsJSON != nil && item.error == nil && emptyArgument("note_to_self")
                    && emptyArgument("compaction_instructions") && (args["reload_skills"] == nil || args["reload_skills"] == .null)
                self = clear ? .clearCompactionNote : .compact
            }
        case "model_list": self = args.string("cursor")?.nonEmpty == nil ? .listModels : .listMoreModels
        case "doctor_evener": self = .checkRecords
        case "communicate": self = .report
        default: return nil
        }
    }

    func target(_ args: [String: JSONValue]) -> String? {
        switch self {
        case .addLink: args.string("label")?.trimmed.nonEmpty ?? args.string("url")?.trimmed.nonEmpty
        case .checkRecords: args.string("selector")?.trimmed.nonEmpty
        default: nil
        }
    }
}
