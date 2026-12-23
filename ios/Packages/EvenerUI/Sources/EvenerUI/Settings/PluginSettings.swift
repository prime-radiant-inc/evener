import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct PluginSettings: View {
    let settings: HostSettings

    var body: some View {
        PluginLibraryView(settings: settings)
            .id(settings.host)
    }
}

/// Every detail opened from this inventory reads the same host's mutation responses.
@MainActor @Observable
private final class PluginLibrary {
    let settings: HostSettings
    let operation = SettingsOperation()
    var installed: [PluginEntry] = []
    var marketplaces: [MarketplaceEntry] = []

    init(_ settings: HostSettings) { self.settings = settings }

    func reload() async {
        await operation.read {
            var problem: (any Error)?
            do { installed = try await settings.call(.evenerPluginList, NoParams()).plugins }
            catch { problem = error }
            do { marketplaces = try await settings.call(.evenerMarketplaceList, NoParams()).marketplaces }
            catch { problem = error }
            if let problem { throw problem }
        }
    }

    func entry(_ target: PluginRefParams) -> PluginEntry? {
        installed.first { $0.plugin == target.plugin && $0.marketplace == target.marketplace }
    }

    func change<P>(_ method: WireMethod<P, PluginListResponse>, _ params: P) async {
        await operation.perform {
            do { installed = try await settings.call(method, params).plugins }
            catch {
                if let current = try? await settings.call(.evenerPluginList, NoParams()) { installed = current.plugins }
                throw error
            }
        }
    }

    func follow(onRefresh: () async -> Void = {}) async {
        await settings.followChanges([
            WireNotification<NoParams>.evenerMarketplaceUpdated.name,
            WireNotification<NoParams>.evenerPluginUpdated.name
        ]) {
            await reload()
            await onRefresh()
        }
    }
}

private struct PluginLibraryView: View {
    @State private var library: PluginLibrary
    @State private var adding = false
    @State private var query = ""

    init(settings: HostSettings) { _library = State(initialValue: PluginLibrary(settings)) }

    var body: some View {
        PaperList {
            Section("Installed") {
                ForEach(library.installed.filter { matches($0.plugin) || matches($0.marketplace) }, id: \.pluginTarget) { entry in
                    NavigationLink {
                        PluginDetail(library: library, target: entry.pluginTarget)
                    } label: {
                        VStack(alignment: .leading) {
                            Text(verbatim: entry.plugin)
                            Text(verbatim: [entry.marketplace, entry.version].filter { !$0.isEmpty }.joined(separator: " · "))
                                .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    .accessibilityIdentifier("plugins.installed.\(entry.marketplace).\(entry.plugin)")
                }
                Button("Check for updates") { Task { await library.change(.evenerPluginCheckUpdates, NoParams()) } }
                    .disabled(library.operation.busy)
            }
            Section("Marketplaces") {
                ForEach(library.marketplaces.filter { matches($0.name) }, id: \.name) { entry in
                    NavigationLink {
                        MarketplaceDetail(library: library, entry: entry)
                    } label: { Label(entry.name, systemImage: "shippingbox") }
                    .accessibilityIdentifier("plugins.marketplace.\(entry.name)")
                    .listItemTint(Theme.inkTertiary)
                }
                Button { adding = true } label: { Label("Add marketplace", systemImage: "plus") }
            }
            SettingsStatus(operation: library.operation)
        }
        .navigationTitle("Plugins")
        .searchable(text: $query, prompt: "Plugins and marketplaces")
        .task { await library.follow() }
        .sheet(isPresented: $adding) { MarketplaceEditor(library: library, original: nil) }
    }

    private func matches(_ text: String) -> Bool { query.isEmpty || text.localizedCaseInsensitiveContains(query) }
}

private struct PluginDetail: View {
    let library: PluginLibrary
    let target: PluginRefParams
    var catalog: MarketplaceCatalogPlugin?
    @State private var removing = false
    @State private var components: PluginComponentsResult?
    @State private var contentsOperation = SettingsOperation()

    var body: some View {
        let installed = library.entry(target)
        PaperForm {
            if let catalog, !catalog.description.isEmpty { Text(verbatim: catalog.description) }
            Section {
                LabeledContent("Marketplace", value: target.marketplace)
                if let author = catalog?.author, !author.isEmpty { LabeledContent("Author", value: author) }
                if let entry = installed {
                    if !entry.version.isEmpty { LabeledContent("Version", value: entry.version) }
                    if entry.broken { Text("Evener couldn’t load this plugin.") }
                    Toggle("Enabled for new sessions", isOn: Binding(get: { entry.enabled }, set: { enabled in
                        Task { await library.change(enabled ? .evenerPluginEnable : .evenerPluginDisable, target) }
                    }))
                    .tint(Theme.accentFill)
                    .accessibilityIdentifier("plugins.enabled")
                    Toggle("Automatic upgrades", isOn: Binding(get: { entry.autoUpgrade }, set: { automatic in
                        Task { await library.change(.evenerPluginSetAutoUpgrade, PluginSetAutoUpgradeParams(
                            plugin: target.plugin, marketplace: target.marketplace, autoUpgrade: automatic)) }
                    }))
                    .tint(Theme.accentFill)
                    if entry.updateAvailable {
                        Button("Upgrade") { Task { await library.change(.evenerPluginUpgrade, target) } }
                            .accessibilityIdentifier("plugins.upgrade")
                    }
                    Button("Remove plugin", role: .destructive) { removing = true }
                        .accessibilityIdentifier("plugins.remove")
                } else if catalog != nil {
                    Button("Install") { Task { await library.change(.evenerPluginInstall, target) } }
                        .accessibilityIdentifier("plugins.install")
                } else {
                    Text("This plugin is no longer installed.")
                }
            }
            .disabled(library.operation.busy)
            SettingsStatus(operation: library.operation)
            if installed != nil {
                if let inventory = components?.components {
                    PluginContents(inventory: inventory)
                }
                if let error = components?.error, !error.isEmpty { Text(verbatim: error) }
                SettingsStatus(operation: contentsOperation)
            }
        }
        .navigationTitle(Text(verbatim: target.plugin))
        .task { await library.follow() }
        .task(id: installed.map { [$0.installPath, $0.version, $0.gitCommitSha] }) {
            components = nil
            guard let entry = installed else { return }
            await contentsOperation.read {
                let request = PluginComponentsTarget(plugin: target.plugin, marketplace: target.marketplace, path: entry.installPath)
                let response = try await library.settings.call(.evenerPluginComponents, PluginComponentsParams(targets: [request]))
                guard !Task.isCancelled else { return }
                components = response.results.first { $0.plugin == target.plugin && $0.marketplace == target.marketplace }
            }
        }
        .confirmationDialog("Remove this plugin?", isPresented: $removing) {
            Button("Remove plugin", role: .destructive) { Task { await library.change(.evenerPluginRemove, target) } }
        }
    }

}

struct PluginContents: View {
    let inventory: PluginComponents

    var body: some View {
        group("Skills", inventory.skills)
        group("Agents", inventory.agents)
        group("Commands", inventory.commands)
        group("MCP servers", inventory.mcpServers)
        if !inventory.hooks.isEmpty {
            Section("Hooks") {
                ForEach(Array(inventory.hooks.enumerated()), id: \.offset) { _, hook in
                    LabeledContent(hook.event, value: hook.count.formatted())
                }
            }
        }
        group("Warnings", inventory.warnings)
        if inventory == PluginComponents() { Text("This plugin reports no components.") }
    }

    @ViewBuilder private func group(_ title: LocalizedStringKey, _ names: [String]) -> some View {
        if !names.isEmpty {
            Section(title) {
                ForEach(Array(names.enumerated()), id: \.offset) { _, name in
                    Text(verbatim: name).accessibilityIdentifier("plugins.component." + name)
                }
            }
        }
    }
}

private extension PluginEntry {
    var pluginTarget: PluginRefParams { PluginRefParams(plugin: plugin, marketplace: marketplace) }
}

private extension MarketplaceSourceInput {
    var location: String {
        switch kind {
        case "github": repo
        case "directory": path
        default: url
        }
    }
}

private struct MarketplaceEditor: View {
    let library: PluginLibrary
    let original: MarketplaceEntry?
    var saved: (MarketplaceEntry) -> Void
    @State private var name: String
    @State private var kind: String
    @State private var location: String
    @State private var revision = ""
    @State private var operation = SettingsOperation()
    @Environment(\.dismiss) private var dismiss

    init(library: PluginLibrary, original: MarketplaceEntry?, saved: @escaping (MarketplaceEntry) -> Void = { _ in }) {
        self.library = library
        self.original = original
        self.saved = saved
        _name = State(initialValue: original?.name ?? "")
        _kind = State(initialValue: original?.source.kind ?? "github")
        _location = State(initialValue: original?.source.location ?? "")
    }

    var body: some View {
        NavigationStack {
            PaperForm {
                TextField(original == nil ? "Name (optional)" : "Name", text: $name)
                Picker("Source", selection: $kind) {
                    Text("GitHub repository").tag("github")
                    Text("Git URL").tag("url")
                    Text("Directory on host").tag("directory")
                    if let original, !["github", "url", "directory"].contains(original.source.kind) {
                        Text(verbatim: original.source.kind).tag(original.source.kind)
                    }
                }
                .onChange(of: kind) { _, newKind in
                    location = newKind == original?.source.kind ? original?.source.location ?? "" : ""
                }
                TextField(kind == "github" ? "owner/repo" : kind == "directory" ? "/absolute/path" : "Git URL", text: $location)
                if original == nil, kind != "directory" { TextField("Branch, tag, or commit (optional)", text: $revision) }
                SettingsStatus(operation: operation)
            }
            .autocorrectionDisabled()
            .textInputAutocapitalization(.never)
            .navigationTitle(original == nil ? "Add marketplace" : "Edit marketplace")
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button { dismiss() } label: { Label("Cancel", systemImage: "xmark") }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button { Task { await save() } } label: { Label("Save", systemImage: "checkmark") }
                        .disabled((original != nil && cleanName.isEmpty) || cleanLocation.isEmpty || !changed || operation.busy)
                }
            }
        }
    }

    private var cleanName: String { name.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var cleanLocation: String { location.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var sourceChanged: Bool {
        kind != original?.source.kind || cleanLocation != original?.source.location.trimmingCharacters(in: .whitespacesAndNewlines)
    }
    private var changed: Bool { cleanName != original?.name || sourceChanged }

    private func save() async {
        await operation.perform {
            var source = original.map(\.source).flatMap { $0.kind == kind ? $0 : nil } ?? MarketplaceSourceInput(kind: kind)
            if sourceChanged {
                source.ref = original == nil && kind != "directory" ? revision.trimmingCharacters(in: .whitespacesAndNewlines) : ""
                source.sha = ""
                switch kind {
                case "github": source.repo = cleanLocation
                case "directory": source.path = cleanLocation
                default: source.url = cleanLocation
                }
            }
            let response: MarketplaceListResponse
            if let original {
                let current = try await library.settings.call(.evenerMarketplaceList, NoParams())
                guard current.marketplaces.first(where: { $0.name == original.name })?.source == original.source else {
                    throw HostSettingsError.changed
                }
                response = try await library.settings.call(.evenerMarketplaceEdit,
                    MarketplaceEditParams(name: original.name, newName: cleanName == original.name ? "" : cleanName,
                                          source: sourceChanged ? source : nil))
            } else {
                response = try await library.settings.call(.evenerMarketplaceAdd,
                    MarketplaceAddParams(name: cleanName, source: source))
            }
            library.marketplaces = response.marketplaces
            if let entry = response.marketplaces.first(where: { $0.name == cleanName }) { saved(entry) }
            dismiss()
        }
    }
}

private struct MarketplaceDetail: View {
    let library: PluginLibrary
    @State var entry: MarketplaceEntry
    @State private var catalog: MarketplaceBrowseResponse?
    @State private var operation = SettingsOperation()
    @State private var editing = false
    @State private var removing = false
    @State private var query = ""
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        PaperList {
            Section {
                if let catalog, !catalog.description.isEmpty { Text(verbatim: catalog.description) }
                Text(verbatim: entry.source.location).textSelection(.enabled).foregroundStyle(Theme.inkSecondary)
                Button("Refresh marketplace") {
                    Task { await operation.perform {
                        library.marketplaces = try await library.settings.call(.evenerMarketplaceRefresh,
                            MarketplaceNameParams(name: entry.name)).marketplaces
                        try await browse()
                    } }
                }
            }
            Section("Available plugins") {
                ForEach((catalog?.plugins ?? []).filter { query.isEmpty || $0.name.localizedCaseInsensitiveContains(query)
                    || $0.description.localizedCaseInsensitiveContains(query) }, id: \.name) { plugin in
                    NavigationLink {
                        PluginDetail(library: library, target: PluginRefParams(plugin: plugin.name, marketplace: entry.name), catalog: plugin)
                    } label: {
                        VStack(alignment: .leading, spacing: 3) {
                            Text(verbatim: plugin.name)
                            if !plugin.description.isEmpty {
                                Text(verbatim: plugin.description).textStyle(.caption).foregroundStyle(Theme.inkSecondary).lineLimit(2)
                            }
                        }
                    }
                    .accessibilityIdentifier("plugins.catalog.\(plugin.name)")
                }
            }
            SettingsStatus(operation: operation)
        }
        .disabled(operation.busy)
        .navigationTitle(Text(verbatim: entry.name))
        .searchable(text: $query, prompt: "Find a plugin")
        .toolbar {
            Menu {
                Button("Edit marketplace") { editing = true }
                Button("Remove marketplace", role: .destructive) { removing = true }
            } label: { Label("Marketplace actions", systemImage: "ellipsis") }
        }
        .task(id: entry) { await library.follow { await operation.read { try await browse() } } }
        .sheet(isPresented: $editing) {
            MarketplaceEditor(library: library, original: entry) { entry = $0 }
        }
        .confirmationDialog("Remove this marketplace?", isPresented: $removing) {
            Button("Remove marketplace", role: .destructive) { Task { await operation.perform {
                do {
                    library.marketplaces = try await library.settings.call(.evenerMarketplaceRemove,
                        MarketplaceNameParams(name: entry.name)).marketplaces
                } catch {
                    // Removal can succeed even when the clone cannot be cleaned up.
                    await library.reload()
                    throw error
                }
                dismiss()
            } } }
        }
    }

    private func browse() async throws {
        let response = try await library.settings.call(.evenerMarketplaceBrowse, MarketplaceBrowseParams(name: entry.name))
        guard !Task.isCancelled else { return }
        catalog = response
    }
}
