import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// The host's model list, shared by launch, conversation and launch defaults.
struct ModelCatalogPicker<Header: View>: View {
    let catalog: ModelListResponse?
    let error: String?
    let identifier: String
    let isSelected: (ModelDescriptor) -> Bool
    let choose: (ModelDescriptor) -> Void
    @ViewBuilder let header: (_ searching: Bool) -> Header

    @State private var query = ""

    var body: some View {
        let searching = !query.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        PaperList {
            header(searching)
            if let error {
                Text(verbatim: error).foregroundStyle(Signal.failed.ink)
            }
            if let catalog {
                let groups = ModelGroups(models: catalog.data, recent: catalog.recent, diagnostics: catalog.diagnostics, matching: query)
                if !groups.recent.isEmpty {
                    Section {
                        options(groups.recent, recent: true)
                    } header: {
                        Text("Recent").accessibilityIdentifier(identifier + ".recent")
                    }
                }
                ForEach(groups.providers, id: \.provider) { group in
                    Section {
                        options(group.models, recent: false)
                    } header: {
                        Text(verbatim: group.provider).accessibilityIdentifier(identifier + ".provider")
                    }
                }
                if !groups.diagnostics.isEmpty {
                    Section("Provider notices") {
                        ForEach(Array(groups.diagnostics.enumerated()), id: \.offset) { _, issue in
                            VStack(alignment: .leading, spacing: 3) {
                                if let source = [issue.provider, issue.title, issue.source].first(where: { !$0.isEmpty }) {
                                    Text(verbatim: source).textStyle(.rowTitle)
                                }
                                Text(verbatim: issue.message).foregroundStyle(Theme.inkSecondary)
                            }
                            .accessibilityElement(children: .combine)
                        }
                    }
                }
                if groups.isEmpty, searching {
                    ContentUnavailableView.search(text: query)
                } else if groups.isEmpty, error == nil {
                    Text("This host lists no models.").foregroundStyle(Theme.inkSecondary)
                }
            } else if error == nil {
                ProgressView("Loading models…")
            }
        }
        .searchable(text: $query, placement: .navigationBarDrawer(displayMode: .always),
                    prompt: Text("Search models or providers"))
        .navigationTitle("Model")
        .toolbarTitleDisplayMode(.inline)
    }

    private func options(_ models: [ModelDescriptor], recent: Bool) -> some View {
        ForEach(models, id: \.qualifiedID) { model in
            let selected = isSelected(model)
            Button {
                choose(model)
            } label: {
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    VStack(alignment: .leading, spacing: 4) {
                        LaunchWords.model(model).textStyle(.rowTitle).foregroundStyle(Theme.ink)
                        if recent || (!model.displayName.isEmpty && model.displayName != model.model) {
                            Text(verbatim: recent ? model.qualifiedID : model.model)
                                .font(.caption.monospaced()).foregroundStyle(Theme.inkSecondary)
                        }
                        let facts = Self.facts(model)
                        if !facts.isEmpty {
                            Text(verbatim: facts.joined(separator: " · "))
                                .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                        ForEach(Array(model.warnings.enumerated()), id: \.offset) { _, warning in
                            Label { Text(verbatim: warning) } icon: { Image(systemName: "exclamationmark.triangle") }
                                .textStyle(.caption).foregroundStyle(Signal.needsYou.ink)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    if selected { Image(systemName: "checkmark").foregroundStyle(Theme.accentInk).accessibilityHidden(true) }
                }
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityElement(children: .combine)
            .accessibilityAddTraits(selected ? .isSelected : [])
            .accessibilityIdentifier(identifier + ".option")
        }
    }

    private static func facts(_ model: ModelDescriptor) -> [String] {
        var parts: [String] = []
        if let window = model.contextWindow {
            parts.append(String(localized: "\(window.formatted(.number.notation(.compactName))) context"))
        }
        if model.supportsTools == true { parts.append(String(localized: "Tools")) }
        if model.supportsVision == true { parts.append(String(localized: "Vision")) }
        if model.supportsWebSearch == true { parts.append(String(localized: "Web search")) }
        if model.supportsReasoning == true { parts.append(String(localized: "Reasoning")) }
        if model.instanceDefault { parts.append(String(localized: "Provider default")) }
        let rate = FloatingPointFormatStyle<Double>.Currency(code: "USD").precision(.fractionLength(0...8))
        if let input = model.inputCostPerMillion {
            parts.append(String(localized: "\(input.formatted(rate)) input / 1M tokens"))
        }
        if let output = model.outputCostPerMillion {
            parts.append(String(localized: "\(output.formatted(rate)) output / 1M tokens"))
        }
        return parts
    }
}
