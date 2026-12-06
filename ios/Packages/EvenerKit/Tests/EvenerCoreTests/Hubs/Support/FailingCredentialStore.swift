import Foundation
import HubPairing

/// A credential store that works like the in-memory one until it is told to
/// fail, as a Keychain does while it cannot be read.
actor FailingCredentialStore: HubCredentialStore {
    private let stored: InMemoryHubCredentialStore
    private var failure: HubCredentialStoreError?
    private var removalGate: Gate?
    /// How many times a hub has been written.
    private(set) var saves = 0

    init(hubs: [SavedHub] = []) {
        stored = InMemoryHubCredentialStore(hubs: hubs)
    }

    /// Every operation throws `failure` until this is called with nil.
    func fail(with failure: HubCredentialStoreError?) {
        self.failure = failure
    }

    func holdRemoval(on gate: Gate) {
        removalGate = gate
    }

    func hubs() async throws(HubCredentialStoreError) -> [SavedHub] {
        try check()
        return await stored.hubs()
    }

    func save(_ hub: SavedHub) async throws(HubCredentialStoreError) {
        try check()
        saves += 1
        await stored.save(hub)
    }

    func rename(_ id: UUID, to name: String) async throws(HubCredentialStoreError) -> SavedHub {
        try check()
        return try await stored.rename(id, to: name)
    }

    func remove(_ id: UUID) async throws(HubCredentialStoreError) {
        try check()
        if let removalGate { await removalGate.wait() }
        await stored.remove(id)
    }

    private func check() throws(HubCredentialStoreError) {
        if let failure { throw failure }
    }
}
