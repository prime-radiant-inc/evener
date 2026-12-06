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

    var body: some View {
        PaperList {
            ForEach(rows, id: \.name) { row in
                NavigationLink {
                    HostEditor(hub: hub, row: row) { await load() }
                } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        Text(verbatim: row.name).textStyle(.rowTitle)
                        Text(verbatim: [row.address, row.connectionLabel].filter { !$0.isEmpty }.joined(separator: " · "))
                            .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                    }
                }
            }
            if loaded && rows.isEmpty {
                ContentUnavailableView("No remote hosts", systemImage: "network",
                                       description: demo ? Text("The demo runs on one machine.") : Text("Add a host to work with sessions on another machine."))
            }
            if !loaded || operation.error != nil { SettingsStatus(operation: operation) }
        }
        .navigationTitle("Hosts")
        .toolbar { if !demo { Button("Add host", systemImage: "plus") { adding = true } } }
        .navigationDestination(isPresented: $adding) { HostEditor(hub: hub, row: nil) { await load() } }
        .task(id: session.generation) {
            while !Task.isCancelled {
                await load()
                if demo { return }
                do { try await Task.sleep(for: .seconds(10)) } catch { return }
            }
        }
    }

    private func load() async {
        await operation.perform {
            rows = try await session.call(.evenerHostList, NoParams()).hosts
            loaded = true
        }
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
    private var session: HubSession { hub.session }
    @State private var row: HostRow?
    @State private var editBase: HostRow?
    let refresh: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var entry: HostEntry
    @State private var operation = SettingsOperation()
    @State private var planned: HostPlanPlanned?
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
    @State private var deployID = UUID().uuidString

    private enum Action: String, Identifiable {
        case remove, restart, deploy, credentials
        var id: Self { self }
        var title: LocalizedStringKey {
            switch self {
            case .remove: "Remove host"
            case .restart: "Restart host"
            case .deploy: "Deploy"
            case .credentials: "Push provider credentials"
            }
        }
    }

    init(hub: HubScope, row: HostRow?, refresh: @escaping () async -> Void) {
        self.hub = hub
        _row = State(initialValue: row)
        _editBase = State(initialValue: row)
        self.refresh = refresh
        _entry = State(initialValue: row?.entry ?? HostEntry())
    }

    var body: some View {
        PaperForm {
            Section("Connection") {
                TextField("Name", text: $entry.name).disabled(row != nil)
                TextField("SSH address", text: $entry.address)
                TextField("SSH user", text: $entry.user)
                TextField("Private key path on hub", text: $entry.keyPath)
                DisclosureGroup("Paths and listener") {
                    TextField("Evener executable", text: $entry.evenerPath)
                    TextField("Configuration path", text: $entry.configPath)
                    TextField("Listen address", text: $entry.addr)
                    TextField("Project roots, one per line", text: Binding(get: { entry.roots.joined(separator: "\n") },
                              set: { entry.roots = $0.components(separatedBy: "\n") }), axis: .vertical)
                }
            }.disabled(row?.removed == true || registrationMissing)
            .autocorrectionDisabled().textInputAutocapitalization(.never)
            if let row {
                Section("Status") {
                    LabeledContent("Connection", value: row.connectionLabel)
                    if !row.serverVersion.isEmpty { LabeledContent("Version", value: row.serverVersion) }
                    if !row.hubVersion.isEmpty { LabeledContent("Hub build", value: row.hubVersion) }
                    let platform = [row.os, row.arch].filter { !$0.isEmpty }.joined(separator: " · ")
                    if !platform.isEmpty { LabeledContent("Platform", value: platform) }
                    if let diagnostic = row.lastAttachDiagnostic {
                        DisclosureGroup(diagnostic.summary) { Text(verbatim: diagnostic.detail).textSelection(.enabled) }
                    } else if !row.lastAttachError.isEmpty { Text(verbatim: row.lastAttachError) }
                    if let retained = row.retainedRows { LabeledContent("Retained rows", value: retained.formatted()) }
                    if !registrationMissing && row.openRemnantId.isEmpty && !row.removed && repairID == nil {
                        Button("Connect") { perform {
                            let result = try await session.call(.evenerHostAttach, HostAttachParams(host: row.name))
                            await readCurrent()
                            if !result.attached { operation.error = String(localized: "The host did not attach.") }
                        } }.disabled(row.attached || row.midAttach)
                        Button("Review deployment") { perform {
                            switch try await session.call(.evenerHostPlan, HostPlanParams(name: row.name)) {
                            case .hostPlanPlanned(let plan):
                                planned = plan
                                deployID = UUID().uuidString
                            case .hostPlanNoToken(let refusal):
                                planned = nil
                                operation.error = refusal.diagnostic?.summary ?? refusal.staleFacts.message
                            case .unknown: operation.error = String(localized: "The hub returned an unfamiliar deployment plan.")
                            }
                        } }
                        Button("Restart host") { ask(.restart, for: row) }
                    }
                }
                if !registrationMissing, let id = repairID {
                    HostTeardownSection(id: id, escalated: escalated, host: row.name, session: session) { result in
                        await settle(result, dismissOnCompletion: false)
                    }.id(id)
                }
                if let planned, !registrationMissing && row.openRemnantId.isEmpty && !row.removed {
                    Section("Deployment plan") {
                        if !planned.plan.runningVersion.isEmpty {
                            LabeledContent("Running revision", value: planned.plan.runningVersion)
                            LabeledContent("Running health", value: planned.plan.runningHealthy ? String(localized: "Healthy") : String(localized: "Unhealthy"))
                        }
                        if !planned.plan.runningProcessStartTime.isEmpty {
                            LabeledContent("Process started", value: planned.plan.runningProcessStartTime)
                        }
                        LabeledContent("Strategy", value: planned.plan.strategy)
                        LabeledContent("Target", value: planned.plan.targetRevision)
                        LabeledContent("Install path", value: planned.plan.targetPath)
                        Button("Deploy") { ask(.deploy, for: row) }
                    }
                }
                if session.features.hostProvisionV1, !registrationMissing, !row.removed, repairID == nil {
                    Section {
                        NavigationLink {
                            HostProvisionView(hub: hub, host: row)
                                .id(row.incarnationId + "." + String(row.generation))
                        } label: { Label("Provision configuration", systemImage: "shippingbox") }
                    }
                }
                if !operations.isEmpty {
                    Section("Host operations") {
                        ForEach(operations, id: \.id) { record in
                            DisclosureGroup(record.kind + " · " + record.state.rawValue) {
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
                if !registrationMissing && row.attached && !row.removed && repairID == nil {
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
                if !registrationMissing && !row.removed && repairID == nil {
                    Button("Remove host", role: .destructive) { ask(.remove, for: row) }
                }
            }
            if let current = reviewRow {
                Section("Current registration") {
                    LabeledContent("Host", value: current.name)
                    LabeledContent("Address", value: current.address)
                    Button("Use current host configuration") { adopt(current) }
                }
            }
            if let readError { Text(verbatim: readError).font(.caption).foregroundStyle(Theme.inkSecondary) }
            SettingsStatus(operation: operation)
        }
        .disabled(operation.busy)
        .navigationTitle(row?.name ?? String(localized: "Add host"))
        .toolbar {
            Button("Save", systemImage: "checkmark") { perform {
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
            } }.disabled(operation.busy || entry.name.isEmpty || entry.address.isEmpty || row?.removed == true
                          || registrationMissing || repairID != nil || reviewRow != nil)
        }
        .onChange(of: entry) { mutationID = UUID().uuidString }
        .task(id: session.generation) {
            if pushed != nil {
                pushed = nil
                operation.error = String(localized: "The connection changed. The previous credential report belongs to the earlier connection.")
            }
            while !Task.isCancelled {
                if row != nil || repairID != nil { await readCurrent(name: row?.name ?? entry.name) }
                do { try await Task.sleep(for: .seconds(6)) } catch { return }
            }
        }
        .confirmationDialog(row?.name ?? "", isPresented: Binding(get: { confirm != nil }, set: { if !$0 { confirm = nil } }),
                            presenting: confirm) { action in
            Button(action.title, role: .destructive) {
                if let expected = confirmRow { perform { try await apply(action, to: expected) } }
            }
        } message: { action in
            if action == .credentials {
                Text("Send this hub’s stored provider API keys to matching provider instances on \(confirmRow?.name ?? "").")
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
            guard let planned, planned.plan.host == host.name, planned.plan.generation == host.generation
            else { throw HostSettingsError.changed }
            trackedOperation = try await session.call(.evenerHostDeploy, HostDeployParams(name: host.name, token: planned.token, operationId: deployID)).id
            self.planned = nil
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
                planned = nil
                readError = String(localized: "This host is no longer registered.")
                return
            }
            registrationMissing = false
            if let old = row, old.generation != fresh.generation || old.incarnationId != fresh.incarnationId {
                planned = nil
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
