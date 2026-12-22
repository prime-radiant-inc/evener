import AppWireTypes
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

@Suite struct ApprovalInViewTests {
    private let viewport = CGRect(x: 0, y: 0, width: 400, height: 600)

    private func card(top: CGFloat, height: CGFloat) -> CGRect {
        CGRect(x: 0, y: top, width: 400, height: height)
    }

    @Test func aSliverOfTheCardIsNotLookingAtIt() {
        #expect(!CardSight(card: card(top: 590, height: 300), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: -290, height: 300), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: 700, height: 300), in: viewport).lookedAt)
    }

    @Test func aCardThatShowsIsLookedAt() {
        #expect(CardSight(card: card(top: 300, height: 300), in: viewport).lookedAt)
        #expect(CardSight(card: card(top: 440, height: 300), in: viewport).lookedAt)
    }

    @Test func anyOfTheCardOnScreenIsShowing() {
        #expect(CardSight(card: card(top: 599, height: 300), in: viewport).showing)
        #expect(!CardSight(card: card(top: 700, height: 300), in: viewport).showing)
    }

    /// The card's row carries space above the card, which is not the card.
    @MainActor @Test func theSpaceAboveTheCardIsNotTheCard() async throws {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.standard)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .approval))
        defer { session.release() }
        let approvals = session.scope.approvals
        for _ in 0..<500 where approvals.pending.isEmpty {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(!approvals.pending.isEmpty)

        /// What shows of the card when its row starts `rowTop` down a
        /// 600-point screen.
        func sight(rowTop: CGFloat) -> CardSight? {
            var last: CardSight?
            let controller = UIHostingController(rootView: ScrollView {
                VStack(spacing: 0) {
                    Color.clear.frame(height: rowTop)
                    TranscriptApproval(approvals: approvals, decided: {}, sighted: { last = $0 })
                    Color.clear.frame(height: 800)
                }
            }
            .ignoresSafeArea())
            let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 600))
            window.rootViewController = controller
            window.makeKeyAndVisible()
            defer { window.isHidden = true }
            for _ in 0..<20 {
                RunLoop.main.run(until: Date().addingTimeInterval(0.01))
                controller.view.layoutIfNeeded()
            }
            return last
        }

        #expect(sight(rowTop: 500)?.showing == true)
        #expect(sight(rowTop: 594)?.showing == false)
    }

    /// A card taller than the screen never shows whole: filling half of the
    /// screen is enough.
    @Test func aTallCardIsLookedAtOnceItFillsHalfTheScreen() {
        #expect(CardSight(card: card(top: -900, height: 1400), in: viewport).lookedAt)
        #expect(CardSight(card: card(top: 200, height: 1400), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: 400, height: 1400), in: viewport).lookedAt)
    }
}
