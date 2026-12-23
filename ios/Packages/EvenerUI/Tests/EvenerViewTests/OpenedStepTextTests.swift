import AppWireTypes
import EvenerDesign
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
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

    /// A result drawn whole in the preview, as a delegate's reply is, holds
    /// its machine text in a code block, which scrolls sideways.
    @Test func aLongCodeLineInAPreviewIsOneLine() throws {
        let app = demo()
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        func preview(_ code: String) -> CGFloat {
            height(ToolPreviewSection(title: nil, identifier: "preview") {
                ToolResultContent(parts: [.literal(code)], scope: session.scope)
            }
            .environment(app))
        }
        #expect(preview(Self.long) == preview(Self.short))
    }

    /// The evidence page shows the same result's code block, and wraps it.
    @Test func aLongCodeLineOnAnEvidencePageWraps() throws {
        #expect(try evidencePageHeight(of: Self.long) > evidencePageHeight(of: Self.short))
    }

    /// A wide table's edge fades into the block a call opens, with no strip of
    /// the page's own color.
    @Test func aWideTableInAPreviewFadesIntoItsBlock() async throws {
        let app = demo()
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        let cells = Array(repeating: "a cell with several words", count: 6).joined(separator: " | ")
        let rule = Array(repeating: "---", count: 6).joined(separator: " | ")
        let width: CGFloat = 320

        let controller = UIHostingController(rootView: ToolPreviewSection(title: nil, identifier: "preview") {
            ToolResultContent(parts: [.text("| \(cells) |\n| \(rule) |\n| \(cells) |")], scope: session.scope)
        }
        .blockUnderRow()
        .frame(width: width)
        .environment(\.colorScheme, .dark)
        .environment(\.dynamicTypeSize, .large)
        .environment(app))
        controller.overrideUserInterfaceStyle = .dark
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: width, height: 200))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        func wideTable() -> UIScrollView? {
            scrollers(in: controller.view).first { $0.contentSize.width > $0.bounds.width + 1 }
        }
        /// Whether the table's last column of pixels is the block's own color
        /// from top to bottom. The rule under the header runs to the edge, so
        /// it breaks the column where no fade covers it, as a fade into
        /// another color does. The fade is not quite whole a pixel from its
        /// end, which leaves a trace of a letter there.
        func endsInTheBlock(_ table: UIScrollView) throws -> Bool {
            let frame = table.convert(table.bounds, to: controller.view)
            let end = try colors(downFrom: CGPoint(x: frame.maxX - 1, y: frame.minY), height: frame.height, in: controller.view)
            let block = try colors(downFrom: CGPoint(x: frame.maxX + Space.m / 2, y: frame.midY), height: 1, in: controller.view)
            return end.indices.allSatisfy { abs(Int(end[$0]) - Int(block[$0 % block.count])) <= 6 }
        }
        // The table is parsed off the main actor and its fade follows its
        // first layout, and neither says when it is done.
        let deadline = Date().addingTimeInterval(5)
        var fades = false
        while !fades, Date() < deadline {
            try await Task.sleep(for: .milliseconds(10))
            if let table = wideTable() { fades = try endsInTheBlock(table) }
        }
        #expect(fades)
    }

    /// The bytes of the pixels `view` draws in one column, `height` tall, down
    /// from `point`.
    private func colors(downFrom point: CGPoint, height: CGFloat, in view: UIView) throws -> [UInt8] {
        let rows = Int(height.rounded(.down))
        var bytes = [UInt8](repeating: 0, count: rows * 4)
        try bytes.withUnsafeMutableBytes { buffer in
            let context = try #require(CGContext(
                data: buffer.baseAddress, width: 1, height: rows, bitsPerComponent: 8, bytesPerRow: 4,
                space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
            // UIKit's layers draw from the top down, a bitmap from the bottom up.
            context.translateBy(x: -point.x.rounded(.down), y: CGFloat(rows) + point.y.rounded(.up))
            context.scaleBy(x: 1, y: -1)
            // By its layers: `drawHierarchy` draws nothing for a window that is
            // in no scene.
            view.layer.render(in: context)
        }
        try #require(bytes.contains { $0 != 0 }, "nothing was drawn")
        return bytes
    }

    private func settle(_ controller: UIViewController) {
        for _ in 0..<10 {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }
    }

    private func demo() -> AppModel {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        return app
    }

    /// How tall the content of the evidence page is for a call that read
    /// `code` as plain text.
    private func evidencePageHeight(of code: String) throws -> CGFloat {
        let app = demo()
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "read_transcript"
        item.output = #"{"format":"outline","content":"\#(code)"}"#
        // The page finds its call in the transcript, which a saved record fills
        // at once, before the demo's own history is read.
        session.scope.transcript.restore(ConversationCheckpoint(
            ref: session.scope.ref, threadID: "thread", instanceID: "instance", title: "", cwd: "",
            bootGeneration: "", epoch: 0, turns: [TurnModel(id: "turn", status: "completed", items: [item])]))
        let row = try #require(session.scope.transcript.timeline.first {
            if case .activity = $0.content { true } else { false }
        })

        let controller = UIHostingController(rootView: EvidenceView(scope: session.scope, rowKey: row.key)
            .environment(\.dynamicTypeSize, .large)
            .environment(app))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 320, height: 800))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        settle(controller)
        // The page's own scroller is the tallest one on it.
        return try #require(scrollers(in: controller.view).map { $0.contentSize.height }.max())
    }

    private func scrollers(in view: UIView) -> [UIScrollView] {
        ((view as? UIScrollView).map { [$0] } ?? []) + view.subviews.flatMap { scrollers(in: $0) }
    }
}
