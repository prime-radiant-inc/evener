import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// The stop sequence of mobile-native/src/subagents/SubagentPanel.tsx.

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct DelegateStopTests {
    let hub = activityHub()
    let subscriptions = FakeSubscriptions()

    func coordinator(threadId: String = "thread-now", canStop: Bool = true) -> ThreadReadResponse {
        var thread = WireThread(id: threadId)
        thread.evener.capabilities.stopSubagent = canStop
        return ThreadReadResponse(thread: thread)
    }

    func store() -> SessionActivityStore {
        SessionActivityStore(hub: hub, subscriptions: subscriptions, ref: activityRef, scope: .subtree, clock: ManualClock())
    }

    @Test func readsTheCoordinatorAsItIsNowThenStopsUnderThatThread() async {
        hub.on(.threadRead) { [self] _ in coordinator() }
        hub.on(.evenerDelegateStop) { _ in DelegateStopResponse(outcome: .stopping) }
        let result = await store().stopDelegate("dlg-1")
        #expect(result == .stopping)
        #expect(hub.calls.map(\.method) == [WireMethod.threadRead.name, WireMethod.evenerDelegateStop.name])
        let read = hub.sent(.threadRead).first
        #expect(read?.ref == activityRef)
        #expect(read?.includeTurns == false)
        #expect(read?.subscribe == false)
        let stop = hub.sent(.evenerDelegateStop).first
        #expect(stop?.ref == activityRef)
        #expect(stop?.threadId == "thread-now")
        #expect(stop?.delegateId == "dlg-1")
    }

    @Test func aDelegateAlreadyFinishingRereadsTheDelegates() async {
        hub.on(.threadRead) { [self] _ in coordinator() }
        hub.on(.evenerDelegateStop) { _ in DelegateStopResponse(outcome: .notRunning) }
        #expect(await store().stopDelegate("dlg-1") == .notRunning)
        #expect(hub.count(.evenerThreadDelegatesList) == 1)
    }

    @Test func anUnknownDelegateRereadsTheDelegates() async {
        hub.on(.threadRead) { [self] _ in coordinator() }
        hub.on(.evenerDelegateStop) { _ in throw wireError(.resourceNotFound) }
        #expect(await store().stopDelegate("dlg-1") == .notFound)
        #expect(hub.count(.evenerThreadDelegatesList) == 1)
    }

    @Test func aHubThatCannotStopDirectlySaysSoWithoutAsking() async {
        hub.on(.threadRead) { [self] _ in coordinator(canStop: false) }
        #expect(await store().stopDelegate("dlg-1") == .unsupported)
        #expect(hub.count(.evenerDelegateStop) == 0)
        hub.on(.threadRead) { [self] _ in coordinator() }
        hub.on(.evenerDelegateStop) { _ in throw wireError(.methodNotFound, code: -32601) }
        #expect(await store().stopDelegate("dlg-1") == .unsupported)
    }

    @Test func otherFailuresAreReported() async {
        hub.on(.threadRead) { _ in throw TransientError() }
        #expect(await store().stopDelegate("dlg-1") == .failed(.unreadable))
        hub.on(.threadRead) { [self] _ in coordinator() }
        let refusal = wireError(.conflict, code: -32013)
        hub.on(.evenerDelegateStop) { _ in throw refusal }
        #expect(await store().stopDelegate("dlg-1") == .failed(.hub(refusal)))
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HubSessionActivityEventsTests {
    @Test func forwardsGenerationsAndDecodesTheNotificationsActivityReads() async throws {
        let scripted = scriptedHub()
        let session = try HubSession(
            hub: savedHub(), client: ClientInfo(name: "evener-ios", version: "0.1.0"), dial: scripted.dialer,
            http: RecordingHTTPClient(), clock: ManualClock()
        )
        await session.start()
        var events = session.activityEvents().makeAsyncIterator()
        guard case .connected(let generation)? = await events.next() else {
            Issue.record("no connected event")
            return
        }
        #expect(generation == 1)
        #expect(session.isConnected)
        let socket = try #require(scripted.acceptedConnections.first)
        socket.deliver(#"{"method":"evener/noSuchThing","params":{}}"#)
        socket.deliver(#"{"method":"evener/thread/activity/changed","params":{"threadId":"t","ref":"r","sessionId":"s","resources":["jobs","someday"]}}"#)
        guard case .notification(.activityChanged(let params))? = await events.next() else {
            Issue.record("the activity invalidation was not decoded")
            return
        }
        #expect(params.ref == "r")
        #expect(params.resources == [.jobs, SessionActivityResource(rawValue: "someday")])
        await session.close()
    }
}
