import AppWireTypes
import EvenerDesign
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// An error event's row: one too long for a line folds as a long notice
/// does, and a short one has nothing to open. Either way it keeps the failed
/// mark and the failure's ink.
@MainActor
struct ErrorEventRowTests {
    private static let short = "word"
    /// Long by its characters, and long by its lines.
    private nonisolated static let long = [
        Array(repeating: "word", count: 60).joined(separator: " "),
        "one line\nand another",
    ]

    /// The notice the transcript's rows make of an event of `kind`, with the
    /// system events shown: a loop or a turn limit is hidden without them.
    private func notice(_ text: String, kind: ThreadItemEventKind) throws -> Notice {
        var item = ItemModel(id: "event", turnId: "turn", type: "systemMessage")
        item.eventKind = kind
        item.text = text
        var verbosity = TranscriptVerbosity.tools
        verbosity.advanced.systemEvents = true
        let rows = TranscriptTimelineCache().timeline(
            turns: [TurnModel(id: "turn", status: "completed", items: [item])], verbosity: verbosity)
        return try #require(rows.compactMap { row -> Notice? in
            guard case .notice(let notice) = row.content else { return nil }
            return notice
        }.first)
    }

    private func image(_ view: some View) throws -> UIImage {
        try drawnPicture(of: view
            .frame(width: 360, alignment: .leading)
            .environment(\.dynamicTypeSize, .large))
    }

    /// The row the transcript draws for an event of `kind`.
    private func row(_ text: String, isOpen: Bool, kind: ThreadItemEventKind = .error) throws -> UIImage {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        return try image(NoticeView(
            notice: try notice(text, kind: kind), isOpen: isOpen, toggle: {}, openNotifications: [],
            toggleNotification: { _ in },
            scope: session.scope, openDelegate: { _ in }, openJob: { _ in })
            .environment(app))
    }

    /// `line` in a row, in the failure's ink, beside the failed mark.
    private func failedRow(_ line: some View) throws -> UIImage {
        try image(ZStack(alignment: .topLeading) {
            RowSlotMark(signal: .failed, identifier: "mark")
            RowSlot { line }
        })
    }

    private func ink(_ text: String) -> Text {
        Text(verbatim: text).foregroundStyle(Signal.failed.ink)
    }

    @Test(arguments: long)
    func aLongErrorIsOneLineThatOpensInPlace(text: String) throws {
        let folded = try row(text, isOpen: false).size.height
        #expect(try folded == row(Self.short, isOpen: false).size.height)
        #expect(try row(text, isOpen: true).size.height > folded)
    }

    @Test(arguments: long, [false, true])
    func aLongErrorIsAFoldLineWithTheFailedMarkAndInk(text: String, isOpen: Bool) throws {
        #expect(try row(text, isOpen: isOpen).pngData()
            == failedRow(FoldLine(words: ink(text), isOpen: isOpen)).pngData())
    }

    /// A loop or a turn limit is a concern and no failure: however long, all
    /// its words show and it has nothing to open.
    @Test(arguments: [ThreadItemEventKind.loopDetection, .turnLimit])
    func aLongConcernShowsAllItsWords(kind: ThreadItemEventKind) throws {
        let whole = try row(Self.long[0], isOpen: false, kind: kind)
        #expect(try whole.size.height > row(Self.short, isOpen: false, kind: kind).size.height)
        #expect(try whole.pngData() == row(Self.long[0], isOpen: true, kind: kind).pngData())
    }

    @Test(arguments: [false, true])
    func aShortErrorHasNothingToOpen(isOpen: Bool) throws {
        #expect(try row(Self.short, isOpen: isOpen).pngData()
            == failedRow(FoldLine.text(ink(Self.short), isOpen: false, folds: false)).pngData())
    }
}
