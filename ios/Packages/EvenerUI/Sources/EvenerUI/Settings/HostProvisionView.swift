import AppWire
import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct HostProvisionView: View {
    let host: HostRow
    @State private var setup: HostProvisioning
    @State private var operation = SettingsOperation()
    @State private var readError: String?
    @State private var confirming = false

    init(hub: HubScope, host: HostRow) {
        self.host = host
        _setup = State(initialValue: hub.provisioning(for: host))
    }

    var body: some View {
        PaperForm {
            if let pending = setup.pending {
                Section("Operation") {
                    if let record = setup.record {
                        LabeledContent("Status", value: record.state.rawValue)
                        ForEach(Array(record.progress.enumerated()), id: \.offset) { _, step in Text(verbatim: step.message) }
                        if let result = record.result, !result.message.isEmpty { Text(verbatim: result.message) }
                        if let detail = record.result?.diagnostic?.detail, !detail.isEmpty { Text(verbatim: detail) }
                        if let report = record.provision { ProvisionReportView(report: report) }
                        if record.compacted { Text("The hub retained a summary of this operation.") }
                    } else {
                        Label("Checking the hub’s operation record", systemImage: "clock")
                        Text("\(pending.selections.count) selected resources").foregroundStyle(Theme.inkSecondary)
                        Button("Retry the same operation") { run { try await setup.retryPending() } }
                            .disabled(setup.submitting || !setup.session.isConnectionReady || !setup.session.features.hostProvisionV1)
                    }
                }
            } else if let plan = setup.plan {
                ForEach(Array(plan.warnings.enumerated()), id: \.offset) { _, warning in Text(verbatim: warning) }
                if !plan.attached {
                    Text("Connect this host to inspect its configuration.")
                } else if !plan.remoteSupportsBundle {
                    Text("Update Evener on this host to provision its configuration.")
                } else if setup.choices.items.isEmpty {
                    Text("The hub has no resources to provision.")
                } else {
                    Button("Apply selected resources (\(setup.choices.selections.count))") { confirming = true }
                        .disabled(!setup.canApply || operation.busy)
                    ForEach(categories, id: \.self) { category in
                        Section(category.title) {
                            ForEach(setup.choices.items.filter { $0.category == category }, id: \.id) { item in
                                resource(item)
                            }
                        }
                    }
                }
            }
            if needsProvider {
                NavigationLink("Manage providers on \(host.name)") {
                    ProviderSettings(settings: HostSettings(session: setup.session, host: host.name), demo: false)
                }
            }
            if setup.canInspectAgain {
                Button("Inspect configuration") { run { try await setup.inspect() } }
                    .disabled(operation.busy || !setup.session.isConnectionReady || !setup.session.features.hostProvisionV1)
            }
            SettingsStatus(operation: operation)
            if let readError { Text(verbatim: readError).foregroundStyle(Theme.inkSecondary) }
        }
        .navigationTitle("Provision \(host.name)")
        .navigationBarTitleDisplayMode(.inline)
        .task(id: setup.session.generation) {
            if setup.pending == nil { await operation.read { try await setup.inspect() } }
        }
        .task(id: setup.pending?.operationId) {
            while !Task.isCancelled && setup.pending != nil && !setup.canInspectAgain {
                do { try await setup.readReport(); readError = nil }
                catch is CancellationError { return }
                catch { readError = (error as? WireCallError)?.message ?? error.localizedDescription }
                do { try await Task.sleep(for: .seconds(3)) } catch { return }
            }
        }
        .confirmationDialog("Apply to \(host.name)?", isPresented: $confirming) {
            Button("Apply to \(host.name)", role: setup.choices.selections.contains(where: \.overwrite) ? .destructive : nil) {
                run { try await setup.apply() }
            }
        } message: {
            let count = setup.choices.selections.count
            let overwrites = setup.choices.selections.filter(\.overwrite).count
            if setup.choices.items.contains(where: { $0.kind == "credential-json" && setup.choices.contains($0) }) {
                Text("Send the selected credentials and configuration to \(host.name). \(count) resources, \(overwrites) overwrites.")
            } else {
                Text("Apply \(count) selected resources to \(host.name), including \(overwrites) overwrites.")
            }
        }
    }

    private var categories: [ProvisionCategory] {
        var seen = Set<ProvisionCategory>()
        return setup.choices.items.map(\.category).filter { seen.insert($0).inserted }
    }

    private var needsProvider: Bool {
        setup.record?.provision?.actionNeeded ?? 0 > 0
            || setup.plan?.items.contains { $0.action == .actionNeeded && !$0.instanceName.isEmpty } == true
    }

    @ViewBuilder private func resource(_ item: ProvisionPlanItem) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            if item.canSelect {
                Toggle(item.label, isOn: Binding(get: { setup.choices.contains(item) }, set: { setup.choices.set(item, selected: $0) }))
                    .tint(Theme.accentFill)
                    .disabled(!setup.choices.canToggle(item))
            } else {
                Text(verbatim: item.label)
            }
            Text(verbatim: ([item.action.rawValue] + [item.reason, item.advisory].filter { !$0.isEmpty }).joined(separator: " · "))
                .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
        }
    }

    private func run(_ work: @escaping @MainActor () async throws -> Void) { Task { await operation.perform(work) } }
}

struct ProvisionReportView: View {
    let report: ProvisionReport

    var body: some View {
        LabeledContent("Added", value: report.added.formatted())
        LabeledContent("Updated", value: report.updated.formatted())
        if report.unchanged > 0 { LabeledContent("Unchanged", value: report.unchanged.formatted()) }
        if report.skipped > 0 { LabeledContent("Skipped", value: report.skipped.formatted()) }
        if report.failed > 0 { LabeledContent("Failed", value: report.failed.formatted()) }
        if report.actionNeeded > 0 { LabeledContent("Sign-in needed", value: report.actionNeeded.formatted()) }
        ForEach(Array(report.items.enumerated()), id: \.offset) { _, item in
            VStack(alignment: .leading, spacing: 3) {
                LabeledContent(item.label, value: item.action.rawValue)
                if !item.reason.isEmpty { Text(verbatim: item.reason).textStyle(.caption) }
            }
        }
        if report.itemsTruncated { Text("The hub retained only part of the itemized report.") }
    }
}

private extension ProvisionCategory {
    var title: String {
        switch self {
        case .providers: String(localized: "Providers")
        case .credentials: String(localized: "Credentials")
        case .plugins: String(localized: "Plugins and marketplaces")
        case .agentsDoc: "AGENTS.md"
        case .launchDefaults: String(localized: "Launch defaults")
        case .userFiles: String(localized: "User files")
        default: rawValue
        }
    }
}
