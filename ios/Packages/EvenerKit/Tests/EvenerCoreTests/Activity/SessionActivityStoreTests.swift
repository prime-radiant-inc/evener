import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/sessionActivityStore.test.ts. The
// cases about pushed delegate frames, boot generations and retained snapshots
// are not here: this port treats every pushed frame as ineligible.

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct SessionActivityStoreTests {
    let hub = activityHub()
    let subscriptions = FakeSubscriptions()
    let clock = ManualClock()
    let demand = HeldDemand()

    func store(_ scope: SessionActivityScope = .session) -> SessionActivityStore {
        SessionActivityStore(hub: hub, subscriptions: subscriptions, ref: activityRef, scope: scope, clock: clock)
    }

    // MARK: Runtime

    @Test func summaryRuntimeIsQualifiedByTheResolvedSession() async {
        subscriptions.metadata = runtimeMetadata(sessionId: "root-session")
        hub.on(.evenerThreadActivityRead) { _ in
            activitySummary(context: activityContext(sessionId: "root-session", ref: "remote:canonical-root"))
        }
        let store = store()
        #expect(store.runtime == nil)
        store.start()
        await eventually { store.summary != nil }
        #expect(store.runtime == runtimeMetadata(sessionId: "root-session"))
        #expect(hub.calls.map(\.method) == [WireMethod.evenerThreadActivityRead.name])
        let params = hub.sent(.evenerThreadActivityRead)
        #expect(params.map(\.ref) == [activityRef])
        #expect(params.map(\.scope) == [.session])
        #expect(subscriptions.ensures == 1)
    }

    @Test func runtimeIsWithheldWhileTheSubscriptionDescribesAnotherSession() async {
        subscriptions.metadata = runtimeMetadata(sessionId: "other-session")
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        #expect(store.runtime == nil)
    }

    @Test func escalationFramesClearOneApprovalAtATime() async {
        subscriptions.metadata = runtimeMetadata(escalations: ["esc_1", "esc_2"])
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        #expect(store.runtime?.approvalPending == true)
        #expect(store.runtime?.pendingEscalationIds == ["esc_1", "esc_2"])

        hub.emit(.escalationResolved(SandboxEscalationResolved(threadId: "wire-root", ref: activityRef, escalationId: "esc_1")))
        await eventually { store.runtime?.pendingEscalationIds == ["esc_2"] }
        #expect(store.runtime?.approvalPending == true)

        hub.emit(.escalationResolved(SandboxEscalationResolved(threadId: "wire-root", ref: activityRef, escalationId: "esc_2")))
        await eventually { store.runtime?.pendingEscalationIds == [] }
        #expect(store.runtime?.approvalPending == false)

        hub.emit(.escalationRequested(SandboxEscalationRequested(threadId: "wire-root", ref: activityRef, escalationId: "esc_3")))
        await eventually { store.runtime?.pendingEscalationIds == ["esc_3"] }
        #expect(store.runtime?.approvalPending == true)
    }

    @Test func escalationFramesForAnotherThreadAreIgnored() async {
        subscriptions.metadata = runtimeMetadata(escalations: ["esc_1"])
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        hub.emit(.escalationResolved(SandboxEscalationResolved(threadId: "other-thread", ref: activityRef, escalationId: "esc_1")))
        await settle()
        #expect(store.runtime?.pendingEscalationIds == ["esc_1"])
    }

    @Test func aStatusFrameUpdatesTheRuntimeAndItsPendingQuestion() async {
        subscriptions.metadata = runtimeMetadata()
        let store = store()
        store.start()
        await eventually { store.runtime?.askPending == false }
        hub.emit(.statusChanged(ThreadStatusChangedParams(
            threadId: "wire-root", ref: activityRef, status: ThreadStatus(type: "awaiting"), askPending: true
        )))
        await eventually { store.runtime?.askPending == true }
        #expect(store.runtime?.status.type == "awaiting")
    }

    @Test func aStatusFrameOutranksTheSubscriptionsOlderFactsOnTheNextSummary() async {
        subscriptions.metadata = runtimeMetadata()
        hub.on(.evenerThreadActivityRead) { _ in activitySummary() }
        let store = store()
        store.start()
        await eventually { store.runtime != nil }
        hub.emit(.statusChanged(ThreadStatusChangedParams(threadId: "wire-root", ref: activityRef, status: ThreadStatus(type: "awaiting"), awaitingAnswer: true)))
        hub.emit(.statusChanged(ThreadStatusChangedParams(threadId: "wire-root", ref: activityRef, status: ThreadStatus(type: "active"), askPending: true)))
        await eventually { store.runtime?.status.type == "active" }
        // The shared metadata still says idle; the qualified frame stays.
        await store.refresh()
        #expect(store.runtime?.status.type == "active")
        #expect(store.runtime?.awaitingAnswer == true && store.runtime?.askPending == true)
        hub.emit(.statusChanged(ThreadStatusChangedParams(threadId: "wire-root", ref: activityRef, status: ThreadStatus(type: "idle"), awaitingAnswer: false)))
        await eventually { store.runtime?.status.type == "idle" }
        #expect(store.runtime?.awaitingAnswer == false && store.runtime?.askPending == true)
    }

    @Test func aResyncRereadsTheSubscriptionAndKeepsAPendingApproval() async {
        subscriptions.metadata = runtimeMetadata(escalations: ["esc_1"])
        let store = store()
        store.start()
        await eventually { store.runtime?.approvalPending == true }
        hub.emit(.resync(ThreadResyncParams(threadId: "wire-root", ref: activityRef)))
        await eventually { subscriptions.reads.count == 1 }
        #expect(subscriptions.reads.first?.includeTurns == false)
        await eventually { hub.count(.evenerThreadActivityRead) == 2 }
        #expect(store.runtime?.pendingEscalationIds == ["esc_1"])
    }

    @Test func aResyncWithNoPendingApprovalsClearsTheApproval() async {
        subscriptions.metadata = runtimeMetadata(escalations: ["esc_1"])
        let store = store()
        store.start()
        await eventually { store.runtime?.approvalPending == true }
        subscriptions.onRead = { [subscriptions] in subscriptions.metadata = runtimeMetadata() }
        hub.emit(.resync(ThreadResyncParams(threadId: "wire-root", ref: activityRef)))
        await eventually { store.runtime?.pendingEscalationIds == [] }
        #expect(store.runtime?.approvalPending == nil)
    }

    @Test func aResyncRetriesTheMetadataReadAfterATransientFailure() async {
        subscriptions.metadata = runtimeMetadata(escalations: ["esc_1"])
        let store = store()
        store.start()
        await eventually { store.runtime?.approvalPending == true }
        var attempts = 0
        subscriptions.onRead = { [subscriptions] in
            attempts += 1
            if attempts == 1 { throw TransientError() }
            subscriptions.metadata = runtimeMetadata()
        }
        hub.emit(.resync(ThreadResyncParams(threadId: "wire-root", ref: activityRef)))
        await eventually { subscriptions.reads.count == 1 }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { store.runtime?.pendingEscalationIds == [] }
        #expect(subscriptions.reads.count == 2)
    }

    @Test func aResyncNamingAReplacementThreadRetiresTheRuntime() async {
        subscriptions.metadata = runtimeMetadata()
        let store = store()
        store.start()
        await eventually { store.runtime != nil }
        hub.emit(.resync(ThreadResyncParams(threadId: "replacement-thread", ref: activityRef)))
        await eventually { store.runtime == nil }
        await settle()
        #expect(subscriptions.reads.isEmpty)
    }

    // MARK: Demand and coalescing

    @Test func aMountBeforeTheConnectionIsReadyWaitsAndReadsOnce() async {
        hub.isConnected = false
        let store = store()
        store.start()
        await settle()
        #expect(hub.calls.isEmpty)
        #expect(store.summaryState.pending)
        hub.isConnected = true
        hub.emit(.connected(generation: 1))
        await eventually { store.summary != nil }
        #expect(hub.count(.evenerThreadActivityRead) == 1)
        #expect(store.summary?.jobs.total == 201)
        #expect(store.jobs.rows.isEmpty)
    }

    @Test func subtreeSummaryObservationTracksDescendantsUntilTheLastObserverLeaves() async {
        let store = store(.subtree)
        let first = store.observeSummary()
        let second = store.observeSummary()
        await eventually { store.summary != nil && !store.summaryState.loading }
        #expect(hub.sent(.evenerThreadActivityRead).map(\.scope) == [.subtree])
        first.release()
        hub.emit(activityChanged([.summary], sessionId: "child"))
        await eventually { hub.count(.evenerThreadActivityRead) == 2 && !store.summaryState.loading }
        second.release()
        #expect(subscriptions.released == 1)
        hub.emit(activityChanged([.summary], sessionId: "child"))
        await settle()
        #expect(hub.count(.evenerThreadActivityRead) == 2)
    }

    @Test func startingWhileTheInspectorIsOpenKeepsSummaryDemandAfterItCloses() async {
        let store = store()
        let observation = store.observeSummary()
        await eventually { store.summary != nil && !store.summaryState.loading }
        store.start()
        store.start()
        observation.release()
        #expect(subscriptions.released == 0)
        hub.emit(activityChanged([.summary]))
        await eventually { hub.count(.evenerThreadActivityRead) == 2 && !store.summaryState.loading }
        store.dispose()
        #expect(subscriptions.released == 1)
    }

    @Test func openingOneCollectionCoalescesDuplicateDemandAndReleasesRetryInterest() async {
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        let first = store.observe(.jobs)
        let second = store.observe(.jobs)
        await eventually { store.jobs.complete && !store.jobs.read.loading }
        #expect(hub.count(.evenerThreadJobsList) == 1)
        #expect(hub.count(.evenerThreadDelegatesList) == 0)
        #expect(hub.count(.evenerThreadWatchesList) == 0)
        first.release()
        first.release()
        hub.emit(activityChanged([.jobs]))
        await eventually { hub.count(.evenerThreadJobsList) == 2 && !store.jobs.read.loading }
        second.release()
        hub.emit(activityChanged([.jobs]))
        await store.refresh()
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 2)
    }

    @Test func droppingAnObservationReleasesItsDemand() async {
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        var observation: ActivityObservation? = store.observe(.jobs)
        await eventually { store.jobs.complete && !store.jobs.read.loading }
        #expect(observation != nil)
        observation = nil
        hub.emit(activityChanged([.jobs]))
        await store.refresh()
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 1)
    }

    @Test(arguments: ["", " \n"])
    func aBlankRefFailsItsReadsForGoodWithoutAsking(_ ref: String) async {
        let store = SessionActivityStore(hub: hub, subscriptions: subscriptions, ref: ref, clock: clock)
        store.start()
        let observation = store.observe(.jobs)
        await eventually { store.summaryState.failure != nil && store.jobs.read.failure != nil }
        #expect(store.summaryState.permanent)
        #expect(store.jobs.read.permanent)
        #expect(!store.summaryState.loading)
        #expect(hub.calls.isEmpty)
        #expect(subscriptions.acquired == 0)
        clock.advance(by: .seconds(60))
        await store.refresh()
        await settle()
        #expect(hub.calls.isEmpty)
        observation.release()
    }

    @Test func invalidationsCoalesceBehindOneReadAndRefreshOnlyObservedResources() async {
        let held = Held<SessionJobsResponse>()
        hub.on(.evenerThreadJobsList) { [hub] _ in
            hub.count(.evenerThreadJobsList) == 1 ? try await held.value() : jobsPage([activityJob("shell-2")])
        }
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        demand.keep(store.observe(.jobs))
        await eventually { held.entered == 1 }
        hub.emit(activityChanged([.jobs, .delegates, .watches]))
        hub.emit(activityChanged([.jobs]))
        await settle()
        held.resolve(jobsPage())
        await eventually { store.jobs.rows.first?.jobId == "shell-2" && !store.jobs.read.loading }
        #expect(hub.count(.evenerThreadJobsList) == 2)
        #expect(hub.count(.evenerThreadDelegatesList) == 0)
    }

    @Test func aWatchLinkLoadsUntilItsReceiverHasTheMatchingWatch() async {
        let watch = EvenerWatchInfo(id: "watch_same_id")
        hub.on(.evenerThreadWatchesList) { params in
            if params.cursor == "page-2" {
                return watchesPage([SessionWatch(receiverRef: activityRef, watch: watch)])
            }
            return SessionWatchesResponse(
                context: activityContext(), scope: .session,
                page: SessionActivityPage(nextCursor: "page-2"),
                watches: [SessionWatch(receiverRef: "other:receiver", watch: watch)]
            )
        }
        let store = store()
        store.start()
        await store.revealWatch(watch.id, receiverRef: activityRef)
        #expect(hub.sent(.evenerThreadWatchesList).map(\.cursor) == ["", "page-2"])
        #expect(store.watches.rows.contains { $0.receiverRef == activityRef && $0.watch.id == watch.id })
    }

    @Test func pagesMergeByIdentityWhileCountsStayIndependent() async {
        hub.on(.evenerThreadJobsList) { params in
            params.cursor.isEmpty
                ? jobsPage([activityJob()], next: "page-2")
                : jobsPage([activityJob("shell-1", status: "completed"), activityJob("shell-2")])
        }
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.hasMore }
        #expect(store.summary?.jobs.total == 201)
        #expect(!store.jobs.complete)
        await store.loadMore(.jobs)
        #expect(store.jobs.rows.map(\.jobId) == ["shell-1", "shell-2"])
        #expect(store.jobs.rows.map(\.status) == ["completed", "running"])
        #expect(store.jobs.complete)
        #expect(!store.jobs.hasMore)
        let sent = hub.sent(.evenerThreadJobsList)
        #expect(sent.map(\.cursor) == ["", "page-2"])
        #expect(sent.allSatisfy { $0.ref == activityRef && $0.scope == .session && $0.limit == 0 })
    }

    @Test func emptyIncompleteScanPagesAdvanceWithoutClaimingEmptiness() async {
        hub.on(.evenerThreadJobsList) { params in
            params.cursor == "scan-2" ? jobsPage() : jobsPage([], next: "scan-2")
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete }
        #expect(store.jobs.rows.count == 1)
        #expect(hub.count(.evenerThreadJobsList) == 2)
    }

    @Test func anObservedFailureKeepsRowsAndRetriesUpToTheThirtySecondCap() async {
        let store = store()
        let observation = store.observe(.jobs)
        await eventually { store.jobs.complete && !store.jobs.read.loading }
        hub.on(.evenerThreadJobsList) { _ in throw TransientError() }
        await store.refresh()
        #expect(store.jobs.rows.first?.jobId == "shell-1")
        #expect(store.jobs.read.failure == .unreadable)
        for seconds in [1, 2, 4, 8, 16, 30, 30, 30] {
            let before = hub.count(.evenerThreadJobsList)
            await clock.waitForSleeper()
            clock.advance(by: .seconds(seconds) - .milliseconds(1))
            await settle()
            #expect(hub.count(.evenerThreadJobsList) == before)
            clock.advance(by: .milliseconds(1))
            await eventually { hub.count(.evenerThreadJobsList) == before + 1 && !store.jobs.read.loading }
        }
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("recovered")]) }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(30))
        await eventually { store.jobs.rows.first?.jobId == "recovered" }
        #expect(store.jobs.read.failure == nil)
        #expect(store.jobs.complete)
        observation.release()
    }

    @Test func oneShotLoadsTakeNoRetryOrInvalidationDemand() async {
        let store = store()
        await store.load(.jobs)
        hub.on(.evenerThreadJobsList) { _ in throw TransientError() }
        await store.load(.jobs)
        hub.emit(activityChanged([.jobs]))
        await settle()
        clock.advance(by: .seconds(120))
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 2)
        #expect(store.jobs.rows.count == 1)
        #expect(store.jobs.read.failure == .unreadable)
    }

    @Test func aStaleCursorRestartsOnlyThatCollectionAndKeepsRowsUntilTheRootLands() async {
        let refreshed = Held<SessionJobsResponse>()
        var roots = 0
        hub.on(.evenerThreadJobsList) { params in
            if !params.cursor.isEmpty { throw wireError(.sessionActivityCursorStale) }
            roots += 1
            if roots == 1 { return jobsPage([activityJob()], next: "old-page") }
            return try await refreshed.value()
        }
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.hasMore }
        async let more: Void = store.loadMore(.jobs)
        await eventually { refreshed.entered == 1 }
        #expect(store.jobs.rows.first?.jobId == "shell-1")
        refreshed.resolve(jobsPage([activityJob("new-root")], epoch: "epoch-2"))
        await more
        #expect(store.jobs.rows.map(\.jobId) == ["new-root"])
        #expect(hub.count(.evenerThreadActivityRead) == 1)
    }

    @Test func partialIssuesKeepRowsAndRetryWhileObserved() async {
        let issue = SessionActivityIssue(ref: "remote:child", code: "unavailable")
        hub.on(.evenerThreadJobsList) { _ in jobsPage(issues: [issue], complete: false) }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { !store.jobs.read.loading && !store.jobs.issues.isEmpty }
        #expect(!store.jobs.complete)
        #expect(!store.jobs.hasMore)
        #expect(!store.jobs.read.unavailable)
        #expect(store.jobs.rows.count == 1)
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("recovered")]) }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { store.jobs.complete }
        #expect(store.jobs.issues.isEmpty)
        #expect(store.jobs.rows.map(\.jobId) == ["recovered"])
    }

    @Test(arguments: [
        wireError(.invalidParams),
        wireError(.methodNotFound, code: -32601),
        wireError(.resourceNotFound),
        wireError(.sessionUnavailable, code: -32000, extra: ["mutationOutcome": .string("targetDeleted")]),
    ])
    func permanentErrorsNeverSpinOnReconnect(_ error: WireCallError) async {
        hub.on(.evenerThreadJobsList) { _ in throw error }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.read.permanent }
        clock.advance(by: .seconds(120))
        hub.emit(.connected(generation: 1))
        hub.emit(.connected(generation: 2))
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 1)
        #expect(store.jobs.read.failure == .hub(error))
    }

    @Test func reconnectAndExplicitRefreshWakePendingRetries() async {
        hub.on(.evenerThreadJobsList) { _ in throw TransientError() }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.read.failure != nil }
        hub.emit(.connected(generation: 1))
        await settle()
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("reconnected")]) }
        hub.emit(.connected(generation: 2))
        await eventually { store.jobs.rows.first?.jobId == "reconnected" }
        #expect(subscriptions.ensures == 2)
        hub.on(.evenerThreadJobsList) { _ in throw TransientError() }
        await store.refresh()
        hub.on(.evenerThreadJobsList) { _ in jobsPage([activityJob("explicit")]) }
        await store.refresh()
        #expect(store.jobs.rows.first?.jobId == "explicit")
        clock.advance(by: .seconds(120))
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 4)
    }

    @Test func aDroppedConnectionWaitsForTheNextReadyConnection() async {
        var lost = true
        hub.on(.evenerThreadJobsList) { [hub] _ in
            if lost {
                hub.isConnected = false
                throw HubConnectionError.connectionLost
            }
            return jobsPage([activityJob("after-reconnect")])
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.read.pending && !store.jobs.read.loading }
        #expect(store.jobs.read.failure == nil)
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 1)
        lost = false
        hub.isConnected = true
        hub.emit(.connected(generation: 2))
        await eventually { store.jobs.rows.first?.jobId == "after-reconnect" }
    }

    @Test func sessionScopeChecksTheAffectedSessionWhileSubtreeAcceptsDescendants() async {
        let own = store()
        let subtree = store(.subtree)
        own.start()
        subtree.start()
        demand.keep(own.observe(.delegates))
        demand.keep(subtree.observe(.delegates))
        await eventually { own.delegates.complete && own.summary != nil && !own.delegates.read.loading }
        await eventually { subtree.delegates.complete && subtree.summary != nil && !subtree.delegates.read.loading }
        let before = hub.count(.evenerThreadDelegatesList)
        hub.emit(activityChanged([.delegates], sessionId: "descendant"))
        await eventually { hub.count(.evenerThreadDelegatesList) == before + 1 && !subtree.delegates.read.loading }
        await settle()
        #expect(hub.count(.evenerThreadDelegatesList) == before + 1)
        #expect(hub.sent(.evenerThreadDelegatesList).last?.scope == .subtree)
        hub.emit(activityChanged([.delegates], ref: "remote:unrelated"))
        await settle()
        #expect(hub.count(.evenerThreadDelegatesList) == before + 1)
    }

    @Test func disposalIgnoresLateResults() async {
        let late = Held<SessionJobsResponse>()
        hub.on(.evenerThreadJobsList) { _ in try await late.value() }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { late.entered == 1 }
        store.dispose()
        #expect(subscriptions.released == 1)
        late.resolve(jobsPage([activityJob("obsolete")]))
        await settle()
        clock.advance(by: .seconds(120))
        await settle()
        #expect(store.jobs.rows.isEmpty)
        #expect(hub.count(.evenerThreadJobsList) == 1)
    }

    @Test func aPageFromAnotherEpochIsNeverGraftedOntoLoadedRows() async {
        var roots = 0
        hub.on(.evenerThreadJobsList) { params in
            if !params.cursor.isEmpty { return jobsPage([activityJob("wrong-page")], epoch: "epoch-2") }
            roots += 1
            return roots == 1
                ? jobsPage([activityJob()], next: "page-2")
                : jobsPage([activityJob("fresh-root")], epoch: "epoch-2")
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.hasMore }
        await store.loadMore(.jobs)
        #expect(store.jobs.rows.map(\.jobId) == ["fresh-root"])
    }

    @Test func pendingAncestryRereadsAtAPacedIntervalWithoutErrorBackoff() async {
        hub.on(.evenerThreadActivityRead) { [hub] _ in
            activitySummary(context: activityContext(ancestryKnown: hub.count(.evenerThreadActivityRead) >= 4))
        }
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        #expect(store.context?.ancestryKnown == false)
        #expect(store.summaryState.pending)
        #expect(store.summaryState.failure == nil)
        for _ in 0..<3 {
            await clock.waitForSleeper()
            clock.advance(by: .milliseconds(100))
            await eventually { !store.summaryState.loading }
        }
        await eventually { store.context?.ancestryKnown == true }
        #expect(hub.count(.evenerThreadActivityRead) == 4)
        clock.advance(by: .seconds(30))
        await settle()
        #expect(hub.count(.evenerThreadActivityRead) == 4)
    }

    @Test func releasingDemandBeforeTheConnectionIsReadyPreventsALateRead() async {
        hub.isConnected = false
        let store = store()
        let observation = store.observe(.jobs)
        await settle()
        #expect(store.jobs.read.pending)
        observation.release()
        hub.isConnected = true
        hub.emit(.connected(generation: 1))
        await settle()
        #expect(hub.count(.evenerThreadJobsList) == 0)
    }

    @Test func aTransientPageFailureRetriesItsCursorAndKeepsLoadedRows() async {
        var pageAttempts = 0
        hub.on(.evenerThreadJobsList) { params in
            if params.cursor.isEmpty { return jobsPage([activityJob("page-1")], next: "page-2") }
            pageAttempts += 1
            if pageAttempts == 1 { throw TransientError() }
            return jobsPage([activityJob("page-2")])
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.hasMore }
        await store.loadMore(.jobs)
        #expect(store.jobs.rows.map(\.jobId) == ["page-1"])
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { store.jobs.rows.count == 2 }
        #expect(store.jobs.rows.map(\.jobId) == ["page-1", "page-2"])
        #expect(hub.sent(.evenerThreadJobsList).map(\.cursor) == ["", "page-2", "page-2"])
    }

    @Test func anUnknownSummaryCountRefreshesAfterCollectionProgress() async {
        var known = false
        hub.on(.evenerThreadActivityRead) { _ in
            activitySummary(jobs: SessionActivityCounts(known: known, total: known ? 321 : 0))
        }
        let store = store()
        store.start()
        await eventually { store.summary != nil }
        known = true
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete }
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(100))
        await eventually { store.summary?.jobs.total == 321 }
        #expect(hub.count(.evenerThreadActivityRead) == 2)
    }

    /// The saved session that answers after a daemon died has no count until
    /// a list read builds it, and its list is as complete as the shown one.
    @Test func aListReadAgainFromAReplacedSourceRefreshesTheCountItWarmed() async {
        var epoch = "live"
        var known = true
        hub.on(.evenerThreadActivityRead) { _ in
            activitySummary(context: activityContext(epoch: epoch), jobs: SessionActivityCounts(known: known))
        }
        hub.on(.evenerThreadJobsList) { _ in
            known = true
            return jobsPage([], epoch: epoch)
        }
        let store = store()
        store.start()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete && store.summary?.jobs.known == true }
        epoch = "retained"
        known = false
        hub.emit(.resync(ThreadResyncParams(threadId: "session", ref: activityRef)))
        await eventually { hub.count(.evenerThreadJobsList) == 2 && !store.jobs.read.loading }
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(100))
        await eventually { store.summary?.context.epoch == "retained" && store.summary?.jobs.known == true }
    }

    @Test func aCountAnsweredBeforeAListWarmedItIsReadAgain() async {
        let early = Held<SessionActivitySummary>()
        hub.on(.evenerThreadActivityRead) { _ in try await early.value() }
        let store = store()
        store.start()
        demand.keep(store.observe(.jobs))
        await eventually { early.entered == 1 && store.jobs.complete }
        hub.on(.evenerThreadActivityRead) { _ in activitySummary(jobs: SessionActivityCounts(known: true, total: 1)) }
        early.resolve(activitySummary(jobs: SessionActivityCounts(known: false)))
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(100))
        await eventually { store.summary?.jobs.total == 1 }
        #expect(hub.count(.evenerThreadActivityRead) == 2)
    }

    @Test func aContextNamingAnotherSessionRetiresEverythingLoaded() async {
        var replaced = false
        hub.on(.evenerThreadJobsList) { _ in
            replaced
                ? jobsPage([activityJob("replacement")], context: activityContext(sessionId: "replacement"))
                : jobsPage([activityJob("original")])
        }
        let store = store()
        store.start()
        demand.keep(store.observe(.jobs))
        demand.keep(store.observe(.delegates))
        await eventually { store.jobs.complete && store.delegates.complete && store.summary != nil }
        let delegateReads = hub.count(.evenerThreadDelegatesList)
        replaced = true
        hub.on(.evenerThreadActivityRead) { _ in activitySummary(context: activityContext(sessionId: "replacement")) }
        hub.on(.evenerThreadDelegatesList) { _ in
            SessionDelegatesResponse(
                context: activityContext(sessionId: "replacement"), scope: .session,
                page: SessionActivityPage(complete: true), delegates: []
            )
        }
        hub.emit(activityChanged([.jobs]))
        await eventually { store.context?.sessionId == "replacement" }
        #expect(store.jobs.rows.map(\.jobId) == ["replacement"])
        // The other demanded reads start over for the replacement.
        await eventually { hub.count(.evenerThreadDelegatesList) == delegateReads + 1 && store.summary != nil }
        #expect(store.summary?.context.sessionId == "replacement")
    }

    // MARK: Refresh walks

    @Test func aRefreshWalksPastInsertedRowsToTheFormerLastRow() async {
        var version = 0
        hub.on(.evenerThreadJobsList) { params in
            if version == 0 { return jobsPage([activityJob("a"), activityJob("b")]) }
            switch params.cursor {
            case "": return jobsPage([activityJob("new"), activityJob("a")], next: "p2")
            default: return jobsPage([activityJob("b")])
            }
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete }
        version = 1
        hub.emit(activityChanged([.jobs]))
        await eventually { hub.count(.evenerThreadJobsList) == 2 }
        // The first page of the walk merges without dropping the boundary row.
        await eventually { store.jobs.rows.map(\.jobId) == ["a", "b", "new"] || store.jobs.rows.map(\.jobId) == ["new", "a", "b"] }
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(100))
        await eventually { store.jobs.complete && !store.jobs.read.loading }
        #expect(store.jobs.rows.map(\.jobId) == ["new", "a", "b"])
        #expect(hub.sent(.evenerThreadJobsList).map(\.cursor) == ["", "", "p2"])
    }

    @Test func aRemovedBoundaryStaysUntilAFreshCompletionProvesItGone() async {
        var version = 0
        hub.on(.evenerThreadJobsList) { params in
            if version == 0 { return jobsPage([activityJob("a"), activityJob("gone")]) }
            return params.cursor.isEmpty ? jobsPage([activityJob("a")], next: "p2") : jobsPage([activityJob("c")])
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete }
        version = 1
        hub.emit(activityChanged([.jobs]))
        await eventually { hub.count(.evenerThreadJobsList) == 2 && !store.jobs.complete }
        #expect(store.jobs.rows.map(\.jobId).contains("gone"))
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(100))
        await eventually { store.jobs.complete && !store.jobs.read.loading }
        #expect(store.jobs.rows.map(\.jobId) == ["a", "c"])
    }

    @Test func partialIssuesDuringAWalkNeverProveRowsAbsent() async {
        var version = 0
        let issue = SessionActivityIssue(ref: "remote:child", code: "unavailable")
        hub.on(.evenerThreadJobsList) { _ in
            version == 0 ? jobsPage([activityJob("a"), activityJob("b")]) : jobsPage([activityJob("a")], issues: [issue])
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete }
        version = 1
        hub.emit(activityChanged([.jobs]))
        await eventually { !store.jobs.issues.isEmpty }
        #expect(store.jobs.rows.map(\.jobId) == ["a", "b"])
        #expect(!store.jobs.complete)
    }

    @Test func anAuthoritativeRefreshKeepsTwoServedRowsThatShareADelegateId() async {
        let twins = [
            activityDelegate("dlg", childRef: "remote:first"),
            activityDelegate("dlg", childRef: "remote:second"),
        ]
        var version = 0
        hub.on(.evenerThreadDelegatesList) { _ in 
            delegatesPage(version == 0 ? [activityDelegate("dlg", childRef: "remote:first")] : twins, scope: .subtree)
        }
        let store = store(.subtree)
        demand.keep(store.observe(.delegates))
        await eventually { store.delegates.complete }
        version = 1
        hub.emit(activityChanged([.delegates]))
        await eventually { store.delegates.rows.count == 2 }
        #expect(store.delegates.rows.map(\.childRef) == ["remote:first", "remote:second"])
    }

    @Test func aLowerRevisionReadNeverRegressesADelegateWithinItsEpoch() async {
        var served = activityDelegate(revision: 5, terminal: true)
        served.latestActivityAt = "2026-09-30T12:00:05Z"
        hub.on(.evenerThreadDelegatesList) { _ in delegatesPage([served], scope: .subtree) }
        let store = store(.subtree)
        demand.keep(store.observe(.delegates))
        await eventually { store.delegates.complete }
        var older = activityDelegate(revision: 4, terminal: false)
        older.latestActivityAt = "2026-09-30T12:00:09Z"
        served = older
        hub.emit(activityChanged([.delegates]))
        await eventually { hub.count(.evenerThreadDelegatesList) == 2 && !store.delegates.read.loading }
        let row = store.delegates.rows.first
        #expect(row?.projectionRevision == 5)
        #expect(row?.terminal == true)
        // Activity is the independent maximum: the later heartbeat still lands.
        #expect(row?.latestActivityAt == "2026-09-30T12:00:09Z")
    }

    @Test func anEpochChangeLetsALowerRevisionWin() async {
        var page = delegatesPage([activityDelegate(revision: 5, terminal: true)], scope: .subtree)
        hub.on(.evenerThreadDelegatesList) { _ in page }
        let store = store(.subtree)
        demand.keep(store.observe(.delegates))
        await eventually { store.delegates.complete }
        page = delegatesPage([activityDelegate(revision: 1, terminal: false)], scope: .subtree, epoch: "epoch-2")
        hub.emit(activityChanged([.delegates]))
        await eventually { store.delegates.rows.first?.projectionRevision == 1 }
        #expect(store.delegates.rows.first?.terminal == false)
    }

    @Test func anOverlongIntentIsDroppedFromAServedRow() async {
        var row = activityDelegate(terminal: false)
        row.latestIntent = String(repeating: "x", count: AppWireTypes.maxIntentRunes + 1)
        hub.on(.evenerThreadDelegatesList) { _ in delegatesPage([row]) }
        let store = store()
        demand.keep(store.observe(.delegates))
        await eventually { store.delegates.complete }
        #expect(store.delegates.rows.first?.latestIntent == "")
    }

    @Test func aScopeMismatchIsAFailure() async {
        hub.on(.evenerThreadJobsList) { _ in
            SessionJobsResponse(context: activityContext(), scope: .subtree, page: SessionActivityPage(complete: true))
        }
        let store = store()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.read.failure == .unreadable }
        #expect(store.jobs.rows.isEmpty)
    }

    @Test func recordedDelegatesReplayThroughTheStore() async throws {
        let response = try recordedOutcomes().delegatesResponse
        hub.on(.evenerThreadDelegatesList) { _ in response }
        let store = SessionActivityStore(
            hub: hub, subscriptions: subscriptions, ref: response.context.ref, scope: .subtree, clock: clock
        )
        demand.keep(store.observe(.delegates))
        await eventually { store.delegates.complete }
        #expect(store.delegates.rows == response.delegates)
        #expect(store.context == response.context)
    }
}

struct RecordedOutcomes: Decodable {
    let delegatesResponse: SessionDelegatesResponse
    let resumedDelegatesResponse: SessionDelegatesResponse
    let resumedOpenDelegatesResponse: SessionDelegatesResponse
}

/// agent/testdata/subagentwire/outcomes.json, recorded by the Go tests.
func recordedOutcomes() throws -> RecordedOutcomes {
    try JSONDecoder().decode(RecordedOutcomes.self, from: RepositoryFiles.data("agent/testdata/subagentwire/outcomes.json"))
}
