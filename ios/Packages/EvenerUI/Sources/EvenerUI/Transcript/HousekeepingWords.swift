import EvenerCore
import Foundation

extension HousekeepingAction {
    var words: (settled: LocalizedStringResource, running: LocalizedStringResource) {
        switch self {
        case .updateNote: ("Updated its note", "updating its note")
        case .clearNote: ("Cleared its note", "clearing its note")
        case .readNotes: ("Read session notes", "reading session notes")
        case .addLink: ("Added a link", "adding a link")
        case .removeLink: ("Removed a link", "removing a link")
        case .updateGoal: ("Updated the goal", "updating the goal")
        case .completeGoal: ("Marked the goal complete", "marking the goal complete")
        case .blockGoal: ("Marked the goal blocked", "marking the goal blocked")
        case .unchangedGoal: ("Left the goal unchanged", "checking the goal")
        case .compact: ("Requested compaction", "requesting compaction")
        case .clearCompactionNote: ("Cleared its compaction note", "clearing its compaction note")
        case .listModels: ("Listed models", "listing models")
        case .listMoreModels: ("Listed more models", "listing more models")
        case .checkRecords: ("Checked Evener’s records", "checking Evener’s records")
        case .report: ("Reported to its parent", "reporting to its parent")
        }
    }

    var symbol: String {
        switch self {
        case .updateNote, .clearNote, .readNotes: "note.text"
        case .addLink, .removeLink: "link"
        case .updateGoal, .completeGoal, .blockGoal, .unchangedGoal: "flag"
        case .compact, .clearCompactionNote: "text.badge.minus"
        case .listModels, .listMoreModels: "list.bullet"
        case .checkRecords: "stethoscope"
        case .report: "arrowshape.turn.up.left"
        }
    }
}
