import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct ResidentDaemonsView: View {
    let hub: HubScope
    @State private var store: ResidentDaemons

    init(hub: HubScope) {
        self.hub = hub
        _store = State(initialValue: ResidentDaemons(hub: hub))
    }

    var body: some View {
        PaperList {
            if let inventory = store.inventory {
                if inventory.daemons.isEmpty {
                    ContentUnavailableView("No resident daemons", systemImage: "cpu",
                        description: Text("No local session processes are running on this hub."))
                } else {
                    Section {
                        ForEach(inventory.daemons, id: \.identity) { daemon in
                            NavigationLink {
                                ResidentDetail(hub: hub, store: store, identity: daemon.identity)
                            } label: {
                                VStack(alignment: .leading, spacing: 3) {
                                    Text(verbatim: daemon.name.isEmpty ? daemon.identity.ref : daemon.name).textStyle(.rowTitle)
                                    Text(verbatim: "\(daemon.status(receipt: store.receipt(for: daemon.identity))) · PID \(daemon.identity.pid)")
                                        .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                                }
                            }
                            .accessibilityIdentifier("residents.row." + daemon.identity.generation)
                        }
                    } footer: {
                        Text("Default idle timeout: \(idleTimeout(inventory.defaultTimeoutMillis))")
                    }
                }
            } else if store.readError == nil && hub.updates.connected {
                ProgressView("Reading resident daemons")
            }
            if let error = store.readError { Text(verbatim: error).textSelection(.enabled) }
            if !hub.updates.connected { Text("Waiting for the hub to reconnect.") }
        }
        .navigationTitle("Resident daemons")
        .modifier(FollowResidents(hub: hub, store: store))
    }
}

private struct FollowResidents: ViewModifier {
    let hub: HubScope
    let store: ResidentDaemons
    @Environment(\.scenePhase) private var scenePhase

    func body(content: Content) -> some View {
        let visible = scenePhase == .active && hub.updates.connected && hub.updates.phase != .restarting
        content
            .refreshable { await store.refresh() }
            .task(id: visible ? hub.session.generation : nil) {
                guard visible else { return }
                while !Task.isCancelled {
                    await store.refresh()
                    do { try await Task.sleep(for: .seconds(2)) } catch { return }
                }
            }
    }
}

private struct ResidentDetail: View {
    let hub: HubScope
    let store: ResidentDaemons
    let identity: DaemonIdentity
    @State private var confirming = false

    var body: some View {
        PaperForm {
            if let daemon = store.row(identity) {
                let receipt = store.receipt(for: identity)
                let life = receipt?.lifecycle ?? daemon.lifecycle
                Section {
                    LabeledContent("Status", value: daemon.status(receipt: receipt))
                    if daemon.archived { Text("Archived session").foregroundStyle(Theme.inkSecondary) }
                    if let life {
                        if !life.blockers.isEmpty {
                            ForEach(life.blockers, id: \.self) { blocker in
                                blockerRow(blocker)
                            }
                        }
                        if !life.failure.isEmpty { Text(verbatim: life.failure).textSelection(.enabled) }
                    }
                    if receipt?.accepted == false {
                        Text("The daemon declined retirement. It is still running.").accessibilityIdentifier("residents.refused")
                    }
                } header: { Text("Activity") }
                Section("Process") {
                    LabeledContent("Session") { Text(verbatim: identity.ref).textSelection(.enabled) }
                    LabeledContent("PID", value: String(identity.pid))
                    if !identity.generation.isEmpty {
                        LabeledContent("Generation") { Text(verbatim: identity.generation).textSelection(.enabled) }
                    }
                    if let started = hubDate(identity.startedAt) { LabeledContent("Started", value: started.formatted()) }
                    LabeledContent("Protocol", value: daemon.protocol)
                    LabeledContent("Compatibility", value: daemon.compatibility)
                    LabeledContent("Probe", value: daemon.probeState)
                }
                if let life {
                    Section("Idle retirement") {
                        LabeledContent("Timeout", value: idleTimeout(life.timeoutMillis))
                        if let due = hubDate(life.deadline) { LabeledContent("Deadline", value: due.formatted()) }
                        if let attempt = life.lastAttempt {
                            if let date = hubDate(attempt.at) { LabeledContent("Last attempt", value: date.formatted()) }
                            if !attempt.error.isEmpty { Text(verbatim: attempt.error).textSelection(.enabled) }
                            ForEach(attempt.blockers, id: \.self) { blockerRow($0) }
                        }
                    }
                }
                Section {
                    Button("Retire safely", systemImage: "moon") { Task { await store.retire(identity) } }
                        .disabled(!store.canRetire(identity)).accessibilityIdentifier("residents.retire")
                    if daemon.canForceStop {
                        Button("Force stop…", systemImage: "stop.circle", role: .destructive) { confirming = true }
                            .disabled(!store.canForceStop(identity)).accessibilityIdentifier("residents.force")
                    }
                } footer: {
                    if daemon.archived { Text("Archived sessions retire automatically on their shortened timeout.") }
                    else if daemon.compatibility == "incompatible" { Text("This process uses an incompatible protocol.") }
                    else if daemon.probeState != "current" { Text("A current probe is required for safe retirement.") }
                    else { Text("Safe retirement keeps the saved session and checks for active work before exiting.") }
                }
            } else {
                ContentUnavailableView("No longer resident", systemImage: "cpu",
                    description: Text("This process is no longer in the hub’s inventory."))
                    .accessibilityIdentifier("residents.gone")
            }
            if let error = store.actionError ?? store.readError { Text(verbatim: error).textSelection(.enabled) }
        }
        .navigationTitle(store.row(identity)?.name.nonEmpty ?? identity.ref)
        .navigationBarTitleDisplayMode(.inline)
        .modifier(FollowResidents(hub: hub, store: store))
        .confirmationDialog("Force stop PID \(identity.pid)?", isPresented: $confirming, titleVisibility: .visible) {
            Button("Force stop daemon", role: .destructive) { Task { await store.forceStop(identity) } }
                .accessibilityIdentifier("residents.confirmForce")
        } message: {
            Text("Running work and watches in \(identity.ref) may be interrupted. The saved session can be resumed.")
        }
    }

    private func blockerRow(_ blocker: DaemonBlocker) -> some View {
        Label {
            VStack(alignment: .leading) {
                Text(verbatim: blocker.category.replacingOccurrences(of: "_", with: " ").capitalized)
                let ids = [blocker.sessionId, blocker.delegateId].filter { !$0.isEmpty }.joined(separator: " / ")
                if !ids.isEmpty { Text(verbatim: ids).textStyle(.caption).textSelection(.enabled) }
            }
        } icon: { Image(systemName: "pause.circle") }
    }
}

private extension DaemonResident {
    func status(receipt: DaemonRetireResponse?) -> String {
        if receipt?.accepted == true { return "Retiring" }
        if compatibility == "incompatible" { return "Incompatible" }
        guard let life = lifecycle else { return "Lifecycle unknown" }
        if life.phase != "resident" { return life.phase.capitalized }
        let blockers = receipt?.lifecycle.blockers ?? life.blockers
        if !blockers.isEmpty { return "Active work" }
        return probeState == "current" ? "Idle" : "Last known idle"
    }
}

private func idleTimeout(_ milliseconds: Int) -> String {
    guard milliseconds > 0 else { return "Disabled" }
    return Duration.milliseconds(milliseconds).formatted(.units(allowed: [.hours, .minutes, .seconds], width: .wide))
}

private extension String {
    var nonEmpty: String? { isEmpty ? nil : self }
}
