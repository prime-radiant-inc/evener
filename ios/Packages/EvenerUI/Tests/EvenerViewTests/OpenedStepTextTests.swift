import EvenerCore
import EvenerDesign
import SwiftUI
import Testing
import UIKit
@testable import EvenerUI

/// How an opened step draws a line too long for its width.
@MainActor
struct OpenedStepTextTests {
    private nonisolated static let short = "word"
    /// Far more than three lines' worth at the width the tests draw.
    private static let long = Array(repeating: "word", count: 60).joined(separator: " ")

    private func height(_ view: some View) -> CGFloat {
        let content = view
            .frame(width: 280, alignment: .leading)
            .environment(\.dynamicTypeSize, .large)
        return UIHostingController(rootView: content)
            .sizeThatFits(in: CGSize(width: 280, height: CGFloat.greatestFiniteMagnitude)).height
    }

    private func height(of item: ItemModel) throws -> CGFloat {
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        return height(CallPreviewLinesView(preview: try #require(details.preview), identifier: details.previewIdentifier))
    }

    private func failedCall(_ error: String) -> ItemModel {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "project__lookup"
        item.error = "[MCP Error] " + error
        return item
    }

    /// A command that printed `output` and exited 1, which is no failed call.
    private func command(_ output: String) -> ItemModel {
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "shell"
        item.argumentsJSON = #"{"command":"go test ./..."}"#
        item.output = output + "\n[exit 1]"
        item.exitCode = 1
        return item
    }

    @Test func aLongErrorLineWrapsToThreeLinesThenCuts() throws {
        let one = try height(of: failedCall(Self.short))
        let long = try height(of: failedCall(Self.long))
        #expect(long > one * 2.5)
        #expect(long < one * 3.5)
    }

    @Test func aShortErrorIsOneLine() throws {
        #expect(try height(of: failedCall(Self.short)) == height(of: command(Self.short)))
    }

    @Test func aLongOutputLineIsOneLine() throws {
        #expect(try height(of: command(Self.long)) == height(of: command(Self.short)))
    }
}
