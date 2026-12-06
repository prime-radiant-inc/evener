import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@Suite struct ItemModelFixtureTests {
    @Test func everyRecordedItemKeepsItsIdentityKindAndContent() throws {
        let recordings = try RecordedThread.all()
        #expect(recordings.map(\.name) == ["basic-turn", "queue-and-status", "streaming-with-reset", "tool-and-jobs"])
        for recording in recordings {
            let route = ItemImage.sessionRoute(forSessionId: recording.hydrate.thread.sessionId)
            for wire in try recording.wireItems() {
                let model = ItemModel(wire: wire, imageSessionRoute: route)
                #expect(model.id == wire.id)
                #expect(model.turnId == wire.turnId)
                #expect(model.type == wire.type)
                #expect(model.text == wire.text)
                #expect(model.textProvided == !wire.text.isEmpty)
                #expect(model.transcriptKey == (wire.transcriptKey.isEmpty ? nil : wire.transcriptKey))
                #expect(model.position == wire.position)
                #expect(model.status == (wire.status.isEmpty ? nil : wire.status))
                #expect(model.callId == (wire.callId.isEmpty ? nil : wire.callId))
                #expect(model.output == (wire.output.isEmpty ? nil : wire.output))
                #expect(model.version == (wire.version == 0 ? nil : wire.version))
                #expect(model.roundId == (wire.roundId.isEmpty ? nil : wire.roundId))
                #expect(model.pendingText == nil)
            }
        }
    }

    @Test func aRecordedTurnKeepsItsItemsInOrder() throws {
        let hydrate = try RecordedThread.named("basic-turn").hydrate
        let turn = try #require(hydrate.thread.turns.first)
        let model = TurnModel(wire: turn)
        #expect(model.id == "turn_1000")
        #expect(model.status == "completed")
        #expect(model.items.map(\.type) == ["userMessage", "agentMessage"])
        #expect(model.items.map(\.position?.entry) == [1, 2])
        #expect(model.version == 2)
        #expect(model.durationMs == 11000)
        #expect(model.startedAt == Date(timeIntervalSince1970: 1))
        #expect(model.completedAt == Date(timeIntervalSince1970: 12))
        #expect(model.items[0].text == "What files handle auth?")
    }

    @Test func aStreamOpensWithoutTextAndIsNotRecordedHistory() throws {
        let items = try RecordedThread.named("streaming-with-reset").wireItems().map { ItemModel(wire: $0) }
        let stream = try #require(items.first { $0.id == "stream:r1/0:reasoning" })
        #expect(stream.type == "reasoning")
        #expect(stream.text.isEmpty)
        #expect(!stream.textProvided)
        #expect(stream.reasoningSummaries == nil)
        #expect(stream.version == nil)
        #expect(stream.roundId == "r1")
        #expect(stream.status == "inProgress")

        let resumed = try #require(items.first { $0.id == "stream:r1/1:agentMessage" })
        #expect(resumed.textProvided)
        #expect(resumed.text == "After double-checking, ")
    }

    @Test func recordedReasoningSeedsOneSummaryChunk() throws {
        let items = try RecordedThread.named("streaming-with-reset").wireItems().map { ItemModel(wire: $0) }
        let reasoning = try #require(items.first { $0.type == "reasoning" && $0.version != nil })
        #expect(reasoning.reasoningSummaries == [[reasoning.text]])
        #expect(reasoning.text.contains("\n\n"))
        #expect(reasoning.startedAt == Date(timeIntervalSince1970: 2))
        #expect(reasoning.completedAt == Date(timeIntervalSince1970: 2.5))

        let answer = try #require(items.last { $0.type == "agentMessage" })
        #expect(answer.reasoningSummaries == nil)
    }

    @Test func aToolCallCarriesItsCallArgumentsIntentAndCompletion() throws {
        let items = try RecordedThread.named("tool-and-jobs").wireItems().map { ItemModel(wire: $0) }
        let recorded = items.filter { $0.transcriptKey == "apptranscript-item-v2:turn_3001:0:0" }
        #expect(recorded.count == 2)
        let running = try #require(recorded.first)
        let done = try #require(recorded.last)
        #expect(running.type == "commandExecution")
        #expect(running.toolName == "run_tests")
        #expect(running.callId == "call_3001")
        #expect(running.argumentsJSON == #"{"cmd":"go test ./..."}"#)
        #expect(running.description == "Run tests")
        #expect(running.status == "inProgress")
        #expect(running.completedAtEntry == nil)
        #expect(running.output == nil)
        #expect(done.status == "completed")
        #expect(done.completedAtEntry == 3)
        #expect(done.version == 3)
        #expect(done.output?.hasSuffix("PASS\n") == true)

        let overlayTool = try #require(items.first { $0.id.hasPrefix("tool:") })
        #expect(overlayTool.callId == "call_3001")
        #expect(overlayTool.output == nil)

        let steer = try #require(items.first { $0.type == "steering" })
        #expect(steer.source == "user")
    }

    @Test func goRecordedThreadsConvert() throws {
        let reasoning = try recordedGoThread("reasoning").turns.flatMap(\.items).map { ItemModel(wire: $0) }
        #expect(reasoning.map(\.type) == ["userMessage", "reasoning", "agentMessage"])
        #expect(reasoning[1].reasoningSummaries == [[reasoning[1].text]])
        #expect(!reasoning[1].text.isEmpty)

        let tools = try recordedGoThread("tool-groups").turns.flatMap(\.items).map { ItemModel(wire: $0) }
        let shellCall = try #require(tools.first { $0.id == "item_shell_start" })
        let shellResult = try #require(tools.first { $0.id == "item_shell_result" })
        #expect(shellCall.callId == shellResult.callId)
        #expect(shellCall.argumentsJSON != nil)
        #expect(shellCall.output == nil)
        #expect(shellResult.output == "alpha\nbeta\n")
        let missing = try #require(tools.first { $0.id == "item_missing_file" })
        #expect(missing.toolName == "read_file")
        #expect(missing.error != nil)
        #expect(missing.output == nil)
        #expect(missing.status == "completed")
        #expect(missing.prevalOnly == nil)

        let attachments = try recordedGoThread("attachments-websearch")
        let items = attachments.turns.flatMap(\.items).map {
            ItemModel(wire: $0, imageSessionRoute: ItemImage.sessionRoute(forSessionId: imageSessionId(of: attachments)))
        }
        let user = try #require(items.first { $0.type == "userMessage" })
        #expect(user.images == [ItemImage(src: "report.pdf", name: "report.pdf"), ItemImage(src: "")])
        let search = try #require(items.first { $0.toolName == "web_search" })
        #expect(search.argumentsJSON?.contains("go context cancellation") == true)
        #expect(search.output?.isEmpty == false)
    }
}

@Suite struct ItemModelFieldTests {
    @Test func absentWireFieldsAreNil() {
        let model = ItemModel(wire: ThreadItem(type: "agentMessage", id: "i1"))
        #expect(model.turnId == "")
        #expect(!model.textProvided)
        for field: Any? in [
            model.toolName, model.callId, model.argumentsJSON, model.description, model.eventKind, model.raw,
            model.output, model.error, model.prevalOnly, model.exitCode, model.images, model.outputImages,
            model.files, model.status, model.source, model.steeringKind, model.startedAt, model.completedAt,
            model.authorship, model.transcriptKey, model.position, model.transcriptEntryIndex,
            model.clientMutationId, model.conversationInputIds, model.answerToTurnIds, model.resolvedAskCalls,
            model.resolvedAskLegacyCount, model.actor, model.version, model.roundId, model.completedAtEntry,
            model.ephemeralFlush, model.reasoningSummaries,
        ] {
            #expect(field == nil)
        }
    }

    @Test func carriesEveryFieldTheWireSends() throws {
        let json = #"""
        {"type":"commandExecution","id":"i2","turnId":"turn_4","transcriptKey":"k2","position":{"entry":3,"item":1,"sub":2},
         "transcriptEntryIndex":7,"text":"t","toolName":"shell","callId":"c1","argumentsJson":"{}","description":"why",
         "output":"o","error":"e","prevalOnly":true,"exitCode":0,"status":"completed","source":"user","steeringKind":"sk",
         "eventKind":"hook_completed","raw":{"n":1},"clientMutationId":"m1","conversationInputIds":["in1"],
         "observation":{"answerToTurnIds":["turn_2"],"resolvedAskCalls":[{"turnId":"turn_2","callId":"c0"}],"resolvedAskLegacyCount":2},
         "actor":{"kind":"human"},"version":9,"roundId":"r3","completedAtEntry":8,"ephemeralFlush":true,
         "files":[{"name":"a.txt","mediaType":"text/plain","size":3,"path":"/up/a.txt","marker":1}],
         "startedAt":1500,"completedAt":2500}
        """#
        let model = ItemModel(wire: try JSONDecoder().decode(ThreadItem.self, from: Data(json.utf8)))
        #expect(model.turnId == "turn_4")
        #expect(model.transcriptKey == "k2")
        #expect(model.position == ThreadItemPosition(entry: 3, item: 1, sub: 2))
        #expect(model.transcriptEntryIndex == 7)
        #expect(model.toolName == "shell")
        #expect(model.argumentsJSON == "{}")
        #expect(model.description == "why")
        #expect(model.error == "e")
        #expect(model.prevalOnly == true)
        #expect(model.exitCode == 0)
        #expect(model.source == "user")
        #expect(model.steeringKind == "sk")
        #expect(model.eventKind == .hookCompleted)
        #expect(model.raw == ["n": 1])
        #expect(model.clientMutationId == "m1")
        #expect(model.conversationInputIds == ["in1"])
        #expect(model.answerToTurnIds == ["turn_2"])
        #expect(model.resolvedAskCalls == [PendingAskCall(turnId: "turn_2", callId: "c0")])
        #expect(model.resolvedAskLegacyCount == 2)
        #expect(model.actor != nil)
        #expect(model.version == 9)
        #expect(model.roundId == "r3")
        #expect(model.completedAtEntry == 8)
        #expect(model.ephemeralFlush == true)
        #expect(model.files?.map(\.name) == ["a.txt"])
        #expect(model.files?.first?.marker == 1)
        #expect(model.startedAt == Date(timeIntervalSince1970: 1.5))
        #expect(model.completedAt == Date(timeIntervalSince1970: 2.5))
        #expect(model.reasoningSummaries == nil)
    }

    @Test func zeroAndNegativeStampsAreAbsent() {
        #expect(wireInstant(milliseconds: 0) == nil)
        #expect(wireInstant(milliseconds: -5) == nil)
        #expect(wireInstant(milliseconds: nil) == nil)
        #expect(wireInstant(seconds: 0) == nil)
        #expect(wireInstant(seconds: 1_700_000_000) == Date(timeIntervalSince1970: 1_700_000_000))
    }

    @Test func positionsOrderByEntryThenItemThenSub() {
        let a = ThreadItemPosition(entry: 1, item: 2, sub: 0)
        let b = ThreadItemPosition(entry: 1, item: 2, sub: 1)
        let c = ThreadItemPosition(entry: 2, item: 0, sub: 0)
        #expect(comparePositions(a, b) == .orderedAscending)
        #expect(comparePositions(c, b) == .orderedDescending)
        #expect(comparePositions(a, a) == .orderedSame)
        #expect(comparePositions(a, nil) == .orderedAscending)
        #expect(comparePositions(nil, a) == .orderedDescending)
        #expect(comparePositions(nil, nil) == .orderedSame)
    }
}

@Suite struct AuthorshipTests {
    private func normalized(_ author: TranscriptAuthor, inherited: Bool = false) -> TranscriptAuthorship? {
        normalizedAuthorship(TranscriptAuthorship(author: author, inherited: inherited))
    }

    private let neutral = TranscriptAuthor(kind: .unknown)

    @Test func noAuthorshipStaysAbsent() {
        #expect(normalizedAuthorship(nil) == nil)
    }

    @Test func plainKindsCarryNoIdentity() {
        for kind: TranscriptAuthorKind in [.human, .system, .unknown] {
            #expect(normalized(TranscriptAuthor(kind: kind), inherited: true)
                == TranscriptAuthorship(author: TranscriptAuthor(kind: kind), inherited: true))
            #expect(normalized(TranscriptAuthor(kind: kind, sessionRef: "local:a"))?.author == neutral)
            #expect(normalized(TranscriptAuthor(kind: kind, delegateName: "x"))?.author == neutral)
        }
    }

    @Test func anAgentNeedsAValidSessionRef() {
        let valid = TranscriptAuthor(kind: .agent, sessionRef: "local:abc")
        #expect(normalized(valid)?.author == valid)
        for ref in ["", "local", ":abc", "local:", "lo cal:abc", "local:a..b", "local:a:b"] {
            #expect(normalized(TranscriptAuthor(kind: .agent, sessionRef: ref))?.author == neutral, "\(ref)")
        }
        #expect(normalized(TranscriptAuthor(kind: TranscriptAuthorKind(rawValue: "robot"), sessionRef: "local:abc"))?
            .author == neutral)
    }

    @Test func aDelegateNeedsBothOwnerAndWellFormedID() {
        let delegate = TranscriptAuthor(
            kind: .agent, sessionRef: "local:child", ownerRef: "local:parent", delegateId: "dlg_a.1~x-y",
            delegateName: "Reviewer")
        #expect(normalized(delegate)?.author == delegate)
        var noOwner = delegate
        noOwner.ownerRef = ""
        #expect(normalized(noOwner)?.author == neutral)
        var noID = delegate
        noID.delegateId = ""
        #expect(normalized(noID)?.author == neutral)
        for id in ["dlg_", "agent_1", "dlg_a..b", "dlg_a/b"] {
            var bad = delegate
            bad.delegateId = id
            #expect(normalized(bad)?.author == neutral, "\(id)")
        }
        var badOwner = delegate
        badOwner.ownerRef = "parent"
        #expect(normalized(badOwner)?.author == neutral)
        let namedWithoutDelegate = TranscriptAuthor(kind: .agent, sessionRef: "local:child", delegateName: "x")
        #expect(normalized(namedWithoutDelegate)?.author == neutral)
    }

    @Test func aLongDelegateNameIsBoundedTo200CodePoints() throws {
        var delegate = TranscriptAuthor(
            kind: .agent, sessionRef: "local:c", ownerRef: "local:p", delegateId: "dlg_1",
            delegateName: String(repeating: "é", count: 300))
        let bounded = try #require(normalized(delegate)?.author.delegateName)
        #expect(bounded.unicodeScalars.count == 200)
        #expect(bounded.hasSuffix("…"))
        delegate.delegateName = String(repeating: "n", count: 200)
        #expect(normalized(delegate)?.author.delegateName == delegate.delegateName)
    }
}
