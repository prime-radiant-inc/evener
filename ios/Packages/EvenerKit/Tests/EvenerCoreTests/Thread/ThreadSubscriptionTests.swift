import AppWire
import AppWireTypes
import Testing
@testable import EvenerCore

/// Translated from appwire-client/typescript/threadSubscription.test.ts: the
/// shared, reference-counted subscription and its metadata fence.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ThreadSubscriptionTests {
    let ref = "ref_a"
    let historyRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
    let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe
    let wire = FakeThreadWire()
    let registry: ThreadSubscriptionRegistry

    init() {
        registry = connectedRegistry(wire: wire)
        wire.respond(to: historyRead) { _ in subscriptionThread() }
        wire.respond(to: unsubscribe) { _ in EmptyResponse() }
    }

    private var reads: [FakeThreadWire.Call] { wire.calls(to: historyRead.name) }
    private var unsubscribes: Int { wire.calls(to: unsubscribe.name).count }

    private func status(
        _ type: String,
        threadId: String = "wire-root",
        askPending: Bool? = nil,
        awaitingAnswer: Bool? = nil
    ) -> ThreadNotification {
        .statusChanged(
            ThreadStatusChangedParams(
                threadId: threadId, ref: ref, status: ThreadStatus(type: type),
                askPending: askPending, awaitingAnswer: awaitingAnswer))
    }

    private func resolved(_ id: String) -> ThreadNotification {
        .escalationResolved(SandboxEscalationResolved(threadId: "wire-root", ref: ref, escalationId: id))
    }

    private func requested(_ id: String) -> ThreadNotification {
        .escalationRequested(SandboxEscalationRequested(threadId: "wire-root", ref: ref, escalationId: id))
    }

    /// Holds every history read from the next one on.
    private func holdReads() {
        wire.respond(to: historyRead) { _ in nil }
    }

    // MARK: Membership

    @Test func theFirstHolderSubscribesAndLaterReadsDoNot() async throws {
        let lease = registry.acquire(ref)
        #expect(reads.isEmpty)
        _ = try await lease.read(ThreadReadParams(includeTurns: true, itemsView: "full", itemLimit: 40, requestGeneration: 7))
        _ = try await lease.read(ThreadReadParams(includeTurns: true))
        let first = try reads[0].decoded(ThreadReadParams.self)
        #expect(first.ref == ref)
        #expect(first.subscribe)
        #expect(!first.replaceSubscription)
        #expect(first.includeTurns)
        #expect(first.requestGeneration == 7)
        #expect(!(try reads[1].decoded(ThreadReadParams.self)).subscribe)
        lease.release()
    }

    @Test func twoHoldersShareOneSubscribeAndTheLastReleaseUnsubscribesOnce() async throws {
        let transcript = registry.acquire(ref)
        let card = registry.acquire(ref)
        try await transcript.ensure()
        try await card.ensure()
        #expect(reads.count == 1)
        transcript.release()
        #expect(unsubscribes == 0)
        card.release()
        await eventually { self.unsubscribes == 1 }
        // Releasing again does nothing.
        card.release()
        transcript.release()
        #expect(unsubscribes == 1)
        let params = try wire.calls(to: unsubscribe.name)[0].decoded(ThreadUnsubscribeParams.self)
        #expect(params.ref == ref)
    }

    @Test func concurrentFirstReadsShareOneSubscribe() async throws {
        holdReads()
        let first = registry.acquire(ref)
        let second = registry.acquire(ref)
        let one = Task { try await first.ensure() }
        await wire.waitUntilHeld(0)
        let two = Task { try await second.read(ThreadReadParams(includeTurns: true)) }
        try wire.resolve(0, with: subscriptionThread())
        try await one.value
        await wire.waitUntilHeld(1)
        try wire.resolve(1, with: subscriptionThread())
        _ = try await two.value
        #expect(reads.filter { (try? $0.decoded(ThreadReadParams.self).subscribe) == true }.count == 1)
        first.release()
        second.release()
    }

    @Test func reopeningWhileTheActivityLeaseRemainsSupersedesTheDepartedReadersRequest() async throws {
        holdReads()
        let activity = registry.acquire(ref)
        let old = registry.acquire(ref)
        let departing = Task { try await old.ensure() }
        await wire.waitUntilHeld(0)
        old.release()
        let reopened = registry.acquire(ref)
        let arriving = Task { try await reopened.ensure() }
        await wire.waitUntilHeld(1)
        try wire.resolve(1, with: subscriptionThread(status: "active"))
        try await arriving.value
        try wire.resolve(0, with: subscriptionThread(status: "idle"))
        try await departing.value
        #expect(activity.metadata?.status.type == "active")
        reopened.release()
        activity.release()
        await eventually { self.unsubscribes == 1 }
    }

    @Test func aReleasedLeaseCannotReadAndShowsNoMetadata() async throws {
        let lease = registry.acquire(ref)
        try await lease.ensure()
        lease.release()
        #expect(lease.metadata == nil)
        await #expect(throws: ThreadSubscriptionError.released) { try await lease.ensure() }
    }

    @Test func aLeaseCannotReadWhileTheConnectionIsNotReady() async throws {
        wire.isConnectionReady = false
        let lease = registry.acquire(ref)
        await #expect(throws: ThreadSubscriptionError.notConnected) { try await lease.ensure() }
        #expect(reads.isEmpty)
        lease.release()
    }

    // MARK: The hub's order

    @Test func aReadsMetadataIsInPlaceInItsAnswersOwnTurn() async throws {
        holdReads()
        let lease = registry.acquire(ref)
        let subscribing = Task { try await lease.read(ThreadReadParams(includeTurns: false)) }
        await wire.waitUntilHeld(0)
        // The subscribing read's answer: the membership is settled and its
        // facts shared before the next frame can be fed in, not whenever the
        // reader gets back to it.
        try wire.resolve(0, with: subscriptionThread(status: "active", askPending: true))
        #expect(lease.metadata?.status.type == "active")
        #expect(lease.metadata?.askPending == true)
        _ = try await subscribing.value

        let reading = Task { try await lease.read(ThreadReadParams(includeTurns: false)) }
        await wire.waitUntilHeld(1)
        try wire.resolve(1, with: subscriptionThread(status: "idle", escalations: ["esc_1"]))
        #expect(lease.metadata?.status.type == "idle")
        #expect(lease.metadata?.pendingEscalationIds == ["esc_1"])
        // A frame the hub sent after that answer is newer than it.
        registry.admit(resolved("esc_1"))
        #expect(lease.metadata?.pendingEscalationIds == [])
        _ = try await reading.value
        #expect(lease.metadata?.pendingEscalationIds == [])
        lease.release()
    }

    @Test func aHubWithoutTheHistoryReadSubscribesWithThePlainOne() async throws {
        let plainRead = WireMethod<ThreadReadParams, ThreadReadResponse>.threadRead
        wire.fail(historyRead, with: try hubError(.methodNotFound))
        wire.respond(to: plainRead) { _ in
            ThreadReadResponse(thread: subscriptionThread(status: "active").thread)
        }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        let response = try await lease.read(ThreadReadParams(includeTurns: true))
        #expect(response.thread.id == "wire-root")
        #expect(lease.metadata?.status.type == "active")
        // One probe of the history method, then the plain one for good.
        #expect(reads.count == 1)
        let plain = try wire.calls(to: plainRead.name).map { try $0.decoded(ThreadReadParams.self) }
        #expect(plain.map(\.subscribe) == [true, false])
        lease.release()
    }

    // MARK: The metadata fence

    @Test func aStatusFrameKeepsSharedMetadataCurrentAcrossAClosedAndReopenedViewer() async throws {
        wire.respond(to: historyRead) { _ in subscriptionThread(status: "active") }
        let transcript = registry.acquire(ref)
        try await transcript.ensure()
        let inspector = registry.acquire(ref)
        try await inspector.ensure()
        #expect(inspector.metadata?.status == ThreadStatus(type: "active"))
        registry.admit(status("idle"))
        #expect(transcript.metadata?.status == ThreadStatus(type: "idle"))
        inspector.release()
        let reopened = registry.acquire(ref)
        try await reopened.ensure()
        #expect(reads.count == 1)
        #expect(
            reopened.metadata
                == ThreadSubscriptionMetadata(
                    threadId: "wire-root", sessionId: "root-session", status: ThreadStatus(type: "idle"),
                    askPending: false))
        reopened.release()
        transcript.release()
    }

    @Test func aReadIssuedBeforeANewerStatusFrameCannotRevertTheSharedStatus() async throws {
        wire.respond(to: historyRead) { call in call.index == 0 ? subscriptionThread(status: "active") : nil }
        let transcript = registry.acquire(ref)
        try await transcript.ensure()
        #expect(transcript.metadata?.status == ThreadStatus(type: "active"))
        let inspector = registry.acquire(ref)
        let pending = Task { try await inspector.read(ThreadReadParams(includeTurns: true)) }
        await wire.waitUntilHeld(1)
        registry.admit(status("idle"))
        #expect(transcript.metadata?.status == ThreadStatus(type: "idle"))
        try wire.resolve(1, with: subscriptionThread(status: "active"))
        _ = try await pending.value
        #expect(transcript.metadata?.status == ThreadStatus(type: "idle"))
        inspector.release()
        transcript.release()
    }

    @Test func aDelayedReadCannotRevertAskPendingSetByANewerStatusFrame() async throws {
        wire.respond(to: historyRead) { call in call.index == 0 ? subscriptionThread(status: "awaiting", askPending: true) : nil }
        let transcript = registry.acquire(ref)
        try await transcript.ensure()
        #expect(transcript.metadata?.askPending == true)
        let inspector = registry.acquire(ref)
        let pending = Task { try await inspector.read(ThreadReadParams(includeTurns: true)) }
        await wire.waitUntilHeld(1)
        registry.admit(status("awaiting", askPending: false))
        #expect(transcript.metadata?.askPending == false)
        try wire.resolve(1, with: subscriptionThread(status: "awaiting", askPending: true))
        _ = try await pending.value
        #expect(transcript.metadata?.askPending == false)
        inspector.release()
        transcript.release()
    }

    @Test func aStatusFrameBeforeTheInitialReadAppliesItsAskPendingOnceTheReadLands() async throws {
        holdReads()
        let lease = registry.acquire(ref)
        let ensuring = Task { try await lease.ensure() }
        await wire.waitUntilHeld(0)
        #expect(lease.metadata == nil)
        registry.admit(status("awaiting", askPending: true))
        #expect(lease.metadata == nil)
        try wire.resolve(0, with: subscriptionThread(askPending: false))
        try await ensuring.value
        #expect(lease.metadata?.askPending == true)
        lease.release()
    }

    @Test func holdersKeepIndependentAnswerFlagsThroughEarlyFramesOverlappingReadsAndResync() async throws {
        holdReads()
        let board = registry.acquire(ref)
        let reader = registry.acquire(ref)
        let subscribing = Task { try await board.ensure() }
        await wire.waitUntilHeld(0)
        registry.admit(status("awaiting", awaitingAnswer: true))
        registry.admit(status("awaiting", askPending: true))
        try wire.resolve(0, with: subscriptionThread())
        try await subscribing.value
        #expect(reader.metadata?.awaitingAnswer == true && reader.metadata?.askPending == true)

        let refreshing = Task { try await reader.read(ThreadReadParams(includeTurns: false)) }
        await wire.waitUntilHeld(1)
        registry.admit(status("idle", awaitingAnswer: false))
        try wire.resolve(1, with: subscriptionThread(awaitingAnswer: true))
        _ = try await refreshing.value
        #expect(board.metadata?.awaitingAnswer == false && board.metadata?.askPending == true)
        registry.admit(.resync(ThreadResyncParams(threadId: "wire-root", ref: ref)))
        wire.respond(to: historyRead) { _ in subscriptionThread(awaitingAnswer: true) }
        _ = try await reader.read(ThreadReadParams(includeTurns: false))
        #expect(board.metadata?.awaitingAnswer == true && board.metadata?.askPending == false)
        reader.release()
        board.release()
    }

    @Test func aReadStartedAfterAnAskPendingFalseFrameCannotRestoreTheOlderQuestion() async throws {
        wire.respond(to: historyRead) { _ in subscriptionThread(status: "awaiting", askPending: true) }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        #expect(lease.metadata?.askPending == true)
        registry.admit(status("idle", askPending: false))
        #expect(lease.metadata?.askPending == false)
        _ = try await lease.read(ThreadReadParams(includeTurns: true))
        #expect(lease.metadata?.askPending == false)
        lease.release()
    }

    @Test func escalationFramesKeepSharedApprovalMetadataCurrentAcrossMultipleApprovals() async throws {
        wire.respond(to: historyRead) { _ in subscriptionThread(escalations: ["esc_1", "esc_2"]) }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        #expect(lease.metadata?.approvalPending == true)
        #expect(lease.metadata?.pendingEscalationIds == ["esc_1", "esc_2"])
        registry.admit(resolved("esc_1"))
        #expect(lease.metadata?.approvalPending == true)
        #expect(lease.metadata?.pendingEscalationIds == ["esc_2"])
        registry.admit(resolved("esc_2"))
        #expect(lease.metadata?.approvalPending == false)
        #expect(lease.metadata?.pendingEscalationIds == [])
        registry.admit(requested("esc_3"))
        #expect(lease.metadata?.approvalPending == true)
        #expect(lease.metadata?.pendingEscalationIds == ["esc_3"])
        lease.release()
    }

    @Test func aResolvedFrameBeforeTheInitialResponseKeepsTheOtherPendingApproval() async throws {
        holdReads()
        let lease = registry.acquire(ref)
        let ensuring = Task { try await lease.ensure() }
        await wire.waitUntilHeld(0)
        registry.admit(resolved("esc_1"))
        try wire.resolve(0, with: subscriptionThread(escalations: ["esc_1", "esc_2"]))
        try await ensuring.value
        #expect(lease.metadata?.approvalPending == true)
        #expect(lease.metadata?.pendingEscalationIds == ["esc_2"])
        lease.release()
    }

    @Test func aResyncClearsRequestedApprovalsThatTheRecoverySnapshotResolves() async throws {
        wire.respond(to: historyRead) { call in
            call.index == 0 ? subscriptionThread(escalations: ["esc_1"]) : subscriptionThread()
        }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        #expect(lease.metadata?.pendingEscalationIds == ["esc_1"])
        registry.admit(.resync(ThreadResyncParams(threadId: "wire-root", ref: ref)))
        _ = try await lease.read(ThreadReadParams(includeTurns: true))
        #expect(lease.metadata?.approvalPending == false)
        #expect(lease.metadata?.pendingEscalationIds == [])
        registry.admit(requested("esc_2"))
        #expect(lease.metadata?.pendingEscalationIds == ["esc_2"])
        registry.admit(resolved("esc_2"))
        #expect(lease.metadata?.approvalPending == false)
        lease.release()
    }

    @Test func aReadInFlightAcrossAResyncCannotSeedMetadata() async throws {
        wire.respond(to: historyRead) { call in call.index == 0 ? subscriptionThread(askPending: true) : nil }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        let pending = Task { try await lease.read(ThreadReadParams(includeTurns: true)) }
        await wire.waitUntilHeld(1)
        registry.admit(.resync(ThreadResyncParams(threadId: "wire-root", ref: ref)))
        try wire.resolve(1, with: subscriptionThread(askPending: false))
        _ = try await pending.value
        // The read began before the resync, so the snapshot from before it
        // stands until a recovery read lands.
        #expect(lease.metadata?.askPending == true)
        lease.release()
    }

    @Test func missedNotificationsLetTheNextSnapshotReseedCachedAnswers() async throws {
        wire.respond(to: historyRead) { call in
            call.index == 0 ? subscriptionThread(askPending: true) : subscriptionThread(askPending: true)
        }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        registry.admit(status("idle", askPending: false))
        #expect(lease.metadata?.askPending == false)
        registry.notificationsMissed()
        _ = try await lease.read(ThreadReadParams(includeTurns: true))
        #expect(lease.metadata?.askPending == true)
        lease.release()
    }

    @Test func anOverlappingReadOfTheOldThreadPreservesTheReplacementThreadsAttentionFrame() async throws {
        let lease = registry.acquire(ref)
        try await lease.ensure()
        holdReads()
        let refreshing = Task { try await lease.read(ThreadReadParams(includeTurns: false)) }
        await wire.waitUntilHeld(1)
        registry.admit(status("awaiting", threadId: "replacement", awaitingAnswer: true))
        try wire.resolve(1, with: subscriptionThread())
        _ = try await refreshing.value
        #expect(lease.metadata?.awaitingAnswer == false)

        wire.respond(to: historyRead) { _ in subscriptionThread(id: "replacement") }
        _ = try await lease.read(ThreadReadParams(includeTurns: false))
        #expect(lease.metadata?.awaitingAnswer == true)
        lease.release()
    }

    @Test func metadataUsesTheThreadIdentityWhenTheSessionIdIsAbsent() async throws {
        wire.respond(to: historyRead) { _ in subscriptionThread(sessionId: "") }
        let lease = registry.acquire(ref)
        try await lease.ensure()
        #expect(lease.metadata?.sessionId == "wire-root")
        lease.release()
    }

    // MARK: Reconnects

    @Test func aReconnectClearsMetadataAndFencesALateReadFromTheFormerConnection() async throws {
        let lease = registry.acquire(ref)
        try await lease.ensure()
        #expect(lease.metadata?.sessionId == "root-session")
        wire.respond(to: historyRead) { call in
            (try? call.decoded(ThreadReadParams.self).includeTurns) == true
                ? nil : subscriptionThread(id: "wire-new", sessionId: "replacement-session")
        }
        let prior = Task { try await lease.read(ThreadReadParams(includeTurns: true)) }
        await wire.waitUntilHeld(1)
        wire.isConnectionReady = false
        #expect(lease.metadata == nil)
        wire.isConnectionReady = true
        registry.connectionReady(generation: 2)
        try await lease.ensure()
        #expect(lease.metadata?.sessionId == "replacement-session")
        // The reconnect resubscribed.
        #expect(try reads[2].decoded(ThreadReadParams.self).subscribe)
        try wire.resolve(1, with: subscriptionThread())
        _ = try await prior.value
        #expect(
            lease.metadata
                == ThreadSubscriptionMetadata(
                    threadId: "wire-new", sessionId: "replacement-session", status: ThreadStatus(type: "idle"),
                    askPending: false))
        #expect(reads.count == 3)
        lease.release()
    }

    @Test func aReconnectFencesAnOldSubscribeResult() async throws {
        holdReads()
        let lease = registry.acquire(ref)
        let prior = Task { try await lease.ensure() }
        await wire.waitUntilHeld(0)
        registry.connectionReady(generation: 2)
        wire.respond(to: historyRead) { _ in subscriptionThread(id: "wire-new", sessionId: "replacement-session") }
        try await lease.ensure()
        try wire.resolve(0, with: subscriptionThread())
        try await prior.value
        try await lease.ensure()
        #expect(reads.count == 2)
        #expect(lease.metadata?.sessionId == "replacement-session")
        lease.release()
    }

    // MARK: Departed holders and teardown

    @Test func lastReleaseCleansASubscriptionThatCompletesLate() async throws {
        holdReads()
        let lease = registry.acquire(ref)
        let ensuring = Task { try await lease.ensure() }
        await wire.waitUntilHeld(0)
        lease.release()
        #expect(unsubscribes == 0)
        try wire.resolve(0, with: subscriptionThread())
        try await ensuring.value
        await eventually { self.unsubscribes == 1 }
    }

    @Test func aReopenedLeasesReadDoesNotQueueBehindADepartedHoldersPendingAcquisition() async throws {
        holdReads()
        let departed = registry.acquire(ref)
        let departedRead = Task { try? await departed.read(ThreadReadParams()) }
        await wire.waitUntilHeld(0)
        departed.release()
        let fresh = registry.acquire(ref)
        wire.respond(to: historyRead) { _ in subscriptionThread(id: "wire-fresh") }
        let response = try await fresh.read(ThreadReadParams())
        #expect(response.thread.id == "wire-fresh")
        try wire.resolve(0, with: subscriptionThread())
        _ = await departedRead.value
        #expect(fresh.metadata?.threadId == "wire-fresh")
        fresh.release()
    }

    @Test func reacquiringAfterADepartedHoldersPendingSubscribeSupersedesIt() async throws {
        holdReads()
        let first = registry.acquire(ref)
        let one = Task { () -> Bool in
            do {
                try await first.ensure()
                return true
            } catch {
                return false
            }
        }
        await wire.waitUntilHeld(0)
        first.release()
        wire.respond(to: historyRead) { _ in subscriptionThread(id: "wire-fresh") }
        let second = registry.acquire(ref)
        let two = Task { try await second.ensure() }
        try wire.reject(0, with: FakeWireError.scripted)
        try await two.value
        #expect(reads.count == 2)
        #expect(await one.value == false)
        second.release()
    }

    @Test func aSupersededAcquisitionsLateSuccessTearsDownTheSubscriptionNobodyOwns() async throws {
        holdReads()
        let first = registry.acquire(ref)
        let firstRead = Task { try? await first.read(ThreadReadParams()) }
        await wire.waitUntilHeld(0)
        first.release()
        wire.fail(historyRead, with: FakeWireError.scripted)
        let second = registry.acquire(ref)
        _ = try? await second.read(ThreadReadParams())
        second.release()
        #expect(unsubscribes == 0)
        try wire.resolve(0, with: subscriptionThread())
        _ = await firstRead.value
        await eventually { self.unsubscribes == 1 }
    }

    @Test func aLateSupersededSuccessDoesNotTearDownAReopenedMembershipsSubscription() async throws {
        holdReads()
        let first = registry.acquire(ref)
        let firstRead = Task { try? await first.read(ThreadReadParams()) }
        await wire.waitUntilHeld(0)
        first.release()
        wire.fail(historyRead, with: FakeWireError.scripted)
        let second = registry.acquire(ref)
        _ = try? await second.read(ThreadReadParams())
        second.release()
        wire.respond(to: historyRead) { _ in subscriptionThread(id: "wire-third") }
        let third = registry.acquire(ref)
        _ = try await third.read(ThreadReadParams())
        try wire.resolve(0, with: subscriptionThread())
        _ = await firstRead.value
        #expect(unsubscribes == 0)
        third.release()
        await eventually { self.unsubscribes == 1 }
    }

    @Test func reacquiringDuringAPendingUnsubscribeWaitsThenResubscribes() async throws {
        wire.respond(to: unsubscribe) { _ in nil }
        let first = registry.acquire(ref)
        try await first.ensure()
        first.release()
        await wire.waitUntilHeld(1)
        let second = registry.acquire(ref)
        let ensuring = Task { try await second.ensure() }
        // The fresh holder waits for the unsubscribe before subscribing.
        #expect(reads.count == 1)
        try wire.resolve(1, with: EmptyResponse())
        try await ensuring.value
        #expect(reads.count == 2)
        #expect(try reads[1].decoded(ThreadReadParams.self).subscribe)
        second.release()
    }

    @Test func aFailedSubscribeRetriesOnTheOwnersNextAttempt() async throws {
        wire.fail(historyRead, with: FakeWireError.scripted)
        let lease = registry.acquire(ref)
        await #expect(throws: FakeWireError.scripted) { try await lease.ensure() }
        wire.respond(to: historyRead) { _ in subscriptionThread() }
        try await lease.ensure()
        #expect(lease.metadata != nil)
        #expect(reads.count == 2)
        #expect(try reads[1].decoded(ThreadReadParams.self).subscribe)
        lease.release()
    }
}

/// Which history method the reads of a session use when the hub changes its
/// version between two connections.
@MainActor
struct HistoryMethodsAfterHubUpdateTests {
    private static let versioned = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead.name
    private static let plain = WireMethod<ThreadReadParams, ThreadReadResponse>.threadRead.name

    @Test func aNewConnectionAsksForTheVersionedReadAgain() async {
        let hub = Hub()
        let registry = connectedRegistry(wire: hub)
        await read(registry)
        await read(registry)
        #expect(hub.asked == [Self.versioned, Self.plain, Self.plain])

        hub.asked = []
        hub.knowsVersionedReads = true
        registry.connectionReady(generation: 2)
        await read(registry)
        await read(registry)
        #expect(hub.asked == [Self.versioned, Self.versioned])
    }

    @Test func aRefusalFromBeforeTheConnectionChangedSaysNothingOfTheNewHub() async {
        let hub = Hub()
        let registry = connectedRegistry(wire: hub)
        hub.beforeAnswer = {
            hub.beforeAnswer = nil
            registry.connectionReady(generation: 2)
        }
        await read(registry)

        hub.asked = []
        hub.knowsVersionedReads = true
        await read(registry)
        #expect(hub.asked == [Self.versioned])
    }

    private func read(_ registry: ThreadSubscriptionRegistry) async {
        _ = try? await registry.history.read(ThreadReadParams(ref: "local:session")) { _ in }
    }
}

@MainActor
private func connectedRegistry(wire: any ThreadWire) -> ThreadSubscriptionRegistry {
    let registry = ThreadSubscriptionRegistry(wire: wire)
    registry.connectionReady(generation: 1)
    return registry
}

/// A hub that refuses the methods it does not know and answers no other.
@MainActor
private final class Hub: ThreadWire {
    struct NoAnswer: Error {}

    var knowsVersionedReads = false
    var asked: [String] = []
    var beforeAnswer: (() -> Void)?
    let isConnectionReady = true
    let offersHistoryOutlines = true

    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        asked.append(method.name)
        beforeAnswer?()
        if method.name.hasPrefix("evener/"), !knowsVersionedReads {
            throw WireCallError(code: JSONRPCErrorCode.methodNotFound, message: "", data: nil)
        }
        throw NoAnswer()
    }

    func request<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        try await request(method, params)
    }
}
