import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

extension ThreadStoreTests {
    @Test func aNewlyQueuedAttachmentReadsItsIdentityFromTheOwningMutation() async throws {
        let file = InputItem(type: "file", name: "timings.csv", metadata: ["size": "71"])
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        let queue = QueueState(depth: 1, revision: 2, ids: ["q1"], clientMutationIds: ["m1"], fileCounts: [1])
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            answer.thread.evener.queue = queue
            answer.thread.evener.pendingMutations = [PendingMutation(clientMutationId: "m1", method: "turn/queue", input: [file])]
            return answer
        }
        let frame = ThreadNotification.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: queue))
        stores.receive(.notification(frame))
        await eventually { !handle.store.isReading }
        let model = try #require(handle.store.model)
        let rows = PendingRows(queue: model.queue, statusType: model.status.type, pending: [], projected: model.pendingMutations)
        #expect(rows.shown.first?.attachmentItems == [file])
        stores.receive(.notification(frame))
        await eventually { !handle.store.isReading }
        #expect(wire.calls(to: historyRead.name).count == 2)
    }

    /// The pushed set of waiting inputs comes ahead of the queue's own frame
    /// and names a photo without its bytes. Only a read brings those.
    @Test func aQueuedPhotoNamedWithoutItsBytesIsReadOnce() async throws {
        let linked = InputItem(type: "image", url: "https://images.example/linked.png", mediaType: "image/png")
        let named = InputItem(type: "image", mediaType: "image/png", metadata: ["marker": "1"])
        var whole = named
        whole.data = Data([1, 2, 3])
        func waiting(_ photo: InputItem) -> [PendingMutation] {
            [("linked", linked), ("photo", photo)].map { id, image in
                PendingMutation(clientMutationId: id, method: "turn/queue", input: [image], queueEntryIds: ["entry-\(id)"])
            }
        }
        func queue(_ ids: [String], revision: UInt) -> QueueState {
            QueueState(
                depth: ids.count, revision: revision, ids: ids.map { "entry-\($0)" }, clientMutationIds: ids,
                imageCounts: ids.map { _ in 1 })
        }
        func push(_ notification: ThreadNotification) { stores.receive(.notification(notification)) }
        func pushWaiting() {
            push(
                .pendingMutationsChanged(
                    PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref, pendingMutations: waiting(named))))
        }
        func pushQueue(_ ids: [String], revision: UInt) {
            push(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: queue(ids, revision: revision))))
        }
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            answer.thread.evener.queue = queue(["linked", "photo"], revision: 3)
            answer.thread.evener.pendingMutations = waiting(whole)
            return answer
        }
        pushWaiting()
        pushQueue(["linked"], revision: 2)
        #expect(!handle.store.isReading)

        pushQueue(["linked", "photo"], revision: 3)
        #expect(handle.store.isReading)
        await eventually { !handle.store.isReading }
        #expect(handle.store.model?.pendingMutations == waiting(whole))

        pushWaiting()
        pushQueue(["photo"], revision: 4)
        #expect(!handle.store.isReading)
        #expect(wire.calls(to: historyRead.name).count == 2)
    }

    @Test func aQueuePushReadsAnAttachmentCountPastTheWireBoundAsUnknown() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        let queue = QueueState(depth: 2, revision: 2, ids: ["q1", "q2"], imageCounts: [.max, .min], fileCounts: [.max, 1])
        stores.receive(.notification(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: queue))))
        // The second entry's one file still has no name, so its owning read is issued.
        #expect(handle.store.isReading)
        await eventually { !handle.store.isReading }
        #expect(wire.calls(to: historyRead.name).count == 2)
    }

    @Test func aSlimReconnectRetainsProvenReportDestinationsOnlyForTheSameSession() async throws {
        let owner = "local:parent"
        let notice = try notificationWire().item("delegate-reported")
        guard case .notification(let report) = parseSteeringNotifications(notice.text).first else {
            Issue.record("Missing recorded delegate report")
            return
        }
        let id = try #require(report.delegateId)
        let child = "local:child"
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.thread.evener.ref = owner
            answer.thread.evener.diagnostics = EvenerDiagnostics(delegates: [
                EvenerDelegateInfo(delegateId: id, logicalOwnerSessionId: K.threadId, childRef: child, terminal: true)
            ])
            return answer
        }
        let handle = stores.open(owner)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        #expect(handle.store.model?.agentResolver.inlineAgent(for: report)?.ref == child)
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], requestGeneration: request.requestGeneration)
            answer.thread.evener.ref = owner
            answer.thread.evener.diagnostics = EvenerDiagnostics()
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            return answer
        }
        stores.receive(.connected(generation: 2))
        await eventually { self.wire.calls(to: self.historyRead.name).count >= 2 && !handle.store.isReading }
        #expect(handle.store.model?.delegates.isEmpty == true)
        #expect(handle.store.model?.agentResolver.inlineAgent(for: report)?.ref == child)

        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = K.read([], incarnation: "replacement", requestGeneration: request.requestGeneration)
            answer.thread.evener.ref = owner
            answer.thread.evener.instanceId = "new-instance"
            answer.replacedHeldHistory = true
            return answer
        }
        stores.receive(.connected(generation: 3))
        await eventually { handle.store.model?.instanceId == "new-instance" && !handle.store.isReading }
        #expect(handle.store.model?.agentResolver.inlineAgent(for: report)?.ref == nil)
    }

    @Test func aReconnectProvesTheLiveCutWithoutRedeliveringStreamedItems() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        let item = K.item("t1", 1)
        stores.receive(.notification(K.updated([item], length: 101)))
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            #expect(request.heldSnapshot == SnapshotIdentity(incarnation: "inc_a", length: 101))
            var answer = K.read([], length: 101, requestGeneration: request.requestGeneration)
            answer.deltaOnly = true
            answer.changes = HistoryChanges()
            return answer
        }
        stores.receive(.connected(generation: 2))
        await eventually { self.wire.calls(to: self.historyRead.name).count >= 2 && !handle.store.isReading }
        #expect(handle.store.model?.turns.first?.items.map(\.text) == [K.item("t1", 0).text, item.text])
        #expect(handle.store.model?.history?.readLength == nil)
    }

    /// An answer that cannot tell what waits empties nothing, also when it
    /// resumes the held history after a reconnect. One that can tell decides.
    @Test func aWaitingMessageOutlivesAReconnectThatCannotTellWhatWaits() async throws {
        var waiting: (inout EvenerThread) -> Void = {
            $0.queue = QueueState(depth: 1, revision: 4, ids: ["queue_1"], clientMutationIds: ["later"], texts: ["later"])
            $0.pendingMutations = [
                PendingMutation(
                    clientMutationId: "later", method: "turn/queue", input: [InputItem(type: "text", text: "later")],
                    executionState: "accepted", queueEntryIds: ["queue_1"])
            ]
        }
        var resumed: [Bool] = []
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            let resumes = request.heldSnapshot != nil
            resumed.append(resumes)
            var answer = K.read(
                resumes ? [] : [K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: request.requestGeneration)
            answer.deltaOnly = resumes
            answer.changes = resumes ? HistoryChanges() : nil
            waiting(&answer.thread.evener)
            return answer
        }
        let handle = stores.open(K.ref)
        defer { handle.release() }
        func settle(reads count: Int) async {
            await eventually { self.wire.calls(to: self.historyRead.name).count == count && !handle.store.isReading }
        }
        func shown() -> [[String]?] {
            [handle.store.model?.queue?.clientMutationIds, handle.store.model?.pendingMutations.map(\.clientMutationId)]
        }
        await settle(reads: 1)
        #expect(shown() == [["later"], ["later"]])

        waiting = { $0.waitingInputUnknown = true }
        handle.store.requestRead()
        await settle(reads: 2)
        #expect(shown() == [["later"], ["later"]])
        stores.receive(.connected(generation: 2))
        await settle(reads: 3)
        #expect(resumed == [false, true, true])
        #expect(shown() == [["later"], ["later"]])

        waiting = { $0.queue = QueueState(revision: 5) }
        stores.receive(.connected(generation: 3))
        await settle(reads: 4)
        #expect(shown() == [[], []])
    }

    @Test func refusingAnOutlineBodyFetchReadsTheFullChange() async throws {
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model != nil && !handle.store.isReading }
        let changed = K.item("t1", 1)
        let fetch = WireMethod<ThreadHistoryItemsFetchParams, ThreadHistoryItemsFetchResponse>.evenerThreadHistoryItemsFetch
        wire.fail(fetch, with: try hubError(.outlineUnsupported))
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            if request.heldSnapshot != nil {
                var omitted = changed
                omitted.bodyOmitted = true
                omitted.text = ""
                var answer = K.read([], length: 101, requestGeneration: request.requestGeneration)
                answer.deltaOnly = true
                answer.changes = HistoryChanges(items: [omitted])
                return answer
            }
            return K.read([K.turn("t1", 2, [K.item("t1", 0), changed])],
                          length: 101, requestGeneration: request.requestGeneration)
        }
        handle.store.requestRead()
        await eventually { !handle.store.isReading }
        #expect(wire.calls(to: fetch.name).count == 1)
        #expect(handle.store.model?.turns.first?.items.map(\.text) == [K.item("t1", 0).text, changed.text])
        #expect(handle.store.readFailure == nil)
        handle.store.requestRead()
        await eventually { !handle.store.isReading }
        #expect(wire.calls(to: fetch.name).count == 1)
    }

    @Test func aRejectedCursorGetsANewFrontierEvenWhenTheTranscriptHasNoChanges() async throws {
        let latest = K.turn("t5", 6, [K.item("t5", 5)])
        wire.respond(to: historyRead) { call in
            guard let request = try? call.decoded(ThreadReadParams.self) else { return nil }
            if request.heldSnapshot != nil {
                var answer = K.read([], requestGeneration: request.requestGeneration)
                answer.deltaOnly = true
                answer.changes = HistoryChanges()
                return answer
            }
            return K.read([latest], requestGeneration: request.requestGeneration,
                          olderCursor: request.requestGeneration == 1 ? "expired" : "current")
        }
        let handle = stores.open(K.ref)
        defer { handle.release() }
        await eventually { handle.store.model?.olderCursor == "expired" && !handle.store.isReading }
        wire.fail(turnsList, with: try hubError(.transcriptItemCursorStale))
        let leave = handle.store.olderPages.activate("reader")
        defer { leave() }
        try await handle.store.olderPages.request().value
        await eventually { !handle.store.isReading }
        let cursor = try #require(handle.store.model?.olderCursor)
        try #require(cursor == "current")

        wire.respond(to: turnsList) { call in
            guard let request = try? call.decoded(ThreadTurnsListParams.self) else { return nil }
            #expect(request.cursor == cursor)
            return K.page([K.turn("t1", 2, [K.item("t1", 1)])])
        }
        try await handle.store.olderPages.retryNow().value
        #expect(handle.store.model?.turns.map(\.id) == ["t1", "t5"])
    }
}
