import Foundation
import Testing
@testable import EvenerCore

@MainActor struct SavedWorkRecoveryTests {
    @Test func openingWithUnavailableStorageNeverReplacesTheDraftOrQueue() async throws {
        let storage = FlakyPersistence()
        let wire = try BoardHarness()
        let hub = wire.session.hub
        let ref = "local:recovery"
        func open() -> HubScope {
            HubScope(hub: hub, isDemo: false, session: wire.session, persistence: storage,
                     settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        }
        let first = open()
        let draft = first.open(ref)
        try draft.scope.composer.setText("unsent changes")
        let old = try first.mutations.store.enqueue(textIntent("first in line", target: ref))
        draft.release()
        first.shutDown()

        storage.failLoads(true)
        let reopened = open()
        let handle = reopened.open(ref)
        defer { handle.release(); reopened.shutDown() }
        let composer = handle.scope.composer
        let queue = reopened.mutations.store
        #expect(composer.readIssue == .cannotRead)
        #expect(queue.readIssue == .cannotRead)
        #expect(throws: (any Error).self) { try composer.setText("typed against an empty placeholder") }
        #expect(throws: (any Error).self) { try queue.enqueue(textIntent("must not be acknowledged", target: ref)) }

        storage.failLoads(false)
        await reopened.suspend()
        await reopened.resume()
        #expect(composer.draft.text == "unsent changes")
        #expect(queue.outbox(for: ref) == [old])
        try composer.appendQuote("more work")
        let second = try queue.enqueue(textIntent("second in line", target: ref))
        await reopened.suspend()
        let final = open()
        let saved = final.open(ref)
        defer { saved.release(); final.shutDown() }
        #expect(saved.scope.composer.draft.text == "unsent changes\n\n> more work\n\n")
        #expect(final.mutations.store.outbox(for: ref) == [old, second])
    }

    @Test func anUndecodableRecordRemainsUntouchedAndOtherDraftsAreWritable() throws {
        let storage = InMemoryPersistence()
        let wire = try BoardHarness()
        let id = wire.session.hub.id.uuidString.lowercased()
        let ref = "local:unreadable"
        let key = "draft.\(id).\(ref)"
        let outboxKey = "outbox.\(id)"
        let original = ["unrecognized": "keep these bytes"]
        for key in [key, outboxKey] { try storage.save(original, forKey: key) }
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        defer { hub.shutDown() }
        let saved = hub.open(ref)
        defer { saved.release() }
        let composer = saved.scope.composer
        #expect(composer.readIssue == .cannotDecode)
        #expect(throws: SavedWorkReadIssue.cannotDecode) { try composer.setText("replacement") }
        #expect(throws: SavedWorkReadIssue.cannotDecode) { try hub.mutations.store.enqueue(textIntent("new")) }
        for key in [key, outboxKey] {
            #expect(try storage.load([String: String].self, forKey: key) == original)
        }
        let healthy = hub.open("local:other")
        defer { healthy.release() }
        try healthy.scope.composer.setText("independent")
        #expect(healthy.scope.composer.draft.text == "independent")

        try storage.save(ComposerDraft(text: "restored"), forKey: key)
        // The first input after recovery may still have come from the empty placeholder.
        #expect(throws: SavedWorkReadIssue.cannotDecode) { try composer.setText("stale replacement") }
        #expect(composer.readIssue == nil && composer.draft.text == "restored")
        try composer.setText("restored and edited")
        #expect(try storage.load(ComposerDraft.self, forKey: key)?.text == "restored and edited")
    }
}
