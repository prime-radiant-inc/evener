import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

extension View {
    /// The conversation's title, its one state line, and its toolbar:
    /// the Session details menu, Find, and Session settings. `rail` says whether
    /// the system's vertical rail carries the toolbar's items, as it does on
    /// the Duo cover and open poses: the triage button joins them there.
    /// `showsQuestion` is the same value the dock receives, so the control
    /// steps aside for a question in both poses.
    func conversationChrome(scope: SessionScope, rail: Bool, showsQuestion: Bool) -> some View {
        modifier(ConversationChrome(scope: scope, rail: rail, showsQuestion: showsQuestion))
    }
}

/// Reading actions belong to the visible session, including a read-only delegate.
struct TranscriptToolbar: ToolbarContent {
    let scope: SessionScope
    @Environment(AppModel.self) private var app

    var body: some ToolbarContent {
        if scope.presentation.find == nil {
            ToolbarItem(placement: .topBarTrailing) {
                Menu {
                    Button {
                        app.router.present(.overview(ref: scope.ref))
                    } label: {
                        Label {
                            Text("Session details", comment: "Menu item that opens the session inspector's directory.")
                        } icon: {
                            Image(systemName: "info.circle")
                        }
                    }
                    .accessibilityIdentifier("conversation.overview.details")
                    OverviewSectionMenuItems(current: nil, identifierPrefix: "conversation.section") { section in
                        app.router.present(.overview(ref: scope.ref, section: section))
                    }
                } label: {
                    Label {
                        Text("Session details", comment: "Toolbar menu that opens the session inspector or one of its lists.")
                    } icon: {
                        Image(systemName: "list.bullet")
                    }
                }
                .accessibilityIdentifier("conversation.overview")
            }
            ToolbarItem(placement: .topBarTrailing) {
                FindButton(presentation: scope.presentation)
            }
        }
    }
}

private struct ConversationChrome: ViewModifier {
    let scope: SessionScope
    /// Whether the system's vertical rail carries this conversation's
    /// toolbar items. Passed in, not read from the environment: the system
    /// builds toolbar content in the navigation's own environment, which a
    /// value set at the conversation cannot reach.
    let rail: Bool
    /// Whether the conversation shows its question dock, the value the
    /// conversation computed for the dock: one rule decides the control is
    /// away, whichever pose would carry it.
    let showsQuestion: Bool
    @State private var managing = false

    @Environment(AppModel.self) private var app

    /// The triage queue for the rail, where the system holds the button
    /// beside the conversation's other toolbar actions.
    private var needsYou: NeedsYouEntries? {
        guard rail else { return nil }
        return NeedsYouEntries.offered(hub: app.hub, scope: scope, showsQuestion: showsQuestion)
    }

    func body(content: Content) -> some View {
        content
            .toolbarTitleDisplayMode(.inline)
            .sheet(isPresented: $managing) {
                if let hub = app.hub {
                    BoardManagementSheet(hub: hub, target: .session(scope.ref, scope.boardRow?.summary), conversation: true)
                }
            }
            .modifier(TitleAndStateLine(scope: scope))
            .toolbar {
                TranscriptToolbar(scope: scope)
                if let entries = needsYou, let next = entries.next {
                    ToolbarItem(placement: .bottomBar) {
                        NeedsYouButton(app: app, entries: entries, next: next, pose: .rail)
                            .equatable()
                    }
                    .visibilityPriority(.high)
                }
                if scope.presentation.find == nil {
                    ToolbarItem(placement: .topBarTrailing) {
                        SessionSettingsButton { managing = true }
                            .accessibilityIdentifier("conversation.manage")
                    }
                }
            }
    }
}

// MARK: - The state line

/// What a session is doing, as the facts its state line is made of.
private struct ConversationFacts: Equatable {
    enum State: Equatable {
        case failed, question, approval, awaitingAnswer, working, restartNeeded, warning
    }

    /// Nil for a session at rest, which carries no state line.
    var state: State?
    /// The delegates running under the session.
    var agents = 0
    /// When the turn in progress began.
    var workingSince: Date?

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
                if model.resumeRequired {
                    state = .restartNeeded
                } else if model.runningTurnId != nil || (model.awaitingAnswer && model.status.type == ThreadStatusType.active) {
                    state = .working
                } else if row?.state == .warning {
                    state = .warning
                }
            } else {
                state = Self.state(of: row?.state)
            }
        }
        if state == .working {
            workingSince = model?.activeTurnStartedAt
            agents = scope.activity.summary?.delegates.active ?? 0
        }
    }

    private static func state(of board: BoardState?) -> State? {
        switch board {
        case .failed: .failed
        case .question: .question
        case .approval: .approval
        case .awaitingAnswer: .awaitingAnswer
        case .warning: .warning
        case .restartNeeded: .restartNeeded
        case .working: .working
        case .idle, .shutDown, nil: nil
        }
    }

    /// The line, as of `now`: "Working · 2 agents · 3m".
    func line(now: Date) -> String {
        guard let state else { return "" }
        var parts: [String]
        switch state {
        case .failed: parts = [String(localized: "Failed", comment: "State line of a conversation whose last turn failed.")]
        case .question: parts = [String(localized: "Waiting for your answer", comment: "State line of a conversation that asked the person a question.")]
        case .awaitingAnswer: parts = [String(localized: "Waiting for your reply")]
        case .approval: parts = [String(localized: "Waiting for approval", comment: "State line of a conversation that waits on an approval.")]
        case .restartNeeded: parts = [String(localized: "Restart needed", comment: "State line of a conversation whose session must be restarted.")]
        case .warning: parts = [String(localized: "Warning", comment: "State line of a conversation whose session raised a warning.")]
        case .working: parts = [String(localized: "Working", comment: "State line of a conversation whose agent is working.")]
        }
        if agents > 0 {
            parts.append(
                String(
                    AttributedString(
                        localized: "^[\(agents) agent](inflect: true)",
                        comment: "In a conversation's state line: how many delegate agents are running."
                    ).inflected().characters))
        }
        if let workingSince {
            // Under a minute there is nothing worth counting yet.
            let elapsed = now.timeIntervalSince(workingSince)
            if elapsed >= 60 { parts.append(MachineryWords.duration(elapsed)) }
        }
        return parts.joined(separator: " · ")
    }
}

/// Sets the title and the state line under it, and keeps the line's count
/// of minutes current while the agent works.
///
/// Both are read from the thread, which changes with every word an agent
/// streams. They are set here, in a modifier of their own, so that reading
/// them draws nothing else again: not the toolbar, and not the conversation.
private struct TitleAndStateLine: ViewModifier {
    let scope: SessionScope

    /// The minute the line was last written for.
    @State private var now = Date.now

    func body(content: Content) -> some View {
        let facts = ConversationFacts(scope)
        content
            .conversationTitle(scope: scope, stateLine: facts.line(now: now))
            .task(id: facts.workingSince) {
                guard let since = facts.workingSince else { return }
                now = .now
                // One wake a minute, on the minute of the turn's own clock.
                while !Task.isCancelled {
                    let elapsed = Date.now.timeIntervalSince(since)
                    let untilNext = 60 - elapsed.truncatingRemainder(dividingBy: 60)
                    try? await Task.sleep(for: .seconds(max(1, untilNext)))
                    now = .now
                }
            }
    }
}
