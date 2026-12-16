import AppWireTypes
import EvenerCore
import Foundation
import Testing
@testable import EvenerUI

@MainActor
struct WaitingEntryTests {
    @Test func anAcceptedMessageWhoseConfirmationReadFailedIsUnconfirmedWithEditAndDiscard() throws {
        var record = try acceptedMessage()
        record.state = .accepted
        record.recoveryKind = .rejected
        record.deliveryUncertain = true

        let entry = WaitingEntry(refused: record)
        #expect(entry.state == .uncertain)
        #expect(entry.actions == [.edit, .remove])
        #expect(entry.isLocal)
        #expect(!entry.sendsNow)
    }

    @Test func aHubRefusedMessageStillShowsRefused() throws {
        var record = try acceptedMessage()
        record.state = .submitting
        record.recoveryKind = .rejected

        let entry = WaitingEntry(refused: record)
        guard case .refused = entry.state else {
            Issue.record("a hub refusal should remain refused, got \(entry.state)")
            return
        }
        #expect(entry.actions == [.edit, .remove])
    }

    private func acceptedMessage() throws -> MutationRecord {
        let input = [InputItem(type: "text", text: "hello")]
        let intent = MutationIntent(
            targetRef: "local:s1",
            threadId: "thread-1",
            instanceId: "instance-1",
            payload: .start(TurnStartParams(ref: "local:s1", expectedInstanceId: "instance-1", input: input)),
            displayInput: input,
            composerText: "hello"
        )
        let store = MutationOutboxStore(
            persistence: InMemoryPersistence(), key: "waiting-entry-test", now: { Date(timeIntervalSince1970: 0) })
        return try store.enqueue(intent)
    }
}
