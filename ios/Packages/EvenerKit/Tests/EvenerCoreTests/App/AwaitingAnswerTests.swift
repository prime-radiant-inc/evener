import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
private func waitingConversation(
    _ history: ThreadHistoryReadResponse, features: String = "{}"
) async throws -> (BoardHarness, HubScope) {
    let wire = try BoardHarness(results: [
        "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
    ], features: features)
    let storage = InMemoryPersistence()
    let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                       settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
    try await wire.connect()
    return (wire, hub)
}

@MainActor struct AwaitingAnswerTests {
    @Test func aFreeformWaitKeepsTheNormalComposerAndTracksLiveChanges() async throws {
        let ref = "local:reply"
        var read = Kit.read([], authoritative: true)
        read.thread.evener.ref = ref
        read.thread.status = ThreadStatus(type: "awaiting")
        read.thread.evener.awaitingAnswer = true
        let (wire, hub) = try await waitingConversation(read)
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        try await settled("the awaited turn has loaded") { scope.attention != nil }
        #expect(scope.attention == .awaitingAnswer)
        #expect(scope.questions.batches.isEmpty && scope.approvals.pending.isEmpty)
        try scope.composer.setText("Continue with the second option")
        #expect(scope.composer.actions.send.isAvailable)

        func status(_ value: String, awaiting: Bool? = nil) {
            wire.notify(.threadStatusChanged, ThreadStatusChangedParams(
                threadId: read.thread.id, ref: ref, status: ThreadStatus(type: value), awaitingAnswer: awaiting))
        }
        status("active")
        try await settled("a background turn is working") { scope.thread.model?.status.type == "active" && scope.attention == .nothing }
        status("awaiting")
        try await settled("the quiet turn returned to the same wait") { scope.attention == .awaitingAnswer }
        let submitted = try scope.composer.send()
        guard case .start(let message) = submitted.payload else { Issue.record("the reply must start a normal turn"); return }
        #expect(message.input.map(\.text) == ["Continue with the second option"])
        status("awaiting", awaiting: false)
        try await settled("a reply from another client cleared the wait") { scope.attention == .nothing }
    }
}

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct PendingQuestionBodyTests {
    @Test func openingAnOutlineFetchesOnlyTheUnansweredQuestionsMissingTheirRecordedContent() async throws {
        let ref = "local:pending"
        let turn = "t"
        func ask(_ index: UInt, _ questions: [String], description: String = "Proceed") -> ThreadItem {
            Kit.item(turn, index) {
                $0.type = "commandExecution"
                $0.toolName = "ask_user"
                $0.callId = "c\(index)"
                $0.status = "completed"
                let options: JSONValue = [["label": "Yes", "description": .string(description)], ["label": "No", "description": "Wait"]]
                let entries: [JSONValue] = questions.map { ["question": .string($0), "options": options] }
                $0.argumentsJson = String(decoding: try! JSONEncoder().encode(["questions": entries]), as: UTF8.self)
                $0.raw = ["version": 1, "questions": .array(entries)]
            }
        }
        var past = ask(0, [])
        past.bodyOmitted = true
        past.argumentsJson = ""
        past.raw = .null
        let reply = Kit.item(turn, 1) { $0.type = "userMessage" }
        var intact = ask(3, ["Three"])
        intact.bodyOmitted = true
        intact.argumentsJson = ""
        var body = ask(2, ["One", "Two"], description: String(repeating: "Detailed alternative. ", count: 800))
        body.argumentsJson = ask(2, ["Original"]).argumentsJson
        var outline = body
        outline.raw = .null
        outline.bodyOmitted = true
        let shell = Kit.item(turn, 4) { $0.type = "commandExecution"; $0.toolName = "shell"; $0.bodyOmitted = true }
        let instruction = Kit.item("next", 5) {
            $0.type = "userMessage"
            $0.authorship = TranscriptAuthorship(author: TranscriptAuthor(kind: .agent, sessionRef: "local:parent"))
        }
        var history = Kit.read([
            Kit.turn(turn, 8, [past, reply, outline, intact, shell]),
            Kit.turn("next", 9, [instruction]),
        ], authoritative: true)
        history.thread.evener.ref = ref
        history.thread.evener.askPending = true
        history.thread.status = ThreadStatus(type: "awaiting")
        let fetched = ThreadHistoryItemsFetchResponse(items: [body], snapshot: history.snapshot, bootGeneration: history.bootGeneration)
        let fetchMethod = "evener/thread/history/items/fetch"
        let (wire, hub) = try await waitingConversation(history, features: #"{"historyOutlineV1":true}"#)
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        try await settled("the question outline arrived") { scope.thread.model?.askPending == true }
        // The pending dock requests the executed questions.
        let request = try #require(await wire.next(fetchMethod))
        #expect(scope.questions.batches.isEmpty)
        #expect(scope.awaitsQuestionOrApproval)
        wire.reply(request, fetched)
        try await settled("all pending questions are available") { scope.questions.questions.count == 3 }
        #expect(scope.awaitsQuestionOrApproval)
        #expect(scope.questions.questions.map(\.key.call.callId) == ["c2", "c2", "c3"])
        #expect(scope.questions.questions.map(\.question) == ["One", "Two", "Three"])
        let frames = (wire.socket?.sentFrames ?? []).compactMap(SentFrame.init)
        let firstRead = try #require(frames.first { $0.method == "evener/thread/history/read" })
        #expect(try firstRead.params(as: ThreadReadParams.self).itemsView == "outline")
        let requests = try frames.filter { $0.method == fetchMethod }.map { try $0.params(as: ThreadHistoryItemsFetchParams.self).positions }
        let position = try #require(body.position)
        #expect(requests == [[position]])
    }
}
