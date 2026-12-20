import AppWireTypes
import Foundation
import Testing
@testable import EvenerUI

@Suite struct HarnessBarDiagnosticsTests {
    private func shown(id: String, text: String?) throws -> ShownHarnessDiagnostic {
        let json = #"{"id":"\#(id)","class":"exited","headline":"h","nextStep":"n"}"#
        let diagnostic = try JSONDecoder().decode(HarnessDiagnostic.self, from: Data(json.utf8))
        return ShownHarnessDiagnostic(diagnostic: diagnostic, text: text)
    }

    @Test func aThreadWaitingForResumeShowsItsSavedFailureOnTheReconnectBarOnly() throws {
        let saved = try shown(id: "saved", text: "saved-text")
        let bars = HarnessBarDiagnostics.choose(
            needsHarnessReconnect: true, resumeFailure: nil, threadFailure: saved)
        #expect(bars.reconnect == saved)
        #expect(bars.failure == nil)
    }

    @Test func aRefusedResumesDiagnosticReplacesTheSavedFailure() throws {
        let saved = try shown(id: "saved", text: "saved-text")
        let refused = try shown(id: "refused", text: "refused-text")
        let bars = HarnessBarDiagnostics.choose(
            needsHarnessReconnect: true, resumeFailure: refused, threadFailure: saved)
        #expect(bars.reconnect == refused)
        #expect(bars.failure == nil)
    }

    @Test func aFailedGenerationShowsItsFailureOnTheFailureBarOnly() throws {
        let saved = try shown(id: "saved", text: "saved-text")
        let bars = HarnessBarDiagnostics.choose(
            needsHarnessReconnect: false, resumeFailure: nil, threadFailure: saved)
        #expect(bars.failure == saved)
        #expect(bars.reconnect == nil)
    }

    @Test func everyStateRoutesTheDiagnosticToExactlyTheBarItBelongsOn() throws {
        let resume: [ShownHarnessDiagnostic?] = [nil, try shown(id: "refused", text: nil)]
        let thread: [ShownHarnessDiagnostic?] = [nil, try shown(id: "saved", text: "saved-text")]
        for needsReconnect in [true, false] {
            for resumeFailure in resume {
                for threadFailure in thread {
                    let bars = HarnessBarDiagnostics.choose(
                        needsHarnessReconnect: needsReconnect,
                        resumeFailure: resumeFailure, threadFailure: threadFailure)
                    #expect(bars.reconnect == (needsReconnect ? (resumeFailure ?? threadFailure) : nil))
                    #expect(bars.failure == (needsReconnect ? nil : threadFailure))
                }
            }
        }
    }
}
