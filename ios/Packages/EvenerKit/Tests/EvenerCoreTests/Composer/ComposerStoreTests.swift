import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
func threadModel(status: String, queueDepth: Int = 0, askPending: Bool = false, resumeRequired: Bool = false) -> ThreadModel {
    var model = ThreadModel(ref: testTarget.ref, threadId: testTarget.threadId, lastFrameAt: Date(timeIntervalSince1970: 0))
    model.instanceId = testTarget.instanceId
    model.status = ThreadStatus(type: status)
    model.askPending = askPending
    model.resumeRequired = resumeRequired
    var capabilities = ThreadCapabilities()
    capabilities.send = status != ThreadStatusValue.active
    capabilities.queue = true
    capabilities.steer = true
    capabilities.interrupt = true
    model.capabilities = capabilities
    model.queue = QueueState(depth: queueDepth, revision: 9)
    return model
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ComposerStoreTests {
    let connection = FakeHubConnection()
    let persistence = InMemoryPersistence()
    let source = FakeThreadSource()
    let editStorage = FlakyPersistence { value in
        guard let draft = value as? ComposerDraft else { return false }
        return draft.pendingSubmission == nil && Thread.isMainThread
    }

    init() {
        // No handler answers, so the settle reads submits start fail and
        // nothing is dispatched: these tests look at what was written.
        source.thread = threadModel(status: ThreadStatusValue.idle)
    }

    @Test func aRestoredFileWaitsUntilTheSessionAcceptsFileInput() throws {
        source.thread = threadModel(status: ThreadStatusValue.active, queueDepth: 1)
        source.thread?.capabilities.fileInput = true
        let (original, _) = try makeComposer(using: editStorage)
        let file = try original.addAttachment(kind: .file, mediaType: "text/csv", data: Data([9]), name: "rows.csv")
        original.flushDraft()
        source.thread?.capabilities.fileInput = false
        let (reopened, _) = try makeComposer(using: editStorage)
        #expect(!reopened.actions.send.isAvailable)
        #expect(!reopened.actions.steer.isAvailable)
        #expect(throws: ComposerSubmitError.unavailable) { try reopened.send() }
        #expect(reopened.draft.attachments == [file])
        source.thread?.capabilities.fileInput = true
        #expect(try reopened.send().displayInput?.first?.name == file.name)
    }

    @Test func anInstalledHarnessTakesOnlyTextSoStagedAttachmentsHoldSend() throws {
        source.thread = threadModel(status: ThreadStatusValue.idle)
        source.thread?.capabilities.fileInput = true
        let (composer, _) = try makeComposer()
        try composer.setText("look")
        // A native session keeps photo support.
        let native = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: "native.png")
        #expect(composer.actions.send.isAvailable)
        try composer.removeAttachment(marker: native.marker)

        // The rule keys on the harness identity, not a capability: even a
        // foreign harness whose descriptor offers file input takes text
        // only (mobile-native's acceptsAttachments).
        source.thread?.harness = "codex"
        let photo = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([2]), name: "shot.png")
        #expect(!composer.actions.send.isAvailable)
        #expect(!composer.actions.steer.isAvailable)
        #expect(throws: ComposerSubmitError.unavailable) { try composer.send() }
        // The staged photo stays visible and removable, and the remaining
        // text submits once it is gone.
        #expect(composer.draft.attachments == [photo])
        try composer.removeAttachment(marker: photo.marker)
        #expect(composer.actions.send.isAvailable)
        #expect(try composer.send().payload.methodName == "turn/start")
    }

    /// The next message runs ahead of what a Stop parked, a start behind it
    /// included, and queues behind a start that is on its way.
    @Test func sendStaysSendWhileThisPhonesStartWaitsBehindAParkedMessage() throws {
        let (composer, runtime) = try makeComposer()
        try composer.setText("first")
        let start = try composer.send()
        try runtime.store.settleReceipt(start.clientMutationId, projectionState: .pending)
        try composer.setText("second")
        func action(_ status: String, queueDepth: Int) -> SendQueueAction {
            source.thread = threadModel(status: status, queueDepth: queueDepth)
            source.thread?.pendingMutations = [
                PendingMutation(
                    clientMutationId: start.clientMutationId, method: "turn/start", executionState: "accepted")
            ]
            return composer.actions.sendDecision.action
        }
        #expect(action(ThreadStatusValue.idle, queueDepth: 1) == .send)
        #expect(action(ThreadStatusValue.idle, queueDepth: 0) == .queue)
        #expect(action(ThreadStatusValue.active, queueDepth: 1) == .queue)
    }

    @Test func offlineAMessageWaitsAsAQueuedMessage() throws {
        connection.isConnected = false
        let (composer, _) = try makeComposer()
        try composer.setText("from the subway")
        #expect(composer.actions.sendDecision.action == .queue)
        #expect(try composer.send().payload.methodName == "turn/queue")
    }

    func makeComposer(using storage: (any Persistence)? = nil) throws -> (ComposerStore, MutationRuntime) {
        let persistence = storage ?? self.persistence
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: persistence, key: "outbox", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        let composer = ComposerStore(ref: testTarget.ref, runtime: runtime, source: source, persistence: persistence, draftKey: "draft:local:s1")
        return (composer, runtime)
    }

    @Test func typingSavesOffTheMainThreadAndSendClearsTheLatestDraft() async throws {
        let (composer, _) = try makeComposer(using: editStorage)
        try composer.setText("first", replacing: NSRange(location: 0, length: 0), typing: true)
        try await settled("the typed draft reached storage") {
            (try? editStorage.load(ComposerDraft.self, forKey: "draft:local:s1"))?.text == "first"
        }
        for i in 1...10 { try composer.setText("edit \(i)", typing: true) }
        let sent = try composer.send()
        #expect(sent.displayInput?.first?.text == "edit 10")
        let (reopened, _) = try makeComposer(using: editStorage)
        #expect(reopened.draft.isEmpty)
    }

    enum DraftSource: CaseIterable { case typed, earlierCopy, share }

    @Test(arguments: DraftSource.allCases)
    func aSubmittedDraftCannotSendAgainAfterCleanupFails(source: DraftSource) throws {
        let storage = FlakyPersistence { ($0 as? ComposerDraft)?.isEmpty == true }
        let (composer, runtime) = try makeComposer(using: storage)
        let shareID = UUID()
        switch source {
        case .earlierCopy:
            let refused = try refusedMessage(composer, runtime, uncertain: true)
            try composer.restoreRefused(refused.clientMutationId)
        case .typed:
            try composer.setText("Check the retry")
        case .share:
            try composer.acceptShare(id: shareID, text: "Check the retry", attachments: [])
        }
        let message = composer.draft.text
        storage.failRemoves(true)
        let sent = try? composer.send()
        let row = try #require(runtime.store.outbox(for: testTarget.ref).first)
        #expect(sent?.clientMutationId == row.clientMutationId)
        #expect(composer.draft.isEmpty)

        // A completed row may leave the outbox before the phone is reopened.
        try runtime.store.settleApplied(row.clientMutationId)
        let (reopened, restarted) = try makeComposer(using: storage)
        #expect(reopened.draft.isEmpty)
        if source == .share {
            try reopened.acceptShare(id: shareID, text: message, attachments: [])
            #expect(reopened.draft.isEmpty)
        }
        #expect(throws: ComposerSubmitError.unavailable) { try reopened.send() }
        #expect(restarted.store.outbox(for: testTarget.ref).isEmpty)

        storage.failRemoves(false)
        try reopened.setText(message)
        let another = try reopened.send()
        #expect(another.clientMutationId != row.clientMutationId)
        #expect(restarted.store.outbox(for: testTarget.ref) == [another])
    }

    @Test func aDraftRemainsEditableWhenTheQueueRefusesItsSubmission() throws {
        let storage = FlakyPersistence { $0 is MutationOutboxStore.Snapshot }
        let (composer, _) = try makeComposer(using: storage)
        try composer.setText("before enqueue")
        #expect(throws: FlakyPersistence.Failure.self) { try composer.send() }

        let (reopened, runtime) = try makeComposer(using: storage)
        #expect(runtime.store.outbox(for: testTarget.ref).isEmpty)
        #expect(reopened.draft.text == "before enqueue")
        try reopened.setText("revised after reopening")
        let (edited, _) = try makeComposer(using: storage)
        #expect(edited.draft.text == "revised after reopening")
    }

    @Test func catalogSelectionsSurviveReopeningAndSendWithoutPromptText() throws {
        source.thread?.capabilities.skillInput = true
        source.thread?.capabilities.commandInput = true
        let (composer, _) = try makeComposer()
        try composer.toggleSelection(.skill("review"))
        try composer.toggleSelection(.command("team:status"))
        let (reopened, _) = try makeComposer()
        #expect(reopened.actions.send.isAvailable)
        let record = try reopened.send()
        #expect(record.displayInput?.map(\.name) == ["review", "team:status"])
        #expect(record.displayInput?.map(\.type) == ["skill", "command"])
        #expect(reopened.draft.selections.isEmpty)
    }

    @Test func identicalPlainTextAndCatalogKindsKeepTheirExactOccurrencesOnSend() throws {
        source.thread?.capabilities.commandInput = true
        source.thread?.capabilities.skillInput = true
        let (composer, _) = try makeComposer()
        let text = "🧪 /same /same /same"
        try composer.setText(text)
        let matches = text.ranges(of: "/same")
        try composer.insertSelection(.skill("same"), replacing: matches[1], with: "/same")
        try composer.insertSelection(.command("same"), replacing: matches[2], with: "/same")
        let (reopened, _) = try makeComposer()
        #expect(reopened.draft.selections == [.skill("same"), .command("same")])
        let record = try reopened.send()
        #expect(record.displayInput?.first?.text == text)
        #expect(record.displayInput?.first?.mentions == [
            InputMention(kind: "skill", name: "same", offset: 9),
            InputMention(kind: "command", name: "same", offset: 15),
        ])
        #expect(record.displayInput?.dropFirst().map(\.type) == ["skill", "command"])
    }

    @Test func deletingOneIdenticalOccurrenceKeepsTheOtherOccurrenceAndItsKind() throws {
        let (composer, _) = try makeComposer()
        let text = "🧪 /same /same /same"
        try composer.setText(text)
        let matches = text.ranges(of: "/same")
        try composer.insertSelection(.skill("same"), replacing: matches[0], with: "/same")
        try composer.insertSelection(.command("same"), replacing: matches[1], with: "/same")
        try composer.setText("🧪 /same /same", replacing: NSRange(location: 3, length: 6))
        let (reopened, _) = try makeComposer()
        #expect(reopened.draft.text == "🧪 /same /same")
        #expect(reopened.draft.selections == [.command("same")])
        #expect(reopened.draft.mentions == [InputMention(kind: "command", name: "same", offset: 3)])
        try reopened.setText("🧪 /same", replacing: NSRange(location: 3, length: 6))
        #expect(reopened.draft.selections.isEmpty)
        #expect(reopened.draft.mentions.isEmpty)
    }

    @Test func deletingAnAttachmentPillLeavesItsTileAndIdenticalProseIntact() throws {
        let (composer, _) = try makeComposer()
        let prose = "🧪 [image 1] "
        try composer.setText(prose)
        let image = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: "p.png",
                                               insertingAt: prose.endIndex..<prose.endIndex)
        let anchoredLength = image.markerText.utf16.count
        try composer.setText(prose + " ", replacing: NSRange(location: prose.utf16.count, length: anchoredLength))
        let (reopened, _) = try makeComposer()
        #expect(reopened.draft.attachments.map(\.marker) == [image.marker])
        #expect(reopened.draft.attachmentAnchors.isEmpty)
        let record = try reopened.send()
        #expect(record.displayInput?.first?.text == prose + " ")
        #expect(record.displayInput?.filter { $0.type == "image" }.count == 1)
    }

    @Test func removingAnAttachmentTileRemovesOnlyItsOwnMarkedOccurrence() throws {
        let (composer, _) = try makeComposer(using: editStorage)
        let prose = "🧪 [image 1] "
        try composer.setText(prose, typing: true)
        let first = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: "first.png",
                                               insertingAt: prose.startIndex..<prose.endIndex)
        #expect(composer.draft.text.hasPrefix(prose))
        let current = composer.draft.text
        let second = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([2]), name: "second.png",
                                                insertingAt: current.startIndex..<current.startIndex)
        try composer.removeAttachment(marker: first.marker)
        composer.flushDraft()
        let (reopened, _) = try makeComposer(using: editStorage)
        #expect(reopened.draft.text == "[image 2] " + prose + " ")
        #expect(reopened.draft.attachmentAnchors == [ComposerAttachmentAnchor(marker: second.marker, offset: 0)])
        let record = try reopened.send()
        #expect(record.displayInput?.first?.text == "(attached image 2: second.png) " + prose + " ")
        #expect(record.displayInput?.filter { $0.type == "image" }.map(\.name) == ["second.png"])
    }

    @Test func quotingRepeatedSelectionsPreservesDraftAndSelectedWhitespaceOnReopen() throws {
        let (composer, _) = try makeComposer(using: editStorage)
        let original = "Inspection  "
        let passage = "  print(\"☕️\")\n    return  "
        try composer.setText(original, typing: true)
        let file = try composer.addAttachment(kind: .file, mediaType: "text/plain", data: Data([1]), name: "a.txt")
        try composer.appendQuote(passage)
        try composer.appendQuote(passage)
        let quote = ">   print(\"☕️\")\n>     return  \n\n"
        composer.flushDraft()
        let (reopened, _) = try makeComposer(using: editStorage)
        #expect(reopened.draft.text == original + "\n\n" + quote + quote)
        #expect(reopened.draft.attachments == [file])
    }

    @Test func theDraftIsSavedAsThePersonTypesAndRestoredOnOpen() throws {
        let (composer, _) = try makeComposer()
        try composer.setText("half a thought")
        let image = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: "a.png")
        try composer.setText("half a thought \(image.markerText)")

        let (reopened, _) = try makeComposer()
        #expect(reopened.draft == composer.draft)
        #expect(reopened.draft.attachments.map(\.marker) == [1])
        #expect(reopened.draft.nextMarker == 2)
    }

    @Test func sendingWritesTheOutboxThenClearsTheDraftKeepingTheMarkerCounter() throws {
        let (composer, runtime) = try makeComposer()
        let image = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1, 2]), name: "a.png")
        try composer.setText("look \(image.markerText)")
        let record = try composer.send()

        #expect(record.payload.methodName == "turn/start")
        guard case .start(let params) = record.payload else { return }
        #expect(params.input.map(\.type) == [InputItemTypeValue.text, InputItemTypeValue.image])
        #expect(params.input.first?.text == "look (attached image 1: a.png)")
        #expect(params.expectedInstanceId == "instance-1")
        #expect(record.composerText == "look [image 1]")
        #expect(record.attachments.map(\.marker) == [1])
        #expect(composer.draft.text.isEmpty && composer.draft.attachments.isEmpty)
        #expect(composer.draft.nextMarker == 2)
        #expect(composer.pendingInputs.map(\.id) == [record.clientMutationId])
        #expect(composer.pendingInputs.first?.attachmentCount == 1)
        #expect(runtime.store.outbox(record.clientMutationId) != nil)
        let (reopened, _) = try makeComposer()
        #expect(reopened.draft.text.isEmpty)
    }

    @Test func aSecondMessageQueuesBehindThisPhonesOwnUnshownSend() throws {
        let (composer, _) = try makeComposer()
        try composer.setText("one")
        try composer.send()
        try composer.setText("two")
        #expect(composer.actions.sendDecision.action == .queue)
        let second = try composer.send()
        #expect(second.payload.methodName == "turn/queue")
    }

    @Test(arguments: [ComposerVerb.queue, .steer, .drain(expectedQueueRevision: 1), .promote(index: 0, entryId: "q1")])
    func aMessageQueuesBehindWhateverStillWaitsInThisPhonesOutbox(_ waiting: ComposerVerb) throws {
        let (composer, runtime) = try makeComposer()
        try runtime.submit(
            waiting, to: testTarget, input: [InputItem(type: InputItemTypeValue.text, text: "one")],
            barrier: runtime.stopBarrier(for: testTarget.ref))
        try composer.setText("two")
        #expect(try composer.send().payload.methodName == "turn/queue")
    }

    @Test func aStopsInterruptAndWhatItHeldNeverMakeAMessageQueue() throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        let (composer, _) = try makeComposer()
        try composer.setText("held")
        try composer.send()
        try composer.stop()
        source.thread = threadModel(status: ThreadStatusValue.idle)
        try composer.setText("next")
        #expect(try composer.send().payload.methodName == "turn/start")
    }

    @Test func aSendBehindAWaitingMessageStillResumesASessionThatNeedsIt() throws {
        source.thread = threadModel(status: ThreadStatusValue.idle, resumeRequired: true)
        let (composer, runtime) = try makeComposer()
        try runtime.submit(
            .queue, to: testTarget, input: [InputItem(type: InputItemTypeValue.text, text: "one")],
            barrier: runtime.stopBarrier(for: testTarget.ref))
        try composer.setText("two")
        let record = try composer.send()
        #expect(record.payload.methodName == "turn/queue")
        #expect(record.resumeForSend == true)
    }

    @Test func workingWithAnEmptyDraftStopsAndStopIsOneDurableStep() throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        let (composer, runtime) = try makeComposer()
        #expect(composer.actions.primary == .stop)
        try composer.setText("queued")
        let queued = try composer.send()
        #expect(queued.payload.methodName == "turn/queue")
        let interrupt = try composer.stop()
        #expect(interrupt.payload.methodName == "turn/interrupt")
        #expect(runtime.store.outbox(queued.clientMutationId)?.state == .canceled)
        #expect(composer.heldByStop.map(\.clientMutationId) == [queued.clientMutationId])
    }

    /// Its request names no turn, so the phone remembers which one it showed.
    @Test func aStopWithNoAnswerGoesAgainForTheTurnThatRan() async throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        source.thread?.runningTurnId = "turn-1"
        let (composer, runtime) = try makeComposer()
        connection.on(.evenerThreadHistoryRead) { _ in
            var read = historyRead(status: ThreadStatusValue.active)
            read.thread.evener.activeTurnId = "turn-1"
            return read
        }
        connection.handlers["turn/interrupt"] = { _ in throw HubConnectionError.connectionLost }
        let stop = try composer.stop()
        #expect(await settled { runtime.store.outbox(stop.clientMutationId)?.attempted == true })
        // A fixed pump: what the press itself started ends here.
        _ = await settled { false }
        let sent = connection.calls(to: .turnInterrupt).count

        connection.on(.turnInterrupt) { TurnInterruptResponse(receipt: receipt($0.clientMutationId, projection: .reflected)) }
        connection.generation = 2
        await runtime.connected(generation: 2)
        #expect(await settled { runtime.store.outbox(stop.clientMutationId) == nil })
        #expect(connection.calls(to: .turnInterrupt).count == sent + 1)
    }

    @Test func steerGoesAsASteerOrAsADrainFencedOnTheQueueRevision() throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        let (composer, _) = try makeComposer()
        try composer.setText("change course")
        let steer = try composer.steer()
        #expect(steer.payload.methodName == "turn/steer")

        source.thread = threadModel(status: ThreadStatusValue.active, queueDepth: 2)
        try composer.setText("and drain")
        let drain = try composer.steer()
        guard case .drain(let params) = drain.payload else {
            Issue.record("not a drain")
            return
        }
        #expect(params.expectedQueueRevision == 9)
    }

    @Test func anUnavailableActionWritesNothing() throws {
        let (composer, runtime) = try makeComposer()
        #expect(throws: ComposerSubmitError.unavailable) { try composer.send() }
        try composer.setText("idle steer")
        #expect(throws: ComposerSubmitError.unavailable) { try composer.steer() }
        #expect(throws: ComposerSubmitError.unavailable) { try composer.stop() }
        #expect(runtime.store.targetRefs().isEmpty)
        #expect(composer.draft.text == "idle steer")
    }

    @Test(arguments: [false, true])
    func sendingThroughRecoveryKeepsTheMutationIdentityWhenTheSessionResumes(onReplacement: Bool) async throws {
        source.thread = threadModel(status: ThreadStatusValue.idle, resumeRequired: true)
        let destination = onReplacement ? "local:replacement" : testTarget.ref
        var resumed = false
        func current() -> ThreadHistoryReadResponse {
            var read = historyRead(ref: resumed ? destination : testTarget.ref, resumeRequired: !resumed)
            if resumed { read.thread.evener.instanceId = "resumed-instance" }
            return read
        }
        connection.on(.evenerThreadHistoryRead) { _ in current() }
        connection.on(.threadResume) { _ in
            resumed = true
            return ThreadResumeResponse(thread: current().thread)
        }
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId)) }
        let (composer, runtime) = try makeComposer()
        try composer.setText("hello")
        let intent = try composer.send()
        #expect(await settled { runtime.store.accepted(intent.clientMutationId) != nil })
        let starts = try connection.params(of: .turnStart)
        #expect(starts.count == 1)
        let sent = try #require(starts.first)
        #expect(sent.ref == destination)
        #expect(sent.expectedInstanceId == "resumed-instance")
        #expect(sent.clientMutationId == intent.clientMutationId)
        #expect(sent.input == ComposerInput.build(text: "hello"))
        #expect(connection.calls(to: .threadResume).count == 1)
    }

    @Test func aSavedForeignHarnessBlocksSendWhileANativeSessionSendsAndResumes() throws {
        source.thread = threadModel(status: ThreadStatusValue.idle, resumeRequired: true)
        let (composer, _) = try makeComposer()
        try composer.setText("parked draft")
        // A saved foreign harness waits for the person's own Resume; Send
        // never resumes it (the phone's needsHarnessReconnect fence).
        source.thread?.harness = "codex"
        #expect(composer.actions.sendDecision == SendQueueDecision(.none, .recoveryFenced))
        #expect(!composer.actions.send.isAvailable)
        #expect(throws: ComposerSubmitError.unavailable) { try composer.send() }
        #expect(composer.draft.text == "parked draft")
        // A native session keeps its send-and-resume.
        source.thread?.harness = ""
        #expect(composer.actions.sendDecision == SendQueueDecision(.send, .recoverySend))
        #expect(composer.actions.send.isAvailable)
    }

    @Test func aShutDownSessionsFirstMessageIsTheTurnStartThatResumesIt() throws {
        var closed = threadModel(status: ThreadStatusValue.closed)
        closed.capabilities.send = true
        source.thread = closed
        let (composer, _) = try makeComposer()
        try composer.setText("wake up")
        #expect(composer.actions.sendDecision.action == .resume)
        #expect(try composer.send().payload.methodName == "turn/start")
    }

    @Test func stopAtTheReplacementWhileResumingHoldsTheWaitingMessage() async throws {
        source.thread = threadModel(status: ThreadStatusValue.idle, resumeRequired: true)
        let target = MutationTarget(ref: "local:new", threadId: "new", instanceId: "next")
        let gate = Gate()
        connection.on(.evenerThreadHistoryRead) { params in historyRead(ref: params.ref, resumeRequired: params.ref == testTarget.ref) }
        connection.on(.threadResume) { _ in
            await gate.wait()
            return ThreadResumeResponse(thread: historyRead(ref: target.ref).thread)
        }
        let (composer, runtime) = try makeComposer()
        try composer.setText("wait")
        let intent = try composer.send()
        #expect(await settled { gate.arrivals == 1 })
        _ = try runtime.stop(target, runningTurnId: nil)
        gate.open()
        #expect(await settled { runtime.heldByStop(for: target.ref).contains { $0.wireId == intent.wireId } })
        #expect(connection.calls(to: .turnStart).isEmpty)
    }

    @Test func replacementSessionKeepsBothDraftsAndTheirAttachmentAnchors() throws {
        let (sourceDraft, runtime) = try makeComposer()
        let target = MutationTarget(ref: "local:resumed", threadId: "resumed", instanceId: "new")
        let destination = ComposerStore(ref: target.ref, runtime: runtime, source: source,
                                            persistence: persistence, draftKey: "resumed-draft")
        let first = try destination.addAttachment(kind: .file, mediaType: "text/plain", data: Data([1]), name: "a")
        try destination.setText("first \(first.markerText)")
        let second = try sourceDraft.addAttachment(kind: .file, mediaType: "text/plain", data: Data([2]), name: "b")
        try sourceDraft.setText("also \(second.markerText)")
        try sourceDraft.moveDraft(to: destination, target: target, for: "send-1")
        try sourceDraft.moveDraft(to: destination, target: target, for: "send-1")
        let reopened = ComposerStore(ref: target.ref, runtime: runtime, source: source,
                                         persistence: persistence, draftKey: "resumed-draft")
        #expect(reopened.draft.attachments.map(\.data) == [Data([1]), Data([2])])
        #expect(reopened.draft.text == "first [file 1]\n\nalso [file 2]")
        #expect(sourceDraft.draft.isEmpty)
    }

    @Test func aNewSourceEditSurvivesAReopenBetweenDraftCopyAndCleanup() throws {
        let storage = FlakyPersistence()
        let (_, runtime) = try makeComposer()
        let target = MutationTarget(ref: "local:replaced", threadId: "replaced", instanceId: "next")
        func open(_ ref: String) throws -> ComposerStore {
            ComposerStore(ref: ref, runtime: runtime, source: source, persistence: storage, draftKey: ref)
        }
        let first = try open(testTarget.ref)
        let destination = try open(target.ref)
        try first.setText("during resume")
        storage.failRemoves(true)
        #expect(throws: FlakyPersistence.Failure.self) {
            try first.moveDraft(to: destination, target: target, for: "one-send")
        }
        let reopened = try open(testTarget.ref)
        #expect(reopened.draft.isEmpty)
        try reopened.setText("a later edit")
        storage.failRemoves(false)
        try reopened.moveDraft(to: destination, target: target, for: "one-send")
        #expect(try open(target.ref).draft.text == "during resume\n\na later edit")
    }

    @Test func attachmentsOverTheLimitsAreRefusedAtStaging() throws {
        let (composer, _) = try makeComposer()
        for _ in 0..<AttachmentLimits.maxAttachments {
            try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: nil)
        }
        #expect(throws: ComposerSubmitError.attachments(.tooMany)) {
            try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: nil)
        }
        try composer.removeAttachment(marker: 1)
        #expect(throws: ComposerSubmitError.attachments(.tooLarge)) {
            try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data(count: AttachmentLimits.maxImageBytes + 1), name: nil)
        }
    }

    @Test func removingAnAttachmentRemovesItsAnchor() throws {
        let (composer, _) = try makeComposer()
        let first = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: nil)
        let second = try composer.addAttachment(kind: .file, mediaType: "text/csv", data: Data([2]), name: "rows.csv")
        try composer.setText("a \(first.markerText) b \(second.markerText)")
        try composer.removeAttachment(marker: first.marker)
        #expect(composer.draft.text == "a  b [file 2]")
        #expect(composer.draft.attachments.map(\.marker) == [2])
    }

    @Test func aRefusedMessageGoesBackIntoTheDraftWithItsAttachments() async throws {
        let (composer, runtime) = try makeComposer()
        let image = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([7]), name: "a.png")
        try composer.setText("look \(image.markerText)")
        let record = try composer.send()
        try runtime.store.transferToRecovery(record.clientMutationId, kind: .rejected, reason: "turn is already active")
        #expect(composer.refused.map(\.clientMutationId) == [record.clientMutationId])

        try composer.setText("meanwhile")
        try composer.restoreRefused(record.clientMutationId)
        #expect(composer.draft.text == "meanwhile\n\nlook [image 2]")
        #expect(composer.draft.attachments.map(\.marker) == [2])
        #expect(composer.draft.attachments.first?.data == Data([7]))
        #expect(composer.refused.isEmpty)
    }

    @Test func aRefusedMessageRestoredAfterARelaunchKeepsEachAnchorOnItsOwnAttachment() throws {
        let refusedID: String
        do {
            let (composer, runtime) = try makeComposer()
            let first = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([1]), name: "one.png")
            let second = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([2]), name: "two.png")
            try composer.setText("a \(first.markerText) b \(second.markerText)")
            let record = try composer.send()
            try runtime.store.transferToRecovery(record.clientMutationId, kind: .rejected)
            refusedID = record.clientMutationId
        }

        // The relaunched composer stages a new image before restoring.
        let (composer, _) = try makeComposer()
        let staged = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([9]), name: "new.png")
        try composer.setText(staged.markerText)
        try composer.restoreRefused(refusedID)

        let markers = composer.draft.attachments.map(\.marker)
        #expect(Set(markers).count == markers.count)
        // Every attachment is anchored exactly once, and each restored anchor
        // still names the bytes it named when the message was written.
        let input = ComposerInput.build(text: composer.draft.text, attachments: composer.draft.attachments)
        let text = try #require(input.first?.text)
        for attachment in composer.draft.attachments {
            #expect(text.components(separatedBy: "(attached image \(attachment.marker):").count == 2)
        }
        #expect(text.contains("(attached image \(staged.marker): new.png)"))
        let one = try #require(composer.draft.attachments.first { $0.data == Data([1]) })
        let two = try #require(composer.draft.attachments.first { $0.data == Data([2]) })
        #expect(text.contains("a (attached image \(one.marker): one.png) b (attached image \(two.marker): two.png)"))
    }

    @Test func restoringARefusedPhotoKeepsTheSelectedSkillAndItsOccurrence() throws {
        source.thread?.capabilities.skillInput = true
        try persistence.save(ComposerDraft(text: "🧪 literal [image 9]", nextMarker: 9), forKey: "draft:local:s1")
        let refusedID: String
        do {
            let (composer, runtime) = try makeComposer()
            let end = composer.draft.text.endIndex
            try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([7]),
                                       name: "reference.png", insertingAt: end..<end)
            let insertion = composer.draft.text.endIndex
            try composer.insertSelection(.skill("test-plan"), replacing: insertion..<insertion, with: "/test-plan ")
            let record = try composer.send()
            try runtime.store.transferToRecovery(record.clientMutationId, kind: .rejected)
            refusedID = record.clientMutationId
        }

        try persistence.save(ComposerDraft(text: "🧭 existing", nextMarker: 10), forKey: "draft:local:s1")
        let (reopened, _) = try makeComposer()
        try reopened.restoreRefused(refusedID)
        let draft = reopened.draft
        let mention = try #require(draft.mentions.first)
        let slash = try #require(mention.range(in: draft.text))
        #expect(draft.text == "🧭 existing\n\n🧪 literal [image 9] [image 10] /test-plan ")
        #expect(draft.text[slash] == "/test-plan")
        #expect(draft.separateSelections.isEmpty)
        let anchor = try #require(draft.attachmentAnchors.first)
        #expect(anchor.marker == 10)
        let attachment = try #require(draft.attachments.first)
        let anchorRange = try #require(anchor.range(in: draft.text, attachment: attachment))
        #expect(draft.text[anchorRange] == "[image 10]")

        try reopened.setText(draft.text.replacingCharacters(in: slash, with: ""), replacing: NSRange(slash, in: draft.text))
        #expect(reopened.draft.selections.isEmpty)
        #expect(reopened.draft.attachments == [attachment])
    }

    /// Sends `text` with one image, then refuses it as the hub might.
    private func refusedMessage(
        _ composer: ComposerStore, _ runtime: MutationRuntime, uncertain: Bool
    ) throws -> MutationRecord {
        let image = try composer.addAttachment(kind: .image, mediaType: "image/png", data: Data([7]), name: "a.png")
        try composer.setText("look \(image.markerText)")
        let record = try composer.send()
        try runtime.store.transferToRecovery(record.clientMutationId, kind: .rejected, deliveryUncertain: uncertain)
        return record
    }

    @Test func anUncertainRestoredMessageWaitsForTheReadBeforeItsResend() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: true)
        try composer.restoreRefused(refused.clientMutationId)
        // The connection changes before the session is read again.
        let held = source.thread
        source.thread = nil
        source.provisionalTarget = testTarget
        // Its resend goes verbatim, as the read decides; until then it waits.
        #expect(!composer.actions.send.isAvailable)
        #expect(throws: ComposerSubmitError.unavailable) { try composer.send() }
        source.thread = held
        #expect(try composer.send().clientMutationId == refused.clientMutationId)
    }

    @Test func anEvenerCommandWaitsForTheReadThatSaysWhetherTheSessionRunsThem() throws {
        source.thread = nil
        source.provisionalTarget = testTarget
        let (composer, _) = try makeComposer()
        // A foreign harness takes this as a prompt and a native session runs
        // it as a command; only the read can say which this session is.
        try composer.setText("/goal inspect the project")
        #expect(!composer.actions.send.isAvailable)
        try composer.setText("Please /goal inspect the project")
        #expect(composer.actions.send.isAvailable)
    }

    @Test func anUnchangedRestoredMessageWhoseDeliveryIsUncertainResendsUnderItsOwnId() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: true)
        try composer.restoreRefused(refused.clientMutationId)
        #expect(composer.earlierCopyDelivery == .uncertain)

        let resent = try composer.send()
        #expect(resent.clientMutationId == refused.clientMutationId)
        #expect(resent.payload == refused.payload)
        #expect(composer.earlierCopyDelivery == nil)
        #expect(composer.draft.text.isEmpty && composer.draft.attachments.isEmpty)
    }

    @Test func anAcceptedMessageThatCannotBeConfirmedRestoresAndResendsUnderItsOwnId() throws {
        let (composer, runtime) = try makeComposer()
        try composer.setText("look")
        let record = try composer.send()
        try runtime.store.settleReceipt(record.clientMutationId, projectionState: .pending)
        #expect(runtime.store.accepted(record.clientMutationId)?.state == .accepted)
        try runtime.store.refuseAccepted(testTarget.ref, kind: .rejected, reason: "history failed")

        let refused = try #require(composer.refused.first)
        #expect(refused.clientMutationId == record.clientMutationId)
        #expect(refused.composerText == "look")
        #expect(refused.deliveryUncertain)
        #expect(runtime.pendingInputs(for: testTarget.ref).isEmpty)

        try composer.restoreRefused(record.clientMutationId)
        #expect(composer.earlierCopyDelivery == .uncertain)
        #expect(composer.draft.text == "look")
        #expect(try composer.send().clientMutationId == record.clientMutationId)
    }

    @Test func anEditedRestoredMessageIsNewWorkUnderAFreshId() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: true)
        try composer.restoreRefused(refused.clientMutationId)
        try composer.setText(composer.draft.text + " again")
        #expect(composer.earlierCopyDelivery == .uncertain)
        let resent = try composer.send()
        #expect(resent.clientMutationId != refused.clientMutationId)
        #expect(composer.earlierCopyDelivery == nil)
    }

    @Test func aRestoreMergedIntoOtherTextIsNewWorkUnderAFreshId() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: true)
        try composer.setText("meanwhile")
        try composer.restoreRefused(refused.clientMutationId)
        #expect(composer.earlierCopyDelivery == .uncertain)
        #expect(try composer.send().clientMutationId != refused.clientMutationId)
    }

    @Test func aCertainRefusalCarriesNoEarlierCopy() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: false)
        try composer.restoreRefused(refused.clientMutationId)
        #expect(composer.earlierCopyDelivery == nil)
        #expect(try composer.send().clientMutationId != refused.clientMutationId)
    }

    @Test func theThreadNamingTheEarlierCopyMarksItDelivered() throws {
        let (composer, runtime) = try makeComposer()
        let refused = try refusedMessage(composer, runtime, uncertain: true)
        try composer.restoreRefused(refused.clientMutationId)
        var recorded = ItemModel(id: "item-1", turnId: "turn-1", type: "userMessage", text: "look", textProvided: true)
        recorded.clientMutationId = refused.clientMutationId
        source.thread?.turns = [TurnModel(id: "turn-1", status: "completed", items: [recorded])]
        #expect(composer.earlierCopyDelivery == .delivered)

        source.thread?.turns = []
        source.thread?.pendingMutations = [PendingMutation(clientMutationId: refused.clientMutationId)]
        #expect(composer.earlierCopyDelivery == .delivered)

        // The earlier copy survives a relaunch with the draft.
        let (reopened, _) = try makeComposer()
        #expect(reopened.earlierCopyDelivery == .delivered)
    }

    @Test func answersGoAsASendEvenBehindThisPhonesOwnPendingSend() throws {
        let (composer, _) = try makeComposer()
        try composer.setText("one")
        try composer.send()
        #expect(composer.actions.sendDecision.action == .queue)
        let answer = try composer.sendText("[answers]\n1. [Deploy?] → \"Yes\"")
        #expect(answer.payload.methodName == "turn/start")
    }

    @Test func answersNeedTheSendControlWhileConnected() throws {
        source.thread = threadModel(status: ThreadStatusValue.active)
        let (composer, runtime) = try makeComposer()
        #expect(throws: ComposerSubmitError.unavailable) { try composer.sendText("[answers]") }
        #expect(runtime.store.targetRefs().isEmpty)
    }

    @Test func offlineAnswersWaitThroughTheSendGate() throws {
        connection.isConnected = false
        let (composer, _) = try makeComposer()
        #expect(try composer.sendText("[answers]").payload.methodName == "turn/queue")
    }

    @Test func sendTextLeavesTheDraftAlone() throws {
        let (composer, _) = try makeComposer()
        try composer.setText("draft stays")
        let record = try composer.sendText("[answers]\n1. [Deploy?] → \"Yes\"")
        #expect(record.payload.methodName == "turn/start")
        #expect(composer.draft.text == "draft stays")
    }
}
