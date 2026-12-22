import Foundation

/// A hub the person saved: what to call it, where it is, and its credential.
public struct SavedHub: Sendable, Identifiable, Equatable {
    public let id: UUID
    /// Trimmed and never empty.
    public let name: String
    public let origin: HubOrigin
    public let token: String
    /// The person chose `name`, so the hub's own name never replaces it.
    public let namedByPerson: Bool

    /// A hub to save under `name`, which is trimmed and must not be empty.
    public init(
        id: UUID = UUID(), name: String, credential: HubCredential, namedByPerson: Bool = true
    ) throws(HubCredentialStoreError) {
        let name = String(name.trimmedLikeJavaScript)
        if name.isEmpty { throw .invalidName }
        self.init(
            id: id, validName: name, origin: credential.origin, token: credential.token, namedByPerson: namedByPerson)
    }

    private init(id: UUID, validName: String, origin: HubOrigin, token: String, namedByPerson: Bool) {
        self.id = id
        self.name = validName
        self.origin = origin
        self.token = token
        self.namedByPerson = namedByPerson
    }

    public var credential: HubCredential { HubCredential(origin: origin, token: token) }

    /// The order stores list hubs in: by name as Finder sorts names, then by
    /// id so hubs sharing a name keep a stable order.
    static func listed(_ hubs: [SavedHub]) -> [SavedHub] {
        hubs.sorted {
            switch $0.name.localizedStandardCompare($1.name) {
            case .orderedAscending: true
            case .orderedDescending: false
            case .orderedSame: $0.id.uuidString < $1.id.uuidString
            }
        }
    }
}

// The token opens the hub, so printing, logging or dumping a saved hub shows
// only its name and address.
extension SavedHub: CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public var description: String { "SavedHub(\(id), \(name), \(origin.serialized))" }
    public var debugDescription: String { description }
    public var customMirror: Mirror { Mirror(self, children: ["id": id, "name": name, "origin": origin]) }
}

public enum HubCredentialStoreError: Error, Equatable, Sendable {
    /// A hub's name is empty once trimmed.
    case invalidName
    /// No hub is saved with that id.
    case notFound
    /// The Keychain refused, with this status.
    case keychain(OSStatus)
}

/// Where saved hubs and their credentials live.
public protocol HubCredentialStore: Sendable {
    /// Every saved hub, sorted by name. A hub whose record cannot be read is
    /// left out so the rest stay usable.
    func hubs() async throws(HubCredentialStoreError) -> [SavedHub]
    /// Saves a new hub, or replaces the saved hub with the same id.
    func save(_ hub: SavedHub) async throws(HubCredentialStoreError)
    /// Renames a saved hub, keeping its address and credential.
    func rename(_ id: UUID, to name: String) async throws(HubCredentialStoreError) -> SavedHub
    /// Forgets a hub. Forgetting one that is not saved succeeds.
    func remove(_ id: UUID) async throws(HubCredentialStoreError)
}

/// Saved hubs held in memory, for tests and previews.
public actor InMemoryHubCredentialStore: HubCredentialStore {
    private var saved: [SavedHub]

    public init(hubs: [SavedHub] = []) {
        saved = hubs
    }

    public func hubs() -> [SavedHub] { SavedHub.listed(saved) }

    public func save(_ hub: SavedHub) {
        if let index = saved.firstIndex(where: { $0.id == hub.id }) {
            saved[index] = hub
        } else {
            saved.append(hub)
        }
    }

    public func rename(_ id: UUID, to name: String) throws(HubCredentialStoreError) -> SavedHub {
        guard let index = saved.firstIndex(where: { $0.id == id }) else { throw .notFound }
        let renamed = try SavedHub(id: id, name: name, credential: saved[index].credential)
        saved[index] = renamed
        return renamed
    }

    public func remove(_ id: UUID) {
        saved.removeAll { $0.id == id }
    }
}
