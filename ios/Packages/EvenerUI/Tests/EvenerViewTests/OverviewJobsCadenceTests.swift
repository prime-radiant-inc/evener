import AppWireTypes
import SwiftUI
import Testing
@testable import EvenerUI

struct OverviewJobsCadenceTests {
    @Test func nonDurationCadencesIgnoreNonFiniteAndOverflowSeconds() {
        for seconds in [1e300, Double.infinity, Double.nan, -1] {
            let idle = EvenerWatchCadence(kind: "idle", seconds: seconds)
            #expect(watchCadenceText(idle) == Text(verbatim: "idle"))
        }
    }

    @Test func durationCadencesFallBackToKindForOutOfRangeSeconds() {
        for kind in ["after", "every", "progress"] {
            for seconds in [1e300, Double.infinity, Double.nan, -1, Double(Int64.max)] {
                let cadence = EvenerWatchCadence(kind: kind, seconds: seconds)
                #expect(watchCadenceText(cadence) == Text(verbatim: kind))
            }
        }
    }

    @Test func durationCadencesFormatValidNonNegativeAndFractionalSeconds() {
        let fractional = EvenerWatchCadence(kind: "every", seconds: 0.5)
        #expect(watchCadenceText(fractional) != Text(verbatim: "every"))

        let after = EvenerWatchCadence(kind: "after", seconds: 30)
        #expect(watchCadenceText(after) != Text(verbatim: "after"))
    }
}
