import AppWireTypes
import Foundation

struct SavedLaunchOptions: Codable, Hashable, Sendable {
    let host: String
    let harness: String
    let layer: LaunchConfigLayer
}

public struct LaunchOptionScope: Hashable, Sendable {
    public let host: String
    public let directory: String
    public let harness: String
    let revision: Int
}

public enum LaunchOptionError: LocalizedError, Equatable {
    case unavailable, changed, storage, invalidValue, invalidPath(String)
    public var errorDescription: String? {
        switch self {
        case .unavailable: String(localized: "This option is unavailable for this launch.")
        case .changed: String(localized: "The launch or this option changed while it was being edited.")
        case .storage: String(localized: "The launch draft could not be saved on this device.")
        case .invalidValue: String(localized: "Choose a value this option supports.")
        case .invalidPath(let message): message
        }
    }
}

extension LaunchConfigLayer {
    public var optionValues: [String: JSONValue] {
        (try? JSONValue(encoding: self).decode([String: JSONValue].self)) ?? [:]
    }
}

extension LaunchStore {
    public func loadAdvancedOptions() async throws -> [LaunchOption] {
        let owner = advancedScope
        guard usesEvenerHarness else { return [] }
        let schema = try await advancedSettings.call(.evenerLaunchSchema, NoParams())
        guard advancedScope == owner else { throw LaunchOptionError.changed }
        return schema.options.filter(offersAdvancedOption)
    }

    private func offersAdvancedOption(_ option: LaunchOption) -> Bool {
        option.perLaunch && option.driverSupport["evener"] != false && option.kind != "pluginSelection"
            && !["model", "reasoningEffort", "enabledPlugins", "sandbox"].contains(option.wireField)
    }

    public func setAdvancedOption(_ option: LaunchOption, from original: JSONValue?, to value: JSONValue?,
                                  in owner: LaunchOptionScope) async throws {
        guard usesEvenerHarness, offersAdvancedOption(option) else { throw LaunchOptionError.unavailable }
        let field = option.wireField
        guard advancedScope == owner else { throw LaunchOptionError.changed }
        let settings = advancedSettings
        func validated(_ path: String) async throws -> String {
            let kind = option.pathKind == "outputFile" ? "output-file" : option.pathKind
            let answer: PathValidateResponse
            do { answer = try await settings.call(.evenerPathValidate, PathValidateParams(path: path, kind: kind)) }
            catch {
                // A lost validation reply leaves the person's typed path in the
                // draft for the host to resolve at launch.
                try Task.checkCancellation()
                return path
            }
            guard answer.valid else {
                throw LaunchOptionError.invalidPath(answer.error.nonEmpty ?? String(localized: "This path is unavailable on the selected host."))
            }
            return answer.path.nonEmpty ?? path
        }
        let edited: JSONValue?
        switch value {
        case .string(let string):
            let text = string.trimmingCharacters(in: .whitespacesAndNewlines)
            if text.isEmpty { edited = nil }
            else if option.kind == "path" { edited = .string(try await validated(text)) }
            else if option.choices.contains(where: { $0.value == text && $0.disabled }) { throw LaunchOptionError.invalidValue }
            else { edited = .string(text) }
        case .array(let items) where option.kind == "pathList":
            var paths: [JSONValue] = []
            for item in items {
                guard case let .string(path) = item else { throw LaunchOptionError.invalidValue }
                let text = path.trimmingCharacters(in: .whitespacesAndNewlines)
                if text.isEmpty { continue }
                let checked = JSONValue.string(try await validated(text))
                if !paths.contains(checked) { paths.append(checked) }
            }
            edited = paths.isEmpty ? nil : .array(paths)
        case .array(let items) where items.isEmpty: edited = nil
        case .object(let items) where items.isEmpty: edited = nil
        default: edited = value
        }
        var values = advancedValues
        guard advancedScope == owner, values[field] == original || values[field] == edited else {
            throw LaunchOptionError.changed
        }
        values[field] = edited
        let layer = try JSONValue.object(values).decode(LaunchConfigLayer.self)
        guard layer.optionValues[field] == edited else { throw LaunchOptionError.invalidValue }
        try saveAdvancedLayer(values.isEmpty ? nil : layer)
    }

    public func clearAdvancedOptions() throws {
        try saveAdvancedLayer(nil)
    }

    public func previewLaunchOptions() async throws -> LaunchConfigResolved {
        let owner = advancedScope
        guard !owner.directory.isEmpty else { throw LaunchOptionError.unavailable }
        var layer = launchOverrides ?? LaunchConfigLayer()
        if let model { layer.model = model.qualifiedID }
        if !reasoning.isEmpty { layer.reasoningEffort = reasoning }
        let answer = try await advancedSettings.call(.evenerLaunchResolve, LaunchConfigResolveParams(
            cwd: owner.directory, launchOverrides: layer == LaunchConfigLayer() ? nil : layer))
        guard advancedScope == owner else { throw LaunchOptionError.changed }
        return answer
    }
}
