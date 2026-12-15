import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct HubDetailsView: View {
    let hub: HubScope
    @State private var overview: SettingsOverviewResponse?
    @State private var operation = SettingsOperation()

    var body: some View {
        PaperList {
            if let overview {
                Section(hub.hub.name) {
                    if let build = overview.hub {
                        fact("Version", build.version)
                        fact("Channel", build.buildChannel)
                    }
                    NavigationLink("Hub updates") { HubUpdatesView(hub: hub) }
                        .accessibilityIdentifier("hubDetails.updates")
                }
                DisclosureGroup("Build and storage details") {
                    if let storage = overview.storage { fact("State directory", storage.stateDir) }
                    if let build = overview.hub {
                        fact("Release", build.releaseTag)
                        fact("Commit", build.commit)
                        fact("Built", build.buildTime)
                        fact("Listening on", build.listenAddr)
                        fact("Run directory", build.runDir)
                        if let index = build.pastIndex {
                            fact("Session index", index.path)
                            fact("Index size", index.size)
                            LabeledContent("Indexed sessions", value: index.count.formatted())
                        }
                    }
                }
                Section("Agent definitions") {
                    if overview.agents.isEmpty {
                        Text("No agent definitions reported").foregroundStyle(Theme.inkSecondary)
                    }
                    ForEach(overview.agents, id: \.name) { agent in
                        Text(verbatim: agent.name).textSelection(.enabled)
                            .accessibilityIdentifier("hubDetails.agent." + agent.name)
                    }
                }
            }
            SettingsStatus(operation: operation)
            if operation.error != nil {
                Button("Try again", systemImage: "arrow.clockwise") { Task { await load() } }
            }
        }
        .navigationTitle("Hub details")
        .toolbarTitleDisplayMode(.inline)
        .task(id: hub.session.generation) { await load() }
        .refreshable { await load() }
    }

    @ViewBuilder private func fact(_ label: LocalizedStringKey, _ value: String) -> some View {
        if !value.isEmpty {
            LabeledContent(label) { Text(verbatim: value).textSelection(.enabled) }
        }
    }

    private func load() async {
        await operation.read {
            let result = try await hub.session.call(.evenerSettingsOverview, NoParams())
            try Task.checkCancellation()
            overview = result
        }
    }
}
