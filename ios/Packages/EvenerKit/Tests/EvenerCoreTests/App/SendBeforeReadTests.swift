import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// A message sent before this connection has read its session is recorded at
/// once and goes out, exactly once, when the mutation runtime's own read
/// settles its identity and verb. Driven through a saved demo hub whose
/// conversation reads the test holds and answers.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct SendBeforeReadTests {
    private let long = DemoHub.ref(of: .long)

    /// The app on a saved demo hub, its hub scope and the demo behind it.
    private func launch(_ harness: AppHarness? = nil, app: AppModel? = nil) async throws
        -> (AppHarness, HubScope, DemoHub)
    {
        let harness = try harness ?? AppHarness(saved: [.standard])
        let app = app ?? harness.app
        await app.start()
        let hub = try #require(app.hub)
        let demo = try #require(harness.demos[hub.hub.id])
        return (harness, hub, demo)
    }

    /// The opened session's scope, with its first conversation read held.
    private func openHeld(_ ref: String, on hub: HubScope, app: AppModel, demo: DemoHub) async throws -> SessionScope {
        await demo.holdConversationReads()
        app.router.open(ref)
        let scope = try #require(hub.conversation)
        try await heldRead(demo)
        return scope
    }

    /// Returns once `count` conversation reads wait on the demo hub.
    private func heldRead(_ demo: DemoHub, count: Int = 1) async throws {
        let deadline = ContinuousClock.now + .seconds(30)
        while await demo.heldConversationReads < count {
            guard ContinuousClock.now < deadline else {
                Issue.record("no conversation read arrived")
                throw NeverSettled()
            }
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    /// Sends `text` from the composer and checks it was recorded at once:
    /// the draft is clear and the transcript shows it as a message on its way.
    @discardableResult
    private func send(_ text: String, from scope: SessionScope) throws -> MutationRecord {
        try scope.composer.setText(text)
        #expect(scope.composer.actions.send.isAvailable)
        let record = try scope.composer.send()
        #expect(scope.composer.draft.isEmpty)
        let row = scope.transcript.pending.shown.first { $0.clientMutationId == record.clientMutationId }
        #expect(row?.state == .sending)
        return record
    }

    /// A first app that read `ref`, saved its checkpoint and was shut down.
    /// Returns the harness and the instance the checkpoint holds.
    private func checkpointed(_ ref: String) async throws -> (AppHarness, String) {
        let (harness, hub, _) = try await launch()
        harness.app.router.open(ref)
        let scope = try #require(hub.conversation)
        try await settled("the session is read") { scope.transcript.loaded && scope.thread.model?.instanceId != nil }
        let instance = try #require(scope.thread.model?.instanceId)
        scope.beganReading()
        await harness.app.sceneChanged(to: .background)
        #expect(await hub.savedConversations().map(\.ref).contains(ref))
        hub.shutDown()
        return (harness, instance)
    }

    @Test func aColdOpenWithNoCheckpointSendsOnceTheReadLands() async throws {
        let (harness, hub, demo) = try await launch()
        let scope = try await openHeld(long, on: hub, app: harness.app, demo: demo)
        #expect(scope.thread.model == nil)
        #expect(!scope.transcript.showingSavedHistory)

        let record = try send("Replay the dead letters once more", from: scope)
        #expect(record.instanceId == nil)

        await demo.stopHoldingConversationReads()
        try await settled("the hub records it") { scope.recordedMessages.contains("Replay the dead letters once more") }
        #expect(try await recordedAtHub(long, on: demo).filter { $0 == "Replay the dead letters once more" }.count == 1)
    }

    @Test func aCheckpointedOpenSendsAgainstTheInstanceItShows() async throws {
        let (harness, instance) = try await checkpointed(long)
        let app = harness.relaunched()
        let (_, hub, demo) = try await launch(harness, app: app)
        let scope = try await openHeld(long, on: hub, app: app, demo: demo)
        try await settled("the saved history shows") { scope.transcript.showingSavedHistory }

        let record = try send("Check the signature header", from: scope)
        #expect(record.instanceId == instance)

        await demo.stopHoldingConversationReads()
        try await settled("the hub records it") { scope.recordedMessages.contains("Check the signature header") }
        #expect(try await recordedAtHub(long, on: demo).filter { $0 == "Check the signature header" }.count == 1)
    }

    @Test func aMessageSentAcrossReconnectsAndASuspensionIsDeliveredOnce() async throws {
        let (harness, hub, demo) = try await launch()
        harness.app.router.open(long)
        let scope = try #require(hub.conversation)
        try await settled("the session is read") { scope.transcript.loaded && scope.composer.actions.primary == .send }

        await harness.app.sceneChanged(to: .background)
        await demo.holdConversationReads()
        await harness.app.sceneChanged(to: .active)
        try await heldRead(demo)
        let record = try send("Retry the replay with the budget", from: scope)
        #expect(record.instanceId == scope.thread.model?.instanceId)

        // The phone is suspended and resumed before any read lands.
        await harness.app.sceneChanged(to: .background)
        await harness.app.sceneChanged(to: .active)
        try await heldRead(demo)
        await demo.stopHoldingConversationReads()
        try await settled("the hub records it") { scope.recordedMessages.contains("Retry the replay with the budget") }
        #expect(try await recordedAtHub(long, on: demo).filter { $0 == "Retry the replay with the budget" }.count == 1)
        #expect(hub.mutations.store.outbox(record.clientMutationId) == nil)
    }

    @Test func aChangedInstanceRefusesTheMessageAndReturnsItToTheDraft() async throws {
        let (harness, held) = try await checkpointed(long)
        // The session restarts under a new instance while the phone is away.
        let demo = try #require(harness.demos.values.first)
        let client = try await DemoClient(demo)
        let read = try await client.history(long, subscribe: false)
        #expect(read.thread.evener.instanceId == held)
        _ = try await client.call(.threadClear, ThreadClearParams(
            ref: long, clientMutationId: UUID().uuidString.lowercased(), expectedInstanceId: held))

        let app = harness.relaunched()
        let (_, hub, _) = try await launch(harness, app: app)
        let scope = try await openHeld(long, on: hub, app: app, demo: demo)
        try await settled("the saved history shows") { scope.transcript.showingSavedHistory }
        let record = try send("Ship the replay fix", from: scope)
        #expect(record.instanceId == held)

        await demo.stopHoldingConversationReads()
        try await settled("the message is refused") {
            scope.composer.refused.map(\.clientMutationId) == [record.clientMutationId]
        }
        #expect(scope.composer.refused.first?.settleRefusal == .instanceChanged)
        #expect(scope.composer.refused.first?.deliveryUncertain == false)
        #expect(scope.transcript.pending.shown.isEmpty)
        #expect(try await recordedAtHub(long, on: demo).contains("Ship the replay fix") == false)

        try scope.composer.restoreRefused(record.clientMutationId)
        #expect(scope.composer.draft.text == "Ship the replay fix")
        #expect(scope.composer.refused.isEmpty)
    }

    @Test func aSessionThatTakesNoMessageAtTheReadHoldsItForThePerson() async throws {
        let (harness, hub, demo) = try await launch()
        let ended = DemoHub.ref(of: .ended)
        let scope = try await openHeld(ended, on: hub, app: harness.app, demo: demo)
        let record = try send("Add a section on key rotation", from: scope)

        await demo.stopHoldingConversationReads()
        try await settled("the message is refused") {
            scope.composer.refused.map(\.clientMutationId) == [record.clientMutationId]
        }
        guard case .notAccepted? = scope.composer.refused.first?.settleRefusal else {
            Issue.record("refused for another reason: \(String(describing: scope.composer.refused.first?.settleRefusal))")
            return
        }
        #expect(try await recordedAtHub(ended, on: demo).contains("Add a section on key rotation") == false)
        try scope.composer.restoreRefused(record.clientMutationId)
        #expect(scope.composer.draft.text == "Add a section on key rotation")
    }

    @Test func aMessageSentWhileTheAgentWorksIsQueuedAtTheRead() async throws {
        let (harness, hub, demo) = try await launch()
        let working = DemoHub.ref(of: .working)
        let scope = try await openHeld(working, on: hub, app: harness.app, demo: demo)
        let record = try send("Then update the changelog.", from: scope)

        await demo.stopHoldingConversationReads()
        try await settled("the hub queues it under its id") {
            scope.thread.model?.queue?.clientMutationIds == [record.clientMutationId]
        }
        #expect(scope.thread.model?.queue?.texts == ["Then update the changelog."])
        #expect(scope.transcript.pending.shown.first { $0.clientMutationId == record.clientMutationId }?.state == .queued)
    }

    @Test func twoMessagesSentBeforeTheReadKeepTheirOrder() async throws {
        let (harness, hub, demo) = try await launch()
        let scope = try await openHeld(long, on: hub, app: harness.app, demo: demo)
        let first = try send("First, replay one delivery", from: scope)
        let second = try send("Second, replay the rest", from: scope)
        #expect(scope.transcript.pending.shown.map(\.clientMutationId) == [first.clientMutationId, second.clientMutationId])

        await demo.stopHoldingConversationReads()
        try await harness.advancing(until: "both are recorded") {
            scope.recordedMessages.contains("Second, replay the rest")
        }
        let messages = scope.recordedMessages
        let firstIndex = try #require(messages.firstIndex(of: "First, replay one delivery"))
        let secondIndex = try #require(messages.firstIndex(of: "Second, replay the rest"))
        #expect(firstIndex < secondIndex)
        let atHub = try await recordedAtHub(long, on: demo)
        #expect(atHub.filter { $0 == "First, replay one delivery" }.count == 1)
        #expect(atHub.filter { $0 == "Second, replay the rest" }.count == 1)
    }

    @Test func aMessageSurvivesTheAppBeingKilledBeforeTheRead() async throws {
        let (harness, hub, demo) = try await launch()
        let scope = try await openHeld(long, on: hub, app: harness.app, demo: demo)
        let record = try send("Keep this one", from: scope)
        // Written before anything went out: a fresh store reads it back.
        let saved = MutationOutboxStore(
            persistence: harness.persistence, key: MutationOutboxStore.key(for: hub.hub.id), now: Date.init)
        #expect(saved.outbox(record.clientMutationId) == record)
        hub.shutDown()

        let app = harness.relaunched()
        let (_, relaunched, _) = try await launch(harness, app: app)
        #expect(relaunched.mutations.store.outbox(record.clientMutationId)?.provisional == true)
        try await heldRead(demo)
        await demo.stopHoldingConversationReads()
        try await settled("the message leaves the outbox") {
            relaunched.mutations.store.outbox(record.clientMutationId) == nil
        }
        #expect(try await recordedAtHub(long, on: demo).filter { $0 == "Keep this one" }.count == 1)
        app.router.open(long)
        let reopened = try #require(relaunched.conversation)
        #expect(reopened.composer.draft.isEmpty)
    }

    @Test func aStopBeforeTheReadHoldsTheMessageUntilThePersonSendsIt() async throws {
        let (harness, hub, demo) = try await launch()
        let working = DemoHub.ref(of: .working)
        let scope = try await openHeld(working, on: hub, app: harness.app, demo: demo)
        let record = try send("Use the staging endpoint", from: scope)

        // The conversation's own read lands; the runtime's read still waits.
        await demo.answerHeldConversationRead()
        try await settled("Stop is on offer") { scope.composer.actions.stop.isAvailable }
        try scope.composer.stop()
        #expect(scope.composer.heldByStop.map(\.clientMutationId) == [record.clientMutationId])

        await demo.stopHoldingConversationReads()
        try await settled("the turn stops") { scope.thread.model?.status.type == ThreadStatusValue.idle }
        #expect(scope.composer.heldByStop.map(\.clientMutationId) == [record.clientMutationId])
        #expect(try await recordedAtHub(working, on: demo).contains("Use the staging endpoint") == false)

        #expect(try scope.composer.sendHeld(record.clientMutationId))
        try await settled("the hub records it") { scope.recordedMessages.contains("Use the staging endpoint") }
        #expect(try await recordedAtHub(working, on: demo).filter { $0 == "Use the staging endpoint" }.count == 1)
    }
}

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
        let recorded = try await recordedAtHub(ref, on: demo)
        #expect(recorded.filter { $0 == text }.count == 1)
    }
}

/// The person's messages the hub has recorded for `ref`, oldest first.
/// Reads through a connection of its own, so the hub must answer reads.
@MainActor
private func recordedAtHub(_ ref: String, on demo: DemoHub) async throws -> [String] {
    let client = try await DemoClient(demo)
    let read = try await client.history(ref, itemLimit: 200, subscribe: false)
    return read.thread.turns.flatMap(\.items).filter { $0.type == ThreadItemTypeValue.userMessage }.map(\.text)
}
