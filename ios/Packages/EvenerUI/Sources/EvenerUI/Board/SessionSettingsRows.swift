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
    let close: () -> Void
    @Environment(AppModel.self) private var app
    @State private var archiveCandidate: BoardRow?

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
                if let row = archiveCandidate {
                    Section { ArchiveButton(hub: hub, scope: scope, row: row) }
                }
            } else if scope.thread.readFailure != nil {
                Text("Session controls unavailable").foregroundStyle(Theme.inkSecondary)
            }
        }
        // The conversation offers Archive for the session on screen, on a
        // connected hub, once its thread is closed.
        .task(id: scope.ref) {
            guard let thread = scope.thread.model,
                app.router.selectedSession == scope.ref, hub.reach == .connected,
                thread.status.type == ThreadStatusType.closed || thread.status.type == ThreadStatusType.notLoaded
            else { return }
            archiveCandidate = await hub.board.stoppedSessionToArchive(scope.ref)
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

/// Archives the conversation on screen and leaves it for the Board, where the
/// session no longer is. The Board's own Archived list is where it is taken
/// back from.
private struct ArchiveButton: View {
    let hub: HubScope
    let scope: SessionScope
    let row: BoardRow
    @Environment(AppModel.self) private var app

    var body: some View {
        Button {
            Task {
                // Keep the Board's binding while reading and confirming the archive.
                let showing = hub.board.observe()
                defer { showing.end() }
                guard app.router.selectedSession == scope.ref,
                    let row = await hub.board.stoppedSessionToArchive(scope.ref),
                    app.router.selectedSession == scope.ref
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
