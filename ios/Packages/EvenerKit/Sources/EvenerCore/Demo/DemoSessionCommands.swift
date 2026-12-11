import AppWireTypes
import Foundation

extension DemoWorld {
    func compact(_ params: ThreadCompactStartParams) throws -> EmptyResponse {
        let session = try session(ref: params.ref)
        session.contextUsed /= 2
        return EmptyResponse()
    }

    func fork(_ params: ThreadForkParams) throws -> ThreadForkResponse {
        let source = try session(ref: params.ref)
        guard let project = project(source.projectKey), source.isTopLevel else {
            throw DemoWireError.invalidParams("Session cannot fork")
        }
        let id = "sess-fork-\(nextSessionNumber)"
        nextSessionNumber += 1
        let child = DemoSession(id: id, title: source.title, project: project, model: source.model, status: .idle, createdAt: nowMs)
        var original = ""
        if params.aside {
            child.turns = source.turns
        } else if params.deferInput, let turn = source.turns.firstIndex(where: { turn in
            turn.items.contains { $0.transcriptKey == params.sourceItemKey && $0.type == DemoValue.userMessage }
        }) {
            original = source.turns[turn].items.first { $0.transcriptKey == params.sourceItemKey }?.text ?? ""
            child.turns = Array(source.turns[..<turn])
        } else { throw DemoWireError.invalidParams("Unknown source message") }
        child.entryCount = source.entryCount
        child.snapshotLength = child.turns.flatMap(\.items).reduce(0) { $0 + DemoWire.encode($1).count }
        child.nextTurnNumber = source.nextTurnNumber
        child.reasoningEffort = source.reasoningEffort
        child.enabledPlugins = source.enabledPlugins
        sessions[id] = child
        return ThreadForkResponse(thread: wireThread(child), originalInput: original)
    }

    func projectFiles(_ params: FilesSearchParams) throws -> FilesSearchResponse {
        if !params.ref.isEmpty { _ = try session(ref: params.ref) }
        else if !params.cwd.hasPrefix("/") { throw DemoWireError.invalidParams("Working directory required") }
        let includeHidden = params.query.hasPrefix(".") || params.query.contains("/.")
        var paths = Set(Self.harborFiles.keys.filter { includeHidden || !$0.hasPrefix(".") })
        for file in paths {
            var components = file.split(separator: "/").dropLast()
            while !components.isEmpty {
                paths.insert(components.joined(separator: "/") + "/")
                components = components.dropLast()
            }
        }
        return FilesSearchResponse(items: paths.filter { params.query.isEmpty || $0.localizedCaseInsensitiveContains(params.query) }
            .sorted().prefix(params.limit > 0 ? min(50, params.limit) : 25).map {
                $0.hasSuffix("/") ? FileSearchItem(path: String($0.dropLast()), kind: "dir") : FileSearchItem(path: $0, kind: "file")
            })
    }

    func pluginPreview(_ params: PluginPreviewParams) -> PluginPreviewResponse {
        let selected = params.launchOverrides?.enabledPlugins?.contains("review") ?? true
        return PluginPreviewResponse(plugins: [
            PluginLaunchCandidate(name: "review", description: "Review the current changes.", selected: selected,
                                  commandCount: 1, components: PluginComponents(commands: ["changes"]))
        ])
    }

    func demoCatalog(_ session: DemoSession) -> EvenerDiagnostics {
        let catalog = launchCatalog(SpawnSlashCatalogParams(cwd: session.cwd, launchOverrides: LaunchConfigLayer(enabledPlugins: session.enabledPlugins)))
        return EvenerDiagnostics(commands: catalog.commands, skills: catalog.skills)
    }

    func launchCatalog(_ params: SpawnSlashCatalogParams) -> SpawnSlashCatalogResponse {
        let review = params.launchOverrides?.enabledPlugins?.contains("review") ?? true
        return SpawnSlashCatalogResponse(
            commands: review ? [CommandDescriptor(name: "changes", pluginName: "review", source: "plugin")] : [],
            skills: [
                EvenerSkillInfo(name: "test-plan", description: "Plan a focused test run.", userInvocable: true, available: true),
                EvenerSkillInfo(name: "review-plan", description: "Plan a focused code review.", userInvocable: true, available: true),
            ])
    }
}
