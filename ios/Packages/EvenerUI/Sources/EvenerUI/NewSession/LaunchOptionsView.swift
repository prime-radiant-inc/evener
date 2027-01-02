import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct LaunchOptionsView: View {
    let launch: LaunchStore
    let harnessError: String?
    @State private var plugins: PluginPreviewResponse?
    @State private var error: String?
    @State private var loadedPlacement: [String] = []

    private var placement: [String] { [launch.source, launch.cwd, launch.harness] }

    var body: some View {
        PaperForm {
            Section {
                Picker("Harness", selection: Binding(get: { launch.harness }, set: { id in
                    Task { await launch.selectHarness(id) }
                })) {
                    Text("Hub default").tag("")
                    ForEach(launch.harnesses, id: \.id) { harness in
                        Text(verbatim: harness.label.isEmpty ? harness.id : harness.label).tag(harness.id)
                    }
                }
                if let harnessError { Text(verbatim: harnessError).foregroundStyle(Theme.inkSecondary) }
                // Manager is a native launch option: the hub refuses it on
                // an installed harness, so the control is not offered there.
                if !launch.knownForeignHarness {
                    Toggle("Start as Manager", isOn: Binding(get: { launch.manager }, set: launch.setManager))
                        .tint(Theme.accentFill)
                        .accessibilityIdentifier("newSession.manager")
                    if launch.manager {
                        Picker("Scope", selection: Binding(get: { launch.projectManager }, set: launch.setProjectManager)) {
                            Text("Global", comment: "Manager scope: supervise sessions and schedules across this hub.")
                                .tag(false)
                            Text("This project", comment: "Manager scope: supervise ordinary sessions and schedules in this project.")
                                .tag(true)
                        }
                        .accessibilityIdentifier("newSession.managerScope")
                    }
                }
            } header: { Text("Agent") } footer: {
                if !launch.knownForeignHarness {
                    if launch.startsAsProjectManager {
                        Text("A Project Manager can coordinate ordinary sessions and schedules in this project.")
                    } else {
                        Text("A Manager can coordinate other sessions reachable from this hub.")
                    }
                }
            }
            if launch.usesEvenerHarness {
                Section {
                    NavigationLink {
                        AdvancedLaunchView(launch: launch).id(launch.advancedScope)
                    } label: {
                        LabeledContent("Advanced options") {
                            if !launch.advancedValues.isEmpty { Text(launch.advancedValues.count, format: .number) }
                        }
                    }
                    .accessibilityIdentifier("newSession.advanced")
                } footer: { Text("Overrides apply only to this session.") }
            }
            if launch.usesEvenerHarness, !launch.cwd.isEmpty {
                Section("Plugins") {
                    if let plugins {
                        Toggle("Use project defaults", isOn: Binding(get: { launch.enabledPlugins == nil }, set: { defaults in
                            launch.selectPlugins(defaults ? nil : plugins.plugins.filter(\.selected).map(\.name))
                        }))
                        .tint(Theme.accentFill)
                        ForEach(plugins.plugins, id: \.name) { plugin in
                            Toggle(isOn: Binding(get: { launch.enabledPlugins?.contains(plugin.name) ?? plugin.selected }, set: { on in
                                var names = launch.enabledPlugins ?? plugins.plugins.filter(\.selected).map(\.name)
                                names.removeAll { $0 == plugin.name }
                                if on { names.append(plugin.name) }
                                launch.selectPlugins(names)
                            })) {
                                Text(verbatim: plugin.name)
                                if !plugin.description.isEmpty { Text(verbatim: plugin.description) }
                            }
                            .tint(Theme.accentFill)
                            .accessibilityIdentifier("newSession.plugin.toggle." + plugin.name)
                            NavigationLink {
                                PaperForm {
                                    if let inventory = plugin.components {
                                        PluginContents(inventory: inventory)
                                    } else {
                                        Section("Components") {
                                            LabeledContent("Skills", value: plugin.skillCount.formatted())
                                            LabeledContent("Agents", value: plugin.agentCount.formatted())
                                            LabeledContent("Commands", value: plugin.commandCount.formatted())
                                            LabeledContent("Hooks", value: plugin.hookCount.formatted())
                                            LabeledContent("MCP servers", value: plugin.mcpCount.formatted())
                                        }
                                    }
                                }
                                .navigationTitle(Text(verbatim: plugin.name))
                            } label: { Label("Plugin contents", systemImage: "list.bullet") }
                            .listItemTint(Theme.inkTertiary)
                            .accessibilityIdentifier("newSession.plugin.contents." + plugin.name)
                        }
                        ForEach(Array(plugins.diagnostics.enumerated()), id: \.offset) { _, diagnostic in
                            VStack(alignment: .leading) {
                                Label(diagnostic.message, systemImage: "exclamationmark.triangle")
                                Text(verbatim: [diagnostic.name, diagnostic.source, diagnostic.path].filter { !$0.isEmpty }.joined(separator: " · "))
                                    .textStyle(.caption)
                            }
                        }
                        ForEach(Array(plugins.selectionErrors.enumerated()), id: \.offset) { _, issue in
                            LabeledContent(issue.name, value: issue.reason)
                        }
                        ForEach((launch.enabledPlugins ?? []).filter { name in !plugins.plugins.contains { $0.name == name } }, id: \.self) { name in
                            Button(role: .destructive) { launch.selectPlugins(launch.enabledPlugins?.filter { $0 != name }) }
                            label: { Label(name, systemImage: "minus.circle") }
                        }
                    } else if error == nil { ProgressView() }
                    if let error {
                        Text(verbatim: error)
                        Button("Try again") { Task { await loadPlugins() } }
                    }
                }
                .task(id: placement + (launch.enabledPlugins.map { ["selected"] + $0 } ?? ["defaults"])) { await loadPlugins() }
            }
        }
        .navigationTitle("Launch options")
    }

    private func loadPlugins() async {
        if loadedPlacement != placement { plugins = nil }
        loadedPlacement = placement
        error = nil
        do {
            let result = try await launch.previewPlugins()
            if !Task.isCancelled { plugins = result }
        } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
    }
}
