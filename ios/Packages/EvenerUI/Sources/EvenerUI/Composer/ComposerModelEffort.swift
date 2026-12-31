import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The session's model, reasoning effort, and context fullness, shown as one
/// quiet cluster inside the composer while it is active. The model opens the
/// catalog and the effort opens its levels; each stays a separate control.
struct ComposerModelEffort: View {
    let scope: SessionScope
    let open: (SessionCommand) -> Void

    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        let stacked = typeSize.isAccessibilitySize
        let boardName = Self.boardModelName(scope)
        Group {
            if let model = scope.thread.model {
                let name = model.displayModelName(catalog: scope.knownModelCatalog, boardName: boardName)
                let effort = Self.effort(model)
                let gauge = ContextGauge(model: model)
                let changeable = scope.unavailableModelHost == nil
                let layout =
                    stacked
                    ? AnyLayout(VStackLayout(alignment: .leading, spacing: 0))
                    : AnyLayout(HStackLayout(alignment: .center, spacing: 8))
                layout {
                    HStack(alignment: .center, spacing: 4) {
                        if gauge.ceiling > 0 {
                            ContextIndicator(gauge: gauge, model: model)
                        }
                        if let name {
                            entry(
                                Text(verbatim: name),
                                accessibility: Text(
                                    "Model, \(name)",
                                    comment: "VoiceOver label of the composer's model control. The placeholder is the model's name."),
                                identifier: "dock.model", stacked: stacked, keepsWidth: false,
                                action: changeable && scope.supports(.model) ? { open(.model) } : nil)
                        }
                    }
                    if let effort {
                        entry(
                            effort.text,
                            accessibility: Text(
                                "Effort, \(effort.name)",
                                comment: "VoiceOver label of the composer's effort control. The placeholder is the current effort level."),
                            identifier: "dock.effort", stacked: stacked, keepsWidth: true,
                            action: changeable && scope.supports(.effort) ? { open(.effort) } : nil)
                    }
                }
            } else if let name = boardName {
                entry(
                    Text(verbatim: name),
                    accessibility: Text(
                        "Model, \(name)", comment: "VoiceOver label of the composer's model value."),
                    identifier: "dock.model", stacked: stacked, keepsWidth: false, action: nil)
            }
        }
        .frame(maxWidth: .infinity, alignment: .trailing)
    }

    static func hasIndicator(scope: SessionScope) -> Bool {
        if let model = scope.thread.model {
            let name = model.displayModelName(
                catalog: scope.knownModelCatalog, boardName: boardModelName(scope))
            return name != nil || effort(model) != nil || ContextGauge(model: model).ceiling > 0
        }
        return boardModelName(scope) != nil
    }

    @ViewBuilder private func entry(
        _ title: Text, accessibility: Text, identifier: String,
        stacked: Bool, keepsWidth: Bool, action: (() -> Void)?
    ) -> some View {
        let label = title
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(stacked ? nil : 1)
            .truncationMode(.tail)
        if let action {
            Button(action: action) {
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
            .fixedSize(horizontal: keepsWidth && !stacked, vertical: false)
            .layoutPriority(keepsWidth && !stacked ? 1 : 0)
            .accessibilityLabel(accessibility)
            .accessibilityIdentifier(identifier)
        } else {
            label
                .frame(maxWidth: stacked ? .infinity : nil, minHeight: Metrics.minimumTarget, alignment: .leading)
                .accessibilityLabel(accessibility)
                .accessibilityIdentifier(identifier)
        }
    }

    private var chevron: some View {
        Image(systemName: "chevron.up.chevron.down")
            .font(.system(.caption2, design: .default, weight: .semibold))
            .foregroundStyle(Theme.inkTertiary)
            .accessibilityHidden(true)
    }

    private static func boardModelName(_ scope: SessionScope) -> String? {
        let row = scope.boardRow?.summary.modelName.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return row.isEmpty ? nil : row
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

/// The composer's quiet context fullness ring: a small track with a filled
/// share in the accent tone, escalating at the same pressure thresholds as
/// the web status row.
struct ContextIndicator: View {
    let gauge: ContextGauge
    let model: ThreadModel

    @ScaledMetric(relativeTo: .subheadline) private var diameter: CGFloat = 16

    var body: some View {
        let progress = min(1, max(0, gauge.pressure))
        let stroke = diameter * (2.0 / 16)
        let inset = diameter / 16
        ZStack {
            Circle()
                .inset(by: inset)
                .stroke(Theme.wash, lineWidth: stroke)
            Circle()
                .inset(by: inset)
                .trim(from: 0, to: progress)
                .stroke(gauge.tone.color, style: StrokeStyle(lineWidth: stroke, lineCap: .round))
                .rotationEffect(.degrees(-90))
                .opacity(gauge.pressure > 0 ? 1 : 0)
        }
        .frame(width: diameter, height: diameter)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(accessibility)
        .accessibilityIdentifier("dock.context")
    }

    var accessibility: Text {
        if gauge.hasCustomThreshold && model.contextAssumed {
            return Text(
                "\(usage), window unknown",
                comment: "VoiceOver context usage before compaction. The trigger is exact, but the model's context window is unknown.")
        }
        return usage
    }

    private var usage: Text {
        guard let percent = gauge.percent else {
            return Text(
                "Context: \(gauge.used) of \(gauge.ceiling) tokens used",
                comment: "VoiceOver label of the composer's context indicator when its percent is unknown. Interpolates tokens used and the ceiling.")
        }
        if gauge.hasCustomThreshold {
            return Text(
                "Context: \(gauge.used) of \(gauge.ceiling) tokens used before compaction, \(percent) percent",
                comment: "VoiceOver label of the composer's context indicator. Interpolates tokens used, the compaction threshold, and the percent used.")
        }
        if model.contextAssumed {
            return Text(
                "Context: \(gauge.used) of about \(gauge.ceiling) tokens used, \(percent) percent",
                comment: "VoiceOver label of the composer's context indicator when the context window is assumed. Interpolates tokens used, the assumed ceiling, and the percent used.")
        }
        return Text(
            "Context: \(gauge.used) of \(gauge.ceiling) tokens used, \(percent) percent",
            comment: "VoiceOver label of the composer's context indicator. Interpolates tokens used, the ceiling, and the percent used.")
    }
}

private extension ContextGauge.Tone {
    var color: Color {
        switch self {
        case .neutral: return Theme.accent
        case .attention: return Signal.needsYou.mark
        case .danger: return Signal.failed.mark
        }
    }
}
