import Testing
@testable import EvenerUI

@Suite struct HarnessDiagnosticPlacementTests {
    @Test func aThreadWaitingForResumeShowsItsSavedFailureOnTheReconnectBarOnly() {
        let placement = HarnessDiagnosticPlacement.choose(
            needsHarnessReconnect: true, hasRefusedResume: false, hasSavedFailure: true)
        #expect(placement == .reconnectBarSavedFailure)
    }

    @Test func aRefusedResumesDiagnosticReplacesTheSavedFailure() {
        let placement = HarnessDiagnosticPlacement.choose(
            needsHarnessReconnect: true, hasRefusedResume: true, hasSavedFailure: true)
        #expect(placement == .reconnectBarRefusedResume)
    }

    @Test func aFailedGenerationShowsItsFailureOnTheFailureBarOnly() {
        let placement = HarnessDiagnosticPlacement.choose(
            needsHarnessReconnect: false, hasRefusedResume: false, hasSavedFailure: true)
        #expect(placement == .failureBarSavedFailure)
    }

    @Test func everyStateRoutesTheDiagnosticToExactlyTheBarItBelongsOn() {
        for needsReconnect in [true, false] {
            for hasRefusedResume in [true, false] {
                for hasSavedFailure in [true, false] {
                    let placement = HarnessDiagnosticPlacement.choose(
                        needsHarnessReconnect: needsReconnect,
                        hasRefusedResume: hasRefusedResume, hasSavedFailure: hasSavedFailure)
                    let expected: HarnessDiagnosticPlacement
                    if needsReconnect && hasRefusedResume {
                        expected = .reconnectBarRefusedResume
                    } else if needsReconnect && hasSavedFailure {
                        expected = .reconnectBarSavedFailure
                    } else if !needsReconnect && hasSavedFailure {
                        expected = .failureBarSavedFailure
                    } else {
                        expected = .none
                    }
                    #expect(placement == expected)
                }
            }
        }
    }
}
