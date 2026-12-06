import Testing
@testable import EvenerCore

// The vectors are the ones mobile-native/src/board/pulse.test.ts pins for the
// same scale, so a trace on the phone reads like the meter it replaces.
@Suite struct PulseLevelsTests {
    @Test func scaleIsLogarithmicAndCapped() {
        let levels = PulseLevels.levels(forCounts: [0, 1, 8, 64, 500, -3, 0], ticks: 7)
        let rounded = levels.map { ($0 * 1000).rounded() / 1000 }
        #expect(rounded == [0, 0.166, 0.526, 1, 1, 0, 0])
    }

    @Test func aSingleCountUsesTheSameScale() {
        #expect(PulseLevels.level(forEvents: 0) == 0)
        #expect(PulseLevels.level(forEvents: -1) == 0)
        #expect(PulseLevels.level(forEvents: PulseLevels.fullScaleEvents) == 1)
        #expect(PulseLevels.level(forEvents: PulseLevels.fullScaleEvents * 100) == 1)
        let trickle = PulseLevels.level(forEvents: 1)
        #expect(trickle > 0 && trickle < 0.25)
    }

    @Test func aShortHistoryIsPaddedOnTheOldSide() {
        #expect(PulseLevels.levels(forCounts: [64], ticks: 7) == [0, 0, 0, 0, 0, 0, 1])
        #expect(PulseLevels.levels(forCounts: [], ticks: 3) == [0, 0, 0])
    }

    @Test func aLongHistoryKeepsOnlyTheNewestTicks() {
        #expect(PulseLevels.levels(forCounts: [64, 0, 0, 0, 0, 0, 0, 0], ticks: 7) == [0, 0, 0, 0, 0, 0, 0])
        #expect(PulseLevels.levels(forCounts: [0, 0, 64], ticks: 2) == [0, 1])
    }

    @Test func theWindowIsAlwaysExactlyAsLongAsAsked() {
        for ticks in [1, 7, 24] {
            for history in [0, 1, 7, 60] {
                let counts = Array(repeating: 3, count: history)
                #expect(PulseLevels.levels(forCounts: counts, ticks: ticks).count == ticks)
            }
        }
        #expect(PulseLevels.levels(forCounts: [1, 2, 3], ticks: 0).isEmpty)
        #expect(PulseLevels.levels(forCounts: [1, 2, 3], ticks: -4).isEmpty)
    }
}
