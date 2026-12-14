import AppWire
import AppWireTypes
import Foundation

/// Everything the demo hub knows, and the hub's answers computed from it.
///
/// Only the `DemoHub` actor holds a world, and nothing in it escapes the
/// actor except encoded frames, so it needs no synchronization of its own.
final class DemoWorld {
    struct Connection {
        var initialized = false
        var subscriptions: Set<String> = []
    }

    let clock: any ConnectionClock
    /// Wall time, in Unix milliseconds, at the clock's zero.
    let wallOrigin: Int
    /// The protocol version this hub speaks and requires of a client.
    var protocolVersion = WireProtocol.version

    var projects: [DemoProject] = []
    var sessions: [String: DemoSession] = [:]
    let pluginSettings = DemoPlugins()
    var pairingRequests: [String: DevicePairingStatus] = [:]
    var maintenance = DemoHubBuild()
    var keyboardShortcuts = KeybindingsOverrides(version: 1)
    var connections: [Int: Connection] = [:]
    /// Frames to send, in order, and the connection each goes to.
    var outbox: [(connection: Int, text: String)] = []

    var navigation: DemoNavigationState
    /// The attention level last announced for each session.
    var attentionLevels: [String: String] = [:]
    /// Keyed thread/start results (cmd/evener-hub/creation_store.go).
    var threadStarts: [String: (fingerprint: Data, sessionID: String)] = [:]
    /// When each working session that went idle starts its next turn.
    var cycleDue: [String: Duration] = [:]
    /// Directories the person created from the new-session form.
    var createdDirectories: Set<String> = []
    var agentInstructions = "Run the focused tests before submitting a change."
    var delegatePageSize: Int?
    /// Whether a session row says its delete also removes its delegated
    /// child transcripts: an ACP root's whole tree.
    var deletesChildTranscripts = false
    /// The child whose transcript cleanup the partial-delete fixture scripts
    /// to fail after ownership succeeded.
    var cleanupFailureChildID: String?
    /// Why the partial-delete fixture's scripted cleanup fails.
    static let simulatedCleanupFailureReason = "simulated cleanup failure"
    var transcriptDefaults = TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: .intent))
    var globalLaunchLayer = LaunchConfigLayer()
    var projectLaunchLayers: [String: LaunchConfigLayer] = [:]
    /// Keys of the projects the person archived.
    var archivedProjects: Set<String> = []
    var favoriteProjects: Set<String> = []
    var pinNames: [String: String] = [:]
    var sessionPins: [String: String] = [:]
    /// Image bytes by the path the hub serves them at: images the person
    /// sent, and story images once drawn.
    var images: [String: Data] = [:]
    /// Story images not drawn yet, by path.
    var imageRecipes: [String: DemoImageRecipe] = [:]
    var nextSessionNumber = 1
    var nextRoundNumber = 1
    var nextEscalationNumber = 1

    init(clock: any ConnectionClock, wallOrigin: Int) {
        self.clock = clock
        self.wallOrigin = wallOrigin
        self.navigation = DemoNavigationState(generationID: DemoIDs.hex(of: "navigation:\(wallOrigin)", count: 32))
    }

    // MARK: Time

    var now: Duration { clock.now() }

    /// The wall time of `instant` on the demo clock, in Unix milliseconds.
    func wallMs(at instant: Duration) -> Int {
        let (seconds, attoseconds) = instant.components
        return wallOrigin + Int(seconds) * 1000 + Int(attoseconds / 1_000_000_000_000_000)
    }

    var nowMs: Int { wallMs(at: now) }

    // MARK: Connections

    func open(_ connection: Int) {
        connections[connection] = Connection()
    }

    func close(_ connection: Int) {
        connections.removeValue(forKey: connection)
    }

    func emit<P: Encodable>(_ notification: WireNotification<P>, _ params: P, toSubscribersOf sessionID: String) {
        let text = DemoWire.notification(notification, params)
        for (id, connection) in connections.sorted(by: { $0.key < $1.key })
        where connection.initialized && connection.subscriptions.contains(sessionID) {
            outbox.append((id, text))
        }
    }

    /// Sends to every initialized connection, as appserver's BroadcastAll does
    /// for hub-originated notifications (cmd/evener-hub/main.go:113-129).
    func broadcast<P: Encodable>(_ notification: WireNotification<P>, _ params: P) {
        let text = DemoWire.notification(notification, params)
        for (id, connection) in connections.sorted(by: { $0.key < $1.key }) where connection.initialized {
            outbox.append((id, text))
        }
    }

    func takeOutbox() -> [(connection: Int, text: String)] {
        defer { outbox.removeAll() }
        return outbox
    }

    // MARK: Requests

    /// Answers one frame from `connection`: the response to a request, or nil
    /// for a notification.
    func receive(_ frame: DemoIncomingFrame, from connection: Int) -> String? {
        guard let method = frame.method else { return nil }
        // Client notifications (only `initialized`) need no answer.
        guard let id = frame.id, !id.isNull else { return nil }
        do {
            if let answer = try route(method, frame.params, id: id, from: connection) { return answer }
            throw DemoWireError.methodNotFound(method)
        } catch let error as DemoWireError {
            return DemoWire.text(DemoErrorFrame(id: id, error: error))
        } catch {
            return DemoWire.text(DemoErrorFrame(id: id, error: .invalidParams("\(error)")))
        }
    }

    private func route(_ method: String, _ params: JSONValue?, id: JSONValue, from connection: Int) throws -> String? {
        func serve<P: Codable, R: Codable>(_ handle: WireMethod<P, R>, _ body: (P) throws -> R) throws -> String? {
            guard handle.name == method else { return nil }
            let decoded = try DemoWire.decode(P.self, from: params)
            return DemoWire.text(DemoResultFrame(id: id, result: try body(decoded)))
        }

        // ping is answered before the initialize gate
        // (internal/appserver/connection.go:289-290).
        if let answer = try serve(.ping, { _ in EmptyResponse() }) { return answer }
        if let answer = try serve(.initialize, { try initialize($0, connection) }) { return answer }
        guard connections[connection]?.initialized == true else { throw DemoWireError.initializeRequired }
        if let answer = try pluginSettings.answer(method, params: params, id: id) { return answer }
        if let answer = try serve(.evenerUpdateCheck, { try maintenance.check($0.channel) }) { return answer }
        if let answer = try serve(.evenerUpgrade, { try maintenance.install($0.requested) }) { return answer }
        if let answer = try serve(.evenerHubRestart, { _ in maintenance.restart() }) { return answer }
        if let answer = try serve(.evenerDaemonList, { _ in residentList() }) { return answer }
        if let answer = try serve(.evenerDaemonRetire, retireResident) { return answer }
        if let answer = try serve(.evenerSettingsKeybindingsGet, { _ in keyboardShortcuts }) { return answer }
        if method == WireMethod<KeybindingsPatchParams, KeybindingsOverrides>.evenerSettingsKeybindingsPatch.name {
            let request = try DemoWire.decode(KeybindingsPatchParams.self, from: params)
            guard request.expectedRevision == keyboardShortcuts.revision else {
                let details = KeybindingsConflictData(evenerErrorInfo: .conflict, current: keyboardShortcuts)
                return DemoWire.text(JSONValue.object(["id": id, "error": .object([
                    "code": .int(Int64(JSONRPCErrorCode.conflict)), "message": .string("Shortcut revision conflict"),
                    "data": try JSONValue(encoding: details)])]))
            }
            keyboardShortcuts = KeybindingsOverrides(version: 1, revision: keyboardShortcuts.revision + 1,
                                                      rules: request.config.rules)
            broadcast(.evenerSettingsKeybindingsChanged, keyboardShortcuts)
            return DemoWire.text(DemoResultFrame(id: id, result: keyboardShortcuts))
        }

        if let answer = try serve(.evenerMobilePairing, { _ in MobilePairingResponse(authUrl: "https://demo.example/auth/demo") }) { return answer }
        if let answer = try serve(.evenerDevicePairingCreate, issueInvitation) { return answer }
        if let answer = try serve(.evenerDevicePairingRead, { pairingRequests[$0.invitation] ?? DevicePairingStatus(state: "expired") }) { return answer }
        if let answer = try serve(.evenerDevicePairingApprove, approveReceiver) { return answer }
        if let answer = try serve(.evenerDevicePairingCancel, { params in
            pairingRequests.removeValue(forKey: params.invitation)
            return DevicePairingStatus(state: "expired")
        }) { return answer }

        // Board
        if let answer = try serve(.evenerNavigationRead, navigationRead) { return answer }
        if let answer = try serve(.evenerNoticesList, { _ in NoticesListResponse(notices: []) }) { return answer }
        if let answer = try serve(.evenerActivityRead, activityRead) { return answer }
        if let answer = try serve(.evenerSessionSeenSet, seenSet) { return answer }
        if let answer = try serve(.evenerArchiveSet, archiveSet) { return answer }
        if let answer = try serve(.evenerFavoriteSet, setFavorite) { return answer }
        if let answer = try serve(.evenerSessionPinAssign, assignPin) { return answer }
        if let answer = try serve(.evenerSessionPinUnpin, unpin) { return answer }
        if let answer = try serve(.evenerPinSectionRename, renamePin) { return answer }
        if let answer = try serve(.evenerPinSectionDelete, deletePin) { return answer }
        if let answer = try serve(.threadShutdown, { try endSession($0.ref) }) { return answer }
        if let answer = try serve(.evenerThreadForceStop, forceStopResident) { return answer }
        if let answer = try serve(.evenerSessionDelete, deleteSession) { return answer }
        if let answer = try serve(.evenerProjectDelete, deleteProject) { return answer }
        if let answer = try serve(.evenerArchivedList, archivedList) { return answer }
        if let answer = try serve(.evenerSearch, search) { return answer }

        // Conversation
        if let answer = try serve(.evenerThreadHistoryRead, { try historyRead($0, connection) }) { return answer }
        if let answer = try serve(.threadRead, { try threadRead($0, connection) }) { return answer }
        if let answer = try serve(.evenerThreadHistoryTurnsList, historyTurnsList) { return answer }
        if let answer = try serve(.evenerThreadHistoryItemsFetch, historyItemsFetch) { return answer }
        if let answer = try serve(.threadTurnsList, turnsList) { return answer }
        if let answer = try serve(.threadUnsubscribe, { unsubscribe($0, connection) }) { return answer }
        if let answer = try serve(.evenerThreadNameSet, threadNameSet) { return answer }
        if let answer = try serve(.threadModelSet, threadModelSet) { return answer }
        if let answer = try serve(.threadReasoningEffortSet, threadReasoningEffortSet) { return answer }

        if let answer = try serve(.threadCompactStart, compact) { return answer }
        if let answer = try serve(.threadClear, clearThread) { return answer }
        if let answer = try serve(.threadFork, fork) { return answer }
        if let answer = try serve(.evenerFilesSearch, projectFiles) { return answer }

        // Composer, asks and approvals
        if let answer = try serve(.turnStart, turnStart) { return answer }
        if let answer = try serve(.turnSteer, turnSteer) { return answer }
        if let answer = try serve(.turnQueue, turnQueue) { return answer }
        if let answer = try serve(.turnDrainAsSteer, turnDrainAsSteer) { return answer }
        if let answer = try serve(.turnPromoteQueuedAsSteer, turnPromoteQueuedAsSteer) { return answer }
        if let answer = try serve(.turnCancelQueued, turnCancelQueued) { return answer }
        if let answer = try serve(.turnInterrupt, turnInterrupt) { return answer }
        if let answer = try serve(.evenerSandboxEscalationResolve, escalationResolve) { return answer }
        if let answer = try serve(.evenerMutationStatus, mutationStatus) { return answer }

        // Session activity
        if let answer = try serve(.evenerThreadActivityRead, sessionActivityRead) { return answer }
        if let answer = try serve(.evenerThreadDelegatesList, delegatesList) { return answer }
        if let answer = try serve(.evenerThreadJobsList, jobsList) { return answer }
        if let answer = try serve(.evenerThreadWatchesList, watchesList) { return answer }
        if let answer = try serve(.evenerJobsOutput, jobsOutput) { return answer }
        if let answer = try serve(.evenerTasksList, tasksList) { return answer }
        if let answer = try serve(.evenerDelegateStop, delegateStop) { return answer }
        if let answer = try serve(.goalSet, goalSet) { return answer }
        if let answer = try serve(.notesHumanSet, notesHumanSet) { return answer }
        if let answer = try serve(.urlsRemove, urlsRemove) { return answer }

        // Starting a session
        if let answer = try serve(.evenerHarnessesList, { _ in HarnessListResponse(data: [
            HarnessDescriptor(id: "evener", label: "Evener", kind: "evener", fileInput: true)
        ]) }) { return answer }
        if let answer = try serve(.evenerPluginPreview, pluginPreview) { return answer }
        if let answer = try serve(.evenerSpawnSlashCatalog, launchCatalog) { return answer }
        if let answer = try serve(.evenerProjectsRecent, projectsRecent) { return answer }
        if let answer = try serve(.modelList, { _ in modelList() }) { return answer }
        if let answer = try serve(.evenerPathValidate, pathValidate) { return answer }
        if let answer = try serve(.evenerDirsCreate, dirsCreate) { return answer }
        if let answer = try serve(.evenerGitHead, gitHead) { return answer }
        if let answer = try serve(.evenerLaunchResolve, launchResolve) { return answer }
        if let answer = try serve(.evenerLaunchSchema, { _ in Self.settingsSchema }) { return answer }
        if let answer = try serve(.evenerLaunchGetLayer, {
            $0.layer == "project" ? projectLaunchLayers[$0.cwd] ?? LaunchConfigLayer() : globalLaunchLayer
        }) { return answer }
        if let answer = try serve(.evenerLaunchSetLayer, { params in
            if params.layer == "project" { projectLaunchLayers[params.cwd] = params.config }
            else { globalLaunchLayer = params.config }
            return try launchResolve(LaunchConfigResolveParams(cwd: params.cwd))
        }) { return answer }
        if let answer = try serve(.evenerSettingsAgentsDocGet, { _ in agentsDocument }) { return answer }
        if let answer = try serve(.evenerSettingsTranscriptDisplayGet, { _ in transcriptDefaults }) { return answer }
        if method == WireMethod.evenerSettingsTranscriptDisplayPatch.name {
            let patch = try DemoWire.decode(TranscriptDisplayDefaultsPatchParams.self, from: params)
            guard TranscriptViewportClass.allKnown.contains(patch.layout), patch.config.valid else {
                throw DemoWireError.invalidParams("Unknown transcript display configuration")
            }
            var current = patch.layout == .mobile ? transcriptDefaults.mobile : transcriptDefaults.desktop
            guard current.revision == patch.expectedRevision else {
                let data = TranscriptDisplayConflictData(evenerErrorInfo: .conflict, layout: patch.layout, current: current)
                let error = WireError(code: JSONRPCErrorCode.conflict, message: "Transcript default changed", data: try JSONValue(encoding: data))
                return DemoWire.text(["id": id, "error": try JSONValue(encoding: error)])
            }
            if current.config != patch.config {
                current.revision += 1
                current.config = patch.config
                if patch.layout == .mobile { transcriptDefaults.mobile = current } else { transcriptDefaults.desktop = current }
                broadcast(.evenerSettingsTranscriptDisplayChanged, .init(layout: patch.layout, revision: current.revision, config: current.config))
            }
            return DemoWire.text(DemoResultFrame(id: id, result: TranscriptDisplayPatchResponse(
                layout: patch.layout, revision: current.revision, config: current.config)))
        }
        if let answer = try serve(.evenerSettingsAgentsDocSet, { params in
            agentInstructions = params.content
            return agentsDocument
        }) { return answer }
        if let answer = try serve(.evenerSettingsOverview, { _ in SettingsOverviewResponse(
            hub: SettingsHubOverview(version: maintenance.running, buildChannel: maintenance.runningChannel, runDir: "/Users/demo/.evener/run"),
            storage: SettingsStorageOverview(stateDir: "/Users/demo/.evener"),
            agents: ["default", "explorer", "subagent"].map { SettingsAgentEntry(name: $0) },
            mcpDiscovered: SettingsMCPOverview(servers: globalLaunchLayer.mcps.map {
                SettingsMCPServerEntry(name: $0.name, transport: "stdio", status: "configured")
            })) }) { return answer }
        if let answer = try serve(.evenerInstanceList, { _ in Self.demoProviders }) { return answer }
        if let answer = try serve(.evenerAuthStatus, { AuthStatusResponse(provider: $0.provider, supported: true) }) { return answer }
        if let answer = try serve(.evenerPathsComplete, pathsComplete) { return answer }
        if let answer = try serve(.evenerHostList, { _ in HostListResponse(hosts: []) }) { return answer }
        if let answer = try serve(.threadStart, threadStart) { return answer }
        return nil
    }

    // MARK: Lookup

    func session(ref: String) throws -> DemoSession {
        let prefix = "\(DemoValue.localSource):"
        let id = ref.hasPrefix(prefix) ? String(ref.dropFirst(prefix.count)) : ref
        guard let session = sessions[id] else { throw DemoWireError.threadNotFound(id) }
        return session
    }

    func session(ref: String, threadID: String) throws -> DemoSession {
        try session(ref: ref.isEmpty ? threadID : ref)
    }

    func project(_ key: String) -> DemoProject? {
        projects.first { $0.key == key }
    }

    func children(of session: DemoSession) -> [DemoSession] {
        session.delegates.compactMap { sessions[$0.childID] }
    }

    /// Top-level sessions, in creation order.
    var topLevelSessions: [DemoSession] {
        sessions.values.filter(\.isTopLevel).sorted { ($0.createdAt, $0.id) < ($1.createdAt, $1.id) }
    }
}
