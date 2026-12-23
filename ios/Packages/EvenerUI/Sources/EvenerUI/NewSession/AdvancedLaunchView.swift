import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct AdvancedLaunchView: View {
    let launch: LaunchStore
    @State private var options: [LaunchOption]?
    @State private var error: String?

    var body: some View {
        let owner = launch.advancedScope
        let values = launch.advancedValues
        let inherited = launch.launchDefaults?.optionValues ?? [:]
        PaperList {
            if !owner.directory.isEmpty {
                Section {
                    NavigationLink("Preview resolved configuration") { ResolvedLaunchView(launch: launch) }
                        .accessibilityIdentifier("newSession.advanced.preview")
                }
            }
            if let options {
                if options.isEmpty { Text("This host offers no additional options for this launch.") }
                ForEach(options.reduce(into: [String]()) { if !$0.contains($1.group) { $0.append($1.group) } }, id: \.self) { group in
                    Section(group) {
                        ForEach(options.filter { $0.group == group }, id: \.wireField) { option in
                            NavigationLink {
                                LaunchFieldEditor(settings: launch.advancedSettings, directory: owner.directory, harness: launch.harness, option: option,
                                                 original: values[option.wireField], inherited: inherited[option.wireField]) { original, edited in
                                    try await launch.setAdvancedOption(option, from: original, to: edited, in: owner)
                                }
                            } label: {
                                LabeledContent(option.label) {
                                    if values[option.wireField] == nil, let value = inherited[option.wireField] {
                                        Text("Default · \(launchValueSummary(value))")
                                    } else {
                                        Text(verbatim: launchValueSummary(values[option.wireField]))
                                    }
                                }
                            }
                            .accessibilityIdentifier("newSession.advanced." + option.wireField)
                        }
                    }
                }
            } else if error == nil { ProgressView() }
            if let error { Text(verbatim: error).foregroundStyle(Signal.failed.ink) }
            if !values.isEmpty {
                Section {
                    Button("Clear these overrides", role: .destructive) {
                        do { try launch.clearAdvancedOptions() }
                        catch { self.error = error.localizedDescription }
                    }
                    .accessibilityIdentifier("newSession.advanced.clear")
                }
            }
        }
        .navigationTitle("Advanced options")
        .toolbarTitleDisplayMode(.inline)
        .task(id: launch.advancedSettings.session.generation) { await load() }
        .refreshable { await load() }
    }

    private func load() async {
        do {
            let loaded = try await launch.loadAdvancedOptions()
            guard !Task.isCancelled else { return }
            options = loaded
            error = nil
        } catch {
            if !Task.isCancelled { self.error = error.localizedDescription }
        }
    }
}

private struct ResolvedLaunchView: View {
    let launch: LaunchStore
    @State private var configuration: String?
    @State private var diagnostics: [LaunchConfigDiagnostic] = []
    @State private var error: String?

    var body: some View {
        PaperList {
            if let configuration {
                CodeBlockView(code: configuration, language: "json")
                    .accessibilityIdentifier("newSession.advanced.configuration")
            } else if error == nil { ProgressView() }
            ForEach(diagnostics.indices, id: \.self) { index in Text(verbatim: diagnostics[index].message) }
            if let error { Text(verbatim: error).foregroundStyle(Signal.failed.ink) }
        }
        .navigationTitle("Resolved configuration")
        .toolbarTitleDisplayMode(.inline)
        .task(id: launch.advancedSettings.session.generation) { await load() }
        .refreshable { await load() }
    }

    private func load() async {
        do {
            let resolved = try await launch.previewLaunchOptions()
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
            let data = try encoder.encode(resolved.effective)
            guard !Task.isCancelled else { return }
            configuration = String(decoding: data, as: UTF8.self)
            diagnostics = resolved.diagnostics
            error = nil
        } catch {
            if !Task.isCancelled { self.error = error.localizedDescription }
        }
    }
}
