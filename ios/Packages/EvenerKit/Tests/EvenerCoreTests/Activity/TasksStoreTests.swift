import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/taskPanelState.test.ts.

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct TasksStoreTests {
    let hub = FakeActivityHub()
    let clock = ManualClock()

    func task(_ id: Int) -> WireTask {
        WireTask(id: id, type: .implement, description: "task \(id)", status: .open)
    }

    func store() -> TasksStore {
        TasksStore(hub: hub, ref: activityRef, threadId: "thread-1", clock: clock)
    }

    @Test func taskDetailStaysLiveWhenTheListLeavesAndStopsAfterBothClose() async {
        var version = 1
        hub.on(.evenerTasksList) { [self] _ in TaskListResponse(data: [task(version)]) }
        let store = store()
        let list = store.observe()
        let detail = store.observe()
        await eventually { store.tasks?.map(\.id) == [1] }
        #expect(hub.count(.evenerTasksList) == 1)

        list.release()
        list.release()
        version = 2
        let update = ActivityNotification.taskUpdated(TaskUpdatedParams(threadId: "thread-1", ref: activityRef))
        hub.emit(update)
        await eventually { store.tasks?.map(\.id) == [2] }
        detail.release()
        hub.emit(update)
        await settle()
        #expect(hub.count(.evenerTasksList) == 2)
    }

    @Test func retiringTheThreadDropsItsOutstandingReadAndIgnoresLateViews() async {
        let pending = Held<TaskListResponse>()
        hub.on(.evenerTasksList) { _ in try await pending.value() }
        let store = store()
        let view = store.observe()
        await eventually { pending.entered == 1 }
        store.dispose()
        let lateView = store.observe()
        view.release()
        pending.resolve(TaskListResponse(data: [task(1)]))
        await store.refresh().value
        #expect(hub.count(.evenerTasksList) == 1)
        #expect(store.tasks == nil)
        #expect(!store.loading)
        lateView.release()
    }

    @Test func aListThatFailedBeforeTheFirstConnectionReadsOnceItConnects() async {
        hub.isConnected = false
        var connected = false
        hub.on(.evenerTasksList) { [self] _ in
            if !connected { throw HubConnectionError.notConnected }
            return TaskListResponse(data: [task(1)])
        }
        let store = store()
        let observation = store.observe()
        await eventually { store.failure != nil && !store.loading }
        connected = true
        hub.isConnected = true
        hub.emit(.connected(generation: 1))
        await eventually { store.tasks?.map(\.id) == [1] }
        #expect(store.failure == nil)
        observation.release()
    }

    @Test func aFailedReadRetriesByItselfWithBackoffWhileWatched() async {
        var fail = true
        hub.on(.evenerTasksList) { [self] _ in
            if fail { throw TransientError() }
            return TaskListResponse(data: [task(1)])
        }
        let store = store()
        let observation = store.observe()
        await eventually { store.failure != nil && !store.loading }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { hub.count(.evenerTasksList) == 2 && !store.loading }
        #expect(store.failure != nil)
        fail = false
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2) - .milliseconds(1))
        await settle()
        #expect(hub.count(.evenerTasksList) == 2)
        clock.advance(by: .milliseconds(1))
        await eventually { store.tasks?.map(\.id) == [1] }
        #expect(store.failure == nil)
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerTasksList) == 3)
        observation.release()
    }

    @Test func stoppingCancelsAPendingRetryAndUnsupportedNeverRetries() async {
        hub.on(.evenerTasksList) { _ in throw TransientError() }
        let store = store()
        let observation = store.observe()
        await eventually { store.failure != nil && !store.loading }
        await clock.waitForSleeper()
        observation.release()
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerTasksList) == 1)

        hub.on(.evenerTasksList) { _ in throw wireError(.actionUnavailable, code: -32014) }
        let unsupported = self.store()
        let unsupportedObservation = unsupported.observe()
        await eventually { unsupported.unsupported && !unsupported.loading }
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerTasksList) == 2)
        unsupportedObservation.release()
    }

    @Test(arguments: [[], [1]])
    func keepsTheListAcrossAFailureUntilARetrySucceeds(_ ids: [Int]) async {
        var fail = false
        hub.on(.evenerTasksList) { [self] _ in
            if fail { throw TransientError() }
            return TaskListResponse(data: ids.map(task))
        }
        let store = store()
        await store.refresh().value
        #expect(store.tasks?.map(\.id) == ids)
        #expect(hub.sent(.evenerTasksList).map(\.ref) == [activityRef])
        fail = true
        await store.refresh().value
        #expect(store.tasks?.map(\.id) == ids)
        #expect(store.failure == .unreadable)
        fail = false
        await store.refresh().value
        #expect(store.failure == nil)
        #expect(!store.loading)
    }

    @Test func nullDataIsUnsupportedAndAnEmptyArrayIsAnEmptyList() async {
        var data: [WireTask]? = nil
        hub.on(.evenerTasksList) { _ in TaskListResponse(data: data) }
        let store = store()
        await store.refresh().value
        #expect(store.unsupported)
        #expect(store.tasks == nil)
        data = []
        await store.refresh().value
        #expect(!store.unsupported)
        #expect(store.tasks == [])
    }

    @Test func anActionUnavailableRefusalIsUnsupportedNotAFailure() async {
        hub.on(.evenerTasksList) { _ in throw wireError(.actionUnavailable, code: -32014) }
        let store = store()
        await store.refresh().value
        #expect(store.unsupported)
        #expect(store.failure == nil)
    }

    @Test func overlappingRefreshesCoalesceIntoOneFollowUpRead() async {
        let first = Held<TaskListResponse>()
        hub.on(.evenerTasksList) { [hub, self] _ in
            hub.count(.evenerTasksList) == 1 ? try await first.value() : TaskListResponse(data: [task(2)])
        }
        let store = store()
        let run = store.refresh()
        await eventually { first.entered == 1 }
        store.refresh()
        store.refresh()
        first.resolve(TaskListResponse(data: [task(1)]))
        await run.value
        #expect(hub.count(.evenerTasksList) == 2)
        #expect(store.tasks?.map(\.id) == [2])
    }

    @Test func watchingRereadsOnTaskUpdatesAndResyncsForThisSessionOnly() async {
        hub.on(.evenerTasksList) { [self] _ in TaskListResponse(data: [task(1)]) }
        let store = store()
        let observation = store.observe()
        await eventually { hub.count(.evenerTasksList) == 1 && !store.loading }
        hub.emit(.taskUpdated(TaskUpdatedParams(threadId: "thread-1", ref: activityRef)))
        await eventually { hub.count(.evenerTasksList) == 2 && !store.loading }
        hub.emit(.resync(ThreadResyncParams(threadId: "thread-1", ref: activityRef)))
        await eventually { hub.count(.evenerTasksList) == 3 && !store.loading }
        hub.emit(.taskUpdated(TaskUpdatedParams(threadId: "other-thread", ref: activityRef)))
        hub.emit(.taskUpdated(TaskUpdatedParams(threadId: "thread-1", ref: "remote:other")))
        hub.emit(.connected(generation: 1))
        await settle()
        #expect(hub.count(.evenerTasksList) == 3)
        hub.emit(.connected(generation: 2))
        await eventually { hub.count(.evenerTasksList) == 4 }
        observation.release()
        hub.emit(.taskUpdated(TaskUpdatedParams(threadId: "thread-1", ref: activityRef)))
        await settle()
        #expect(hub.count(.evenerTasksList) == 4)
    }
}
