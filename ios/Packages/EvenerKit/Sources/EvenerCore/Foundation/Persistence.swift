import CryptoKit
import Foundation
import Synchronization

/// A saved draft or queue stays on disk until its contents can be restored.
public enum SavedWorkReadIssue: Error, Equatable, Sendable {
    case cannotRead
    case cannotDecode

    init(_ error: any Error) {
        self = error is DecodingError ? .cannotDecode : .cannotRead
    }
}

/// Small Codable records kept between launches, keyed by string: drafts,
/// outbox rows, reading positions. Records are JSON; a key names exactly one
/// record.
public protocol Persistence: Sendable {
    /// The record saved under `key`, or nil when there is none. Throws when
    /// a record exists but cannot be read or decoded as `T`.
    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T?
    /// Saves `value` under `key`, replacing any record there. When this
    /// returns, the record survives the app being killed.
    func save<T: Encodable>(_ value: T, forKey key: String) throws
    /// Removes the record under `key`. Removing a missing record succeeds.
    func remove(forKey key: String) throws
}

/// One writer per open draft. Typing can replace a queued snapshot, but a
/// write already in progress must finish before the next write or removal.
@MainActor
final class DraftWriter {
    private let queue = DispatchQueue(label: "evener.draft", qos: .userInitiated)
    private nonisolated let succeeded = Mutex(false)
    private var pending: (item: DispatchWorkItem, completion: (Bool) -> Void)?
    private var idleActions: [() -> Void] = []

    func enqueue(_ write: @escaping @Sendable () throws -> Void, completion: @escaping (Bool) -> Void) {
        pending?.item.cancel()
        let item = DispatchWorkItem { @Sendable [self] in
            let saved = (try? write()) != nil
            succeeded.withLock { $0 = saved }
        }
        pending = (item, completion)
        item.notify(queue: .main) { [weak self, weak item] in
            guard let self, let item, pending?.item === item else { return }
            flush()
        }
        queue.async(execute: item)
    }

    /// A replacement snapshot takes over responsibility for the same draft.
    func whenIdle(_ action: @escaping () -> Void) {
        guard pending != nil else { action(); return }
        idleActions.append(action)
    }

    /// At a handoff the main actor needs both the durable record and the
    /// outcome, even when the completion hasn't run on the main queue yet.
    func flush() {
        guard let pending else { return }
        pending.item.wait()
        self.pending = nil
        pending.completion(succeeded.withLock { $0 })
        let actions = idleActions
        idleActions.removeAll()
        for action in actions { action() }
    }
}

/// Records as files in one directory, created on first save.
///
/// Each record is one file named by the SHA-256 of its key, so any key is a
/// safe file name and no key can reach outside the directory. Saves write a
/// temporary file and rename it over the old one, so a reader sees the old
/// record or the new one, never part of either.
public struct FilePersistence: Persistence {
    public let directory: URL

    public init(directory: URL) {
        self.directory = directory
    }

    public func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        let data: Data
        do {
            data = try Data(contentsOf: file(forKey: key))
        } catch CocoaError.fileReadNoSuchFile {
            return nil
        }
        return try JSONDecoder().decode(T.self, from: data)
    }

    public func save<T: Encodable>(_ value: T, forKey key: String) throws {
        let data = try JSONEncoder().encode(value)
        try save(data: data, forKey: key)
    }

    func save(data: Data, forKey key: String) throws {
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        try data.write(to: file(forKey: key), options: .atomic)
    }

    public func remove(forKey key: String) throws {
        do {
            try FileManager.default.removeItem(at: file(forKey: key))
        } catch CocoaError.fileNoSuchFile {
            return
        }
    }

    func file(forKey key: String) -> URL {
        let digest = SHA256.hash(data: Data(key.utf8)).map { String(format: "%02x", $0) }.joined()
        return directory.appending(path: digest + ".json", directoryHint: .notDirectory)
    }
}

/// Records held in memory, for tests and previews. Values go through the same
/// JSON encoding as `FilePersistence`, so a type that cannot round-trip fails
/// here too.
public final class InMemoryPersistence: Persistence {
    private let records = Mutex<[String: Data]>([:])

    public init() {}

    public func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        guard let data = records.withLock({ $0[key] }) else { return nil }
        return try JSONDecoder().decode(T.self, from: data)
    }

    public func save<T: Encodable>(_ value: T, forKey key: String) throws {
        let data = try JSONEncoder().encode(value)
        records.withLock { $0[key] = data }
    }

    public func remove(forKey key: String) throws {
        _ = records.withLock { $0.removeValue(forKey: key) }
    }
}
