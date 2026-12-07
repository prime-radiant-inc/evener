import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

extension View {
    /// The conversation's title, its one state line, and its toolbar:
    /// Session details, Find, and the session's actions.
    func conversationChrome(scope: SessionScope) -> some View {
        modifier(ConversationChrome(scope: scope))
    }
}

/// Reading actions belong to the visible session, including a read-only delegate.
struct TranscriptToolbar: ToolbarContent {
    let scope: SessionScope
    @Environment(AppModel.self) private var app

    var body: some ToolbarContent {
        if scope.presentation.find == nil {
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    app.router.present(.overview(ref: scope.ref))
                } label: {
                    Label {
                        Text("Session details", comment: "Toolbar button that opens the session inspector.")
                    } icon: {
                        Image(systemName: "info.circle")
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
    @State private var managing = false

    @Environment(AppModel.self) private var app

    func body(content: Content) -> some View {
        content
            .toolbarTitleDisplayMode(.inline)
            .sheet(isPresented: $managing) {
                if let hub = app.hub { BoardManagementSheet(hub: hub, target: .session(scope.ref, scope.boardRow?.summary)) }
            }
            .safeAreaInset(edge: .top, spacing: 0) {
                if scope.presentation.find == nil, let hub = app.hub {
                    let items = SessionMenuItems(hub: hub, scope: scope, selected: app.router.selectedSession)
                    SessionNavigationBar(app: app, items: items)
                }
            }
            .modifier(TitleAndStateLine(scope: scope))
            .toolbar {
                TranscriptToolbar(scope: scope)
                if scope.presentation.find == nil, let hub = app.hub {
                    ToolbarItem(placement: .topBarTrailing) {
                        ConversationActions(app: app, hub: hub, scope: scope, managing: $managing)
                    }
                }
            }
    }
}

private struct ConversationActions: View {
    let app: AppModel
    let hub: HubScope
    let scope: SessionScope
    @Binding var managing: Bool
    @State private var archiveCandidate: BoardRow?

    var body: some View {
        ConversationMenu(app: app, hub: hub, ref: scope.ref, archiveEnabled: archiveEnabled, managing: $managing)
            .equatable()
            .task(id: archiveRef) {
                archiveCandidate = nil
                guard let ref = archiveRef else { return }
                let row = await hub.board.stoppedSessionToArchive(ref)
                if !Task.isCancelled { archiveCandidate = row }
            }
    }

    private var archiveEnabled: Bool? {
        guard let row = archiveCandidate, row.ref == archiveRef else { return nil }
        return !hub.board.isArchiving(row)
    }

    private var archiveRef: String? {
        guard app.router.selectedSession == scope.ref, hub.reach == .connected,
            let thread = scope.thread.model,
            thread.status.type == ThreadStatusType.closed || thread.status.type == ThreadStatusType.notLoaded
        else { return nil }
        return scope.ref
    }
}

/// Session switching stays visible when the Duo moves the system controls
/// into its short vertical bar.
private struct SessionNavigationBar: View {
    let app: AppModel
    let items: SessionMenuItems

    var body: some View {
        ViewThatFits(in: .horizontal) {
            HStack(spacing: 8) {
                sessionActions
                Spacer(minLength: 4)
                shortcuts
            }
            VStack(alignment: .leading, spacing: 0) {
                sessionActions
                shortcuts
            }
        }
        .font(.footnote.weight(.medium))
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, Metrics.pageMargin)
        .background(Theme.paper)
    }

    private var sessionActions: some View {
        HStack(spacing: 4) {
            SwitchSessionMenu(app: app, items: items)
                .equatable()
            Button { app.router.present(.newSession) } label: {
                Label("New session", systemImage: "square.and.pencil")
                    .labelStyle(.iconOnly)
                    .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .foregroundStyle(Theme.accentInk)
            .accessibilityIdentifier("conversation.newSession")
        }
    }

    private var shortcuts: some View {
        HStack(spacing: 12) {
            if let previous = items.previous {
                shortcut("Previous worked", symbol: "chevron.backward", id: "previousWorked", to: previous)
            }
            if let unseen = items.unseen {
                shortcut("Next unseen", symbol: "chevron.forward", id: "nextUnseen", to: unseen)
            }
        }
    }

    private func shortcut(_ title: LocalizedStringKey, symbol: String, id: String, to ref: String) -> some View {
        Button { app.router.open(ref) } label: {
            Label(title, systemImage: symbol)
                .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .foregroundStyle(Theme.accentInk)
        .accessibilityIdentifier("conversation.\(id)")
    }
}

/// Keep UIKit's menu and its selectable rows intact when the hub updates
/// something outside the visible actions.
private struct ConversationMenu: View, Equatable {
    let app: AppModel
    let hub: HubScope
    let ref: String
    let archiveEnabled: Bool?
    @Binding var managing: Bool

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.app === rhs.app && lhs.hub === rhs.hub && lhs.ref == rhs.ref && lhs.archiveEnabled == rhs.archiveEnabled
    }

    var body: some View {
        Menu {
            SessionSettingsButton { managing = true }
                .accessibilityIdentifier("conversation.manage")
            if let enabled = archiveEnabled {
                ArchiveButton(app: app, hub: hub, ref: ref)
                    .disabled(!enabled)
            }
        } label: {
            Label {
                Text("Session actions", comment: "Toolbar menu in a conversation that holds the session's actions.")
            } icon: {
                Image(systemName: "ellipsis")
            }
        }
        .menuOrder(.fixed)
        .accessibilityIdentifier("conversation.actions")
    }
}

/// Only these values change what the menu shows. A Board pulse or streamed word
/// can update the underlying models while a finger is selecting a native menu row.
private struct SessionMenuItems: Equatable, Sendable {
    struct Destination: Identifiable, Equatable, Sendable {
        let id: String
        let title: Text
        let subtitle: Text?
    }

    let recent: [Destination]
    let waiting: [Destination]
    let previous: String?
    let unseen: String?

    @MainActor init(hub: HubScope, scope: SessionScope, selected: String?) {
        let history = hub.recentConversations.filter { $0.ref != scope.ref && $0.ref != selected }
        previous = history.first { $0.worked }?.ref
        recent = history.map {
            Destination(id: $0.ref, title: Text(verbatim: $0.title), subtitle: Text("Recently opened"))
        }
        let recentRefs = Set(recent.map(\.id))
        waiting = hub.deck.cards.lazy.filter {
            $0.ref != scope.ref && $0.ref != selected && !recentRefs.contains($0.ref)
        }
            .prefix(3).map { Destination(id: $0.ref, title: $0.row.titleText, subtitle: $0.row.state.word) }
        let bands = hub.board.bands
        unseen = (bands.needsYou + bands.working + bands.idle).first {
            $0.ref != scope.ref && $0.ref != selected && $0.unseen
        }?.ref
    }
}

/// Offers a way back after an interruption, and directly into another
/// decision. A session appears once, even if it was just open and needs input.
private struct SwitchSessionMenu: View, Equatable {
    let app: AppModel
    let items: SessionMenuItems

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.app === rhs.app && lhs.items.recent == rhs.items.recent && lhs.items.waiting == rhs.items.waiting
    }

    var body: some View {
        Menu {
            Button("All sessions", systemImage: "list.bullet") { app.router.closeConversation() }
            if !items.recent.isEmpty || !items.waiting.isEmpty { Divider() }
            destinations(items.recent, group: "recent")
            if !items.recent.isEmpty && !items.waiting.isEmpty { Divider() }
            destinations(items.waiting, group: "needsYou")
        } label: {
            Label("Sessions", systemImage: "arrow.left.arrow.right")
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
        }
        .menuOrder(.fixed)
        .accessibilityIdentifier("conversation.switchSession")
    }

    @ViewBuilder private func destinations(_ entries: [SessionMenuItems.Destination], group: String) -> some View {
        ForEach(entries) { entry in
            Button { app.router.open(entry.id) } label: {
                entry.title
                entry.subtitle
            }
            .accessibilityIdentifier("conversation.\(group).\(entry.id)")
        }
    }
}

/// Archives the session and goes back to the Board, where it no longer is.
/// The Board's own Archived list is where it is taken back from.
private struct ArchiveButton: View {
    let app: AppModel
    let hub: HubScope
    let ref: String

    var body: some View {
        Button {
            Task {
                // Keep the Board's binding while reading and confirming the archive.
                let showing = hub.board.observe()
                defer { showing.end() }
                guard app.router.selectedSession == ref,
                    let row = await hub.board.stoppedSessionToArchive(ref),
                    app.router.selectedSession == ref
                else { return }
                let outcome = await hub.board.archive(row)
                // Nothing was sent when the Board could not take it; the
                // conversation stays as it is.
                if outcome != .notTaken, app.router.selectedSession == row.ref { app.router.closeConversation() }
            }
        } label: {
            Label {
                Text("Archive", comment: "Menu item in a conversation: archives the session.")
            } icon: {
                Image(systemName: "archivebox")
            }
        }
        .accessibilityIdentifier("conversation.archive")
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
