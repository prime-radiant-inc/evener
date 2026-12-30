import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import Testing

/// Runs against a real hub. Skipped unless EVENER_LIVE_TESTS=1, with the hub
/// in EVENER_LIVE_HUB_ORIGIN (for example http://127.0.0.1:9180) and its
/// token in EVENER_LIVE_HUB_TOKEN. ios/scripts/test-live.sh builds a
/// disposable hub with its own HOME, runs this against it, and stops it.
@MainActor
@Suite(
    .enabled(if: ProcessInfo.processInfo.environment["EVENER_LIVE_TESTS"] == "1"),
    .timeLimit(.minutes(2))
)
struct AppModelLiveTests {
    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func onlyTheApprovedReceiverCanCollectTheHubCredentialAfterThePairingScreenCloses() async throws {
        let model = try app()
        await model.start()
        let hub = try #require(model.hub)
        try await settled("connected") { hub.reach == .connected }
        let operatorScreen = ClientPairing(session: hub.session)
        let advertised = "https://test-receiver.example"
        await operatorScreen.create(origin: advertised, tailnet: false)
        let issued = try #require(operatorScreen.payload != nil ? operatorScreen.issued : nil)
        let payload = try #require(operatorScreen.payload)
        let receiver = DevicePairing(http: LocalPairingTransport(origin: hub.hub.origin), clientLabel: "Pairing test receiver")
        let first = PairingClaim(invitation: payload)
        let second = PairingClaim(invitation: payload)
        #expect(try await receiver.claim(first) == .pending)
        #expect(try await receiver.claim(second) == .pending)
        await operatorScreen.refresh()
        #expect(operatorScreen.status.claims.count == 2)
        let chosen = try #require(operatorScreen.status.claims.first { operatorScreen.comparison(for: $0) == second.comparison })
        await operatorScreen.approve(chosen)
        #expect(operatorScreen.status.approvedKey == chosen.publicKey)
        operatorScreen.close()
        #expect(try await receiver.claim(first) == .rejected)
        guard case .approved(let envelope) = try await receiver.claim(second) else { Issue.record("Missing approved envelope"); return }
        let received = try second.openEnvelope(envelope)
        let holdsTheHubToken = received.token == ProcessInfo.processInfo.environment["EVENER_LIVE_HUB_TOKEN"]
        #expect(!holdsTheHubToken)
        let signedIn = try await URLSessionHubHTTPClient().send(
            HubHTTPRequest(method: .get, url: hub.hub.origin.url(path: "/api/debug/subscriptions"), headers: ["Authorization": "Bearer " + received.token]),
            responseLimit: 1024 * 1024)
        #expect(signedIn.status == 200)
        #expect(received.origin.serialized == advertised)
        _ = try await hub.session.call(.evenerDevicePairingCancel, DevicePairingParams(invitation: issued.invitation))
        await operatorScreen.create(origin: advertised, tailnet: false)
        let abandoned = try #require(operatorScreen.issued?.invitation)
        operatorScreen.close()
        for _ in 0..<100 {
            if try await hub.session.call(.evenerDevicePairingRead, DevicePairingParams(invitation: abandoned)).state == "expired" { break }
            try await Task.sleep(for: .milliseconds(20))
        }
        let abandonedState = try await hub.session.call(.evenerDevicePairingRead, DevicePairingParams(invitation: abandoned)).state
        #expect(abandonedState == "expired")
        await hub.session.close()
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func pastingASingleUseSignInLinkPairsWithTheLiveHubOnce() async throws {
        let model = try app()
        await model.start()
        let hub = try #require(model.hub)
        try await settled("connected") { hub.reach == .connected }
        let created = try await hub.session.call(.evenerSignInCreateLink, NoParams())
        let link = hub.hub.origin.serialized + created.path

        let pairedHubs = HubsStore(credentials: InMemoryHubCredentialStore(), settings: InMemoryKeyValueStore())
        await pairedHubs.load()
        let flow = PairingFlow(hubs: pairedHubs, http: URLSessionHubHTTPClient())
        #expect(flow.submit(link))
        try await settled("paired from sign-in link") {
            if case .paired = flow.step { true } else { false }
        }
        let saved = try #require(pairedHubs.activeHub)
        #expect(saved.token != ProcessInfo.processInfo.environment["EVENER_LIVE_HUB_TOKEN"])
        let signedIn = try await URLSessionHubHTTPClient().send(
            HubHTTPRequest(method: .get, url: hub.hub.origin.url(path: "/api/debug/subscriptions"), headers: ["Authorization": "Bearer " + saved.token]),
            responseLimit: 1024 * 1024)
        #expect(signedIn.status == 200)

        let replayHubs = HubsStore(credentials: InMemoryHubCredentialStore(), settings: InMemoryKeyValueStore())
        await replayHubs.load()
        let replayFlow = PairingFlow(hubs: replayHubs, http: URLSessionHubHTTPClient())
        #expect(replayFlow.submit(link))
        try await settled("spent sign-in link reported expired") {
            replayFlow.step == .failed(.expired(hub.hub.origin))
        }
        await hub.session.close()
    }

    /// The disposable hub advertises a routable name but listens only on loopback.
    private struct LocalPairingTransport: HubHTTPClient {
        let origin: HubOrigin
        func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
            var local = request
            local.url = origin.url(path: request.url.path)
            return try await URLSessionHubHTTPClient().send(local, responseLimit: responseLimit)
        }
    }
    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func hostBrowserListsAndNarrowsRealDirectoryContents() async throws {
        let root = FileManager.default.temporaryDirectory.resolvingSymlinksInPath().appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: root.appending(path: "Sources"), withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        for name in ["Runner.swift", ".env.example"] {
            try Data(name.utf8).write(to: root.appending(path: name))
        }
        let model = try app()
        await model.start()
        let hub = try #require(model.hub)
        try await settled("connected to the disposable hub") { hub.reach == .connected }
        let settings = HostSettings(session: hub.session, host: LaunchHost.local)
        let first = try await settings.directoryEntries(in: root.path, limit: 1)
        #expect(first.entries.count == 1 && first.hasMore)
        let visible = try await settings.directoryEntries(in: root.path)
        #expect(!visible.hasMore)
        #expect(visible.entries.filter(\.isDirectory).map(\.name) == ["Sources"])
        #expect(visible.entries.filter { !$0.isDirectory }.map(\.name) == ["Runner.swift"])
        let hidden = try await settings.directoryEntries(in: root.path, matching: ".")
        #expect(hidden.entries.contains { $0.name == ".env.example" && !$0.isDirectory })
        let children = try await settings.directoryEntries(in: root.appending(path: "Sources").path)
        #expect(children.entries.isEmpty)
        await hub.session.close()
    }

    /// An app model with the live hub as its one saved hub, over the real
    /// WebSocket transport, keeping nothing on this Mac.
    private func app() throws -> AppModel {
        let environment = ProcessInfo.processInfo.environment
        let origin = try #require(environment["EVENER_LIVE_HUB_ORIGIN"])
        let token = try #require(environment["EVENER_LIVE_HUB_TOKEN"])
        let hub = try SavedHub(name: "Disposable hub", credential: HubCredential(address: origin, token: token))
        return AppModel(
            dependencies: AppDependencies(
                credentials: InMemoryHubCredentialStore(hubs: [hub]),
                // The mark of an app that has run before, so the hub is kept.
                keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]),
                persistence: InMemoryPersistence(),
                http: URLSessionHubHTTPClient(),
                client: ClientInfo(name: "evener-ios-tests", version: "1")))
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func twoPhoneClientsObserveCanonicalTranscriptDefaultsAndARejectedStalePatch() async throws {
        let first = try app(), second = try app()
        await first.start()
        await second.start()
        let writer = try #require(first.hub), reader = try #require(second.hub)
        try await settled("both phones read the hub defaults") { writer.transcriptDisplay.online && reader.transcriptDisplay.online }
        let original = writer.transcriptDisplay.confirmed(.mobile)
        var next = original.config
        next.advanced.tokenCounts.toggle()
        writer.transcriptDisplay.edit(.mobile, next)
        writer.transcriptDisplay.save(.mobile)
        try await settled("second phone received the settings change") {
            reader.transcriptDisplay.effective == next && writer.transcriptDisplay.draft(.mobile) == nil
        }
        let updated = reader.transcriptDisplay.confirmed(.mobile)
        #expect(updated.revision > original.revision)
        do {
            _ = try await reader.session.call(.evenerSettingsTranscriptDisplayPatch,
                TranscriptDisplayDefaultsPatchParams(layout: .mobile, expectedRevision: original.revision, config: original.config))
            Issue.record("A stale revision replaced another phone’s update")
        } catch let error as WireCallError {
            let conflict = try #require(try error.data?.decode(TranscriptDisplayConflictData.self))
            #expect(conflict.layout == .mobile && conflict.current == updated)
        }
        reader.transcriptDisplay.edit(.mobile, original.config)
        reader.transcriptDisplay.save(.mobile)
        try await settled("both clients observe the restored default") {
            writer.transcriptDisplay.effective == original.config && reader.transcriptDisplay.draft(.mobile) == nil
        }
        await writer.session.close()
        await reader.session.close()
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func shortcutEditsAndResetsReachOtherConnectedClients() async throws {
        let first = try app(), second = try app()
        await first.start()
        await second.start()
        let a = try #require(first.hub)
        let b = try #require(second.hub)
        let writer = a.keyboardShortcuts
        let observer = b.keyboardShortcuts
        try await settled("both clients read shortcut defaults") { writer.canEdit && observer.canEdit }
        let base = try #require(writer.overrides?.revision)
        try await writer.save(.set("Meta+G"), for: .find, revision: base)
        try await settled("second client received the edited shortcut") { observer.chord(for: .find) == "Meta+G" }
        let updated = try #require(observer.overrides?.revision)
        #expect(updated > base)
        try await observer.save(.reset, for: .find, revision: updated)
        try await settled("first client received the reset") { !writer.customized(.find) }
        #expect(writer.chord(for: .find) == ShortcutAction.find.defaultChord)
        await a.session.close()
        await b.session.close()
    }

    @Test func theHubServesTheNativeAdministrationScreens() async throws {
        let app = try app()
        await app.start()
        let scope = try #require(app.hub)
        let settings = HostSettings(session: scope.session, host: LaunchHost.local)
        _ = try await settings.launchLayer()
        let options = try await settings.call(.evenerLaunchSchema, NoParams()).options
        #expect(options.contains { $0.wireField == "mcps" && $0.defaultableLayers.contains("global") })
        #expect(try await settings.call(.evenerSettingsAgentsDocGet, NoParams()).path.isEmpty == false)
        #expect(try await settings.call(.evenerInstanceList, NoParams()).availableProviders.isEmpty == false)
        _ = try await settings.call(.evenerPluginList, NoParams())
        _ = try await settings.call(.evenerMarketplaceList, NoParams())
        let overview = try await scope.session.call(.evenerSettingsOverview, NoParams())
        #expect(overview.storage?.stateDir.isEmpty == false)
        #expect(overview.agents.contains { $0.name == "explorer" })
        _ = try await scope.session.call(.evenerHostList, NoParams())
        let residents = ResidentDaemons(hub: scope)
        await residents.refresh()
        #expect(residents.inventory != nil)
        await scope.session.close()
    }

    /// The hub asks GitHub for the newest release, so this needs an opt-in of
    /// its own.
    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_UPDATE_CHECK_E2E"] == "1"))
    func theHubAnswersAnUpdateCheck() async throws {
        let app = try app()
        await app.start()
        let scope = try #require(app.hub)
        await scope.updates.refresh(channel: "release")
        #expect(scope.updates.check?.channel == "release")
        #expect(!scope.updates.combinedUpdate)
        await scope.session.close()
    }

    @Test(.enabled(if: ProcessInfo.processInfo.environment["EVENER_DISPOSABLE_HUB"] == "1"))
    func theNativeEditorsRoundTripInstructionsAndLaunchDefaults() async throws {
        let app = try app()
        await app.start()
        let scope = try #require(app.hub)
        let settings = HostSettings(session: scope.session, host: LaunchHost.local)
        let doc = try await settings.call(.evenerSettingsAgentsDocGet, NoParams())
        let text = doc.content + "\nRun the focused unit tests.\n"
        _ = try await settings.saveInstructions(text, original: doc.content)
        #expect(try await settings.call(.evenerSettingsAgentsDocGet, NoParams()).content == text)
        _ = try await settings.saveInstructions(doc.content, original: text)
        let before = try await settings.launchLayer()["maxRounds"]
        try await settings.saveLaunchField("maxRounds", from: before, to: .int(37))
        #expect(try await settings.launchLayer()["maxRounds"] == .int(37))
        try await settings.saveLaunchField("maxRounds", from: .int(37), to: before)
        #expect(try await settings.launchLayer()["maxRounds"] == before)
        await scope.session.close()
    }

    @Test func theAppModelConnectsAndLoadsTheHubsEmptyBoard() async throws {
        let app = try app()
        await app.start()
        let hub = try #require(app.hub)

        try await settled("the app connects to the hub") { hub.reach == .connected }
        #expect(hub.session.initializeResult?.protocolVersion == WireProtocol.version)
        try await settled("the Board loads") { hub.board.loaded && hub.board.manifest != nil }
        #expect(hub.board.servesNavigation == true)
        // A hub nobody has used holds no sessions.
        #expect(hub.board.bands.needsYou.isEmpty)
        #expect(hub.board.bands.working.isEmpty)
        #expect(hub.board.bands.waiting.isEmpty)
        #expect(hub.board.bands.idle.isEmpty)
        #expect(hub.deck.cards.isEmpty)
        #expect(app.alert == nil)
    }

    @Test func aStayInTheBackgroundEndsWithTheBoardCurrentAgain() async throws {
        let app = try app()
        await app.start()
        let hub = try #require(app.hub)
        try await settled("the Board loads") { hub.reach == .connected && hub.board.loaded }
        let generation = hub.session.generation

        await app.sceneChanged(to: .background)
        #expect(hub.reach == .paused)
        await app.sceneChanged(to: .active)

        try await settled("the app reconnects") { hub.reach == .connected && hub.session.generation > generation }
        try await settled("the Board is current") { hub.board.loaded && !hub.board.retained }
    }

    @Test func aWrongTokenIsARefusedCredential() async throws {
        let origin = try #require(ProcessInfo.processInfo.environment["EVENER_LIVE_HUB_ORIGIN"])
        let hub = try SavedHub(
            name: "Disposable hub", credential: HubCredential(address: origin, token: "not-the-token"))
        let app = AppModel(
            dependencies: AppDependencies(
                credentials: InMemoryHubCredentialStore(hubs: [hub]),
                keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]),
                persistence: InMemoryPersistence(),
                http: URLSessionHubHTTPClient(),
                client: ClientInfo(name: "evener-ios-tests", version: "1")))
        await app.start()
        let scope = try #require(app.hub)

        try await settled("the hub refuses the credential") { scope.reach == .credentialRefused }
    }
}
