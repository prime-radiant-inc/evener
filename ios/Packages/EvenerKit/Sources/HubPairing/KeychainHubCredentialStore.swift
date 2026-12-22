import Foundation
import Security

/// Saved hubs in the Keychain: one generic-password item per hub, readable
/// after the device's first unlock, kept on this device only and never synced
/// to iCloud Keychain. Operations run one at a time.
public actor KeychainHubCredentialStore: HubCredentialStore {
    /// The Keychain service every hub item is filed under.
    public static let service = "com.primeradiant.evener.hub"

    private let keychain: any KeychainOperations
    private let queries = KeychainHubQueries(service: KeychainHubCredentialStore.service)

    public init() {
        self.init(keychain: SystemKeychain())
    }

    init(keychain: any KeychainOperations) {
        self.keychain = keychain
    }

    public func hubs() throws(HubCredentialStoreError) -> [SavedHub] {
        let (status, result) = keychain.copyMatching(queries.list)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess else { throw .keychain(status) }
        let items = result as? [[String: Any]] ?? []
        return SavedHub.listed(items.compactMap { item in
            guard let account = item[kSecAttrAccount as String] as? String,
                  let data = item[kSecValueData as String] as? Data
            else { return nil }
            return SavedHubItem.decode(data, account: account)
        })
    }

    public func save(_ hub: SavedHub) throws(HubCredentialStoreError) {
        let data = try SavedHubItem.encode(hub)
        let status = keychain.update(queries.item(hub.id), queries.update(data))
        if status == errSecItemNotFound {
            try check(keychain.add(queries.add(hub, data: data)))
        } else {
            try check(status)
        }
    }

    public func rename(_ id: UUID, to name: String) throws(HubCredentialStoreError) -> SavedHub {
        let (status, result) = keychain.copyMatching(queries.read(id))
        if status == errSecItemNotFound { throw .notFound }
        try check(status)
        // Asked for data alone, SecItemCopyMatching returns the data itself.
        guard let data = result as? Data, let current = SavedHubItem.decode(data, account: id.uuidString)
        else { throw .notFound }
        let renamed = try SavedHub(id: id, name: name, credential: current.credential)
        try check(keychain.update(queries.item(id), queries.update(try SavedHubItem.encode(renamed))))
        return renamed
    }

    public func remove(_ id: UUID) throws(HubCredentialStoreError) {
        let status = keychain.delete(queries.item(id))
        if status == errSecItemNotFound { return }
        try check(status)
    }

    private func check(_ status: OSStatus) throws(HubCredentialStoreError) {
        guard status == errSecSuccess else { throw .keychain(status) }
    }
}

/// The Keychain dictionaries for hub items, built apart from the Keychain so
/// they can be checked where no data protection Keychain exists.
struct KeychainHubQueries {
    let service: String

    /// Every query names generic-password items of this service in the data
    /// protection Keychain that are not synchronizable.
    private var base: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
    }

    var list: [String: Any] {
        base.merging([
            kSecMatchLimit as String: kSecMatchLimitAll,
            kSecReturnAttributes as String: true,
            kSecReturnData as String: true,
        ]) { $1 }
    }

    /// One hub's item, to update or delete.
    func item(_ id: UUID) -> [String: Any] {
        base.merging([kSecAttrAccount as String: id.uuidString]) { $1 }
    }

    /// One hub's item with its data.
    func read(_ id: UUID) -> [String: Any] {
        item(id).merging([
            kSecMatchLimit as String: kSecMatchLimitOne,
            kSecReturnData as String: true,
        ]) { $1 }
    }

    /// A new item: readable after first unlock, on this device only.
    func add(_ hub: SavedHub, data: Data) -> [String: Any] {
        item(hub.id).merging([
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
            kSecValueData as String: data,
        ]) { $1 }
    }

    /// The change an update makes: the item's data, nothing else.
    func update(_ data: Data) -> [String: Any] {
        [kSecValueData as String: data]
    }
}

/// A hub item's data: JSON with the hub's id, name, origin, token and who
/// named it.
enum SavedHubItem {
    private struct Fields: Codable {
        let id: String
        let name: String
        let origin: String
        let token: String
        let namedByPerson: Bool?
    }

    static func encode(_ hub: SavedHub) throws(HubCredentialStoreError) -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = .sortedKeys
        do {
            return try encoder.encode(Fields(
                id: hub.id.uuidString, name: hub.name, origin: hub.origin.serialized, token: hub.token,
                namedByPerson: hub.namedByPerson))
        } catch {
            preconditionFailure("strings and a boolean always encode")
        }
    }

    /// The hub an item describes, or nil when it is not one this store wrote
    /// for the account it is filed under.
    static func decode(_ data: Data, account: String) -> SavedHub? {
        guard let fields = try? JSONDecoder().decode(Fields.self, from: data),
              fields.id == account, let id = UUID(uuidString: fields.id),
              let origin = try? HubOrigin(fields.origin),
              let hub = try? SavedHub(
                  id: id, name: fields.name, credential: HubCredential(origin: origin, token: fields.token),
                  // An item that does not say was named by the person unless it goes by its host.
                  namedByPerson: fields.namedByPerson ?? (fields.name != origin.host))
        else { return nil }
        return hub
    }
}

/// The four Keychain calls the store makes, so its logic can run where the
/// data protection Keychain cannot: unsigned tests on macOS.
protocol KeychainOperations: Sendable {
    func add(_ query: [String: Any]) -> OSStatus
    func update(_ query: [String: Any], _ attributes: [String: Any]) -> OSStatus
    func copyMatching(_ query: [String: Any]) -> (OSStatus, Any?)
    func delete(_ query: [String: Any]) -> OSStatus
}

struct SystemKeychain: KeychainOperations {
    func add(_ query: [String: Any]) -> OSStatus {
        SecItemAdd(query as CFDictionary, nil)
    }

    func update(_ query: [String: Any], _ attributes: [String: Any]) -> OSStatus {
        SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
    }

    func copyMatching(_ query: [String: Any]) -> (OSStatus, Any?) {
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        return (status, result)
    }

    func delete(_ query: [String: Any]) -> OSStatus {
        SecItemDelete(query as CFDictionary)
    }
}
