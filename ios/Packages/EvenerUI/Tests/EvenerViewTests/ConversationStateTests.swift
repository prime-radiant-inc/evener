import Testing
@testable import EvenerUI

@Suite struct ConversationStateTests {
    @Test func aSavedForeignHarnessAsksForItsOwnResumeNotARestart() {
        let harness = ConversationState.live(
            resumeRequired: true, needsHarnessReconnect: true, working: false, warning: false)
        let native = ConversationState.live(
            resumeRequired: true, needsHarnessReconnect: false, working: false, warning: false)
        #expect(harness == .resumeHarness)
        #expect(native == .restartNeeded)
        #expect(harness != native)
        #expect(harness?.line.isEmpty == false)
        #expect(native?.line.isEmpty == false)
        #expect(harness?.line != native?.line)
    }

    @Test func liveStateFallsThroughWhenNothingWaits() {
        #expect(ConversationState.live(
            resumeRequired: false, needsHarnessReconnect: false, working: true, warning: false) == .working)
        #expect(ConversationState.live(
            resumeRequired: false, needsHarnessReconnect: false, working: false, warning: true) == .warning)
        #expect(ConversationState.live(
            resumeRequired: false, needsHarnessReconnect: false, working: false, warning: false) == nil)
    }
}
