import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

extension View {
    /// The conversation's title, its one state line, and its toolbar:
    /// the session sections menu and Find. `rail` says whether
    /// the system's vertical rail carries the toolbar's items, as it does on
    /// the Duo cover and open poses: the triage button joins them there,
    /// offered by the same rule as the floating one.
    func conversationChrome(scope: SessionScope, rail: Bool) -> some View {
        modifier(ConversationChrome(scope: scope, rail: rail))
    }
}

/// Reading actions belong to the visible session, including a read-only delegate.
struct TranscriptToolbar: ToolbarContent {
    let scope: SessionScope
    let rail: Bool
    @Environment(AppModel.self) private var app

    private var project: String? {
        if let name = scope.boardRow?.project, !name.isEmpty { return name }
        if let path = scope.thread.model?.projectPath, !path.isEmpty { return FolderPaths.projectName(path) }
        return nil
    }

    var body: some ToolbarContent {
        let searching = scope.presentation.find != nil
        ToolbarItemGroup(placement: .topBarTrailing) {
            if searching {
                // Only a horizontal toolbar takes space beside the title.
                if !rail {
                    Color.clear.frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                    Color.clear.frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                }
            } else {
                SessionDetailsMenu(app: app, ref: scope.ref, project: project).equatable()
                FindButton(presentation: scope.presentation)
            }
        }
        .sharedBackgroundVisibility(searching ? .hidden : .automatic)
    }
}

/// A Board update must not replace the native row under the person's finger
/// when the session and its project haven't changed.
private struct SessionDetailsMenu: View, Equatable {
    let app: AppModel
    let ref: String
    let project: String?

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.app === rhs.app && lhs.ref == rhs.ref && lhs.project == rhs.project
    }

    var body: some View {
        Menu {
            if let project {
                Text("Project: \(project)")
                    .accessibilityIdentifier("conversation.project")
            }
            OverviewSectionMenuItems(current: nil, identifierPrefix: "conversation.section") { section in
                app.router.present(.overview(ref: ref, section: section))
            }
            Button {
                app.router.present(.overview(ref: ref))
            } label: {
                Label {
                    Text("Session details", comment: "Menu item that opens the session inspector's directory.")
                } icon: {
                    Image(systemName: "info.circle")
                }
            }
            .accessibilityIdentifier("conversation.overview.details")
        } label: {
            Label {
                Text("Session details", comment: "Toolbar menu that opens the session inspector or one of its lists.")
            } icon: {
                Image(systemName: "list.bullet")
            }
        }
        .menuOrder(.fixed)
        .accessibilityIdentifier("conversation.overview")
    }
}

private struct ConversationChrome: ViewModifier {
    let scope: SessionScope
    /// Whether the system's vertical rail carries this conversation's
    /// toolbar items. Passed in, not read from the environment: the system
    /// builds toolbar content in the navigation's own environment, which a
    /// value set at the conversation cannot reach.
    let rail: Bool
    @Environment(AppModel.self) private var app
    @Environment(\.typingInShortWindow) private var typingInShortWindow

    /// The triage queue for the rail, where the system holds the button
    /// beside the conversation's other toolbar actions.
    private var needsYou: NeedsYouEntries? {
        guard rail else { return nil }
        return NeedsYouEntries.offered(hub: app.hub, scope: scope)
    }

    func body(content: Content) -> some View {
        content
            .toolbarTitleDisplayMode(.inline)
            .modifier(TitleAndStateLine(scope: scope))
            // The rail takes no height, so it stays.
            .toolbarVisibility(typingInShortWindow && !rail ? .hidden : .automatic, for: .navigationBar)
            .toolbar {
                TranscriptToolbar(scope: scope, rail: rail)
                if let entries = needsYou, let next = entries.next {
                    ToolbarItem(placement: .bottomBar) {
                        NeedsYouButton(app: app, entries: entries, next: next, pose: .rail)
                            .equatable()
                    }
                    .visibilityPriority(.high)
                }
            }
    }
}

// MARK: - The state line

/// What the header's state line says a conversation is doing.
enum ConversationState: Equatable {
    case failed, question, approval, awaitingAnswer, working, resumeHarness, restartNeeded, warning

    /// The state of a live thread when no attention state stands in front of
    /// it. A wire restart requirement wins: an owner on an incompatible
    /// protocol refuses Resume until it is restarted. Otherwise a saved
    /// installed harness asks for its own Resume; Restart belongs only to a
    /// native session whose runtime must be restarted.
    static func live(
        resumeRequired: Bool, needsHarnessReconnect: Bool, restartRequired: Bool,
        working: Bool, warning: Bool
    ) -> Self? {
        if restartRequired { return .restartNeeded }
        if needsHarnessReconnect { return .resumeHarness }
        if resumeRequired { return .restartNeeded }
        if working { return .working }
        if warning { return .warning }
        return nil
    }

    /// The line: "Failed", "Waiting for your answer", and so on.
    var line: String {
        switch self {
        case .failed: String(localized: "Failed", comment: "State line of a conversation whose last turn failed.")
        case .question: String(localized: "Waiting for your answer", comment: "State line of a conversation that asked the person a question.")
        case .awaitingAnswer: String(localized: "Waiting for your reply")
        case .approval: String(localized: "Waiting for approval", comment: "State line of a conversation that waits on an approval.")
        case .resumeHarness: String(localized: "Resume harness", comment: "State line of a saved installed harness that waits for the person to resume it.")
        case .restartNeeded: String(localized: "Restart needed", comment: "State line of a conversation whose session must be restarted.")
        case .warning: String(localized: "Warning", comment: "State line of a conversation whose session raised a warning.")
        case .working: ""
        }
    }
}

/// What a session is doing, as the facts its state line is made of.
private struct ConversationFacts: Equatable {
    /// Nil for a session at rest, which carries no state line.
    var state: ConversationState?

    @MainActor
    init(_ scope: SessionScope) {
        let model = scope.thread.model
        let row = scope.boardRow
        // The live thread says more, and sooner, than the Board's row; the
        // row speaks before the thread is read, and for what only it knows.
        switch scope.attention {
        case .failed: state = .failed
        case .question: state = .question
        case .approval: state = .approval
        case .awaitingAnswer: state = .awaitingAnswer
        case .nothing, nil:
            if let model {
                state = ConversationState.live(
                    resumeRequired: model.resumeRequired,
                    needsHarnessReconnect: model.needsHarnessReconnect,
                    restartRequired: model.status.type == ThreadStatusType.restartRequired,
                    working: model.runningTurnId != nil || (model.awaitingAnswer && model.status.type == ThreadStatusType.active),
                    warning: row?.state == .warning)
            } else {
                state = Self.state(of: row?.state)
            }
        }
    }

    private static func state(of board: BoardState?) -> ConversationState? {
        switch board {
        case .failed: .failed
        case .question: .question
        case .approval: .approval
        case .awaitingAnswer: .awaitingAnswer
        case .warning: .warning
        case .restartNeeded: .restartNeeded
        case .working: .working
        case .waiting, .idle, .shutDown, nil: nil
        }
    }
}

/// Sets the title and the state line under it.
///
/// Both are read from the thread, which changes with every word an agent
/// streams. They are set here, in a modifier of their own, so that reading
/// them draws nothing else again: not the toolbar, and not the conversation.
private struct TitleAndStateLine: ViewModifier {
    let scope: SessionScope

    func body(content: Content) -> some View {
        let facts = ConversationFacts(scope)
        content
            .conversationTitle(scope: scope, stateLine: facts.state?.line ?? "")
    }
}
