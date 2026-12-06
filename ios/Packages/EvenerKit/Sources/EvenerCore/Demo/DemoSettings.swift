import AppWireTypes
import Foundation

// What a person changes about a session from its row or its menu: archiving
// it, renaming it, and choosing its model and effort.

extension DemoWorld {
    var agentsDocument: AgentsDocResponse {
        AgentsDocResponse(path: Self.home + "/.evener/AGENTS.md", exists: !agentInstructions.isEmpty, content: agentInstructions)
    }

    static var settingsSchema: LaunchOptionSchemaResponse {
        let options = [
            ("model", "Model", "Agent", "modelPicker"), ("reasoningEffort", "Reasoning effort", "Agent", "text"),
            ("mcps", "Inline MCP servers", "MCP", "mcpServerList"), ("mcpConfigs", "MCP config files", "MCP", "pathList"),
            ("maxRounds", "Max rounds", "Limits", "integer")
        ]
        return LaunchOptionSchemaResponse(options: options.map { field, title, group, kind in
            LaunchOption(field: field, wireField: field, label: title, group: group, kind: kind,
                         pathKind: field == "mcpConfigs" ? "file" : "", defaultableLayers: ["global", "project"],
                         perLaunch: true, driverSupport: ["evener": true])
        })
    }

    static var demoProviders: InstanceListResponse {
        let groups = Dictionary(grouping: models, by: \.provider)
        let instances = groups.keys.sorted().map { name in
            InstanceEntry(name: name, providerId: name, implicit: true, isDefault: name == models.first?.provider,
                          models: (groups[name] ?? []).map { InstanceModelEntry(id: $0.model) })
        }
        return InstanceListResponse(instances: instances, writesRefused: true)
    }
    // MARK: evener/archive/set

    /// cmd/evener-hub/app_archive.go:22-134: records the decision, rebuilds
    /// navigation and returns the committed receipt. A session's id may be
    /// its bare id or its "local:" ref
    /// (cmd/evener-hub/internal/hubcore/archive.go:50-60); a decision for an
    /// id nothing carries is recorded all the same and changes nothing.
    func archiveSet(_ params: ArchiveParams) throws -> ArchiveResponse {
        guard params.kind == .session || params.kind == .project else {
            throw DemoWireError.invalidParams("kind must be \"session\" or \"project\"")
        }
        guard !params.id.isEmpty else { throw DemoWireError.invalidParams("id is required") }
        if params.kind == .project {
            guard params.id != "no-project" else {
                throw DemoWireError.invalidParams("no-project is not a local project")
            }
            // The demo has one source, its own machine, so a project is
            // named by its working directory (app_archive.go:52-61).
            guard !params.workingDir.isEmpty else {
                throw DemoWireError.invalidParams("workingDir is required for project archive")
            }
            guard project(params.id)?.workingDir == params.workingDir else {
                throw DemoWireError.invalidParams("project ID does not match workingDir")
            }
            if params.archived {
                archivedProjects.insert(params.id)
            } else {
                archivedProjects.remove(params.id)
            }
        } else {
            guard params.source.isEmpty || params.source == DemoValue.localSource else {
                throw DemoWireError.invalidParams("source is not supported for session archive")
            }
            (try? session(ref: params.id.trimmingCharacters(in: .whitespacesAndNewlines)))?.archived = params.archived
        }
        return ArchiveResponse(
            ok: true, navigation: NavigationMutation(generationId: navigation.generationID, targets: publish()))
    }

    // MARK: evener/thread/name/set

    /// server/appwire_thread_settings.go:101-116 and agent/session.go:3073-3096:
    /// the trimmed name becomes the session's title, and its subscribers hear
    /// it changed with the source "user" (agent/session_namer.go:23).
    func threadNameSet(_ params: ThreadNameSetParams) throws -> EmptyResponse {
        let session = try rootSession(params.ref)
        let name = params.name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty else { throw DemoWireError.invalidParams("name is required") }
        session.title = name
        emit(.evenerThreadNameChanged, ThreadNameChangedParams(
            threadId: session.id, ref: session.ref, name: name, source: DemoValue.userSource),
             toSubscribersOf: session.id)
        return EmptyResponse()
    }

    // MARK: thread/model/set

    /// server/appwire_thread_settings.go:44-77: the provider and the model
    /// travel apart, and a model the hub does not offer is refused as
    /// invalid params. The change is announced as the daemon announces it
    /// (internal/appprojector/appwire_projection.go:301-316).
    func threadModelSet(_ params: ThreadModelSetParams) throws -> EmptyResponse {
        let session = try rootSession(params.ref)
        let model = params.model.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !model.isEmpty else { throw DemoWireError.invalidParams("model is required") }
        let provider = params.modelProvider.trimmingCharacters(in: .whitespacesAndNewlines)
        guard
            let choice = Self.models.first(where: {
                $0.model == model && (provider.isEmpty || $0.provider == provider)
            })
        else { throw DemoWireError.invalidParams("unknown model \"\(model)\"") }
        session.model = choice
        // An effort the new model does not offer falls back to its default.
        if let effort = session.reasoningEffort, !choice.effortLevels.contains(effort) {
            session.reasoningEffort = nil
        }
        emit(.threadModelChanged, ThreadModelChangedParams(
            threadId: session.id, ref: session.ref, modelProvider: choice.provider, model: choice.model,
            reasoningEffortLevels: choice.effortLevels, supportsReasoning: true,
            defaultReasoningEffort: choice.defaultEffort, contextUsed: session.contextUsed, contextWindow: 200_000,
            contextPressure: Double(session.contextUsed) / 200_000, compactionThreshold: 160_000),
             toSubscribersOf: session.id)
        return EmptyResponse()
    }

    // MARK: thread/reasoning-effort/set

    /// server/appwire_thread_settings.go:118-135: the effort is normalized
    /// (llm/types.go:1011-1019) and checked against the vocabulary
    /// (llm/effort/effort.go:15-56), then announced
    /// (internal/appprojector/appwire_projection.go:336-342).
    func threadReasoningEffortSet(_ params: ThreadReasoningEffortSetParams) throws -> EmptyResponse {
        let session = try rootSession(params.ref)
        var effort = params.reasoningEffort.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if ["null", "off", "false", "0"].contains(effort) { effort = Self.effortNone }
        guard effort.isEmpty || effort == Self.effortNone || Self.effortTiers.contains(effort) else {
            throw DemoWireError.invalidParams("invalid reasoning effort: \(params.reasoningEffort)")
        }
        session.reasoningEffort = effort.isEmpty ? nil : effort
        emit(.threadReasoningEffortChanged, ThreadReasoningEffortChangedParams(
            threadId: session.id, ref: session.ref, reasoningEffort: effort), toSubscribersOf: session.id)
        return EmptyResponse()
    }

    /// llm/effort/effort.go:15-20.
    private static let effortNone = "none"
    private static let effortTiers = ["minimal", "low", "medium", "high", "xhigh", "max"]

    /// The session a setting names, which must be one this hub's own machine
    /// serves (server/appwire_thread_settings.go:137-164).
    private func rootSession(_ ref: String) throws -> DemoSession {
        let trimmed = ref.trimmingCharacters(in: .whitespacesAndNewlines)
        if let colon = trimmed.firstIndex(of: ":"), trimmed[..<colon] != DemoValue.localSource {
            throw DemoWireError(
                code: DemoWireError.unavailableCode, message: "thread is unavailable",
                data: ErrorData(evenerErrorInfo: .sessionUnavailable))
        }
        return try session(ref: trimmed)
    }
}
