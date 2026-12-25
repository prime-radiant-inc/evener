import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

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

    @Test func aClearWithNoAnswerFromAStoppedSessionWaitsForThePerson() async throws {
        let runtime = makeRuntime()
        let (clear, message) = try await loseTheAnswer(runtime)
        connection.on(.evenerThreadHistoryRead) { _ in
            historyRead(status: ThreadStatusValue.notLoaded, authoritative: false)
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
}
