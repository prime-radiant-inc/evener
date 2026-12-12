import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct HubUpdatesView: View {
    let hub: HubScope
    private var updates: HubUpdates { hub.updates }
    @State private var confirmation: Action?
    private enum Action { case installAndRestart, restart }

    var body: some View {
        PaperForm {
            Section {
                Picker("Channel", selection: Binding(get: { updates.channel }, set: { channel in
                    Task { await updates.refresh(channel: channel) }
                })) {
                    if updates.channel.isEmpty { Text("Hub default").tag("") }
                    Text("Release").tag("release")
                    Text("Snapshot").tag("snapshot")
                }
                .disabled(updates.busy || !updates.connected)
                Button("Check for updates", systemImage: "arrow.clockwise") { Task { await updates.refresh() } }
                    .disabled(updates.busy || !updates.connected)
                    .accessibilityIdentifier("hubUpdates.check")
                if let checked = updates.checkedAt {
                    LabeledContent("Last checked") { Text(checked, style: .time) }
                }
            }
            if let check = updates.check {
                Section("Running build") {
                    reference(check.currentReleaseTag, commit: check.currentCommit, repo: check.repoUrl, fallback: check.currentVersion)
                    if !check.buildChannel.isEmpty { LabeledContent("Channel", value: check.buildChannel) }
                    stamp("Built", check.currentBuildTime)
                }
                Section(check.channel == "snapshot" ? "Latest snapshot" : "Latest release") {
                    if !check.checkError.isEmpty {
                        Text(verbatim: check.checkError).textSelection(.enabled)
                    } else {
                        reference(check.latestTag, commit: check.latestCommit, repo: check.repoUrl, fallback: "")
                        stamp("Published", check.latestPublishedAt)
                        if let url = compareURL(check) { Link("Compare changes", destination: url) }
                        if !check.updateAvailable && !check.installAvailable && !check.latestCommit.isEmpty {
                            Label("Running the latest build", systemImage: "checkmark").accessibilityIdentifier("hubUpdates.current")
                        }
                    }
                }
                Section("Installed on this hub") {
                    if !check.onDiskCommit.isEmpty {
                        reference("", commit: check.onDiskCommit, repo: check.repoUrl, fallback: "")
                        stamp("Built", check.onDiskBuildTime)
                    }
                    if check.restartPending {
                        Label("Restart pending", systemImage: "arrow.clockwise").accessibilityIdentifier("hubUpdates.pending")
                    }
                    if !check.onDiskError.isEmpty { Text(verbatim: check.onDiskError).textSelection(.enabled) }
                    if !check.installTarget.isEmpty {
                        LabeledContent("Install location") { Text(verbatim: check.installTarget).textSelection(.enabled) }
                        if !check.installTargetMatchesLaunch {
                            Text("The running hub uses a different binary. Install through its managed installation.")
                        }
                    }
                    if !check.applicable {
                        Text("This build does not support installing updates from Settings.")
                    }
                }
                Section {
                    if updates.canInstall {
                        if check.restartSupported || updates.combinedUpdate {
                            Button("Update and restart") { confirmation = .installAndRestart }
                                .accessibilityIdentifier("hubUpdates.installAndRestart")
                        }
                        if !updates.combinedUpdate {
                            Button(check.restartSupported ? "Install without restarting" : "Install update") {
                                Task { await updates.install(restart: false) }
                            }.accessibilityIdentifier("hubUpdates.install")
                        }
                    }
                    if check.restartSupported {
                        Button(check.restartPending ? "Restart to apply" : "Restart hub") { confirmation = .restart }
                            .disabled(!updates.canRestart)
                            .accessibilityIdentifier("hubUpdates.restart")
                    }
                }
            }
            if let error = updates.error { Text(verbatim: error).foregroundStyle(Theme.ink).textSelection(.enabled) }
            switch updates.phase {
            case .ready: EmptyView()
            case .checking: ProgressView("Checking the hub")
            case .installing: ProgressView("Installing update")
            case .reconciling: ProgressView("Checking the installed build")
            case .restarting: ProgressView("Waiting for the restarted hub")
            case .restartUnconfirmed: Text("A new hub process has not answered yet. Check again to see what is running.")
            }
            if !updates.connected { Text("Waiting for the hub to reconnect.") }
        }
        .navigationTitle("Hub updates")
        .task(id: hub.session.generation) { if updates.connected { await updates.refresh() } }
        .confirmationDialog("Restart this hub?", isPresented: Binding(get: { confirmation != nil }, set: {
            if !$0 { confirmation = nil }
        }), titleVisibility: .visible, presenting: confirmation) { action in
            Button(action == .installAndRestart ? "Update and restart" : "Restart hub") {
                Task {
                    if action == .installAndRestart { await updates.install(restart: true) }
                    else { await updates.restart() }
                }
            }.accessibilityIdentifier("hubUpdates.confirmRestart")
        } message: { _ in
            Text("Running sessions keep working. Your phone reconnects when the hub is ready.")
        }
    }

    @ViewBuilder private func stamp(_ label: LocalizedStringKey, _ value: String) -> some View {
        if let date = hubDate(value) { LabeledContent(label) { Text(date.formatted()) } }
    }

    private func repository(_ raw: String) -> URL? {
        guard var parts = URLComponents(string: raw), ["https", "http"].contains(parts.scheme?.lowercased()),
              parts.host?.isEmpty == false, parts.user == nil, parts.password == nil else { return nil }
        parts.query = nil
        parts.fragment = nil
        return parts.url
    }

    private func isCommit(_ value: String) -> Bool {
        (7...40).contains(value.count) && value.utf8.allSatisfy { (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0) }
    }

    private func compareURL(_ c: UpdateCheckResponse) -> URL? {
        guard !c.currentVersion.hasSuffix("-dirty"), isCommit(c.currentCommit), isCommit(c.latestCommit),
              !c.currentCommit.hasPrefix(c.latestCommit), !c.latestCommit.hasPrefix(c.currentCommit) else { return nil }
        return repository(c.repoUrl)?.appending(path: "compare").appending(component: c.currentCommit + "..." + c.latestCommit)
    }

    @ViewBuilder private func reference(_ tag: String, commit: String, repo: String, fallback: String) -> some View {
        let base = repository(repo)
        if !tag.isEmpty {
            if let base { Link(tag, destination: base.appending(path: "releases/tag").appending(component: tag)) }
            else { Text(verbatim: tag).textSelection(.enabled) }
        }
        if !commit.isEmpty, let base, isCommit(commit), !fallback.hasSuffix("-dirty") {
            Link(String(commit.prefix(12)), destination: base.appending(path: "commit").appending(component: commit))
                .font(.system(.body, design: .monospaced))
        } else if !commit.isEmpty || !fallback.isEmpty {
            Text(verbatim: fallback.isEmpty ? commit : fallback).font(.system(.body, design: .monospaced)).textSelection(.enabled)
        }
    }
}
