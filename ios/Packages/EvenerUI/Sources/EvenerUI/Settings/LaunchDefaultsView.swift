import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct LaunchDefaultsView: View {
    let settings: HostSettings
    let mcp: Bool
    var project: String? = nil
    @State private var fields: [LaunchOption] = []
    @State private var layer: [String: JSONValue] = [:]
    @State private var discovered: SettingsMCPOverview?
    @State private var loaded = false
    @State private var operation = SettingsOperation()
    @State private var effective: [String: JSONValue] = [:]
    @State private var projectFiles: [ProjectConfigFile] = []

    var body: some View {
        PaperList {
            if !mcp && project == nil {
                NavigationLink("Project overrides") { ProjectDefaultsPicker(settings: settings) }
            }
            if let project {
                Text(verbatim: project).font(.caption.monospaced()).readingCodeSize().textSelection(.enabled)
                ForEach(projectFiles) { file in
                    DisclosureGroup(file.title(in: project)) {
                        LabeledContent("Trust", value: file.status.trust)
                        if !file.isReadable {
                            Text("This file can't be read as settings, so it isn't used. Fix or remove it.")
                        }
                        if !file.status.preview.isEmpty {
                            Text(verbatim: file.status.preview).font(.body.monospaced()).readingCodeSize().textSelection(.enabled)
                        }
                        if file.canTrust {
                            Button("Trust this configuration") {
                                Task { await operation.perform {
                                    let result = try await settings.call(.evenerLaunchTrustRepo, LaunchConfigTrustRepoParams(
                                        cwd: project, hash: file.status.hash, file: file.name))
                                    projectFiles = ProjectConfigFile.present(in: result)
                                    effective = try JSONValue(encoding: result.effective).decode([String: JSONValue].self)
                                } }
                            }
                        }
                    }
                }
            }
            if let discovered, mcp {
                Section("Discovered servers") {
                    ForEach(discovered.servers, id: \.name) { row in
                        LabeledContent(row.name, value: row.error.isEmpty ? row.status : row.error)
                    }
                    if !discovered.error.isEmpty { Text(verbatim: discovered.error) }
                    if discovered.servers.isEmpty && discovered.error.isEmpty { Text("No servers discovered") }
                }
            }
            ForEach(fields.reduce(into: [String]()) { if !$0.contains($1.group) { $0.append($1.group) } }, id: \.self) { group in
                Section(group) {
                    ForEach(fields.filter { $0.group == group }, id: \.wireField) { option in
                        NavigationLink {
                            LaunchFieldEditor(settings: settings, directory: project ?? "/", option: option,
                                              original: layer[option.wireField]) { original, edited in
                                try await settings.saveLaunchField(option.wireField, from: original, to: edited, project: project)
                                layer[option.wireField] = edited
                                if let project {
                                    let result = try await settings.call(.evenerLaunchResolve, LaunchConfigResolveParams(cwd: project))
                                    effective = try JSONValue(encoding: result.effective).decode([String: JSONValue].self)
                                }
                            }
                        } label: {
                            LabeledContent(option.label, value: launchValueSummary(layer[option.wireField] ?? effective[option.wireField]))
                        }
                        .accessibilityIdentifier("settings.launchField." + option.wireField)
                    }
                }
            }
            if loaded && fields.isEmpty { Text("This host has no editable defaults in this section.") }
            SettingsStatus(operation: operation)
        }
        .navigationTitle(mcp ? "MCP servers" : project == nil ? "Launch defaults" : "Project defaults")
        .task { await settings.followChanges([WireNotification<EvenerLaunchUpdatedParams>.evenerLaunchUpdated.name], refresh: load) }
    }

    private func load() async {
        await operation.read {
            let schema = try await settings.call(.evenerLaunchSchema, NoParams())
            layer = try await settings.launchLayer(project: project)
            fields = schema.options.filter { option in
                option.defaultableLayers.contains(project == nil ? "global" : "project")
                    && (!mcp || ["mcpConfigs", "mcps"].contains(option.wireField))
            }
            loaded = true
            if mcp && settings.supports(.evenerSettingsOverview) {
                discovered = try await settings.call(.evenerSettingsOverview, NoParams()).mcpDiscovered
            }
            if let project {
                let result = try await settings.call(.evenerLaunchResolve, LaunchConfigResolveParams(cwd: project))
                projectFiles = ProjectConfigFile.present(in: result)
                effective = try JSONValue(encoding: result.effective).decode([String: JSONValue].self)
            }
        }
    }

}

/// A configuration file in the project that needs review or repair before it is used.
struct ProjectConfigFile: Identifiable {
    let name: String
    let status: RepoLaunchConfigStatus
    var id: String { status.path }
    var isReadable: Bool { !status.hash.isEmpty }
    var canTrust: Bool { isReadable && status.trust != "trusted" }

    /// The file's path in the project, or its whole path when it lies outside.
    func title(in project: String) -> String {
        let prefix = project.hasSuffix("/") ? project : project + "/"
        return status.path.hasPrefix(prefix) ? String(status.path.dropFirst(prefix.count)) : status.path
    }

    static func present(in resolved: LaunchConfigResolved) -> [ProjectConfigFile] {
        let own: [(String, RepoLaunchConfigStatus?)] =
            [("launch.toml", resolved.repo), ("launch.local.toml", resolved.local), ("mcp.json", resolved.mcp)]
        // Keep every present file, including unreadable ones with an empty hash.
        return (own + resolved.namedMcp.map { ("mcp.json", $0) }).compactMap { name, status in
            guard let status, status.trust != "absent" else { return nil }
            return ProjectConfigFile(name: name, status: status)
        }
    }
}

func launchValueSummary(_ value: JSONValue?) -> String {
    switch value {
    case .string(let string): String(string.prefix(35))
    case .int(let number): String(number)
    case .bool(let flag): flag ? String(localized: "On") : String(localized: "Off")
    case .array(let list): String(list.count)
    case .object(let map): String(map.count)
    default: String(localized: "Inherit")
    }
}

private struct ProjectDefaultsPicker: View {
    let settings: HostSettings
    @State private var recent: [String] = []
    @State private var directory = ""
    @State private var browsing = false
    @State private var operation = SettingsOperation()

    var body: some View {
        PaperForm {
            Section {
                TextField("Project directory on this host", text: $directory)
                    .textInputAutocapitalization(.never).autocorrectionDisabled()
                Button("Browse folders", systemImage: "folder") { browsing = true }
                if directory.hasPrefix("/") {
                    NavigationLink("Open project defaults") { LaunchDefaultsView(settings: settings, mcp: false, project: directory) }
                }
            }
            if !recent.isEmpty {
                Section("Recent projects") {
                    ForEach(recent, id: \.self) { path in
                        NavigationLink(path) { LaunchDefaultsView(settings: settings, mcp: false, project: path) }
                    }
                }
            }
            SettingsStatus(operation: operation)
        }
        .navigationTitle("Project overrides")
        .navigationDestination(isPresented: $browsing) {
            HostPathPicker(settings: settings, directory: directory.hasPrefix("/") ? directory : "", directoriesOnly: true) {
                directory = $0
                browsing = false
            }
        }
        .task(id: settings.session.generation) {
            await operation.perform { recent = try await settings.call(.evenerProjectsRecent, ProjectsRecentParams()).data }
        }
    }
}

struct LaunchFieldEditor: View {
    let settings: HostSettings
    let directory: String
    let harness: String
    let option: LaunchOption
    let original: JSONValue?
    let save: @MainActor (JSONValue?, JSONValue?) async throws -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var text = ""
    @State private var inherit = false
    private struct ServerDraft: Identifiable {
        let id = UUID()
        var spec: MCPServerSpec
    }
    @State private var servers: [ServerDraft] = []
    @State private var operation = SettingsOperation()
    @State private var models: ModelListResponse?
    @State private var showingModels = false
    @State private var showingPaths = false
    @State private var catalogError: String?

    init(settings: HostSettings, directory: String, harness: String = "", option: LaunchOption, original: JSONValue?, inherited: JSONValue? = nil,
         save: @escaping @MainActor (JSONValue?, JSONValue?) async throws -> Void) {
        self.settings = settings
        self.directory = directory
        self.harness = harness
        self.option = option
        self.original = original
        self.save = save
        _inherit = State(initialValue: original == nil)
        let seed = Self.seed(option, original: original, inherited: inherited)
        let specs = (try? seed?.decode([MCPServerSpec].self)) ?? []
        _servers = State(initialValue: specs.map { ServerDraft(spec: $0) })
        _text = State(initialValue: Self.input(seed))
    }

    /// The value editing starts from. Path lists add up across layers, so the host
    /// supplies the inherited paths itself. Sending them back would make the project's
    /// files count as the person's own.
    static func seed(_ option: LaunchOption, original: JSONValue?, inherited: JSONValue?) -> JSONValue? {
        original ?? (option.kind == "pathList" ? nil : inherited)
    }

    private static func input(_ value: JSONValue?) -> String {
        switch value {
        case .string(let text): text
        case .int(let number): String(number)
        case .bool(let flag): String(flag)
        case .array(let items): items.compactMap { try? $0.decode(String.self) }.joined(separator: "\n")
        case .object(let map): map.keys.sorted().map { "\($0)=\((try? map[$0]?.decode(String.self)) ?? "")" }.joined(separator: "\n")
        default: ""
        }
    }

    var body: some View {
        PaperForm {
            Section {
                Toggle("Inherit default", isOn: $inherit)
                    .tint(Theme.accentFill)
                    .accessibilityIdentifier("settings.launchField.inherit")
                if !inherit, option.kind != "mcpServerList" {
                    if option.kind == "boolean" {
                        Picker("Value", selection: $text) { Text("On").tag("true"); Text("Off").tag("false") }
                    } else if !option.choices.isEmpty {
                        Picker("Value", selection: $text) {
                            if !option.choices.contains(where: { $0.value == text }) { Text(text.isEmpty ? "Choose" : text).tag(text) }
                            ForEach(option.choices, id: \.value) { choice in
                                Text(choice.label.isEmpty ? choice.value : choice.label).tag(choice.value).disabled(choice.disabled)
                            }
                        }
                    } else {
                        TextField(option.kind == "envMap" ? "NAME=value, one per line" : option.label, text: $text, axis: .vertical)
                            .lineLimit(1...16).autocorrectionDisabled().textInputAutocapitalization(.never)
                            .accessibilityIdentifier("settings.launchField.value")
                        if option.kind == "pathList" || (option.kind == "path" && ["dir", "file", "outputFile"].contains(option.pathKind)) {
                            Button(picksDirectory ? "Browse folders" : "Browse files", systemImage: "folder") { showingPaths = true }
                                .accessibilityIdentifier("settings.launchField.browse")
                        }
                        if ["modelPicker", "modelList"].contains(option.kind) {
                            Button(option.kind == "modelList" ? "Add model" : "Choose model") { showingModels = true }
                                .accessibilityIdentifier("settings.launchField.chooseModel")
                        }
                    }
                }
            } footer: { Text(verbatim: option.description) }
            if !inherit && option.kind == "mcpServerList" {
                ForEach($servers) { $server in
                    Section {
                        TextField("Name", text: $server.spec.name).accessibilityIdentifier("settings.mcp.name")
                        TextField("Command", text: $server.spec.command).accessibilityIdentifier("settings.mcp.command")
                        TextField("Arguments, one per line", text: Binding(
                            get: { server.spec.args.joined(separator: "\n") },
                            set: { server.spec.args = $0.isEmpty ? [] : $0.components(separatedBy: "\n") }), axis: .vertical)
                        Button("Remove server", role: .destructive) {
                            let id = server.id
                            servers.removeAll { $0.id == id }
                        }
                    }
                    .autocorrectionDisabled().textInputAutocapitalization(.never)
                }
                Button("Add server", systemImage: "plus") { servers.append(ServerDraft(spec: MCPServerSpec())) }
                    .accessibilityIdentifier("settings.mcp.add")
            }
            SettingsStatus(operation: operation)
        }
        .navigationTitle(option.label)
        .navigationDestination(isPresented: $showingPaths) {
            HostPathPicker(settings: settings, directory: startingDirectory, directoriesOnly: picksDirectory) { path in
                if option.kind == "pathList" {
                    if !text.split(separator: "\n").contains(Substring(path)) {
                        text += (text.isEmpty || text.hasSuffix("\n") ? "" : "\n") + path
                    }
                } else {
                    text = path
                }
                showingPaths = false
            }
        }
        .navigationDestination(isPresented: $showingModels) {
            ModelCatalogPicker(
                catalog: models, error: catalogError, identifier: "settings.model",
                isSelected: { model in text.components(separatedBy: .newlines).contains(model.qualifiedID) },
                choose: { model in
                    if option.kind == "modelList" {
                        if !text.components(separatedBy: .newlines).contains(model.qualifiedID) {
                            text += (text.isEmpty || text.hasSuffix("\n") ? "" : "\n") + model.qualifiedID
                        }
                    } else {
                        text = model.qualifiedID
                    }
                    showingModels = false
                }
            ) { _ in EmptyView() }
        }
        .task(id: settings.session.generation) {
            if ["modelPicker", "modelList"].contains(option.kind) {
                models = nil
                catalogError = nil
                do {
                    let response = try await settings.call(.modelList, ModelListParams(harness: harness, cwd: directory))
                    if !Task.isCancelled { models = response }
                } catch { if !Task.isCancelled { catalogError = error.localizedDescription } }
            }
        }
        .toolbar {
            Button("Save", systemImage: "checkmark") {
                Task { await operation.perform {
                    let value = try editedValue()
                    try await save(original, value)
                    dismiss()
                } }
            }.disabled(operation.busy).accessibilityIdentifier("settings.launchField.save")
        }
        .onChange(of: inherit) { _, new in
            if !new && text.isEmpty && option.kind == "boolean" { text = String(option.builtinDefaultBool ?? false) }
        }
    }

    private var picksDirectory: Bool { option.pathKind == "dir" || (option.kind == "pathList" && option.pathKind != "file") }

    private var startingDirectory: String {
        if let path = text.split(separator: "\n").last, path.hasPrefix("/") { return FolderPaths.parent(of: String(path)) }
        return directory == "/" ? "" : directory
    }

    private func editedValue() throws -> JSONValue? {
        if inherit { return nil }
        let lines = text.split(separator: "\n").map(String.init)
        switch option.kind {
        case "boolean": return .bool(text == "true")
        case "integer":
            guard let number = Int64(text.trimmingCharacters(in: .whitespaces)) else { throw FieldError.number }
            return .int(number)
        case "pathList", "modelList", "pluginSelection": return .array(lines.map(JSONValue.string))
        case "envMap":
            var values: [String: JSONValue] = [:]
            for line in lines {
                guard let separator = line.firstIndex(of: "=") else { throw FieldError.environment }
                let name = String(line[..<separator])
                guard !name.isEmpty, values[name] == nil else { throw FieldError.environment }
                values[name] = .string(String(line[line.index(after: separator)...]))
            }
            return .object(values)
        case "mcpServerList":
            let specs = servers.map(\.spec)
            guard specs.allSatisfy({ !$0.name.isEmpty && !$0.command.isEmpty }),
                  Set(specs.map(\.name)).count == specs.count else { throw FieldError.server }
            return try JSONValue(encoding: specs)
        default: return .string(text)
        }
    }

    private enum FieldError: LocalizedError {
        case number, environment, server
        var errorDescription: String? {
            switch self {
            case .number: String(localized: "Enter a whole number.")
            case .environment: String(localized: "Enter a unique NAME=value on each line.")
            case .server: String(localized: "Each server needs a unique name and a command.")
            }
        }
    }
}
