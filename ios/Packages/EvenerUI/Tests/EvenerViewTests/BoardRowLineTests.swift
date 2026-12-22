import AppWireTypes
import EvenerDesign
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// How much of a Board row each of its lines may take: the title two lines,
/// what a session is doing one, the preview of its last reply two, and at the
/// largest text size its age on the row's last line.
@MainActor
struct BoardRowLineTests {
    /// A phone's width, edge to edge, as a row is given it.
    private static let width: CGFloat = 402

    private func row(state: String, _ edit: (inout NavigationSessionSummary) -> Void = { _ in }) -> BoardRow {
        var summary = NavigationSessionSummary(
            ref: "local:row", hostId: "local", sessionId: "row", title: "Title", project: "", state: state,
            kind: "session")
        edit(&summary)
        return BoardClassifier().row(summary)
    }

    private func height(_ row: BoardRow, size: DynamicTypeSize) -> CGFloat {
        let content = BoardSessionRowLabel(row: row, isNested: false)
            .frame(width: Self.width, alignment: .leading)
            .environment(\.dynamicTypeSize, size)
        return UIHostingController(rootView: content)
            .sizeThatFits(in: CGSize(width: Self.width, height: .greatestFiniteMagnitude)).height
    }

    private func words(_ count: Int) -> String {
        Array(repeating: "word", count: count).joined(separator: " ")
    }

    @Test(arguments: [false, true])
    func whatASessionIsDoingTakesOneLine(atTheLargestSize: Bool) {
        let size: DynamicTypeSize = atTheLargestSize ? .largestDrawn : .large
        func working(_ intent: String) -> BoardRow { row(state: "active") { $0.runningJobIntent = intent } }
        #expect(height(working(words(60)), size: size) == height(working("word"), size: size))
    }

    @Test(arguments: [false, true])
    func aPreviewOfTheLastReplyTakesTwoLines(atTheLargestSize: Bool) {
        let size: DynamicTypeSize = atTheLargestSize ? .largestDrawn : .large
        func idle(_ message: String) -> BoardRow { row(state: "idle") { $0.lastMessage = message } }
        let one = height(idle("word"), size: size)
        let long = height(idle(words(60)), size: size)
        #expect(long > one)
        #expect(height(idle(words(120)), size: size) == long)
    }

    @Test(arguments: [false, true])
    func aTitleStopsAtTwoLines(atTheLargestSize: Bool) {
        let size: DynamicTypeSize = atTheLargestSize ? .largestDrawn : .large
        func titled(_ title: String) -> BoardRow { row(state: "idle") { $0.title = title } }
        let one = height(titled("word"), size: size)
        let long = height(titled(words(60)), size: size)
        #expect(long > one)
        #expect(height(titled(words(120)), size: size) == long)
    }

    @Test func atTheLargestSizeTheAgeSharesTheProjectsLine() {
        let undated = row(state: "idle") { $0.project = "ab" }
        let dated = row(state: "idle") {
            $0.project = "ab"
            $0.updatedAt = Date.now.addingTimeInterval(-120).ISO8601Format()
        }
        #expect(height(dated, size: .largestDrawn) == height(undated, size: .largestDrawn))
    }
}
