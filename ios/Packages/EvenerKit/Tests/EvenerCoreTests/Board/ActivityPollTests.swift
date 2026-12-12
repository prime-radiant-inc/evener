import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of `mobile-native/src/board/activityPoll.test.ts`, on a clock the
/// test moves by hand.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ActivityPollTests {
    let calls = PendingCalls<Void, ActivityReadResponse>()
    let clock = ManualClock()

    final class Counter {
        var value = 0
    }

    let told = Counter()

    func makePoll() -> ActivityPoll {
        ActivityPoll(read: { [calls] in try await calls.handler(()) }, clock: clock, onChange: { [told] in told.value += 1 })
    }

    func read(_ refs: String..., quietForMs: Int? = nil) -> ActivityReadResponse {
        ActivityReadResponse(
            sessions: refs.map {
                SessionActivity(ref: $0, minutes: [0, 1, 2, 3, 4, 5, 6], runningSubagents: 0, quietForMs: quietForMs)
            })
    }

    func tick() async {
        await clock.waitForSleeper()
        clock.advance(by: ActivityPoll.interval)
    }

    @Test func doesNothingUntilStarted() async {
        _ = makePoll()
        await settle()
        #expect(calls.count == 0)
    }

    @Test func pollsAtOnceThenEveryInterval() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        await tick()
        await until { calls.count == 2 }
        // A second start while running adds no second loop.
        poll.start()
        await tick()
        await until { calls.count == 3 }
        await settle()
        #expect(calls.count == 3)
        poll.stop()
        calls.drain()
    }

    @Test func readsBackTheActivityByRefAndTellsTheOwner() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        calls.resolve(0, read("a", "b"))
        await until { poll.activity("a") != nil }
        #expect(poll.activity("b")?.minutes.count == 7)
        #expect(poll.activity("c") == nil)
        #expect(told.value >= 1)
        #expect(poll.sinceFreshRead == .zero)
        poll.stop()
    }

    @Test func keepsOnlyTheNewestPollsAnswer() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        await tick()
        await until { calls.count == 2 }
        calls.resolve(1, read("new"))
        await until { poll.activity("new") != nil }
        calls.resolve(0, read("old"))
        await settle()
        #expect(poll.activity("old") == nil)
        #expect(poll.activity("new") != nil)
        poll.stop()
    }

    @Test func discardsAnAnswerThatLandsAfterStop() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        poll.stop()
        calls.resolve(0, read("a"))
        await settle()
        #expect(poll.activity("a") == nil)
    }

    @Test func stopsForGoodOnMethodNotFound() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        calls.reject(0, WireCallError(code: WireErrorCodes.methodNotFound, message: "", data: nil))
        await until { !poll.supported }
        #expect(told.value >= 1)
        poll.start()
        await settle()
        #expect(calls.count == 1)
    }

    @Test func aMethodNotFoundAfterStopOrSupersededDisablesNothing() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        poll.stop()
        calls.reject(0, WireCallError(code: WireErrorCodes.methodNotFound, message: "", data: nil))
        await settle()
        #expect(poll.supported)
        poll.start()
        await until { calls.count == 2 }
        await tick()
        await until { calls.count == 3 }
        calls.resolve(2, read("a"))
        await until { poll.activity("a") != nil }
        calls.reject(1, WireCallError(code: WireErrorCodes.methodNotFound, message: "", data: nil))
        await settle()
        #expect(poll.supported)
        poll.stop()
    }

    @Test func retriesAnyOtherFailureAtTheNextTick() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        calls.reject(0, HubConnectionError.timedOut)
        await settle()
        #expect(poll.supported)
        await tick()
        await until { calls.count == 2 }
        calls.resolve(1, read("a"))
        await until { poll.activity("a") != nil }
        poll.stop()
    }

    // A read older than two intervals counts as none, so a hub that stopped
    // answering never reads as quiet or stuck from staleness alone.
    @Test func aReadAgesOutAfterTwoIntervals() async {
        let poll = makePoll()
        poll.start()
        await until { calls.count == 1 }
        calls.resolve(0, read("a"))
        await until { poll.activity("a") != nil }
        await tick()
        await until { calls.count == 2 }
        #expect(poll.sinceFreshRead == ActivityPoll.interval)
        #expect(poll.activity("a") != nil)
        await tick()
        await until { calls.count == 3 }
        #expect(poll.sinceFreshRead == nil)
        #expect(poll.activity("a") == nil)
        poll.stop()
        calls.drain()
    }
}
