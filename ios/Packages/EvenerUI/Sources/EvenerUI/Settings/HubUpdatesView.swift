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
            Section(hub.hub.name) {
                status
                if let error = updates.error { Text(verbatim: error).foregroundStyle(Theme.ink).textSelection(.enabled) }
                if let check = updates.check, !updates.busy {
                    if !check.currentVersion.isEmpty {
                        Text(updates.phase == .restartUnconfirmed || !updates.connected
                             ? "Last seen \(check.currentVersion)" : "Running \(check.currentVersion)")
                            .textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                    }
                    if !check.checkError.isEmpty { Text(verbatim: check.checkError).textSelection(.enabled) }
                    if !check.onDiskError.isEmpty { Text(verbatim: check.onDiskError).textSelection(.enabled) }
                    if !check.installTarget.isEmpty && !check.installTargetMatchesLaunch {
                        Text("The running hub uses a different binary. Install through its managed installation.")
                    } else if !check.applicable {
                        Text("This build does not support installing updates from Settings.")
                    }
                    if updates.nextAction == .restart {
                        Button("Restart to apply", systemImage: "arrow.clockwise") { confirmation = .restart }
                            .buttonStyle(.borderedProminent).controlSize(.large)
                            .accessibilityIdentifier("hubUpdates.restart")
                    }
                    if updates.canInstall {
                        if check.restartPending || updates.nextAction == .check {
                            DisclosureGroup(check.restartPending ? "Review \(offer(check)) instead" : "Review \(offer(check))") {
                                if check.restartPending { Text("Installing this update replaces the build on disk before it runs.") }
                                installActions(restart: updates.canRestart || updates.combinedUpdate)
                            }.accessibilityIdentifier("hubUpdates.alternate")
                        } else {
                            installActions(restart: updates.nextAction == .installAndRestart)
                        }
                    }
                }
                if updates.nextAction == .check && !updates.busy { checkButton }
            }
            Section {
                Picker("Channel", selection: Binding(get: { updates.channel }, set: { channel in
                    Task { await updates.refresh(channel: channel) }
                })) {
                    if !["release", "snapshot"].contains(updates.channel) {
                        Text(updates.channel.isEmpty ? String(localized: "Hub default") : updates.channel).tag(updates.channel)
                    }
                    Text("Release").tag("release")
                    Text("Snapshot").tag("snapshot")
                }
                .modifier(SettingsPickerStyle())
                .disabled(updates.busy || !updates.connected)
                .accessibilityIdentifier("hubUpdates.channel")
                if updates.nextAction != .check { checkButton }
            } header: { Text("Update channel") } footer: {
                if let checked = updates.checkedAt {
                    Text("Last checked \(checked, style: .time)")
                }
            }
            if let check = updates.check {
                Section {
                    DisclosureGroup("Build details") { details(check) }
                        .accessibilityIdentifier("hubUpdates.details")
                    if updates.canRestart && updates.nextAction != .restart {
                        Button(check.restartPending ? "Restart to apply" : "Restart hub") { confirmation = .restart }
                            .accessibilityIdentifier("hubUpdates.restart")
                    }
                }
            }
        }
        .navigationTitle("Hub updates")
        .toolbarTitleDisplayMode(.inline)
        .task(id: hub.session.generation) { if updates.connected { await updates.refresh() } }
        .onChange(of: updates.check) { confirmation = nil }
        .confirmationDialog("Restart \(hub.hub.name)?", isPresented: Binding(get: { confirmation != nil }, set: {
            if !$0 { confirmation = nil }
        }), titleVisibility: .visible, presenting: confirmation) { action in
            Button(action == .installAndRestart ? "Update and restart" : "Restart hub") {
                Task {
                    if action == .installAndRestart { await updates.install(restart: true) }
                    else { await updates.restart() }
                }
            }.accessibilityIdentifier("hubUpdates.confirmRestart")
        } message: { action in
            if action == .installAndRestart, let check = updates.check {
                Text("Install the latest \(check.channel) build and restart. The last check found \(offer(check)). Running sessions continue and your phone reconnects automatically.")
            } else {
                Text("Restart with the installed build. Running sessions continue and your phone reconnects automatically.")
            }
        }
    }

    @ViewBuilder private var status: some View {
        switch updates.phase {
        case .checking: ProgressView("Checking the hub")
        case .installing: ProgressView("Installing update")
        case .reconciling: ProgressView("Checking the installed build")
        case .restarting: ProgressView("Waiting for the restarted hub")
        case .restartUnconfirmed:
            if updates.nextAction == .restart {
                Text("The previous hub process is still running. The installed build is ready to apply.")
            } else {
                Text("A new hub process has not answered yet. Check again to see what is running.")
            }
        case .ready:
            if !updates.connected { Text("Waiting for the hub to reconnect.") }
            else if let check = updates.check {
                if check.restartPending {
                    Label(check.onDiskCommit.isEmpty ? "Restart pending" : "Restart pending · \(check.onDiskCommit.prefix(12))",
                          systemImage: "arrow.clockwise")
                        .accessibilityIdentifier("hubUpdates.pending")
                } else if updates.canInstall {
                    Label("\(offer(check)) available", systemImage: "arrow.down.circle")
                } else if check.checkError.isEmpty && !check.updateAvailable && !check.installAvailable && !check.latestCommit.isEmpty {
                    Label("Running the latest build", systemImage: "checkmark").accessibilityIdentifier("hubUpdates.current")
                }
            }
        }
    }

    private var checkButton: some View {
        Button("Check for updates", systemImage: "arrow.clockwise") { Task { await updates.refresh() } }
            .disabled(updates.busy || !updates.connected)
            .accessibilityIdentifier("hubUpdates.check")
    }

    @ViewBuilder private func installActions(restart: Bool) -> some View {
        if restart {
            Button("Update and restart", systemImage: "arrow.down.circle") { confirmation = .installAndRestart }
                .buttonStyle(.borderedProminent).controlSize(.large)
                .accessibilityIdentifier("hubUpdates.installAndRestart")
            if !updates.combinedUpdate {
                Button("Install without restarting") { Task { await updates.install(restart: false) } }
                    .accessibilityIdentifier("hubUpdates.install")
            }
        } else {
            Button("Install update", systemImage: "arrow.down.circle") {
                Task { await updates.install(restart: false) }
            }.buttonStyle(.borderedProminent).controlSize(.large)
                .accessibilityIdentifier("hubUpdates.install")
        }
    }

    private func offer(_ check: UpdateCheckResponse) -> String {
        if check.channel == "release", !check.latestTag.isEmpty { return check.latestTag }
        return check.latestCommit.isEmpty ? check.channel : String(check.latestCommit.prefix(12))
    }

    @ViewBuilder private func details(_ check: UpdateCheckResponse) -> some View {
        Text(updates.phase == .restartUnconfirmed || !updates.connected ? "Last seen build" : "Running build").textStyle(.rowTitle)
        reference(check.currentReleaseTag, commit: check.currentCommit, repo: check.repoUrl, fallback: check.currentVersion)
        if !check.buildChannel.isEmpty { LabeledContent("Channel", value: check.buildChannel) }
        stamp("Built", check.currentBuildTime)
        if check.checkError.isEmpty {
            Text(check.channel == "snapshot" ? "Latest snapshot" : "Latest release").textStyle(.rowTitle)
            reference(check.latestTag, commit: check.latestCommit, repo: check.repoUrl, fallback: "")
            stamp("Published", check.latestPublishedAt)
            if let url = compareURL(check) { Link("Compare changes", destination: url) }
        }
        if !check.onDiskCommit.isEmpty {
            Text("Installed on this hub").textStyle(.rowTitle)
            reference("", commit: check.onDiskCommit, repo: check.repoUrl, fallback: "")
            stamp("Built", check.onDiskBuildTime)
        }
        if !check.installTarget.isEmpty {
            LabeledContent("Install location") { Text(verbatim: check.installTarget).textSelection(.enabled) }
                .accessibilityIdentifier("hubUpdates.location")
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
