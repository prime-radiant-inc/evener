import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The session's model and reasoning effort, shown as one quiet cluster
/// inside the composer while it is active. The model opens the catalog and
/// the effort opens its levels; each stays a separate control.
struct ComposerModelEffort: View {
    let scope: SessionScope
    let open: (SessionCommand) -> Void

    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        if let model = scope.thread.model, let name = Self.modelName(scope: scope, model: model) {
            let effort = Self.effort(model)
            let stacked = typeSize.isAccessibilitySize
            let changeable = scope.unavailableModelHost == nil
            let modelEnabled = changeable && scope.supports(.model)
            let effortEnabled = changeable && scope.supports(.effort)
            if stacked {
                VStack(alignment: .leading, spacing: 0) {
                    modelControl(name, enabled: modelEnabled, stacked: true)
                    if let effort {
                        effortControl(effort, enabled: effortEnabled, stacked: true)
                    }
                }
            } else {
                HStack(alignment: .center, spacing: 0) {
                    modelControl(name, enabled: modelEnabled, stacked: false)
                    if let effort {
                        Text(verbatim: "·")
                            .textStyle(.supporting)
                            .foregroundStyle(Theme.inkTertiary)
                            .padding(.horizontal, 1)
                            .accessibilityHidden(true)
                        effortControl(effort, enabled: effortEnabled, stacked: false)
                    }
                }
            }
        }
    }

    @ViewBuilder private func modelControl(_ name: String, enabled: Bool, stacked: Bool) -> some View {
        let label = Text(verbatim: name)
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(stacked ? nil : 1)
            .truncationMode(.tail)
        if enabled {
            Button { open(.model) } label: {
                HStack(alignment: .center, spacing: 3) {
                    label.frame(maxWidth: stacked ? .infinity : nil, alignment: .leading)
                    chevron
                }
                .frame(
                    minWidth: stacked ? nil : Metrics.minimumTarget, maxWidth: stacked ? .infinity : nil,
                    minHeight: Metrics.minimumTarget, alignment: .leading)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(
                Text("Model, \(name)", comment: "VoiceOver label of the composer's model control. The placeholder is the model's name."))
            .accessibilityIdentifier("dock.model")
        } else {
            label
                .frame(
                    maxWidth: stacked ? .infinity : nil, minHeight: Metrics.minimumTarget, alignment: .leading)
                .accessibilityLabel(
                    Text("Model, \(name)", comment: "VoiceOver label of the composer's model value."))
                .accessibilityIdentifier("dock.model")
        }
    }

    @ViewBuilder private func effortControl(_ effort: (text: Text, name: String), enabled: Bool, stacked: Bool)
        -> some View
    {
        let label = effort.text
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(stacked ? nil : 1)
        if enabled {
            Button { open(.effort) } label: {
                HStack(alignment: .center, spacing: 3) {
                    label.frame(maxWidth: stacked ? .infinity : nil, alignment: .leading)
                    chevron
                }
                .frame(
                    minWidth: stacked ? nil : Metrics.minimumTarget, maxWidth: stacked ? .infinity : nil,
                    minHeight: Metrics.minimumTarget, alignment: .leading)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .fixedSize(horizontal: !stacked, vertical: false)
            .layoutPriority(stacked ? 0 : 1)
            .accessibilityLabel(
                Text("Effort, \(effort.name)", comment: "VoiceOver label of the composer's effort control. The placeholder is the current effort level."))
            .accessibilityIdentifier("dock.effort")
        } else {
            label
                .frame(
                    maxWidth: stacked ? .infinity : nil, minHeight: Metrics.minimumTarget, alignment: .leading)
                .accessibilityLabel(
                    Text("Effort, \(effort.name)", comment: "VoiceOver label of the composer's effort value."))
                .accessibilityIdentifier("dock.effort")
        }
    }

    private var chevron: some View {
        Image(systemName: "chevron.down")
            .font(.system(.caption2, design: .default, weight: .semibold))
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityHidden(true)
    }

    /// The catalog's display name for the current model when this session has
    /// read one, else the Board row's name, else the thread's model identifier.
    private static func modelName(scope: SessionScope, model: ThreadModel) -> String? {
        let id = model.catalogModelID
        if let entry = scope.knownModelCatalog?.data.first(where: { $0.qualifiedID == id }) {
            let display = entry.displayName.trimmingCharacters(in: .whitespacesAndNewlines)
            if !display.isEmpty { return display }
            if !entry.model.isEmpty { return entry.model }
        }
        if let row = scope.boardRow?.summary.modelName.trimmingCharacters(in: .whitespacesAndNewlines), !row.isEmpty {
            return row
        }
        if !model.model.isEmpty { return model.model }
        if !model.modelProvider.isEmpty { return model.modelProvider }
        return nil
    }

    /// The effort the session runs at, else its reported default tier, else a
    /// localized fallback. Nil when the model offers no reasoning effort.
    private static func effort(_ model: ThreadModel) -> (text: Text, name: String)? {
        let hasDefault = !(model.defaultReasoningEffort?.trimmingCharacters(in: .whitespacesAndNewlines) ?? "").isEmpty
        guard model.supportsReasoning || model.reasoningEffort != nil || hasDefault else { return nil }
        if let chosen = model.reasoningEffort?.trimmingCharacters(in: .whitespacesAndNewlines), !chosen.isEmpty {
            let name = reasoningEffortName(chosen)
            return (Text(verbatim: name), name)
        }
        if let fallback = model.defaultReasoningEffort?.trimmingCharacters(in: .whitespacesAndNewlines), !fallback.isEmpty {
            let name = reasoningEffortName(fallback)
            return (Text(verbatim: name), name)
        }
        return (
            Text("Model default", comment: "Composer effort value when the session uses the model's default and the default is unknown."),
            String(localized: "Model default", comment: "Composer effort value when the session uses the model's default and the default is unknown.")
        )
    }
}
