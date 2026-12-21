import Foundation
import Observation
import Synchronization
import Testing
@testable import EvenerCore

/// The shared test helpers themselves: a wait that cannot hang a run, and a
/// clock that moves only when told to.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct TestSupportTests {
    @MainActor
    @Observable
    final class Flag {
        var raised = false
    }

    // MARK: eventually

    @Test func eventuallyReturnsOnceAnObservedValueMakesTheConditionHold() async {
        let flag = Flag()
        Task { flag.raised = true }
        await eventually { flag.raised }
        #expect(flag.raised)
    }

    @Test func eventuallyGivesUpAtItsBackstopAndReportsTheWaitThatFailed() async {
        let wait = "a flag nobody raises"
        let asked = SourceLocation(fileID: #fileID, filePath: #filePath, line: 4242, column: 7)
        await withKnownIssue {
            await eventually(
                wait, backstop: .milliseconds(20), fileID: asked.fileID, filePath: asked.filePath, line: asked.line,
                column: asked.column
            ) { false }
        } matching: { issue in
            // The report carries the caller's own name for the wait and
            // points at the line that asked.
            issue.sourceLocation == asked && issue.comments.contains { $0.rawValue.contains(wait) }
        }
    }

    @Test func eventuallyReportsAConditionThatCameToHoldUnobserved() async {
        // Not observable: nothing tells the wait when it changes.
        final class Unobserved { var raised = false }
        let flag = Unobserved()
        Task { flag.raised = true }
        await withKnownIssue {
            await eventually(backstop: .milliseconds(20)) { flag.raised }
        }
        #expect(flag.raised)
    }

    @Test func eventuallyEndsAndReportsTheWaitWhenItsTaskIsCancelled() async {
        let wait = "a flag nobody raises"
        await withKnownIssue {
            // No backstop: as in a test with a time limit, only cancellation
            // ends the wait.
            let waiting = Task { await eventually(wait, backstop: nil) { false } }
            waiting.cancel()
            await waiting.value
        } matching: { issue in
            issue.comments.contains { $0.rawValue.contains(wait) }
        }
    }

    // MARK: until

    @Test func untilWaitsOutWorkThatFinishesOffTheMainActorAfterManyYields() async {
        let done = Mutex(false)
        Task.detached {
            try? await Task.sleep(for: .milliseconds(300))
            done.withLock { $0 = true }
        }
        await until { done.withLock { $0 } }
        #expect(done.withLock { $0 })
    }

    @Test func untilEndsAndReportsAtItsCallerWhenItsTaskIsCancelled() async {
        let asked = #_sourceLocation
        await withKnownIssue {
            let waiting = Task { @MainActor in await until({ false }, sourceLocation: asked) }
            waiting.cancel()
            await waiting.value
        } matching: { issue in
            issue.sourceLocation == asked
        }
    }

    @Test func untilGivesUpAtItsBackstopAndReportsAtItsCaller() async {
        let asked = #_sourceLocation
        await withKnownIssue {
            await until({ false }, backstop: .milliseconds(20), sourceLocation: asked)
        } matching: { issue in
            issue.sourceLocation == asked
        }
    }

    // MARK: ManualClock

    @Test func aSleeperWakesOnlyWhenTimeReachesItsDeadline() async throws {
        let clock = ManualClock()
        let woke = Flag()
        let sleeper = Task {
            try await clock.sleep(until: .seconds(10))
            woke.raised = true
        }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(9))
        #expect(clock.now() == .seconds(9))
        #expect(clock.sleeperCount == 1)
        #expect(!woke.raised)
        clock.advance(by: .seconds(1))
        try await sleeper.value
        #expect(woke.raised)
        #expect(clock.sleeperCount == 0)
    }

    @Test func oneAdvanceWakesEverySleeperItReachesAndNoOther() async throws {
        let clock = ManualClock()
        let woken = Woken()
        let sleepers = [3, 1, 2, 9].map { seconds in
            Task {
                try await clock.sleep(until: .seconds(seconds))
                woken.deadlines.insert(seconds)
            }
        }
        await clock.waitForSleepers(4)
        clock.advance(by: .seconds(3))
        for sleeper in sleepers.dropLast() { try await sleeper.value }
        #expect(woken.deadlines == [1, 2, 3])
        #expect(clock.sleeperCount == 1)
        sleepers.last?.cancel()
        await #expect(throws: CancellationError.self) { try await sleepers.last?.value }
    }

    @Test func aDeadlineAlreadyReachedDoesNotSleep() async throws {
        let clock = ManualClock()
        clock.advance(by: .seconds(5))
        try await clock.sleep(until: .seconds(5))
        try await clock.sleep(for: .zero)
        #expect(clock.sleeperCount == 0)
    }

    @Test func aCancelledSleeperThrowsAndLeavesTheClock() async {
        let clock = ManualClock()
        let sleeper = Task { try await clock.sleep(for: .seconds(1)) }
        await clock.waitForSleeper()
        sleeper.cancel()
        await #expect(throws: CancellationError.self) { try await sleeper.value }
        #expect(clock.sleeperCount == 0)
    }

    @Test func waitingForASleeperWaitsUntilOneArrives() async throws {
        let clock = ManualClock()
        let arrived = Flag()
        let waiter = Task {
            await clock.waitForSleeper()
            arrived.raised = true
        }
        for _ in 0..<20 { await Task.yield() }
        #expect(!arrived.raised)
        let sleeper = Task { try await clock.sleep(for: .seconds(1)) }
        await waiter.value
        #expect(arrived.raised)
        clock.advance(by: .seconds(1))
        try await sleeper.value
    }

    @Test func waitingForASleeperEndsWhenItsTaskIsCancelled() async {
        let clock = ManualClock()
        let waiter = Task { await clock.waitForSleeper() }
        waiter.cancel()
        await waiter.value
        #expect(clock.sleeperCount == 0)
    }

    @Test func wallTimeMovesWithTheClock() {
        let start = Date(timeIntervalSince1970: 1_000)
        let clock = ManualClock(wallStart: start)
        #expect(clock.wallTime() == start)
        clock.advance(by: .milliseconds(1500))
        #expect(clock.wallTime() == start.addingTimeInterval(1.5))
    }

    @MainActor
    final class Woken {
        var deadlines: Set<Int> = []
    }
}
