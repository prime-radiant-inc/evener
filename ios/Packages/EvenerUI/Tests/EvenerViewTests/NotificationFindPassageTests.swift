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
            let view = TranscriptBlockView(
                block: block, isFound: false, findWords: "", noticeMatch: match,
                noticeIncludesContext: true, noticeTimestamp: timestamp, scope: session.scope,
                shelf: TranscriptImageShelf(), openImage: { _ in })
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
}
