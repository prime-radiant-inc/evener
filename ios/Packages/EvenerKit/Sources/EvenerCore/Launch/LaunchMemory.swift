import Foundation

/// What this device remembers about starting sessions on one hub: the setup
/// the newest session started with, so New session opens on it. Per hub,
/// because a setup names that hub's hosts and folders.
@MainActor
public final class LaunchMemory {
    private let persistence: any Persistence
    private let key: String
    private var last: LaunchSetup?

    /// Reads the remembered setup for the hub `hubID`. One that cannot be
    /// read counts as none.
    public init(hubID: UUID, persistence: any Persistence) {
        self.persistence = persistence
        key = Self.key(hubID: hubID)
        last = (try? persistence.load(LaunchSetup.self, forKey: key)) ?? nil
    }

    /// Where the setup remembered for the hub `hubID` is saved.
    static func key(hubID: UUID) -> String {
        "launch.last-setup.\(hubID.uuidString.lowercased())"
    }

    /// The setup the newest start used, or nil when nothing started here.
    public var lastSetup: LaunchSetup? { last }

    /// Remembers a start. Saves first, so a failed save leaves the memory as
    /// it was.
    public func recordStart(_ setup: LaunchSetup) throws {
        try persistence.save(setup, forKey: key)
        last = setup
    }
}
