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
    private let app = AppModel(dependencies: AppDependencies(
        credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
        persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
        client: ClientInfo(name: "evener-ios-tests", version: "1")))

    private func settledScrollView(in controller: UIViewController) async throws -> UIScrollView {
        for _ in 0..<20 {
            try await Task.sleep(for: .milliseconds(10))
            controller.view.layoutIfNeeded()
        }
        return try #require(findScrollView(in: controller.view))
    }

    @Test(arguments: [DemoSessionAlias.working, .waiting])
    func keyboardScrollingOnlyLeavesTheEndWhenMovingBack(_ alias: DemoSessionAlias) async throws {
        // A streaming reply could move the end and restore following on its own.
        app.exploreDemo(.steadyBands)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: alias))
        defer { session.release() }
        let presentation = session.scope.presentation
        for _ in 0..<500 where !presentation.isReady {
            try await Task.sleep(for: .milliseconds(10))
        }
        try #require(presentation.isReady)

        let controller = UIHostingController(rootView: TranscriptView(scope: session.scope)
            .environment(app).environment(\.dynamicTypeSize, .large).ignoresSafeArea())
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 900))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }

        let scroll = try await settledScrollView(in: controller)
        // Paging up lets the lazy list measure rows it had only estimated.
        var end: CGFloat { scroll.contentSize.height + scroll.adjustedContentInset.bottom - scroll.bounds.height }
        func press(_ input: String, _ modifiers: UIKeyModifierFlags) async throws {
            let command = try #require(controller.keyCommands?.first {
                $0.input == input && $0.modifierFlags == modifiers
            })
            _ = controller.perform(command.action, with: command)
            _ = try await settledScrollView(in: controller)
        }

        let top = -scroll.adjustedContentInset.top
        try #require(presentation.isFollowing)
        if alias == .waiting {
            try #require(end <= top)
            try #require(abs(scroll.contentOffset.y - top) < 1)
        } else {
            try #require(end > 0)
            try #require(abs(scroll.contentOffset.y - end) < 1)
            try await press(UIKeyCommand.inputDownArrow, [.alternate, .shift])
            #expect(abs(scroll.contentOffset.y - end) < 1)
            #expect(presentation.isFollowing)
            let bottom = scroll.contentOffset.y
            try await press(UIKeyCommand.inputUpArrow, [.alternate, .shift])
            #expect(scroll.contentOffset.y < bottom - 1)
            #expect(!presentation.isFollowing)
            try await press(UIKeyCommand.inputDownArrow, [.alternate, .shift])
            #expect(abs(scroll.contentOffset.y - end) < 1)
            #expect(presentation.isFollowing)
        }

        try await press(UIKeyCommand.inputHome, .alternate)
        #expect(abs(scroll.contentOffset.y - top) < 1)
        #expect(presentation.isFollowing == (alias == .waiting))
    }

    /// The floating Needs you button rests under the failed turn's card, and
    /// under the turn's numbers where they show below it: the transcript ends
    /// higher by all the button covers.
    @Test(arguments: [false, true])
    func aFailedTurnAtTheEndLeavesRoomForNeedsYou(showsNumbers: Bool) async throws {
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
        let uncovered = try await settledScrollView(in: controller).contentSize.height
        let covered = Metrics.minimumTarget
        controller.rootView = page(covered: covered)
        let raised = try await settledScrollView(in: controller).contentSize.height
        #expect(abs(raised - uncovered - covered) < 1)
    }
}
