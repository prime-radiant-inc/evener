import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor @Suite struct TranscriptDisplayStoreTests {
    @Test func refreshingDefaultsPreservesAnUnreadableLocalEditUntilExplicitReplacement() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let storage = InMemoryPersistence()
        let key = "transcriptDisplay.\(hub.hub.id.uuidString.lowercased())"
        let sentinel = UUID()
        try storage.save(sentinel, forKey: key)
        let store = TranscriptDisplayStore(session: hub.session, settings: harness.app.settings, persistence: storage)
        store.start()
        try await settled("canonical default loads alongside unreadable edits") { store.online }
        store.setLocal(.full)
        #expect(store.unreadable && store.storageFailed && store.effective == .full)
        #expect(try storage.load(UUID.self, forKey: key) == sentinel)
        store.replaceUnreadableSettings()
        let restored = TranscriptDisplayStore(session: hub.session, settings: harness.app.settings, persistence: storage)
        #expect(!restored.unreadable && restored.effective == .full)
        store.close()
    }

    @Test func twoClientsKeepTheirOwnViewAndReviewCompetingHubEdits() async throws {
        let demo = DemoHub()
        let client = ClientInfo(name: "transcript-settings-test", version: "1")
        let harness = try AppHarness(saved: [.standard]) { hub, client in
            try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http)
        }
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        let phone = hub.transcriptDisplay
        let connection = try HubSession(hub: hub.hub, client: client, dial: demo.dialer, http: demo.http)
        let storage = InMemoryPersistence()
        let other = TranscriptDisplayStore(session: connection, settings: AppSettings(persistence: storage), persistence: storage)
        other.start()
        await connection.start()
        try await settled("both clients have confirmed defaults") { phone.online && other.online }
        #expect(phone.effective == .intent)
        #expect(phone.confirmed(.desktop).config == .tools)
        phone.setLocal(.full)
        phone.edit(.mobile, .activity)
        let restored = TranscriptDisplayStore(session: hub.session, settings: harness.app.settings, persistence: harness.persistence)
        #expect(restored.effective == .full && restored.draft(.mobile) == .activity)
        other.edit(.mobile, .chat)
        other.save(.mobile)
        try await settled("both clients have received the committed mobile default") {
            phone.confirmed(.mobile).config == .chat && other.confirmed(.mobile).config == .chat
        }
        #expect(phone.effective == .full && other.effective == .chat)
        #expect(phone.draft(.mobile) == .activity && phone.conflicted(.mobile))
        phone.save(.mobile)
        #expect(!phone.saving.contains(.mobile))
        phone.setLocal(nil)
        #expect(phone.effective == .chat)
        phone.save(.mobile, replacingConflict: true)
        try await settled("reviewed edit is confirmed on both clients") {
            phone.draft(.mobile) == nil && other.effective == .activity
        }
        #expect(phone.confirmed(.mobile).revision == 2)
        #expect(other.confirmed(.desktop).config == .tools)

        await harness.app.sceneChanged(to: .background)
        try await settled("the phone is disconnected") { !hub.session.isConnectionReady }
        phone.edit(.desktop, .full)
        phone.save(.desktop)
        #expect(phone.waitingToSave(.desktop))
        #expect(other.confirmed(.desktop).config == .tools)
        #expect(phone.draft(.desktop) == .full)
        await harness.app.sceneChanged(to: .active)
        try await settled("the phone's requested save reconciles after reconnect") {
            other.confirmed(.desktop).config == .full && phone.draft(.desktop) == nil
        }
        #expect(phone.effective == .activity)
        other.close()
        await connection.close()
    }

    @Test func aDelayedPatchReplyDoesNotRewindANewerRemoteChange() async throws {
        let harness = try BoardHarness(features: #"{"transcriptDisplaySettings":true}"#)
        let disk = InMemoryPersistence()
        let store = TranscriptDisplayStore(session: harness.session, settings: AppSettings(persistence: disk), persistence: disk)
        store.start()
        try await harness.connect()
        harness.reply(await harness.next(WireMethod.evenerSettingsTranscriptDisplayGet.name),
                      TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: .intent)))
        try await settled("initial defaults reached the writer") { store.online }
        store.edit(.mobile, .chat)
        store.save(.mobile)
        let request = try #require(await harness.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        #expect(try request.params(as: TranscriptDisplayDefaultsPatchParams.self).expectedRevision == 0)
        // What this phone saved is what it shows, before the hub confirms it.
        #expect(store.effective == .chat && store.confirmed(.mobile).config == .intent && store.draft(.mobile) == .chat)

        harness.notify(.evenerSettingsTranscriptDisplayChanged, .init(layout: .mobile, revision: 1, config: .chat))
        try await settled("the writer observed its commit before its reply") { store.draft(.mobile) == nil }
        #expect(store.effective == .chat && store.saving.contains(.mobile))
        harness.notify(.evenerSettingsTranscriptDisplayChanged, .init(layout: .mobile, revision: 2, config: .full))
        try await settled("another client's write reached the writer") { store.effective == .full }
        harness.reply(request, TranscriptDisplayPatchResponse(layout: .mobile, revision: 1, config: .chat))
        try await settled("the delayed patch reply finished") { store.saving.isEmpty }
        #expect(store.confirmed(.mobile) == .init(revision: 2, config: .full))
        #expect(store.draft(.mobile) == nil && !store.failed.contains(.mobile))
        store.close()
        await harness.close()
    }

    /// A store connected to a scripted hub whose defaults it has read: Intent
    /// on mobile, at revision 0.
    private func connectedStore() async throws -> (BoardHarness, TranscriptDisplayStore) {
        let harness = try BoardHarness(features: #"{"transcriptDisplaySettings":true}"#)
        let disk = InMemoryPersistence()
        let store = TranscriptDisplayStore(session: harness.session, settings: AppSettings(persistence: disk), persistence: disk)
        store.start()
        try await harness.connect()
        harness.reply(await harness.next(WireMethod.evenerSettingsTranscriptDisplayGet.name),
                      TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: .intent)))
        try await settled("the defaults are read") { store.online }
        return (harness, store)
    }

    @Test func aFailedSaveKeepsTheLevelAndItsChangeCountTogether() async throws {
        let harness = try BoardHarness(features: #"{"transcriptDisplaySettings":true}"#)
        let disk = RefusesTheDisplayRecord()
        let store = TranscriptDisplayStore(session: harness.session, settings: AppSettings(persistence: disk), persistence: disk)
        let before = store.effective
        try #require(before != .full)
        store.setLocal(.full)
        #expect(store.storageFailed)

        let relaunched = TranscriptDisplayStore(session: harness.session, settings: AppSettings(persistence: disk), persistence: disk)
        #expect(relaunched.effective == before)
        #expect(relaunched.phoneLevelChanges == 0)
        await harness.close()
    }

    @Test func aSaveTheHubRefusesStopsShowingOnThisPhone() async throws {
        let (harness, store) = try await connectedStore()
        store.edit(.mobile, .chat)
        store.save(.mobile)
        let request = try #require(await harness.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        #expect(store.effective == .chat)
        harness.fail(request)
        try await settled("the refusal lands") { store.failed.contains(.mobile) }
        #expect(store.effective == .intent)
        #expect(store.draft(.mobile) == .chat)
        store.close()
        await harness.close()
    }

    @Test func aSaveThatMeetsAnotherDevicesDefaultShowsTheHubs() async throws {
        let (harness, store) = try await connectedStore()
        store.edit(.mobile, .chat)
        store.save(.mobile)
        let request = try #require(await harness.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        #expect(store.effective == .chat)
        harness.fail(request, data: TranscriptDisplayConflictData(
            evenerErrorInfo: .conflict, layout: .mobile, current: .init(revision: 3, config: .full)))
        try await settled("the conflict lands") { store.conflicted(.mobile) }
        #expect(store.effective == .full)
        #expect(store.draft(.mobile) == .chat)
        store.close()
        await harness.close()
    }

    @Test func aSaveMadeOfflineShowsUntilTheHubConfirmsIt() async throws {
        let (harness, store) = try await connectedStore()
        await harness.drop()
        store.edit(.mobile, .chat)
        store.save(.mobile)
        #expect(store.waitingToSave(.mobile))
        #expect(store.effective == .chat)

        try await harness.connect()
        harness.reply(await harness.next(WireMethod.evenerSettingsTranscriptDisplayGet.name),
                      TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: .intent)))
        let request = try #require(await harness.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        #expect(store.effective == .chat)
        harness.reply(request, TranscriptDisplayPatchResponse(layout: .mobile, revision: 1, config: .chat))
        try await settled("the hub confirms the save") { store.draft(.mobile) == nil && store.saving.isEmpty }
        #expect(store.effective == .chat)
        #expect(store.confirmed(.mobile).config == .chat)
        store.close()
        await harness.close()
    }
}

/// Persistence that refuses every save of a hub's transcript display
/// settings record and keeps every other record.
private final class RefusesTheDisplayRecord: Persistence {
    struct Refused: Error {}
    private let inner = InMemoryPersistence()

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        try inner.load(type, forKey: key)
    }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        if key.hasPrefix("transcriptDisplay."), !key.dropFirst("transcriptDisplay.".count).contains(".") {
            throw Refused()
        }
        try inner.save(value, forKey: key)
    }

    func remove(forKey key: String) throws {
        try inner.remove(forKey: key)
    }
}
