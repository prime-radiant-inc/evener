import Foundation

// The glyph each kind of work wears in the transcript, as SF Symbol names.
// The phone draws one beside a call's words, the way the hub's web transcript
// leads each tool row with its own icon: the shape says what kind of errand
// the line is before its words are read.
//
// The names live beside the families they describe, so a test can hold every
// one of them to the platform's own symbol catalog: a name the system does
// not know draws nothing at all.

public extension ToolFamily {
    /// One glyph per kind of work. Families that mean the same work share one.
    var symbol: String {
        switch self {
        case .read: "doc.text"
        case .edit: "pencil"
        case .search: "magnifyingglass"
        case .fetch, .webSearch: "globe"
        case .shell: "terminal"
        case .skill: "book"
        case .tasks: "checklist"
        case .transcript, .sessions: "text.page"
        case .worktree: "arrow.triangle.branch"
        case .ask: "questionmark.bubble"
        case .jobs: "waveform.path.ecg"
        case .memory: "brain"
        case .message: "paperplane"
        case .mcp: "puzzlepiece.extension"
        case .tool: "wrench.and.screwdriver"
        }
    }
}

public extension HousekeepingAction {
    /// The agent's own bookkeeping, one glyph per action.
    var symbol: String {
        switch self {
        case .updateNote: "square.and.pencil"
        case .clearNote, .clearCompactionNote: "eraser"
        case .readNotes: "note.text"
        case .addLink, .removeLink: "link"
        case .updateGoal, .unchangedGoal: "target"
        case .completeGoal: "checkmark.circle"
        case .blockGoal: "hand.raised"
        case .compact: "rectangle.compress.vertical"
        case .listModels, .listMoreModels: "list.bullet"
        case .checkRecords: "doc.text.magnifyingglass"
        case .report: "arrow.up.message"
        }
    }
}

public extension Activity {
    /// The glyph the call's row leads with: its family's, except where the
    /// call's own kind says more - a delegate starts an agent, a watch is an
    /// eye on one, housekeeping is the agent's own bookkeeping, and a folder
    /// listing is the folder it read rather than a search.
    var symbol: String {
        guard family != .unknown else { return "circle.dashed" }
        switch summary {
        case .delegate: return "sparkles"
        case .jobWatch: return "eye"
        case .listDir: return "folder"
        case .housekeeping(let action, _): return action.symbol
        default: return toolFamily(toolName ?? "").symbol
        }
    }
}
