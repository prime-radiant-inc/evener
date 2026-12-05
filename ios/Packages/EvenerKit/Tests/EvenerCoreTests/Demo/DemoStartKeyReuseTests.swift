import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import Testing

@Suite(.timeLimit(.minutes(1)))
struct DemoStartKeyReuseTests {
    /// A start key reused for another payload is refused the way the hub's
    /// creation store refuses it (cmd/evener-hub/internal/hubcore/creation_store.go:439):
    /// conflicting-mutation-id, marked not accepted under that key.
    @Test func aStartKeyReusedForAnotherPayloadIsAConflictingMutationId() async throws {
        let h = try await DemoHarness()
        let directory = try #require(try await h.client.call(.evenerProjectsRecent, ProjectsRecentParams()).data.first)
        let first = ThreadStartParams(cwd: directory, input: [InputItem(type: "text", text: "One.")],
                                      clientMutationId: "start-reused")
        var second = first
        second.input = [InputItem(type: "text", text: "Two.")]
        _ = try await h.client.call(.threadStart, first)
        do {
            _ = try await h.client.call(.threadStart, second)
            Issue.record("a reused start key was accepted for another payload")
        } catch let error as WireCallError {
            #expect(error.code == JSONRPCErrorCode.conflict)
            #expect(error.errorData?.evenerErrorInfo == .conflictingMutationId)
            #expect(error.clientMutationId == "start-reused")
            #expect(error.mutationOutcome == .notAccepted)
            #expect(error.retryDisposition == .noneValue)
        }
    }
}
