@testable import AppWire
import Synchronization

/// A clock that only moves when a test moves it. Sleepers wake when the test
/// advances past their deadline, and a test can wait until something has gone
/// to sleep for a particular deadline before it advances.
final class ManualClock: ConnectionClock {
    private struct Sleeper {
        let deadline: Duration
        let continuation: CheckedContinuation<Void, any Error>
    }

    private struct Watcher {
        let id: ObjectIdentifier
        let deadline: Duration
        let continuation: CheckedContinuation<Void, Never>
    }

    private struct State {
        var now: Duration = .zero
        var nextID = 0
        var sleepers: [Int: Sleeper] = [:]
        var cancelled: Set<Int> = []
        var watchers: [Watcher] = []
    }

    private let state = Mutex(State())

    func now() -> Duration {
        state.withLock { $0.now }
    }

    func sleep(until deadline: Duration) async throws {
        let id = state.withLock { state -> Int in
            state.nextID += 1
            return state.nextID
        }
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                let (resumeNow, cancelled, woken) = state.withLock {
                    state -> (Bool, Bool, [CheckedContinuation<Void, Never>]) in
                    if state.cancelled.remove(id) != nil { return (false, true, []) }
                    if deadline <= state.now { return (true, false, []) }
                    state.sleepers[id] = Sleeper(deadline: deadline, continuation: continuation)
                    let matching = state.watchers.filter { $0.deadline == deadline }
                    state.watchers.removeAll { $0.deadline == deadline }
                    return (false, false, matching.map(\.continuation))
                }
                if cancelled { continuation.resume(throwing: CancellationError()) }
                if resumeNow { continuation.resume() }
                for watcher in woken { watcher.resume() }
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

    /// Moves time to `instant` and wakes every sleeper whose deadline it reached.
    func advance(to instant: Duration) {
        let due = state.withLock { state -> [Sleeper] in
            state.now = max(state.now, instant)
            let due = state.sleepers.filter { $0.value.deadline <= state.now }
            for key in due.keys { state.sleepers.removeValue(forKey: key) }
            return due.values.sorted { $0.deadline < $1.deadline }
        }
        for sleeper in due { sleeper.continuation.resume() }
    }

    /// Returns once something is asleep until exactly `deadline`, or when the
    /// waiting task is cancelled.
    func waitForSleeper(until deadline: Duration) async {
        await cancellableWait(
            cancelledValue: (),
            register: { id, continuation in
                state.withLock { state -> Void? in
                    if state.sleepers.values.contains(where: { $0.deadline == deadline }) { return () }
                    state.watchers.append(Watcher(id: id, deadline: deadline, continuation: continuation))
                    return nil
                }
            },
            unregister: { [self] id in
                state.withLock { state in
                    guard let index = state.watchers.firstIndex(where: { $0.id == id }) else { return nil }
                    return state.watchers.remove(at: index).continuation
                }
            }
        )
    }

    /// Waits for a sleeper at `deadline`, then advances to it.
    func advanceWhenSleeping(until deadline: Duration) async {
        await waitForSleeper(until: deadline)
        advance(to: deadline)
    }
}
