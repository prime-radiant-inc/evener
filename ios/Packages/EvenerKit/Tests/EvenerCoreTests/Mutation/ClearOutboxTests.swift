import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
private func clearReceipt(_ id: String) -> MutationReceipt {
    var receipt = receipt(id, projection: .reflected)
    receipt.threadId = "thread-2"
    receipt.instanceId = "instance-2"
    return receipt
}

/// What a Clear in the outbox means for the messages around it.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ClearOutboxTests {
    let connection = FakeHubConnection()
    let persistence = InMemoryPersistence()
    let clock = ManualClock()

    private func makeRuntime() -> MutationRuntime {
        let store = MutationOutboxStore(persistence: persistence, key: "hub-1", now: { [clock] in clock.wallTime() })
        return MutationRuntime(store: store, connection: connection, clock: clock)
    }

    private func send(_ value: String, on runtime: MutationRuntime, to target: MutationTarget = testTarget) throws -> MutationRecord {
        try runtime.submit(
            .send, to: target, input: [InputItem(type: InputItemTypeValue.text, text: value)],
            barrier: runtime.stopBarrier(for: target.ref))
    }

    /// Moves time past the longest settle backoff, then scans.
    private func scanPastBackoff(_ runtime: MutationRuntime) async {
        clock.advance(by: RetryBackoff.delay(afterFailures: .max))
        await runtime.scan()
    }

    private func unavailable(_ data: ErrorData) -> WireCallError {
        WireCallError(code: JSONRPCCode.unavailable, message: "refused", data: try? JSONValue(encoding: data))
    }

    // MARK: Refused

    @Test func aClearTheSessionDoesNotOfferLetsLaterMessagesGo() async throws {
        let runtime = makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { _ in throw unavailable(ErrorData(evenerErrorInfo: .actionUnavailable)) }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let clear = try runtime.clear(testTarget)
        let answer = try send("answer", on: runtime)
        #expect(await settled { runtime.store.accepted(answer.clientMutationId) != nil })
        #expect(runtime.refused(for: testTarget.ref).map(\.clientMutationId) == [clear.clientMutationId])
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .threadClear).count == 1)
    }

    // MARK: Accepted before the Clear

    /// The conversation in place of the cleared one, as a read shows it.
    private func replacementRead(authoritative: Bool = true) -> ThreadHistoryReadResponse {
        var read = historyRead(authoritative: authoritative)
        read.thread.id = "thread-2"
        read.thread.evener.instanceId = "instance-2"
        return read
    }

    private func acceptMessage(on runtime: MutationRuntime) async throws -> String {
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let message = try send("first", on: runtime)
        try #require(await settled { runtime.store.accepted(message.clientMutationId) != nil })
        return message.clientMutationId
    }

    @Test func aClearRetiresTheMessagesTheOldConversationAccepted() async throws {
        let runtime = makeRuntime()
        let message = try await acceptMessage(on: runtime)
        connection.on(.threadClear) { ThreadClearResponse(receipt: clearReceipt($0.clientMutationId)) }
        try runtime.clear(testTarget)
        #expect(await settled { runtime.store.accepted(message) == nil })
    }

    @Test func anotherClientsClearRetiresTheMessagesTheOldConversationAccepted() async throws {
        let runtime = makeRuntime()
        runtime.start()
        defer { runtime.close() }
        #expect(await settled { connection.isFollowed })
        let message = try await acceptMessage(on: runtime)
        clock.advance(by: .milliseconds(1))
        connection.on(.evenerThreadHistoryRead) { _ in replacementRead() }
        try connection.push(.evenerThreadResync, ThreadResyncParams(threadId: "thread-2", ref: testTarget.ref))
        #expect(await settled { runtime.store.accepted(message) == nil })
    }

    /// The hub shows the replacement from its saved record, and no daemon is
    /// there to say which messages still wait. A view that only stands in for
    /// a failed live read proves nothing.
    @Test(arguments: [true, false])
    func aSavedReplacementRetiresWhatTheOldConversationAccepted(noDaemon: Bool) async throws {
        let runtime = makeRuntime()
        let message = try await acceptMessage(on: runtime)
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = replacementRead(authoritative: false)
            read.thread.status = ThreadStatus(type: ThreadStatusValue.notLoaded)
            read.servedFrom = ThreadWireValues.ServedFrom.savedIndex
            read.fallbackReason = noDaemon ? "" : "live read failed"
            return read
        }
        await runtime.settle([testTarget.ref])
        #expect((runtime.store.accepted(message) == nil) == noDaemon)
    }

    /// A daemon on its way out does not know what became of the request.
    @Test func aClearThatMetAClosingDaemonIsAskedAgain() async throws {
        let runtime = makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { _ in
            throw unavailable(ErrorData(evenerErrorInfo: .actionUnavailable, mutationOutcome: .unknown, retryDisposition: .automatic))
        }
        let clear = try runtime.clear(testTarget)
        #expect(await settled { connection.calls(to: .threadClear).count == 1 })
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .threadClear).count == 2)
        #expect(runtime.store.outbox(clear.clientMutationId)?.state == .submitting)
    }

    // MARK: Unanswered

    /// The state a lost answer leaves: a Clear that went out on a connection
    /// that then dropped, a message behind it, and a session that has stopped.
    private func loseTheAnswer(_ runtime: MutationRuntime) async throws -> (clear: MutationRecord, message: MutationRecord) {
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { _ in throw HubConnectionError.connectionLost }
        let clear = try runtime.clear(testTarget)
        #expect(await settled { runtime.store.outbox(clear.clientMutationId)?.attempted == true })
        let message = try send("next", on: runtime)
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        return (clear, message)
    }

    /// Also where the hub sends no serving facts.
    @Test(arguments: [ThreadWireValues.ServedFrom.savedIndex, ""])
    func aClearWithNoAnswerFromAStoppedSessionWaitsForThePerson(servedFrom: String) async throws {
        let runtime = makeRuntime()
        let (clear, message) = try await loseTheAnswer(runtime)
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = historyRead(status: ThreadStatusValue.notLoaded, authoritative: false)
            read.servedFrom = servedFrom
            return read
        }
        let asked = connection.calls(to: .threadClear).count
        await runtime.connected(generation: 1)
        #expect(await settled { runtime.store.accepted(message.clientMutationId) != nil })
        let waiting = try #require(runtime.refused(for: testTarget.ref).first)
        #expect(waiting.clientMutationId == clear.clientMutationId)
        #expect(waiting.isUnansweredClear)
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .threadClear).count == asked)

        connection.on(.threadClear) { ThreadClearResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        #expect(try runtime.releaseUnansweredClear(clear.clientMutationId, on: testTarget.ref))
        #expect(await settled { connection.calls(to: .threadClear).count == asked + 1 })
        #expect(Set(try connection.params(of: .threadClear).map(\.clientMutationId)) == [clear.clientMutationId])
        #expect(await settled { runtime.refused(for: testTarget.ref).isEmpty && runtime.store.outbox(for: testTarget.ref).isEmpty })
    }

    @Test func aClearWithNoAnswerKeepsItsPlaceWhileOnlySavedHistoryAnswers() async throws {
        let runtime = makeRuntime()
        let (clear, message) = try await loseTheAnswer(runtime)
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = historyRead(status: ThreadStatusValue.notLoaded, authoritative: false)
            read.servedFrom = ThreadWireValues.ServedFrom.savedIndex
            read.fallbackReason = "liveReadFailed"
            return read
        }
        await runtime.connected(generation: 1)
        #expect(runtime.store.outbox(clear.clientMutationId)?.state == .blockedUnknown)
        #expect(runtime.store.outbox(message.clientMutationId)?.attempted == false)
    }

    // MARK: Messages behind a Clear

    @Test func aMessageWrittenAfterAClearGoesToTheNewConversation() async throws {
        let runtime = makeRuntime()
        let answer = Gate()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { params in
            await answer.wait()
            return ThreadClearResponse(receipt: clearReceipt(params.clientMutationId))
        }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        try runtime.clear(testTarget)
        #expect(await settled { answer.arrivals == 1 })
        _ = try send("during", on: runtime)
        #expect(connection.calls(to: .turnStart).isEmpty)
        answer.open()
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        // The phone still shows the cleared conversation until its next read.
        _ = try send("before the next read", on: runtime)
        #expect(await settled { connection.calls(to: .turnStart).count == 2 })
        #expect(try connection.params(of: .turnStart).map(\.expectedInstanceId) == ["instance-2", "instance-2"])
    }

    @Test func aClearThatWasRefusedMovesNoMessage() async throws {
        let runtime = makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { throw mutationError($0.clientMutationId, outcome: .notAccepted) }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        try runtime.clear(testTarget)
        _ = try send("next", on: runtime)
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(try connection.params(of: .turnStart).map(\.expectedInstanceId) == ["instance-1"])
    }

    /// The message was sent before the Clear, so the old conversation may have
    /// taken it already.
    @Test func aMessageRepeatedAfterAClearStaysWithTheOldConversation() async throws {
        let runtime = makeRuntime()
        connection.isConnected = false
        let first = try send("first", on: runtime)
        let refused = try #require(try runtime.store.transferToRecovery(
            first.clientMutationId, kind: .rejected, deliveryUncertain: true))
        try runtime.store.discardRecovery(first.clientMutationId, targetRef: testTarget.ref)
        clock.advance(by: .seconds(1))
        let clear = try runtime.clear(testTarget)
        try runtime.resend(refused, barrier: runtime.stopBarrier(for: testTarget.ref))
        try runtime.store.settleReceipt(
            clear.clientMutationId, projectionState: .reflected,
            replacement: MutationTarget(ref: testTarget.ref, threadId: "thread-2", instanceId: "instance-2"))
        let row = try #require(runtime.store.outbox(first.clientMutationId))
        #expect(row.instanceId == testTarget.instanceId)
    }

    /// The Clear was carried out, its answer was lost, and the phone still
    /// shows the conversation it cleared.
    @Test func aMessageWrittenBeforeTheReadBehindAnUnansweredClearIsNotRefused() async throws {
        let runtime = makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.threadClear) { _ in throw HubConnectionError.connectionLost }
        let clear = try runtime.clear(testTarget)
        #expect(await settled { runtime.store.outbox(clear.clientMutationId)?.attempted == true })
        connection.isConnected = false
        let message = try runtime.submit(
            .send, to: testTarget, input: [InputItem(type: InputItemTypeValue.text, text: "next")],
            barrier: runtime.stopBarrier(for: testTarget.ref), provisional: true)
        connection.isConnected = true
        connection.on(.evenerThreadHistoryRead) { _ in
            var capabilities = ThreadCapabilities()
            capabilities.send = true
            var read = historyRead(capabilities: capabilities)
            read.thread.id = "thread-2"
            read.thread.evener.instanceId = "instance-2"
            return read
        }
        connection.on(.threadClear) { ThreadClearResponse(receipt: clearReceipt($0.clientMutationId)) }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        await runtime.connected(generation: 1)
        #expect(await settled { runtime.store.accepted(message.clientMutationId) != nil })
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(try connection.params(of: .turnStart).map(\.expectedInstanceId) == ["instance-2"])
    }
}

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
        connection.on(.threadClear) { ThreadClearResponse(receipt: clearReceipt($0.clientMutationId)) }
        try runtime.clear(testTarget)
        #expect(await settled { runtime.heldByStop(for: testTarget.ref).isEmpty })

        let back = runtime.refused(for: testTarget.ref)
        #expect(back.map(\.clientMutationId) == [written.clientMutationId])
        #expect(back.first?.canRestoreDraft == true)
        #expect(back.first?.settleRefusal == .instanceChanged)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }
}
