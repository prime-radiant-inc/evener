import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/askAnswers.test.ts (golden: the
// reply is protocol the daemon parses, so it is compared byte for byte),
// askUserCorpus.test.ts, deriveAskQuestions.test.ts, reconcileBatches.test.ts
// and mobile-native/src/questionAnswers.test.ts.

private func answer(_ resolution: AskResolution?, note: String = "") -> AskAnswer {
    AskAnswer(resolution: resolution, note: note)
}

private func compose(_ items: [(String?, AskAnswer, String?)]) -> String {
    AskQuestions.composeAnswers(items.map { (header: $0.0, answer: $0.1, ifUnanswered: $0.2) })
}

struct AskAnswerGoldenTests {
    @Test func quoteGoStringEscapesAsGoDoes() {
        #expect(AskQuestions.quoteGoString("hello") == #""hello""#)
        #expect(AskQuestions.quoteGoString(#"a\b"c"#) == #""a\\b\"c""#)
        #expect(AskQuestions.quoteGoString("a\nb\tc\rd") == #""a\nb\tc\rd""#)
        #expect(AskQuestions.quoteGoString("a\u{01}b\u{1f}c") == #""a\x01b\x1fc""#)
        #expect(AskQuestions.quoteGoString("") == #""""#)
    }

    @Test func aClosingBracketCarryingACombiningMarkStillJSONEncodesTheHeader() {
        // The reference tests the header code point by code point, so a "]"
        // that a combining mark joins into one grapheme still counts.
        #expect(compose([("a]\u{301}b", answer(.skip), nil)]) == "[answers]\n1. [\"a]\u{301}b\"] → skipped (no answer)")
    }

    @Test func aNoteOrLeaningIsBlankExactlyWhenJavaScriptTrimEmptiesIt() {
        // String.prototype.trim removes U+FEFF and keeps U+0085.
        #expect(compose([("H", answer(.skip, note: "\u{FEFF}"), nil)]) == "[answers]\n1. [H] → skipped (no answer)")
        #expect(compose([("H", answer(.skip, note: "\u{85}"), nil)]) == "[answers]\n1. [H] → skipped (no answer) — note: \"\u{85}\"")
        #expect(compose([("H", answer(.decide(leaning: "\u{FEFF}")), nil)]) == "[answers]\n1. [H] → you decide")
        #expect(compose([("H", answer(.decide(leaning: "\u{85}")), nil)]) == "[answers]\n1. [H] → you decide — leaning: \"\u{85}\"")
    }

    @Test func eachResolutionKindComposesExactly() {
        #expect(compose([("Deploy?", answer(.option(labels: ["Yes"])), nil)]) == "[answers]\n1. [Deploy?] → \"Yes\"")
        #expect(compose([("Deploy?", answer(.option(labels: ["Yes", "with, a comma"])), nil)]) == "[answers]\n1. [Deploy?] → \"Yes\", \"with, a comma\"")
        #expect(compose([("Deploy?", answer(.free(text: "ship it Friday")), nil)]) == "[answers]\n1. [Deploy?] → free text: \"ship it Friday\"")
        #expect(compose([("Deploy?", answer(.decide(leaning: "")), nil)]) == "[answers]\n1. [Deploy?] → you decide")
        #expect(compose([("Deploy?", answer(.decide(leaning: "probably yes")), nil)]) == "[answers]\n1. [Deploy?] → you decide — leaning: \"probably yes\"")
        #expect(compose([("Deploy?", answer(.decide(leaning: "   ")), nil)]) == "[answers]\n1. [Deploy?] → you decide")
        #expect(compose([("Deploy?", answer(.fallback), "assume yes")]) == "[answers]\n1. [Deploy?] → do your stated fallback (\"assume yes\")")
        #expect(compose([("Deploy?", answer(.skip), nil)]) == "[answers]\n1. [Deploy?] → skipped (no answer)")
        #expect(compose([("Deploy?", answer(nil), nil)]) == compose([("Deploy?", answer(.skip), nil)]))
        #expect(compose([("Deploy?", answer(.option(labels: [])), nil)]) == "[answers]\n1. [Deploy?] → skipped (no answer)")
    }

    @Test func anUnsafeHeaderIsJSONEncoded() {
        let composed = compose([("A]B\n<C&\u{2028}", answer(nil), nil)])
        let expected = "[answers]\n1. [\"A]B\\n<C&\\u2028\"] → skipped (no answer)"
        #expect(Array(composed.unicodeScalars.map(\.value)) == Array(expected.unicodeScalars.map(\.value)))
    }

    @Test func numbersGloballyWithNotesOnAnyResolution() {
        #expect(compose([("First", answer(.option(labels: ["A"])), nil), ("Second", answer(.skip), nil)])
            == "[answers]\n1. [First] → \"A\"\n2. [Second] → skipped (no answer)")
        #expect(compose([("Deploy?", answer(.option(labels: ["Yes"]), note: "please double check first"), nil)])
            == "[answers]\n1. [Deploy?] → \"Yes\" — note: \"please double check first\"")
        #expect(compose([("Deploy?", answer(.skip, note: "   "), nil)]) == "[answers]\n1. [Deploy?] → skipped (no answer)")
        #expect(compose([("Deploy?", answer(.skip, note: "will revisit"), nil)]) == "[answers]\n1. [Deploy?] → skipped (no answer) — note: \"will revisit\"")
        #expect(compose([]) == "[answers]")
        #expect(compose([(nil, answer(.skip), nil)]) == "[answers]\n1. [Question 1] → skipped (no answer)")
    }

    @Test func theRecordedReplyIsWhatTheClientsComposeForTheRecommendedOption() throws {
        struct Fixture: Decodable { let items: [ThreadItem] }
        let fixture = try JSONDecoder().decode(Fixture.self, from: RepositoryFiles.data("agent/testdata/toolwire/calls.json"))
        let call = try #require(fixture.items.first { $0.callId == "call_ask_user" && $0.status == "completed" })
        let question = try #require(askUserQuestions(in: ItemModel(wire: call))?.first)
        let recommended = question.options.filter(\.recommended).map(\.label)
        let reply = try #require(fixture.items.first { $0.type == ThreadItemTypeValue.userMessage })
        #expect(reply.text == compose([(question.header, answer(.option(labels: recommended)), nil)]))
    }
}

// MARK: The live set

private func item(_ id: String, _ turnId: String, type: String = "agentMessage") -> ItemModel {
    var item = ItemModel(id: id, turnId: turnId, type: type, text: "x")
    item.status = AskUserValue.completedStatus
    return item
}

private func askArgs(_ questions: [JSONValue]) -> String {
    String(decoding: try! JSONEncoder().encode(JSONValue.object(["questions": .array(questions)])), as: UTF8.self)
}

private let oneQuestion: JSONValue = ["header": "H1", "question": "Q1?", "options": [["label": "A", "detail": "d"]]]

private func askItem(_ id: String, _ turnId: String, callId: String?, arguments: String = askArgs([oneQuestion])) -> ItemModel {
    var ask = item(id, turnId, type: ThreadItemTypeValue.commandExecution)
    ask.toolName = AskUserValue.toolName
    ask.callId = callId
    ask.argumentsJSON = arguments
    return ask
}

private func userMessage(_ id: String, _ turnId: String, authorship: TranscriptAuthorship? = nil) -> ItemModel {
    var message = item(id, turnId, type: ThreadItemTypeValue.userMessage)
    message.authorship = authorship
    return message
}

private func steering(_ id: String, _ turnId: String, kind: String? = nil, source: String? = nil) -> ItemModel {
    var steer = item(id, turnId, type: ThreadItemTypeValue.steering)
    steer.steeringKind = kind
    steer.source = source
    return steer
}

private func thread(_ turns: [(String, [ItemModel])], askPending: Bool = true) -> ThreadModel {
    var model = ThreadModel(ref: "ref_a", threadId: "thr_a", lastFrameAt: Date(timeIntervalSince1970: 0))
    model.askPending = askPending
    model.turns = turns.map { TurnModel(id: $0.0, status: "completed", items: $0.1) }
    return model
}

func askID(_ callId: String, _ index: Int = 0, turn: String = "t1") -> AskQuestion.ID {
    AskQuestion.ID(call: PendingAskCall(turnId: turn, callId: callId), index: index)
}

struct LiveAskQuestionsTests {
    @Test func aThreadWithNoAskUserCallsHasNone() {
        #expect(AskQuestions.live(in: thread([("t1", [item("i1", "t1")])])).isEmpty)
    }

    @Test func anAckedCallsQuestionsAreKeyedByTurnCallAndIndex() {
        let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "call_1")])]))
        #expect(live.map(\.key) == [askID("call_1")])
        #expect(live.first?.header == "H1")
        #expect(live.first?.options == [AskOption(label: "A", detail: "d")])
    }

    @Test func aHookRewrittenQuestionOffersTheExecutedChoicesEverywhere() throws {
        var call = askItem("a", "t1", callId: "c")
        let option: JSONValue = ["label": "Stage", "recommended": true]
        let questions: [JSONValue] = [
            ["header": "Release", "question": "Where?", "options": [option, ["label": "Wait", "description": "Hold"]],
             "multi_select": true, "why": "Check first", "if_unanswered": "Wait"],
            ["question": "Notify?", "options": [["label": "Email", "description": "Owners"]]],
        ]
        call.raw = ["version": 1, "questions": .array(questions)]
        let model = thread([("t1", [call])])
        let live = AskQuestions.live(in: model)
        #expect(live.map(\.question) == ["Where?", "Notify?"])
        #expect(live.first?.options == [AskOption(label: "Stage", detail: "", recommended: true), AskOption(label: "Wait", detail: "Hold")])
        #expect(live.first?.multiSelect == true)
        #expect(live.first?.ifUnanswered == "Wait")
        #expect(live.first?.why == "Check first")
        let second = askID("c", 1)
        #expect(AskQuestions.reply(to: live, answers: [askID("c"): answer(.option(labels: ["Stage"])), second: answer(.skip)]) != nil)
        #expect(AskQuestions.reply(to: live, answers: [askID("c"): answer(.option(labels: ["A"])), second: answer(.skip)]) == nil)
        #expect(ToolSummary(call) == .askUser(headers: ["Release", nil]))
        #expect(RunSummary(steps: TranscriptRows.timeline(turns: model.turns)).parts.first?.questions == 2)
        guard case .questions(let recorded) = ToolEvidence(call) else {
            Issue.record("Missing recorded question")
            return
        }
        #expect(recorded.map(\.question) == live.map(\.question))
        #expect(recorded.map(\.options) == live.map(\.options))

        call.raw = ["version": 2, "questions": .array(questions)]
        #expect(AskQuestions.live(in: thread([("t1", [call])])).isEmpty)
        #expect(ToolSummary(call) == .askUser(headers: nil))
    }

    @Test func liveAndRecordedQuestionsReadTheSameOptionDescriptions() throws {
        let arguments = askArgs([["question": "Q", "options": [
            ["label": "A", "description": "current", "recommended": true],
            ["label": "B", "detail": "recorded"],
            ["label": "C", "description": "", "detail": "superseded"],
            ["label": "D", "description": false, "detail": "readable"],
            ["label": "E", "description": false],
        ]]])
        let live = try #require(AskQuestions.live(in: thread([("t", [askItem("a", "t", callId: "c", arguments: arguments)])])).first)
        let recorded = try #require(askUserQuestions(argumentsJSON: arguments)?.first)
        #expect(live.options.map(\.label) == ["A", "B", "C", "D"])
        #expect(live.options.map(\.detail) == ["current", "recorded", "", "readable"])
        #expect(live.options.first?.recommended == true)
        #expect(recorded.options.map(\.label) == live.options.map(\.label))
        #expect(recorded.options.map(\.detail) == live.options.map(\.detail))
        #expect(recorded.options.first?.recommended == true)
    }

    @Test func anUnackedOrErroredCallIsNotAnswerable() {
        var running = askItem("a1", "t1", callId: "call_1")
        running.status = "inProgress"
        #expect(AskQuestions.live(in: thread([("t1", [running])])).isEmpty)
        var denied = askItem("a2", "t1", callId: "call_2")
        denied.error = "denied"
        #expect(AskQuestions.live(in: thread([("t1", [denied])])).isEmpty)
    }

    @Test func flattensEveryQuestionAcrossCallsInOrder() {
        let two = askArgs([oneQuestion, ["question": "Q2?", "options": [["label": "B", "detail": "e"]]]])
        let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1", arguments: two), askItem("a2", "t1", callId: "c2")])]))
        #expect(live.map(\.key) == [askID("c1"), askID("c1", 1), askID("c2")])
        // An omitted header takes its position's stable fallback.
        #expect(live[1].header == "Question 2")
    }

    @Test func resolutionItemsCloseEverythingBeforeThem() {
        for resolver in [
            userMessage("r", "t1"),
            userMessage("r", "t1", authorship: TranscriptAuthorship(author: TranscriptAuthor(kind: .human))),
            userMessage("r", "t1", authorship: TranscriptAuthorship(author: TranscriptAuthor(kind: .unknown), inherited: true)),
            steering("r", "t1", kind: SteeringKind.interrupted.rawValue),
            steering("r", "t1", source: AskUserValue.userSource),
        ] {
            let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1"), resolver])]))
            #expect(live.isEmpty)
        }
    }

    @Test func agentInstructionsAndNonResolvingSteersLeaveTheAskLive() {
        let agent = TranscriptAuthor(kind: .agent, sessionRef: "local:parent")
        for instruction in [
            userMessage("u", "t2", authorship: TranscriptAuthorship(author: agent)),
            userMessage("u", "t2", authorship: TranscriptAuthorship(author: agent, inherited: true)),
            steering("s", "t2", source: "parent"),
            steering("s", "t2", kind: SteeringKind.interruptedSalvage.rawValue),
            steering("s", "t2", kind: SteeringKind.humanNote.rawValue, source: AskUserValue.userSource),
            steering("s", "t2", kind: SteeringKind.notification.rawValue),
        ] {
            let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1")]), ("t2", [instruction])]))
            #expect(live.map(\.key) == [askID("c1")])
        }
    }

    @Test func onlyCallsAfterTheLastResolutionAreLiveAcrossTurns() {
        let live = AskQuestions.live(in: thread([
            ("t1", [askItem("a1", "t1", callId: "c1"), userMessage("u1", "t1")]),
            ("t2", [askItem("a2", "t2", callId: "c2")]),
        ]))
        #expect(live.map(\.key) == [askID("c2", turn: "t2")])
    }

    @Test func askPendingFalseReturnsNothing() {
        #expect(AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1")])], askPending: false)).isEmpty)
    }

    @Test func unparseableArgumentsContributeNothingAndAMissingCallIdFallsBackToTheItemId() {
        #expect(AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1", arguments: "{not json")])])).isEmpty)
        #expect(AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: nil)])])).map(\.key) == [askID("a1")])
    }

    @Test func theShorthandFormContributesItsQuestion() {
        let shorthand: JSONValue = [
            "question": "Ship?", "header": "", "why": "", "if_unanswered": "wait", "multi_select": true,
            "options": [["label": "Yes", "detail": "now", "recommended": true]],
        ]
        let arguments = String(decoding: try! JSONEncoder().encode(shorthand), as: UTF8.self)
        let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1", arguments: arguments)])]))
        let question = live.first
        #expect(live.count == 1)
        #expect(question?.header == "Question 1")
        #expect(question?.why == nil)
        #expect(question?.ifUnanswered == "wait")
        #expect(question?.multiSelect == true)
        #expect(question?.options.first?.recommended == true)
    }

    @Test func malformedQuestionsAndOptionsAreDropped() {
        let arguments = askArgs([
            ["header": 3, "question": "bad header", "options": [["label": "A", "detail": "d"]]],
            ["question": "no options", "options": []],
            ["question": "Q", "options": [["label": "A"], ["label": "B", "detail": "d"]]],
        ])
        let live = AskQuestions.live(in: thread([("t1", [askItem("a1", "t1", callId: "c1", arguments: arguments)])]))
        #expect(live.map(\.key) == [askID("c1")])
        #expect(live.first?.question == "Q")
        #expect(live.first?.options.map(\.label) == ["B"])
    }
}

// MARK: Batches

private func question(_ key: AskQuestion.ID) -> AskQuestion {
    AskQuestion(key: key, header: "H", question: "?", options: [AskOption(label: "A", detail: "")])
}

struct AskBatchTests {
    private func reconcile(_ batches: [AskBatch], _ live: [AskQuestion.ID]) -> [AskBatch] {
        AskBatch.reconcile(batches, live: live.map(question)) { "b\(batches.count + 1)" }
    }

    @Test func newQuestionsJoinTheOpenBatchOrMintOne() {
        let first = reconcile([], [askID("c1")])
        #expect(first.map(\.id) == ["b1"])
        let joined = reconcile(first, [askID("c1"), askID("c2")])
        #expect(joined.map { $0.questions.map(\.key) } == [[askID("c1"), askID("c2")]])
    }

    @Test func aSendingBatchIsFrozenAndLateQuestionsStartTheirOwn() {
        var batches = reconcile([], [askID("c1")])
        batches[0].sending = true
        let next = reconcile(batches, [askID("c2")])
        #expect(next.map(\.id) == ["b1", "b2"])
        #expect(next.map { $0.questions.map(\.key) } == [[askID("c1")], [askID("c2")]])
        #expect(next[0].sending && !next[1].sending)
    }

    @Test func anOpenBatchDropsQuestionsNoLongerLiveAndDisappearsWhenEmpty() {
        let batches = reconcile([], [askID("c1"), askID("c1", 1)])
        #expect(reconcile(batches, [askID("c1", 1)]).map { $0.questions.map(\.key) } == [[askID("c1", 1)]])
        #expect(reconcile(batches, []).isEmpty)
    }
}

struct AskReplyTests {
    private let single = AskQuestion(key: askID("c"), header: "Deploy?", question: "?", options: [AskOption(label: "Yes", detail: ""), AskOption(label: "No", detail: "")])
    private let multi = AskQuestion(key: askID("c", 1), header: "Regions", question: "?", options: [AskOption(label: "eu", detail: ""), AskOption(label: "us", detail: "")], multiSelect: true, ifUnanswered: "all")

    @Test func aSingleQuestionMaySendUnanswered() {
        #expect(AskQuestions.reply(to: [single], answers: [:]) == "[answers]\n1. [Deploy?] → skipped (no answer)")
    }

    @Test func severalQuestionsNeedEveryAnswer() {
        #expect(AskQuestions.reply(to: [single, multi], answers: [askID("c"): answer(.option(labels: ["Yes"]))]) == nil)
        #expect(AskQuestions.reply(to: [single, multi], answers: [askID("c"): answer(.option(labels: ["Yes"])), askID("c", 1): answer(.fallback)])
            == "[answers]\n1. [Deploy?] → \"Yes\"\n2. [Regions] → do your stated fallback (\"all\")")
    }

    @Test func optionAnswersMustNameOfferedLabelsOnceAndOneUnlessMultiSelect() {
        #expect(AskQuestions.reply(to: [single], answers: [askID("c"): answer(.option(labels: ["Maybe"]))]) == nil)
        #expect(AskQuestions.reply(to: [single], answers: [askID("c"): answer(.option(labels: ["Yes", "No"]))]) == nil)
        #expect(AskQuestions.reply(to: [multi], answers: [askID("c", 1): answer(.option(labels: ["eu", "eu"]))]) == nil)
        #expect(AskQuestions.reply(to: [multi], answers: [askID("c", 1): answer(.option(labels: []))]) == nil)
        #expect(AskQuestions.reply(to: [multi], answers: [askID("c", 1): answer(.option(labels: ["eu", "us"]))]) != nil)
    }

    @Test func aFallbackNeedsAQuestionThatStatesOne() {
        #expect(AskQuestions.reply(to: [single], answers: [askID("c"): answer(.fallback)]) == nil)
    }

    @Test func seedingFillsOnlyUntouchedQuestionsWithTheirRecommendations() {
        let recommended = AskQuestion(key: askID("r"), header: "H", question: "?", options: [AskOption(label: "A", detail: "", recommended: true), AskOption(label: "B", detail: "")])
        let seeded = AskQuestions.seeded([askID("c"): answer(nil)], for: [single, recommended])
        #expect(seeded[askID("r")] == answer(.option(labels: ["A"])))
        #expect(seeded[askID("c")] == answer(nil))
    }
}
