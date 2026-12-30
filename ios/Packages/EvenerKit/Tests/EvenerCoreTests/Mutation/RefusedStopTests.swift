import AppWire
import AppWireTypes
import Testing

@testable import EvenerCore

@Suite struct RefusedStopTests {
    private func classify(
        _ info: ErrorInfo, outcome: String = "notAccepted", retry: String = "none", isStop: Bool = true
    ) -> MutationFailureDisposition {
        let error = WireCallError(
            code: -32013, message: "refused",
            data: .object([
                "evenerErrorInfo": .string(info.rawValue),
                "clientMutationId": .string("stop-1"),
                "mutationOutcome": .string(outcome),
                "retryDisposition": .string(retry),
            ])
        )
        return .classify(error, wireId: "stop-1", isStop: isStop)
    }

    private func isRecovered(_ disposition: MutationFailureDisposition) -> Bool {
        if case .recover(.rejected, _) = disposition { return true }
        return false
    }

    @Test(arguments: [ErrorInfo.turnNotRunning, .sessionUnavailable])
    func aStopThatFoundNothingRunningLeavesNothing(info: ErrorInfo) {
        #expect(classify(info) == .nothingLeft)
    }

    @Test func aStopRefusedForAnotherReasonStays() {
        #expect(isRecovered(classify(.conflict)))
    }

    @Test func aStopToAMachineThatIsAwayIsSentAgain() {
        #expect(classify(.sessionUnavailable, retry: "automatic") == .transientRefusal)
    }

    @Test func aMessageRefusedForTheSameReasonStays() {
        #expect(isRecovered(classify(.turnNotRunning, isStop: false)))
    }
}
