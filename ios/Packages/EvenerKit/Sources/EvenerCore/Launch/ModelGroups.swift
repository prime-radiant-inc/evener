import AppWireTypes
import Foundation

/// A model picker's list: the models the person used most
/// recently first, then each provider's models, providers and models in the
/// order the hub lists them. A search narrows both to the models whose name,
/// identifier or provider holds it.
public struct ModelGroups: Hashable, Sendable {
    /// One provider's models.
    public struct Provider: Hashable, Sendable {
        public var provider: String
        public var models: [ModelDescriptor]
    }

    /// Recently used models the host offers, most recent first, as the host
    /// lists them (with their efforts).
    public var recent: [ModelDescriptor]
    public var providers: [Provider]
    public var diagnostics: [ModelListDiagnostic]

    /// Nothing matches.
    public var isEmpty: Bool { recent.isEmpty && providers.isEmpty && diagnostics.isEmpty }

    /// `models` is the host's list, `recent` the hub's recently used models
    /// across every session; a blank `query` keeps everything.
    public init(models: [ModelDescriptor], recent: [ModelDescriptor], diagnostics: [ModelListDiagnostic] = [], matching query: String = "") {
        let query = query.trimmingCharacters(in: .whitespacesAndNewlines)
        let shown = query.isEmpty ? models : models.filter { Self.model($0, matches: query) }
        self.recent = recent.compactMap { used in shown.first { LaunchModelChoice(used).names($0) } }
        var providers: [Provider] = []
        for model in shown {
            if let index = providers.firstIndex(where: { $0.provider == model.provider }) {
                providers[index].models.append(model)
            } else {
                providers.append(Provider(provider: model.provider, models: [model]))
            }
        }
        self.providers = providers
        self.diagnostics = diagnostics.filter {
            query.isEmpty || [$0.provider, $0.title, $0.source].contains { $0.localizedStandardContains(query) }
        }
    }

    private static func model(_ model: ModelDescriptor, matches query: String) -> Bool {
        [model.displayName, model.qualifiedID].contains { $0.localizedStandardContains(query) }
    }
}

extension ModelDescriptor {
    /// The provider is an instance and the model identifier may itself contain slashes.
    public var qualifiedID: String { provider + "/" + model }
}

extension ThreadModel {
    /// A snapshot can carry a model identifier in both fields. Its profile, when present,
    /// identifies the instance. A live model change supplies the separate provider.
    public var catalogModelID: String {
        let id = model.isEmpty ? modelProvider : model
        let provider = modelProfile ?? (modelProvider == id ? "" : modelProvider)
        return provider.isEmpty || id.isEmpty ? id : provider + "/" + id
    }

    /// The model label for this session: the loaded catalog's display name,
    /// else the live thread's model identity, else the Board row's name while
    /// the thread has no identity.
    public func displayModelName(catalog: ModelListResponse?, boardName: String?) -> String? {
        if let entry = catalog?.data.first(where: { $0.qualifiedID == catalogModelID }) {
            let display = entry.displayName.trimmingCharacters(in: .whitespacesAndNewlines)
            if !display.isEmpty { return display }
            let model = entry.model.trimmingCharacters(in: .whitespacesAndNewlines)
            if !model.isEmpty { return model }
        }
        let model = model.trimmingCharacters(in: .whitespacesAndNewlines)
        if !model.isEmpty { return model }
        let provider = modelProvider.trimmingCharacters(in: .whitespacesAndNewlines)
        if !provider.isEmpty { return provider }
        let board = boardName?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return board.isEmpty ? nil : board
    }
}

extension ModelListResponse {
    /// Short names work only when unambiguous. A full catalog identity takes precedence.
    func model(named argument: String) -> ModelDescriptor? {
        if let exact = data.first(where: { $0.qualifiedID == argument }) { return exact }
        let matches = data.filter { $0.model == argument || $0.displayName == argument }
        return matches.count == 1 ? matches.first : nil
    }
}
