import AppWireTypes
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// A step's row draws its intent as one run of words, whatever line breaks
/// the intent was written with.
@MainActor
struct StepIntentTests {
    private static let broken = "Read the rules \n\n  for signing"
    private static let plain = "Read the rules for signing"

    private func step(intent: String, failed: Bool = false) throws -> TranscriptRow {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "read_file"
        item.argumentsJSON = #"{"file_path":"signing.md"}"#
        item.description = intent
        item.status = failed ? "failed" : "completed"
        let row = try #require(TranscriptRows.timeline(turns: [
            TurnModel(id: "turn", status: "completed", items: [item]),
        ]).first)
        guard case .activity(let activity) = row.content else { throw CocoaError(.coderInvalidValue) }
        try #require(activity.state == (failed ? .failed : .completed))
        return row
    }

    /// The step's row as a phone draws it at `size`.
    private func image(
        _ intent: String, isOpen: Bool = false, failed: Bool = false, size: DynamicTypeSize = .large
    ) throws -> UIImage {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        let row = StepLine(
            step: try step(intent: intent, failed: failed), scope: session.scope, agents: [], isOpen: isOpen,
            toggle: {}, file: nil, openFile: { _ in }, openAgent: { _ in }, shelf: TranscriptImageShelf(),
            openImage: { _ in }, openEvidence: {})
            .frame(width: 360)
            .environment(app)
            .environment(\.dynamicTypeSize, size)
        return try #require(ImageRenderer(content: row).uiImage)
    }

    @Test(arguments: [false, true], [false, true])
    func aLineBreakInAnIntentIsDrawnAsOneSpace(atTheLargestSize: Bool, isOpen: Bool) throws {
        let size: DynamicTypeSize = atTheLargestSize ? .largestDrawn : .large
        #expect(try image(Self.broken, isOpen: isOpen, size: size).pngData()
            == image(Self.plain, isOpen: isOpen, size: size).pngData())
    }

    @Test func aFoldedRowIsOneLineWithTheWordsOnBothSidesOfABreak() throws {
        let row = try image(Self.broken)
        #expect(try row.size.height == image("Read").size.height)
        #expect(try row.pngData() != image("Read the rules").pngData())
        #expect(try row.pngData() != image("for signing").pngData())
    }

    @Test func atTheLargestSizeAFoldedFailedStepKeepsThreeLinesOfABrokenIntent() throws {
        let lines = { (count: Int) in Array(repeating: "word", count: count).joined(separator: "\n") }
        let long = try image(lines(40), failed: true, size: .largestDrawn).size.height
        // Five short lines are fewer words than three whole ones hold.
        #expect(try image(lines(5), failed: true, size: .largestDrawn).size.height <= long)
        // Once cut at three lines, more words take no more room.
        #expect(try image(lines(80), failed: true, size: .largestDrawn).size.height == long)
        #expect(try long == image(Array(repeating: "word", count: 40).joined(separator: " "),
                                  failed: true, size: .largestDrawn).size.height)
    }
}
