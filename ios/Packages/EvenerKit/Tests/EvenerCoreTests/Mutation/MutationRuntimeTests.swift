import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from mobile-native/src/nativeMutationRuntime.test.ts and the
// dispatcher rules of appwire-client/typescript/state/mutation/dispatcher.ts.

/// What the daemon that serves a session says of the turn a Stop was pressed
/// against.
enum StoppedTurn: CaseIterable, Sendable {
    case runs
    case unfinishedAndAboutToRunAgain
    case waitingAsInput
    case missingFromTheChanges
    case overWhileAnotherRuns
    case ended
    case missingFromTheHistory

    static let id = "turn-stopped"

    /// Whether a Stop can still end it.
    var canRun: Bool {
        switch self {
        case .runs, .unfinishedAndAboutToRunAgain, .waitingAsInput, .missingFromTheChanges: true
        case .overWhileAnotherRuns, .ended, .missingFromTheHistory: false
        }
    }

    var read: ThreadHistoryReadResponse {
        var read = historyRead(status: ThreadStatusValue.active)
        switch self {
        case .runs:
            read.thread.evener.activeTurnId = Self.id
        case .unfinishedAndAboutToRunAgain:
            read.thread.turns = [Turn(id: Self.id, status: "inProgress")]
        case .waitingAsInput:
            read.thread.evener.pendingMutations = [PendingMutation(clientMutationId: "elsewhere", turnId: Self.id)]
        case .missingFromTheChanges:
            read.deltaOnly = true
        case .overWhileAnotherRuns:
            read.thread.evener.activeTurnId = "turn-later"
        case .ended:
            read.thread.turns = [Turn(id: Self.id, status: "completed")]
        case .missingFromTheHistory:
            read.thread.turns = [Turn(id: "turn-later", status: "completed")]
        }
        return read
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct MutationRuntimeTests {
    let connection = FakeHubConnection()
    let persistence = InMemoryPersistence()
    let clock = ManualClock()

    func makeRuntime() throws -> MutationRuntime {
        let store = MutationOutboxStore(persistence: persistence, key: "hub-1", now: { [clock] in clock.wallTime() })
        return MutationRuntime(store: store, connection: connection, clock: clock)
    }

    /// Moves time past the longest settle backoff, then scans.
    private func scanPastBackoff(_ runtime: MutationRuntime) async {
        clock.advance(by: RetryBackoff.delay(afterFailures: .max))
        await runtime.scan()
    }

    private func text(_ value: String) -> [InputItem] {
        [InputItem(type: InputItemTypeValue.text, text: value)]
    }

    /// Answers every history read with `read`, and every turn/start with an
    /// applied pending receipt.
    private func answerReadsAndStarts(_ read: @escaping @MainActor () -> ThreadHistoryReadResponse = { historyRead() }) {
        connection.on(.evenerThreadHistoryRead) { _ in read() }
        connection.on(.turnStart) { params in
            TurnStartResponse(turn: Turn(id: "turn-1"), receipt: receipt(params.clientMutationId))
        }
    }

    @Test func aTargetStaysClosedUntilAnAuthoritativeReadOpensIt() async throws {
        let runtime = try makeRuntime()
        let read = Gate()
        connection.on(.evenerThreadHistoryRead) { _ in
            await read.wait()
            return historyRead()
        }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }

        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { read.arrivals == 1 })
        #expect(connection.calls(to: .turnStart).isEmpty)
        #expect(!runtime.isOpen(testTarget.ref))

        read.open()
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        let sent = try #require(try connection.params(of: .turnStart).first)
        #expect(sent.clientMutationId == record.clientMutationId)
        #expect(sent.ref == testTarget.ref)
        #expect(sent.expectedInstanceId == "instance-1")
        #expect(sent.input == text("hello"))
        // The pending receipt keeps an accepted copy until a read shows it.
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.id) == [record.clientMutationId])
    }

    /// Until a turn takes them: a start runs by itself, a steer needs a turn
    /// to join and may have none.
    @Test func anAcceptedSteerIsNoLongerOnItsWayToTheSession() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        connection.on(.turnSteer) { TurnSteerResponse(receipt: receipt($0.clientMutationId)) }
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let start = try runtime.submit(.send, to: testTarget, input: text("one"), barrier: barrier)
        let steer = try runtime.submit(.steer, to: testTarget, input: text("two"), barrier: barrier)
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.delivery) == [.sending, .sending])
        #expect(await settled {
            [start, steer].allSatisfy { runtime.store.accepted($0.clientMutationId) != nil }
        })
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.delivery) == [.sending, .accepted])
    }

    @Test func aRecordIsWrittenBeforeAnyCallAndSurvivesARelaunch() async throws {
        connection.isConnected = false
        let record: MutationRecord
        do {
            // The first launch ends before it ever connects.
            let first = try makeRuntime()
            record = try first.submit(.queue, to: testTarget, input: text("offline"), barrier: first.stopBarrier(for: testTarget.ref))
        }
        #expect(connection.calls.isEmpty)

        let relaunched = try makeRuntime()
        #expect(relaunched.store.outbox(record.clientMutationId)?.state == .submitting)
        connection.isConnected = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        await relaunched.connected(generation: 1)
        let sent = try connection.params(of: .turnQueue)
        #expect(sent.map(\.clientMutationId) == [record.clientMutationId])
        #expect(relaunched.store.accepted(record.clientMutationId)?.queueEntryIds == ["q1"])
        #expect(relaunched.pendingInputs(for: testTarget.ref).map(\.delivery) == [.queued])
    }

    @Test func messagesGoOneAtATimeInOrder() async throws {
        let runtime = try makeRuntime()
        let reply = Gate()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnStart) { params in
            await reply.wait()
            return TurnStartResponse(receipt: receipt(params.clientMutationId))
        }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let first = try runtime.submit(.send, to: testTarget, input: text("one"), barrier: barrier)
        let second = try runtime.submit(.queue, to: testTarget, input: text("two"), barrier: barrier)
        #expect(await settled { reply.arrivals == 1 })
        #expect(connection.calls(to: .turnQueue).isEmpty)
        reply.open()
        #expect(await settled { connection.calls(to: .turnQueue).count == 1 })
        #expect(connection.calls.map(\.method).filter { $0 != "evener/thread/history/read" } == ["turn/start", "turn/queue"])
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [first.clientMutationId])
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == [second.clientMutationId])
    }

    @Test func aLostReplyIsSentAgainUnderTheSameIdOnTheNextScan() async throws {
        let runtime = try makeRuntime()
        var failNext = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.handlers["turn/start"] = { params in
            if failNext {
                failNext = false
                throw HubConnectionError.connectionLost
            }
            let id = try params.decode(TurnStartParams.self).clientMutationId
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == true })
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .submitting)

        await runtime.scan()
        let sent = try connection.params(of: .turnStart).map(\.clientMutationId)
        #expect(sent == [record.clientMutationId, record.clientMutationId])
        #expect(runtime.store.accepted(record.clientMutationId) != nil)
    }

    @Test func anUnknownOutcomeIsNeverResentUntilAReadSettlesIt() async throws {
        let runtime = try makeRuntime()
        var reads = 0
        connection.on(.evenerThreadHistoryRead) { _ in
            reads += 1
            return historyRead()
        }
        var refuse = true
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            if refuse {
                refuse = false
                throw mutationError(id, outcome: .unknown, retry: .blocked)
            }
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.state == .blockedUnknown })
        #expect(!runtime.isOpen(testTarget.ref))
        let readsBefore = reads

        // A read that names the id proves it landed: nothing is resent.
        connection.on(.evenerThreadHistoryRead) { _ in
            reads += 1
            return historyRead(recorded: [record.clientMutationId])
        }
        await runtime.scan()
        #expect(reads == readsBefore + 1)
        #expect(runtime.store.outbox(record.clientMutationId) == nil)
        #expect(connection.calls(to: .turnStart).count == 1)
        #expect(runtime.isOpen(testTarget.ref))
    }

    @Test func anAuthoritativeReadThatProvesAParkedMessageAbsentSendsItAgainUnderItsId() async throws {
        let runtime = try makeRuntime()
        var refuse = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            if refuse {
                refuse = false
                throw mutationError(id, outcome: .unknown, retry: .blocked)
            }
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.state == .blockedUnknown })
        await runtime.scan()
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [record.clientMutationId, record.clientMutationId])
        #expect(runtime.store.accepted(record.clientMutationId) != nil)
    }

    @Test func aNonAuthoritativeReadParksAttemptedWorkInsteadOfResendingIt() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.timedOut }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == true })

        connection.generation = 2
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        await runtime.connected(generation: 2)
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .blockedUnknown)
        #expect(connection.calls(to: .turnStart).count == 1)
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.delivery) == [.uncertain])

        // The scan keeps reading until a read can tell, with no reconnect.
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(recorded: [record.clientMutationId]) }
        await scanPastBackoff(runtime)
        #expect(runtime.store.outbox(record.clientMutationId) == nil)
        #expect(connection.calls(to: .turnStart).count == 1)
    }

    @Test(arguments: [(ThreadStatusValue.restartRequired, false), (ThreadStatusValue.idle, true)])
    func aSessionNeedingARestartOrResumeHoldsEvenUnattemptedWork(status: String, resumeRequired: Bool) async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts { historyRead(status: status, resumeRequired: resumeRequired) }
        let record = try runtime.submit(.send, to: testTarget, input: text("held"), barrier: runtime.stopBarrier(for: testTarget.ref))
        await runtime.settle([testTarget.ref])
        #expect(!runtime.isOpen(testTarget.ref))
        #expect(connection.calls(to: .turnStart).isEmpty)

        answerReadsAndStarts()
        await scanPastBackoff(runtime)
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [record.clientMutationId])
    }

    @Test func aWaitingMessageNeverResumesASavedForeignHarnessButStillResumesANativeSession() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts { historyRead(resumeRequired: true, harness: "codex") }
        // A recovery send parked before the harness identity was known.
        let record = try runtime.submit(
            .resumeAndSend, to: testTarget, input: text("parked draft"), barrier: runtime.stopBarrier(for: testTarget.ref))
        await runtime.settle([testTarget.ref])
        #expect(connection.calls(to: .threadResume).isEmpty)
        #expect(connection.calls(to: .turnStart).isEmpty)
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .submitting)
        #expect(!runtime.isOpen(testTarget.ref))

        // The same waiting message resumes a native session on its own. The
        // read reports the fence only until the resume lands — a live owner
        // serves reads without it — or the runtime would correctly keep
        // holding the row for a session that still needs a resume.
        var resumed = false
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(resumeRequired: !resumed) }
        connection.on(.threadResume) { _ in
            resumed = true
            return ThreadResumeResponse(thread: historyRead().thread)
        }
        await runtime.settle([testTarget.ref])
        #expect(try connection.params(of: .threadResume) == [ThreadResumeParams(ref: testTarget.ref)])
        #expect(await settled { runtime.store.outbox(record.clientMutationId) == nil })
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [record.clientMutationId])
    }

    @Test func aReconnectClosesEveryTargetUntilItsNextRead() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        await runtime.connected(generation: 1)
        try runtime.submit(.send, to: testTarget, input: text("first"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.isOpen(testTarget.ref) })

        connection.generation = 2
        #expect(!runtime.isOpen(testTarget.ref))
        await runtime.connected(generation: 2)
        #expect(runtime.isOpen(testTarget.ref))
    }

    @Test func stopCancelsWaitingMessagesAndTheInterruptStillGoes() async throws {
        let runtime = try makeRuntime()
        connection.isConnected = false
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let queued = try runtime.submit(.queue, to: testTarget, input: text("never sent"), barrier: barrier)
        let interrupt = try runtime.stop(testTarget, runningTurnId: nil)
        #expect(runtime.store.outbox(queued.clientMutationId)?.state == .canceled)
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [queued.clientMutationId])

        connection.isConnected = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: ThreadStatusValue.active) }
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        await runtime.connected(generation: 1)
        #expect(try connection.params(of: .turnInterrupt).map(\.clientMutationId) == [interrupt.clientMutationId])
        #expect(try connection.params(of: .turnInterrupt).first?.expectedInstanceId == "instance-1")
        #expect(connection.calls(to: .turnQueue).isEmpty)
        // Stop keeps no copy once applied.
        #expect(runtime.store.outbox(interrupt.clientMutationId) == nil)
        #expect(runtime.store.accepted(interrupt.clientMutationId) == nil)
    }

    /// A read of saved history, as a hub answers for a session no daemon
    /// serves, or (with `fallback`) for one whose daemon it could not read.
    private func savedRead(
        status: String = ThreadStatusValue.notLoaded, servedFrom: String = ThreadWireValues.ServedFrom.savedIndex,
        fallback: String = "", harness: String = ""
    ) -> ThreadHistoryReadResponse {
        var read = historyRead(status: status, authoritative: false, resumeRequired: !harness.isEmpty, harness: harness)
        read.servedFrom = servedFrom
        read.fallbackReason = fallback
        return read
    }

    /// Records a queued message as a press does, but starts no work for it.
    private func recordQueued(_ value: String, on runtime: MutationRuntime) throws -> MutationRecord {
        let input = text(value)
        return try runtime.store.enqueue(MutationIntent(
            targetRef: testTarget.ref, threadId: testTarget.threadId, instanceId: testTarget.expectedInstanceId,
            payload: MutationPayload(.queue, to: testTarget, input: input), displayInput: input
        ), barrier: runtime.stopBarrier(for: testTarget.ref))
    }

    /// A message a Stop held, then that Stop, whose answer is lost with the
    /// connection. Returns on the next connection, before any read of it. The
    /// Stop went out once, and nothing the press started still runs: its one
    /// piece of work ends as the connection drops.
    private func loseStop(
        _ runtime: MutationRuntime, knowsTurn: Bool = true
    ) async throws -> (held: MutationRecord, stop: MutationRecord) {
        answerReadsAndStarts { StoppedTurn.runs.read }
        connection.handlers["turn/interrupt"] = { [unowned connection] _ in
            connection.isConnected = false
            throw HubConnectionError.connectionLost
        }
        let held = try recordQueued("held", on: runtime)
        let stop = try runtime.stop(testTarget, runningTurnId: knowsTurn ? StoppedTurn.id : nil)
        #expect(await settled { !connection.isConnected })
        #expect(runtime.store.outbox(stop.clientMutationId)?.attempted == true)
        connection.isConnected = true
        connection.generation = 2
        return (held, stop)
    }

    @Test(arguments: [true, false])
    func aStopWhoseSessionLostItsDaemonLetsTheNextMessageGo(writtenBeforeTheRead: Bool) async throws {
        let runtime = try makeRuntime()
        let (held, stop) = try await loseStop(runtime)
        let sent = connection.calls(to: .turnInterrupt).count
        let epoch = runtime.store.stopEpoch(of: testTarget.ref)
        let writeNext = {
            try runtime.submit(.send, to: testTarget, input: text("next"), barrier: runtime.stopBarrier(for: testTarget.ref))
        }

        answerReadsAndStarts { savedRead() }
        let written = try writtenBeforeTheRead ? writeNext() : nil
        await runtime.connected(generation: 2)
        let next = try written ?? writeNext()
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [next.clientMutationId])
        #expect(runtime.store.outbox(stop.clientMutationId) == nil)
        #expect(connection.calls(to: .turnInterrupt).count == sent)
        // What the Stop held waits for the person, as after an answered one.
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [held.clientMutationId])
        #expect(connection.calls(to: .turnQueue).isEmpty)
        #expect(runtime.store.stopEpoch(of: testTarget.ref) == epoch)
    }

    @Test func aLostStopThatHoldsNoMessageEndsTheTurnItsSessionRunsAgain() async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime)
        runtime.start()
        defer { runtime.close() }
        #expect(await settled { connection.isFollowed })
        let sent = connection.calls(to: .turnInterrupt).count
        answerReadsAndStarts { savedRead() }
        await runtime.connected(generation: 2)
        #expect(runtime.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)
        #expect(connection.calls(to: .turnInterrupt).count == sent)

        // By itself it causes no reads: only something else starts a daemon.
        let calls = connection.calls.count
        await scanPastBackoff(runtime)
        await scanPastBackoff(runtime)
        #expect(connection.calls.count == calls)

        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        answerReadsAndStarts { StoppedTurn.runs.read }
        try connection.push(.evenerThreadResync, ThreadResyncParams(threadId: testTarget.threadId, ref: testTarget.ref))
        #expect(await settled { runtime.store.outbox(stop.clientMutationId) == nil })
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .turnInterrupt).count == sent + 1)
    }

    /// The conversation reads its session when it opens, so the Stop does too.
    @Test func openingTheConversationSendsAStopThatWaitedForADaemon() async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime)
        answerReadsAndStarts { savedRead() }
        await runtime.connected(generation: 2)
        let sent = connection.calls(to: .turnInterrupt).count
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }

        let source = FakeThreadSource()
        source.response = StoppedTurn.runs.read
        runtime.attach(source, to: testTarget.ref)
        #expect(await settled { runtime.store.outbox(stop.clientMutationId) == nil })
        #expect(connection.calls(to: .turnInterrupt).count == sent + 1)
    }

    /// The request names no turn, so it must not reach a later one.
    @Test(arguments: StoppedTurn.allCases)
    func aLostStopGoesAgainOnlyWhileItsTurnCanRun(_ turn: StoppedTurn) async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime)
        answerReadsAndStarts { savedRead() }
        await runtime.connected(generation: 2)
        #expect(runtime.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)
        let sent = connection.calls(to: .turnInterrupt).count
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }

        answerReadsAndStarts { turn.read }
        connection.generation = 3
        await runtime.connected(generation: 3)
        #expect(await settled { runtime.store.outbox(stop.clientMutationId) == nil })
        #expect(connection.calls(to: .turnInterrupt).count == sent + (turn.canRun ? 1 : 0))
    }

    @Test(arguments: [true, false])
    func aLostStopIsOverWhenThePhoneDoesNotKnowItsTurn(daemonRuns: Bool) async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime, knowsTurn: false)
        let sent = connection.calls(to: .turnInterrupt).count
        answerReadsAndStarts { daemonRuns ? StoppedTurn.runs.read : savedRead() }
        await runtime.connected(generation: 2)
        #expect(runtime.store.outbox(stop.clientMutationId) == nil)
        #expect(connection.calls(to: .turnInterrupt).count == sent)
    }

    @Test func aLostStopDoesNotOutliveTheApp() async throws {
        let closed = try makeRuntime()
        let (_, stop) = try await loseStop(closed)
        answerReadsAndStarts { savedRead() }
        await closed.connected(generation: 2)
        #expect(closed.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)
        closed.close()
        let sent = connection.calls(to: .turnInterrupt).count

        let runtime = try makeRuntime()
        #expect(runtime.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)
        answerReadsAndStarts { StoppedTurn.runs.read }
        connection.generation = 3
        await runtime.connected(generation: 3)
        #expect(runtime.store.outbox(stop.clientMutationId) == nil)
        #expect(connection.calls(to: .turnInterrupt).count == sent)
    }

    /// Both answers are lost: the message that went out first, and the Stop
    /// that followed it. The Stop wins until the person sends the message.
    @Test func aLostStopHoldsTheLostMessageBeforeIt() async throws {
        let runtime = try makeRuntime()
        let (sent, next) = try await loseAnswer(runtime)
        answerReadsAndStarts { historyRead(status: ThreadStatusValue.active) }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.connectionLost }
        connection.handlers["turn/interrupt"] = { _ in throw HubConnectionError.connectionLost }
        let stop = try runtime.stop(testTarget, runningTurnId: StoppedTurn.id)
        // The press's one piece of work ends with the message's second loss.
        #expect(await settled { connection.calls(to: .turnStart).count == 2 })
        try runtime.store.markAttempted(stop.clientMutationId)
        let starts = connection.calls(to: .turnStart).count
        let stops = connection.calls(to: .turnInterrupt).count

        answerReadsAndStarts { savedRead() }
        connection.generation = 3
        await runtime.connected(generation: 3)
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .turnStart).count == starts)
        #expect(connection.calls(to: .turnInterrupt).count == stops)
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [sent, next].map(\.clientMutationId))
        #expect(runtime.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)

        #expect(try runtime.releaseCanceled(
            sent.clientMutationId, on: testTarget.ref, barrier: runtime.stopBarrier(for: testTarget.ref)
        ))
        #expect(await settled { connection.calls(to: .turnStart).count == starts + 1 })
        #expect(runtime.store.outbox(stop.clientMutationId) == nil)
        #expect(connection.calls(to: .turnInterrupt).count == stops)
    }

    /// A failed live read, a hub that says nothing about how it answered, and
    /// a daemon that needs a restart: a turn may still be running.
    @Test(arguments: [
        (ThreadStatusValue.notLoaded, ThreadWireValues.ServedFrom.savedIndex, "live-read-failed"),
        (ThreadStatusValue.notLoaded, "", ""),
        (ThreadStatusValue.restartRequired, ThreadWireValues.ServedFrom.savedIndex, ""),
    ])
    func aStopWaitsWhileItsDaemonMayStillRun(status: String, servedFrom: String, fallback: String) async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime)
        answerReadsAndStarts { savedRead(status: status, servedFrom: servedFrom, fallback: fallback) }
        await runtime.connected(generation: 2)
        try runtime.submit(.send, to: testTarget, input: text("next"), barrier: runtime.stopBarrier(for: testTarget.ref))
        await scanPastBackoff(runtime)
        #expect(runtime.store.outbox(stop.clientMutationId)?.state == .blockedUnknown)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }

    @Test func aLostStopOfAStoppedForeignHarnessSettlesWhileMessagesWaitForItsResume() async throws {
        let runtime = try makeRuntime()
        let (_, stop) = try await loseStop(runtime)
        answerReadsAndStarts { savedRead(harness: "codex") }
        await runtime.connected(generation: 2)
        // The message starts the read that settles the Stop: the scan leaves a
        // Stop with nothing behind it alone.
        let next = try runtime.submit(.send, to: testTarget, input: text("next"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(stop.clientMutationId) == nil })
        await scanPastBackoff(runtime)
        #expect(runtime.store.outbox(next.clientMutationId)?.state == .submitting)
        #expect(connection.calls(to: .turnStart).isEmpty)
        #expect(connection.calls(to: .threadResume).isEmpty)
    }

    /// A message whose answer was lost with the connection, and one queued
    /// behind it. The next connection's hub runs no daemon for the session.
    /// Nothing the submission started still runs on return.
    private func loseAnswer(_ runtime: MutationRuntime) async throws -> (sent: MutationRecord, next: MutationRecord) {
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.connectionLost }
        let sent = try runtime.submit(.send, to: testTarget, input: text("sent"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        let next = try recordQueued("next", on: runtime)
        connection.generation = 2
        answerReadsAndStarts { savedRead() }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        return (sent, next)
    }

    /// The messages sent so far, by id and in order.
    private func sentMessages() throws -> [String] {
        try connection.calls.filter { ["turn/start", "turn/queue"].contains($0.method) }.map { call in
            try #require(call.params["clientMutationId"]?.stringValue)
        }
    }

    @Test func aMessageWithNoAnswerGoesAgainUnderItsIdBeforeLaterOnesOnceNoDaemonRunsItsSession() async throws {
        let runtime = try makeRuntime()
        let (sent, next) = try await loseAnswer(runtime)

        await runtime.connected(generation: 2)
        #expect(try sentMessages() == [sent, sent, next].map(\.clientMutationId))
        // Nothing goes out, and nothing is asked, once all have an answer.
        let calls = connection.calls.count
        await scanPastBackoff(runtime)
        await scanPastBackoff(runtime)
        #expect(connection.calls.count == calls)
    }

    @Test func aMessageThatGetsNoAnswerFromAnyDaemonItStartsGoesAgainAfterGrowingPauses() async throws {
        let runtime = try makeRuntime()
        let (sent, next) = try await loseAnswer(runtime)
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            throw mutationError(id, outcome: .unknown, retry: .blocked)
        }
        await runtime.connected(generation: 2)
        #expect(try sentMessages() == [sent, sent].map(\.clientMutationId))

        var sentAt: [Int] = []
        for second in 1...8 {
            clock.advance(by: .seconds(1))
            let before = connection.calls(to: .turnStart).count
            await runtime.scan()
            if connection.calls(to: .turnStart).count > before { sentAt.append(second) }
        }
        #expect(sentAt == [1, 3, 7])

        answerReadsAndStarts { savedRead() }
        await scanPastBackoff(runtime)
        #expect(try sentMessages() == [sent, sent, sent, sent, sent, sent, next].map(\.clientMutationId))
    }

    @Test func aMessageWithNoAnswerThatAStopFollowedIsHeldOnceNoDaemonRunsItsSession() async throws {
        let runtime = try makeRuntime()
        let (sent, next) = try await loseAnswer(runtime)
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        connection.isConnected = false
        try runtime.stop(testTarget, runningTurnId: nil)
        connection.isConnected = true

        await runtime.connected(generation: 2)
        #expect(try sentMessages() == [sent.clientMutationId])
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [sent, next].map(\.clientMutationId))

        // The person's own release sends the original, which can run only once.
        #expect(try runtime.releaseCanceled(
            sent.clientMutationId, on: testTarget.ref, barrier: runtime.stopBarrier(for: testTarget.ref)
        ))
        #expect(await settled { connection.calls(to: .turnStart).count == 2 })
        #expect(try sentMessages() == [sent, sent].map(\.clientMutationId))
    }

    @Test func aDiscardedMessageWithNoAnswerNeverGoesAgain() async throws {
        let runtime = try makeRuntime()
        let (sent, next) = try await loseAnswer(runtime)
        answerReadsAndStarts { savedRead(fallback: "live-read-failed") }
        await runtime.connected(generation: 2)
        #expect(try runtime.discardUndelivered(sent.clientMutationId, on: testTarget.ref))

        answerReadsAndStarts { savedRead() }
        await scanPastBackoff(runtime)
        #expect(await settled { connection.calls(to: .turnQueue).count == 1 })
        #expect(try sentMessages() == [sent, next].map(\.clientMutationId))
    }

    /// A daemon may still run where saved history stands in for a failed live
    /// read or a hub that says nothing about how it answered. A session the
    /// person stopped waits for their resume.
    @Test(arguments: [
        (ThreadWireValues.ServedFrom.savedIndex, "live-read-failed", false),
        ("", "", false),
        (ThreadWireValues.ServedFrom.savedIndex, "", true),
    ])
    func aMessageWithNoAnswerWaitsWhileItsDaemonMayRunOrThePersonHasToResume(
        servedFrom: String, fallback: String, resumeRequired: Bool
    ) async throws {
        let runtime = try makeRuntime()
        let (sent, _) = try await loseAnswer(runtime)
        answerReadsAndStarts {
            var read = savedRead(servedFrom: servedFrom, fallback: fallback)
            read.thread.evener.resumeRequired = resumeRequired
            return read
        }

        await runtime.connected(generation: 2)
        await scanPastBackoff(runtime)
        #expect(runtime.pendingInputs(for: testTarget.ref).first?.delivery == .uncertain)
        #expect(try sentMessages() == [sent.clientMutationId])
    }

    @Test func aSendPressedBeforeAStopThatLandedFirstIsBornHeld() async throws {
        let runtime = try makeRuntime()
        connection.isConnected = false
        let press = runtime.stopBarrier(for: testTarget.ref)
        try runtime.stop(testTarget, runningTurnId: nil)
        let late = try runtime.submit(.send, to: testTarget, input: text("late"), barrier: press)
        #expect(late.state == .canceled)

        connection.isConnected = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        await runtime.connected(generation: 1)
        #expect(connection.calls(to: .turnStart).isEmpty)

        // Send now moves it behind the interrupt and sends it.
        #expect(try runtime.releaseCanceled(late.clientMutationId, on: testTarget.ref, barrier: runtime.stopBarrier(for: testTarget.ref)))
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
    }

    @Test func discardingAnUncertainHeadLetsTheNextMessageGo() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            throw mutationError(id, outcome: .unknown, retry: .blocked)
        }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let head = try runtime.submit(.send, to: testTarget, input: text("uncertain"), barrier: barrier)
        #expect(await settled { runtime.store.outbox(head.clientMutationId)?.state == .blockedUnknown })
        let next = try runtime.submit(.queue, to: testTarget, input: text("next"), barrier: barrier)
        await scanPastBackoff(runtime)
        #expect(connection.calls(to: .turnQueue).isEmpty)

        #expect(try runtime.discardUndelivered(head.clientMutationId, on: testTarget.ref))
        await scanPastBackoff(runtime)
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == [next.clientMutationId])
    }

    /// A stopped session that cannot start answers its messages like this for
    /// as long as the cause lasts. The message is on offer to discard between
    /// two attempts, also after a relaunch, and never while one is out.
    @Test func aMessageTheHubKeepsRefusingCanBeDiscardedAndTheNextOneGoes() async throws {
        let out = Gate()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: ThreadStatusValue.notLoaded) }
        connection.handlers["turn/start"] = { params in
            if out.arrivals == 0 { await out.wait() }
            throw mutationError(
                try params.decode(TurnStartParams.self).clientMutationId, outcome: .notAccepted, retry: .automatic)
        }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let first = try makeRuntime()
        let barrier = first.stopBarrier(for: testTarget.ref)
        let head = try first.submit(.send, to: testTarget, input: text("cannot start"), barrier: barrier)
        let next = try first.submit(.queue, to: testTarget, input: text("next"), barrier: barrier)
        #expect(await settled { out.arrivals == 1 })
        #expect(try !first.discardUndelivered(head.clientMutationId, on: testTarget.ref))
        out.open()
        #expect(await settled { first.store.outbox(head.clientMutationId)?.attempted == false })

        let relaunched = try makeRuntime()
        await relaunched.connected(generation: 1)
        #expect(connection.calls(to: .turnStart).count == 2)
        #expect(connection.calls(to: .turnQueue).isEmpty)

        #expect(try relaunched.discardUndelivered(head.clientMutationId, on: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnQueue).count == 1 })
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == [next.clientMutationId])
        #expect(connection.calls(to: .turnStart).count == 2)
    }

    @Test func aDrainsReceiptSettlesTheQueuedMessagesItConsumed() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: ThreadStatusValue.active, queued: []) }
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let queued = try runtime.submit(.queue, to: testTarget, input: text("queued"), barrier: barrier)
        #expect(await settled { runtime.store.accepted(queued.clientMutationId) != nil })

        connection.on(.turnDrainAsSteer) {
            TurnDrainAsSteerResponse(
                receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"], consumed: [queued.clientMutationId]))
        }
        let drain = try runtime.submit(.drain(expectedQueueRevision: 7), to: testTarget, input: text("now"), barrier: barrier)
        #expect(await settled { connection.calls(to: .turnDrainAsSteer).count == 1 })
        #expect(await settled { runtime.store.accepted(queued.clientMutationId) == nil })
        let sent = try #require(try connection.params(of: .turnDrainAsSteer).first)
        #expect(sent.expectedQueueRevision == 7)
        #expect(sent.clientMutationId == drain.clientMutationId)
        #expect(sent.input == text("now"))
        // The steer's own copy says which queue entries left with it.
        #expect(await settled { runtime.store.accepted(drain.clientMutationId) != nil })
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.takenEntryIds) == [["q1"]])
    }

    /// A steer of the queue alone has nothing to show beside the messages it
    /// took. It keeps its row when none of them has one.
    @Test func aSteerOfTheQueueAloneShowsOnlyTheMessagesItTook() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: ThreadStatusValue.active, queued: []) }
        connection.on(.turnDrainAsSteer) {
            TurnDrainAsSteerResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"]))
        }
        let drain = try runtime.submit(
            .drain(expectedQueueRevision: 7), to: testTarget, input: [], barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(drain.clientMutationId) != nil })
        let pending = runtime.pendingInputs(for: testTarget.ref)
        #expect(pending.map(\.id) == [drain.clientMutationId])

        let listed = PendingRows(
            queue: QueueState(depth: 1, ids: ["q1"], texts: ["first"]), statusType: ThreadStatusValue.active, pending: pending)
        #expect(listed.shown.map(\.origin) == [.queue(index: 0, entryId: "q1")])

        let first = PendingMutation(
            clientMutationId: "m1", method: "turn/queue", input: text("first"), executionState: "accepted",
            queueEntryIds: ["q1"])
        let left = PendingRows(
            queue: QueueState(), statusType: ThreadStatusValue.active, pending: pending, projected: [first])
        #expect(left.shown.map(\.origin) == [.pending(clientMutationId: "m1")])

        let alone = PendingRows(queue: QueueState(), statusType: ThreadStatusValue.active, pending: pending)
        #expect(alone.shown.map(\.origin) == [.pending(clientMutationId: drain.clientMutationId)])
    }

    @Test func aPromoteNamesItsQueuedEntryAndShowsTheQueuedText() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: ThreadStatusValue.active) }
        connection.on(.turnPromoteQueuedAsSteer) {
            TurnPromoteQueuedAsSteerResponse(receipt: receipt($0.clientMutationId, projection: .reflected))
        }
        let record = try runtime.submit(
            .promote(index: 2, entryId: "entry-2"),
            to: testTarget,
            input: [],
            display: text("queued words"),
            barrier: runtime.stopBarrier(for: testTarget.ref)
        )
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.text) == ["queued words"])
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.kind) == [.promote])
        #expect(await settled { connection.calls(to: .turnPromoteQueuedAsSteer).count == 1 })
        let sent = try #require(try connection.params(of: .turnPromoteQueuedAsSteer).first)
        #expect(sent.index == 2)
        #expect(sent.expectedEntryId == "entry-2")
        #expect(sent.clientMutationId == record.clientMutationId)
    }

    enum LeavesTheQueue: CaseIterable {
        case beforeTheRefusal, afterTheRefusal, betweenLaunches
    }

    /// The hub refuses to steer a message whose turn ended first. The message
    /// runs from the queue then, or was cancelled there, and must not stand
    /// beside itself as one that was not sent.
    @Test(arguments: LeavesTheQueue.allCases)
    func aRefusedPromotionGoesOnceItsMessageHasLeftTheQueue(_ moment: LeavesTheQueue) async throws {
        let runtime = try makeRuntime()
        let ref = testTarget.ref
        var pending = [PendingMutation(clientMutationId: "queued", queueEntryIds: ["entry-1"])]
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = historyRead(status: ThreadStatusValue.active)
            read.thread.evener.pendingMutations = pending
            return read
        }
        connection.on(.turnPromoteQueuedAsSteer) { params -> TurnPromoteQueuedAsSteerResponse in
            if moment == .beforeTheRefusal { pending = [] }
            throw mutationError(params.clientMutationId, outcome: .notAccepted)
        }
        runtime.start()
        #expect(await settled { connection.isFollowed })
        let steer = try runtime.submit(
            .promote(index: 0, entryId: "entry-1"), to: testTarget, input: [], display: text("hello"),
            barrier: runtime.stopBarrier(for: ref))
        #expect(await settled { runtime.store.outbox(steer.clientMutationId) == nil })
        if moment == .beforeTheRefusal {
            #expect(await settled { runtime.refused(for: ref).isEmpty })
            return
        }
        #expect(runtime.store.recovery(steer.clientMutationId) != nil)

        // While the message waits, the refusal stands.
        await runtime.connected(generation: 1)
        try connection.push(
            .threadPendingMutationsChanged, PendingMutationsChangedParams(threadId: "thread-1", ref: ref, pendingMutations: pending))
        try connection.push(.threadPendingMutationsChanged, PendingMutationsChangedParams(threadId: "thread-2", ref: "local:s2"))
        for _ in 0..<50 { await Task.yield() }
        #expect(runtime.refused(for: ref).map(\.clientMutationId) == [steer.clientMutationId])

        pending = []
        if moment == .betweenLaunches {
            runtime.close()
            let relaunched = try makeRuntime()
            await relaunched.connected(generation: 1)
            #expect(relaunched.refused(for: ref).isEmpty)
        } else {
            try connection.push(.threadPendingMutationsChanged, PendingMutationsChangedParams(threadId: "thread-1", ref: ref))
            #expect(await settled { runtime.refused(for: ref).isEmpty })
        }
    }

    @Test func anAuthoritativeReadRetiresAnAcceptedCopyItCannotName() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        clock.advance(by: .seconds(1))
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)
    }

    @Test func aReadNamingAnAcceptedCopyInItsPendingProjectionSettlesIt() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        // Named anywhere in an authoritative read means the hub holds it;
        // from here the thread's own projection shows it.
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false, pending: [record.clientMutationId]) }
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
    }

    /// An accepted start counts as this phone's own send on its way, and the
    /// next message queues behind it. One whose turn ended before the
    /// conversation held it is on its way to nothing: a message queued behind it
    /// would wait with what the Stop parked.
    @Test func aStartThatEndedHoldsBackNoLaterMessage() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        runtime.start()
        #expect(await settled { connection.isFollowed })
        let ref = testTarget.ref
        let start = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: ref))
        #expect(await settled { runtime.store.accepted(start.clientMutationId) != nil })
        func push(executionState: String) throws {
            let pending = PendingMutation(clientMutationId: start.clientMutationId, method: "turn/start", executionState: executionState)
            try connection.push(
                .threadPendingMutationsChanged, PendingMutationsChangedParams(threadId: "thread-1", ref: ref, pendingMutations: [pending]))
        }

        try push(executionState: "claimed")
        for _ in 0..<50 { await Task.yield() }
        #expect(runtime.hasPendingSend(to: ref, on: nil))

        try push(executionState: "failureRecording")
        #expect(await settled { !runtime.hasPendingSend(to: ref, on: nil) })
    }

    @Test func aNonAuthoritativeReadNeverRetiresAnAcceptedCopy() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        clock.advance(by: .seconds(1))
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(record.clientMutationId) != nil)
    }

    @Test func pendingInputsListOldestFirstAcrossAcceptedAndWaitingMessages() throws {
        connection.isConnected = false
        let runtime = try makeRuntime()
        let barrier = runtime.stopBarrier(for: testTarget.ref)
        let older = try runtime.submit(.send, to: testTarget, input: text("older"), barrier: barrier)
        try runtime.store.settleReceipt(older.clientMutationId, projectionState: .pending)
        clock.advance(by: .seconds(1))
        let newer = try runtime.submit(.queue, to: testTarget, input: text("newer"), barrier: barrier)

        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.id) == [older.clientMutationId, newer.clientMutationId])
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.kind) == [.send, .queue])
    }

    @Test func liveFramesSettleOnlyTheIdsTheyName() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        var other = HistoryUpdatedParams()
        var item = ThreadItem()
        item.clientMutationId = "someone-else"
        other.items = [item]
        runtime.settleIdentities(settledMutationIds(other))
        #expect(runtime.store.accepted(record.clientMutationId) != nil)

        var mine = HistoryUpdatedParams()
        item.clientMutationId = record.clientMutationId
        mine.items = [item]
        runtime.settleIdentities(settledMutationIds(mine))
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
    }

    @Test func theStatusCallAsksAboutUnnamedAcceptedCopiesOnlyBehindItsFlag() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        // A copy accepted after the read began is not pruned by absence.
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        await runtime.settle([testTarget.ref])
        #expect(connection.calls(to: .evenerMutationStatus).isEmpty)

        connection.features.mutationStatusV1 = true
        connection.on(.evenerMutationStatus) { params in
            MutationStatusResponse(receipts: params.clientMutationIds.map { receipt($0, projection: .reflected) })
        }
        await runtime.settle([testTarget.ref])
        let asked = try #require(try connection.params(of: .evenerMutationStatus).first)
        #expect(asked.clientMutationIds == [record.clientMutationId])
        #expect(asked.ref == testTarget.ref)
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
    }

    @Test func aStatusCallOnAHubWithoutTheMethodSettlesNothing() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        connection.features.mutationStatusV1 = true
        connection.handlers["evener/mutation/status"] = { _ in
            throw WireCallError(code: JSONRPCCode.methodNotFound, message: "no", data: nil)
        }
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(record.clientMutationId) != nil)
    }

    @Test func acceptedCopiesUnderOneRefConsultTheirOwnJournals() async throws {
        let runtime = try makeRuntime()
        connection.features.mutationStatusV1 = true
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(authoritative: false) }
        var ids: [String: String] = [:]
        for journal in ["first", "replacement", ""] {
            var intent = textIntent("input", target: testTarget.ref, displayed: true)
            intent.threadId = journal.nonEmpty
            let record = try runtime.store.enqueue(intent)
            try runtime.store.settleReceipt(record.clientMutationId, projectionState: .pending)
            ids[journal] = record.clientMutationId
        }
        let expected = ids
        try #require(runtime.store.accepted(for: testTarget.ref).count == expected.count)
        connection.on(.evenerMutationStatus) { params in
            guard let id = expected[params.threadId], params.clientMutationIds == [id] else {
                return MutationStatusResponse()
            }
            return MutationStatusResponse(receipts: [receipt(id, projection: .reflected)])
        }
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(for: testTarget.ref).isEmpty)
        #expect(try Set(connection.params(of: .evenerMutationStatus).map(\.threadId)) == Set(expected.keys))
    }

    @Test func theScanRetriesAFailedSettleRead() async throws {
        let runtime = try makeRuntime()
        connection.handlers["evener/thread/history/read"] = { _ in throw HubConnectionError.timedOut }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .evenerThreadHistoryRead).count == 1 })
        #expect(connection.calls(to: .turnStart).isEmpty)

        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        await scanPastBackoff(runtime)
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [record.clientMutationId])
    }

    @Test func aHubWithoutTheHistoryReadIsSettledWithThreadRead() async throws {
        let runtime = try makeRuntime()
        connection.handlers["evener/thread/history/read"] = { _ in
            throw WireCallError(code: JSONRPCCode.methodNotFound, message: "no", data: nil)
        }
        connection.on(.threadRead) { _ in
            let read = historyRead()
            return ThreadReadResponse(thread: read.thread)
        }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        let read = try #require(try connection.params(of: .threadRead).first)
        #expect(read.includeTurns)
        #expect(read.itemsView == TurnItemsView.full.rawValue)
        #expect(!read.subscribe)
    }

    /// A session that can take a message now or queue one behind its turn.
    private let takesInput = ThreadCapabilities(send: true, queue: true)

    /// A message recorded before any read named its session.
    private func submitBeforeRead(_ runtime: MutationRuntime, _ value: String) throws -> MutationRecord {
        try runtime.submit(
            .send, to: MutationTarget(ref: testTarget.ref, threadId: "", instanceId: nil), input: text(value),
            barrier: runtime.stopBarrier(for: testTarget.ref), provisional: true)
    }

    @Test func aMessageRecordedBeforeTheReadIsBoundOnlyByTheCurrentConnectionsRead() async throws {
        let runtime = try makeRuntime()
        let read = Gate()
        var reads = 0
        connection.on(.evenerThreadHistoryRead) { _ in
            reads += 1
            // The first connection's read saw a turn running; the second's
            // sees the session at rest.
            let status = reads == 1 ? ThreadStatusValue.active : ThreadStatusValue.idle
            await read.wait()
            return historyRead(status: status, capabilities: takesInput)
        }
        answerStarts()
        let record = try submitBeforeRead(runtime, "hello")
        #expect(await settled { read.arrivals == 1 })

        connection.generation = 2
        let reconnect = Task { await runtime.connected(generation: 2) }
        #expect(await settled { read.arrivals == 2 })
        read.open()
        await reconnect.value
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(connection.calls(to: .turnQueue).isEmpty)
        let sent = try #require(try connection.params(of: .turnStart).first)
        #expect(sent.clientMutationId == record.clientMutationId)
        #expect(sent.expectedInstanceId == "instance-1")
        #expect(sent.input == text("hello"))
    }

    @Test func aBoundMessageKeepsItsVerbOnALaterConnection() async throws {
        let runtime = try makeRuntime()
        var status = ThreadStatusValue.idle
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(status: status, capabilities: takesInput) }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.timedOut }
        let record = try submitBeforeRead(runtime, "hello")
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == true })
        #expect(runtime.store.outbox(record.clientMutationId)?.provisional == nil)

        // The next connection reads a running turn, which would queue a
        // message decided now; this one was decided by the read before.
        status = ThreadStatusValue.active
        answerStarts()
        connection.generation = 2
        await runtime.connected(generation: 2)
        await scanPastBackoff(runtime)
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        #expect(connection.calls(to: .turnQueue).isEmpty)
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId).allSatisfy { $0 == record.clientMutationId })
    }

    @Test func aHubAtTheProtocolFloorBindsAMessageRecordedBeforeTheRead() async throws {
        let runtime = try makeRuntime()
        connection.handlers["evener/thread/history/read"] = { _ in
            throw WireCallError(code: JSONRPCCode.methodNotFound, message: "no", data: nil)
        }
        connection.on(.threadRead) { _ in ThreadReadResponse(thread: historyRead(capabilities: takesInput).thread) }
        answerStarts()
        let record = try submitBeforeRead(runtime, "hello")
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        let sent = try #require(try connection.params(of: .turnStart).first)
        #expect(sent.clientMutationId == record.clientMutationId)
        #expect(sent.expectedInstanceId == "instance-1")
    }

    enum FailedRead: CaseIterable { case deleted, historyFailed }

    private func readError(_ failure: FailedRead) throws -> WireCallError {
        switch failure {
        case .deleted: mutationError(nil, outcome: .targetDeleted)
        case .historyFailed:
            WireCallError(code: -32000, message: "history failed",
                          data: try JSONValue(encoding: ErrorData(evenerErrorInfo: .transcriptHistoryFailed)))
        }
    }

    @Test func aMessageRecordedForASessionNoReadCanServeWaitsWithTheRefusedOnes() async throws {
        let runtime = try makeRuntime()
        connection.handlers["evener/thread/history/read"] = { _ in
            throw try self.readError(.deleted)
        }
        let record = try submitBeforeRead(runtime, "hello")
        #expect(await settled { runtime.refused(for: testTarget.ref).map(\.clientMutationId) == [record.clientMutationId] })
        #expect(runtime.refused(for: testTarget.ref).first?.recoveryKind == .orphaned)
        #expect(runtime.refused(for: testTarget.ref).first?.deliveryUncertain == false)
        #expect(runtime.store.outbox(for: testTarget.ref).isEmpty)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }

    /// The first message goes out and gets no answer. The hub is away while
    /// the second is written, and when it is back no read serves the session.
    @Test func messagesWrittenForASessionNoReadServesAnyMoreWaitWithTheRefusedOnes() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.connectionLost }
        let sent = try runtime.submit(
            .send, to: testTarget, input: text("sent"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(sent.clientMutationId)?.attempted == true })

        connection.isConnected = false
        let unsent = try runtime.submit(
            .queue, to: testTarget, input: text("unsent"), barrier: runtime.stopBarrier(for: testTarget.ref))
        connection.handlers["evener/thread/history/read"] = { _ in throw try self.readError(.deleted) }
        connection.isConnected = true
        connection.generation = 2
        await runtime.connected(generation: 2)

        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)
        let refused = runtime.refused(for: testTarget.ref)
        #expect(refused.map(\.clientMutationId) == [sent, unsent].map(\.clientMutationId))
        #expect(refused.map(\.deliveryUncertain) == [true, false])
        #expect(refused.allSatisfy { $0.recoveryKind == .orphaned && $0.canRestoreDraft })
        #expect(connection.calls(to: .turnQueue).isEmpty)
    }

    @Test(arguments: FailedRead.allCases)
    func aMessageAStopHeldStaysHeldWhenNoReadServesItsSession(_ failure: FailedRead) async throws {
        let runtime = try makeRuntime()
        connection.isConnected = false
        let held = try runtime.submit(
            .send, to: testTarget, input: text("held"), barrier: runtime.stopBarrier(for: testTarget.ref))
        try runtime.stop(testTarget, runningTurnId: nil)
        connection.handlers["evener/thread/history/read"] = { _ in throw try self.readError(failure) }
        connection.isConnected = true
        await runtime.connected(generation: connection.generation)
        #expect(runtime.heldByStop(for: testTarget.ref).map(\.clientMutationId) == [held.clientMutationId])
        #expect(!runtime.refused(for: testTarget.ref).map(\.clientMutationId).contains(held.clientMutationId))
    }

    @Test func aStopForASessionDeletedMeanwhileSettles() async throws {
        let runtime = try makeRuntime()
        connection.isConnected = false
        try runtime.stop(testTarget, runningTurnId: "turn-1")
        connection.handlers["evener/thread/history/read"] = { _ in throw try self.readError(.deleted) }
        connection.isConnected = true
        await runtime.connected(generation: connection.generation)
        #expect(runtime.store.outbox(for: testTarget.ref).isEmpty)
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(connection.calls(to: .turnInterrupt).isEmpty)
    }

    @Test func anAcceptedMessageWhoseConfirmationReadCannotServeEndsActionable() async throws {
        let runtime = try makeRuntime()
        answerReadsAndStarts()
        let record = try runtime.submit(
            .send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        connection.handlers["evener/thread/history/read"] = { _ in
            throw try self.readError(.deleted)
        }
        clock.advance(by: .seconds(1))
        await runtime.settle([testTarget.ref])

        #expect(runtime.store.accepted(record.clientMutationId) == nil)
        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)
        let refused = try #require(runtime.refused(for: testTarget.ref).first)
        #expect(refused.clientMutationId == record.clientMutationId)
        #expect(refused.recoveryKind == .orphaned)
        #expect(refused.deliveryUncertain)
    }

    @Test func aTerminalResyncReadRecoversAnAcceptedMessageThroughItsThreadStore() async throws {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: clock)
        stores.receive(.connected(generation: 1))
        let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
        let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe
        wire.respond(to: unsubscribe) { _ in EmptyResponse() }
        wire.respond(to: read) { call in
            var answer = historyRead(ref: testTarget.ref)
            answer.requestGeneration = (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0
            return answer
        }
        let handle = stores.open(testTarget.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }

        let runtime = try makeRuntime()
        defer { runtime.detach(testTarget.ref); runtime.close() }
        runtime.attach(handle.store, to: testTarget.ref)
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let record = try runtime.submit(
            .send, to: testTarget, input: text("hello"), composerText: "hello",
            barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        wire.fail(read, with: try readError(.deleted))
        stores.receive(.notification(.resync(ThreadResyncParams(
            threadId: testTarget.threadId ?? "", ref: testTarget.ref))))
        await eventually {
            handle.store.readFailure?.targetDeleted == true
                && !handle.store.isReading
        }

        #expect(await settled {
            runtime.store.accepted(record.clientMutationId) == nil
                && runtime.refused(for: testTarget.ref).first?.clientMutationId == record.clientMutationId
        })
        let refused = try #require(runtime.refused(for: testTarget.ref).first)
        #expect(refused.recoveryKind == .orphaned)
        #expect(refused.state == .accepted)
        #expect(refused.deliveryUncertain)
        #expect(refused.composerText == "hello")
        #expect(refused.displayInput == text("hello"))
        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)
    }

    /// An open conversation whose thread store reads for the runtime, with
    /// one message the session accepted. Nothing but the store's own reads
    /// tells the phone what became of it.
    @MainActor
    private struct AcceptedInOpenConversation {
        static let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
        let wire = FakeThreadWire()
        let stores: ThreadStores
        let handle: ThreadStoreHandle
        let runtime: MutationRuntime
        let id: String

        init(_ tests: MutationRuntimeTests) async throws {
            stores = ThreadStores(wire: wire, clock: tests.clock)
            stores.receive(.connected(generation: 1))
            wire.respond(to: WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe) { _ in EmptyResponse() }
            Self.answer(wire) { _ in historyRead() }
            let handle = stores.open(testTarget.ref)
            self.handle = handle
            await eventually { handle.store.model != nil && !handle.store.isReading }
            let runtime = try tests.makeRuntime()
            self.runtime = runtime
            runtime.attach(handle.store, to: testTarget.ref)
            tests.connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
            tests.connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId)) }
            let record = try runtime.submit(
                .send, to: testTarget, input: tests.text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
            id = record.clientMutationId
            #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
            await eventually { !handle.store.isReading }
            tests.clock.advance(by: .seconds(1))
        }

        /// Answers each read, echoing its generation as the hub does.
        static func answer(
            _ wire: FakeThreadWire, _ response: @escaping @MainActor (ThreadReadParams) -> ThreadHistoryReadResponse
        ) {
            wire.respond(to: read) { call in
                guard let params = try? call.decoded(ThreadReadParams.self) else { return nil }
                var answer = response(params)
                answer.requestGeneration = params.requestGeneration
                return answer
            }
        }

        func requestRead() {
            stores.receive(.notification(.resync(ThreadResyncParams(
                threadId: testTarget.threadId, ref: testTarget.ref))))
        }

        func readAgain() async {
            let before = wire.calls(to: Self.read.name).count
            requestRead()
            await eventually { wire.calls(to: Self.read.name).count > before && !handle.store.isReading }
        }

        func close() {
            runtime.detach(testTarget.ref)
            runtime.close()
            handle.release()
        }
    }

    @Test func anOpenConversationsOwnReadRetiresAnAcceptedCopyItDoesNotName() async throws {
        let open = try await AcceptedInOpenConversation(self)
        defer { open.close() }
        await open.readAgain()
        #expect(open.runtime.store.accepted(open.id) == nil)
        #expect(open.runtime.pendingInputs(for: testTarget.ref).isEmpty)
    }

    enum ProvesNothing: CaseIterable {
        case namesIt, notAuthoritative, needsResume, needsRestart, notLoaded

        @MainActor
        func read(_ id: String) -> ThreadHistoryReadResponse {
            switch self {
            case .namesIt: historyRead(pending: [id])
            case .notAuthoritative: historyRead(authoritative: false)
            case .needsResume: historyRead(resumeRequired: true)
            case .needsRestart: historyRead(status: ThreadStatusValue.restartRequired)
            case .notLoaded: historyRead(status: ThreadStatusValue.notLoaded)
            }
        }
    }

    @Test(arguments: ProvesNothing.allCases)
    func anOpenConversationsReadThatProvesNothingKeepsAnAcceptedCopy(_ read: ProvesNothing) async throws {
        let open = try await AcceptedInOpenConversation(self)
        defer { open.close() }
        AcceptedInOpenConversation.answer(open.wire) { _ in read.read(open.id) }
        await open.readAgain()
        #expect(open.runtime.store.accepted(open.id) != nil)
    }

    @Test func aReadKeepsACopyAcceptedAfterItStarted() async throws {
        let open = try await AcceptedInOpenConversation(self)
        defer { open.close() }
        open.wire.respond(to: AcceptedInOpenConversation.read) { _ in nil }
        open.requestRead()
        await eventually { !open.wire.heldCalls.isEmpty }
        let held = try #require(open.wire.heldCalls.first)

        clock.advance(by: .seconds(1))
        let later = try open.runtime.submit(
            .queue, to: testTarget, input: text("later"), barrier: open.runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { open.runtime.store.accepted(later.clientMutationId) != nil })

        var answer = historyRead()
        answer.requestGeneration = try open.wire.calls[held].decoded(ThreadReadParams.self).requestGeneration
        try open.wire.resolve(held, with: answer)
        await eventually { !open.handle.store.isReading }
        #expect(open.runtime.store.accepted(open.id) == nil)
        #expect(open.runtime.store.accepted(later.clientMutationId) != nil)
    }

    @Test func aReadOfOnlyTheChangedRowsCountsTheRowsThePhoneHoldsAsNamed() async throws {
        let open = try await AcceptedInOpenConversation(self)
        defer { open.close() }
        var full = historyRead(recorded: [open.id])
        full.thread.turns[0].version = 1
        full.thread.turns[0].items[0].turnId = full.thread.turns[0].id
        full.thread.turns[0].items[0].transcriptKey = full.thread.turns[0].items[0].id
        full.thread.turns[0].items[0].position = ThreadItemPosition(entry: 1, item: 0)
        full.thread.turns[0].items[0].version = 1
        full.snapshot = SnapshotIdentity(incarnation: "inc_a", length: 1)
        full.bootGeneration = "1"
        AcceptedInOpenConversation.answer(open.wire) { [full] _ in full }
        await open.readAgain()

        var deltas = 0
        AcceptedInOpenConversation.answer(open.wire) { [full] params in
            var answer = full
            guard params.heldSnapshot != nil else { return answer }
            deltas += 1
            answer.thread.turns = []
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            return answer
        }
        await open.readAgain()
        #expect(deltas == 1)
        #expect(open.handle.store.model?.history?.turns.flatMap(\.items).compactMap(\.clientMutationId) == [open.id])
        #expect(open.runtime.store.accepted(open.id) != nil)
    }

    /// The first message goes out and gets no answer, and the second is
    /// written while the hub is away. When it is back it cannot read the
    /// history at first, and then it can and names the first message.
    @Test func messagesWaitWhileTheHubCannotReadTheHistoryAndTheFirstReadThatLandsSettlesThem() async throws {
        let runtime = try makeRuntime()
        let source = FakeThreadSource()
        source.response = historyRead()
        runtime.attach(source, to: testTarget.ref)
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.connectionLost }
        let sent = try runtime.submit(
            .send, to: testTarget, input: text("sent"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(sent.clientMutationId)?.attempted == true })

        connection.isConnected = false
        let unsent = try runtime.submit(
            .queue, to: testTarget, input: text("unsent"), barrier: runtime.stopBarrier(for: testTarget.ref))
        source.failure = try readError(.historyFailed)
        source.historyUnreadable = true
        connection.isConnected = true
        connection.generation = 2
        await runtime.connected(generation: 2)

        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.id) == [sent, unsent].map(\.clientMutationId))
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.delivery) == [.uncertain, .awaitingHistory])
        #expect(connection.calls(to: .turnQueue).isEmpty)

        source.failure = nil
        source.historyUnreadable = false
        source.response = historyRead(pending: [sent.clientMutationId])
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId)) }
        // The conversation read its history again, so no backoff is left.
        await runtime.scan()

        #expect(runtime.store.outbox(for: testTarget.ref).isEmpty)
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == [unsent.clientMutationId])
        #expect(connection.calls(to: .turnStart).count == 1)
    }

    /// The target stays open to dispatch, so nothing but the failed read says
    /// that the accepted copy still needs one.
    @Test func anAcceptedMessageOutlivesAReadOfAnUnreadableHistoryAndTheNextReadSettlesIt() async throws {
        let runtime = try makeRuntime()
        let source = FakeThreadSource()
        source.response = historyRead()
        runtime.attach(source, to: testTarget.ref)
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let record = try runtime.submit(
            .send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        source.historyUnreadable = true
        source.observer?(try readError(.historyFailed))
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.delivery) == [.uncertain])

        source.historyUnreadable = false
        clock.advance(by: .seconds(1))
        await runtime.scan()
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
    }

    @Test func aTransientResyncReadFailureLeavesAnAcceptedMessageRetryable() async throws {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: clock)
        stores.receive(.connected(generation: 1))
        let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
        let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe
        wire.respond(to: unsubscribe) { _ in EmptyResponse() }
        wire.respond(to: read) { call in
            var answer = historyRead(ref: testTarget.ref)
            answer.requestGeneration = (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0
            return answer
        }
        let handle = stores.open(testTarget.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }

        let runtime = try makeRuntime()
        defer { runtime.detach(testTarget.ref); runtime.close() }
        runtime.attach(handle.store, to: testTarget.ref)
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let record = try runtime.submit(
            .send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })

        wire.fail(read, with: WireCallError(code: -32000, message: "try again later", data: nil))
        stores.receive(.notification(.resync(ThreadResyncParams(
            threadId: testTarget.threadId ?? "", ref: testTarget.ref))))
        await eventually { handle.store.readFailure != nil && !handle.store.isReading }
        #expect(runtime.store.accepted(record.clientMutationId) != nil)
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(runtime.pendingInputs(for: testTarget.ref).map(\.id) == [record.clientMutationId])

        wire.respond(to: read) { call in
            var answer = historyRead(ref: testTarget.ref)
            answer.requestGeneration = (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0
            return answer
        }
        stores.receive(.notification(.resync(ThreadResyncParams(
            threadId: testTarget.threadId ?? "", ref: testTarget.ref))))
        await eventually { handle.store.readFailure == nil && !handle.store.isReading }
        await runtime.settle([testTarget.ref])
        #expect(runtime.store.accepted(record.clientMutationId) == nil)
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)
    }

    @Test func aSavedHistoryFallbackSendsAMessageRecordedBeforeTheReadUnderTheFenceItWasWrittenAgainst() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in
            // The live daemon could not be read; saved history speaks for no
            // instance, and the hub may answer every such read this way.
            var read = historyRead(capabilities: takesInput)
            read.servedFrom = ThreadWireValues.ServedFrom.savedIndex
            read.fallbackReason = "live-read-failed"
            read.thread.evener.instanceId = ""
            return read
        }
        answerStarts()
        let record = try runtime.submit(
            .send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref), provisional: true)
        // Neither refused as another instance nor left waiting: it goes under
        // the fence it was written against, which the hub checks itself.
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
        let sent = try #require(try connection.params(of: .turnStart).first)
        #expect(sent.clientMutationId == record.clientMutationId)
        #expect(sent.expectedInstanceId == "instance-1")
    }

    @Test func twoMessagesRecordedBeforeTheReadOfASessionNeedingResumeStartOneTurnAndQueueBehindIt() async throws {
        let runtime = try makeRuntime()
        var resumed = false
        // The hub's resume fence clears send and keeps the harness's queue.
        let fenced = ThreadCapabilities(queue: true)
        connection.on(.evenerThreadHistoryRead) { _ in
            historyRead(resumeRequired: !resumed, capabilities: resumed ? self.takesInput : fenced)
        }
        connection.on(.threadResume) { _ in
            resumed = true
            return ThreadResumeResponse(thread: historyRead(capabilities: self.takesInput).thread)
        }
        answerStarts()
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let first = try submitBeforeRead(runtime, "one")
        let second = try submitBeforeRead(runtime, "two")
        #expect(await settled { connection.calls(to: .turnQueue).count == 1 })
        #expect(try connection.params(of: .threadResume) == [ThreadResumeParams(ref: testTarget.ref)])
        #expect(connection.calls.map(\.method).filter { $0 == "turn/start" || $0 == "turn/queue" } == ["turn/start", "turn/queue"])
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [first.clientMutationId])
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == [second.clientMutationId])
        #expect(runtime.refused(for: testTarget.ref).isEmpty)
    }

    /// Queues two messages while the hub is away, then records one before the
    /// next connection has read the session, and returns their ids in order.
    private func queueTwoAwayThenSendBeforeTheRead(_ runtime: MutationRuntime) async throws -> [String] {
        connection.isConnected = false
        var ids = try ["one", "two"].map { value in
            try runtime.submit(
                .queue, to: testTarget, input: text(value), barrier: runtime.stopBarrier(for: testTarget.ref)
            ).clientMutationId
        }
        connection.isConnected = true
        ids.append(try submitBeforeRead(runtime, "three").clientMutationId)
        await runtime.connected(generation: connection.generation)
        return ids
    }

    @Test func aMessageRecordedBeforeTheReadQueuesBehindTheOnesQueuedWhileTheHubWasAway() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead(capabilities: self.takesInput) }
        answerStarts()
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let ids = try await queueTwoAwayThenSendBeforeTheRead(runtime)
        // The session reads idle, but the first of them opens a turn.
        #expect(await settled { connection.calls(to: .turnQueue).count == 3 })
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == ids)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }

    @Test func aSendBehindMessagesQueuedWhileTheHubWasAwayStillResumesASessionThatNeedsIt() async throws {
        let runtime = try makeRuntime()
        var resumed = false
        connection.on(.evenerThreadHistoryRead) { _ in
            historyRead(
                resumeRequired: !resumed, capabilities: resumed ? self.takesInput : ThreadCapabilities(queue: true))
        }
        connection.on(.threadResume) { _ in
            resumed = true
            return ThreadResumeResponse(thread: historyRead(capabilities: self.takesInput).thread)
        }
        answerStarts()
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q1"])) }
        let ids = try await queueTwoAwayThenSendBeforeTheRead(runtime)
        #expect(await settled { connection.calls(to: .turnQueue).count == 3 })
        #expect(try connection.params(of: .threadResume) == [ThreadResumeParams(ref: testTarget.ref)])
        #expect(try connection.params(of: .turnQueue).map(\.clientMutationId) == ids)
        #expect(connection.calls(to: .turnStart).isEmpty)
    }

    @Test func aMessageRecordedBeforeTheReadResumesASessionThatNeedsIt() async throws {
        let runtime = try makeRuntime()
        var resumed = false
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = historyRead(resumeRequired: !resumed)
            if resumed { read.thread.evener.instanceId = "instance-2" }
            return read
        }
        connection.on(.threadResume) { _ in
            resumed = true
            var thread = historyRead().thread
            thread.evener.instanceId = "instance-2"
            return ThreadResumeResponse(thread: thread)
        }
        answerStarts()
        let record = try submitBeforeRead(runtime, "wake up")
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(try connection.params(of: .threadResume) == [ThreadResumeParams(ref: testTarget.ref)])
        let sent = try #require(try connection.params(of: .turnStart).first)
        #expect(sent.clientMutationId == record.clientMutationId)
        #expect(sent.expectedInstanceId == "instance-2")
    }

    @Test func aRefusalSavedByAnotherVersionStillReads() throws {
        let saved = try JSONEncoder().encode(SettleRefusal.notAccepted(.noAction))
        let renamed = String(decoding: saved, as: UTF8.self).replacingOccurrences(of: "noAction", with: "someLaterReason")
        let read = try JSONDecoder().decode(SettleRefusal.self, from: Data(renamed.utf8))
        guard case .notAccepted = read else {
            Issue.record("read as \(read)")
            return
        }
        let unknown = try JSONDecoder().decode(SettleRefusal.self, from: Data(#"{"someLaterCase":{}}"#.utf8))
        guard case .notAccepted = unknown else {
            Issue.record("read as \(unknown)")
            return
        }
    }

    private func answerStarts() {
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
    }

    @Test func anAttachedThreadStoreDoesTheSettleRead() async throws {
        let runtime = try makeRuntime()
        let source = FakeThreadSource()
        source.response = historyRead()
        runtime.attach(source, to: testTarget.ref)
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(source.rereads == 1)
        #expect(connection.calls(to: .evenerThreadHistoryRead).isEmpty)
    }

    @Test func aRuntimeDroppedWithoutCloseStopsScanning() async throws {
        weak var dropped: MutationRuntime?
        // The scan loop holds its clock for as long as it runs.
        weak var scanned: ManualClock?
        do {
            let clock = ManualClock()
            let store = MutationOutboxStore(persistence: persistence, key: "hub-1", now: { clock.wallTime() })
            let runtime = MutationRuntime(store: store, connection: connection, clock: clock)
            runtime.start()
            dropped = runtime
            scanned = clock
            await clock.waitForSleeper()
        }
        #expect(await settled { dropped == nil })
        #expect(await settled { scanned == nil })
    }

    @Test func aParkedTargetIsRereadWithBackoff() async throws {
        let runtime = try makeRuntime()
        var reads = 0
        connection.on(.evenerThreadHistoryRead) { _ in
            reads += 1
            return historyRead(authoritative: false)
        }
        connection.handlers["turn/start"] = { _ in throw HubConnectionError.timedOut }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == true })
        connection.generation = 2
        await runtime.connected(generation: 2)
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .blockedUnknown)

        // Each read that leaves the row parked doubles the wait before the
        // scan reads again: 1, 2, 4 seconds.
        var readsAt: [Int] = []
        for second in 1...8 {
            clock.advance(by: .seconds(1))
            let before = reads
            await runtime.scan()
            if reads > before { readsAt.append(second) }
        }
        #expect(readsAt == [1, 3, 7])
    }

    @Test func theIntervalScanRunsOnTheInjectedClock() async throws {
        let runtime = try makeRuntime()
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        var attempts = 0
        connection.handlers["turn/start"] = { params in
            attempts += 1
            if attempts == 1 { throw HubConnectionError.connectionLost }
            let id = try params.decode(TurnStartParams.self).clientMutationId
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        runtime.start()
        defer { runtime.close() }
        let record = try runtime.submit(.send, to: testTarget, input: text("hello"), barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { attempts == 1 && runtime.store.outbox(record.clientMutationId)?.attempted == true })
        await clock.waitForSleeper()
        clock.advance(by: MutationRuntime.scanInterval)
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
        #expect(attempts == 2)
    }
}

/// A thread store that answers rereads with a canned response.
@MainActor
final class FakeThreadSource: MutationThreadSource {
    var thread: ThreadModel?
    var historyUnreadable = false
    private(set) var observer: (@MainActor (any Error) -> Void)?
    var provisionalTarget: MutationTarget?
    var response = ThreadHistoryReadResponse()
    var failure: (any Error)?
    private(set) var rereads = 0
    var onReread: (@MainActor () async -> Void)?

    func observeReadFailures(_ observer: (@MainActor (any Error) -> Void)?) {
        self.observer = observer
    }

    func reread() async throws -> ThreadHistoryReadResponse {
        rereads += 1
        await onReread?()
        if let failure { throw failure }
        return response
    }
}
