import AppWireTypes
import EvenerDesign
import EvenerMarkdown
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

@MainActor
struct NotificationFindPassageTests {
    private func pixels(_ image: UIImage) -> Data? {
        image.cgImage?.dataProvider?.data as Data?
    }

    private func rightmostChangedColumn(_ first: UIImage, _ second: UIImage) -> Int? {
        guard let a = first.cgImage, let b = second.cgImage,
            let ad = a.dataProvider?.data as Data?, let bd = b.dataProvider?.data as Data?,
            a.width == b.width, a.height == b.height, a.bytesPerRow == b.bytesPerRow,
            a.bitsPerPixel == b.bitsPerPixel
        else { return nil }
        let stride = a.bitsPerPixel / 8
        var rightmost: Int?
        for y in 0..<a.height {
            for x in 0..<a.width {
                let offset = y * a.bytesPerRow + x * stride
                guard offset + stride <= ad.count, offset + stride <= bd.count else { continue }
                if ad[offset..<(offset + stride)] != bd[offset..<(offset + stride)] {
                    rightmost = max(rightmost ?? 0, x)
                }
            }
        }
        return rightmost
    }

    @Test func aNotificationFindPassageRendersItsTimestamp() throws {
        let frame = """
            <job-notification job_id="job_render" event="completed" job_type="shell" description="Render check" status="completed" reason="exit_zero" intent="Find render" output_bytes="24" exit_code="0">
            Job job_render completed. Complete output below.
            excerpt:
            \(String(repeating: "x", count: 200))
            NOTIFICATION_PASSAGE_NEEDLE_7c3a
            </job-notification>
            """
        var item = ItemModel(id: "notice", turnId: "turn", type: "steering", text: frame)
        item.steeringKind = "notification"
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        let blocks = TranscriptBlock.arrange(rows: rows, reply: { _ in nil })
        let block = try #require(blocks.first { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return notice.notifications != nil
        })
        let match = try #require(
            TranscriptMatch.occurrences(of: "NOTIFICATION_PASSAGE_NEEDLE_7c3a", in: block).first)
        #expect(match.noticeFragment == 0)

        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        func rendered(_ timestamp: Date?) -> Data? {
            var source = block
            source.timestamp = timestamp
            let view = NotificationFindRows(
                block: source, match: match, words: "", navigating: true, includesContext: true,
                scope: session.scope, shelf: TranscriptImageShelf(), openImage: { _ in })
                .environment(app)
                .environment(\.transcriptTimeReveal, 88)
                .frame(width: 360)
                .background(Color.white)
            let renderer = ImageRenderer(content: view)
            renderer.scale = 1
            return renderer.uiImage.flatMap(pixels)
        }

        let withoutTime = try #require(rendered(nil))
        let withTime = try #require(rendered(Date(timeIntervalSince1970: 1_700_000_000)))
        #expect(withTime != withoutTime)
    }

    @Test func aShortNotificationFindPassageAlignsItsClockToTheTranscriptColumn() throws {
        let needle = "SHORT"
        let frame = """
            <job-notification job_id="job_1" event="completed" job_type="shell" description="" status="completed" reason="" intent="" output_bytes="5" exit_code="0">
            Job job_1 completed. Complete output below.
            excerpt:
            \(needle)
            </job-notification>
            """
        var item = ItemModel(id: "short", turnId: "turn", type: "steering", text: frame)
        item.steeringKind = "notification"
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        let blocks = TranscriptBlock.arrange(rows: rows, reply: { _ in nil })
        let block = try #require(blocks.first { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return notice.notifications != nil
        })
        let match = try #require(TranscriptMatch.occurrences(of: needle, in: block).first)

        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        func rendered(_ timestamp: Date?) throws -> UIImage {
            var source = block
            source.timestamp = timestamp
            let view = NotificationFindRows(
                block: source, match: match, words: "", navigating: true, includesContext: true,
                scope: session.scope, shelf: TranscriptImageShelf(), openImage: { _ in })
                .environment(app)
                .environment(\.transcriptTimeReveal, 88)
                .frame(width: 360)
                .background(Color.white)
            let renderer = ImageRenderer(content: view)
            renderer.scale = 1
            return try #require(renderer.uiImage)
        }

        let withoutTime = try rendered(nil)
        let withTime = try rendered(Date(timeIntervalSince1970: 1_700_000_000))
        let column = try #require(rightmostChangedColumn(withTime, withoutTime))
        #expect(column > 300)
    }

    @Test func notificationFindCentersItsPassageNearEitherEndOfATallBatch() throws {
        let count = 30
        let firstNeedle = "BATCH_FIRST_NEEDLE_3b7c"
        let lastNeedle = "BATCH_LAST_NEEDLE_8d2e"
        let frame = (0..<count).map { index in
            let needle = index == 0 ? firstNeedle : index == count - 1 ? lastNeedle : "batch row \(index)"
            return """
                <job-notification job_id="job_\(index)" event="completed" job_type="shell" description="Batch \(index)" status="completed" reason="" intent="" output_bytes="0" exit_code="0">
                Job job_\(index) completed. Complete output below.
                excerpt:
                \(needle)
                </job-notification>
                """
        }.joined(separator: "\n")

        var item = ItemModel(id: "batch", turnId: "turn", type: "steering", text: frame)
        item.steeringKind = "notification"
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: "turn", status: "completed", items: [item])])
        let blocks = TranscriptBlock.arrange(rows: rows, reply: { _ in nil })
        let block = try #require(blocks.first { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return (notice.notifications?.count ?? 0) > 1
        })
        let firstMatch = try #require(TranscriptMatch.occurrences(of: firstNeedle, in: block).first)
        let lastMatch = try #require(TranscriptMatch.occurrences(of: lastNeedle, in: block).first)
        #expect(firstMatch.noticeFragment == 0)
        #expect(lastMatch.noticeFragment == count - 1)

        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        func position(for match: TranscriptMatch) throws -> (offset: CGFloat, maximum: CGFloat) {
            let view = NotificationFindScrollHarness(
                app: app, scope: session.scope, block: block, match: match)
            let controller = UIHostingController(rootView: view)
            let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 400))
            window.rootViewController = controller
            window.makeKeyAndVisible()
            defer {
                window.isHidden = true
                controller.view.removeFromSuperview()
            }
            controller.view.frame = window.bounds
            for _ in 0..<20 {
                RunLoop.main.run(until: Date().addingTimeInterval(0.01))
                controller.view.layoutIfNeeded()
            }
            let scroll = try #require(findScrollView(in: controller.view))
            let maximum = max(0, scroll.contentSize.height - scroll.bounds.height)
            #expect(maximum > scroll.bounds.height)
            return (scroll.contentOffset.y, maximum)
        }

        let first = try position(for: firstMatch)
        #expect(first.offset < first.maximum * 0.25)
        let last = try position(for: lastMatch)
        #expect(last.offset > last.maximum * 0.75)
    }
}

@MainActor
private struct NotificationFindScrollHarness: View {
    let app: AppModel
    let scope: SessionScope
    let block: TranscriptBlock
    let match: TranscriptMatch
    @State private var position: ScrollPosition

    init(app: AppModel, scope: SessionScope, block: TranscriptBlock, match: TranscriptMatch) {
        self.app = app
        self.scope = scope
        self.block = block
        self.match = match
        _position = State(initialValue: ScrollPosition(id: match.anchor, anchor: .center))
    }

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 0) {
                NotificationFindRows(
                    block: block, match: match, words: "", navigating: true, includesContext: true,
                    scope: scope, shelf: TranscriptImageShelf(), openImage: { _ in })
            }
            .scrollTargetLayout()
        }
        .scrollPosition($position)
        .environment(app)
        .frame(width: 360, height: 400)
    }
}

@MainActor
private func findScrollView(in view: UIView) -> UIScrollView? {
    if let scroll = view as? UIScrollView { return scroll }
    for child in view.subviews {
        if let scroll = findScrollView(in: child) { return scroll }
    }
    return nil
}
