import CryptoKit
import Darwin
import Foundation
import HubPairing
import Synchronization

public struct SavedConversation: Codable, Hashable, Identifiable, Sendable {
    public var id: String { ref }
    public let ref: String
    public let title: String
}

/// One on-device budget across hubs. The index publishes a complete set of immutable
/// bodies and their ordered manifest only after every file in that window is saved.
actor ConversationCache {
    struct Access: Hashable, Sendable {
        let hubID: UUID
        fileprivate let namespace: String
        fileprivate let lease: UUID
    }

    private struct Entry: Codable, Equatable {
        let hubID: UUID
        /// The binding that may read this entry.
        var namespace: String
        /// The namespace its files are named under, once a new credential has
        /// taken the entry over; nil while that is still `namespace`.
        var filedUnder: String?
        let conversation: SavedConversation
        let instanceID: String
        var size: Int
        var revision: UUID?
        var mark: ConversationMark?

        var recordKey: String { revision.map { key + ".manifest." + $0.uuidString } ?? key }
        func bodyKey(_ part: Part) -> String { key + ".item." + instanceID + "." + part.digest }
        var key: String { ConversationCache.key(filedUnder ?? namespace, conversation.ref) }
    }

    private struct Part: Codable, Hashable {
        let digest: String
        let size: Int

        init(bytes: Data) {
            digest = Data(SHA256.hash(data: bytes)).base64EncodedString()
            size = bytes.count
        }
    }

    private struct Manifest: Codable {
        var header: ConversationCheckpoint
        var items: [[Part]]
        var parts: Set<Part> { Set(items.joined()) }

        func size(encoder: JSONEncoder, block: Int) throws -> Int {
            try allocated(encoder.encode(self).count, block: block) + parts.reduce(0) { $0 + allocated($1.size, block: block) }
        }
    }

    /// The most recently read or saved windows let a working session reuse unchanged
    /// bodies without encoding or hashing them again on each recorded update.
    /// Several sessions save in turn while the app keeps them current, so one
    /// is kept per conversation, up to `residentLimit`, the least recent
    /// dropped first.
    private struct Resident {
        var entry: Entry
        var checkpoint: ConversationCheckpoint
        var manifest: Manifest

    }
    private var residents: [String: Resident] = [:]
    private var residentOrder: [String] = []
    static let residentLimit = 12

    private let persistence: any Persistence
    private let files: FilePersistence?
    private let block: Int
    private let byteLimit: Int
    private var entries: [Entry]?
    private static let indexKey = "conversation-cache.index"
    private nonisolated let access = Mutex<[UUID: Access]>([:])
    private struct Write: Sendable {
        let id: UUID
        let task: Task<Bool, Never>
    }
    private nonisolated let writes = Mutex<[String: Write]>([:])

    /// Storage calls block while the disk works. They run on this queue's
    /// thread, so a slow disk never holds the few threads the whole process
    /// shares for async work.
    private nonisolated let queue = DispatchSerialQueue(label: "evener.conversation-cache")
    nonisolated var unownedExecutor: UnownedSerialExecutor { queue.asUnownedSerialExecutor() }

    init(persistence: any Persistence, byteLimit: Int = 100_000_000) {
        self.persistence = persistence
        files = nil
        block = 1
        self.byteLimit = byteLimit
    }

    /// The directory is exclusively owned by this disposable cache.
    init(directory: URL, byteLimit: Int = 100_000_000) {
        let files = FilePersistence(directory: directory)
        self.files = files
        var volume = statfs()
        var location = directory
        while statfs(location.path, &volume) != 0 && location.path != "/" {
            location = location.deletingLastPathComponent()
        }
        block = max(Int(volume.f_bsize), 1)
        persistence = files
        self.byteLimit = byteLimit
    }

    private static func namespace(for hub: SavedHub) -> String {
        let identity = [hub.id.uuidString, hub.origin.serialized, hub.token].joined(separator: "\u{0}")
        return SHA256.hash(data: Data(identity.utf8))
            .map { String(format: "%02x", $0) }.joined()
    }

    nonisolated func bind(_ hub: SavedHub) -> Access {
        let namespace = Self.namespace(for: hub)
        return access.withLock { bindings in
            if let active = bindings[hub.id], active.namespace == namespace { return active }
            let active = Access(hubID: hub.id, namespace: namespace, lease: UUID())
            bindings[hub.id] = active
            return active
        }
    }

    /// Every saved conversation of the hub, by ref, with the Board mark it was
    /// saved under. Reads the index only, never a conversation.
    func marks(_ binding: Access) -> [String: ConversationMark?] {
        guard current(binding), let entries = try? index() else { return [:] }
        var marks: [String: ConversationMark?] = [:]
        for entry in entries where entry.namespace == binding.namespace { marks[entry.conversation.ref] = .some(entry.mark) }
        return marks
    }

    func list(_ binding: Access) -> [SavedConversation] {
        guard current(binding) else { return [] }
        return (try? index().filter { $0.namespace == binding.namespace }.map(\.conversation)) ?? []
    }

    /// A quick Back and reopen must observe the final write of the previous scope.
    nonisolated func load(_ ref: String, for binding: Access) -> Task<ConversationCheckpoint?, Never> {
        let pending = writes.withLock { $0[Self.key(binding.namespace, ref)]?.task }
        return Task {
            _ = await pending?.value
            return await read(ref, for: binding)
        }
    }

    nonisolated func schedule(_ record: ConversationCheckpoint, for binding: Access) -> Task<Bool, Never> {
        let key = Self.key(binding.namespace, record.ref)
        let id = UUID()
        return writes.withLock { pending in
            let earlier = pending[key]?.task
            earlier?.cancel()
            let task = Task {
                _ = await earlier?.value
                let saved = await save(record, for: binding)
                writes.withLock { if $0[key]?.id == id { $0[key] = nil } }
                return saved
            }
            pending[key] = Write(id: id, task: task)
            return task
        }
    }

    nonisolated func forget(_ ref: String, for binding: Access) async {
        let pending = writes.withLock { $0[Self.key(binding.namespace, ref)]?.task }
        pending?.cancel()
        _ = await pending?.value
        await remove(ref: ref, for: binding)
    }

    func read(_ ref: String, for binding: Access) -> ConversationCheckpoint? {
        guard current(binding),
              let entry = try? index().first(where: { $0.namespace == binding.namespace && $0.conversation.ref == ref })
        else { return nil }
        do {
            let record: ConversationCheckpoint?
            if entry.revision == nil {
                record = try persistence.load(ConversationCheckpoint.self, forKey: entry.key)
            } else if let manifest = try persistence.load(Manifest.self, forKey: entry.recordKey) {
                var result = manifest.header
                guard result.turns.count == manifest.items.count, result.ref == ref,
                      result.instanceID == entry.instanceID else { throw CocoaError(.fileReadCorruptFile) }
                for turn in result.turns.indices {
                    result.turns[turn].items = try manifest.items[turn].map { part in
                        let key = entry.bodyKey(part)
                        if let files {
                            let bytes = try Data(contentsOf: files.file(forKey: key), options: .mappedIfSafe)
                            guard Part(bytes: bytes) == part else { throw CocoaError(.fileReadCorruptFile) }
                            return try JSONDecoder().decode(ItemModel.self, from: bytes)
                        }
                        guard let item = try persistence.load(ItemModel.self, forKey: key) else { throw CocoaError(.fileReadNoSuchFile) }
                        return item
                    }
                }
                keepResident(Resident(entry: entry, checkpoint: result, manifest: manifest))
                record = result
            } else { record = nil }
            if let record, record.ref == ref, record.instanceID == entry.instanceID { return record }
        } catch is DecodingError {
            // An unreadable format is disposable just like a reclaimed file.
        } catch CocoaError.fileReadNoSuchFile {
        } catch CocoaError.fileReadCorruptFile {
        } catch {
            return nil
        }
        // iOS may reclaim individual cache files while the app is away.
        remove(ref: ref, for: binding)
        return nil
    }

    func visit(_ ref: String, for binding: Access) {
        guard current(binding), var entries = try? index(),
              let position = entries.firstIndex(where: { $0.namespace == binding.namespace && $0.conversation.ref == ref }),
              position != 0 else { return }
        entries.insert(entries.remove(at: position), at: 0)
        try? setIndex(entries)
    }

    @discardableResult
    func save(_ record: ConversationCheckpoint, for binding: Access) -> Bool {
        guard current(binding), !Task.isCancelled else { return false }
        var staged: [String] = []
        do {
            let existing = try index()
            let prior = existing.firstIndex { $0.namespace == binding.namespace && $0.conversation.ref == record.ref }
            let previous = prior.map { existing[$0] }
            var entry = Entry(hubID: binding.hubID, namespace: binding.namespace, filedUnder: previous?.filedUnder,
                conversation: SavedConversation(ref: record.ref, title: record.title),
                instanceID: record.instanceID, size: byteLimit, revision: UUID(), mark: record.boardMark)
            let baseline = residents[entry.key].flatMap { $0.entry == previous && $0.entry.instanceID == entry.instanceID ? $0 : nil }
            let oldManifest = try previous.flatMap { try self.manifest(of: $0) }
            let carried = previous?.instanceID == entry.instanceID ? oldManifest?.parts ?? [] : []
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.sortedKeys]
            var encoded: [Part: (ItemModel, Data)] = [:]
            var manifest = try prepare(record, baseline: baseline, carried: carried, encoder: encoder, encoded: &encoded)
            let available = byteLimit - (try allocated(encoder.encode([entry]).count, block: block))
            try bound(&manifest, available: available, encoder: encoder)
            entry.size = try manifest.size(encoder: encoder, block: block)
            guard entry.size <= available, record.turns.isEmpty || !manifest.header.turns.isEmpty else {
                remove(ref: record.ref, for: binding)
                return false
            }
            let parts = manifest.parts
            var retained = existing.filter { $0.key != entry.key }
            var bodies = retained.reduce(entry.size) { $0 + allocated($1.size, block: block) }
            var indexBytes = try encoder.encode([entry] + retained).count
            var evicted: [Entry] = []
            while bodies + allocated(indexBytes, block: block) > byteLimit, let oldest = retained.popLast() {
                bodies -= allocated(oldest.size, block: block)
                indexBytes -= (try encoder.encode(oldest).count) + 1
                evicted.append(oldest)
            }
            guard !Task.isCancelled, current(binding) else { return false }
            for part in parts {
                let key = entry.bodyKey(part)
                // Cold inventory verifies these files once. A working session can reuse
                // the manifest without statting every historical message on each update.
                if carried.contains(part) { continue }
                guard let (item, bytes) = encoded[part] else { throw CocoaError(.fileReadCorruptFile) }
                if let files { try files.save(data: bytes, forKey: key) }
                else { try persistence.save(item, forKey: key) }
                staged.append(key)
            }
            try persistence.save(manifest, forKey: entry.recordKey)
            staged.append(entry.recordKey)
            retained.insert(entry, at: min(prior ?? 0, retained.count))
            guard !Task.isCancelled, current(binding) else { throw CancellationError() }
            try setIndex(retained)
            // Content shared with the previous revision remains in place. Every other
            // file from the replaced or evicted windows is now unreachable.
            if let previous { release(previous, manifest: oldManifest, keeping: previous.instanceID == entry.instanceID ? parts : []) }
            for victim in evicted { release(victim) }
            var kept = manifest.header
            let first = record.turns.count - kept.turns.count
            for turn in kept.turns.indices {
                kept.turns[turn].items = Array(record.turns[first + turn].items.suffix(manifest.items[turn].count))
            }
            keepResident(Resident(entry: entry, checkpoint: kept, manifest: manifest))
            return true
        } catch {
            for key in staged { try? persistence.remove(forKey: key) }
            return false
        }
    }

    private func prepare(_ record: ConversationCheckpoint, baseline: Resident?, carried: Set<Part>,
                         encoder: JSONEncoder, encoded: inout [Part: (ItemModel, Data)]) throws -> Manifest {
        var manifest = Manifest(header: record, items: [])
        for (turnIndex, turn) in record.turns.enumerated() {
            manifest.header.turns[turnIndex].items = []
            var parts: [Part] = []
            for (offset, item) in turn.items.enumerated() {
                if let baseline, turnIndex < baseline.checkpoint.turns.count,
                   offset < baseline.checkpoint.turns[turnIndex].items.count,
                   baseline.checkpoint.turns[turnIndex].items[offset] == item {
                    parts.append(baseline.manifest.items[turnIndex][offset])
                } else {
                    let bytes = try encoder.encode(item)
                    let part = Part(bytes: bytes)
                    if !carried.contains(part) { encoded[part] = (item, bytes) }
                    parts.append(part)
                }
            }
            manifest.items.append(parts)
        }
        return manifest
    }

    func remove(ref: String, for binding: Access) {
        guard current(binding) else { return }
        discard { $0.namespace == binding.namespace && $0.conversation.ref == ref }
    }

    /// Finish writes already requested by open readers before removing their local copies.
    /// The readers keep their hub bindings, so later work can be downloaded again.
    func clearDownloads() async throws {
        let pending = writes.withLock { $0.values.map(\.task) }
        for task in pending { _ = await task.value }
        defer {
            residents = [:]
            residentOrder = []
            entries = nil
        }
        if let files {
            // This directory contains only transcript downloads, including any orphaned bodies.
            do { try FileManager.default.removeItem(at: files.directory) }
            catch CocoaError.fileNoSuchFile {}
        } else {
            // The demo and injected stores may share their persistence with drafts and the outbox.
            for entry in try index() {
                if let manifest = try manifest(of: entry) {
                    for part in manifest.parts { try persistence.remove(forKey: entry.bodyKey(part)) }
                }
                try persistence.remove(forKey: entry.recordKey)
            }
            try persistence.remove(forKey: Self.indexKey)
        }
    }

    /// Hands the hub's saved conversations to its new credential. Writes the old
    /// binding already asked for finish first; it can read and write nothing after.
    /// Only the index changes, so a carry is whole or has not happened.
    func carry(from old: SavedHub, to new: SavedHub) async {
        let former = Self.namespace(for: old)
        let pending = writes.withLock { writes in
            writes.filter { $0.key.hasPrefix(Self.key(former, "")) }.map(\.value.task)
        }
        for task in pending { _ = await task.value }
        let binding = bind(new)
        guard var entries = try? index() else { return }
        for position in entries.indices where entries[position].namespace == former {
            entries[position].filedUnder = entries[position].filedUnder ?? former
            entries[position].namespace = binding.namespace
            residents[entries[position].key]?.entry = entries[position]
        }
        try? setIndex(entries)
    }

    func purge(hubID: UUID) {
        access.withLock { _ = $0.removeValue(forKey: hubID) }
        discard { $0.hubID == hubID }
    }

    func revoke(_ binding: Access) {
        let revoked = access.withLock { bindings in
            guard bindings[binding.hubID] == binding else { return false }
            bindings[binding.hubID] = nil
            return true
        }
        if revoked { discard { $0.namespace == binding.namespace } }
    }

    private func discard(where matches: (Entry) -> Bool) {
        guard let entries = try? index() else { return }
        let removed = entries.filter(matches)
        guard !removed.isEmpty else { return }
        for entry in removed { release(entry) }
        try? setIndex(entries.filter { !matches($0) })
    }

    private func manifest(of entry: Entry) throws -> Manifest? {
        guard entry.revision != nil else { return nil }
        if let resident = residents[entry.key], resident.entry == entry { return resident.manifest }
        return try persistence.load(Manifest.self, forKey: entry.recordKey)
    }

    private func release(_ entry: Entry, manifest: Manifest? = nil, keeping: Set<Part> = []) {
        if let old = manifest ?? (try? self.manifest(of: entry)) {
            for part in old.parts.subtracting(keeping) { try? persistence.remove(forKey: entry.bodyKey(part)) }
        }
        try? persistence.remove(forKey: entry.recordKey)
        if residents[entry.key]?.entry == entry {
            residents[entry.key] = nil
            residentOrder.removeAll { $0 == entry.key }
        }
    }

    private func keepResident(_ resident: Resident) {
        let key = resident.entry.key
        residents[key] = resident
        residentOrder.removeAll { $0 == key }
        residentOrder.append(key)
        while residentOrder.count > Self.residentLimit {
            residents[residentOrder.removeFirst()] = nil
        }
    }

    private func current(_ binding: Access) -> Bool {
        access.withLock { $0[binding.hubID] == binding }
    }

    private static func key(_ namespace: String, _ ref: String) -> String {
        "conversation-cache.\(namespace).\(ref)"
    }

    private func index() throws -> [Entry] {
        if let entries { return entries }
        let loaded: [Entry]
        do { loaded = try persistence.load([Entry].self, forKey: Self.indexKey) ?? [] }
        catch is DecodingError { try persistence.remove(forKey: Self.indexKey); loaded = [] }
        guard let files else { entries = loaded; return loaded }
        let paths: [URL]
        do { paths = try FileManager.default.contentsOfDirectory(at: files.directory, includingPropertiesForKeys: nil) }
        catch CocoaError.fileReadNoSuchFile { entries = []; return [] }
        let present = Set(paths.map(\.lastPathComponent))
        var retained: [Entry] = []
        var known: Set<String> = [files.file(forKey: Self.indexKey).lastPathComponent]
        for entry in loaded {
            let recordFile = files.file(forKey: entry.recordKey).lastPathComponent
            guard present.contains(recordFile) else { continue }
            if entry.revision != nil {
                do {
                    guard let manifest = try self.manifest(of: entry) else { continue }
                    let names = manifest.parts.map { files.file(forKey: entry.bodyKey($0)).lastPathComponent }
                    guard names.allSatisfy(present.contains) else { continue }
                    known.formUnion(names)
                } catch is DecodingError { continue }
            }
            retained.append(entry)
            known.insert(recordFile)
        }
        // iOS can reclaim the index or individual records independently.
        for path in paths where !known.contains(path.lastPathComponent) {
            try FileManager.default.removeItem(at: path)
        }
        if retained != loaded { try setIndex(retained) } else { entries = retained }
        return retained
    }

    private func setIndex(_ next: [Entry]) throws {
        try persistence.save(next, forKey: Self.indexKey)
        entries = next
    }

    /// Prefer complete turns. If the latest turn alone exceeds the budget,
    /// keep its latest items. A shortened record cannot certify the source window.
    private func bound(_ manifest: inout Manifest, available: Int, encoder: JSONEncoder) throws {
        guard try manifest.size(encoder: encoder, block: block) > available else { return }
        let turns = manifest.header.turns, parts = manifest.items
        manifest.header.snapshot = nil
        manifest.header.olderCursor = nil
        manifest.header.observedPages = nil
        manifest.header.omittedOlder = true
        func fittingSuffix(count: Int, set: (Int, inout Manifest) -> Void, in window: inout Manifest) throws -> Int {
            var lower = 0, upper = count
            while lower < upper {
                let end = lower + (upper - lower + 1) / 2
                set(end, &window)
                if try window.size(encoder: encoder, block: block) <= available { lower = end } else { upper = end - 1 }
            }
            set(lower, &window)
            return lower
        }
        let count = try fittingSuffix(count: turns.count, set: { count, window in
            window.header.turns = Array(turns.suffix(count))
            window.items = Array(parts.suffix(count))
        }, in: &manifest)
        if count == 0, let latest = turns.last, let items = parts.last {
            let kept = try fittingSuffix(count: items.count, set: { count, window in
                window.header.turns = [latest]
                window.items = [Array(items.suffix(count))]
            }, in: &manifest)
            if kept == 0 { manifest.header.turns = []; manifest.items = [] }
        }
    }
}

/// Separate item files each consume at least a filesystem block, even for a short reply.
private func allocated(_ bytes: Int, block: Int) -> Int {
    ((bytes + block - 1) / block) * block
}
