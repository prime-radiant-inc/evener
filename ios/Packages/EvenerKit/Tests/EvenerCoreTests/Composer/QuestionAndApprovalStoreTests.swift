import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/askDock.test.ts (the store's
// batch, answer and send behavior) and mobile-native/src/approvals.test.ts.

@MainActor
private func askingThread(_ calls: [(callId: String, recommended: Bool)], turnId: String = "t1", resolvedAfter: Bool = false) -> ThreadModel {
    var model = threadModel(status: ThreadStatusValue.awaiting, askPending: true)
    var items = calls.map { call -> ItemModel in
        var ask = ItemModel(id: "item-\(call.callId)", turnId: turnId, type: ThreadItemTypeValue.commandExecution)
        ask.toolName = AskUserValue.toolName
        ask.callId = call.callId
        ask.status = AskUserValue.completedStatus
        let question: JSONValue = [
            "header": .string("H-\(call.callId)"), "question": "?",
            "options": [["label": "Yes", "detail": "", "recommended": .bool(call.recommended)], ["label": "No", "detail": ""]],
        ]
        ask.argumentsJSON = String(decoding: try! JSONEncoder().encode(JSONValue.object(["questions": [question]])), as: UTF8.self)
        return ask
    }
    if resolvedAfter { items.append(ItemModel(id: "reply", turnId: turnId, type: ThreadItemTypeValue.userMessage)) }
    model.turns = [TurnModel(id: turnId, status: "completed", items: items)]
    return model
}

@MainActor
struct QuestionStoreTests {
    let source = FakeThreadSource()

    @Test func batchesTheLiveQuestionsAndSeedsRecommendations() {
        source.thread = askingThread([("c1", true), ("c2", false)])
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        #expect(store.questions.map(\.key) == [askID("c1"), askID("c2")])
        #expect(store.answers[askID("c1")]?.resolution == .option(labels: ["Yes"]))
        #expect(store.answers[askID("c2")] == nil)
    }

    @Test func aOneTapAnswerMovesToTheNextUnansweredQuestion() throws {
        source.thread = askingThread([("c1", false), ("c2", false)])
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        let batch = try #require(store.batches.first)
        store.setResolution(.option(labels: ["No"]), for: askID("c1"))
        #expect(store.activeKey[batch.id] == askID("c2"))
        store.setResolution(.free(text: "maybe"), for: askID("c2"))
        #expect(store.activeKey[batch.id] == askID("c2"))
    }

    @Test func anInactiveCustomAnswerStaysOnThePhoneUntilThePersonClearsIt() throws {
        source.thread = askingThread([("c1", false)])
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        let batch = try #require(store.batches.first)
        let key = askID("c1")
        let custom = AskResolution.free(text: "Another answer")
        let option = AskResolution.option(labels: ["No"])
        store.setResolution(custom, for: key)
        #expect(!store.hasOwnAnswerSetAside(for: key))
        store.setResolution(option, for: key)
        #expect(store.hasOwnAnswerSetAside(for: key))
        let chosen = AskAnswer(resolution: option)
        #expect(store.reply(for: batch.id) == AskQuestions.reply(to: batch.questions, answers: [key: chosen]))
        let data = try JSONEncoder().encode(store.answers[key])
        #expect(try JSONDecoder().decode(AskAnswer.self, from: data) == chosen)
        store.writeOwnAnswer(for: key)
        #expect(store.answers[key]?.resolution == custom)
        // Pasting over the option brings the typed answer back first, then
        // adds the pasted text to it, so nothing typed is lost.
        store.setResolution(option, for: key)
        store.writeOwnAnswer(for: key)
        let typed = try #require(store.answers[key]?.resolution)
        guard case .free(let text) = typed else { Issue.record("the typed answer did not come back"); return }
        store.setResolution(.free(text: text + ", then this"), for: key)
        #expect(store.answers[key]?.resolution == .free(text: "Another answer, then this"))
        store.setResolution(nil, for: key)
        store.setResolution(option, for: key)
        // Nothing was typed before this option, so none is set aside.
        #expect(!store.hasOwnAnswerSetAside(for: key))
        store.writeOwnAnswer(for: key)
        #expect(store.answers[key]?.resolution == nil)
    }

    @Test func restoringAQuestionWaitsForItsThreadAndDropsStaleEdits() throws {
        let original = askingThread([("c1", false), ("c2", false)])
        source.thread = original
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        store.setResolution(.option(labels: ["No"]), for: askID("c1"))
        store.setNote("keep this one", for: askID("c1"))
        let draft = try #require(store.draft)

        func reopened(_ thread: ThreadModel) -> QuestionStore {
            source.thread = nil
            let next = QuestionStore(source: source) { _ in nil }
            next.savedDraft = draft
            next.reconcile()
            source.thread = thread
            next.reconcile()
            return next
        }

        let restored = reopened(original)
        #expect(restored.answers == store.answers)
        #expect(questionOnShow(in: restored) == askID("c2"))
        var replacement = original
        replacement.instanceId = "another-instance"
        #expect(reopened(replacement).answers.isEmpty)
        #expect(reopened(askingThread([("c1", false)], turnId: "another-turn")).answers.isEmpty)
        let changed = askingThread([("c1", true)])
        #expect(reopened(changed).answers == [askID("c1"): AskAnswer(resolution: .option(labels: ["Yes"]))])
        let resolved = reopened(askingThread([("c1", false), ("c2", false)], resolvedAfter: true))
        #expect(resolved.draft == nil)
        source.thread = original
        resolved.reconcile()
        #expect(resolved.answers.isEmpty)
    }

    @Test func thePersonMovesTheCardByAnsweringAndBySteppingEitherWay() throws {
        source.thread = askingThread([("c1", false), ("c2", false)])
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        let batch = try #require(store.batches.first)
        let opened = questionOnShow(in: store)
        store.setResolution(.option(labels: ["No"]), for: askID("c1"))
        let answered = questionOnShow(in: store)
        #expect(store.personMoved(from: opened, to: answered))
        store.setActive(askID("c1"), in: batch.id)
        let steppedBack = questionOnShow(in: store)
        #expect(store.personMoved(from: answered, to: steppedBack))
        store.setActive(askID("c2"), in: batch.id)
        #expect(store.personMoved(from: steppedBack, to: questionOnShow(in: store)))
    }

    @Test func aQuestionThatArrivesOrLeavesIsNotThePersonsMove() throws {
        source.thread = askingThread([("c1", false), ("c2", false)])
        let store = QuestionStore(source: source) { _ in nil }
        let empty = questionOnShow(in: store)
        store.reconcile()
        let batch = try #require(store.batches.first)
        let opened = questionOnShow(in: store)
        #expect(opened == askID("c1"))
        #expect(!store.personMoved(from: empty, to: opened))

        source.thread = askingThread([("c1", false), ("c2", false), ("c3", false)])
        store.reconcile()
        #expect(store.questions.count == 3)
        let afterArrival = questionOnShow(in: store)
        #expect(afterArrival == opened)
        #expect(!store.personMoved(from: opened, to: afterArrival))

        // The question on show is answered elsewhere, and the first one left
        // takes its place.
        store.setActive(askID("c2"), in: batch.id)
        let stepped = questionOnShow(in: store)
        #expect(stepped == askID("c2"))
        source.thread = askingThread([("c1", false), ("c3", false)])
        store.reconcile()
        let afterRemoval = questionOnShow(in: store)
        #expect(afterRemoval == askID("c1"))
        #expect(!store.personMoved(from: stepped, to: afterRemoval))
    }

    /// The question the card shows of a store's one open batch.
    private func questionOnShow(in store: QuestionStore) -> AskQuestion.ID? {
        store.batches.first.flatMap { store.activeKey[$0.id] ?? $0.questions.first?.key }
    }

    @Test func sendingComposesTheReplyAndHidesTheQuestionsUntilTheirEchoResolvesThem() throws {
        source.thread = askingThread([("c1", false), ("c2", false)])
        var sent: [String] = []
        let store = QuestionStore(source: source) { text in
            sent.append(text)
            return nil
        }
        store.reconcile()
        let batch = try #require(store.batches.first)
        #expect(store.send(batch.id) == .notReady)
        store.setResolution(.option(labels: ["Yes"]), for: askID("c1"))
        store.setResolution(.skip, for: askID("c2"))
        #expect(store.send(batch.id) == .sent)
        #expect(sent == ["[answers]\n1. [H-c1] → \"Yes\"\n2. [H-c2] → skipped (no answer)"])
        #expect(store.batches.isEmpty)

        // The transcript still shows the asks until the echo lands.
        store.reconcile()
        #expect(store.questions.isEmpty)
        source.thread = askingThread([("c1", false), ("c2", false), ("c3", false)])
        store.reconcile()
        #expect(store.questions.map(\.key) == [askID("c3")])

        var afterEcho = askingThread([("c1", false), ("c2", false)], resolvedAfter: true)
        afterEcho.turns += askingThread([("c1", false)], turnId: "t2").turns
        source.thread = afterEcho
        store.reconcile()
        let reused = try #require(store.questions.first)
        #expect(reused.key == askID("c1", turn: "t2"))
        #expect(store.answers[reused.key] == nil)
        let laterBatch = try #require(store.batches.first)
        store.setResolution(.free(text: "a different answer"), for: reused.key)
        #expect(store.send(laterBatch.id) == .sent)
        #expect(sent.count == 2)
    }

    @Test func aFailedSendReopensTheBatch() throws {
        source.thread = askingThread([("c1", true)])
        struct Refused: Error {}
        let store = QuestionStore(source: source) { _ in throw Refused() }
        store.reconcile()
        let batch = try #require(store.batches.first)
        #expect(store.send(batch.id) == .failed)
        #expect(store.batches.first?.sending == false)
        #expect(store.answers[askID("c1")]?.resolution == .option(labels: ["Yes"]))
        #expect(store.send("missing") == .stale)
    }

    @Test func questionsAnsweredElsewhereLeaveTheDock() {
        source.thread = askingThread([("c1", true)])
        let store = QuestionStore(source: source) { _ in nil }
        store.reconcile()
        store.setNote("first question only", for: askID("c1"))
        var answered = askingThread([("c1", true)], resolvedAfter: true)
        answered.turns += askingThread([("c1", false)], turnId: "t2").turns
        source.thread = answered
        store.reconcile()
        #expect(store.questions.map(\.key) == [askID("c1", turn: "t2")])
        #expect(store.answers.isEmpty)

        source.thread = askingThread([("c1", false)], turnId: "t2", resolvedAfter: true)
        store.reconcile()
        #expect(store.batches.isEmpty)
        #expect(store.answers.isEmpty)
    }

    @Test func anAnswerTakenBackBeforeItLeftOffersItsQuestionAgain() throws {
        let connection = FakeHubConnection()
        connection.isConnected = false
        source.thread = askingThread([("c1", false)])
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "outbox", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        let composer = ComposerStore(ref: testTarget.ref, runtime: runtime, source: source, persistence: InMemoryPersistence(), draftKey: "d")
        let store = QuestionStore(source: source) { try composer.sendText($0).clientMutationId }
        composer.onTakenBack = { store.takeBack($0) }
        store.reconcile()
        store.setResolution(.option(labels: ["No"]), for: askID("c1"))
        #expect(store.send(try #require(store.batches.first).id) == .sent)
        let record = try #require(runtime.store.outbox(for: testTarget.ref).first)

        // Held by a Stop it is still the person's to send.
        try runtime.store.cancelUnattempted(testTarget.ref)
        store.reconcile()
        #expect(store.questions.isEmpty)

        #expect(try composer.discardHeld(record.clientMutationId))
        #expect(store.questions.map(\.key) == [askID("c1")])
        #expect(store.answers[askID("c1")]?.resolution == .option(labels: ["No"]))
        #expect(store.send(try #require(store.batches.first).id) == .sent)
        #expect(store.questions.isEmpty)
    }

    /// Answers the one live question of a session whose hub refuses the first
    /// message for good; `meanwhile` runs before the hub answers. Returns once
    /// the refused message is in recovery.
    private func answerRefused(
        cause: String = "", meanwhile: @escaping @MainActor (MutationRuntime, String) throws -> Void = { _, _ in }
    ) async throws -> (store: QuestionStore, runtime: MutationRuntime, connection: FakeHubConnection) {
        let connection = FakeHubConnection()
        source.response = historyRead()
        source.thread = askingThread([("c1", false)])
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "outbox", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        var refused = false
        connection.handlers["turn/start"] = { [weak runtime] params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            if !refused, let runtime {
                refused = true
                try meanwhile(runtime, id)
                throw mutationError(id, outcome: .notAccepted, cause: cause)
            }
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let composer = ComposerStore(ref: testTarget.ref, runtime: runtime, source: source, persistence: InMemoryPersistence(), draftKey: "d")
        let store = QuestionStore(source: source) { try composer.sendText($0).clientMutationId }
        runtime.attach(source, to: testTarget.ref) { store.takeBack($0) }
        store.reconcile()
        store.setResolution(.option(labels: ["No"]), for: askID("c1"))
        #expect(store.send(try #require(store.batches.first).id) == .sent)
        #expect(await settled { !runtime.refused(for: testTarget.ref).isEmpty })
        return (store, runtime, connection)
    }

    @Test(arguments: ["", "journaledRejection"])
    func anAnswerRefusedForGoodOffersItsQuestionAgainAndEachAnswerGoesOutOnce(cause: String) async throws {
        let (store, runtime, connection) = try await answerRefused(cause: cause)
        #expect(store.questions.map(\.key) == [askID("c1")])
        #expect(store.answers[askID("c1")]?.resolution == .option(labels: ["No"]))
        #expect(store.send(try #require(store.batches.first).id) == .sent)
        #expect(await settled { connection.calls(to: .turnStart).count == 2 && runtime.store.outbox(for: testTarget.ref).isEmpty })
        #expect(store.questions.isEmpty)
        let sent = try connection.params(of: .turnStart).map(\.clientMutationId)
        #expect(Set(sent).count == 2)
        #expect(runtime.refused(for: testTarget.ref).map(\.clientMutationId) == [sent[0]])
    }

    @Test func aRefusedAnswerStaysTheAnswerWhileAnotherAttemptMayHaveLanded() async throws {
        let (store, _, _) = try await answerRefused { runtime, id in try runtime.store.markAttempted(id) }
        #expect(store.questions.isEmpty)
    }

    @Test func aRefusedAnswerDoesNotBringBackAQuestionAnsweredElsewhere() async throws {
        let (store, _, _) = try await answerRefused { [source] _, _ in
            source.thread = askingThread([("c1", false)], resolvedAfter: true)
        }
        #expect(store.questions.isEmpty)
    }

    @Test func theAnswersGoOutAsAPlainSendThroughTheComposer() throws {
        let connection = FakeHubConnection()
        source.thread = askingThread([("c1", true)])
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "outbox", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        let composer = ComposerStore(ref: testTarget.ref, runtime: runtime, source: source, persistence: InMemoryPersistence(), draftKey: "d")
        let store = QuestionStore(source: source) { try composer.sendText($0).clientMutationId }
        store.reconcile()
        #expect(store.send(try #require(store.batches.first).id) == .sent)
        let record = try #require(runtime.store.outbox(for: testTarget.ref).first)
        guard case .start(let params) = record.payload else {
            Issue.record("answers did not go out as a turn/start")
            return
        }
        #expect(params.input.first?.text == "[answers]\n1. [H-c1] → \"Yes\"")
        #expect(params.expectedAskRevision == nil)
        #expect(params.expectedAskBootGeneration.isEmpty)
    }
}

// MARK: Approvals

private let pendingApproval: SandboxEscalationRequested = {
    var value = SandboxEscalationRequested()
    value.threadId = testTarget.threadId
    value.ref = testTarget.ref
    value.escalationId = "approval"
    value.tool = "exec"
    value.mode = "workspace"
    value.kind = "read"
    value.deniedPath = "/outside"
    value.command = "cat /outside"
    value.partiallyRan = true
    value.outputSoFar = "partial"
    return value
}()

@MainActor
struct PendingApprovalsTests {
    @Test func hydratesThenAppliesOnlyMatchingLiveFrames() {
        var model = threadModel(status: ThreadStatusValue.active)
        model.pendingEscalations = [pendingApproval]
        let elsewhere = SandboxEscalationResolved(threadId: "other", ref: "other:s", escalationId: "approval")
        model = PendingApprovals.applying(elsewhere, to: model)
        #expect(model.pendingEscalations.count == 1)

        var updated = pendingApproval
        updated.deniedPath = "/updated"
        model = PendingApprovals.applying(updated, to: model)
        #expect(model.pendingEscalations == [updated])

        model = PendingApprovals.applying(SandboxEscalationResolved(threadId: pendingApproval.threadId, ref: pendingApproval.ref, escalationId: "approval"), to: model)
        #expect(model.pendingEscalations.isEmpty)
    }

    @Test func aFrameWithoutARefRoutesByThreadId() {
        let model = threadModel(status: ThreadStatusValue.active)
        var frame = pendingApproval
        frame.ref = ""
        #expect(PendingApprovals.applying(frame, to: model).pendingEscalations.count == 1)
        frame.threadId = "another-thread"
        #expect(PendingApprovals.applying(frame, to: model).pendingEscalations.isEmpty)
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ApprovalStoreTests {
    let connection = FakeHubConnection()
    let source = FakeThreadSource()

    init() {
        var model = threadModel(status: ThreadStatusValue.active)
        model.pendingEscalations = [pendingApproval]
        source.thread = model
    }

    private func store() -> ApprovalStore {
        ApprovalStore(ref: testTarget.ref, source: source, transport: connection)
    }

    @Test func sendsTheDisplayedCurrentApprovalOnceThenRereads() async throws {
        let reply = Gate()
        connection.on(.evenerSandboxEscalationResolve) { _ in
            await reply.wait()
            return EmptyResponse()
        }
        let approvals = store()
        let first = Task { await approvals.resolve(pendingApproval, approve: true) }
        #expect(await settled { reply.arrivals == 1 })
        #expect(approvals.inFlight == "approval")
        await approvals.resolve(pendingApproval, approve: false)
        await approvals.refresh()
        #expect(source.rereads == 0)
        reply.open()
        await first.value
        #expect(source.rereads == 1)
        #expect(approvals.inFlight == nil)
        #expect(!approvals.unconfirmed)
        let sent = try connection.params(of: .evenerSandboxEscalationResolve)
        #expect(sent == [SandboxEscalationResolveParams(ref: testTarget.ref, escalationId: "approval", approve: true)])
    }

    @Test func anAcknowledgedCardHidesUntilAReadAfterTheDecisionStillListsIt() async throws {
        let reply = Gate()
        connection.on(.evenerSandboxEscalationResolve) { _ in
            await reply.wait()
            return EmptyResponse()
        }
        let reread = Gate()
        source.onReread = { await reread.wait() }
        let approvals = store()
        let decision = Task { await approvals.resolve(pendingApproval, approve: true) }
        #expect(await settled { reply.arrivals == 1 })
        reply.open()
        #expect(await settled { reread.arrivals == 1 })
        // Acknowledged: hidden while the read that can confirm it runs.
        #expect(approvals.pending.isEmpty)
        reread.open()
        await decision.value
        // The read after the decision still lists it: the hub is the truth.
        #expect(approvals.pending == [pendingApproval])
    }

    @Test func anAcknowledgedCardTheRereadDropsStaysGone() async throws {
        connection.on(.evenerSandboxEscalationResolve) { _ in EmptyResponse() }
        source.onReread = { [source] in source.thread?.pendingEscalations = [] }
        let approvals = store()
        await approvals.resolve(pendingApproval, approve: true)
        #expect(approvals.pending.isEmpty)
        #expect(!approvals.unconfirmed)
    }

    @Test func refusesAChangedResolvedOrStaleCardBeforeSending() async {
        connection.on(.evenerSandboxEscalationResolve) { _ in EmptyResponse() }
        let approvals = store()
        var changed = pendingApproval
        changed.deniedPath = "/different"
        source.thread?.pendingEscalations = [changed]
        await approvals.resolve(pendingApproval, approve: true)
        source.thread?.pendingEscalations = []
        await approvals.resolve(pendingApproval, approve: false)
        source.thread?.pendingEscalations = [pendingApproval]
        source.thread?.ref = "local:other"
        await approvals.resolve(pendingApproval, approve: true)
        source.thread?.ref = testTarget.ref
        approvals.dispose()
        await approvals.resolve(pendingApproval, approve: true)
        #expect(connection.calls.isEmpty)
    }

    @Test func aFailureIsUnconfirmedAndANewPressTriesAgain() async {
        connection.handlers["evener/sandbox/escalation/resolve"] = { _ in throw HubConnectionError.connectionLost }
        let approvals = store()
        await approvals.resolve(pendingApproval, approve: false)
        #expect(approvals.unconfirmed)
        #expect(approvals.inFlight == nil)
        #expect(source.rereads == 0)
        await approvals.resolve(pendingApproval, approve: true)
        #expect(connection.calls.count == 2)
    }

    @Test func aFailedRereadStaysUnconfirmedUntilARereadSucceeds() async {
        connection.on(.evenerSandboxEscalationResolve) { _ in EmptyResponse() }
        source.failure = HubConnectionError.timedOut
        let approvals = store()
        await approvals.resolve(pendingApproval, approve: true)
        #expect(approvals.unconfirmed)
        await approvals.refresh()
        #expect(approvals.unconfirmed)
        source.failure = nil
        await approvals.refresh()
        #expect(!approvals.unconfirmed)
    }

    @Test func aCardTheRereadRemovedIsNotSent() async {
        connection.handlers["evener/sandbox/escalation/resolve"] = { _ in throw HubConnectionError.connectionLost }
        let approvals = store()
        await approvals.resolve(pendingApproval, approve: true)
        source.onReread = { [source] in source.thread?.pendingEscalations = [] }
        await approvals.refresh()
        #expect(!approvals.unconfirmed)
        await approvals.resolve(pendingApproval, approve: false)
        #expect(connection.calls.count == 1)
    }

    @Test func lateAnswersAfterDisposalChangeNothing() async {
        let reply = Gate()
        connection.on(.evenerSandboxEscalationResolve) { _ in
            await reply.wait()
            return EmptyResponse()
        }
        let approvals = store()
        let request = Task { await approvals.resolve(pendingApproval, approve: true) }
        #expect(await settled { reply.arrivals == 1 })
        approvals.dispose()
        reply.open()
        await request.value
        await approvals.refresh()
        #expect(source.rereads == 0)
        #expect(approvals.inFlight == "approval")
    }
}
