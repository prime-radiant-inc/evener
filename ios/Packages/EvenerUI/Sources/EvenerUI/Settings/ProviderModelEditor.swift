import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

struct ProviderModelEditor: View {
    let settings: HostSettings
    let instance: InstanceEntry
    let model: InstanceModelEntry?
    let writable: Bool
    let refreshed: () async throws -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var operation = SettingsOperation()
    @State private var name = ""
    @State private var detail: InstanceModelDetailResponse?
    @State private var original: [String: String] = [:]
    @State private var edits: [String: String] = [:]
    @State private var enabled = true
    @State private var removing = false

    private static let fields: [(String, String)] = [
        ("contextWindow", "Context window"), ("compactionThreshold", "Compaction threshold"),
        ("maxOutputTokens", "Maximum output tokens"), ("reasoning", "Reasoning"), ("defaultEffort", "Default effort"),
        ("effortValues", "Effort levels"), ("inputModalities", "Input modalities"), ("tools", "Tools"),
        ("protocol", "Protocol"), ("surface", "Surface"), ("thinkingFormat", "Thinking format"),
        ("thinkingShape", "Thinking shape"), ("wireId", "Wire identifier"), ("aliasOf", "Alias of")
    ]

    var body: some View {
        PaperForm {
            if model == nil { TextField("Model identifier", text: $name) }
            if let model, let detail {
                Toggle("Enabled", isOn: Binding(get: { enabled }, set: { value in
                    run {
                        _ = try await settings.call(.evenerInstanceSetModelDisabled, InstanceSetModelDisabledParams(
                            name: instance.name, model: model.id, disabled: !value))
                        enabled = value
                        try await refreshed()
                    }
                }))
                .tint(Theme.accentFill)
                .disabled(!writable || operation.busy || !detail.disabledLockstepTarget.isEmpty)
                ForEach(detail.warnings, id: \.self) { Text(verbatim: $0) }
            }
            if model == nil || detail != nil {
                Section {
                    ForEach(Self.fields, id: \.0) { key, title in
                        let binding = Binding(get: { edits[key, default: ""] }, set: { edits[key] = $0 })
                        if key == "tools" || key == "reasoning" {
                            Picker(title, selection: binding) {
                                Text("Inherit").tag(""); Text("On").tag("true"); Text("Off").tag("false")
                            }
                        } else {
                            LabeledContent(title) { TextField("Inherit", text: binding).multilineTextAlignment(.trailing) }
                        }
                    }
                } header: { Text("Model overrides") } footer: { Text("Separate effort levels and input modalities with commas.") }
                .disabled(!writable)
            }
            if detail?.authoredOnly == true && writable { Button("Remove model", role: .destructive) { removing = true } }
            SettingsStatus(operation: operation)
        }
        .autocorrectionDisabled().textInputAutocapitalization(.never)
        .navigationTitle(model?.id ?? String(localized: "Add model"))
        .toolbar {
            Button("Save", systemImage: "checkmark") { run { try await save() } }
                .disabled(!writable || operation.busy || (model == nil ? name.isEmpty : detail == nil || edits == original))
        }
        .task {
            guard let model else { return }
            await operation.perform {
                let result = try await settings.call(.evenerInstanceModelGet, InstanceModelGetParams(name: instance.name, model: model.id))
                detail = result
                enabled = !result.disabled
                let values = try JSONValue(encoding: result.authored).decode([String: JSONValue].self)
                original = values.mapValues { value in
                    switch value {
                    case .string(let text): text
                    case .int(let number): String(number)
                    case .bool(let flag): String(flag)
                    case .array(let items): items.compactMap { try? $0.decode(String.self) }.joined(separator: ", ")
                    default: ""
                    }
                }
                edits = original
            }
        }
        .confirmationDialog("Remove model?", isPresented: $removing) {
            Button("Remove model", role: .destructive) { run {
                guard let model else { return }
                _ = try await settings.call(.evenerInstanceModelEdit, InstanceModelEditParams(
                    name: instance.name, model: model.id, removeCustom: true, expectedEndpointFingerprint: instance.endpointFingerprint))
                try await refreshed()
                dismiss()
            } }
        }
    }

    private func save() async throws {
        var patch: [String: JSONValue] = ["name": .string(instance.name), "model": .string(model?.id ?? name),
            "create": .bool(model == nil), "expectedEndpointFingerprint": .string(instance.endpointFingerprint)]
        for (key, _) in Self.fields {
            let value = edits[key, default: ""].trimmingCharacters(in: .whitespacesAndNewlines)
            guard value != original[key, default: ""] else { continue }
            if value.isEmpty {
                patch["clear" + key.prefix(1).uppercased() + key.dropFirst()] = .bool(true)
            } else if ["contextWindow", "compactionThreshold", "maxOutputTokens"].contains(key) {
                guard let number = Int64(value), number > 0 else { throw ModelFieldError.number }
                patch[key] = .int(number)
            } else if key == "tools" || key == "reasoning" { patch[key] = .bool(value == "true") }
            else if key == "effortValues" || key == "inputModalities" {
                patch[key] = .array(value.split(separator: ",").map { .string($0.trimmingCharacters(in: .whitespaces)) })
            } else { patch[key] = .string(value) }
        }
        let parameters = try JSONValue.object(patch).decode(InstanceModelEditParams.self)
        _ = try await settings.call(.evenerInstanceModelEdit, parameters)
        try await refreshed()
        dismiss()
    }

    private func run(_ action: @escaping @MainActor () async throws -> Void) { Task { await operation.perform(action) } }
    private enum ModelFieldError: LocalizedError {
        case number
        var errorDescription: String? { String(localized: "Token limits must be positive whole numbers.") }
    }
}
