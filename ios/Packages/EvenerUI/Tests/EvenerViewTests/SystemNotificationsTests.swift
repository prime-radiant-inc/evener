import Foundation
import Synchronization
import Testing
import UserNotifications
@testable import EvenerCore
@testable import EvenerUI

/// What the app asks of the system's notification center, and when. Removing
/// pending requests returns only once the system has answered, which can take
/// any length of time.
@MainActor
@Suite struct SystemNotificationsTests {
    private let center = StubCenter.make()
    private let event = SessionEvent(
        identity: SessionEventID(hub: UUID(), ref: "local:s", cause: "1"), kind: .stopped,
        state: .idle, title: "", detail: nil, row: nil)

    @Test func aRemovalTheSystemHasNotAnsweredLeavesTheMainActorFree() async {
        let notifications = SystemNotifications(center: center)
        notifications.withdraw(["a"])
        await center.system.reached(.removing)
        // Only the main actor gets here to answer: a removal holding it
        // waits until it gives up.
        center.system.answerRemovals()
        await notifications.flush()
        #expect(center.system.steps == [.removing, .removed, .cleared])
    }

    /// A withdrawal that did not wait would run beside the answer to the
    /// post, and sometimes after it. Enough rounds show it out of order.
    @Test func aWithdrawalWaitsForThePostItWithdraws() async {
        for _ in 0..<50 {
            let center = StubCenter.make()
            let notifications = SystemNotifications(center: center)
            center.system.answerRemovals()
            notifications.post(event)
            notifications.withdraw([event.id])
            await center.system.reached(.adding)
            center.system.answerAdd()
            await notifications.flush()
            #expect(center.system.steps == [.adding, .added, .removing, .removed, .cleared])
        }
    }

    @Test func aFlushWaitsForAWithdrawal() async {
        let notifications = SystemNotifications(center: center)
        notifications.withdraw(["a"])
        let flush = Task {
            await notifications.flush()
            center.system.record(.flushed)
        }
        await center.system.reached(.removing)
        center.system.answerRemovals()
        await flush.value
        #expect(center.system.steps == [.removing, .removed, .cleared, .flushed])
    }

    @Test func whatIsOnShowIsReadAfterAWithdrawal() async {
        let notifications = SystemNotifications(center: center)
        notifications.withdraw(["a"])
        let read = Task { await notifications.delivered() }
        await center.system.reached(.removing)
        center.system.answerRemovals()
        _ = await read.value
        #expect(center.system.steps == [.removing, .removed, .cleared, .read])
    }
}

/// The system behind a `StubCenter`: it answers a post or a removal when the
/// test says so, and keeps what happened in order.
private final class StubSystem: Sendable {
    enum Step: Sendable {
        case adding, added, removing, removed, gaveUp, cleared, read, flushed
    }

    private struct State {
        var steps: [Step] = []
        var waiting: [(Step, CheckedContinuation<Void, Never>)] = []
        var add: (@Sendable () -> Void)?
    }

    private let state = Mutex(State())
    private let removals = DispatchSemaphore(value: 0)

    var steps: [Step] { state.withLock { $0.steps } }

    func record(_ step: Step) {
        let ready = state.withLock { state in
            state.steps.append(step)
            let ready = state.waiting.filter { $0.0 == step }
            state.waiting.removeAll { $0.0 == step }
            return ready.map(\.1)
        }
        ready.forEach { $0.resume() }
    }

    func reached(_ step: Step) async {
        await withCheckedContinuation { continuation in
            let already = state.withLock { state in
                if state.steps.contains(step) { return true }
                state.waiting.append((step, continuation))
                return false
            }
            if already { continuation.resume() }
        }
    }

    func add(_ done: @escaping @Sendable () -> Void) {
        state.withLock { $0.add = done }
        record(.adding)
    }

    func answerAdd() {
        record(.added)
        state.withLock { $0.add.take() }?()
    }

    func answerRemovals() { removals.signal() }

    /// Holds the calling thread, as the system does, until the removal is
    /// answered. It gives up in the end, so a test that cannot answer fails
    /// instead of hanging.
    func remove() {
        record(.removing)
        record(removals.wait(timeout: .now() + 20) == .success ? .removed : .gaveUp)
    }
}

/// A notification center that asks a `StubSystem` in place of iOS.
private final class StubCenter: UNUserNotificationCenter, @unchecked Sendable {
    // Set once, in `make`, before anything else can see the center.
    private(set) var system: StubSystem!

    /// The framework offers no initializer, so the instance is allocated
    /// without one. Its memory starts zeroed, which leaves `system` nil.
    /// Nothing may reach the framework's own methods, which would find no
    /// state: a test that needs another member overrides it here.
    static func make() -> StubCenter {
        let center = class_createInstance(StubCenter.self, 0) as! StubCenter
        center.system = StubSystem()
        return center
    }

    override var delegate: (any UNUserNotificationCenterDelegate)? {
        get { nil }
        set {}
    }

    override func setNotificationCategories(_ categories: Set<UNNotificationCategory>) {}

    override func add(
        _ request: UNNotificationRequest, withCompletionHandler completionHandler: (@Sendable ((any Error)?) -> Void)?
    ) {
        system.add { completionHandler?(nil) }
    }

    override func removePendingNotificationRequests(withIdentifiers identifiers: [String]) {
        system.remove()
    }

    override func removeDeliveredNotifications(withIdentifiers identifiers: [String]) {
        system.record(.cleared)
    }

    override func getDeliveredNotifications(completionHandler: @escaping @Sendable ([UNNotification]) -> Void) {
        system.record(.read)
        completionHandler([])
    }
}
