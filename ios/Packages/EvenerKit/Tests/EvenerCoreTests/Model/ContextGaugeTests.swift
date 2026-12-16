import Testing
@testable import EvenerCore

struct ContextGaugeTests {
    private func thread() -> ThreadModel {
        ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .distantPast)
    }

    @Test func theCompactionThresholdIsTheCeilingWhenOneIsSet() {
        var model = thread()
        model.contextUsed = 80_000
        model.contextWindow = 200_000
        model.compactionThreshold = 160_000
        model.contextPressure = 0.25
        let gauge = ContextGauge(model: model)
        #expect(gauge.ceiling == 160_000)
        #expect(gauge.pressure == 0.5)
        #expect(gauge.percent == 50)
        #expect(gauge.remaining == 80_000)
        #expect(gauge.hasCustomThreshold)
        #expect(gauge.tone == .neutral)
    }

    @Test func pressureEscalatesFromNeutralToAttentionToDanger() {
        var model = thread()
        model.contextUsed = 40_000
        model.contextWindow = 200_000
        #expect(ContextGauge(model: model).pressure == 0.2)
        model.contextPressure = 0.8
        #expect(ContextGauge(model: model).tone == .attention)
        model.contextPressure = 0.95
        #expect(ContextGauge(model: model).tone == .danger)
        model.contextPressure = 0.79
        #expect(ContextGauge(model: model).tone == .neutral)
    }

    @Test func noWindowOrThresholdMeansNoIndicator() {
        var model = thread()
        model.contextUsed = 12_000
        let gauge = ContextGauge(model: model)
        #expect(gauge.ceiling == 0)
        #expect(gauge.pressure == 0)
        #expect(gauge.remaining == 0)
        #expect(!gauge.hasCustomThreshold)
    }
}
