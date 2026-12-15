import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

extension SessionCommand {
    var title: LocalizedStringKey {
        switch self {
        case .model: "Model"
        case .effort: "Reasoning effort"
        case .goal: "Session goal"
        case .compact: "Compact context"
        case .clear: "Clear context"
        case .aside: "Fork a side session"
        }
    }

    var icon: String {
        switch self {
        case .model: "cpu"
        case .effort: "dial.medium"
        case .goal: "flag"
        case .compact: "arrow.down.right.and.arrow.up.left"
        case .clear: "eraser"
        case .aside: "arrow.triangle.branch"
        }
    }
}

func reasoningEffortName(_ effort: String) -> String {
    effort.capitalized
}

func reasoningEffortLabel(_ effort: String) -> Text {
    effort.isEmpty ? Text("Model default") : Text(verbatim: reasoningEffortName(effort))
}

extension AppModel {
    @MainActor
    func fork(_ scope: SessionScope, at sourceItemKey: String?) async throws {
        guard let hub else { return }
        let selection = router.selectedSession
        let result = try await scope.fork(sourceItemKey: sourceItemKey)
        let child = result.thread.evener.ref
        guard !child.isEmpty, self.hub === hub else { return }
        let handle = hub.open(child)
        defer { handle.release() }
        // Keep the source prompt with the child even if the person left the parent
        // while the hub was making the fork.
        if !result.originalInput.isEmpty {
            let composer = handle.scope.composer
            try composer.setText(ComposerInput.mergeDraftText(composer.draft.text, adding: result.originalInput))
        }
        if router.selectedSession == selection {
            router.open(child)
        }
    }
}

struct SessionCommandSheet: View {
    let command: SessionCommand
    let scope: SessionScope
    var completed: () throws -> Void = {}

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            SessionCommandEditor(command: command, scope: scope, completed: completed)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button(role: .cancel) { dismiss() } label: { Label("Cancel", systemImage: "xmark") }
                    }
                }
        }
        .presentationDetents(command == .model ? [.large] : [.medium, .large])
    }
}

/// Slash commands present this editor in a sheet; Session info pushes it onto its stack.
struct SessionCommandEditor: View {
    let command: SessionCommand
    let scope: SessionScope
    var close: (() -> Void)?
    var completed: () throws -> Void = {}

    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var catalog: ModelListResponse?
    @State private var catalogAttempt = 0
    @State private var goal = ""
    @State private var busy = false
    @State private var error: String?

    var body: some View {
        commandContent
            .disabled(busy || !scope.supports(command))
            .navigationTitle(command.title)
            .toolbarTitleDisplayMode(.inline)
            .task { goal = scope.thread.model?.goal?.objective ?? "" }
    }

    @ViewBuilder private var commandContent: some View {
        if command == .model {
            ModelCatalogPicker(
                catalog: scope.unavailableModelHost == nil ? catalog : nil,
                error: scope.unavailableModelHost?.errorDescription ?? error, identifier: "session.model",
                isSelected: { scope.thread.model?.catalogModelID == $0.qualifiedID },
                choose: { model in perform { try await scope.setModel(model) } }
            ) { _ in
                if busy { ProgressView() }
                if scope.unavailableModelHost == nil, error != nil, catalog == nil {
                    Button("Retry") { catalogAttempt += 1 }
                        .accessibilityIdentifier("session.model.retry")
                }
            }
            .onChange(of: scope.unavailableModelHost) {
                catalog = nil
                error = nil
                catalogAttempt += 1
            }
            .task(id: catalogAttempt) {
                guard scope.unavailableModelHost == nil else { return }
                error = nil
                var refresh = catalogAttempt > 0
                await scope.followModelCatalogChanges {
                    let bypassCache = refresh
                    refresh = true
                    do {
                        let fresh = try await scope.modelCatalog(refresh: bypassCache)
                        guard !Task.isCancelled, scope.unavailableModelHost == nil else { return }
                        catalog = fresh
                        error = nil
                    } catch {
                        guard !Task.isCancelled else { return }
                        if catalog == nil { self.error = error.localizedDescription }
                    }
                }
            }
            .safeAreaInset(edge: .bottom) {
                Text("Applies from the next turn; switching models can resume a quota wait.", comment: "Note under the model picker: the change takes effect on the next turn, and switching models can resume a turn waiting on quota.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 8)
                    .background(Theme.paper)
            }
        } else {
            PaperForm {
                switch command {
                case .model: EmptyView()
                case .effort:
                    Section {
                        ForEach([""] + (scope.thread.model?.reasoningEffortLevels ?? []).filter { !$0.isEmpty }, id: \.self) { level in
                            let selected = level == (scope.thread.model?.reasoningEffort ?? "")
                            Button {
                                perform { try await scope.setEffort(level) }
                            } label: {
                                HStack {
                                    reasoningEffortLabel(level)
                                    Spacer()
                                    if selected { Image(systemName: "checkmark").accessibilityHidden(true) }
                                }
                            }
                            .accessibilityAddTraits(selected ? .isSelected : [])
                            .accessibilityIdentifier(level.isEmpty ? "session.effort.default" : "session.effort.option.\(level)")
                        }
                    } footer: {
                        Text("Applies from the next model request.", comment: "Footer under the effort picker: the change takes effect on the next model request.")
                    }
                case .goal:
                    TextField("What should this session accomplish?", text: $goal, axis: .vertical).lineLimit(2...8)
                        .accessibilityIdentifier("session.goal.editor")
                    Button("Save goal") { perform { try await scope.setGoal(goal) } }
                        .disabled(goal.trimmingCharacters(in: .whitespacesAndNewlines) == (scope.thread.model?.goal?.objective ?? ""))
                        .accessibilityIdentifier("session.goal.save")
                case .compact:
                    Text("Summarize earlier work to make room for the next turn.")
                    Button(command.title) { perform { try await scope.compact() } }
                case .clear:
                    Text("Start fresh in this session. The agent will lose its current conversation context.")
                    Button(command.title, role: .destructive) { perform { try scope.clearContext() } }
                case .aside:
                    Text("Continue from the current conversation in a separate session with the same permissions.")
                    Button(command.title) { perform { try await app.fork(scope, at: nil) } }
                        .accessibilityIdentifier("session.aside.confirm")
                }
                if let error { Text(verbatim: error).foregroundStyle(Theme.ink) }
                if busy { ProgressView() }
            }
        }
    }

    private func perform(_ action: @escaping @MainActor () async throws -> Void) {
        guard !busy else { return }
        busy = true
        error = nil
        Task {
            defer { busy = false }
            do {
                try await action()
                try completed()
                if let close { close() } else { dismiss() }
            }
            catch { self.error = error.localizedDescription }
        }
    }
}
