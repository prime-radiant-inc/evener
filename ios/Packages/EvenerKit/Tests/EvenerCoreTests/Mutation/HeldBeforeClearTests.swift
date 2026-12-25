import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// What a Clear leaves of the messages that a Stop held before it.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HeldBeforeClearTests {
    let connection = FakeHubConnection()
    let clock = ManualClock()

    @Test func messagesAStopHeldComeBackWhenTheirConversationIsCleared() async throws {
        let store = MutationOutboxStore(
            persistence: InMemoryPersistence(), key: "hub-1", now: { [clock] in clock.wallTime() })
        let runtime = MutationRuntime(store: store, connection: connection, clock: clock)
        connection.isConnected = false
        let written = try runtime.submit(
            .send, to: testTarget, input: [InputItem(type: InputItemTypeValue.text, text: "written before the clear")],
            barrier: runtime.stopBarrier(for: testTarget.ref))
        try runtime.stop(testTarget, runningTurnId: nil)
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [written.clientMutationId])

        connection.isConnected = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        connection.on(.threadClear) { params in
            var cleared = receipt(params.clientMutationId, projection: .reflected)
            cleared.threadId = "thread-2"
            cleared.instanceId = "instance-2"
            return ThreadClearResponse(receipt: cleared)
        }
        try runtime.clear(testTarget)
        #expect(await settled { runtime.heldByStop(for: testTarget.ref).isEmpty })

        let back = runtime.refused(for: testTarget.ref)
        #expect(back.map(\.clientMutationId) == [written.clientMutationId])
        #expect(back.first?.canRestoreDraft == true)
        #expect(back.first?.settleRefusal == .instanceChanged)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }
}
