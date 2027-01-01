import Foundation
import HubPairing
import Observation

/// Local submissions still waiting for delivery or a person's recovery decision.
/// An accepted copy has already reached the hub.
public struct HubRemovalWork: Equatable, Sendable {
    private let hubID: UUID
    private let ids: Set<String>
    public let deliveryUncertain: Bool
    public var count: Int { ids.count }

    fileprivate init(hubID: UUID, snapshot: MutationOutboxStore.Snapshot?) {
        self.hubID = hubID
        let outgoing = snapshot?.outbox ?? []
        let recovery = snapshot?.recovery ?? []
        ids = Set(outgoing.map(\.clientMutationId) + recovery.map(\.clientMutationId))
        deliveryUncertain = outgoing.contains { $0.attempted || $0.state == .blockedUnknown }
            || recovery.contains { $0.deliveryUncertain }
    }
}

public enum HubRemovalError: Error, Equatable {
    case needsConfirmation(HubRemovalWork)
    case unreadableQueue(SavedWorkReadIssue)
    case couldNotDiscard
    case credential(HubCredentialStoreError)
}

/// The hubs the person saved, and which one the app is using.
///
/// Credentials live in the injected `HubCredentialStore`. Which hub is active
/// lives in the `KeyValueStore`, beside a mark that the app has run since it
/// was installed.
@MainActor
@Observable
public final class HubsStore {
    @ObservationIgnored var flushLaunchDraft: (@MainActor (UUID) -> Void)?
    @ObservationIgnored var purgeSavedHistory: (@MainActor (UUID) async -> Void)?
    /// Hands what the phone saved from a hub to the hub's new credential.
    @ObservationIgnored var carrySavedHistory: (@MainActor (_ old: SavedHub, _ new: SavedHub) async -> Void)?
    /// How far reading the saved hubs has come.
    public enum Phase: Equatable, Sendable {
        /// The saved hubs have not been read yet.
        case loading
        /// `hubs` and `activeHub` are what is saved.
        case ready
        /// The credential store refused. `load()` reads it again.
        case unavailable(HubCredentialStoreError)
    }

    /// What adding a hub came to.
    public struct Added: Equatable, Sendable {
        public let hub: SavedHub
        /// The hub was saved before, and was switched to instead of being
        /// saved a second time.
        public let alreadySaved: Bool
    }

    public private(set) var phase: Phase = .loading
    /// Every saved hub, in the credential store's order.
    public private(set) var hubs: [SavedHub] = []
    /// The hub the app is using. Nil only while no hub is saved.
    public private(set) var activeHub: SavedHub?

    private let credentials: any HubCredentialStore
    private let settings: any KeyValueStore
    private let persistence: any Persistence
    private var removingID: UUID?

    // Reads and changes of the saved hubs take turns, so each one sees the
    // hubs the one before it left. `turnTaken` is true while one runs, and
    // `waitingTurns` holds the ones behind it in the order they asked.
    @ObservationIgnored private var turnTaken = false
    @ObservationIgnored private var waitingTurns: [CheckedContinuation<Void, Never>] = []

    /// The most characters of a hub's own name that are kept.
    private static let nameLimit = 64

    private enum Keys {
        static let installed = "hubs.installed"
        static let activeHub = "hubs.active"
    }

    public init(credentials: any HubCredentialStore, settings: any KeyValueStore, persistence: any Persistence = InMemoryPersistence()) {
        self.credentials = credentials
        self.settings = settings
        self.persistence = persistence
    }

    /// Reads the saved hubs. Call it at launch, and again whenever `phase` is
    /// `.unavailable` and the Keychain may have become readable; once the
    /// phase is `.ready` it does nothing.
    ///
    /// iOS keeps an app's Keychain items when the app is deleted. On the
    /// first launch after an install this forgets every hub it finds, because
    /// someone who deleted the app expects its credentials to be gone.
    public func load() async {
        await beginTurn()
        defer { endTurn() }
        try? await readIfNeeded()
    }

    /// Saves a hub under its host name and makes it the active one. A hub
    /// already saved at the same origin is switched to instead, and takes the
    /// credential's token if that differs, keeping its saved history.
    @discardableResult
    public func add(_ credential: HubCredential) async throws(HubCredentialStoreError) -> Added {
        await beginTurn()
        defer { endTurn() }
        try await readIfNeeded()
        let existing = hubs.first { $0.origin == credential.origin }
        let hub = try SavedHub(
            id: existing?.id ?? UUID(), name: existing?.name ?? credential.origin.host, credential: credential,
            namedByPerson: existing?.namedByPerson ?? false)
        if hub != existing {
            try await credentials.save(hub)
            if let existing, existing.token != hub.token {
                await carrySavedHistory?(existing, hub)
            }
            try await reread()
        }
        activate(hub.id)
        return Added(hub: hub, alreadySaved: existing != nil)
    }

    /// Renames a hub. The name is trimmed and must not be empty. `shown` is the
    /// hub as the person saw it when they started: leaving its name as it was
    /// is not a choice of theirs, and changes nothing, even if the hub has
    /// since taken another name.
    public func rename(_ shown: SavedHub, to name: String) async throws(HubCredentialStoreError) {
        if try SavedHub(name: name, credential: shown.credential).name == shown.name { return }
        await beginTurn()
        defer { endTurn() }
        try await readIfNeeded()
        _ = try await credentials.rename(shown.id, to: name)
        try await reread()
    }

    /// Takes the name a hub gave itself, unless the person named it. With none
    /// given, the hub goes by its host again. The name is another machine's
    /// text, so it loses control characters and is cut short.
    public func adoptName(_ sent: String, for id: UUID) async throws(HubCredentialStoreError) {
        await beginTurn()
        defer { endTurn() }
        guard let hub = hubs.first(where: { $0.id == id }), !hub.namedByPerson else { return }
        let printable = String(String.UnicodeScalarView(
            sent.unicodeScalars.filter { $0.properties.generalCategory != .control }))
        let name = String(printable.trimmingCharacters(in: .whitespacesAndNewlines).prefix(Self.nameLimit))
        let usable = (try? SavedHub(name: name, credential: hub.credential)) != nil
        let named = try SavedHub(
            id: id, name: usable ? name : hub.origin.host, credential: hub.credential, namedByPerson: false)
        if named == hub { return }
        try await credentials.save(named)
        try await reread()
    }

    /// The address to show beside a hub's name when another saved hub goes
    /// by the same name; nil when the name is enough.
    public func addressToTellApart(_ hub: SavedHub) -> String? {
        hubs.contains { $0.id != hub.id && $0.name == hub.name } ? hub.origin.serialized : nil
    }

    public func removalWork(for id: UUID) throws(SavedWorkReadIssue) -> HubRemovalWork {
        do {
            let snapshot = try persistence.load(MutationOutboxStore.Snapshot.self, forKey: MutationOutboxStore.key(for: id))
            return HubRemovalWork(hubID: id, snapshot: snapshot)
        } catch {
            throw SavedWorkReadIssue(error)
        }
    }

    func acceptsOutboxWrites(for id: UUID) -> Bool {
        removingID != id && hubs.contains { $0.id == id }
    }

    /// Forgetting a pairing retires its local queue. Only the submissions the
    /// person reviewed may be discarded; new arrivals need their own decision.
    public func remove(_ id: UUID, discarding confirmed: HubRemovalWork? = nil) async throws(HubRemovalError) {
        await beginTurn()
        defer { endTurn() }
        do { try await readIfNeeded() } catch { throw .credential(error) }
        guard let saved = hubs.first(where: { $0.id == id }) else { return }
        let work: HubRemovalWork
        do { work = try removalWork(for: id) } catch { throw .unreadableQueue(error) }
        guard work.count == 0 || work == confirmed else { throw .needsConfirmation(work) }
        // No submissions can enter or resurrect this queue while the Keychain operation suspends.
        removingID = id
        defer { removingID = nil }
        do { try await credentials.remove(id) } catch { throw .credential(error) }
        do {
            flushLaunchDraft?(id)
            try LaunchStore.forget(hubID: id, persistence: persistence)
            try persistence.remove(forKey: MutationOutboxStore.key(for: id))
        } catch {
            // Keep the original pairing identity with the still-intact queue.
            do { try await credentials.save(saved) } catch { throw .credential(error) }
            throw .couldNotDiscard
        }
        await purgeSavedHistory?(id)
        do {
            try await reread()
        } catch {
            // This credential is already gone even if the others cannot be listed yet.
            hubs.removeAll { $0.id == id }
            if activeHub?.id == id { setActive(hubs.first) }
            throw .credential(error)
        }
    }

    /// Makes a saved hub the active one. An id that is not saved is ignored.
    public func activate(_ id: UUID) {
        guard let hub = hubs.first(where: { $0.id == id }) else { return }
        setActive(hub)
    }

    // MARK: Reading

    private func readIfNeeded() async throws(HubCredentialStoreError) {
        if phase == .ready { return }
        do {
            // The mark is set only after every leftover is gone, so a launch
            // that could not finish forgetting them tries again.
            if settings.string(forKey: Keys.installed) == nil {
                for hub in try await credentials.hubs() {
                    try await credentials.remove(hub.id)
                    await purgeSavedHistory?(hub.id)
                }
                settings.set(nil, forKey: Keys.activeHub)
                settings.set("yes", forKey: Keys.installed)
            }
            try await reread()
            phase = .ready
        } catch {
            phase = .unavailable(error)
            throw error
        }
    }

    /// Takes what the credential store now holds as the hubs. The active hub
    /// stays active while it is still among them; otherwise the first hub
    /// takes its place.
    private func reread() async throws(HubCredentialStoreError) {
        let saved = try await credentials.hubs()
        let activeID = settings.string(forKey: Keys.activeHub).flatMap(UUID.init(uuidString:))
        hubs = saved
        setActive(saved.first { $0.id == activeID } ?? saved.first)
    }

    private func setActive(_ hub: SavedHub?) {
        activeHub = hub
        settings.set(hub?.id.uuidString, forKey: Keys.activeHub)
    }

    // MARK: Turns

    private func beginTurn() async {
        if turnTaken {
            await withCheckedContinuation { waitingTurns.append($0) }
        } else {
            turnTaken = true
        }
    }

    /// Hands the turn to whoever has waited longest, or gives it up.
    private func endTurn() {
        if waitingTurns.isEmpty {
            turnTaken = false
        } else {
            waitingTurns.removeFirst().resume()
        }
    }
}
