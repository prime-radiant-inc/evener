import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/jobOutput.test.ts and
// mobile-native/src/subagents/useShellJobOutput.test.tsx, plus the web job
// log's older paging and pruned rebase.

private let page = JobOutputPage(
    offsetBytes: 91, bytesReturned: 9, totalBytes: 100, retainedStartBytes: 10, encoding: "utf8", data: "日本語"
)

private func with(_ change: (inout JobOutputPage) -> Void) -> JobOutputPage {
    var copy = page
    change(&copy)
    return copy
}

@Suite
struct JobOutputDecodingTests {
    @Test func preservesSourceOffsetsAndZeroBounds() {
        let decoded = decodeJobOutputPage(page)
        #expect(decoded?.bytes == [0xe6, 0x97, 0xa5, 0xe6, 0x9c, 0xac, 0xe8, 0xaa, 0x9e])
        #expect(decoded?.offsetBytes == 91)
        #expect(decoded?.retainedStartBytes == 10)
        #expect(decodeJobOutputPage(JobOutputPage(encoding: "utf8"))?.bytes == [])
    }

    @Test func acceptsExactSplitBytesWithoutRepairingThem() {
        let split = JobOutputPage(offsetBytes: 3, bytesReturned: 3, totalBytes: 6, encoding: "base64", data: "qWNk")
        #expect(decodeJobOutputPage(split)?.bytes == [0xa9, 0x63, 0x64])
    }

    @Test(arguments: [
        with { $0.bytesReturned = 8 },
        with { $0.offsetBytes = 92 },
        with { $0.retainedStartBytes = 92 },
        with { $0.retainedStartBytes = 101 },
        with { $0.offsetBytes = -1 },
        with { $0.encoding = "gzip" },
        with { $0.encoding = "" },
        with {
            $0.bytesReturned = 65537
            $0.totalBytes = 100_000
            $0.offsetBytes = 0
            $0.data = String(repeating: "a", count: 65537)
        },
    ])
    func rejectsFabricatedCountsAndInvalidBytes(_ malformed: JobOutputPage) {
        #expect(decodeJobOutputPage(malformed) == nil)
    }

    @Test(arguments: ["a", "YQ=", "YQ===", "YR==", "YWJ=", "YQ--", "YQ==\n", "====", "YQ==YQ=="])
    func rejectsNoncanonicalBase64(_ data: String) {
        let base64 = JobOutputPage(offsetBytes: 0, bytesReturned: 1, totalBytes: 1, encoding: "base64", data: data)
        #expect(decodeJobOutputPage(base64) == nil)
    }

    @Test func rejectsOversizedPayloadsEvenWhenTheCountIsShort() {
        #expect(decodeJobOutputPage(with {
            $0.encoding = "base64"
            $0.data = String(repeating: "AAAA", count: 22000)
        }) == nil)
        #expect(decodeJobOutputPage(with { $0.data = String(repeating: "😀", count: 20000) }) == nil)
        let full = JobOutputPage(
            bytesReturned: 65536, totalBytes: 65536, encoding: "utf8", data: String(repeating: "a", count: 65536)
        )
        #expect(decodeJobOutputPage(full)?.bytes.count == 65536)
    }

    @Test func decodesAstralBase64() {
        let emoji = JobOutputPage(bytesReturned: 4, totalBytes: 4, encoding: "base64", data: "8J+YgA==")
        let decoded = decodeJobOutputPage(emoji)
        #expect(decoded?.bytes == [0xf0, 0x9f, 0x98, 0x80])
        #expect(decodeJobOutputText(decoded?.bytes ?? []) == "😀")
    }

    @Test func reportsOriginalByteSpansForValidAndMalformedScalars() {
        let bytes: [UInt8] = [0x61, 0xc3, 0xa9, 0xf0, 0x9f, 0x98, 0x80, 0xff, 0xe2, 0x82, 0x62]
        var spans: [(Character, Range<Int>)] = []
        forEachJobOutputScalar(bytes) { character, span in
            spans.append((character, span))
            return true
        }
        #expect(spans.map(\.0) == ["a", "é", "😀", "\u{FFFD}", "\u{FFFD}", "b"])
        #expect(spans.map(\.1) == [0..<1, 1..<3, 3..<7, 7..<8, 8..<10, 10..<11])
        #expect(decodeJobOutputText(bytes) == "aé😀\u{FFFD}\u{FFFD}b")
    }

    @Test func stopsAfterTheScalarWhoseCallbackReturnsFalse() {
        var seen: [Character] = []
        forEachJobOutputScalar([0x61, 0xc3, 0xa9, 0x62, 0x63]) { character, _ in
            seen.append(character)
            return character != "é"
        }
        #expect(seen == ["a", "é"])
    }

    @Test(arguments: [
        ([0xc0, 0x80] as [UInt8], "\u{FFFD}\u{FFFD}"),
        ([0xed, 0xa0, 0x80], "\u{FFFD}\u{FFFD}\u{FFFD}"),
        ([0xf4, 0x90, 0x80, 0x80], "\u{FFFD}\u{FFFD}\u{FFFD}\u{FFFD}"),
        ([0xe2, 0x82], "\u{FFFD}"),
        ([0xe2, 0x28, 0xa1], "\u{FFFD}(\u{FFFD}"),
    ])
    func decodesMalformedUTF8(_ bytes: [UInt8], _ text: String) {
        #expect(decodeJobOutputText(bytes) == text)
    }

    @Test func recognizesOnlyTypedPruningWithCoherentBounds() {
        func pruned(_ retained: JSONValue, _ total: JSONValue = .int(200)) -> WireCallError {
            wireError(.jobOutputPruned, code: -32014, extra: ["retainedStartBytes": retained, "totalBytes": total])
        }
        #expect(jobOutputPrunedBounds(pruned(.int(0), .int(0))).map { [$0.retainedStartBytes, $0.totalBytes] } == [0, 0])
        #expect(jobOutputPrunedBounds(pruned(.int(100))).map { [$0.retainedStartBytes, $0.totalBytes] } == [100, 200])
        #expect(jobOutputPrunedBounds(TransientError()) == nil)
        #expect(jobOutputPrunedBounds(WireCallError(code: -32014, message: "pruned", data: nil)) == nil)
        for retained: JSONValue in [.int(-1), .int(201)] {
            #expect(jobOutputPrunedBounds(pruned(retained)) == nil)
        }
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct JobOutputStoreTests {
    let hub = FakeActivityHub()
    let clock = ManualClock()

    func output(_ text: String, offset: Int = 0, total: Int? = nil, retained: Int = 0) -> JobsOutputResponse {
        let count = text.utf8.count
        return JobsOutputResponse(data: JobOutputPage(
            offsetBytes: offset, bytesReturned: count, totalBytes: total ?? offset + count,
            retainedStartBytes: retained, encoding: "utf8", data: text
        ))
    }

    func store() -> JobOutputStore {
        JobOutputStore(hub: hub, clock: clock, ownerRef: "remote:child", jobId: "shell-1")
    }

    func text(_ store: JobOutputStore) -> String? {
        if case .read(let window) = store.output { return window.text }
        return nil
    }

    @Test func readsTheTailThroughTheOwningSessionAndPollsWhileRunningInFront() async {
        var tail = "one"
        hub.on(.evenerJobsOutput) { [self] _ in output(tail) }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: true)
        await eventually { text(store) == "one" }
        let sent = hub.sent(.evenerJobsOutput)
        #expect(sent.map(\.ref) == ["remote:child"])
        #expect(sent.map(\.jobId) == ["shell-1"])
        #expect(sent.first?.beforeBytes == nil)
        tail = "one two"
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { text(store) == "one two" }
        store.close()
    }

    @Test func aFinishedJobOrOneOffScreenIsNotPolled() async {
        hub.on(.evenerJobsOutput) { [self] _ in output("done") }
        let store = store()
        store.update(activityJob(status: JobStatus.completed.rawValue, ownerRef: "remote:child"), inFront: true)
        await eventually { text(store) == "done" }
        await settle()
        clock.advance(by: .seconds(10))
        await settle()
        #expect(hub.count(.evenerJobsOutput) == 1)
        let hidden = self.store()
        hidden.update(activityJob(ownerRef: "remote:child"), inFront: false)
        await eventually { text(hidden) == "done" }
        clock.advance(by: .seconds(10))
        await settle()
        #expect(hub.count(.evenerJobsOutput) == 2)
    }

    @Test func aJobMissingFromTheActivityListStillReadsAndFollowsItsOutput() async {
        var tail = "old"
        hub.on(.evenerJobsOutput) { [self] _ in output(tail) }
        let store = store()
        store.update(nil, inFront: true)
        await eventually { text(store) == "old" }
        tail = "old and new"
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { text(store) == "old and new" }
        store.close()
    }

    @Test func aFailedReadOfAFinishedJobOnScreenRetriesByItself() async {
        var fail = true
        hub.on(.evenerJobsOutput) { [self] _ in
            if fail { throw TransientError() }
            return output("done")
        }
        let store = store()
        store.update(activityJob(status: JobStatus.completed.rawValue, ownerRef: "remote:child"), inFront: true)
        await eventually { store.output == .failed }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { hub.count(.evenerJobsOutput) == 2 }
        fail = false
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { text(store) == "done" }
        #expect(store.failure == nil)
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerJobsOutput) == 3)
        store.close()
    }

    @Test func aFailedReadOffScreenWaitsUntilTheJobIsShown() async {
        hub.on(.evenerJobsOutput) { _ in throw TransientError() }
        let store = store()
        let job = activityJob(status: JobStatus.completed.rawValue, ownerRef: "remote:child")
        store.update(job, inFront: false)
        await eventually { store.output == .failed }
        clock.advance(by: .seconds(60))
        await settle()
        #expect(hub.count(.evenerJobsOutput) == 1)
        store.update(job, inFront: true)
        await eventually { hub.count(.evenerJobsOutput) == 2 }
        store.close()
    }

    @Test func newOutputOrANewStateRereadsTheTail() async {
        hub.on(.evenerJobsOutput) { [self] _ in output("x") }
        let store = store()
        var job = activityJob(ownerRef: "remote:child")
        store.update(job, inFront: false)
        await eventually { hub.count(.evenerJobsOutput) == 1 }
        store.update(job, inFront: false)
        await settle()
        #expect(hub.count(.evenerJobsOutput) == 1)
        job.outputBytes = 10
        store.update(job, inFront: false)
        await eventually { hub.count(.evenerJobsOutput) == 2 }
    }

    @Test func aMalformedPageReadsAsFailedRatherThanBlank() async {
        hub.on(.evenerJobsOutput) { _ in
            JobsOutputResponse(data: JobOutputPage(bytesReturned: 5, totalBytes: 5, encoding: "utf8", data: "abc"))
        }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: false)
        await eventually { store.output == .failed }
    }

    @Test func aFailedRereadKeepsTheLastGoodTailAndRecovers() async {
        var fail = false
        var tail = "good"
        hub.on(.evenerJobsOutput) { [self] _ in
            if fail { throw TransientError() }
            return output(tail)
        }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: true)
        await eventually { text(store) == "good" }
        fail = true
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { store.failure != nil }
        #expect(text(store) == "good")
        fail = false
        tail = "good better"
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { text(store) == "good better" }
        #expect(store.failure == nil)
    }

    @Test func contiguousTailsMergeAndDisjointOnesReplace() async {
        var reply = output("abc", offset: 100, retained: 50)
        hub.on(.evenerJobsOutput) { _ in reply }
        let store = store()
        var job = activityJob(ownerRef: "remote:child")
        store.update(job, inFront: false)
        await eventually { text(store) == "abc" }
        reply = output("cdef", offset: 102, retained: 50)
        job.outputBytes = 1
        store.update(job, inFront: false)
        await eventually { text(store) == "abcdef" }
        reply = output("zz", offset: 500, retained: 50)
        job.outputBytes = 2
        store.update(job, inFront: false)
        await eventually { text(store) == "zz" }
    }

    @Test func olderOutputPagesBackToTheRetainedFloor() async {
        hub.on(.evenerJobsOutput) { [self] params in
            params.beforeBytes == nil ? output("tail", offset: 100, retained: 90) : output("0123456789", offset: 90, total: 104, retained: 90)
        }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: false)
        await eventually { text(store) == "tail" }
        await store.loadOlder()
        #expect(text(store) == "0123456789tail")
        let older = hub.sent(.evenerJobsOutput).last
        #expect(older?.beforeBytes == 100)
        #expect(older?.maxBytes == 10)
        await store.loadOlder()
        #expect(hub.count(.evenerJobsOutput) == 2, "nothing older is retained")
    }

    /// A running job whose tail starts at `liveStart`, with every byte retained,
    /// and whose older pages are 64 KiB runs of one letter per page.
    func pagedJob(liveStart: Int, tail: @escaping () -> JobsOutputResponse) {
        hub.on(.evenerJobsOutput) { [self] params in
            guard let before = params.beforeBytes else { return tail() }
            let count = min(params.maxBytes, before)
            let letter = Character(Unicode.Scalar(UInt8(ascii: "a") + UInt8((before / 65536) % 26)))
            return output(String(repeating: letter, count: count), offset: before - count, total: liveStart + 65536)
        }
    }

    func earliestLoadedOffset(_ store: JobOutputStore) -> Int? {
        guard case .read(let window) = store.output else { return nil }
        return window.earlier?.offsetBytes ?? window.offsetBytes
    }

    @Test func olderOutputLoadedWhileTheJobRunsSurvivesTheNextTailPoll() async {
        let liveStart = 9 * 65536
        var tail = output(String(repeating: "t", count: 65536), offset: liveStart)
        pagedJob(liveStart: liveStart) { tail }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: true)
        await eventually { earliestLoadedOffset(store) == liveStart }
        for _ in 0..<8 { await store.loadOlder() }
        let loaded = earliestLoadedOffset(store)
        #expect(loaded == liveStart - 8 * 65536)
        tail = output(String(repeating: "t", count: 65536), offset: liveStart + 100)
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { hub.count(.evenerJobsOutput) == 10 }
        await eventually {
            guard case .read(let window) = store.output else { return false }
            return window.totalBytes == liveStart + 65536 + 100
        }
        #expect(earliestLoadedOffset(store) == loaded)
        store.close()
    }

    @Test func olderOutputIsBoundedAndKeepsWhatWasReadFirstAcrossAGap() async {
        let liveStart = 12 * 65536
        pagedJob(liveStart: liveStart) { [self] in output(String(repeating: "t", count: 65536), offset: liveStart) }
        let store = store()
        store.update(activityJob(status: JobStatus.completed.rawValue, ownerRef: "remote:child"), inFront: false)
        await eventually { earliestLoadedOffset(store) == liveStart }
        for _ in 0..<10 { await store.loadOlder() }
        guard case .read(let window) = store.output, let earlier = window.earlier else {
            Issue.record("older output past the limit is held apart from the tail")
            return
        }
        #expect(earlier.offsetBytes == liveStart - 10 * 65536)
        #expect(earlier.bytes.count == JobOutputStore.windowLimitBytes)
        #expect(earlier.offsetBytes + earlier.bytes.count < window.offsetBytes)
        #expect(window.offsetBytes == liveStart)
        #expect(window.hasOlder)
        await store.loadOlder()
        #expect(hub.sent(.evenerJobsOutput).last?.beforeBytes == liveStart - 10 * 65536)
    }

    @Test func tailReadsAskForTheHubsDefaultPage() async {
        hub.on(.evenerJobsOutput) { [self] _ in output("one") }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: true)
        await eventually { text(store) == "one" }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(2))
        await eventually { hub.count(.evenerJobsOutput) == 2 }
        #expect(hub.sent(.evenerJobsOutput).map(\.maxBytes) == [0, 0])
        store.close()
    }

    @Test func aPrunedRefusalMovesTheFloorAndKeepsWhatIsShown() async {
        hub.on(.evenerJobsOutput) { [self] params in
            if params.beforeBytes != nil {
                throw wireError(
                    .jobOutputPruned, code: -32014,
                    extra: ["retainedStartBytes": .int(100), "totalBytes": .int(140)]
                )
            }
            return output("tail", offset: 100, retained: 10)
        }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: false)
        await eventually { text(store) == "tail" }
        await store.loadOlder()
        guard case .read(let window) = store.output else {
            Issue.record("the window was dropped")
            return
        }
        #expect(window.text == "tail")
        #expect(window.retainedStartBytes == 100)
        #expect(window.totalBytes == 140)
        #expect(!window.hasOlder)
        #expect(store.failure == nil)
    }

    @Test func anOlderPageThatMissesItsBoundaryIsRefused() async {
        hub.on(.evenerJobsOutput) { [self] params in
            params.beforeBytes == nil ? output("tail", offset: 100, retained: 0) : output("x", offset: 10)
        }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: false)
        await eventually { text(store) == "tail" }
        await store.loadOlder()
        #expect(text(store) == "tail")
        #expect(store.failure == .unreadable)
    }

    @Test func aClosedStoreTakesNoLateReply() async {
        let held = Held<JobsOutputResponse>()
        hub.on(.evenerJobsOutput) { _ in try await held.value() }
        let store = store()
        store.update(activityJob(ownerRef: "remote:child"), inFront: true)
        await eventually { held.entered == 1 }
        store.close()
        held.resolve(output("late"))
        await settle()
        #expect(store.output == .reading)
    }
}
