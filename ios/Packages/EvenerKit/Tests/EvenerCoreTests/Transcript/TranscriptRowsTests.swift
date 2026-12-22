import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from mobile-native/src/projectedRows.test.ts: each item's row,
// clustering, turn failure rows, attachments and reply keys.

private func timeline(_ items: [ItemModel], status: String = "completed", error: TurnError? = nil,
    openAsks: Set<PendingAskCall> = []
) -> [TranscriptRow] {
    TranscriptRows.timeline(turns: [makeTurn(items, status: status, error: error)], openAskCalls: openAsks)
}

private func activity(_ row: TranscriptRow?) -> Activity? {
    if case .activity(let activity) = row?.content { return activity }
    return nil
}

private func notice(_ row: TranscriptRow?) -> Notice? {
    if case .notice(let notice) = row?.content { return notice }
    return nil
}

private func kindName(_ row: TranscriptRow) -> String {
    switch row.content {
    case .user: "user"
    case .note: "note"
    case .assistant: "assistant"
    case .activity(let activity): activity.members == nil ? "activity" : "cluster:\(activity.members?.count ?? 0)"
    case .notice: "notice"
    case .question: "question"
    case .failure: "failure"
    case .attachments: "attachments"
    case .run(let run): "run:\(run.steps.count)"
    case .time: "time"
    case .metrics: "metrics"
    }
}

@Suite struct TranscriptItemRowTests {
    @Test func aUserMessageCarriesItsEntryIndexAndActor() {
        let rows = timeline([
            makeItem("u", "userMessage", text: "hi") {
                $0.transcriptEntryIndex = 3
                $0.actor = SessionActor(kind: "human")
            }
        ])
        guard case .user(let message) = rows.first?.content else {
            Issue.record("not a user row")
            return
        }
        #expect(message.text == "hi")
        #expect(message.transcriptEntryIndex == 3)
        #expect(message.actor?.kind == "human")
        #expect(!message.steered)
    }

    @Test func aPersonsSteerIsTheirMessageAndANoteSteerIsANote() {
        let rows = timeline([
            makeItem("s", "steering", text: "Use the cache") { $0.source = "user" },
            makeItem("n", "steering", text: "human updated their whiteboard: Ship it") {
                $0.source = "user"
                $0.steeringKind = SteeringKind.humanNote.rawValue
            },
            makeItem("c", "steering", text: "human updated their whiteboard: (whiteboard cleared)") {
                $0.source = "user"
                $0.steeringKind = SteeringKind.humanNote.rawValue
            },
        ])
        guard case .user(let steered) = rows[0].content else {
            Issue.record("not a user row")
            return
        }
        #expect(steered.steered)
        #expect(steered.transcriptEntryIndex == nil)
        #expect(rows[1].content == .note(text: "Ship it"))
        #expect(rows[2].content == .note(text: ""))
    }

    @Test func anAgentMessageReadsAsItsPendingChunksAndStreamsWhileActive() {
        let streaming = timeline(
            [makeItem("a", "agentMessage", text: "Hello, world", status: "inProgress") {
                $0.pendingText = ["Hello", ", ", "world"]
            }],
            status: "inProgress")
        guard case .assistant(let message) = streaming.first?.content else {
            Issue.record("not an assistant row")
            return
        }
        #expect(message.markdown == "Hello, world")
        #expect(message.streaming)
        guard case .assistant(let settled) = timeline([makeItem("a", "agentMessage", text: "Done")]).first?.content else {
            Issue.record("not an assistant row")
            return
        }
        #expect(!settled.streaming)
    }

    @Test func thoughtsAreTraceRowsAndTheLiveOneHidesItsText() {
        let live = activity(
            timeline([makeItem("t", "reasoning", text: "secret", status: "inProgress")], status: "inProgress").first)
        #expect(live?.family == .reasoning)
        #expect(live?.state == .running)
        #expect(live?.thought == nil)

        let settled = activity(timeline([makeItem("t", "reasoning", text: "short") {
            $0.reasoningSummaries = [["a much longer joined", " summary"]]
        }]).first)
        #expect(settled?.state == .completed)
        #expect(settled?.thought == "a much longer joined summary")
    }

    @Test func onlyTheThoughtBeingWrittenIsMarkedStreaming() throws {
        func thought(followedBy later: [ItemModel]) -> Activity? {
            let turn = makeTurn(
                [makeItem("t", "reasoning", text: "Weighing.", status: "inProgress")] + later, status: "inProgress")
            return activity(TranscriptTimelineCache().timeline(turns: [turn], verbosity: .full).first)
        }
        #expect(thought(followedBy: [])?.isStreamingThought == true)
        let reply = makeItem("a", "agentMessage", text: "Done", status: "inProgress")
        #expect(thought(followedBy: [reply])?.isStreamingThought == false)
    }

    @Test func anOutlinedThoughtsPreviewIsNotItsOpenedBodyText() {
        let rows = timeline([makeItem("t", "reasoning") {
            $0.bodyOmitted = true
            $0.outlineMeta = .init(thoughtCharCount: 4_000, thoughtPreview: "So the budget goes in the dispatcher.")
        }])
        let thought = activity(rows.first)
        #expect(thought?.thought == "")
        #expect(thought?.item.outlineMeta?.thoughtPreview == "So the budget goes in the dispatcher.")
        #expect(rows.first?.searchText(isOpen: true) == "")
    }

    @Test(arguments: [("failed", "completed", true), ("inProgress", "interrupted", false)])
    func aRedactedOutlinedThoughtKeepsItsPreviewAndCount(
        itemStatus: String, turnStatus: String, failed: Bool
    ) {
        let rows = timeline(
            [makeItem("t", "reasoning", status: itemStatus) {
                $0.bodyOmitted = true
                $0.outlineMeta = .init(
                    thoughtCharCount: 4_000, thoughtPreview: "So the budget goes in the dispatcher.")
            }],
            status: turnStatus)
        guard case .failure(let failure) = rows.first?.content,
              case .thought(let text, let reportedFailed, let preview, let characterCount) = failure.kind else {
            Issue.record("expected a failed thought row")
            return
        }
        #expect(text == "")
        #expect(reportedFailed == failed)
        #expect(preview == "So the budget goes in the dispatcher.")
        #expect(characterCount == 4_000)
    }

    @Test func aThoughtsDurationFallsBackToWhatThisClientSaw() {
        let thought = activity(timeline([makeItem("t", "reasoning", text: "x") {
            $0.observedStartedAt = Date(timeIntervalSince1970: 10)
            $0.observedCompletedAt = Date(timeIntervalSince1970: 22)
        }]).first)
        #expect(thought?.duration == 12)
        let timed = activity(timeline([makeItem("t", "reasoning", text: "x") {
            $0.startedAt = Date(timeIntervalSince1970: 10)
            $0.completedAt = Date(timeIntervalSince1970: 13)
            $0.observedStartedAt = Date(timeIntervalSince1970: 0)
            $0.observedCompletedAt = Date(timeIntervalSince1970: 100)
        }]).first)
        #expect(timed?.duration == 3)
    }

    @Test func aRedactedThoughtIsAFailureRowCarryingItsTextBehindAFold() {
        let rows = timeline([makeItem("t", "reasoning", text: "cut short", status: "inProgress")], status: "interrupted")
        #expect(
            rows.first?.content
                == .failure(Failure(kind: .thought(text: "cut short", failed: false, preview: nil, characterCount: nil))))
        let failed = timeline([makeItem("t", "reasoning", text: "broke", status: "failed")])
        #expect(
            failed.first?.content
                == .failure(Failure(kind: .thought(text: "broke", failed: true, preview: nil, characterCount: nil))))
    }

    @Test func aToolCallIsAToolActivityWithItsSummaryAndState() {
        let rows = timeline([
            makeItem("ok", "commandExecution") {
                $0.toolName = "read_file"
                $0.argumentsJSON = #"{"file_path":"a.go"}"#
                $0.callId = "call_ok"
                $0.startedAt = Date(timeIntervalSince1970: 1)
                $0.completedAt = Date(timeIntervalSince1970: 3)
            }
        ])
        let tool = activity(rows.first)
        #expect(tool?.family == .tool)
        #expect(tool?.state == .completed)
        #expect(tool?.toolName == "read_file")
        #expect(tool?.summary == .readFile(path: "a.go", lines: nil))
        #expect(tool?.duration == 2)
        #expect(rows.first?.key == "step:call_ok")
    }

    @Test func failureIsTheErrorOrStatusAndAnExitAloneIsNot() {
        func state(_ configure: @escaping (inout ItemModel) -> Void) -> Activity.State? {
            activity(timeline([makeItem("x", "commandExecution") {
                $0.toolName = "shell"
                configure(&$0)
            }]).first)?.state
        }
        #expect(state { $0.error = "denied" } == .failed)
        #expect(state { $0.status = "failed" } == .failed)
        #expect(state { $0.exitCode = 1 } == .completed)
        let exitOnly = activity(timeline([makeItem("x", "commandExecution") {
            $0.toolName = "shell"
            $0.output = "boom\n[exit 3]"
        }]).first)
        #expect(exitOnly?.exitCode == 3)
    }

    @Test func blankToolNamesAndIntentsReadAsAbsent() {
        let blank = activity(timeline([makeItem("x", "commandExecution") {
            $0.toolName = "  "
            $0.description = " "
        }]).first)
        #expect(blank?.toolName == nil)
        #expect(blank?.intent == nil)
    }

    @Test func anOpenAskIsAQuestionRowAndAnAnsweredOneIsAnActivity() {
        let ask = makeItem("ask", "commandExecution") {
            $0.toolName = "ask_user"
            $0.callId = "call_ask"
        }
        #expect(timeline([ask], openAsks: [PendingAskCall(turnId: ask.turnId, callId: "call_ask")]).first?.content == .question(callId: "call_ask"))
        var earlier = ask
        earlier.id = "prior"
        earlier.turnId = "earlier"
        let rows = TranscriptRows.timeline(
            turns: [makeTurn([earlier], id: earlier.turnId), makeTurn([ask])],
            openAskCalls: [PendingAskCall(turnId: ask.turnId, callId: "call_ask")])
        #expect(activity(rows.first)?.toolName == "ask_user")
        #expect(rows.last?.content == .question(callId: "call_ask"))
        #expect(activity(timeline([ask]).first)?.toolName == "ask_user")
    }

    @Test func daemonSteersAreLabelledNoticesAndTasksAreLeftOut() throws {
        let wire = try systemEventWire()
        let hook = notice(timeline([try wire.item("steer-hook-context")]).first)
        #expect(hook?.origin == .steering)
        #expect(hook?.tone == .info)
        #expect(hook?.labelledSteeringKind == .hookContext)
        #expect(hook?.text == "Remember to run make lint before pushing.")
        #expect(timeline([try wire.item("steer-current-task")]).isEmpty)
        #expect(timeline([try wire.item("steer-task-list")]).isEmpty)
        let retired = notice(timeline([makeItem("s", "steering", text: "x") { $0.steeringKind = "agent-message" }]).first)
        #expect(retired?.labelledSteeringKind == nil)
        #expect(retired?.steeringKind == "agent-message")
    }

    @Test func aParentsMessageIsConversationAndKeepsItsTags() throws {
        let parent = notice(timeline([try systemEventWire().item("steer-from-parent")]).first)
        #expect(parent?.fromParent == true)
        #expect(parent?.notifications == nil)
        let tagged = notice(timeline([makeItem("p", "steering", text: #"<job-notification job_id="j" status="completed">x</job-notification>"#) {
            $0.source = "parent"
        }]).first)
        #expect(tagged?.notifications == nil)
        #expect(tagged?.text.hasPrefix("<job-notification") == true)
    }

    @Test func aNotificationSteerCarriesItsCards() throws {
        let item = try notificationWire().item("job-pair")
        let row = notice(timeline([item]).first)
        #expect(row?.notifications?.count == 2)
        #expect(row?.text == item.text)
    }

    @Test func systemEventsCarryTheirFamilyToneAndFacts() throws {
        let wire = try systemEventWire()
        let allowed = try wire.item("approval-allowed")
        let decision = notice(timeline([allowed]).first)
        #expect(decision?.family == .approval)
        #expect(decision?.decidedAt == allowed.startedAt)
        if case .approvalDecision(let facts) = decision?.event { #expect(facts.approved) } else {
            Issue.record("no decision facts")
        }

        let error = notice(timeline([makeItem("e", "systemMessage", text: "boom") { $0.eventKind = .error }]).first)
        #expect(error?.family == .warning)
        #expect(error?.tone == .warning)

        let hook = notice(timeline([makeItem("h", "systemMessage") {
            $0.eventKind = .hookCompleted
            $0.exitCode = 2
        }]).first)
        #expect(hook?.family == .lifecycle)
        #expect(hook?.exitCode == 2)

        let quiet = notice(timeline([makeItem("q", "systemMessage", text: "Ended quietly") { $0.eventKind = .quietYield }]).first)
        #expect(quiet?.family == .lifecycle)
        let unknown = notice(timeline([makeItem("u", "systemMessage", text: "?") {
            $0.eventKind = ThreadItemEventKind(rawValue: "from_the_future")
        }]).first)
        #expect(unknown?.family == .unknownSystem)
    }

    @Test func aDaemonWarningNoticeReadsAsAttentionWithItsHint() {
        let row = notice(timeline([makeItem("w", "systemMessage", text: "MCP down") {
            $0.eventKind = .warning
            $0.raw = ["warning": ["hint": "Restart it"]]
        }]).first)
        #expect(row?.tone == .attention)
        #expect(row?.family == .warning)
        #expect(row?.text == "MCP down")
        #expect(row?.hint == "Restart it")
    }

    @Test func aWarningItemIsAnAttentionFailureAndABlankOneIsNothing() {
        let rows = timeline([
            makeItem("w", "warning", text: "Disk low") { $0.warning = ItemWarning(title: "Storage", hint: "Free space") }
        ])
        guard case .failure(let failure) = rows.first?.content, case .warning(let facts) = failure.kind else {
            Issue.record("not a warning failure")
            return
        }
        #expect(facts.message == "Disk low")
        #expect(facts.title == "Storage")
        #expect(facts.hint == "Free space")
        #expect(timeline([makeItem("w", "warning", text: " ") { $0.warning = ItemWarning(title: "") }]).isEmpty)
    }

    @Test func anUnknownItemTypeIsANeutralActivity() {
        let unknown = activity(timeline([makeItem("f", "futureItem", text: "?")]).first)
        #expect(unknown?.family == .unknown)
        #expect(unknown?.state == .completed)
        #expect(unknown?.summary == nil)
    }

    @Test func onlyACompletedEditOrPatchHasAppliedChanges() {
        func step(_ toolName: String, _ arguments: String, status: String = "completed", error: String? = nil)
            -> Activity?
        {
            let item = makeItem("e", "commandExecution", status: status) {
                $0.toolName = toolName
                $0.argumentsJSON = arguments
                $0.error = error
            }
            return activity(timeline([item], status: status).first)
        }
        let edit = #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree"}]}"#
        let patch = #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+two\n*** End Patch\n"}"#

        #expect(step("edit_file", edit)?.appliedChanges == DiffStats(added: 2, removed: 1))
        #expect(step("apply_patch", patch)?.appliedChanges == DiffStats(added: 1, removed: 1))

        let failed = step("edit_file", edit, error: "The file changed before this edit.")
        #expect(failed?.state == .failed)
        #expect(failed?.appliedChanges == nil)
        #expect(step("apply_patch", patch, error: "The patch did not apply.")?.appliedChanges == nil)

        let running = step("edit_file", edit, status: "inProgress")
        #expect(running?.state == .running)
        #expect(running?.appliedChanges == nil)
        #expect(step("apply_patch", patch, status: "inProgress")?.appliedChanges == nil)
    }

    @Test func anEditThatReplacesEveryMatchHasNoAppliedChanges() {
        func edit(_ arguments: String) -> Activity? {
            let item = makeItem("e", "commandExecution", status: "completed") {
                $0.toolName = "edit_file"
                $0.argumentsJSON = arguments
            }
            return activity(timeline([item], status: "completed").first)
        }

        let everywhere = edit(#"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two","replace_all":true}]}"#)
        #expect(everywhere?.state == .completed)
        #expect(everywhere?.appliedChanges == nil)
        let batch = #"{"file_path":"a.txt","edits":[{"old_string":"a","new_string":"b"},"#
            + #"{"old_string":"c","new_string":"d","replace_all":true}]}"#
        #expect(edit(batch)?.appliedChanges == nil)
        #expect(edit(#"{"file_path":"a.txt","old_string":"one","new_string":"two","replace_all":true}"#)?.appliedChanges == nil)

        // The daemon's argument repair runs these as replacing every match:
        // a "true" string in any case or padding, and the replaceAll alias,
        // in an edits entry or at the top level.
        let repairedForms = [
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two","replace_all":"true"}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two","replace_all":" TRUE "}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two","replaceAll":true}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two","replaceAll":"true"}]}"#,
            #"{"file_path":"a.txt","old_string":"one","new_string":"two","replace_all":"true"}"#,
            #"{"file_path":"a.txt","old_string":"one","new_string":"two","replaceAll":true}"#,
        ]
        for arguments in repairedForms {
            let call = edit(arguments)
            #expect(call?.state == .completed, "\(arguments)")
            #expect(call?.appliedChanges == nil, "\(arguments)")
        }

        let exact = DiffStats(added: 2, removed: 1)
        let once = edit(#"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree","replace_all":false}]}"#)
        #expect(once?.appliedChanges == exact)
        let replacesOnce = [
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree"}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree","replace_all":"false"}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree","replaceAll":false}]}"#,
            #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree","replace_all":false,"replaceAll":true}]}"#,
            #"{"file_path":"a.txt","old_string":"one","new_string":"two\nthree","replaceAll":"false"}"#,
        ]
        for arguments in replacesOnce {
            #expect(edit(arguments)?.appliedChanges == exact, "\(arguments)")
        }
    }

    @Test func aPatchThatDeletesAFileWithoutItsLinesHasNoAppliedChanges() {
        func patch(_ text: String) -> Activity? {
            let arguments = String(decoding: try! JSONEncoder().encode(["patch": text]), as: UTF8.self)
            let item = makeItem("p", "commandExecution", status: "completed") {
                $0.toolName = "apply_patch"
                $0.argumentsJSON = arguments
            }
            return activity(timeline([item], status: "completed").first)
        }

        let deleteOnly = patch("*** Begin Patch\n*** Delete File: old.txt\n*** End Patch\n")
        #expect(deleteOnly?.state == .completed)
        #expect(deleteOnly?.appliedChanges == nil)
        let withAnUpdate = patch(
            "*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+two\n*** Delete File: old.txt\n*** End Patch\n")
        #expect(withAnUpdate?.appliedChanges == nil)

        let recordedDeletion = patch(
            "diff --git a/old.txt b/old.txt\ndeleted file mode 100644\n--- a/old.txt\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-one\n-two\n")
        #expect(recordedDeletion?.appliedChanges == DiffStats(added: 0, removed: 2))
    }

    @Test func aPatchWhoseArgumentsTheOutlineLeftOutHasNoAppliedChanges() {
        func patchStep(_ arguments: String?) -> Activity? {
            let item = makeItem("p", "commandExecution", status: "completed") {
                $0.toolName = "apply_patch"
                $0.argumentsJSON = arguments
                $0.bodyOmitted = true
            }
            return activity(timeline([item], status: "completed").first)
        }
        #expect(patchStep("")?.appliedChanges == nil)
        #expect(patchStep(nil)?.appliedChanges == nil)

        let deletion = #"{"patch":"*** Begin Patch\n*** Delete File: a.txt\n*** End Patch\n"}"#
        #expect(patchStep(deletion)?.appliedChanges == nil)
    }

    /// Each shape of a completed edit or patch's arguments, the folded row's
    /// counts from it, and none where the arguments are not there to count.
    @Test func everyShapeOfAnEditOrPatchCountsOnlyWhatItsArgumentsCarry() {
        let cases: [(shape: String, tool: String, arguments: String?, counts: DiffStats?)] = [
            ("edit, one replacement", "edit_file",
             #"{"file_path":"a.txt","edits":[{"old_string":"one","new_string":"two\nthree"}]}"#, DiffStats(added: 2, removed: 1)),
            ("edit, arguments left out", "edit_file", "", nil),
            ("edit, no arguments", "edit_file", nil, nil),
            ("patch, add", "apply_patch",
             #"{"patch":"*** Begin Patch\n*** Add File: b.txt\n+one\n+two\n*** End Patch\n"}"#, DiffStats(added: 2, removed: 0)),
            ("patch, update", "apply_patch",
             #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+two\n*** End Patch\n"}"#, DiffStats(added: 1, removed: 1)),
            ("patch, update and move", "apply_patch",
             #"{"patch":"*** Begin Patch\n*** Update File: a.txt\n*** Move to: c.txt\n@@\n-one\n+two\n*** End Patch\n"}"#,
             DiffStats(added: 1, removed: 1)),
            ("patch, delete", "apply_patch",
             #"{"patch":"*** Begin Patch\n*** Delete File: a.txt\n*** End Patch\n"}"#, nil),
            ("patch, arguments left out", "apply_patch", "", nil),
            ("patch, no arguments", "apply_patch", nil, nil),
        ]
        for (shape, tool, arguments, counts) in cases {
            let item = makeItem("s", "commandExecution", status: "completed") {
                $0.toolName = tool
                $0.argumentsJSON = arguments
                $0.bodyOmitted = arguments?.isEmpty == true ? true : nil
            }
            #expect(activity(timeline([item], status: "completed").first)?.appliedChanges == counts, "\(shape)")
        }
    }

    @Test func everyRowCarriesItsItemsIdentity() {
        let rows = timeline([
            makeItem("u", "userMessage", text: "hi") {
                $0.transcriptKey = "key-u"
                $0.position = ThreadItemPosition(entry: 1, item: 0)
            }
        ])
        #expect(rows.first?.transcriptKey == "key-u")
        #expect(rows.first?.position == ThreadItemPosition(entry: 1, item: 0))
        #expect(rows.first?.turnId == "turn-1")
        #expect(rows.first?.key == "key-u")
    }
}

@Suite struct TranscriptTimelineTests {
    @Test func aTurnsErrorIsOneFailureRowAtItsEndAndItsEchoGoes() throws {
        let failed = try systemEventWireTurn("failed_turn")
        let rows = TranscriptRows.timeline(turns: [failed])
        #expect(rows.last?.id == failureRowID(turnId: failed.id))
        #expect(rows.last?.turnId == failed.id)
        #expect(rows.last?.content == .failure(Failure(kind: .turn(try #require(failed.error)))))
        let errorNotices = rows.filter { notice($0)?.eventKind == .error }
        #expect(errorNotices.isEmpty)

        let withOther = try systemEventWireTurn("failed_turn_with_other_error")
        let otherRows = TranscriptRows.timeline(turns: [withOther])
        // An earlier, distinct error is news of its own.
        #expect(otherRows.filter { notice($0)?.eventKind == .error }.map(\.id) == ["notice_error_1"])
        #expect(otherRows.last?.id == failureRowID(turnId: withOther.id))
    }

    @Test func consecutiveCompletedToolsClusterAndFailedOnesNever() {
        func tool(_ id: String, failed: Bool = false) -> ItemModel {
            makeItem(id, "commandExecution", status: failed ? "failed" : "completed") { $0.toolName = "shell" }
        }
        let rows = timeline([tool("a"), tool("b"), tool("x", failed: true), tool("y", failed: true), tool("c")])
        #expect(rows.map(kindName) == ["cluster:2", "activity", "activity", "activity"])
        #expect(rows.map(\.id) == ["a", "x", "y", "c"])
        #expect(activity(rows[0])?.members?.map(\.id) == ["a", "b"])
    }

    @Test func aClusterRunsWhileAnyMemberRuns() {
        let rows = timeline(
            [
                makeItem("a", "commandExecution") { $0.toolName = "shell" },
                makeItem("b", "commandExecution", status: "inProgress") { $0.toolName = "shell" },
            ], status: "inProgress")
        #expect(activity(rows.first)?.state == .running)
    }

    @Test func thoughtsClusterTogetherApartFromTools() {
        let rows = timeline([
            makeItem("t1", "reasoning", text: "a"), makeItem("t2", "reasoning", text: "b"),
            makeItem("s", "commandExecution") { $0.toolName = "shell" },
        ])
        #expect(rows.map(kindName) == ["cluster:2", "activity"])
    }

    @Test func clustersSpanTurnBoundaries() {
        let rows = TranscriptRows.timeline(turns: [
            makeTurn([makeItem("a", "commandExecution", turnId: "t1") { $0.toolName = "shell" }], id: "t1"),
            makeTurn([makeItem("b", "commandExecution", turnId: "t2") { $0.toolName = "shell" }], id: "t2"),
        ])
        #expect(rows.map(kindName) == ["cluster:2"])
    }

    @Test func imagesFollowTheRowThatProducedThem() {
        let image = ItemImage(src: "https://hub/image.png")
        let rows = timeline([
            makeItem("u", "userMessage", text: "look") {
                $0.images = [image]
                $0.transcriptKey = "key-u"
            },
            makeItem("shot", "commandExecution") {
                $0.toolName = "screenshot"
                $0.outputImages = [image]
            },
        ])
        #expect(rows.map(kindName) == ["user", "attachments", "activity", "attachments"])
        guard case .attachments(let userImages) = rows[1].content, case .attachments(let toolImages) = rows[3].content
        else {
            Issue.record("no attachments")
            return
        }
        #expect(userImages.sourceTranscriptKey == "key-u")
        #expect(userImages.images.map(\.id) == ["u:0"])
        // An activity's images name it by id when it has no transcript key.
        #expect(toolImages.sourceTranscriptKey == "shot")
        #expect(toolImages.images.map(\.id) == ["shot:out:0"])
    }

    @Test func aStreamedReplyKeepsItsKeyWhenItsRoundIsRecorded() {
        let live = timeline(
            [makeItem("stream:r1/0:agentMessage", "agentMessage", text: "Hi", status: "inProgress") { $0.roundId = "r1" }],
            status: "inProgress")
        let recorded = timeline([
            makeItem("item_assistant_1_0", "agentMessage", text: "Hi") {
                $0.roundId = "r1"
                $0.transcriptKey = "key-1"
            }
        ])
        #expect(live.first?.key == "round:r1:agentMessage")
        #expect(recorded.first?.key == live.first?.key)
    }

    @Test func aCommunicatePreviewKeepsItsCallKeyAndLeavesTheRoundsKey() {
        let rows = timeline([
            makeItem("preview:call_1", "agentMessage", text: "Done") {
                $0.callId = "call_1"
                $0.roundId = "r1"
            },
            makeItem("stream:r1/0:agentMessage", "agentMessage", text: "More") { $0.roundId = "r1" },
            makeItem("item_assistant_1_1", "agentMessage", text: "Again") { $0.roundId = "r1" },
        ])
        #expect(rows.map(\.key) == ["call:call_1:agentMessage", "round:r1:agentMessage", "item_assistant_1_1"])
    }

    @Test func aRunningToolKeepsItsKeyWhenItsCallIsRecorded() {
        let running = timeline(
            [makeItem("overlay:call_9", "commandExecution", status: "inProgress") {
                $0.toolName = "shell"
                $0.callId = "call_9"
            }], status: "inProgress")
        let recorded = timeline([
            makeItem("item_tool_1_0", "commandExecution") {
                $0.toolName = "shell"
                $0.callId = "call_9"
                $0.transcriptKey = "key-9"
            }
        ])
        #expect(running.first?.key == recorded.first?.key)
    }

    @Test func aThoughtKeepsItsRoundKeyFromStreamToRecord() {
        let live = timeline(
            [makeItem("stream:r1/0:reasoning", "reasoning", status: "inProgress") { $0.roundId = "r1" }],
            status: "inProgress")
        let recorded = timeline([
            makeItem("item_reasoning_1_0", "reasoning", text: "x") {
                $0.roundId = "r1"
                $0.transcriptKey = "key-r"
            }
        ])
        #expect(live.first?.key == "round:r1:reasoning")
        #expect(recorded.first?.key == live.first?.key)
    }

    @Test func aSettledThoughtKeepsItsKeyWhenItsTurnIsInterrupted() {
        let thought = makeItem("item_reasoning_1_0", "reasoning", text: "x") {
            $0.roundId = "r1"
            $0.transcriptKey = "key-r"
        }
        let next = makeItem("overlay:call_1", "commandExecution", status: "inProgress") {
            $0.toolName = "shell"
            $0.callId = "call_1"
        }
        let working = timeline([thought, next], status: "inProgress")
        let stopped = timeline([thought, next], status: "interrupted")
        guard case .failure = stopped.first?.content else {
            Issue.record("an interrupted turn's thought is not redacted")
            return
        }
        #expect(stopped.first?.key == working.first?.key)
    }

    @Test func theRecordedSubagentCallsReplayWithTheDelegateAsItsOwnRow() throws {
        let wire = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let rows = TranscriptRows.timeline(turns: [makeTurn(wire.folded, id: "turn_1")])
        let session = TranscriptRows.session(rows, turns: [], calendar: Calendar(identifier: .gregorian))
        #expect(session.count == 2)
        let delegate = activity(session.first)
        #expect(delegate?.toolName == "delegate")
        #expect(delegate?.summary == .delegate(intent: "Fix race in tree settle", name: "settle-race"))
        guard case .run(let run) = session.last?.content else {
            Issue.record("the other calls are not one run")
            return
        }
        #expect(run.steps.compactMap { activity($0)?.toolName } == ["delegate_send", "delegate_send", "shell", "task_list"])
    }

    @Test func theRecordedToolCallsReplayIntoRows() throws {
        let wire = try ToolWire.load()
        let rows = TranscriptRows.timeline(
            turns: [makeTurn(wire.folded.filter { $0.turnId == "turn_1" }, id: "turn_1")], openAskCalls: [],
            cwd: wire.cwd)
        let session = TranscriptRows.session(rows, turns: [], calendar: Calendar(identifier: .gregorian))
        let steps = session.flatMap { row -> [TranscriptRow] in
            if case .run(let run) = row.content { return run.steps }
            return []
        }
        // Every tool call is a step of some run, except a question, which is
        // a row of its own.
        let calls = wire.folded.filter { $0.type == "commandExecution" && $0.toolName != "ask_user" }
        #expect(steps.count == calls.count)
        #expect(session.contains { activity($0)?.toolName == "ask_user" })
    }
}
