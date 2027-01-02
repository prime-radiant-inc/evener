import AppWireTypes
import Foundation

extension DemoWorld {
    /// The models the demo offers. Provider and model names are fictional.
    static let models = [
        DemoModelChoice(provider: "meridian", model: "meridian-large-2", displayName: "Meridian Large 2",
                        effortLevels: ["low", "medium", "high"], defaultEffort: "high"),
        DemoModelChoice(provider: "meridian", model: "meridian-swift-2", displayName: "Meridian Swift 2",
                        effortLevels: ["low", "medium", "high"], defaultEffort: "medium"),
        DemoModelChoice(provider: "kestrel", model: "kestrel-code-5", displayName: "Kestrel Code 5",
                        effortLevels: ["minimal", "low", "medium", "high"], defaultEffort: "medium"),
    ]

    /// The home folder of the demo's computer.
    static let home = "/Users/demo"

    // MARK: The new-session form's reads

    /// Working directories, most recently active session first; 15 unless
    /// asked otherwise (cmd/evener-hub/app_rpc.go:2162-2214).
    func projectsRecent(_ params: ProjectsRecentParams) -> ProjectsRecentResponse {
        let limit = params.limit <= 0 ? 15 : params.limit
        var seen: Set<String> = []
        let dirs = topLevelSessions.sorted { $0.updatedAt > $1.updatedAt }.compactMap { session -> String? in
            seen.insert(session.cwd).inserted ? session.cwd : nil
        }
        return ProjectsRecentResponse(data: Array(dirs.prefix(limit)))
    }

    /// Rows by provider; the configured default is the only one marked
    /// (cmd/evener-hub/app_models.go:33-69, 564-610).
    func modelList() -> ModelListResponse {
        let rows = Self.models.enumerated().map { index, model in
            ModelDescriptor(
                provider: model.provider, model: model.model, displayName: model.displayName, contextWindow: 200_000,
                supportsTools: true, supportsVision: true, supportsReasoning: true,
                reasoningEffortLevels: model.effortLevels, instanceDefault: index == 0)
        }.sorted { $0.provider < $1.provider }
        return ModelListResponse(data: rows, recent: [rows[0]])
    }

    /// Never an RPC error; the answer says why a path is not usable
    /// (fspaths/app_paths.go:150-218). The demo's computer has its project
    /// directories and the folders above them.
    func pathValidate(_ params: PathValidateParams) -> PathValidateResponse {
        var path = params.path.trimmingCharacters(in: .whitespaces)
        guard !path.isEmpty else { return PathValidateResponse(valid: false, error: "path is required") }
        if path == "~" || path.hasPrefix("~/") { path = Self.home + path.dropFirst() }
        guard path.hasPrefix("/") else { return PathValidateResponse(path: path, valid: false, error: "absolute path required") }
        let isDirectory = knownDirectories.contains(path) || path == "/"
        let isFile = Self.harborFiles.keys.contains { DemoProjects.harbor.workingDir + "/" + $0 == path }
        if params.kind == "output-file" {
            return PathValidateResponse(path: path, valid: !isDirectory && knownDirectories.contains(FolderPaths.parent(of: path)))
        }
        guard (isDirectory && params.kind != "file") || (isFile && params.kind != "dir") else {
            return PathValidateResponse(path: path, valid: false, error: "stat \(path): no such file or directory")
        }
        return PathValidateResponse(path: path, valid: true)
    }

    /// cmd/evener-hub/app_dirs.go:17-44: `~/` is the home folder. The demo's
    /// person can write only under their home folder, so anywhere else fails
    /// the way MkdirAll does there.
    func dirsCreate(_ params: DirsCreateParams) throws -> DirsCreateResponse {
        var path = params.path.trimmingCharacters(in: .whitespaces)
        guard !path.isEmpty else { throw DemoWireError.invalidParams("path is required") }
        if path == "~" || path.hasPrefix("~/") { path = Self.home + path.dropFirst() }
        guard path.hasPrefix("/") else { throw DemoWireError.invalidParams("absolute path required") }
        path = (path as NSString).standardizingPath
        guard path == Self.home || path.hasPrefix(Self.home + "/") else {
            throw DemoWireError.internalError("mkdir \(path): permission denied")
        }
        let created = !knownDirectories.contains(path)
        if created { createdDirectories.insert(path) }
        return DirsCreateResponse(path: path, created: created)
    }

    /// cmd/evener-hub/app_git_head.go:21-53: the branch, or "" outside a
    /// repository.
    func gitHead(_ params: GitHeadParams) -> GitHeadResponse {
        let origin = params.includeOrigin && params.cwd == DemoProjects.harbor.workingDir ? "https://git.example/harbor/harbor.git" : ""
        return GitHeadResponse(head: projects.first { $0.workingDir == params.cwd }?.branch ?? "", originUrl: origin)
    }

    /// The effective launch config for a directory, with no layers
    /// (launchconfig/wire.go:107-133).
    func launchResolve(_ params: LaunchConfigResolveParams) throws -> LaunchConfigResolved {
        guard params.cwd.hasPrefix("/") else { throw DemoWireError.invalidParams("cwd: absolute path required") }
        let model = Self.models[0]
        var configuration = globalLaunchLayer
        var layers = ["global": globalLaunchLayer]
        if let project = projectLaunchLayers[params.cwd] {
            let global = try JSONValue(encoding: configuration).decode([String: JSONValue].self)
            let overrides = try JSONValue(encoding: project).decode([String: JSONValue].self)
            configuration = try JSONValue.object(global.merging(overrides) { _, value in value }).decode(LaunchConfigLayer.self)
            layers["project"] = project
        }
        if let launch = params.launchOverrides {
            let effective = configuration.optionValues.merging(launch.optionValues) { _, value in value }
            configuration = try JSONValue.object(effective).decode(LaunchConfigLayer.self)
            layers["session"] = launch
        }
        if configuration.model.isEmpty { configuration.model = model.modelRef }
        if configuration.reasoningEffort.isEmpty { configuration.reasoningEffort = model.defaultEffort }
        return LaunchConfigResolved(effective: configuration, layers: layers)
    }

    /// Completions are immediate children. Mixed listings mark directories
    /// with a trailing slash; a leading dot in the filter reveals hidden items.
    func pathsComplete(_ params: PathsCompleteParams) -> PathsCompleteResponse {
        let prefix = params.prefix.isEmpty ? Self.home + "/" : params.prefix
        let folder = prefix.hasSuffix("/") ? String(prefix.dropLast()) : FolderPaths.parent(of: prefix)
        let parent = folder.isEmpty ? "/" : folder
        let filter = prefix.hasSuffix("/") ? "" : FolderPaths.basename(prefix)
        let dirs = knownDirectories
        let candidates = params.includeFiles ? dirs.union(Self.harborFiles.keys.map { DemoProjects.harbor.workingDir + "/" + $0 }) : dirs
        let matches = candidates.filter {
            let name = FolderPaths.basename($0)
            return $0 != parent && FolderPaths.parent(of: $0) == parent
                && (!name.hasPrefix(".") || filter.hasPrefix("."))
                && (filter.isEmpty || name.localizedCaseInsensitiveContains(filter))
        }.sorted().map { params.includeFiles && dirs.contains($0) ? $0 + "/" : $0 }
        return PathsCompleteResponse(data: params.limit > 0 ? Array(matches.prefix(params.limit)) : matches)
    }

    /// Project directories, their parents, and directories the person made.
    private var knownDirectories: Set<String> {
        var dirs = createdDirectories.union([Self.home])
        let parents = Self.harborFiles.keys.map { FolderPaths.parent(of: DemoProjects.harbor.workingDir + "/" + $0) }
        for directory in projects.map(\.workingDir) + parents + Array(createdDirectories) {
            var path = directory
            while path.count > 1 {
                dirs.insert(path)
                path = (path as NSString).deletingLastPathComponent
            }
        }
        return dirs
    }

    // MARK: thread/start

    /// cmd/evener-hub/app_threadlifecycle.go:121-138 and creation_store.go:
    /// a keyed start that already ran answers with the same thread as
    /// `replayed` and starts nothing.
    func threadStart(_ params: ThreadStartParams) throws -> ThreadStartResponse {
        let key = params.clientMutationId
        if !key.isEmpty {
            guard key.utf8.count <= 128, key == key.trimmingCharacters(in: .whitespacesAndNewlines) else {
                throw DemoWireError.invalidParams("clientMutationId must be 1 to 128 bytes with no surrounding space")
            }
        }
        guard params.cwd.hasPrefix("/") else { throw DemoWireError.invalidParams("cwd: absolute path required") }
        guard !params.projectManager || params.manager else {
            throw DemoWireError.invalidParams("projectManager requires manager")
        }
        var fingerprintParams = params
        fingerprintParams.clientMutationId = ""
        fingerprintParams.source = ""
        let fingerprint = DemoWire.fingerprint(fingerprintParams)
        if !key.isEmpty, let earlier = threadStarts[key], let session = sessions[earlier.sessionID] {
            guard earlier.fingerprint == fingerprint else {
                // creation_store.go:438-440 refuses another payload under the
                // same key as conflicting-mutation-id.
                throw DemoWireError.conflictingMutationID("client mutation id reused for another start",
                                                          clientMutationId: key)
            }
            let turn = session.turns.first.map { Turn(id: $0.id, status: $0.status) } ?? Turn()
            return ThreadStartResponse(thread: wireThread(session), turn: turn, clientMutationId: key,
                                       disposition: .replayed)
        }

        let project = projectForDirectory(params.cwd)
        let model = Self.models.first { $0.model == params.model } ?? Self.models[0]
        let id = "sess-new-\(nextSessionNumber)-\(DemoIDs.hex(of: "start:\(wallOrigin):\(nextSessionNumber)", count: 8))"
        nextSessionNumber += 1
        let text = params.input.filter { $0.type == DemoValue.textInput }.map(\.text).joined(separator: "\n")
        let session = DemoSession(id: id, title: Self.title(for: text), project: project, model: model,
                                  status: .idle, createdAt: nowMs)
        session.manager = params.manager
        session.projectManager = params.projectManager
        session.enabledPlugins = params.launchOverrides?.enabledPlugins
        sessions[id] = session
        if !key.isEmpty { threadStarts[key] = (fingerprint, id) }
        var turn = Turn()
        if !params.input.isEmpty {
            let content = content(of: params.input, in: session)
            play(replyScript(for: session, to: content.text, input: .user(content.text, images: content.images)), on: session)
            turn = Turn(id: session.activeTurnID ?? "", itemsView: .full, status: DemoValue.inProgress)
        }
        return ThreadStartResponse(thread: wireThread(session), turn: turn, clientMutationId: key,
                                   disposition: key.isEmpty ? MutationDisposition(rawValue: "") : .applied)
    }

    private func projectForDirectory(_ cwd: String) -> DemoProject {
        if let project = projects.first(where: { $0.workingDir == cwd }) { return project }
        let project = DemoProject(key: "proj-\(DemoIDs.hex(of: cwd, count: 10))",
                                  name: (cwd as NSString).lastPathComponent, workingDir: cwd, branch: "main")
        projects.append(project)
        return project
    }

    /// A first title from the prompt's opening words, as a session gets
    /// before its generated title arrives.
    static func title(for prompt: String) -> String {
        let line = prompt.split(separator: "\n").first.map(String.init) ?? ""
        guard !line.isEmpty else { return "New session" }
        return line.count <= 60 ? line : String(line.prefix(57)) + "…"
    }
}
