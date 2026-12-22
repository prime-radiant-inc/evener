import Foundation
import HubPairing
import Security
import Testing
@testable import EvenerCore

private func credential(_ origin: String, token: String = "token") -> HubCredential {
    try! HubCredential(address: origin, token: token)
}

private func saved(_ name: String, _ origin: String, token: String = "token") -> SavedHub {
    try! SavedHub(name: name, credential: credential(origin, token: token))
}

/// An installed app between launches: what is in the Keychain, and what the
/// app keeps beside it.
private struct Device {
    let credentials: FailingCredentialStore
    let settings = InMemoryKeyValueStore()

    /// A device whose Keychain already holds `leftovers` and where the app
    /// has never run, as after the app was deleted and installed again.
    init(leftovers: [SavedHub] = []) {
        credentials = FailingCredentialStore(hubs: leftovers)
    }

    /// The store one launch of the app builds.
    @MainActor func launch() -> HubsStore {
        HubsStore(credentials: credentials, settings: settings)
    }

    /// A device where the app has run before and saved `hubs`.
    @MainActor static func used(saving hubs: [SavedHub] = []) async throws -> Device {
        let device = Device()
        await device.launch().load()
        for hub in hubs { try await device.credentials.save(hub) }
        return device
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HubsStoreTests {
    // MARK: Launch

    @Test func theFirstLaunchAfterAnInstallForgetsLeftoverHubs() async throws {
        let device = Device(leftovers: [saved("Studio", "https://studio.example"), saved("Laptop", "http://100.64.1.2:9180")])
        let store = device.launch()
        #expect(store.phase == .loading)

        await store.load()

        #expect(store.phase == .ready)
        #expect(store.hubs.isEmpty)
        #expect(store.activeHub == nil)
        #expect(try await device.credentials.hubs().isEmpty)
    }

    @Test func laterLaunchesKeepSavedHubs() async throws {
        let device = Device()
        let first = device.launch()
        await first.load()
        let added = try await first.add(credential("https://studio.example"))

        let second = device.launch()
        await second.load()

        #expect(second.phase == .ready)
        #expect(second.hubs == [added.hub])
        #expect(second.activeHub == added.hub)
    }

    @Test func listsHubsInTheCredentialStoresOrder() async throws {
        let device = try await Device.used(saving: [saved("studio", "https://studio.example"), saved("Laptop", "https://laptop.example")])
        let store = device.launch()
        await store.load()
        #expect(store.hubs == (try await device.credentials.hubs()))
        #expect(store.hubs.map(\.name) == ["Laptop", "studio"])
    }

    @Test func aLaunchRestoresTheActiveHub() async throws {
        let studio = saved("Studio", "https://studio.example")
        let laptop = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [studio, laptop])
        let first = device.launch()
        await first.load()
        first.activate(studio.id)

        let second = device.launch()
        await second.load()
        #expect(second.activeHub == studio)
    }

    @Test func aLaunchActivatesAnotherHubWhenTheActiveOneIsGone() async throws {
        let studio = saved("Studio", "https://studio.example")
        let laptop = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [studio, laptop])
        let first = device.launch()
        await first.load()
        first.activate(studio.id)
        try await device.credentials.remove(studio.id)

        let second = device.launch()
        await second.load()
        #expect(second.activeHub == laptop)
    }

    @Test func withNoHubsNoneIsActive() async throws {
        let store = try await Device.used().launch()
        await store.load()
        #expect(store.phase == .ready)
        #expect(store.hubs.isEmpty)
        #expect(store.activeHub == nil)
    }

    // MARK: Adding

    @Test func addingAHubSavesItUnderItsHostAndActivatesIt() async throws {
        let device = try await Device.used(saving: [saved("Studio", "https://studio.example")])
        let store = device.launch()
        await store.load()

        let added = try await store.add(credential("http://100.64.1.2:9180", token: "s3cret"))

        #expect(!added.alreadySaved)
        #expect(added.hub.name == "100.64.1.2")
        #expect(added.hub.credential == credential("http://100.64.1.2:9180", token: "s3cret"))
        #expect(store.hubs.count == 2)
        #expect(store.activeHub == added.hub)
        #expect(try await device.credentials.hubs().contains(added.hub))
    }

    @Test func addingASavedHubSwitchesToItWithoutSavingItAgain() async throws {
        let studio = saved("Studio", "https://studio.example")
        let laptop = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [studio, laptop])
        let store = device.launch()
        await store.load()
        store.activate(laptop.id)
        let savesBefore = await device.credentials.saves

        // The same hub, written the way a person might type it.
        let added = try await store.add(credential("HTTPS://Studio.Example:443/"))

        #expect(added.alreadySaved)
        #expect(added.hub == studio)
        #expect(store.hubs == [laptop, studio])
        #expect(store.activeHub == studio)
        #expect(await device.credentials.saves == savesBefore)
    }

    @Test func addingASavedHubWithANewTokenReplacesItsCredential() async throws {
        let studio = saved("My studio", "https://studio.example", token: "old")
        let device = try await Device.used(saving: [studio])
        let store = device.launch()
        await store.load()

        let added = try await store.add(credential("https://studio.example", token: "rotated"))

        #expect(added.alreadySaved)
        #expect(added.hub.id == studio.id)
        #expect(added.hub.name == "My studio")
        #expect(added.hub.token == "rotated")
        #expect(store.hubs == [added.hub])
        #expect(try await device.credentials.hubs() == [added.hub])
    }

    @Test func addingOneHubTwiceAtOnceSavesItOnce() async throws {
        let store = try await Device.used().launch()
        await store.load()

        async let first = store.add(credential("https://studio.example"))
        async let second = store.add(credential("https://studio.example"))
        let added = try await [first, second]

        #expect(store.hubs.count == 1)
        #expect(added.filter(\.alreadySaved).count == 1)
        #expect(added[0].hub == added[1].hub)
    }

    @Test func aHubAddedBeforeLoadingSurvivesTheFirstLaunch() async throws {
        let device = Device(leftovers: [saved("Leftover", "https://old.example")])
        let store = device.launch()

        let added = try await store.add(credential("https://studio.example"))

        #expect(store.phase == .ready)
        #expect(store.hubs == [added.hub])
        #expect(try await device.credentials.hubs() == [added.hub])
    }

    // MARK: The hub's own name

    @Test func aNameTheHubSendsIsSavedUntilItSendsNone() async throws {
        let device = try await Device.used()
        let store = device.launch()
        await store.load()
        let added = try await store.add(credential("https://studio.example"))

        try await store.adoptName("  Attic\u{7}\n ", for: added.hub.id)
        #expect(store.activeHub?.name == "Attic")
        #expect(try await device.credentials.hubs().map(\.name) == ["Attic"])

        try await store.adoptName("Cellar", for: added.hub.id)
        #expect(store.activeHub?.name == "Cellar")

        try await store.adoptName("", for: added.hub.id)
        #expect(store.activeHub?.name == "studio.example")

        // A name with nothing to see in it is no name either.
        try await store.adoptName("Cellar", for: added.hub.id)
        try await store.adoptName("\u{FEFF}", for: added.hub.id)
        #expect(store.activeHub?.name == "studio.example")
    }

    @Test func onlyARenameThatChangesTheNameOutlastsTheHubs() async throws {
        let store = try await Device.used().launch()
        await store.load()
        let added = try await store.add(credential("https://studio.example"))
        try await store.adoptName("Attic", for: added.hub.id)
        // The hub as a Rename alert showed it, before the next name arrived.
        let shown = try #require(store.activeHub)
        try await store.adoptName("Cellar", for: added.hub.id)

        try await store.rename(shown, to: " Attic ")
        #expect(store.activeHub?.name == "Cellar")
        try await store.adoptName("Den", for: added.hub.id)
        #expect(store.activeHub?.name == "Den")

        try await store.rename(shown, to: "Studio")
        try await store.adoptName("Attic", for: added.hub.id)
        #expect(store.activeHub?.name == "Studio")
    }

    @Test func aLongNameFromTheHubIsCut() async throws {
        let store = try await Device.used().launch()
        await store.load()
        let added = try await store.add(credential("https://studio.example"))

        try await store.adoptName(String(repeating: "a", count: 500), for: added.hub.id)

        #expect(store.activeHub?.name.count == 64)
    }

    @Test func aNameThePersonTypedOutlastsTheHubs() async throws {
        let device = try await Device.used()
        let store = device.launch()
        await store.load()
        let added = try await store.add(credential("https://studio.example"))
        try await store.rename(added.hub, to: "Studio")

        try await store.adoptName("Attic", for: added.hub.id)
        _ = try await store.add(credential("https://studio.example", token: "rotated"))
        try await store.adoptName("Attic", for: added.hub.id)

        #expect(store.activeHub?.name == "Studio")
    }

    @Test func onlyHubsThatShareANameAreToldApartByAddress() async throws {
        let store = try await Device.used().launch()
        await store.load()
        let first = try await store.add(credential("https://one.example"))
        let second = try await store.add(credential("https://two.example"))
        let third = try await store.add(credential("https://three.example"))

        try await store.adoptName("Attic", for: first.hub.id)
        try await store.adoptName("Attic", for: second.hub.id)

        let told = store.hubs.reduce(into: [UUID: String]()) { $0[$1.id] = store.addressToTellApart($1) }
        #expect(told == [first.hub.id: first.hub.origin.serialized, second.hub.id: second.hub.origin.serialized])
        #expect(told[third.hub.id] == nil)
    }

    // MARK: Renaming

    @Test func renamingAHubKeepsItsCredentialAndItsPlaceAsActive() async throws {
        let studio = saved("Studio", "https://studio.example", token: "s3cret")
        let device = try await Device.used(saving: [studio, saved("Laptop", "https://laptop.example")])
        let store = device.launch()
        await store.load()
        store.activate(studio.id)

        try await store.rename(studio, to: "  Attic  ")

        let renamed = try #require(store.hubs.first { $0.id == studio.id })
        #expect(renamed.name == "Attic")
        #expect(renamed.credential == studio.credential)
        #expect(store.activeHub == renamed)
        // The list is sorted by name again.
        #expect(store.hubs.map(\.name) == ["Attic", "Laptop"])
    }

    @Test func anEmptyNameIsRefusedAndChangesNothing() async throws {
        let studio = saved("Studio", "https://studio.example")
        let store = try await Device.used(saving: [studio]).launch()
        await store.load()

        await #expect(throws: HubCredentialStoreError.invalidName) { try await store.rename(studio, to: "  ") }
        #expect(store.hubs == [studio])
    }

    // MARK: Removing

    @Test func removingAnotherHubLeavesTheActiveOne() async throws {
        let studio = saved("Studio", "https://studio.example")
        let laptop = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [studio, laptop])
        let store = device.launch()
        await store.load()
        store.activate(studio.id)

        try await store.remove(laptop.id)

        #expect(store.hubs == [studio])
        #expect(store.activeHub == studio)
        #expect(try await device.credentials.hubs() == [studio])
    }

    @Test func removingTheActiveHubActivatesAnother() async throws {
        let studio = saved("Studio", "https://studio.example")
        let laptop = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [studio, laptop])
        let store = device.launch()
        await store.load()
        store.activate(studio.id)

        try await store.remove(studio.id)
        #expect(store.activeHub == laptop)

        // The choice outlasts the launch.
        let next = device.launch()
        await next.load()
        #expect(next.activeHub == laptop)
    }

    @Test func removingTheLastHubLeavesNoneActive() async throws {
        let studio = saved("Studio", "https://studio.example")
        let device = try await Device.used(saving: [studio])
        let store = device.launch()
        await store.load()

        try await store.remove(studio.id)

        #expect(store.hubs.isEmpty)
        #expect(store.activeHub == nil)
        let next = device.launch()
        await next.load()
        #expect(next.activeHub == nil)
    }

    // MARK: Switching

    @Test func activatingAHubThatIsNotSavedChangesNothing() async throws {
        let studio = saved("Studio", "https://studio.example")
        let store = try await Device.used(saving: [studio]).launch()
        await store.load()

        store.activate(UUID())

        #expect(store.activeHub == studio)
    }

    // MARK: A Keychain that cannot be read

    @Test func anUnreadableKeychainIsReportedAndReadAgainOnTheNextLoad() async throws {
        let studio = saved("Studio", "https://studio.example")
        let device = try await Device.used(saving: [studio])
        await device.credentials.fail(with: .keychain(errSecInteractionNotAllowed))
        let store = device.launch()

        await store.load()
        #expect(store.phase == .unavailable(.keychain(errSecInteractionNotAllowed)))
        #expect(store.hubs.isEmpty)
        await #expect(throws: HubCredentialStoreError.keychain(errSecInteractionNotAllowed)) {
            try await store.add(credential("https://laptop.example"))
        }

        await device.credentials.fail(with: nil)
        await store.load()
        #expect(store.phase == .ready)
        #expect(store.hubs == [studio])
        #expect(store.activeHub == studio)
    }

    @Test func aFirstLaunchThatCannotForgetLeftoversTriesAgain() async throws {
        let device = Device(leftovers: [saved("Leftover", "https://old.example")])
        await device.credentials.fail(with: .keychain(errSecInteractionNotAllowed))
        let store = device.launch()
        await store.load()
        #expect(store.phase == .unavailable(.keychain(errSecInteractionNotAllowed)))

        await device.credentials.fail(with: nil)
        await store.load()

        #expect(store.phase == .ready)
        #expect(store.hubs.isEmpty)
        #expect(try await device.credentials.hubs().isEmpty)
    }

    @Test func aChangeTheKeychainRefusesLeavesTheHubsAsTheyWere() async throws {
        let studio = saved("Studio", "https://studio.example")
        let device = try await Device.used(saving: [studio])
        let store = device.launch()
        await store.load()
        await device.credentials.fail(with: .keychain(errSecInteractionNotAllowed))

        await #expect(throws: HubRemovalError.credential(.keychain(errSecInteractionNotAllowed))) {
            try await store.remove(studio.id)
        }

        #expect(store.phase == .ready)
        #expect(store.hubs == [studio])
        #expect(store.activeHub == studio)
    }

    @Test func unreadableSubmittedWorkKeepsTheCredentialAndOriginalBytes() async throws {
        let hub = saved("Studio", "https://studio.example")
        let device = try await Device.used(saving: [hub])
        let persistence = InMemoryPersistence()
        let store = HubsStore(credentials: device.credentials, settings: device.settings, persistence: persistence)
        await store.load()
        let key = MutationOutboxStore.key(for: hub.id)
        let original = Data([4, 5, 6])
        try persistence.save(original, forKey: key)

        #expect(throws: SavedWorkReadIssue.cannotDecode) { try store.removalWork(for: hub.id) }
        await #expect(throws: HubRemovalError.unreadableQueue(.cannotDecode)) { try await store.remove(hub.id) }
        #expect(try await device.credentials.hubs() == [hub])
        #expect(try persistence.load(Data.self, forKey: key) == original)
    }

    @Test func aFailedLocalDiscardKeepsThePairingAndItsRecoverableSubmission() async throws {
        let hub = saved("Studio", "https://studio.example")
        let active = saved("Laptop", "https://laptop.example")
        let device = try await Device.used(saving: [hub, active])
        let persistence = FailingPersistence()
        let store = HubsStore(credentials: device.credentials, settings: device.settings, persistence: persistence)
        await store.load()
        let queue = MutationOutboxStore(persistence: persistence, key: MutationOutboxStore.key(for: hub.id), now: Date.init)
        let record = try queue.enqueue(textIntent("kept"))
        try queue.transferToRecovery(record.clientMutationId, kind: .rejected)
        let confirmed = try store.removalWork(for: hub.id)
        #expect(confirmed.count == 1)
        #expect(!confirmed.deliveryUncertain)
        store.activate(active.id)
        let other = MutationOutboxStore(persistence: persistence, key: MutationOutboxStore.key(for: active.id), now: Date.init)
        _ = try other.enqueue(textIntent("other pairing"))
        let otherWork = try store.removalWork(for: active.id)
        persistence.failing = true

        await #expect(throws: HubRemovalError.couldNotDiscard) { try await store.remove(hub.id, discarding: confirmed) }
        #expect(try await device.credentials.hubs().contains(hub))
        #expect(try store.removalWork(for: hub.id) == confirmed)
        #expect(store.acceptsOutboxWrites(for: hub.id))
        persistence.failing = false
        try await store.remove(hub.id, discarding: confirmed)
        #expect(store.activeHub == active)
        #expect(try store.removalWork(for: active.id) == otherWork)
    }
}
