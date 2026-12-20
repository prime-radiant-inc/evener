import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The inspected session's choices, commands, and workspace facts.
struct OverviewInfo: View {
    @Environment(AppModel.self) private var app
    let scope: SessionScope
    let hub: HubScope
    let allowsArchive: Bool
    let boardRow: NavigationSessionSummary?

    @State private var location: NavigationSessionLocation?
    @State private var pinID: String?
    @State private var locationError: String?
    @State private var showsTechnical = false
    @State private var checkout: (request: SessionRepositoryRequest, response: GitHeadResponse)?

    var body: some View {
        let row = scope.boardRow?.summary ?? location?.session ?? (boardRow?.ref == scope.ref ? boardRow : nil)
        // The hairline between the settings and Session actions sets the
        // actions apart.
        Section {
            SessionInfoFields(scope: scope, hub: hub, row: row, pinID: $pinID)
                .task(id: hub.reach) { await loadLocation() }
            if let locationError {
                Text(verbatim: locationError).textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            }
            SessionInfoActions(scope: scope, hub: hub, row: row, allowsArchive: allowsArchive)
        }
        .overviewSection()
        if let model = scope.thread.model {
            workspace(model, host: row.flatMap { LaunchHost.isLocal($0.hostId) ? app.hubName : $0.hostId })
            Section {
                OverviewDisclosure(isExpanded: $showsTechnical, leading: Metrics.pageMargin, label: Text("Technical details"))
                    .accessibilityIdentifier("overview.info.technical")
                if showsTechnical { technical(model) }
            }
            .overviewSection()
        }
    }

    private func workspace(_ model: ThreadModel, host: String?) -> some View {
        let request = scope.repositoryRequest
        let git = model.gitLocation(checkout: checkout?.request == request ? checkout?.response : nil)
        return Section {
            if model.contextWindow > 0 {
                ContextMeter(
                    used: model.contextUsed, window: model.contextWindow, assumed: model.contextAssumed
                )
                .overviewRow(textInset: Metrics.pageMargin)
                .listRowSeparator(.hidden)
            }
            GroupLabel("Workspace")
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.top, Space.s)
                .overviewRow(textInset: Metrics.pageMargin)
                .listRowSeparator(.hidden)
            FactRow(
                label: LocalizedStringResource("Working directory", comment: "Overview: the session's working directory."),
                value: model.cwd, monospaced: true, identifier: "overview.info.directory",
                open: FileWorkspace(model).map { workspace in { app.router.push(.files(workspace)) } })
            FactRow(
                label: LocalizedStringResource("Host", comment: "Overview: the machine the session runs on."),
                value: host, identifier: "overview.info.host")
            if let repository = git.repository {
                FactRow(label: "Repository", value: repository.name, monospaced: true,
                        identifier: "overview.info.repository", link: repository.webURL)
            }
            FactRow(
                label: LocalizedStringResource("Branch", comment: "Overview: the session's git branch."),
                value: git.branch, monospaced: true, identifier: "overview.info.branch")
            if let url = hub.conversationURL(for: scope.ref) {
                ShareLink(item: url) {
                    Label("Share web link", systemImage: "square.and.arrow.up")
                }
                .overviewRow(textInset: Metrics.pageMargin)
                .accessibilityIdentifier("overview.info.share")
            }
        }
        .overviewSection()
        .task(id: request) {
            guard let request, let response = await scope.readRepository(request), !Task.isCancelled else { return }
            checkout = (request, response)
        }
    }
    @ViewBuilder private func technical(_ model: ThreadModel) -> some View {
        if let usage = model.usage {
            FactRow(label: "Input tokens", value: usage.inputTokens.formatted(), identifier: "overview.info.input")
            FactRow(label: "Output tokens", value: usage.outputTokens.formatted(), identifier: "overview.info.output")
            if usage.cacheReadTokens > 0 {
                FactRow(label: "Cached tokens read", value: usage.cacheReadTokens.formatted(), identifier: "overview.info.cached")
            }
        }
        FactRow(label: "Estimated cost", value: model.cost, identifier: "overview.info.cost")
        if let access = model.access {
            FactRow(label: "Sandbox", value: access.sandbox, identifier: "overview.info.sandbox")
            FactRow(label: "Network", value: access.network ? String(localized: "Allowed") : String(localized: "Restricted"),
                    identifier: "overview.info.network")
        }
        if let plugins = model.diagnostics?.plugins, !plugins.isEmpty {
            FactRow(label: "Plugins", value: plugins.joined(separator: ", "), identifier: "overview.info.plugins")
        }
        if let failures = model.failedToolCalls, failures > 0 {
            FactRow(label: "Failed tool calls", value: failures.formatted(), identifier: "overview.info.failures")
        }
        FactRow(label: "Session ID", value: model.imageSessionId, monospaced: true, identifier: "overview.info.sessionID")
    }

    private func loadLocation() async {
        guard hub.reach == .connected else { return }
        do {
            let fresh = try await hub.organization.location(scope.ref)
            guard !Task.isCancelled else { return }
            location = fresh
            pinID = fresh.pinSectionId
            locationError = nil
        } catch { if !Task.isCancelled { locationError = error.localizedDescription } }
    }
}

/// How much of the model's context the session has used: the system's
/// linear progress in a quiet ink, and its numbers.
private struct ContextMeter: View {
    let used: Int
    let window: Int
    /// The window is the hub's assumption, not a size the model reported.
    let assumed: Bool

    var body: some View {
        let fraction = min(1, max(0, Double(used) / Double(window)))
        VStack(alignment: .leading, spacing: Space.s) {
            Text("Context", comment: "Overview: label over how full the session's context is.")
                .textStyle(.groupLabel)
                .foregroundStyle(Theme.inkSecondary)
            ProgressView(value: fraction)
                .progressViewStyle(.linear)
                .tint(Theme.inkSecondary)
                .accessibilityHidden(true)
            numbers(fraction: fraction)
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, Metrics.pageMargin)
        .inspectorRowPadding()
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("overview.info.context")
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

/// Short facts read across the row: the label in secondary ink at the
/// leading edge, the value in ink at the trailing edge. A long path or
/// larger type gets the full width beneath its label.
struct FactRow: View {
    let label: LocalizedStringResource
    let value: String?
    var monospaced = false
    let identifier: String
    var open: (() -> Void)?
    var link: URL?
    /// Whether a long press offers Copy for the value.
    var copyable = true

    var body: some View {
        if let value = value?.trimmingCharacters(in: .whitespacesAndNewlines), !value.isEmpty {
            let name = Text(label).textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            let fact = Text(verbatim: value).textStyle(monospaced ? .code : .supporting)
                .foregroundStyle(Theme.ink)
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
                // A row that leaves Evener ends in the arrow; one that goes to
                // a page of the sheet, in the chevron.
                if open != nil || link != nil {
                    Image(systemName: link == nil ? "chevron.forward" : "arrow.up.right")
                        .textStyle(.mark).foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
            }
            .padding(.horizontal, Metrics.pageMargin)
            .inspectorRowPadding(10)
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
            .accessibilityElement(children: .combine)
            let target = Group {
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
            Group {
                if copyable { target.copiesOnLongPress(value) } else { target }
            }
            .accessibilityIdentifier(identifier)
            .overviewRow(textInset: Metrics.pageMargin)
        }
    }
}
