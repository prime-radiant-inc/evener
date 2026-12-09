import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The Board and the conversation offer the same entry to the session's settings.
struct SessionSettingsButton: View {
    let action: () -> Void

    var body: some View {
        Button("Session settings", systemImage: "gearshape", action: action)
    }
}

struct SessionSettingsRows: View {
    let scope: SessionScope
    let hub: HubScope
    /// Whether these settings serve the conversation on screen rather than
    /// a Board row. Only the conversation offers Archive.
    var conversation = false
    let close: () -> Void
    @State private var archiveCandidate: BoardRow?
    @Environment(AppModel.self) private var app

    var body: some View {
        Group {
            if let model = scope.thread.model {
                Section("Agent") {
                    setting(.model, value: model.catalogModelID)
                    if model.supportsReasoning || model.reasoningEffort != nil {
                        setting(.effort, value: model.reasoningEffort ?? model.defaultReasoningEffort ?? String(localized: "Model default"))
                    }
                    if model.capabilities.goal || model.goal != nil {
                        setting(.goal, value: model.goal?.objective ?? "")
                    }
                }
                let actions: [SessionCommand] = [.aside, .compact, .clear].filter(scope.supports)
                if !actions.isEmpty {
                    Section("Conversation") {
                        ForEach(actions) { command in
                            NavigationLink {
                                SessionCommandEditor(command: command, scope: scope, close: command == .aside ? close : nil)
                            } label: {
                                Label(command.title, systemImage: command.icon)
                            }
                            .accessibilityIdentifier("session.settings." + command.rawValue)
                        }
                    }
                }
                if conversation, let row = archiveCandidate {
                    Section { ArchiveButton(hub: hub, ref: scope.ref, row: row) }
                }
            } else if scope.thread.readFailure != nil {
                Text("Session controls unavailable").foregroundStyle(Theme.inkSecondary)
            }
        }
        // The conversation offers Archive for its own session — the one the
        // router selects, not a conversation a link pushed inside it — on a
        // connected hub, once its thread is closed. A change in any of
        // those re-reads the offer, and the offer leaves when it no longer
        // holds.
        .task(id: ArchiveOffer(scope: scope, hub: hub, app: app)) {
            archiveCandidate = nil
            guard conversation, app.router.selectedSession == scope.ref, hub.reach == .connected,
                let status = scope.thread.model?.status.type,
                status == ThreadStatusType.closed || status == ThreadStatusType.notLoaded
            else { return }
            let row = await hub.board.stoppedSessionToArchive(scope.ref)
            if !Task.isCancelled { archiveCandidate = row }
        }
    }

    @ViewBuilder private func setting(_ command: SessionCommand, value: String) -> some View {
        let label = Label {
            VStack(alignment: .leading, spacing: 3) {
                Text(command.title).foregroundStyle(Theme.ink)
                if !value.isEmpty {
                    Text(verbatim: value)
                        .textStyle(.supporting)
                        .foregroundStyle(Theme.inkSecondary)
                }
            }
        } icon: {
            Image(systemName: command.icon)
        }
        if scope.supports(command) {
            NavigationLink {
                SessionCommandEditor(command: command, scope: scope)
            } label: { label }
            .accessibilityIdentifier("session.settings." + command.rawValue)
        } else if !value.isEmpty {
            label.accessibilityElement(children: .combine)
        }
    }
}

/// What the Archive row's offer depends on: the session, the router's
/// selection, the hub's reach, and its thread's state. A change in any of
/// them re-reads the offer.
private struct ArchiveOffer: Equatable {
    @MainActor init(scope: SessionScope, hub: HubScope, app: AppModel) {
        ref = scope.ref
        selected = app.router.selectedSession
        reach = hub.reach
        thread = scope.thread.model?.status.type
    }

    let ref: String
    let selected: String?
    let reach: HubReach
    let thread: String?
}

/// Archives the conversation on screen and leaves it for the Board, where the
/// session no longer is. The Board's own Archived list is where it is taken
/// back from.
private struct ArchiveButton: View {
    let hub: HubScope
    let ref: String
    let row: BoardRow
    @Environment(AppModel.self) private var app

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
                if outcome != .notTaken, app.router.selectedSession == row.ref {
                    app.router.closeConversation()
                }
            }
        } label: {
            Label {
                Text("Archive", comment: "Session settings row: archives the session.")
            } icon: {
                Image(systemName: "archivebox")
            }
        }
        .disabled(hub.board.isArchiving(row))
        .accessibilityIdentifier("session.settings.archive")
    }
}
