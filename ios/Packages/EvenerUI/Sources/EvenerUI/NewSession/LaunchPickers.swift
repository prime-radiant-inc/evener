import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// One choice in a New session picker: its name, what it means when that
/// needs saying, and a check on the chosen one. Choosing goes back to the
/// form, unless the page holds a second choice made in the same visit.
struct ChoiceRow: View {
    let title: Text
    var detail: Text? = nil
    var monospacedDetail = false
    let isChosen: Bool
    var returnsToForm = true
    let choose: () -> Void

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        Button {
            choose()
            if returnsToForm { dismiss() }
        } label: {
            HStack(alignment: .firstTextBaseline, spacing: 12) {
                VStack(alignment: .leading, spacing: 3) {
                    title
                        .foregroundStyle(Theme.ink)
                    if let detail {
                        detail
                            .textStyle(.caption)
                            .monospaced(monospacedDetail)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                Image(systemName: "checkmark")
                    .fontWeight(.semibold)
                    .foregroundStyle(Theme.accentInk)
                    .opacity(isChosen ? 1 : 0)
                    .accessibilityHidden(true)
            }
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(isChosen ? .isSelected : [])
    }
}

// MARK: Model

/// The model: the hub's default first, then the models used most recently,
/// then each provider's models, with a search over them all; and the
/// chosen model's efforts.
struct ModelPicker: View {
    let launch: LaunchStore

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        ModelCatalogPicker(
            catalog: launch.loadingModels ? nil : launch.modelCatalog,
            error: launch.modelsFailed ? String(localized: "Couldn’t load this host’s models.") : nil,
            identifier: "newSession.model",
            isSelected: { launch.model?.qualifiedID == $0.qualifiedID },
            choose: { model in
                launch.selectModel(model)
                if model.reasoningEffortLevels.isEmpty { dismiss() }
            }
        ) { searching in
            if !searching {
                ChoiceRow(title: LaunchWords.hubDefault, isChosen: launch.model == nil, choose: { launch.selectModel(nil) })
                    .accessibilityIdentifier("newSession.model.default")
            }
        }
        .safeAreaBar(edge: .bottom) {
            if !launch.efforts.isEmpty {
                // The selected model can be anywhere in a long catalog.
                // Keep its effort control reachable from that same place.
                Menu {
                    ForEach([""] + launch.efforts, id: \.self) { level in
                        let title = level.isEmpty ? Text("Model default") : LaunchWords.effort(level)
                        Button {
                            launch.setReasoning(level)
                        } label: {
                            if level == launch.reasoning {
                                Label { title } icon: { Image(systemName: "checkmark") }
                            } else {
                                title
                            }
                        }
                        .accessibilityAddTraits(level == launch.reasoning ? .isSelected : [])
                        .accessibilityIdentifier(level.isEmpty ? "newSession.effort.default" : "newSession.effort.option.\(level)")
                    }
                } label: {
                    HStack(spacing: 8) {
                        Label("Effort", systemImage: "dial.medium")
                        Spacer(minLength: 8)
                        if launch.reasoning.isEmpty {
                            Text("Model default")
                        } else {
                            LaunchWords.effort(launch.reasoning)
                        }
                        Image(systemName: "chevron.up.chevron.down").imageScale(.small)
                    }
                    .foregroundStyle(Theme.ink)
                    .textStyle(.supporting)
                    .padding(.horizontal)
                    .frame(minHeight: Metrics.minimumTarget)
                    .contentShape(Rectangle())
                }
                .accessibilityIdentifier("newSession.effort")
                .buttonStyle(.glass)
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.vertical, 4)
            }
        }
    }
}

// MARK: Access

/// What the agent may touch: the hub's default first, then each mode with
/// what it allows.
struct AccessPicker: View {
    let launch: LaunchStore

    var body: some View {
        PaperList {
            Section {
                ChoiceRow(
                    title: LaunchWords.hubDefault,
                    detail: hubDefaultDetail,
                    isChosen: launch.accessMode == nil,
                    choose: { launch.setAccessMode(nil) }
                )
                .accessibilityIdentifier("newSession.access.default")
                ForEach(AccessMode.offered, id: \.self) { mode in
                    ChoiceRow(
                        title: LaunchWords.title(mode),
                        detail: LaunchWords.detail(mode),
                        isChosen: launch.accessMode == mode,
                        choose: { launch.setAccessMode(mode) }
                    )
                    .accessibilityIdentifier("newSession.access.option")
                }
            }
        }
        .navigationTitle(Text("Access", comment: "Title of the New session access picker."))
        .toolbarTitleDisplayMode(.inline)
    }

    /// The mode the hub's default comes to for this project, once the hub
    /// has said.
    private var hubDefaultDetail: Text? {
        guard let defaults = launch.launchDefaults else { return nil }
        return LaunchWords.title(AccessMode.effective(chosen: nil, hubDefault: defaults.sandbox))
    }
}

// MARK: Host

/// The computers the hub can start a session on: its own first.
struct HostPicker: View {
    let launch: LaunchStore
    let hubName: String?

    var body: some View {
        PaperList {
            Section {
                ChoiceRow(
                    title: HostName.text(LaunchHost.local, hubName: hubName),
                    isChosen: LaunchHost.isLocal(launch.source),
                    choose: { Task { await launch.changeHost(LaunchHost.local) } }
                )
                .accessibilityIdentifier("newSession.host.option")
                ForEach(launch.hosts ?? [], id: \.name) { row in
                    let reach = HostReach(host: row.name, rows: launch.hosts)
                    ChoiceRow(
                        title: Text(verbatim: row.name),
                        detail: HostReachWords.state(reach),
                        isChosen: launch.source == row.name,
                        choose: { Task { await launch.changeHost(row.name) } }
                    )
                    .disabled(reach == .offline)
                    .accessibilityIdentifier("newSession.host.option")
                }
            }
        }
        .navigationTitle(Text("Host", comment: "Title of the New session host picker."))
        .toolbarTitleDisplayMode(.inline)
    }
}

/// A host's name as the form shows it. The hub's own machine goes by the
/// hub's name.
struct HostName: View {
    let host: String
    let hubName: String?

    var body: some View { Self.text(host, hubName: hubName) }

    static func text(_ host: String, hubName: String?) -> Text {
        if LaunchHost.isLocal(host) {
            if let hubName { return Text(verbatim: hubName) }
            return Text("The hub's computer", comment: "Name of the hub's own machine as a host, when the hub has no name.")
        }
        return Text(verbatim: host)
    }
}

/// A word for a host that cannot take a session now. A host that can has
/// none.
enum HostReachWords {
    static func state(_ reach: HostReach) -> Text? {
        switch reach {
        case .offline: Text("Offline", comment: "State of a host that is not connected to the hub.")
        case .missing: Text("Removed", comment: "State of a host no longer on the hub.")
        case .local, .connected, .pending: nil
        }
    }
}
