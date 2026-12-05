import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of `mobile-native/src/board/hubSeen.test.ts`: which rows the hub
/// decides, the pending marks that show at once, and the one-at-a-time
/// seen/set calls. Connections are named by their generation.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HubSeenMarksTests {
    let calls = PendingCalls<[SessionSeenMark], Void>()
    let t: Int64 = 1_790_424_000_000

    final class Counter {
        var value = 0
    }

    let told = Counter()

    func makeMarks() -> HubSeenMarks {
        HubSeenMarks(send: calls.handler, onChange: { [told] in told.value += 1 })
    }

    /// `t` is 2026-09-26T12:00:00Z; the tests stay within a second of it.
    func iso(_ ms: Int64) -> String {
        let offset = ms - t
        precondition(abs(offset) < 1000)
        return offset >= 0
            ? String(format: "2026-09-26T12:00:00.%03dZ", Int32(offset))
            : String(format: "2026-09-26T11:59:59.%03dZ", Int32(1000 + offset))
    }

    func ended(_ ref: String, _ at: Int64, unseen: Bool, seenThrough: Int64? = nil) -> NavigationSessionSummary {
        NavFixture.session(ref) { row in
            row.live = true
            row.turnEndedAt = iso(at)
            row.unseen = unseen
            row.seenThrough = seenThrough.map(iso)
        }
    }

    func sent(_ index: Int) -> [String] {
        (calls.params(index) ?? []).map { "\($0.ref)@\($0.seenThrough)" }
    }

    func mark(_ ref: String, _ through: Int64) -> String {
        "\(ref)@\(through)"
    }

    // MARK: Which rows the hub decides

    @Test func theHubDecidesARowWithATurnEnd() {
        let marks = makeMarks()
        #expect(marks.isSeenOnHub(NavFixture.session("a")) == nil)
        #expect(marks.isSeenOnHub(NavFixture.session("a") { $0.turnEndedAt = "not a time"; $0.unseen = true }) == nil)
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == false)
        #expect(marks.isSeenOnHub(ended("a", t, unseen: false)) == true)
    }

    // MARK: Pending marks

    @Test func showsASeenMarkAtOnceUntilANewerTurnEnds() {
        let marks = makeMarks()
        marks.markSeen([("a", t)])
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        #expect(marks.isSeenOnHub(ended("a", t - 1, unseen: true)) == true)
        #expect(marks.isSeenOnHub(ended("a", t + 1, unseen: true)) == false)
        #expect(marks.isSeenOnHub(ended("b", t, unseen: true)) == false)
        #expect(marks.isSeenOnHub(NavFixture.session("a")) == nil)
    }

    @Test func prunesAMarkOnceTheHubReadsSeenOrANewerTurnEnds() {
        let marks = makeMarks()
        marks.markSeen([("landed", t), ("newer", t), ("waiting", t)])
        let before = told.value
        marks.prune([ended("landed", t, unseen: false), ended("newer", t + 1, unseen: true), ended("waiting", t, unseen: true)])
        #expect(told.value > before)
        #expect(marks.isSeenOnHub(ended("landed", t, unseen: true)) == false)
        #expect(marks.isSeenOnHub(ended("newer", t, unseen: true)) == false)
        #expect(marks.isSeenOnHub(ended("waiting", t, unseen: true)) == true)
    }

    @Test func keepsAMarkWhoseRowsHaveNoReadableTurnEnd() {
        let marks = makeMarks()
        marks.markSeen([("seen", t)])
        let before = told.value
        marks.prune([NavFixture.session("seen"), NavFixture.session("seen") { $0.turnEndedAt = "not a time" }])
        #expect(told.value == before)
        #expect(marks.isSeenOnHub(ended("seen", t, unseen: true)) == true)
    }

    @Test func pruningThatDropsNothingTellsNoOne() {
        let marks = makeMarks()
        marks.markSeen([("a", t)])
        let before = told.value
        marks.prune([ended("a", t, unseen: true), ended("other", t, unseen: false)])
        #expect(told.value == before)
    }

    @Test func keepsAMotionMarkUntilTheHubsSeenThroughReachesIt() {
        let marks = makeMarks()
        marks.markSeen([("a", t + 5)])
        // The row reads seen, but its seen-through is short of the mark.
        marks.prune([ended("a", t, unseen: false, seenThrough: t)])
        #expect(marks.pendingSeenThrough("a") == t + 5)
        marks.prune([ended("a", t, unseen: false, seenThrough: t + 5)])
        #expect(marks.pendingSeenThrough("a") == nil)
    }

    @Test func anUnreadSetElsewhereAfterTheHubAnsweredWins() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        calls.resolve(0, ())
        await settle()
        let unread = ended("a", t, unseen: true, seenThrough: t)
        #expect(marks.isSeenOnHub(unread) == false)
        marks.prune([unread])
        #expect(marks.pendingSeenThrough("a") == nil)
    }

    // MARK: Sending

    @Test func sendsOneCallWithEveryMarkThenStopsOnceAcknowledged() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t), ("b", t - 5)])
        await until { calls.count == 1 }
        #expect(sent(0) == [mark("a", t), mark("b", t - 5)])
        calls.resolve(0, ())
        await settle()
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        marks.flush(connection: 1)
        await settle()
        #expect(calls.count == 1)
    }

    @Test func sendsOneCallAtATimeInTheOrderTheMarksWereMade() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        marks.markSeen([("a", t + 1)])
        marks.markSeen([("b", t)])
        await settle()
        #expect(calls.count == 1)
        calls.resolve(0, ())
        await until { calls.count == 2 }
        #expect(sent(0) == [mark("a", t)])
        #expect(sent(1) == [mark("a", t + 1), mark("b", t)])
        calls.resolve(1, ())
        await settle()
        #expect(calls.count == 2)
        #expect(marks.isSeenOnHub(ended("a", t + 1, unseen: true)) == true)
    }

    @Test func aMarkThatDoesNotAdvanceRecordsAndSendsNothing() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        marks.markSeen([("a", t)])
        marks.markSeen([("a", t - 1)])
        await until { calls.count == 1 }
        calls.resolve(0, ())
        await settle()
        marks.markSeen([("a", t)])
        await settle()
        #expect(calls.count == 1)
        #expect(told.value == 1)
        marks.markSeen([("a", t + 1)])
        await until { calls.count == 2 }
        #expect(sent(1) == [mark("a", t + 1)])
        calls.drain()
    }

    @Test func dropsARefusedCallsMarks() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        calls.reject(0, WireCallError(code: WireErrorCodes.invalidParams, message: "", data: nil))
        await until { marks.pendingSeenThrough("a") == nil }
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == false)
        marks.flush(connection: 1)
        await settle()
        #expect(calls.count == 1)
        marks.markSeen([("b", t)])
        await until { calls.count == 2 }
        calls.drain()
    }

    @Test func stopsSendingOnAConnectionWhoseHubHasNoSeenSet() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        calls.reject(0, WireCallError(code: WireErrorCodes.methodNotFound, message: "", data: nil))
        await until { marks.pendingSeenThrough("a") == nil }
        marks.markSeen([("b", t)])
        marks.flush(connection: 1)
        await settle()
        #expect(calls.count == 1)
        #expect(marks.isSeenOnHub(ended("b", t, unseen: true)) == true)
        // A new connection may reach an upgraded hub.
        marks.flush(connection: 2)
        await until { calls.count == 2 }
        #expect(sent(1) == [mark("b", t)])
        calls.drain()
    }

    @Test func keepsMarksWhenTheHubFailsForNow() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        calls.reject(0, WireCallError(code: -32603, message: "", data: nil))
        await settle()
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        #expect(calls.count == 1)
        marks.flush(connection: 1)
        await until { calls.count == 2 }
        calls.reject(1, HubConnectionError.connectionLost)
        await settle()
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        marks.flush(connection: 1)
        await until { calls.count == 3 }
        #expect((0..<3).map(sent) == Array(repeating: [mark("a", t)], count: 3))
        calls.drain()
    }

    @Test func sendsOverTheNewConnectionWhatAReplacedConnectionsHubRefused() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        marks.flush(connection: 2)
        calls.reject(0, WireCallError(code: WireErrorCodes.methodNotFound, message: "", data: nil))
        await until { calls.count == 2 }
        #expect(sent(1) == [mark("a", t)])
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        calls.drain()
    }

    @Test func sendsTheNewConnectionAMarkMadeWhileTheOldCallWasOut() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        marks.flush(connection: nil)
        marks.markSeen([("b", t)])
        marks.flush(connection: 2)
        calls.reject(0, HubConnectionError.connectionLost)
        await until { calls.count == 2 }
        #expect(sent(1) == [mark("a", t), mark("b", t)])
        calls.drain()
    }

    @Test func recordsMarksWithNoConnectionAndSendsThemOnceOneIsReady() async {
        let marks = makeMarks()
        marks.markSeen([("a", t)])
        marks.markSeen([("b", t - 1)])
        await settle()
        #expect(calls.count == 0)
        #expect(marks.isSeenOnHub(ended("a", t, unseen: true)) == true)
        marks.flush(connection: 1)
        await until { calls.count == 1 }
        #expect(sent(0) == [mark("a", t), mark("b", t - 1)])
        calls.drain()
    }

    @Test func sendsNothingAfterTheConnectionGoesAway() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", t)])
        await until { calls.count == 1 }
        marks.flush(connection: nil)
        marks.markSeen([("b", t)])
        calls.resolve(0, ())
        await settle()
        #expect(calls.count == 1)
    }

    @Test func putsAtMost500MarksInACall() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen((0...500).map { ("s\($0)", t) })
        await until { calls.count == 1 }
        #expect(calls.params(0)?.count == HubSeenMarks.maxMarksPerCall)
        calls.resolve(0, ())
        await until { calls.count == 2 }
        #expect(sent(1) == [mark("s500", t)])
        calls.drain()
    }

    @Test func neverSendsAMarkWithNothingToMarkThrough() async {
        let marks = makeMarks()
        marks.flush(connection: 1)
        marks.markSeen([("a", 0), ("b", -1)])
        await settle()
        #expect(calls.count == 0)
        #expect(told.value == 0)
    }
}
