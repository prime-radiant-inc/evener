import AppWire
import EvenerCore
import Foundation
import Synchronization

/// A clock that only moves when a test moves it. Sleepers wake when the test
/// advances past their deadline, and a test can wait until something has gone
/// to sleep before it advances. Wall time moves with the monotonic time from
/// `wallStart`.
///
/// A connected `HubConnection` always sleeps on its clock (its heartbeat,
/// each call's deadline), so a store test that counts or waits for sleepers
/// gives its session a separate `connectionClock` and keeps this timeline to
/// the store.
final class ManualClock: SessionClock {
    private struct Sleeper {
        let deadline: Duration
        let continuation: CheckedContinuation<Void, any Error>
    }

    private struct Watcher {
        let id: Int
        /// How many sleepers this watcher waits for.
        let count: Int
        let continuation: CheckedContinuation<Void, Never>
    }

    private struct State {
        var now: Duration = .zero
        var nextID = 0
        var sleepers: [Int: Sleeper] = [:]
        var cancelled: Set<Int> = []
        var watchers: [Watcher] = []
        var cancelledWatchers: Set<Int> = []
    }

    private let state = Mutex(State())
    let wallStart: Date

    init(wallStart: Date = Date(timeIntervalSince1970: 1_800_000_000)) {
        self.wallStart = wallStart
    }

    func now() -> Duration {
        state.withLock { $0.now }
    }

    func wallTime() -> Date {
        let elapsed = now().components
        return wallStart.addingTimeInterval(Double(elapsed.seconds) + Double(elapsed.attoseconds) / 1e18)
    }

    private func nextID() -> Int {
        state.withLock { state in
            state.nextID += 1
            return state.nextID
        }
    }

    func sleep(until deadline: Duration) async throws {
        let id = nextID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                let (resumeNow, cancelled, woken) = state.withLock {
                    state -> (Bool, Bool, [CheckedContinuation<Void, Never>]) in
                    if state.cancelled.remove(id) != nil { return (false, true, []) }
                    if deadline <= state.now { return (true, false, []) }
                    state.sleepers[id] = Sleeper(deadline: deadline, continuation: continuation)
                    let satisfied = state.watchers.filter { $0.count <= state.sleepers.count }
                    state.watchers.removeAll { $0.count <= state.sleepers.count }
                    return (false, false, satisfied.map(\.continuation))
                }
                if cancelled { continuation.resume(throwing: CancellationError()) }
                if resumeNow { continuation.resume() }
                for waiter in woken { waiter.resume() }
            }
        } onCancel: {
            let sleeper = state.withLock { state -> Sleeper? in
                if let sleeper = state.sleepers.removeValue(forKey: id) { return sleeper }
                state.cancelled.insert(id)
                return nil
            }
            sleeper?.continuation.resume(throwing: CancellationError())
        }
    }

    /// Moves time forward by `interval` and wakes every sleeper it reached.
    func advance(by interval: Duration) {
        let due = state.withLock { state -> [Sleeper] in
            state.now += interval
            let due = state.sleepers.filter { $0.value.deadline <= state.now }
            for key in due.keys { state.sleepers.removeValue(forKey: key) }
            return due.values.sorted { $0.deadline < $1.deadline }
        }
        for sleeper in due { sleeper.continuation.resume() }
    }

    /// Whether a task is asleep on this clock until exactly `deadline`.
    func hasSleeper(until deadline: Duration) -> Bool {
        state.withLock { $0.sleepers.values.contains { $0.deadline == deadline } }
    }

    /// How many tasks are asleep on this clock now.
    var sleeperCount: Int {
        state.withLock { $0.sleepers.count }
    }

    /// Returns once at least one task is asleep on this clock, or when the
    /// waiting task is cancelled.
    func waitForSleeper() async {
        await waitForSleepers(1)
    }

    /// Returns once at least `count` tasks are asleep on this clock, or when
    /// the waiting task is cancelled, so a wait for a sleeper that never
    /// comes ends at the test's time limit instead of hanging the run.
    func waitForSleepers(_ count: Int) async {
        let id = nextID()
        await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
                let finished = state.withLock { state -> Bool in
                    if state.cancelledWatchers.remove(id) != nil || state.sleepers.count >= count { return true }
                    state.watchers.append(Watcher(id: id, count: count, continuation: continuation))
                    return false
                }
                if finished { continuation.resume() }
            }
        } onCancel: {
            let watcher = state.withLock { state -> Watcher? in
                if let index = state.watchers.firstIndex(where: { $0.id == id }) {
                    return state.watchers.remove(at: index)
                }
                state.cancelledWatchers.insert(id)
                return nil
            }
            watcher?.continuation.resume()
        }
    }
}
