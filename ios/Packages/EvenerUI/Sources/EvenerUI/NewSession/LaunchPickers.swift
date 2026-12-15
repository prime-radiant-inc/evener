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
/// then each provider's models, with a search over them all.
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
                dismiss()
            }
        ) { searching in
            if !searching {
                ChoiceRow(title: LaunchWords.hubDefault, isChosen: launch.model == nil, choose: { launch.selectModel(nil) })
                    .accessibilityIdentifier("newSession.model.default")
            }
        }
    }
}

// MARK: Effort

/// The chosen model's efforts: the model's own default first, then each
/// level the model offers.
struct EffortPicker: View {
    let launch: LaunchStore

    var body: some View {
        PaperList {
            Section {
                ChoiceRow(
                    title: Text("Model default", comment: "The model's own default reasoning effort."),
                    isChosen: launch.reasoning.isEmpty,
                    choose: { launch.setReasoning("") }
                )
                .accessibilityIdentifier("newSession.effort.default")
                ForEach(launch.efforts, id: \.self) { level in
                    ChoiceRow(
                        title: LaunchWords.effort(level),
                        isChosen: launch.reasoning == level,
                        choose: { launch.setReasoning(level) }
                    )
                    .accessibilityIdentifier("newSession.effort.option.\(level)")
                }
            }
        }
        .navigationTitle(Text("Effort", comment: "Title of the New session effort picker."))
        .toolbarTitleDisplayMode(.inline)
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
