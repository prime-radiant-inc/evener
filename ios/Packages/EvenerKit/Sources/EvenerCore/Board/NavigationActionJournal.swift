import AppWireTypes
import Foundation

/// One organization change the journal holds until the hub is seen to
/// show it: the change, and the hub's receipt once it accepted it.
struct NavigationActionCheckpoint: Codable, Hashable, Sendable {
    var id: String
    var operation: ArchiveParams
    var receipt: NavigationMutation?
}

/// The durable record of the one organization change a hub has in flight
/// from this device. Port of `nativeNavigationActions` in
/// `mobile-native/src/navigationActionRepository.ts`, for the change this
/// app makes: archiving or unarchiving a session.
///
/// A change is saved before it is sent and removed only once the hub's
/// navigation is read to show it, so a change whose answer was lost, or
/// whose app was killed, is checked against the hub instead of being
/// forgotten or sent twice. Every call is synchronous, so admission cannot
/// yield between checking for a change and saving one.
struct NavigationActionJournal {
    struct Invalid: Error {}

    private let persistence: any Persistence
    private let key: String

    init(hubID: UUID, persistence: any Persistence) {
        self.persistence = persistence
        key = Self.key(hubID: hubID)
    }

    static func key(hubID: UUID) -> String {
        "navigation-action.\(hubID.uuidString.lowercased())"
    }

    /// The change held, or nil. Throws when the record cannot be read or is
    /// not a change this journal could have written.
    func load() throws -> NavigationActionCheckpoint? {
        guard let checkpoint = try persistence.load(NavigationActionCheckpoint.self, forKey: key) else { return nil }
        let operation = checkpoint.operation
        guard !checkpoint.id.isEmpty, operation.kind == .session || operation.kind == .project, !operation.id.isEmpty
        else { throw Invalid() }
        return checkpoint
    }

    /// Saves `operation` as the change in flight. Refused while another is
    /// held.
    func begin(_ operation: ArchiveParams) throws -> NavigationActionCheckpoint {
        guard try load() == nil else { throw Invalid() }
        let checkpoint = NavigationActionCheckpoint(id: UUID().uuidString, operation: operation, receipt: nil)
        try persistence.save(checkpoint, forKey: key)
        return checkpoint
    }

    /// Records the hub's receipt for `checkpoint`, which must be the change
    /// held, so a late answer never overwrites another change.
    func acknowledge(_ checkpoint: NavigationActionCheckpoint, receipt: NavigationMutation) throws
        -> NavigationActionCheckpoint
    {
        guard try load() == checkpoint else { throw Invalid() }
        var next = checkpoint
        next.receipt = receipt
        try persistence.save(next, forKey: key)
        return next
    }

    /// Removes `checkpoint` when it is still the change held; false when it
    /// is not.
    func finish(_ checkpoint: NavigationActionCheckpoint) throws -> Bool {
        guard try load() == checkpoint else { return false }
        try persistence.remove(forKey: key)
        return true
    }
}
