import AppWire
import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

@MainActor @Observable
final class SettingsOperation {
    private(set) var busy = false
    var error: String?
    @ObservationIgnored private var waitingReads: [UUID: CheckedContinuation<Void, Never>] = [:]

    /// Reconnection or a changed endpoint can request a read while an edit
    /// is finishing. The next read must observe the result of that edit.
    func read(_ work: @MainActor () async throws -> Void) async {
        while busy && !Task.isCancelled {
            let id = UUID()
            await withTaskCancellationHandler {
                await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                    if Task.isCancelled || !busy {
                        continuation.resume()
                    } else {
                        waitingReads[id] = continuation
                    }
                }
            } onCancel: {
                Task { @MainActor [weak self] in
                    self?.resumeWaitingRead(id)
                }
            }
        }
        if !Task.isCancelled { await perform(work) }
    }

    private func resumeWaitingRead(_ id: UUID) {
        waitingReads.removeValue(forKey: id)?.resume()
    }

    func perform(_ work: @MainActor () async throws -> Void) async {
        guard !busy else { return }
        busy = true
        error = nil
        defer {
            busy = false
            let readers = Array(waitingReads.values)
            waitingReads.removeAll()
            for reader in readers { reader.resume() }
        }
        do {
            try await work()
        } catch is CancellationError {
        } catch {
            self.error = (error as? WireCallError)?.message ?? error.localizedDescription
        }
    }
}

struct SettingsStatus: View {
    let operation: SettingsOperation

    var body: some View {
        if operation.busy { ProgressView().accessibilityLabel("Contacting hub") }
        if let error = operation.error {
            Label(error, systemImage: "exclamationmark.circle").foregroundStyle(Theme.ink).textSelection(.enabled)
        }
    }
}

struct AdministrationView: View {
    let hub: HubScope
    @State private var hosts: [HostRow] = []
    @State private var host = LaunchHost.local
    @State private var operation = SettingsOperation()

    private var settings: HostSettings { HostSettings(session: hub.session, host: host) }

    var body: some View {
        PaperForm {
            Section("This hub") {
                NavigationLink { HubUpdatesView(hub: hub) } label: {
                    Label("Hub updates", systemImage: "arrow.down.circle")
                }
                .accessibilityIdentifier("settings.hubUpdates")
                NavigationLink { HubDetailsView(hub: hub) } label: {
                    Label("Hub details", systemImage: "server.rack")
                }
                .accessibilityIdentifier("settings.hubDetails")
                NavigationLink { ResidentDaemonsView(hub: hub) } label: {
                    Label("Resident daemons", systemImage: "cpu")
                }
                .accessibilityIdentifier("settings.residents")
            }
            // A row's glyph is never the accent: indigo is for what acts.
            .listItemTint(Theme.inkTertiary)
            Section("Remote hosts") {
                NavigationLink { HostInventory(hub: hub) } label: {
                    Label("Manage hosts and updates", systemImage: "network")
                }
                .accessibilityIdentifier("settings.hosts")
            }
            .listItemTint(Theme.inkTertiary)
            Section {
                if !hosts.isEmpty {
                    Picker("Configure host", selection: $host) {
                        Text("This hub").tag(LaunchHost.local)
                        ForEach(hosts.filter { !$0.removed && !LaunchHost.isLocal($0.name) }, id: \.name) {
                            Text($0.name).tag($0.name)
                        }
                    }
                }
                NavigationLink { ProviderSettings(settings: settings, demo: hub.isDemo) } label: {
                    Label("Providers and credentials", systemImage: "key")
                }
                NavigationLink { PluginSettings(settings: settings) } label: {
                    Label("Plugins", systemImage: "puzzlepiece.extension")
                }
                .accessibilityIdentifier("settings.plugins")
                NavigationLink { LaunchDefaultsView(settings: settings, mcp: true) } label: {
                    Label("MCP servers", systemImage: "point.3.connected.trianglepath.dotted")
                }
                .accessibilityIdentifier("settings.mcp")
                NavigationLink { InstructionsEditor(settings: settings) } label: {
                    Label("AGENTS.md", systemImage: "doc.text")
                }
                .accessibilityIdentifier("settings.instructions")
                NavigationLink { LaunchDefaultsView(settings: settings, mcp: false) } label: {
                    Label("Launch defaults", systemImage: "slider.horizontal.3")
                }
            } header: { Text("Configure \(host == LaunchHost.local ? hub.hub.name : host)") } footer: {
                if hub.isDemo { Text("Demo changes last until you leave. Pair a hub to configure its hosts and provider accounts.") }
            }
            .listItemTint(Theme.inkTertiary)
            SettingsStatus(operation: operation)
        }
        .navigationTitle("Manage hub")
        .task(id: hub.session.generation) {
            await operation.read { hosts = try await hub.session.call(.evenerHostList, NoParams()).hosts }
        }
    }
}

private struct InstructionsEditor: View {
    let settings: HostSettings
    @State private var document: AgentsDocResponse?
    @State private var text = ""
    @State private var operation = SettingsOperation()

    var body: some View {
        PaperForm {
            if let document {
                Section {
                    TextEditor(text: $text)
                        .scrollContentBackground(.hidden)
                        .font(.system(.body, design: .monospaced))
                        .readingCodeSize()
                        .autocorrectionDisabled().textInputAutocapitalization(.never)
                        .frame(minHeight: 250).accessibilityLabel("Agent instructions")
                        .accessibilityIdentifier("settings.instructions.text")
                } footer: { Text(verbatim: document.path) }
            }
            SettingsStatus(operation: operation)
        }
        .navigationTitle("AGENTS.md")
        .toolbar {
            Button("Save", systemImage: "checkmark") {
                Task { await operation.perform {
                    if let document { self.document = try await settings.saveInstructions(text, original: document.content) }
                } }
            }.disabled(document == nil || text == document?.content || operation.busy)
                .accessibilityIdentifier("settings.instructions.save")
        }
        .task {
            await settings.followChanges([WireNotification<AgentsDocResponse>.evenerSettingsAgentsDocChanged.name]) {
                guard document == nil || text == document?.content else { return }
                await operation.read {
                    let loaded = try await settings.call(.evenerSettingsAgentsDocGet, NoParams())
                    guard document == nil || text == document?.content else { return }
                    document = loaded
                    text = loaded.content
                }
            }
        }
    }
}
