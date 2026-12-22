import AppWireTypes
import EvenerDesign
import Foundation
import HubPairing
import SwiftUI
import Testing
@testable import EvenerCore
@testable import EvenerUI

@MainActor
struct TurnGapTests {
    /// The kinds of row a turn can end or begin with.
    enum RowKind: String, CaseIterable, Sendable {
        case countLine, agentStart, thought, notice, warning
    }

    private func row(_ kind: RowKind, _ id: String, turn: String) throws -> TranscriptRow {
        if kind == .notice {
            return TranscriptRow(
                id: id, content: .notice(Notice(
                    origin: .system, family: .informational, tone: .system, steeringKind: nil,
                    labelledSteeringKind: nil, fromParent: false, eventKind: nil, exitCode: nil, text: "notice",
                    event: nil, notifications: nil, hint: nil, decidedAt: nil)),
                turnId: turn)
        }
        let type = switch kind {
        case .thought: "reasoning"
        case .warning: "warning"
        default: "commandExecution"
        }
        var item = ItemModel(id: id, turnId: turn, type: type)
        item.status = "completed"
        switch kind {
        case .countLine, .agentStart:
            item.toolName = kind == .countLine ? "read_file" : "delegate"
            item.callId = "call-\(id)"
        case .thought:
            item.text = "Weighing the next step"
            item.roundId = "round-\(id)"
        case .warning, .notice:
            item.text = "Rate limited"
        }
        let rows = TranscriptTimelineCache().timeline(
            turns: [TurnModel(id: turn, status: "completed", items: [item])], verbosity: .full)
        try #require(rows.count == 1, "\(kind) is not one row")
        return rows[0]
    }

    private func arrange(
        _ rows: [TranscriptRow], opened: [String: Bool] = [:], warnings: [UnplacedWarning] = []
    ) -> [TranscriptBlock] {
        TranscriptBlock.arrange(
            rows: rows, opened: opened, verbosity: .chat, warnings: warnings, reply: { _ in nil })
    }

    /// The space above the last of `blocks`: how much taller it is drawn
    /// there than `row`, which it shows, is drawn as the only block.
    private func spaceAboveLast(
        of blocks: [TranscriptBlock], showing row: TranscriptRow, compact: Bool = false
    ) throws -> CGFloat {
        let alone = arrange([row])
        try #require(alone.count == 1)
        let last = try #require(blocks.last)
        try #require(blocks.count > 1 && last.id == alone[0].id, "the row is not a block of its own at the end")
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        func height(_ block: TranscriptBlock) throws -> CGFloat {
            let view = TranscriptBlockView(
                block: block, isFound: false, findWords: "", scope: session.scope, shelf: TranscriptImageShelf(),
                openImage: { _ in })
                .environment(app)
                .environment(\.dynamicTypeSize, .large)
                .environment(\.comfortableSpacing, !compact)
                .frame(width: 360)
            let renderer = ImageRenderer(content: view)
            renderer.scale = 1
            return try #require(renderer.uiImage).size.height
        }
        return try height(last) - height(alone[0])
    }

    @Test(arguments: RowKind.allCases, RowKind.allCases)
    func aTurnsFirstRowStartsLowerUnderAnyRowOfTheTurnBefore(above: RowKind, below: RowKind) throws {
        let first = try row(below, "below", turn: "turn-2")
        let blocks = arrange([try row(above, "above", turn: "turn-1"), first])
        #expect(try spaceAboveLast(of: blocks, showing: first) == Space.m)
    }

    @Test(arguments: RowKind.allCases)
    func rowsOfOneTurnTouch(kind: RowKind) throws {
        // Under a notice, which no stretch takes in, and over one.
        let under = try row(kind, "under", turn: "turn-1")
        let notice = try row(.notice, "notice", turn: "turn-1")
        #expect(try spaceAboveLast(of: arrange([notice, under]), showing: under) == 0)
        let over = try row(kind, "over", turn: "turn-1")
        #expect(try spaceAboveLast(of: arrange([over, notice]), showing: notice) == 0)
    }

    @Test func aTurnsFirstRowStartsLowerUnderTheLastRowOfAnOpenStretch() throws {
        let read = try row(.countLine, "read", turn: "turn-1")
        let first = try row(.countLine, "first", turn: "turn-2")
        let countLine = try #require(arrange([read]).first)
        let blocks = arrange([read, first], opened: [countLine.id: true])
        try #require(blocks.count == 3 && blocks[1].isCall, "the stretch is not open")
        #expect(try spaceAboveLast(of: blocks, showing: first) == Space.m)
    }

    @Test func aTurnsFirstRowStartsLowerUnderAWarningPlacedAfterTheTurnBefore() throws {
        let read = try row(.countLine, "read", turn: "turn-1")
        let first = try row(.countLine, "first", turn: "turn-2")
        let warning = UnplacedWarning(
            id: 1, text: "Rate limited", warning: ItemWarning(), afterItem: read.transcriptKey ?? read.id)
        let blocks = arrange([read, first], warnings: [warning])
        try #require(blocks.count == 3 && blocks[1].content.isWarning, "the warning is not between the turns")
        #expect(try spaceAboveLast(of: blocks, showing: first) == Space.m)
    }

    /// The small things that are not rows and can begin a turn.
    enum SmallKind: String, CaseIterable, Sendable {
        case numbers, note, time
    }

    private func small(_ kind: SmallKind, _ id: String, turn: String) -> TranscriptRow {
        let content: TranscriptRow.Content = switch kind {
        case .numbers: .metrics(durationMs: 1_000, usage: nil, cost: nil)
        case .note: .note(text: "Ship it")
        case .time: .time(Date(timeIntervalSince1970: 1_000_000))
        }
        return TranscriptRow(id: id, content: content, turnId: turn)
    }

    /// The person's message that opened `turn`.
    private func message(turn: String) throws -> TranscriptRow {
        let item = ItemModel(id: "message", turnId: turn, type: "userMessage", text: "Go on")
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: turn, status: "completed", items: [item])])
        return try #require(rows.first)
    }

    /// The slot of the one that is a row is the other half of the turn's gap.
    @Test(arguments: SmallKind.allCases)
    func aRowAndASmallThingShareTheGapBetweenTurns(kind: SmallKind) throws {
        let read = try row(.countLine, "read", turn: "turn-1")
        let begins = small(kind, "begins", turn: "turn-2")
        #expect(try spaceAboveLast(of: arrange([read, begins]), showing: begins) == Space.m)

        let ends = small(kind, "ends", turn: "turn-1")
        let first = try row(.countLine, "first", turn: "turn-2")
        #expect(try spaceAboveLast(of: arrange([ends, first]), showing: first) == Space.m)
    }

    /// The Compact setting shrinks gaps and not a row's slot, so beside a row
    /// the slot and the gap together are still the turn's gap that two small
    /// things have between them.
    @Test(arguments: SmallKind.allCases)
    func aRowAndASmallThingShareTheCompactGapBetweenTurns(kind: SmallKind) throws {
        func betweenSmallThings(compact: Bool) throws -> CGFloat {
            let below = small(kind, "below", turn: "turn-2")
            let blocks = arrange([small(.note, "above", turn: "turn-1"), below])
            return try spaceAboveLast(of: blocks, showing: below, compact: compact)
        }
        let read = try row(.countLine, "read", turn: "turn-1")
        let begins = small(kind, "begins", turn: "turn-2")
        let ends = small(kind, "ends", turn: "turn-1")
        let first = try row(.countLine, "first", turn: "turn-2")

        // What the slot supplies at the usual spacing is what it supplies at Compact.
        let usualGap = try betweenSmallThings(compact: false)
        let slot = try usualGap - spaceAboveLast(of: arrange([read, begins]), showing: begins)
        let gap = try betweenSmallThings(compact: true)
        try #require(gap < usualGap, "Compact does not shrink the turn's gap")

        // A drawn height is whole points, so the two sides can differ by one.
        let underRow = try spaceAboveLast(of: arrange([read, begins]), showing: begins, compact: true)
        #expect(abs(underRow - (gap - slot)) <= 1)
        let overRow = try spaceAboveLast(of: arrange([ends, first]), showing: first, compact: true)
        #expect(abs(overRow - (gap - slot)) <= 1)
    }

    @Test(arguments: SmallKind.allCases, [SmallKind.numbers, .note])
    func aSmallThingThatBeginsATurnStandsATurnsGapFromTheOneAbove(begins: SmallKind, ends: SmallKind) throws {
        let below = small(begins, "below", turn: "turn-2")
        let blocks = arrange([small(ends, "above", turn: "turn-1"), below])
        #expect(try spaceAboveLast(of: blocks, showing: below) == Space.xl)
    }

    @Test func numbersAloneInATurnStandATurnsGapFromAMessage() throws {
        let numbers = small(.numbers, "numbers", turn: "turn-2")
        #expect(try spaceAboveLast(of: arrange([message(turn: "turn-1"), numbers]), showing: numbers) == Space.xl)
    }

    @Test func smallThingsKeepCloseInsideTheirTurn() throws {
        let note = small(.note, "note", turn: "turn-1")
        let numbers = small(.numbers, "numbers", turn: "turn-1")
        #expect(try spaceAboveLast(of: arrange([note, numbers]), showing: numbers) == Space.s)
        #expect(try spaceAboveLast(of: arrange([message(turn: "turn-1"), numbers]), showing: numbers) == Space.s)
        let time = small(.time, "time", turn: "turn-1")
        #expect(try spaceAboveLast(of: arrange([time, note]), showing: note) == Space.s)
    }

    /// The marker or the message began the turn, so the row under it is the
    /// turn's second thing.
    @Test func aRowUnderWhatBeganItsTurnKeepsClose() throws {
        let read = try row(.countLine, "read", turn: "turn-1")
        let time = small(.time, "time", turn: "turn-1")
        #expect(try spaceAboveLast(of: arrange([time, read]), showing: read) == 0)
        #expect(try spaceAboveLast(of: arrange([message(turn: "turn-1"), read]), showing: read) == Space.xs)
    }
}
