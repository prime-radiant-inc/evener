import AppWireTypes
import EvenerDesign
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// The buttons on the transcript's cards: at accessibility text sizes they
/// take the card's width, the primary one first; at regular sizes they hug
/// their words at the trailing edge.
@MainActor
struct CardButtonLayoutTests {
    private static let width: CGFloat = 360
    /// The room inside a card, between its edges.
    private static let inside = Space.l...(width - Space.l)
    private let app = AppModel(dependencies: AppDependencies(
        credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
        persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
        client: ClientInfo(name: "evener-ios-tests", version: "1")))

    /// The pixels of `view`, at one a point, four bytes each. The picture is
    /// drawn through `drawnPicture`, whose pixels are ready when it returns:
    /// a card holding a UIKit-backed field can take longer than `cgImage` waits.
    private func pixels(_ view: some View) throws -> (bytes: [UInt8], width: Int, height: Int) {
        let image = try #require(drawnPicture(of: view).cgImage)
        var bytes = [UInt8](repeating: 0, count: image.width * image.height * 4)
        bytes.withUnsafeMutableBytes { buffer in
            let context = CGContext(
                data: buffer.baseAddress, width: image.width, height: image.height, bitsPerComponent: 8,
                bytesPerRow: image.width * 4, space: CGColorSpaceCreateDeviceRGB(),
                bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
            context?.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
        }
        return (bytes, image.width, image.height)
    }

    /// Where a button filled with `fill` stands in `card`, drawn at `size`.
    /// Only runs of the fill count, so no pixel at a letter's edge does.
    private func frame(filledWith fill: Color, in card: some View, size: DynamicTypeSize) throws -> CGRect {
        let swatch = try pixels(fill.frame(width: 1, height: 1)).bytes
        let drawn = try pixels(card.frame(width: Self.width).environment(\.dynamicTypeSize, size))
        // The header dot shares the action color but is narrower than half a target.
        let shortestRun = Int(Metrics.minimumTarget / 2)
        var frame = CGRect.null
        for y in 0..<drawn.height {
            var run = 0
            for x in 0..<drawn.width {
                let pixel = (y * drawn.width + x) * 4
                let matches = (0..<4).allSatisfy { abs(Int(drawn.bytes[pixel + $0]) - Int(swatch[$0])) <= 1 }
                run = matches ? run + 1 : 0
                if run >= shortestRun {
                    frame = frame.union(CGRect(x: x + 1 - run, y: y, width: run, height: 1))
                }
            }
        }
        try #require(!frame.isNull)
        return frame
    }

    private func fillsTheCard(_ button: CGRect) -> Bool {
        abs(button.minX - Self.inside.lowerBound) <= 1 && abs(button.maxX - Self.inside.upperBound) <= 1
    }

    private func hugsTheTrailingEdge(_ button: CGRect) -> Bool {
        button.minX > Self.width / 2 && abs(button.maxX - Self.inside.upperBound) <= 1
    }

    /// The frames of an approval's two buttons on its card.
    private func approvalButtons(size: DynamicTypeSize) async throws -> (allow: CGRect, deny: CGRect) {
        app.exploreDemo(.standard)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .approval))
        defer { session.release() }
        let approvals = session.scope.approvals
        for _ in 0..<500 where approvals.pending.isEmpty {
            try await Task.sleep(for: .milliseconds(10))
        }
        try #require(!approvals.pending.isEmpty)
        let card = TranscriptApproval(approvals: approvals, decided: {}, sighted: { _ in })
        return (try frame(filledWith: Theme.accent, in: card, size: size),
                try frame(filledWith: Theme.wash, in: card, size: size))
    }

    private func retry(size: DynamicTypeSize) throws -> CGRect {
        let card = FailedTurnCard(error: TurnError(title: "word"), retry: .allowed, onRetry: {})
        return try frame(filledWith: Theme.accent, in: card, size: size)
    }

    /// How tall a Needs-you card is with `actions` under its words.
    private func cardHeight(actions: some View) -> CGFloat {
        let card = EvenerDesign.NeedsYouCard(state: Text(verbatim: "word"), session: Text(verbatim: "word")) {
            Color.clear.frame(height: 20)
        } actions: {
            actions
        }
        return UIHostingController(rootView: card.frame(width: Self.width).environment(\.dynamicTypeSize, .large))
            .sizeThatFits(in: CGSize(width: Self.width, height: CGFloat.greatestFiniteMagnitude)).height
    }

    @Test func aCardsActionsStandEightUnderItsWords() {
        let added = cardHeight(actions: Color.clear.frame(height: 40)) - cardHeight(actions: EmptyView())
        #expect(abs(added - (40 + Space.s)) < 0.5)
    }

    @Test func onlyTheChosenAnswerHasAFullRowOfAccentTint() async throws {
        app.exploreDemo(.standard)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .question))
        defer { session.release() }
        let store = session.scope.questions
        for _ in 0..<500 where store.onShow == nil {
            try await Task.sleep(for: .milliseconds(10))
        }
        let question = try #require(store.onShow?.question)
        let first = try #require(question.options.first)
        store.setResolution(.option(labels: [first.label]), for: question.key)
        let card = QuestionDock(scope: session.scope, answered: {})
        let selected = try frame(filledWith: Theme.accentTint, in: card, size: .large)
        let others = try frame(filledWith: Theme.wash, in: card, size: .large)
        #expect(fillsTheCard(selected))
        #expect(selected.height >= Metrics.minimumTarget - 2)
        #expect(selected.maxY < others.minY)
    }

    @Test(arguments: [DynamicTypeSize.accessibility1, .accessibility3])
    func atAccessibilitySizesAnApprovalsButtonsFillTheCardWithThePrimaryFirst(size: DynamicTypeSize) async throws {
        let (allow, deny) = try await approvalButtons(size: size)
        #expect(fillsTheCard(allow))
        #expect(fillsTheCard(deny))
        #expect(allow.maxY <= deny.minY)
    }

    @Test func atRegularSizesAnApprovalsButtonsAreSideBySideWithThePrimaryLast() async throws {
        let (allow, deny) = try await approvalButtons(size: .large)
        #expect(hugsTheTrailingEdge(allow))
        #expect(deny.maxX < allow.minX)
        #expect(deny.minX > Self.inside.lowerBound + 1)
        #expect(abs(allow.midY - deny.midY) <= 1)
    }

    @Test(arguments: [DynamicTypeSize.accessibility1, .accessibility3])
    func atAccessibilitySizesRetryFillsTheCard(size: DynamicTypeSize) throws {
        #expect(fillsTheCard(try retry(size: size)))
    }

    @Test func atRegularSizesRetryHugsItsWordsAtTheTrailingEdge() throws {
        #expect(hugsTheTrailingEdge(try retry(size: .large)))
    }
}
