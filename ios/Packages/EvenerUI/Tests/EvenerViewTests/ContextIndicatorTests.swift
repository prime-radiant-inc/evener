import EvenerCore
import SwiftUI
import Testing
@testable import EvenerUI

@MainActor
struct ContextIndicatorTests {
    private func label(assumed: Bool, threshold: Int, window: Int = 200_000) throws -> Data {
        var model = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .distantPast)
        model.contextUsed = 80_000
        model.contextWindow = window
        model.contextAssumed = assumed
        model.compactionThreshold = threshold
        let words = ContextIndicator(gauge: ContextGauge(model: model), model: model).accessibility
        let picture = try drawnPicture(of: words)
        return try #require(picture.pngData())
    }

    @Test(arguments: [0, 160_000])
    func voiceOverDistinguishesAssumedAndKnownWindows(threshold: Int) throws {
        let assumed = try label(assumed: true, threshold: threshold)
        #expect(try assumed != label(assumed: false, threshold: threshold))
    }

    @Test func theTriggerReplacesTheAssumedWindowAsTheSpokenCeiling() throws {
        let trigger = try label(assumed: true, threshold: 160_000)
        #expect(try trigger == label(assumed: true, threshold: 160_000, window: 300_000))
        #expect(try trigger != label(assumed: true, threshold: 0, window: 160_000))
    }
}
