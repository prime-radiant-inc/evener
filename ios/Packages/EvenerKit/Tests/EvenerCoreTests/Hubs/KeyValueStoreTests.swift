import Foundation
import Testing
@testable import EvenerCore

/// The behavior every KeyValueStore shares, run against each one.
private func exerciseStore(_ store: some KeyValueStore) {
    #expect(store.string(forKey: "active") == nil)

    store.set("one", forKey: "active")
    store.set("yes", forKey: "installed")
    #expect(store.string(forKey: "active") == "one")
    #expect(store.string(forKey: "installed") == "yes")

    store.set("two", forKey: "active")
    #expect(store.string(forKey: "active") == "two")

    // Storing nothing removes the key and leaves the others.
    store.set(nil, forKey: "active")
    #expect(store.string(forKey: "active") == nil)
    #expect(store.string(forKey: "installed") == "yes")
}

@Suite struct KeyValueStoreTests {
    @Test func keepsValuesInMemory() {
        exerciseStore(InMemoryKeyValueStore())
    }

    @Test func startsWithTheValuesItIsGiven() {
        #expect(InMemoryKeyValueStore(["active": "one"]).string(forKey: "active") == "one")
    }

    @Test func keepsValuesInUserDefaults() throws {
        // A suite of its own, so the test neither reads nor leaves anything
        // in this machine's real defaults.
        let suite = "evener.tests.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }

        exerciseStore(UserDefaultsKeyValueStore(defaults))
        // A second store over the same defaults reads what the first wrote.
        #expect(UserDefaultsKeyValueStore(defaults).string(forKey: "installed") == "yes")
    }
}
