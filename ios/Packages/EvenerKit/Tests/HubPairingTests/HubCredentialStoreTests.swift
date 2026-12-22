import Foundation
import Security
import Synchronization
import Testing
@testable import HubPairing

private func credential(_ origin: String = "https://hub.example", token: String = "s3cret") -> HubCredential {
    try! HubCredential(address: origin, token: token)
}

/// The behavior every HubCredentialStore shares, run against each one.
private func exerciseStore(_ store: some HubCredentialStore) async throws {
    #expect(try await store.hubs().isEmpty)

    let first = try SavedHub(name: "  studio  ", credential: credential())
    let second = try SavedHub(name: "Laptop", credential: credential("http://100.64.1.2:9180", token: ""))
    try await store.save(first)
    try await store.save(second)
    #expect(first.name == "studio")
    // Listed by name, ignoring case.
    #expect(try await store.hubs() == [second, first])

    // Saving the same id replaces that hub.
    let rotated = try SavedHub(id: first.id, name: first.name, credential: credential(token: "rotated"))
    try await store.save(rotated)
    #expect(try await store.hubs() == [second, rotated])

    let renamed = try await store.rename(second.id, to: " Zed ")
    #expect(renamed.name == "Zed")
    #expect(renamed.token == second.token && renamed.origin == second.origin)
    #expect(try await store.hubs() == [rotated, renamed])

    await #expect(throws: HubCredentialStoreError.invalidName) { try await store.rename(second.id, to: " \n") }
    #expect(try await store.hubs() == [rotated, renamed])
    await #expect(throws: HubCredentialStoreError.notFound) { try await store.rename(UUID(), to: "Ghost") }

    try await store.remove(first.id)
    #expect(try await store.hubs() == [renamed])
    // Removing what is not there is not an error.
    try await store.remove(first.id)
    #expect(try await store.hubs() == [renamed])

    // Two hubs may share a name; each keeps its own item.
    let twin = try SavedHub(name: "Zed", credential: credential("https://twin.example"))
    try await store.save(twin)
    #expect(Set(try await store.hubs().map(\.id)) == [renamed.id, twin.id])
}

@Suite struct SavedHubTests {
    @Test func needsAName() {
        #expect(throws: HubCredentialStoreError.invalidName) { try SavedHub(name: " \t", credential: credential()) }
    }

    @Test func neverPrintsTheToken() throws {
        let hub = try SavedHub(name: "Studio", credential: credential(token: "s3cret-token"))
        var dumped = ""
        dump(hub, to: &dumped)
        for printed in [String(describing: hub), String(reflecting: hub), dumped] {
            #expect(!printed.contains("s3cret-token"))
        }
    }
}

@Suite struct InMemoryHubCredentialStoreTests {
    @Test func listsSavesRenamesAndRemoves() async throws {
        try await exerciseStore(InMemoryHubCredentialStore())
    }

    @Test func startsWithHubsForPreviews() async throws {
        let hub = try SavedHub(name: "Studio", credential: credential())
        let other = try SavedHub(name: "Annex", credential: credential())
        #expect(await InMemoryHubCredentialStore(hubs: [hub, other]).hubs() == [other, hub])
    }
}

@Suite struct KeychainHubCredentialStoreTests {
    private let service = "com.primeradiant.evener.hub"

    @Test func listsSavesRenamesAndRemoves() async throws {
        try await exerciseStore(KeychainHubCredentialStore(keychain: SimulatedKeychain()))
    }

    @Test func eachHubIsItsOwnDeviceOnlyItem() throws {
        let hub = try SavedHub(name: "Studio", credential: credential())
        let queries = KeychainHubQueries(service: service)
        let add = queries.add(hub, data: Data("item".utf8))
        #expect(add[kSecClass as String] as? String == kSecClassGenericPassword as String)
        #expect(add[kSecAttrService as String] as? String == service)
        #expect(add[kSecAttrAccount as String] as? String == hub.id.uuidString)
        #expect(add[kSecAttrAccessible as String] as? String == kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly as String)
        #expect(add[kSecAttrSynchronizable as String] as? Bool == false)
        #expect(add[kSecUseDataProtectionKeychain as String] as? Bool == true)
        #expect(add[kSecValueData as String] as? Data == Data("item".utf8))
    }

    @Test func everyQueryNamesOnlyThisAppsUnsyncedHubItems() throws {
        let queries = KeychainHubQueries(service: service)
        let id = UUID()
        for query in [queries.list, queries.item(id), queries.read(id)] {
            #expect(query[kSecClass as String] as? String == kSecClassGenericPassword as String)
            #expect(query[kSecAttrService as String] as? String == service)
            #expect(query[kSecAttrSynchronizable as String] as? Bool == false)
            #expect(query[kSecUseDataProtectionKeychain as String] as? Bool == true)
        }
        #expect(queries.list[kSecMatchLimit as String] as? String == kSecMatchLimitAll as String)
        #expect(queries.list[kSecReturnData as String] as? Bool == true)
        #expect(queries.list[kSecReturnAttributes as String] as? Bool == true)
        #expect(queries.list[kSecAttrAccount as String] == nil)
        #expect(queries.item(id)[kSecAttrAccount as String] as? String == id.uuidString)
        #expect(queries.item(id)[kSecReturnData as String] == nil)
        #expect(queries.read(id)[kSecAttrAccount as String] as? String == id.uuidString)
        #expect(queries.read(id)[kSecMatchLimit as String] as? String == kSecMatchLimitOne as String)
        #expect(queries.read(id)[kSecReturnData as String] as? Bool == true)
        // An update changes only the item's data, never where it lives or
        // who may read it.
        let update = queries.update(Data("x".utf8))
        #expect(update.count == 1)
        #expect(update[kSecValueData as String] as? Data == Data("x".utf8))
    }

    @Test func encodesAHubAsAnItem() throws {
        let hub = try SavedHub(name: "Studio", credential: credential("https://[fd7a:115c:a1e0::1]:9180", token: "s3cret"))
        let data = try SavedHubItem.encode(hub)
        let fields = try #require(try JSONSerialization.jsonObject(with: data) as? NSDictionary)
        #expect(fields == ["id": hub.id.uuidString, "name": "Studio", "origin": "https://[fd7a:115c:a1e0::1]:9180",
                           "token": "s3cret", "namedByPerson": true])
        #expect(SavedHubItem.decode(data, account: hub.id.uuidString) == hub)
    }

    // An item that does not say who named it: any name but the host was typed.
    @Test(arguments: [("hub.example", false), ("Studio", true)])
    func infersWhoNamedAHub(_ name: String, _ typed: Bool) throws {
        let id = UUID()
        let data = Data(#"{"id":"\#(id.uuidString)","name":"\#(name)","origin":"https://hub.example","token":"t"}"#.utf8)
        #expect(try #require(SavedHubItem.decode(data, account: id.uuidString)).namedByPerson == typed)
    }

    @Test func refusesAnItemThatDoesNotDescribeItsHub() throws {
        let hub = try SavedHub(name: "Studio", credential: credential())
        let data = try SavedHubItem.encode(hub)
        #expect(SavedHubItem.decode(data, account: UUID().uuidString) == nil)
        for broken in [
            Data("not json".utf8),
            Data(#"{"id":"\#(hub.id.uuidString)","name":"Studio","origin":"https://hub.example/path","token":"t"}"#.utf8),
            Data(#"{"id":"\#(hub.id.uuidString)","name":" ","origin":"https://hub.example","token":"t"}"#.utf8),
            Data(#"{"id":"\#(hub.id.uuidString)","name":"Studio","origin":"https://hub.example"}"#.utf8),
            Data(#"{"id":"not-a-uuid","name":"Studio","origin":"https://hub.example","token":"t"}"#.utf8),
        ] {
            #expect(SavedHubItem.decode(broken, account: hub.id.uuidString) == nil)
        }
    }

    @Test func leavesOutAnUnreadableItemAndKeepsTheRest() async throws {
        let keychain = SimulatedKeychain()
        let store = KeychainHubCredentialStore(keychain: keychain)
        let hub = try SavedHub(name: "Studio", credential: credential())
        try await store.save(hub)
        keychain.insertRaw(account: UUID().uuidString, data: Data("corrupt".utf8))
        #expect(try await store.hubs() == [hub])
    }

    @Test func reportsAKeychainFailure() async throws {
        let keychain = SimulatedKeychain()
        keychain.failNext(errSecInteractionNotAllowed)
        await #expect(throws: HubCredentialStoreError.keychain(errSecInteractionNotAllowed)) {
            try await KeychainHubCredentialStore(keychain: keychain).hubs()
        }
    }
}

/// Generic-password items keyed by account, with the Security framework's
/// status codes for a missing, duplicate or listed item.
private final class SimulatedKeychain: KeychainOperations {
    private struct State {
        var items: [String: Data] = [:]
        var failure: OSStatus?
    }

    private let state = Mutex(State())

    func insertRaw(account: String, data: Data) {
        state.withLock { $0.items[account] = data }
    }

    func failNext(_ status: OSStatus) {
        state.withLock { $0.failure = status }
    }

    private func takeFailure() -> OSStatus? {
        state.withLock { state in
            defer { state.failure = nil }
            return state.failure
        }
    }

    func add(_ query: [String: Any]) -> OSStatus {
        if let failure = takeFailure() { return failure }
        let account = query[kSecAttrAccount as String] as! String
        let data = query[kSecValueData as String] as! Data
        return state.withLock { state in
            if state.items[account] != nil { return errSecDuplicateItem }
            state.items[account] = data
            return errSecSuccess
        }
    }

    func update(_ query: [String: Any], _ attributes: [String: Any]) -> OSStatus {
        if let failure = takeFailure() { return failure }
        let account = query[kSecAttrAccount as String] as! String
        return state.withLock { state in
            guard state.items[account] != nil else { return errSecItemNotFound }
            state.items[account] = (attributes[kSecValueData as String] as! Data)
            return errSecSuccess
        }
    }

    /// Returns what SecItemCopyMatching does: a dictionary per item when
    /// attributes are asked for, the bare data when only data is, and an
    /// array of those under kSecMatchLimitAll.
    func copyMatching(_ query: [String: Any]) -> (OSStatus, Any?) {
        if let failure = takeFailure() { return (failure, nil) }
        let returnsAttributes = query[kSecReturnAttributes as String] as? Bool == true
        let returnsData = query[kSecReturnData as String] as? Bool == true
        let all = (query[kSecMatchLimit as String] as? String) == (kSecMatchLimitAll as String)
        return state.withLock { state in
            func result(_ account: String, _ data: Data) -> Any {
                guard returnsAttributes else { return data }
                var item: [String: Any] = [kSecAttrAccount as String: account]
                if returnsData { item[kSecValueData as String] = data }
                return item
            }
            let matches = state.items.filter { account, _ in
                (query[kSecAttrAccount as String] as? String).map { $0 == account } ?? true
            }
            guard let first = matches.first else { return (errSecItemNotFound, nil) }
            precondition(returnsAttributes || returnsData, "the store always asks for a result")
            return (errSecSuccess, all ? matches.map { result($0.key, $0.value) } : result(first.key, first.value))
        }
    }

    func delete(_ query: [String: Any]) -> OSStatus {
        if let failure = takeFailure() { return failure }
        let account = query[kSecAttrAccount as String] as! String
        return state.withLock { $0.items.removeValue(forKey: account) == nil ? errSecItemNotFound : errSecSuccess }
    }
}
