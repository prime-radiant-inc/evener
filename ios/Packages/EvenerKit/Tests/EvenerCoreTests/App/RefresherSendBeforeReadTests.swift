import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A message sent before a session is read, on a session the refresher is
/// already reading: the refresher's read neither binds the provisional
/// message nor holds back the mutation runtime's own settle read, which is
/// what binds it. Driven through a saved demo hub whose conversation reads
/// the test answers one at a time.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct RefresherSendBeforeReadTests {
    enum Reader: CaseIterable { case hold, refresh }

    @Test(arguments: Reader.allCases)
    func aMessageSentDuringTheRefreshersReadIsBoundByTheSettleRead(_ reader: Reader) async throws {
        let harness = try AppHarness(saved: [.standard])
        let demo = try #require(harness.demos.values.first)
        await demo.holdConversationReads()
        await harness.app.start()
        let hub = try #require(harness.app.hub)
        try await settled("the Board loads") { hub.board.loaded && !hub.board.retained }
        let bands = hub.board.bands
        let candidates = reader == .hold
            ? (bands.needsYou + bands.working + bands.waiting).map(\.ref) : bands.idle.map(\.ref)
        // Answer other reads until the refresher has one of its own out for a candidate.
        var target: String?
        let deadline = ContinuousClock.now + .seconds(30)
        while target == nil {
            target = candidates.first { ref in
                guard let store = hub.threads.store(for: ref) else { return false }
                return store.model == nil && store.isReading
            }
            if target != nil { break }
            try #require(ContinuousClock.now < deadline, "the refresher reads a candidate")
            if await demo.heldConversationReads > 0 { await demo.answerHeldConversationRead() }
            try await Task.sleep(for: .milliseconds(10))
        }
        let ref = try #require(target)

        harness.app.router.open(ref)
        let scope = try #require(hub.conversation)
        #expect(scope.thread.model == nil)
        let text = "Sent while the refresher reads \(UUID().uuidString.prefix(6))"
        try scope.composer.setText(text)
        let record = try scope.composer.send()
        #expect(hub.mutations.store.outbox(record.clientMutationId)?.provisional == true)

        // Answer reads until the refresher's read of this session lands.
        while scope.thread.model == nil {
            try #require(ContinuousClock.now < deadline + .seconds(30), "the refresher's read lands")
            if await demo.heldConversationReads > 0 { await demo.answerHeldConversationRead() }
            try await Task.sleep(for: .milliseconds(10))
        }
        // Its answer bound nothing: the message still waits for the settle read.
        #expect(hub.mutations.store.outbox(record.clientMutationId)?.provisional == true)

        await demo.stopHoldingConversationReads()
        try await settled("the settle read binds and sends it") { scope.recordedMessages.contains(text) }
        let client = try await DemoClient(demo)
        let read = try await client.history(ref, itemLimit: 200, subscribe: false)
        let recorded = read.thread.turns.flatMap(\.items).filter { $0.type == ThreadItemTypeValue.userMessage }.map(\.text)
        #expect(recorded.filter { $0 == text }.count == 1)
    }
}
