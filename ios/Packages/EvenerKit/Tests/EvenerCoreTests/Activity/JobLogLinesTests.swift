import AppWireTypes
import EvenerMarkdown
import Foundation
import Testing
@testable import EvenerCore

private func lines(_ text: String, at offset: Int = 0) -> [JobLogLine] {
    jobLogLines(bytes: Array(text.utf8), offsetBytes: offset)
}

private func texts(_ lines: [JobLogLine]) -> [String] {
    lines.map { $0.runs.map(\.text).joined() }
}

@Suite
struct JobLogLinesTests {
    @Test func eachLineIsKeyedByTheLifetimeOffsetWhereItStarts() {
        let read = lines("ab\ncd\n", at: 100)
        #expect(read.map(\.id) == [100, 103])
        #expect(texts(read) == ["ab", "cd"])
    }

    @Test func offsetsCountBytesNotCharacters() {
        #expect(lines("日本\nx").map(\.id) == [0, 7])
    }

    @Test func anUnfinishedLastLineIsALineAndAFinalNewlineStartsNone() {
        #expect(texts(lines("one\ntwo")) == ["one", "two"])
        #expect(texts(lines("one\n")) == ["one"])
        #expect(lines("").isEmpty)
    }

    @Test func emptyLinesInsideTheOutputStay() {
        let read = lines("a\n\nb\n")
        #expect(texts(read) == ["a", "", "b"])
        #expect(read.map(\.id) == [0, 2, 3])
    }

    @Test func aLineKeepsItsKeyAsMoreOutputArrives() {
        let before = lines("ab\nc", at: 40)
        let after = lines("ab\ncd\nef\n", at: 40)
        #expect(before.map(\.id) == Array(after.map(\.id).prefix(2)))
        #expect(texts(after) == ["ab", "cd", "ef"])
    }

    @Test func aWindowedLineEndingDropsItsCarriageReturn() {
        #expect(texts(lines("ok\r\nnext\r\n")) == ["ok", "next"])
    }

    @Test func aLineRedrawnWithCarriageReturnsShowsItsLastDrawing() {
        #expect(texts(lines("10%\r50%\r100%\ndone\n")) == ["100%", "done"])
    }

    @Test func colorsAreReadIntoStyledRuns() {
        let read = lines("\u{1B}[31mFAIL\u{1B}[0m pkg\n")
        #expect(texts(read) == ["FAIL pkg"])
        #expect(read.first?.runs.first?.style.ink == .hue(.red))
        #expect(read.first?.runs.last?.style == TerminalStyle())
    }

    @Test func aJobsStartAndEndAreReadAsDates() {
        var job = JobActivityJob()
        job.startedAt = "2026-12-01T09:00:00Z"
        job.endedAt = "2026-12-01T09:02:30.500Z"
        #expect(job.startedDate == Date(timeIntervalSince1970: 1_796_115_600))
        #expect(job.endedDate == Date(timeIntervalSince1970: 1_796_115_750.5))
        job.endedAt = ""
        #expect(job.endedDate == nil)
    }

    @Test func aWindowAndAnEarlierSpanReadTheirOwnLines() {
        let window = JobOutputWindow(
            offsetBytes: 50, bytes: Array("tail\n".utf8), totalBytes: 55, retainedStartBytes: 0,
            earlier: JobOutputSpan(offsetBytes: 0, bytes: Array("head\n".utf8)))
        #expect(window.lines.map(\.id) == [50])
        #expect(window.earlier?.lines.map(\.id) == [0])
    }
}
