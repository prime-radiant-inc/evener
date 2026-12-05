import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct ProviderConfiguration: View {
    let settings: HostSettings
    let entry: InstanceEntry?
    let providers: [ProviderDescriptor]
    let saved: (String) async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var name: String
    @State private var base: String
    @State private var endpoint: String
    @State private var wireProtocol: String
    @State private var surface: String
    @State private var keyEnv: String
    @State private var header: String
    @State private var clientVersion: String
    @State private var variables: String
    @State private var operation = SettingsOperation()

    init(settings: HostSettings, entry: InstanceEntry?, providers: [ProviderDescriptor],
         saved: @escaping (String) async -> Void) {
        self.settings = settings
        self.entry = entry
        self.providers = providers
        self.saved = saved
        _name = State(initialValue: entry?.name ?? "")
        _base = State(initialValue: entry?.base ?? providers.first?.id ?? "")
        _endpoint = State(initialValue: entry?.baseUrl ?? "")
        _wireProtocol = State(initialValue: entry?.protocol ?? "")
        _surface = State(initialValue: entry?.surface ?? "")
        _keyEnv = State(initialValue: entry?.apiKeyEnv ?? "")
        _header = State(initialValue: entry?.credentialHeader ?? "")
        _clientVersion = State(initialValue: entry?.codexClientVersion ?? "")
        let vars = entry?.vars ?? [:]
        _variables = State(initialValue: vars.keys.sorted().map { "\($0)=\(vars[$0] ?? "")" }.joined(separator: "\n"))
    }

    var body: some View {
        PaperForm {
            Section {
                TextField("Connection name", text: $name)
                if entry == nil && !providers.isEmpty {
                    Picker("Provider", selection: $base) {
                        ForEach(providers, id: \.id) { Text($0.name.isEmpty ? $0.id : $0.name).tag($0.id) }
                    }
                } else { TextField("Base provider", text: $base) }
                TextField("Endpoint URL", text: $endpoint).keyboardType(.URL)
            }
            Section("Advanced") {
                TextField("Protocol", text: $wireProtocol)
                TextField("Surface", text: $surface)
                TextField("API key environment variable", text: $keyEnv)
                TextField("Credential header", text: $header)
                TextField("Codex client version", text: $clientVersion)
                TextField("Variables, one NAME=value per line", text: $variables, axis: .vertical)
            }
            SettingsStatus(operation: operation)
        }
        .autocorrectionDisabled().textInputAutocapitalization(.never)
        .navigationTitle(entry == nil ? "Add provider" : "Edit connection")
        .toolbar {
            Button("Save", systemImage: "checkmark") { Task { await operation.perform { try await save(); await saved(name); dismiss() } } }
                .disabled(name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || operation.busy)
        }
    }

    private func save() async throws {
        var vars: [String: String] = [:]
        for line in variables.split(separator: "\n") {
            guard let equal = line.firstIndex(of: "="), equal != line.startIndex else { throw VariableError() }
            let key = String(line[..<equal])
            guard vars[key] == nil else { throw VariableError() }
            vars[key] = String(line[line.index(after: equal)...])
        }
        if let entry {
            var changedVariables: [String: String] = [:]
            for key in Set(vars.keys).union(entry.vars.keys) where vars[key] != entry.vars[key] {
                changedVariables[key] = vars[key] ?? ""
            }
            let edit = InstanceEditParams(
                name: entry.name, newName: name != entry.name ? name : "", base: base != entry.base ? base : "",
                clearBase: base.isEmpty && !entry.base.isEmpty, baseUrl: endpoint != entry.baseUrl ? endpoint : "",
                clearBaseUrl: endpoint.isEmpty && !entry.baseUrl.isEmpty, protocol: wireProtocol != entry.protocol ? wireProtocol : "",
                clearProtocol: wireProtocol.isEmpty && !entry.protocol.isEmpty, surface: surface != entry.surface ? surface : "",
                clearSurface: surface.isEmpty && !entry.surface.isEmpty, vars: changedVariables,
                apiKeyEnv: keyEnv != entry.apiKeyEnv ? keyEnv : "", clearApiKeyEnv: keyEnv.isEmpty && !entry.apiKeyEnv.isEmpty,
                credentialHeader: header != entry.credentialHeader ? header : "",
                clearCredentialHeader: header.isEmpty && !entry.credentialHeader.isEmpty,
                codexClientVersion: clientVersion != entry.codexClientVersion ? clientVersion : "",
                clearCodexClientVersion: clientVersion.isEmpty && !entry.codexClientVersion.isEmpty,
                expectedEndpointFingerprint: entry.endpointFingerprint)
            _ = try await settings.call(.evenerInstanceEdit, edit)
        } else {
            _ = try await settings.call(.evenerInstanceCreate, InstanceCreateParams(
                name: name, base: base, baseUrl: endpoint, protocol: wireProtocol, surface: surface, vars: vars,
                apiKeyEnv: keyEnv, credentialHeader: header, codexClientVersion: clientVersion))
        }
    }

    private struct VariableError: LocalizedError {
        var errorDescription: String? { String(localized: "Enter a unique NAME=value on each line.") }
    }
}
