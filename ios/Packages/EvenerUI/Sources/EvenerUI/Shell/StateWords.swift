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
        case .question, .approval, .awaitingAnswer, .restartNeeded: .needsYou
        case .warning: .warning
        case .working: .working
        case .waiting, .idle, .shutDown: nil
        }
    }
}

/// The reasons a session is worth a look when the hub gives no detail, for
/// the Board, the banner and a notification alike.
enum StateWords {
    /// The Manager role with its scope, or nil for an ordinary session.
    static func managerRole(manager: Bool, projectManager: Bool) -> Text? {
        guard manager else { return nil }
        return projectManager
            ? Text("Project Manager", comment: "Role of a Manager limited to its own project.")
            : Text("Global Manager", comment: "Role of a Manager that supervises sessions across its hub.")
    }

    static let untitled = LocalizedStringResource(
        "Untitled session", comment: "Stands in for the name of a session that has none yet.")
    static let question = LocalizedStringResource(
        "Has a question for you", comment: "Why a session needs the person: it asked a question.")
    static let awaitingAnswer = LocalizedStringResource(
        "Waiting for your reply", comment: "Why a session needs the person: it awaits a free-form reply.")
    static let approval = LocalizedStringResource(
        "Waiting for approval", comment: "Why a session needs the person: it wants an approval.")
    static let failed = LocalizedStringResource(
        "Its last turn failed", comment: "Why a session needs the person: its last turn failed.")
    static let warning = LocalizedStringResource(
        "Raised a warning", comment: "Why a session needs the person: it raised a warning.")
    static let restartNeeded = LocalizedStringResource(
        "Needs a restart", comment: "Why a session needs the person: it must be restarted.")
    static let stopped = LocalizedStringResource(
        "Its turn ended", comment: "A notification's text when a session stopped without a message to show.")
    /// A delegate whose run a stop ended.
    static var agentStopped: Text { Text("Stopped", comment: "A delegate's run was stopped.") }
    /// A delegate whose run ended without failing.
    static var agentFinished: Text { Text("Finished", comment: "A delegate's run ended without failing.") }
}

extension BoardRow {
    /// The signal the row's mark shows: its state's, except that a session
    /// waiting on its running subagents shows working, since work is in
    /// flight on its behalf. A rest only a job or a watch will wake shows none.
    var signal: Signal? {
        if waitsOnRunningSubagents { return .working }
        return state.signal
    }

    /// Why the session needs the person, in a sentence: the question it
    /// asked, what it wants approved, or how it failed.
    var needsYouReason: Text {
        switch state {
        case .awaitingAnswer:
            return lastMessage.map { Text(verbatim: $0) } ?? Text(StateWords.awaitingAnswer)
        case .question:
            if let question = question?.text, !question.isEmpty { return Text(verbatim: question) }
            return Text(StateWords.question)
        case .approval:
            if let target = approval?.target, !target.isEmpty {
                return Text(
                    "Waiting for approval: \(Text(verbatim: target).font(.system(.subheadline, design: .monospaced)))",
                    comment: "Why a session needs the person. The placeholder is the path or command it wants approved.")
            }
            return Text(StateWords.approval)
        case .failed:
            if let title = failure?.title, !title.isEmpty { return Text(verbatim: title) }
            return Text(StateWords.failed)
        case .warning:
            return Text(StateWords.warning)
        case .restartNeeded:
            return Text(StateWords.restartNeeded)
        case .working, .waiting, .idle, .shutDown:
            return Text(verbatim: "")
        }
    }
}
