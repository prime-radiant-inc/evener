import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct ProviderSettings: View {
    let settings: HostSettings
    let demo: Bool
    @State private var listing: InstanceListResponse?
    @State private var operation = SettingsOperation()
    @State private var adding = false

    var body: some View {
        PaperList {
            if let listing {
                ForEach(listing.diagnostics, id: \.self) { Text(verbatim: $0) }
                ForEach(listing.instances.filter { !$0.hidden || !$0.loadError.isEmpty }, id: \.name) { item in
                    if demo {
                        DisclosureGroup(item.name) {
                            ForEach(item.models, id: \.id) { Text(verbatim: $0.id) }
                        }
                    } else {
                        NavigationLink {
                            ProviderDetail(settings: settings, entry: item, writable: !listing.writesRefused) { await load() }
                        } label: {
                            LabeledContent(item.name, value: status(of: item))
                        }
                    }
                }
                if listing.instances.isEmpty { Text("No provider connections") }
            }
            SettingsStatus(operation: operation)
        }
        .navigationTitle("Providers")
        .toolbar {
            Button("Add provider", systemImage: "plus") { adding = true }
                .disabled(listing == nil || listing?.writesRefused == true)
        }
        .navigationDestination(isPresented: $adding) {
            if let listing { ProviderConfiguration(settings: settings, entry: nil, providers: listing.availableProviders) { _ in await load() } }
        }
        .task { await settings.followChanges([WireNotification<EvenerAuthUpdatedParams>.evenerAuthUpdated.name], refresh: load) }
    }

    private func load() async {
        await operation.read { listing = try await settings.call(.evenerInstanceList, NoParams()) }
    }

    private func status(of entry: InstanceEntry) -> String {
        if !entry.loadError.isEmpty { return String(localized: "Needs repair") }
        return entry.isDefault ? String(localized: "Default") : entry.providerId
    }
}

private struct ProviderDetail: View {
    let settings: HostSettings
    @State var entry: InstanceEntry
    let writable: Bool
    let refresh: () async -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var status: AuthStatusResponse?
    @State private var operation = SettingsOperation()
    @State private var result = ""
    @State private var secret = ""
    @State private var mode = ""
    @State private var confirm: Removal?
    @State private var signIn = ProviderSignIn()
    @State private var redirectURL = ""
    private enum Removal {
        case storedCredential, account, connection
        var title: LocalizedStringKey {
            switch self {
            case .storedCredential: "Clear stored credential"
            case .account: "Sign out of account"
            case .connection: "Remove connection"
            }
        }
    }

    var body: some View {
        PaperForm {
            Section("Connection") {
                if !entry.loadError.isEmpty { Text(verbatim: entry.loadError).textSelection(.enabled) }
                if !entry.baseUrl.isEmpty { LabeledContent("Endpoint", value: entry.baseUrl) }
                if let status {
                    LabeledContent("Credential", value: status.activeSource.isEmpty ? String(localized: "None") : status.activeSource)
                    if !status.email.isEmpty { LabeledContent("Account", value: status.email) }
                    if !status.error.isEmpty { Text(verbatim: status.error) }
                }
                Button("Test connection") { run {
                    let response = try await settings.call(.evenerAuthTest, AuthTestParams(
                        provider: entry.name, expectedEndpointFingerprint: entry.endpointFingerprint))
                    result = response.message.isEmpty ? response.status : response.message
                } }
                if !result.isEmpty { Text(verbatim: result).textSelection(.enabled) }
            }
            credentials
            if writable {
                Section {
                    NavigationLink("Edit connection") {
                        ProviderConfiguration(settings: settings, entry: entry, providers: []) { savedName in
                            await operation.perform {
                                let listing = try await settings.call(.evenerInstanceList, NoParams())
                                guard let updated = listing.instances.first(where: { $0.name == savedName })
                                else { throw HostSettingsError.changed }
                                entry = updated
                            }
                            await refresh()
                        }
                    }
                    if !entry.isDefault {
                        Button("Make default") { mutate { try await settings.call(.evenerInstanceSetDefault, InstanceSetDefaultParams(name: entry.name)) } }
                    }
                    if settings.supports(.evenerInstanceRefreshModels) {
                        Button("Refresh models") { mutate { try await settings.call(.evenerInstanceRefreshModels, InstanceRefreshModelsParams(name: entry.name)) } }
                    }
                }
            }
            if !entry.models.isEmpty || writable {
                Section("Models") {
                    ForEach(entry.models, id: \.id) { model in
                        if settings.supports(.evenerInstanceModelGet) {
                            NavigationLink {
                                ProviderModelEditor(settings: settings, instance: entry, model: model, writable: writable,
                                                    refreshed: updateListing)
                            } label: {
                                LabeledContent(model.id, value: model.disabled ? String(localized: "Disabled") : "")
                            }
                        } else {
                            LabeledContent(model.id, value: model.disabled ? String(localized: "Disabled") : String(localized: "Enabled"))
                        }
                    }
                    if writable && settings.supports(.evenerInstanceModelEdit) {
                        NavigationLink("Add model") {
                            ProviderModelEditor(settings: settings, instance: entry, model: nil, writable: true,
                                                refreshed: updateListing)
                        }
                    }
                }
            }
            if writable && !entry.implicit {
                Button("Remove connection", role: .destructive) { confirm = .connection }
            }
            SettingsStatus(operation: operation)
        }
        .navigationTitle(entry.name)
        .task(id: [entry.name, entry.endpointFingerprint]) {
            if !entry.authModes.contains(mode) { mode = entry.authModes.first ?? "" }
            await settings.followChanges([WireNotification<EvenerAuthUpdatedParams>.evenerAuthUpdated.name]) {
                await operation.read {
                    status = try await settings.call(.evenerAuthStatus, AuthStatusParams(provider: entry.name))
                }
            }
        }
        .onChange(of: entry.endpointFingerprint) { _, _ in
            secret = ""
            status = nil
            signIn.cancel()
            redirectURL = ""
            result = ""
        }
        .onChange(of: mode) { _, _ in
            secret = ""
            signIn.cancel()
        }
        .onChange(of: signIn.step) { _, step in
            redirectURL = ""
            if case .authorized(let updated) = step { status = updated }
        }
        .task(id: signIn.device?.flowId) {
            do { try await signIn.poll(on: settings, provider: entry.name) }
            catch is CancellationError {}
            catch { if !Task.isCancelled { operation.error = error.localizedDescription } }
        }
        .confirmationDialog(entry.name, isPresented: Binding(get: { confirm != nil }, set: { if !$0 { confirm = nil } }),
                            presenting: confirm) { kind in
            Button(kind.title, role: .destructive) {
                run {
                    switch kind {
                    case .connection:
                        _ = try await settings.call(.evenerInstanceRemove, InstanceRemoveParams(
                            name: entry.name, expectedEndpointFingerprint: entry.endpointFingerprint))
                        await refresh()
                        dismiss()
                    case .account:
                        status = try await settings.remove(.account, from: entry)
                    case .storedCredential:
                        status = try await settings.remove(.storedFile, from: entry)
                    }
                }
            }
        }
    }

    @ViewBuilder private var credentials: some View {
        Section("Credentials") {
            if entry.authModes.count > 1 {
                Picker("Method", selection: $mode) {
                    ForEach(entry.authModes, id: \.self) { value in
                        Text(value == "apiKey" ? "API key" : value == "oauth" ? "Account sign-in" : "Credential JSON").tag(value)
                    }
                }
            }
            if mode == "apiKey" || mode == "credentialJson" {
                SecureField(mode == "apiKey" ? "API key" : "Credential JSON", text: $secret)
                    .textInputAutocapitalization(.never).autocorrectionDisabled().privacySensitive()
                Button("Save credential") { run {
                    if mode == "apiKey" {
                        status = try await settings.call(.evenerAuthApiKeySet, AuthApiKeySetParams(
                            provider: entry.name, value: secret, expectedEndpointFingerprint: entry.endpointFingerprint))
                    } else {
                        status = try await settings.call(.evenerAuthCredentialJsonSet, AuthCredentialJsonSetParams(
                            provider: entry.name, value: secret, expectedEndpointFingerprint: entry.endpointFingerprint))
                    }
                    secret = ""
                } }.disabled(secret.isEmpty || entry.endpointFingerprint.isEmpty || operation.busy)
            } else if mode == "oauth" {
                if let device = signIn.device {
                    Text(verbatim: device.userCode).font(.title2.monospaced()).textSelection(.enabled)
                    if let url = https(device.verificationUrl) { Link("Open sign-in page", destination: url) }
                    Button("Cancel sign-in") { signIn.cancel() }
                } else if let redirect = signIn.redirect {
                    if let url = https(redirect.url) { Link("Open sign-in page", destination: url) }
                    TextField("Paste redirect URL", text: $redirectURL)
                        .textInputAutocapitalization(.never).autocorrectionDisabled().privacySensitive()
                    Button("Finish sign-in") { run {
                        try await signIn.finish(on: settings, provider: entry.name, redirectURL: redirectURL)
                    } }.disabled(redirectURL.isEmpty || operation.busy)
                    Button("Cancel sign-in") { signIn.cancel() }
                } else {
                    if signIn.step == .expired { Text("Sign-in expired. Start again for a new code.") }
                    Button("Sign in") { run {
                        try await signIn.start(on: settings, provider: entry.name)
                    } }.disabled(operation.busy)
                }
            }
            if status?.hasStoredFile == true || status?.activeSource == "store" {
                Button(Removal.storedCredential.title, role: .destructive) { confirm = .storedCredential }
            }
            if status?.hasStoredOAuth == true {
                Button(Removal.account.title, role: .destructive) { confirm = .account }
            }
        }
    }

    private func https(_ value: String) -> URL? {
        guard let url = URL(string: value), url.scheme?.lowercased() == "https", url.host != nil else { return nil }
        return url
    }

    private func run(_ action: @escaping @MainActor () async throws -> Void) { Task { await operation.perform(action) } }
    private func mutate(_ action: @escaping @MainActor () async throws -> InstanceListResponse) {
        run {
            let list = try await action()
            if let updated = list.instances.first(where: { $0.name == entry.name }) { entry = updated }
            await refresh()
        }
    }

    private func updateListing() async throws {
        let list = try await settings.call(.evenerInstanceList, NoParams())
        if let updated = list.instances.first(where: { $0.name == entry.name }) { entry = updated }
        await refresh()
    }
}
