import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// What the session is for and what it runs with: the goal, how full its
/// context is, where it works, and its model. Paths and names copy on a
/// long press. Each fact the session does not have is left out.
struct OverviewAbout: View {
    @Environment(AppModel.self) private var app
    let model: ThreadModel
    let scope: SessionScope
    @State private var editingGoal = false
    @State private var checkout: (request: SessionRepositoryRequest, response: GitHeadResponse)?
    /// The machine the session runs on, by the name the person knows it.
    let host: String?

    var body: some View {
        let request = scope.repositoryRequest
        let location = model.gitLocation(checkout: checkout?.request == request ? checkout?.response : nil)
        Section {
            if let goal = model.goal, !goal.objective.isEmpty {
                GoalRow(goal: goal)
                    .overviewRow(textInset: Metrics.pageMargin)
            }
            if scope.supports(.goal) {
                Button { editingGoal = true } label: {
                    Label(model.goal?.objective.isEmpty == false ? "Edit goal" : "Set goal", systemImage: "flag")
                }
                .sheet(isPresented: $editingGoal) { SessionCommandSheet(command: .goal, scope: scope) }
                .accessibilityIdentifier("overview.about.editGoal")
            }
            if model.contextWindow > 0 {
                ContextMeter(
                    used: model.contextUsed, window: model.contextWindow, assumed: model.contextAssumed
                )
                .overviewRow(textInset: Metrics.pageMargin)
            }
            FactRow(
                label: LocalizedStringResource("Working directory", comment: "Overview: the session's working directory."),
                value: model.cwd, monospaced: true, identifier: "overview.about.directory",
                open: FileWorkspace(model).map { workspace in { app.router.push(.files(workspace)) } })
            FactRow(
                label: LocalizedStringResource("Host", comment: "Overview: the machine the session runs on."),
                value: host, identifier: "overview.about.host")
            if let repository = location.repository {
                FactRow(label: "Repository", value: repository.name, monospaced: true,
                        identifier: "overview.about.repository", link: repository.webURL)
            }
            FactRow(
                label: LocalizedStringResource("Branch", comment: "Overview: the session's git branch."),
                value: location.branch, monospaced: true, identifier: "overview.about.branch")
            FactRow(
                label: LocalizedStringResource("Model", comment: "Overview: the model the session runs."),
                value: model.model, identifier: "overview.about.model")
            FactRow(
                label: LocalizedStringResource("Effort", comment: "Overview: the model's reasoning effort."),
                value: model.reasoningEffort ?? model.defaultReasoningEffort, identifier: "overview.about.effort")
            if let usage = model.usage {
                FactRow(label: "Input tokens", value: usage.inputTokens.formatted(), identifier: "overview.about.input")
                FactRow(label: "Output tokens", value: usage.outputTokens.formatted(), identifier: "overview.about.output")
                if usage.cacheReadTokens > 0 {
                    FactRow(label: "Cached tokens read", value: usage.cacheReadTokens.formatted(), identifier: "overview.about.cached")
                }
            }
            FactRow(label: "Estimated cost", value: model.cost, identifier: "overview.about.cost")
            if let access = model.access {
                FactRow(label: "Sandbox", value: access.sandbox, identifier: "overview.about.sandbox")
                FactRow(label: "Network", value: access.network ? String(localized: "Allowed") : String(localized: "Restricted"),
                        identifier: "overview.about.network")
            }
            if let plugins = model.diagnostics?.plugins, !plugins.isEmpty {
                FactRow(label: "Plugins", value: plugins.joined(separator: ", "), identifier: "overview.about.plugins")
            }
            if let failures = model.failedToolCalls, failures > 0 {
                FactRow(label: "Failed tool calls", value: failures.formatted(), identifier: "overview.about.failures")
            }
            FactRow(label: "Session ID", value: model.imageSessionId, monospaced: true, identifier: "overview.about.sessionID")
            if let url = app.hub?.conversationURL(for: scope.ref) {
                ShareLink(item: url) {
                    Label("Share web link", systemImage: "square.and.arrow.up")
                }
                .overviewRow(textInset: Metrics.pageMargin)
                .accessibilityIdentifier("overview.about.share")
            }
        }
        .task(id: request) {
            guard let request, let response = await scope.readRepository(request), !Task.isCancelled else { return }
            checkout = (request, response)
        }
    }
}

/// The goal the session works toward, in the agent's serif, with a word
/// only once it is met or blocked.
private struct GoalRow: View {
    let goal: GoalState

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text("Goal", comment: "Overview: label over the session's goal.")
                if let status {
                    Text(verbatim: "·")
                    status
                }
            }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            Text(verbatim: goal.objective)
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, Metrics.pageMargin)
        .inspectorRowPadding()
        .accessibilityElement(children: .combine)
        .copiesOnLongPress(goal.objective)
        .accessibilityIdentifier("overview.about.goal")
    }

    private var status: Text? {
        switch GoalStatus(rawValue: goal.status) {
        case .complete: Text("Met", comment: "Overview: the session's goal has been met.")
        case .blocked: Text("Blocked", comment: "Overview: the session's goal is blocked.")
        default: nil
        }
    }
}

/// How much of the model's context the session has used: a quiet ink bar
/// and its numbers.
private struct ContextMeter: View {
    let used: Int
    let window: Int
    /// The window is the hub's assumption, not a size the model reported.
    let assumed: Bool

    @ScaledMetric(relativeTo: .footnote) private var barHeight: CGFloat = 4

    var body: some View {
        let fraction = min(1, max(0, Double(used) / Double(window)))
        VStack(alignment: .leading, spacing: 6) {
            Text("Context", comment: "Overview: label over how full the session's context is.")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
            Capsule()
                .fill(Theme.wash)
                .frame(height: barHeight)
                .overlay(alignment: .leading) {
                    GeometryReader { proxy in
                        Capsule()
                            .fill(Theme.inkSecondary)
                            .frame(width: proxy.size.width * fraction)
                    }
                }
                .accessibilityHidden(true)
            numbers(fraction: fraction)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, Metrics.pageMargin)
        .inspectorRowPadding()
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("overview.about.context")
    }

    private func numbers(fraction: Double) -> Text {
        let usedText = Text(used, format: .number.notation(.compactName))
        let windowText = Text(window, format: .number.notation(.compactName))
        let share = Text(fraction, format: .percent.precision(.fractionLength(0)))
        return assumed
            ? Text(
                "\(usedText) of about \(windowText) tokens · \(share)",
                comment: "Context used, of an assumed window size, then the share used.")
            : Text(
                "\(usedText) of \(windowText) tokens · \(share)",
                comment: "Context used, of the window size, then the share used.")
    }
}

/// Short facts read across the row. A long path or larger type gets the
/// full width beneath its label.
private struct FactRow: View {
    let label: LocalizedStringResource
    let value: String?
    var monospaced = false
    let identifier: String
    var open: (() -> Void)?
    var link: URL?

    var body: some View {
        if let value = value?.trimmingCharacters(in: .whitespacesAndNewlines), !value.isEmpty {
            let name = Text(label).textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            let fact = Text(verbatim: value).textStyle(monospaced ? .code : .supporting)
                .foregroundStyle(link == nil ? Theme.ink : Theme.accentInk)
            let contents = ViewThatFits(in: .horizontal) {
                HStack(alignment: .firstTextBaseline, spacing: 12) {
                    name.fixedSize()
                    Spacer(minLength: 0)
                    fact.fixedSize()
                }
                VStack(alignment: .leading, spacing: 3) {
                    name
                    fact
                }
            }
            let row = HStack {
                contents.frame(maxWidth: .infinity, alignment: .leading)
                if open != nil || link != nil {
                    Image(systemName: link == nil ? "chevron.forward" : "arrow.up.right")
                        .font(.footnote.weight(.semibold)).foregroundStyle(link == nil ? Theme.inkTertiary : Theme.accentInk)
                        .accessibilityHidden(true)
                }
            }
            .padding(.horizontal, Metrics.pageMargin)
            .inspectorRowPadding(10)
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
            .accessibilityElement(children: .combine)
            Group {
                if let link {
                    Link(destination: link) { row }.buttonStyle(.plain)
                } else if let open {
                    Button(action: open) { row }
                        .buttonStyle(.plain)
                        .accessibilityHint("Browse files")
                } else {
                    row
                }
            }
            .copiesOnLongPress(value)
            .accessibilityIdentifier(identifier)
            .overviewRow(textInset: Metrics.pageMargin)
        }
    }
}
