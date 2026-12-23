import AppWireTypes
import EvenerDesign
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

@MainActor
struct TranscriptEndRoomTests {
    /// The floating Needs you button rests under the failed turn's card, and
    /// under the turn's numbers where they show below it: the transcript ends
    /// higher by all the button covers.
    @Test(arguments: [false, true])
    func aFailedTurnAtTheEndLeavesRoomForNeedsYou(showsNumbers: Bool) async throws {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.standard)
        defer { app.leaveDemo() }
        let hub = try #require(app.hub)
        var level = TranscriptVerbosity.intent
        level.advanced.roundTimings = showsNumbers
        hub.transcriptDisplay.setLocal(level)
        let session = hub.open(DemoHub.ref(of: .failed))
        defer { session.release() }
        let scope = session.scope
        let presentation = scope.presentation
        func isSettled() -> Bool {
            presentation.isReady && presentation.arrangedVerbosity == level && scope.retryEligibility == .allowed
                && presentation.blocks.contains { $0.isRetryableFailure }
        }
        for _ in 0..<500 where !isSettled() {
            try await Task.sleep(for: .milliseconds(10))
        }
        try #require(isSettled(), "the failed conversation is not arranged")
        let card = try #require(presentation.blocks.firstIndex { $0.isRetryableFailure })
        try #require(presentation.blocks.count - 1 - card == (showsNumbers ? 1 : 0), "the wrong blocks follow the card")

        func page(covered: CGFloat) -> some View {
            TranscriptView(scope: scope)
                .environment(app)
                .environment(\.dynamicTypeSize, .large)
                .environment(\.triageReachOverTranscript, covered)
        }
        let controller = UIHostingController(rootView: page(covered: 0))
        // Tall enough to show the whole conversation, so the lazy list has
        // measured every row and guesses at none.
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 4000))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        func contentHeight() throws -> CGFloat {
            for _ in 0..<20 {
                RunLoop.main.run(until: Date().addingTimeInterval(0.01))
                controller.view.layoutIfNeeded()
            }
            return try #require(findScrollView(in: controller.view)).contentSize.height
        }

        let uncovered = try contentHeight()
        let covered = Metrics.minimumTarget
        controller.rootView = page(covered: covered)
        let raised = try contentHeight()
        #expect(abs(raised - uncovered - covered) < 1)
    }
}
