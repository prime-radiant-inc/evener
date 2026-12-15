import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct HostInventory: View {
    let hub: HubScope
    private var session: HubSession { hub.session }
    private var demo: Bool { hub.isDemo }
    @State private var rows: [HostRow] = []
    @State private var loaded = false
    @State private var operation = SettingsOperation()
    @State private var adding = false
    @State private var updating = false
    @State private var receipts: [String: OperationRecord] = [:]

    var body: some View {
        PaperList {
            Section {
                Picker("Host view", selection: $updating) {
                    Text("Manage").tag(false)
                    Text("Update hubs").tag(true)
                }
                .modifier(SettingsPickerStyle())
                .accessibilityIdentifier("hosts.mode")
            } footer: {
                if updating && !rows.isEmpty {
                    Text("Choose one host to review its update. A new review replaces the previous plan for that host.")
                }
            }
            ForEach(rows, id: \.name) { row in
                let receipt = receipt(for: row)
                NavigationLink {
                    HostEditor(hub: hub, row: row, updating: updating, report: { receipts[$0.host] = $0 }) { await load() }
                } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(verbatim: row.name).textStyle(.rowTitle)
                        if updating && !row.hubVersion.isEmpty {
                            Text(row.attached ? "Running \(row.hubVersion)" : "Last seen \(row.hubVersion)").textStyle(.supporting)
                        }
                        Text(verbatim: [row.address, row.connectionLabel].filter { !$0.isEmpty }.joined(separator: " · "))
                            .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        if let receipt { Text(verbatim: receipt.summary).textStyle(.caption) }
                    }
                }.accessibilityIdentifier("hosts.row." + row.name)
            }
            if loaded && rows.isEmpty {
                ContentUnavailableView(updating ? "No remote hubs to update" : "No remote hosts", systemImage: "network",
                                       description: demo ? Text("The demo runs on one machine.") : Text("Add a host to work with sessions on another machine."))
                    .accessibilityIdentifier(updating ? "hosts.emptyUpdates" : "hosts.empty")
            }
            if !loaded || operation.error != nil { SettingsStatus(operation: operation) }
        }
        .navigationTitle("Hosts")
        .toolbarTitleDisplayMode(.inline)
        .toolbar { if !demo && (!updating || rows.isEmpty) { Button("Add host", systemImage: "plus") { adding = true } } }
        .navigationDestination(isPresented: $adding) { HostEditor(hub: hub, row: nil) { await load() } }
        .task(id: session.generation) {
            while !Task.isCancelled {
                await load()
                if demo { return }
                do { try await Task.sleep(for: .seconds(10)) } catch { return }
            }
        }
    }

    private func receipt(for host: HostRow) -> OperationRecord? {
        guard let record = receipts[host.name], record.generation == host.generation,
              record.incarnationId == host.incarnationId else { return nil }
        return record
    }

    private func load() async {
        await operation.perform {
            rows = try await session.call(.evenerHostList, NoParams()).hosts
            loaded = true
            for host in rows {
                guard let record = receipt(for: host), record.inProgress else { continue }
                let records = try await session.hostOperations(for: host, tracking: record.id)
                if let current = records.first(where: { $0.id == record.id }) { receipts[host.name] = current }
            }
        }
    }
}

private extension OperationRecord {
    var summary: String {
        let status = state == .orphanUnverified ? String(localized: "Outcome unconfirmed") : state.rawValue
        return kind.capitalized + " · " + status
    }
}

private extension HostRow {
    var connectionLabel: String {
        if !openRemnantId.isEmpty { return String(localized: "Teardown needs attention") }
        if removed { return String(localized: "Removed") }
        if midAttach { return String(localized: "Connecting") }
        return attached ? String(localized: "Connected") : String(localized: "Disconnected")
    }

    var entry: HostEntry {
        HostEntry(name: name, address: address, user: user, keyPath: keyPath, evenerPath: evenerPath,
            configPath: configPath, addr: addr, roots: roots)
    }
}

private struct HostEditor: View {
    let hub: HubScope
    let updating: Bool
    let report: (OperationRecord) -> Void
    private var session: HubSession { hub.session }
    @State private var row: HostRow?
    @State private var editBase: HostRow?
    let refresh: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var entry: HostEntry
    @State private var operation = SettingsOperation()
    @State private var review: HostUpdateReview
    @State private var reviewOnOpen: Bool
    @State private var operations: [OperationRecord] = []
    @State private var trackedOperation: String?
    @State private var confirm: Action?
    @State private var confirmRow: HostRow?
    @State private var confirmGeneration = 0
    @State private var readTicket = 0
    @State private var receipt: HostRegistryReceipt?
    @State private var readError: String?
    @State private var registrationMissing = false
    @State private var pushed: HostPushCredentialsResponse?
    @State private var mutationID = UUID().uuidString
    @State private var removeID = UUID().uuidString
    @State private var restartID = UUID().uuidString

    private enum Action: String, Identifiable {
        case remove, restart, deploy, credentials
        var id: Self { self }
        var title: LocalizedStringKey {
            switch self {
            case .remove: "Remove host"
            case .restart: "Restart hub"
            case .deploy: "Deploy"
            case .credentials: "Push provider credentials"
            }
        }
    }

    init(hub: HubScope, row: HostRow?, updating: Bool = false, report: @escaping (OperationRecord) -> Void = { _ in },
         refresh: @escaping () async -> Void) {
        self.hub = hub
        self.updating = updating && row?.canReviewUpdate == true
        self.report = report
        _reviewOnOpen = State(initialValue: self.updating)
        _review = State(initialValue: HostUpdateReview(session: hub.session))
        _row = State(initialValue: row)
        _editBase = State(initialValue: row)
        self.refresh = refresh
        _entry = State(initialValue: row?.entry ?? HostEntry())
    }

    var body: some View {
        PaperForm {
            SettingsStatus(operation: operation)
            if let readError { Text(verbatim: readError).font(.caption).foregroundStyle(Theme.inkSecondary) }
            if let row {
                if !registrationMissing && repairID == nil && row.canReviewUpdate { maintenance(row) }
                Section("Host") {
                    LabeledContent("Connection", value: row.connectionLabel)
                    if !row.hubVersion.isEmpty {
                        LabeledContent(row.attached ? "Hub build" : "Last seen build", value: row.hubVersion)
                    }
                    DisclosureGroup("Host details") {
                        LabeledContent("Address", value: row.address)
                        if !row.serverVersion.isEmpty { LabeledContent("Version", value: row.serverVersion) }
                        let platform = [row.os, row.arch].filter { !$0.isEmpty }.joined(separator: " · ")
                        if !platform.isEmpty { LabeledContent("Platform", value: platform) }
                    }
                    if let diagnostic = row.lastAttachDiagnostic {
                        DisclosureGroup(diagnostic.summary) { Text(verbatim: diagnostic.detail).textSelection(.enabled) }
                    } else if !row.lastAttachError.isEmpty { Text(verbatim: row.lastAttachError) }
                    if let retained = row.retainedRows { LabeledContent("Retained rows", value: retained.formatted()) }
                    if !registrationMissing && row.openRemnantId.isEmpty && !row.removed && repairID == nil && !row.attached {
                        Button("Connect") { perform {
                            let result = try await session.call(.evenerHostAttach, HostAttachParams(host: row.name))
                            await readCurrent()
                            if !result.attached { operation.error = String(localized: "The host did not attach.") }
                        } }.disabled(row.midAttach)
                    }
                }
                if !registrationMissing, let id = repairID {
                    HostTeardownSection(id: id, escalated: escalated, host: row.name, session: session) { result in
                        await settle(result, dismissOnCompletion: false)
                    }.id(id)
                }
                if !updating, session.features.hostProvisionV1, !registrationMissing, !row.removed, repairID == nil {
                    Section {
                        NavigationLink {
                            HostProvisionView(hub: hub, host: row)
                                .id(row.incarnationId + "." + String(row.generation))
                        } label: { Label("Provision configuration", systemImage: "shippingbox") }
                    }
                }
                if !operations.isEmpty {
                    DisclosureGroup("Host operations (\(operations.count))") {
                        ForEach(operations, id: \.id) { record in
                            DisclosureGroup(record.summary) {
                                if let report = record.provision { ProvisionReportView(report: report) }
                                ForEach(Array(record.progress.enumerated()), id: \.offset) { _, step in Text(verbatim: step.message) }
                                if let result = record.result {
                                    if !result.message.isEmpty { Text(verbatim: result.message).textSelection(.enabled) }
                                    if let detail = result.diagnostic?.detail, !detail.isEmpty {
                                        Text(verbatim: detail).textSelection(.enabled)
                                    }
                                }
                            }
                        }
                    }
                }
                if !updating && !registrationMissing && row.attached && !row.removed && repairID == nil {
                    Section("Provider credentials") {
                        Button("Push provider credentials", systemImage: "key") { ask(.credentials, for: row) }
                            .disabled(!session.isConnectionReady)
                        if let pushed {
                            if pushed.results.isEmpty { Text("No instances to update.").foregroundStyle(Theme.inkSecondary) }
                            ForEach(pushed.results, id: \.instance) { credential in
                                LabeledContent(credential.instance, value: credential.action)
                                if !credential.reason.isEmpty { Text(verbatim: credential.reason).font(.caption).foregroundStyle(Theme.inkSecondary) }
                            }
                        }
                    }
                }
            }
            if let current = reviewRow {
                Section("Current registration") {
                    LabeledContent("Host", value: current.name)
                    LabeledContent("Address", value: current.address)
                    Button("Use current host configuration") { adopt(current) }
                }
            }
            if !updating {
                Section("Connection") {
                    if row == nil { TextField("Name", text: $entry.name) }
                    TextField("SSH address", text: $entry.address)
                    DisclosureGroup("Connection options and roots") {
                        TextField("SSH user", text: $entry.user)
                        TextField("Private key path on hub", text: $entry.keyPath)
                        TextField("Evener executable", text: $entry.evenerPath)
                        TextField("Configuration path", text: $entry.configPath)
                        TextField("Listen address", text: $entry.addr)
                        TextField("Project roots, one per line", text: Binding(get: { entry.roots.joined(separator: "\n") },
                                  set: { entry.roots = $0.components(separatedBy: "\n") }), axis: .vertical)
                    }
                }.disabled(row?.removed == true || registrationMissing)
                .autocorrectionDisabled().textInputAutocapitalization(.never)
                if let row, !registrationMissing && !row.removed && repairID == nil {
                    Button("Remove host", role: .destructive) { ask(.remove, for: row) }
                }
            }
        }
        .disabled(operation.busy)
        .navigationTitle(row?.name ?? String(localized: "Add host"))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            if !updating && entry != editBase?.entry {
                Button("Save", systemImage: "checkmark") { perform { try await save() } }
                    .disabled(operation.busy || entry.name.isEmpty || entry.address.isEmpty || row?.removed == true
                              || registrationMissing || repairID != nil || reviewRow != nil)
            }
        }
        .onChange(of: entry) { mutationID = UUID().uuidString }
        .task(id: session.generation) {
            review.cancel()
            confirm = nil
            if pushed != nil {
                pushed = nil
                operation.error = String(localized: "The connection changed. The previous credential report belongs to the earlier connection.")
            }
            while !Task.isCancelled {
                if row != nil || repairID != nil { await readCurrent(name: row?.name ?? entry.name) }
                if reviewOnOpen && !Task.isCancelled {
                    reviewOnOpen = false
                    if let row, row.canReviewUpdate, reviewRow == nil, !registrationMissing,
                       readError == nil, !operations.contains(where: \.inProgress) {
                        await operation.perform { try await review.select(row) }
                    }
                }
                do { try await Task.sleep(for: .seconds(6)) } catch { return }
            }
        }
        .confirmationDialog(row?.name ?? "", isPresented: Binding(get: { confirm != nil }, set: { if !$0 { confirm = nil } }),
                            titleVisibility: .visible, presenting: confirm) { action in
            Button(action.title, role: action == .deploy ? nil : .destructive) {
                if let expected = confirmRow { perform { try await apply(action, to: expected) } }
            }
        } message: { action in
            if action == .credentials {
                Text("Send this hub’s stored provider API keys to matching provider instances on \(confirmRow?.name ?? "").")
            } else if action == .deploy, let plan = review.plan {
                Text(plan.restartFollows ? "Deploy to \(plan.host) and restart its hub?" : "Deploy to \(plan.host) without restarting its hub?")
            } else if action == .restart {
                Text("Restart the hub on \(confirmRow?.name ?? "") without installing an update?")
            }
        }
    }

    private func save() async throws {
        var edited = entry
        edited.roots.removeAll(where: \.isEmpty)
        if let row = editBase {
            let result = try await session.call(.evenerHostUpdate, HostUpdateParams(
                name: row.name, entry: edited, mutationId: mutationID, expectedGeneration: row.generation,
                expectedIncarnationId: row.incarnationId))
            await settle(HostRegistryReceipt(result))
        } else {
            let result = try await session.call(.evenerHostAdd, HostAddParams(entry: edited, mutationId: mutationID))
            await settle(HostRegistryReceipt(result))
        }
    }

    @ViewBuilder private func maintenance(_ host: HostRow) -> some View {
        Section("Hub maintenance") {
            if let record = operations.first(where: { $0.inProgress || $0.id == trackedOperation }) ?? operations.first {
                Text(verbatim: record.summary).textStyle(.supporting)
                if let result = record.result, !result.ok, !result.message.isEmpty { Text(verbatim: result.message) }
            }
            if let plan = review.plan {
                if !plan.runningVersion.isEmpty { LabeledContent("Running", value: plan.runningVersion) }
                LabeledContent("Target", value: plan.targetRevision.isEmpty ? plan.controllerRevision : plan.targetRevision)
                if !plan.channel.isEmpty { LabeledContent("Channel", value: plan.channel) }
                if plan.strategy == "remote-installer" && plan.channel == "snapshot" {
                    Text("The snapshot may advance before installation.")
                }
                Text(plan.restartFollows ? "The hub restarts after deployment." : "The hub won't restart after deployment.")
                DisclosureGroup("Deployment details") {
                    if !plan.runningVersion.isEmpty {
                        LabeledContent("Running health", value: plan.runningHealthy ? String(localized: "Healthy") : String(localized: "Unhealthy"))
                    }
                    if !plan.runningProcessStartTime.isEmpty { LabeledContent("Process started", value: plan.runningProcessStartTime) }
                    if !plan.strategy.isEmpty { LabeledContent("Strategy", value: plan.strategy) }
                    LabeledContent("Install path", value: plan.targetPath)
                }
                Button("Deploy to \(host.name)") { ask(.deploy, for: host) }
                    .disabled(operations.contains(where: \.inProgress))
                    .accessibilityIdentifier("hosts.deploy")
                Button("Cancel review") { review.cancel() }
            } else {
                Button("Review update", systemImage: "arrow.down.circle") { perform { try await review.select(host) } }
                    .disabled(operations.contains(where: \.inProgress))
                Button("Restart hub", systemImage: "arrow.clockwise") { ask(.restart, for: host) }
                    .disabled(operations.contains(where: \.inProgress))
            }
        }
    }

    private var reviewRow: HostRow? {
        switch receipt {
        case .ambiguous(let observed): return row ?? observed
        case .collision(let winner): return row ?? winner
        default:
            guard let row, let editBase, row.generation != editBase.generation || row.incarnationId != editBase.incarnationId
            else { return nil }
            return row
        }
    }

    private var repairID: String? {
        if let id = row?.openRemnantId, !id.isEmpty { return id }
        if case .repair(let id, _, _) = receipt, !id.isEmpty { return id }
        return nil
    }

    private var escalated: Bool {
        if row?.escalationAgeSec != nil { return true }
        if case .repair(let id, _, let eligible) = receipt { return id == repairID && eligible }
        return false
    }

    private func ask(_ action: Action, for row: HostRow) {
        confirmRow = row
        confirmGeneration = session.generation
        confirm = action
    }

    private func adopt(_ current: HostRow) {
        row = current
        entry = current.entry
        editBase = current
        mutationID = UUID().uuidString
        receipt = nil
        operation.error = nil
    }

    private func apply(_ action: Action, to host: HostRow) async throws {
        switch action {
        case .remove:
            let result = try await session.call(.evenerHostRemove, HostRemoveParams(name: host.name,
                mutationId: removeID, expectedGeneration: host.generation, expectedIncarnationId: host.incarnationId))
            await settle(HostRegistryReceipt(result))
        case .restart:
            trackedOperation = try await session.call(.evenerHostRestart, HostRestartParams(name: host.name, operationId: restartID,
                generation: host.generation, incarnationId: host.incarnationId)).id
            restartID = UUID().uuidString
            await readCurrent()
        case .deploy:
            guard let row, row.generation == host.generation, row.incarnationId == host.incarnationId,
                  !registrationMissing, repairID == nil else { throw HostSettingsError.changed }
            trackedOperation = try await review.deploy(to: row)
            await readCurrent()
        case .credentials:
            guard session.generation == confirmGeneration else { throw HostSettingsError.changed }
            pushed = nil
            let report = try await session.pushCredentials(to: host)
            guard row?.incarnationId == host.incarnationId, row?.generation == host.generation else { throw HostSettingsError.changed }
            pushed = report
        }
    }

    private func settle(_ result: HostRegistryReceipt, dismissOnCompletion: Bool = true) async {
        receipt = result
        await refresh()
        switch result {
        case .complete:
            if dismissOnCompletion { dismiss() } else { await readCurrent() }
        case .ambiguous:
            operation.error = String(localized: "An entry was found. Review it before making another change.")
            await readCurrent(name: entry.name)
        case .collision:
            operation.error = String(localized: "Another host change took precedence. The inventory has been refreshed.")
            await readCurrent(name: entry.name)
        case .repair(_, let seam, _):
            operation.error = String(localized: "The registry change was saved. Teardown still needs attention at \(seam).")
            await readCurrent(name: row?.name ?? entry.name)
        case .unknown:
            operation.error = String(localized: "The hub returned an unfamiliar outcome. Check the refreshed inventory.")
        }
    }

    private func readCurrent(name: String? = nil) async {
        guard let name = name ?? row?.name else { return }
        readTicket += 1
        let ticket = readTicket
        do {
            // Status only serves live registrations. The registry list also
            // owns removed entries whose teardown is still outstanding.
            let inventory = try await session.call(.evenerHostList, NoParams()).hosts
            guard ticket == readTicket, !Task.isCancelled else { return }
            guard let fresh = inventory.first(where: { $0.name == name }) else {
                registrationMissing = true
                operations = []
                pushed = nil
                review.cancel()
                confirm = nil
                readError = String(localized: "This host is no longer registered.")
                return
            }
            registrationMissing = false
            if !fresh.canReviewUpdate {
                review.cancel()
                confirm = nil
            }
            if let old = row, old.generation != fresh.generation || old.incarnationId != fresh.incarnationId {
                review.cancel()
                pushed = nil
                operations = []
                trackedOperation = nil
                confirm = nil
                removeID = UUID().uuidString
                restartID = UUID().uuidString
            }
            row = fresh
            if case .repair(let id, _, _) = receipt, fresh.openRemnantId != id {
                receipt = nil
                operation.error = nil
            }
            let records = try await session.hostOperations(for: fresh, tracking: trackedOperation)
            guard ticket == readTicket, !Task.isCancelled else { return }
            operations = records
            if let record = records.first(where: { $0.id == trackedOperation }) ?? records.first(where: \.inProgress) {
                report(record)
            }
            readError = nil
        } catch {
            if ticket == readTicket, !Task.isCancelled { readError = error.localizedDescription }
        }
    }

    private func perform(_ action: @escaping @MainActor () async throws -> Void) { Task { await operation.perform(action) } }
}

private struct HostTeardownSection: View {
    let id: String
    let escalated: Bool
    let host: String
    let session: HubSession
    let settled: (HostRegistryReceipt) async -> Void

    @State private var operation = SettingsOperation()
    @State private var recovering = false
    @State private var operatorName = ""
    @State private var statement = ""
    @State private var observed = Date()

    var body: some View {
        Section("Teardown recovery") {
            LabeledContent("Remnant", value: id).textSelection(.enabled)
            if recovering {
                Text("Verify the remote target is absent outside Evener. Record who verified it and when.")
                TextField("Operator", text: $operatorName)
                TextField("teardown-verified-absent", text: $statement).textInputAutocapitalization(.never).autocorrectionDisabled()
                    .accessibilityLabel("Attestation statement")
                DatePicker("Observed at", selection: $observed, in: ...Date())
                Button("Submit attestation", role: .destructive) {
                    let attestation = HostTeardownAttestation(operator: operatorName.trimmingCharacters(in: .whitespacesAndNewlines),
                        statement: statement, observedAt: observed.ISO8601Format())
                    Task { await operation.perform {
                        let answer = try await session.call(.evenerHostTeardownRecover, HostTeardownRecoverParams(remnantId: id, attestation: attestation))
                        await settled(HostRegistryReceipt(answer, host: host, remnant: id))
                    } }
                }.disabled(operatorName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || statement != "teardown-verified-absent")
                Button("Cancel recovery") { recovering = false }
            } else {
                Button("Retry teardown") {
                    Task { await operation.perform {
                        let answer = try await session.call(.evenerHostTeardownRetry, HostTeardownRetryParams(remnantId: id))
                        await settled(HostRegistryReceipt(answer))
                    } }
                }
                if escalated { Button("Record verified removal") { recovering = true } }
            }
            SettingsStatus(operation: operation)
        }.disabled(operation.busy)
    }
}
