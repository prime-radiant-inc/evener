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
    let close: () -> Void

    var body: some View {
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
        } else if scope.thread.readFailure != nil {
            Text("Session controls unavailable").foregroundStyle(Theme.inkSecondary)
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
