import AppWireTypes
import CryptoKit
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

@Suite struct ConversationCacheTests {
    private func hub(id: UUID = UUID(), token: String = "a") throws -> SavedHub {
        try SavedHub(id: id, name: "Work", credential: HubCredential(address: "https://evener.test", token: token))
    }

    @Test func recentVisitsDetermineEvictionAcrossHubsAndLargePagesDropTheirSnapshotProof() async throws {
        let disk = InMemoryPersistence()
        let cache = ConversationCache(persistence: disk, byteLimit: 5700)
        let hubA = try hub(), hubB = try hub()
        let a = cache.bind(hubA), b = cache.bind(hubB)
        await cache.save(ConversationFixtures.checkpoint("local:same"), for: a)
        var other = ConversationFixtures.checkpoint("local:same")
        other.title = "other"
        await cache.save(other, for: b)
        #expect(await cache.read(other.ref, for: a)?.title != other.title)
        #expect(await cache.read(other.ref, for: b) == other)
        await cache.visit(other.ref, for: a)
        await cache.save(ConversationFixtures.checkpoint("local:next"), for: b)
        #expect(await cache.list(a).map(\.ref) == ["local:same"])
        #expect(await cache.list(b).map(\.ref) == ["local:next"])

        let large = ConversationFixtures.checkpoint("local:large", turns: 8)
        await cache.save(large, for: a)
        let next = ConversationCache(persistence: disk, byteLimit: 5700)
        let saved = try #require(await next.read(large.ref, for: next.bind(hubA)))
        #expect(!saved.turns.isEmpty && saved.turns.count < large.turns.count)
        #expect(saved.turns == Array(large.turns.suffix(saved.turns.count)))
        #expect(saved.omittedOlder && saved.snapshot == nil && saved.olderCursor == nil)
        #expect(await next.list(next.bind(hubB)).isEmpty)

        try disk.save(37, forKey: "unrelated")
        try await next.clearDownloads()
        #expect(await next.read(large.ref, for: next.bind(hubA)) == nil)
        #expect(try disk.load(Int.self, forKey: "unrelated") == 37)
    }

    @Test func clearingDownloadsRemovesAllHubsAndQueuedWritesButBothHubsCanDownloadAgain() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let cache = ConversationCache(directory: directory)
        let first = try hub(), second = try hub()
        let a = cache.bind(first), b = cache.bind(second)
        let page = ConversationFixtures.checkpoint("local:one")
        #expect(await cache.save(page, for: a))
        let pending = cache.schedule(ConversationFixtures.checkpoint("local:two"), for: b)
        let orphan = directory.appending(path: "abandoned-body")
        try Data([1]).write(to: orphan)

        try await cache.clearDownloads()
        _ = await pending.value
        #expect(!FileManager.default.fileExists(atPath: orphan.path))
        let cold = ConversationCache(directory: directory)
        #expect(await cold.list(cold.bind(first)).isEmpty)
        #expect(await cold.list(cold.bind(second)).isEmpty)
        #expect(await cache.save(page, for: a))
        #expect(await cache.save(page, for: b))
        #expect(await cache.list(a).map(\.ref) == [page.ref])
        #expect(await cache.list(b).map(\.ref) == [page.ref])
    }

    @Test func oldHubScopesCannotReadOrRecreateHistoryAfterRotationOrRemoval() async throws {
        let cache = ConversationCache(persistence: InMemoryPersistence())
        let original = try hub()
        let a = cache.bind(original)
        let entry = ConversationFixtures.checkpoint("local:same")
        await cache.save(entry, for: a)
        let b = cache.bind(try hub(id: original.id, token: "b"))
        await cache.save(entry, for: a)
        #expect(await cache.read(entry.ref, for: a) == nil)
        #expect(await cache.read(entry.ref, for: b) == nil)
        await cache.save(entry, for: b)
        #expect(await cache.list(b).map(\.ref) == [entry.ref])
        await cache.purge(hubID: original.id)
        #expect(!(await cache.save(entry, for: b)))
        let reinstalled = cache.bind(original)
        let remaining = await cache.list(reinstalled)
        #expect(remaining.isEmpty)
    }

    @Test func reopeningBeforeAWriteFinishesReadsTheNewestScheduledInstance() async throws {
        let cache = ConversationCache(persistence: InMemoryPersistence())
        let binding = cache.bind(try hub())
        let earlier = ConversationFixtures.checkpoint("local:same")
        var latest = earlier
        latest.instanceID = "replacement"
        _ = cache.schedule(earlier, for: binding)
        _ = cache.schedule(latest, for: binding)
        #expect(await cache.load(earlier.ref, for: binding).value == latest)
        _ = cache.schedule(latest, for: binding)
        await cache.forget(latest.ref, for: binding)
        #expect(await cache.read(latest.ref, for: binding) == nil)
    }

    @Test func aReplyAfterAnOversizedToolResultCanStillBeRead() async throws {
        let cache = ConversationCache(persistence: InMemoryPersistence(), byteLimit: 5000)
        let binding = cache.bind(try hub())
        var entry = ConversationFixtures.checkpoint("local:same", bytes: 10_000)
        let reply = ItemModel(id: "reply", turnId: entry.turns[0].id, type: "agentMessage", text: "done")
        entry.turns[0].items.append(reply)
        await cache.save(entry, for: binding)
        let saved = try #require(await cache.read(entry.ref, for: binding))
        #expect(saved.turns.first?.items == [reply])
        #expect(saved.omittedOlder && saved.snapshot == nil)
    }

    @Test func theDirectoryReconcilesReclaimedRecordsAndKeepsTheWholePayloadWithinBudget() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let fullBudget = ProcessInfo.processInfo.environment["EVENER_CACHE_VERIFY_FULL_BUDGET"] == "1"
        let limit = fullBudget ? 100_000_000 : 24_576
        let itemBytes = fullBudget ? 24_000_000 : 1800
        let hub = try hub()
        let cache = ConversationCache(directory: directory, byteLimit: limit)
        let binding = cache.bind(hub)
        for index in 0..<5 { #expect(await cache.save(ConversationFixtures.checkpoint("local:\(index)", bytes: itemBytes), for: binding)) }
        let files = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
        let bytes = try files.reduce(0) { size, file in
            size + (try file.resourceValues(forKeys: [.totalFileAllocatedSizeKey]).totalFileAllocatedSize ?? 0)
        }
        #expect(bytes <= limit && bytes > 0)
        if fullBudget { print("Conversation cache allocated \(bytes) of \(limit) bytes") }
        let indexed = await cache.list(binding)
        let lost = try #require(indexed.last)
        struct StoredManifest: Decodable { let header: ConversationCheckpoint }
        let manifest = try #require(files.first { path in
            (try? JSONDecoder().decode(StoredManifest.self, from: Data(contentsOf: path)))?.header.ref == lost.ref
        })
        try FileManager.default.removeItem(at: manifest)
        let reclaimed = ConversationCache(directory: directory, byteLimit: limit)
        let saved = await reclaimed.list(reclaimed.bind(hub))
        #expect(!saved.isEmpty && !saved.contains { $0.ref == lost.ref })
        let indexFile = FilePersistence(directory: directory).file(forKey: "conversation-cache.index")
        try FileManager.default.removeItem(at: indexFile)
        let empty = ConversationCache(directory: directory, byteLimit: limit)
        #expect(await empty.list(empty.bind(hub)).isEmpty)
        #expect(try FileManager.default.contentsOfDirectory(atPath: directory.path).isEmpty)
    }

    @Test func aSavedWindowRemainsReadableAcrossTheUpgradeAndConvertsOnItsNextChange() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let files = FilePersistence(directory: directory)
        let owner = try hub()
        var original = ConversationFixtures.checkpoint("local:saved", turns: 2)
        let identity = [owner.id.uuidString, owner.origin.serialized, owner.token].joined(separator: "\u{0}")
        let namespace = SHA256.hash(data: Data(identity.utf8)).map { String(format: "%02x", $0) }.joined()
        struct SavedIndexEntry: Encodable {
            let hubID: UUID, namespace: String, conversation: SavedConversation, instanceID: String, size: Int
        }
        let key = "conversation-cache.\(namespace).\(original.ref)"
        try files.save(original, forKey: key)
        try files.save([SavedIndexEntry(hubID: owner.id, namespace: namespace,
            conversation: .init(ref: original.ref, title: original.title), instanceID: original.instanceID,
            size: JSONEncoder().encode(original).count)], forKey: "conversation-cache.index")
        let upgraded = ConversationCache(directory: directory)
        let binding = upgraded.bind(owner)
        #expect(await upgraded.list(binding).map(\.ref) == [original.ref])
        #expect(await upgraded.read(original.ref, for: binding) == original)
        original.turns[0].items[0].text = "updated"
        #expect(await upgraded.save(original, for: binding))
        #expect(try files.load(ConversationCheckpoint.self, forKey: key) == nil)
        let cold = ConversationCache(directory: directory)
        #expect(await cold.read(original.ref, for: cold.bind(owner)) == original)
    }

    @Test func editingOneRecordedItemKeepsOtherItemFilesAndRecoversTheOrderedWindow() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let cache = ConversationCache(directory: directory)
        let owner = try hub()
        let binding = cache.bind(owner)
        var checkpoint = ConversationFixtures.checkpoint("local:work", turns: 5)
        #expect(await cache.save(checkpoint, for: binding))
        let paths = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
        let old = paths.compactMap { url -> (String, URL)? in
            guard let item = try? JSONDecoder().decode(ItemModel.self, from: Data(contentsOf: url)) else { return nil }
            return (item.id, url)
        }
        try #require(old.count == 5)
        let marker = Date(timeIntervalSince1970: 1000)
        for (_, url) in old { try FileManager.default.setAttributes([.modificationDate: marker], ofItemAtPath: url.path) }
        checkpoint.turns[2].items[0].text += "changed"
        #expect(await cache.save(checkpoint, for: binding))
        for (id, url) in old {
            if id == checkpoint.turns[2].items[0].id { #expect(!FileManager.default.fileExists(atPath: url.path)) }
            else {
                let changed = try FileManager.default.attributesOfItem(atPath: url.path)[.modificationDate] as? Date
                #expect(changed == marker)
            }
        }
        let reopened = ConversationCache(directory: directory)
        let scoped = reopened.bind(owner)
        var appended = try #require(await reopened.read(checkpoint.ref, for: scoped))
        appended.turns.append(TurnModel(id: "later", status: "completed", items: [
            ItemModel(id: "addition", turnId: "later", type: "agentMessage", text: "a new reply")
        ]))
        #expect(await reopened.save(appended, for: scoped))
        for (_, url) in old where FileManager.default.fileExists(atPath: url.path) {
            let changed = try FileManager.default.attributesOfItem(atPath: url.path)[.modificationDate] as? Date
            #expect(changed == marker)
        }
        let orphan = directory.appending(path: "interrupted-body")
        try Data([1, 2]).write(to: orphan)
        let relaunch = ConversationCache(directory: directory)
        #expect(await relaunch.read(checkpoint.ref, for: relaunch.bind(owner)) == appended)
        #expect(!FileManager.default.fileExists(atPath: orphan.path))
    }

    @Test func anIncompleteOrReplacedBodyCannotOfferSnapshotProofForOtherContent() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let owner = try hub()
        let writer = ConversationCache(directory: directory)
        let binding = writer.bind(owner)
        let first = ConversationFixtures.checkpoint("local:a", turns: 2)
        let other = ConversationFixtures.checkpoint("local:b")
        #expect(await writer.save(first, for: binding))
        let files = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
        let victim = try #require(files.first { path in
            (try? JSONDecoder().decode(ItemModel.self, from: Data(contentsOf: path)))?.id == first.turns[1].items[0].id
        })
        #expect(await writer.save(other, for: binding))
        var foreign = first.turns[1].items[0]
        foreign.text = "a different reply"
        try JSONEncoder().encode(foreign).write(to: victim, options: .atomic)
        let reader = ConversationCache(directory: directory)
        let access = reader.bind(owner)
        #expect(await reader.read(first.ref, for: access) == nil)
        #expect(await reader.read(other.ref, for: access) == other)
    }

    @Test func failingToReplaceTheIndexOrBodyLeavesTheDiskWithinBudget() async throws {
        let storage = FailedReplacement()
        let cache = ConversationCache(persistence: storage, byteLimit: 6100)
        let hub = try hub()
        let binding = cache.bind(hub)
        let entry = ConversationFixtures.checkpoint("local:a", bytes: 4300)
        await cache.save(entry, for: binding)
        let originalFiles = storage.keys.withLock { $0 }
        for failure in [FailedReplacement.Failure.item, .manifest, .index] {
            storage.failure.withLock { $0 = failure }
            var replacement = ConversationFixtures.checkpoint(entry.ref, bytes: 10)
            replacement.instanceID = "replacement"
            #expect(!(await cache.save(replacement, for: binding)))
            #expect(await cache.read(entry.ref, for: binding) == entry)
            #expect(storage.keys.withLock { $0 } == originalFiles)
        }
        storage.failure.withLock { $0 = nil }
        let next = ConversationCache(persistence: storage, byteLimit: 6100)
        let b = next.bind(hub)
        await next.save(ConversationFixtures.checkpoint("local:b", bytes: 2900), for: b)
        #expect(await next.read(entry.ref, for: b) == nil)
        #expect(await next.list(b).map(\.ref) == ["local:b"])
    }

    @Test func aReadRacingAReplacementKeepsTheNewerSavedCopy() async throws {
        let storage = InMemoryPersistence()
        let owner = try hub()
        let writer = ConversationCache(persistence: storage)
        let writing = writer.bind(owner)
        var first = ConversationFixtures.checkpoint("local:a", turns: 2)
        first.title = "first"
        #expect(await writer.save(first, for: writing))

        let gate = GatedManifestReads(storage)
        let reader = ConversationCache(persistence: gate)
        let reading = reader.bind(owner)
        let read = Task { await reader.read(first.ref, for: reading) }
        while gate.entered == 0 { try await Task.sleep(for: .milliseconds(5)) }

        var second = first
        second.title = "second"
        second.turns[0].items[0].text = "a newer reply"
        #expect(await writer.save(second, for: writing))
        gate.release()
        #expect(await read.value == second)
        #expect(await reader.read(first.ref, for: reading) == second)
    }

    /// Writes are synchronous, so a slow disk holds the thread that writes.
    /// One stalled write per processor must still leave the threads the
    /// process shares for async work free; this test runs on them.
    @Test func stalledWritesLeaveTheSharedAsyncThreadsFree() async throws {
        let storage = StalledWrites()
        // Only a starved run reaches this release. It has a thread of its own
        // because a starved process cannot start dispatch work either.
        Thread.detachNewThread {
            Thread.sleep(forTimeInterval: 10)
            _ = storage.release()
        }
        let hub = try hub()
        let caches = (0..<ProcessInfo.processInfo.activeProcessorCount).map { _ in ConversationCache(persistence: storage) }
        let writes = caches.enumerated().map { index, cache in
            cache.schedule(ConversationFixtures.checkpoint("local:\(index)"), for: cache.bind(hub))
        }
        while storage.stalled < caches.count, !storage.released {
            try await Task.sleep(for: .milliseconds(5))
        }
        #expect(storage.release())
        for write in writes { #expect(await write.value) }
    }
}

/// Storage whose writes wait until the test releases them.
private final class StalledWrites: Persistence {
    private let records = InMemoryPersistence()
    private let gate = DispatchSemaphore(value: 0)
    private let state = Mutex((stalled: 0, released: false))
    var stalled: Int { state.withLock { $0.stalled } }
    var released: Bool { state.withLock { $0.released } }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        let stalls = state.withLock { state in
            guard !state.released else { return false }
            state.stalled += 1
            return true
        }
        if stalls { gate.wait() }
        try records.save(value, forKey: key)
    }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        try records.load(type, forKey: key)
    }

    func remove(forKey key: String) throws {
        try records.remove(forKey: key)
    }

    /// Lets every stalled write go on. Answers whether this call released them.
    func release() -> Bool {
        let stalled: Int? = state.withLock { state in
            guard !state.released else { return nil }
            state.released = true
            return state.stalled
        }
        guard let stalled else { return false }
        for _ in 0..<stalled { gate.signal() }
        return true
    }
}

/// Storage that holds one reader at a manifest load until the test lets it
/// continue, so a replacement can land while that read is under way.
private final class GatedManifestReads: Persistence {
    private let records: any Persistence
    private let gate = DispatchSemaphore(value: 0)
    private let state = Mutex((entered: 0, released: false))
    var entered: Int { state.withLock { $0.entered } }

    init(_ records: any Persistence) { self.records = records }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        try records.save(value, forKey: key)
    }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        if key.contains(".manifest.") {
            let waits = state.withLock { state -> Bool in
                guard !state.released else { return false }
                state.entered += 1
                return true
            }
            if waits { gate.wait() }
        }
        return try records.load(type, forKey: key)
    }

    func remove(forKey key: String) throws {
        try records.remove(forKey: key)
    }

    func release() {
        let signals = state.withLock { state -> Bool in
            guard !state.released else { return false }
            state.released = true
            return true
        }
        if signals { gate.signal() }
    }
}

private final class FailedReplacement: Persistence {
    enum Failure: Error { case index, manifest, item }
    let keys = Mutex<Set<String>>([])
    let failure = Mutex<Failure?>(nil)
    private let records = InMemoryPersistence()

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        let operation: Failure = key == "conversation-cache.index" ? .index : (key.contains(".manifest.") ? .manifest : .item)
        if failure.withLock({ $0 }) == operation { throw operation }
        try records.save(value, forKey: key)
        _ = keys.withLock { $0.insert(key) }
    }

    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        try records.load(type, forKey: key)
    }

    func remove(forKey key: String) throws {
        try records.remove(forKey: key)
        _ = keys.withLock { $0.remove(key) }
    }
}
