import EvenerCore
import EvenerDesign
import SwiftUI

// The words for a session's state, in one place, so the Board, the banner
// and a conversation say the same thing. Idle and shut-down sessions carry
// no state word; a waiting rest carries one, so it reads apart from a dead
// idle.

extension BoardState {
    /// The state word, or nil for a state that is shown without one.
    var word: Text? {
        switch self {
        case .failed: Text("Failed", comment: "State word: the session's last turn failed.")
        case .question: Text("Question", comment: "State word: the session waits on a question.")
        case .awaitingAnswer: Text("Waiting for you", comment: "The agent awaits a free-form reply.")
        case .approval: Text("Approval", comment: "State word: the session waits on an approval.")
        case .warning: Text("Warning", comment: "State word: the session raised a warning.")
        case .restartNeeded: Text("Restart needed", comment: "State word: the session must be restarted.")
        case .working: Text("Working", comment: "State word: the agent is working.")
        case .waiting: Text("Waiting", comment: "State word: the session rests while something it owns will wake it.")
        case .idle, .shutDown: nil
        }
    }

    /// The signal a state shows in; nil for a state with no color.
    var signal: Signal? {
        switch self {
        case .failed: .failed
        case .question, .approval, .awaitingAnswer, .warning, .restartNeeded: .needsYou
        case .working: .working
        case .waiting, .idle, .shutDown: nil
        }
    }
}

extension BoardRow {
    /// Why the session needs the person, in a sentence: the question it
    /// asked, what it wants approved, or how it failed.
    var needsYouReason: Text {
        switch state {
        case .awaitingAnswer:
            return lastMessage.map { Text(verbatim: $0) } ?? Text("Waiting for your reply")
        case .question:
            if let question = question?.text, !question.isEmpty { return Text(verbatim: question) }
            return Text("Has a question for you", comment: "Why a session needs the person: it asked a question.")
        case .approval:
            if let target = approval?.target, !target.isEmpty {
                return Text(
                    "Waiting for approval: \(Text(verbatim: target).font(.system(.subheadline, design: .monospaced)))",
                    comment: "Why a session needs the person. The placeholder is the path or command it wants approved.")
            }
            return Text("Waiting for approval", comment: "Why a session needs the person: it wants an approval.")
        case .failed:
            if let title = failure?.title, !title.isEmpty { return Text(verbatim: title) }
            return Text("Its last turn failed", comment: "Why a session needs the person: its last turn failed.")
        case .warning:
            return Text("Raised a warning", comment: "Why a session needs the person: it raised a warning.")
        case .restartNeeded:
            return Text("Needs a restart", comment: "Why a session needs the person: it must be restarted.")
        case .working, .waiting, .idle, .shutDown:
            return Text(verbatim: "")
        }
    }
}
