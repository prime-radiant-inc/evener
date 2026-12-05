import Foundation
import Synchronization

/// The few strings the app keeps beside the Keychain, such as which hub is
/// active.
///
/// An implementation keeps its values in the app's own container, so that
/// deleting the app deletes them: `HubsStore` reads a missing value as a
/// fresh install.
public protocol KeyValueStore: Sendable {
    func string(forKey key: String) -> String?
    /// Stores `value` under `key`, or removes the key when `value` is nil.
    func set(_ value: String?, forKey key: String)
}

/// Values held in memory, for tests and previews.
public final class InMemoryKeyValueStore: KeyValueStore {
    private let values: Mutex<[String: String]>

    public init(_ values: [String: String] = [:]) {
        self.values = Mutex(values)
    }

    public func string(forKey key: String) -> String? {
        values.withLock { $0[key] }
    }

    public func set(_ value: String?, forKey key: String) {
        values.withLock { $0[key] = value }
    }
}

/// Values in the app's user defaults.
public struct UserDefaultsKeyValueStore: KeyValueStore {
    // UserDefaults is documented as thread-safe but is not marked Sendable.
    // The reference never changes, and every use is one of its own calls.
    private nonisolated(unsafe) let defaults: UserDefaults

    public init(_ defaults: UserDefaults = .standard) {
        self.defaults = defaults
    }

    public func string(forKey key: String) -> String? {
        defaults.string(forKey: key)
    }

    public func set(_ value: String?, forKey key: String) {
        if let value {
            defaults.set(value, forKey: key)
        } else {
            defaults.removeObject(forKey: key)
        }
    }
}
