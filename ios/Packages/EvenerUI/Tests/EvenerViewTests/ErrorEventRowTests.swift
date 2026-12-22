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

    /// The notice the transcript's rows make of an error event.
    private func error(_ text: String) throws -> Notice {
        var item = ItemModel(id: "error", turnId: "turn", type: "systemMessage")
        item.eventKind = .error
        item.text = text
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        return try #require(rows.compactMap { row -> Notice? in
            guard case .notice(let notice) = row.content else { return nil }
            return notice
        }.first)
    }

    private func image(_ view: some View) throws -> UIImage {
        try #require(ImageRenderer(content: view
            .frame(width: 360, alignment: .leading)
            .environment(\.dynamicTypeSize, .large)).uiImage)
    }

    /// The error's row as the transcript draws it.
    private func row(_ text: String, isOpen: Bool) throws -> UIImage {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        return try image(NoticeView(
            notice: try error(text), isOpen: isOpen, toggle: {}, openNotifications: [], toggleNotification: { _ in },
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

    @Test(arguments: [false, true])
    func aShortErrorHasNothingToOpen(isOpen: Bool) throws {
        #expect(try row(Self.short, isOpen: isOpen).pngData()
            == failedRow(FoldLine.text(ink(Self.short), isOpen: false, folds: false)).pngData())
    }
}
