import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

private func notification(_ frame: String) throws -> SteeringNotification {
    let fragments = parseSteeringNotifications(frame)
    for fragment in fragments {
        if case .notification(let notification) = fragment { return notification }
    }
    throw NotificationFrameError.unparsed
}

private enum NotificationFrameError: Error { case unparsed }

private func occurrences(of needle: String, in text: String) -> Int {
    text.components(separatedBy: needle).count - 1
}

private func watchFire(reason: String, note: String? = "Tell me if the race run fails") -> String {
    """
    <job-notification job_id="job_7" event="watch" status="watch" reason="\(reason)" output_bytes="0" watch_id="watch_1">
    Job job_7 watch.\(note.map { "\nNote: \($0)" } ?? "")
    </job-notification>
    """
}

@Suite struct NotificationRowFactsTests {
    @Test func aWatchIsNamedByItsOwnNoteBeforeItsJob() throws {
        let progress = NotificationRowFacts(try notification(watchFire(reason: "progress_tick")), watchedJobName: "go test")
        #expect(progress.name == "Tell me if the race run fails")
    }

    @Test func aWatchWithNoNoteIsNamedByTheJobItWatches() throws {
        let fire = try notification(watchFire(reason: "progress_tick", note: nil))
        #expect(NotificationRowFacts(fire, watchedJobName: "go test").name == "go test")
        // Without the session's word for the job, its id still names it.
        #expect(NotificationRowFacts(fire).name == "job_7")
    }

    @Test func aProgressUpdateHasNoEvidence() throws {
        #expect(NotificationRowFacts(try notification(watchFire(reason: "progress_tick"))).evidence == nil)
    }

    @Test func anOutputMatchShowsTheMatchedLineFromItsReason() throws {
        let match = "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)"
        let frame = """
            <job-notification job_id="job_7" event="watch" job_type="watch" description="" status="watch" reason="output_match: \(match)" intent="" output_bytes="0" watch_id="watch_1">
            Job job_7 watch. Output is available through read_transcript(transcript_ref="job:job_7") if needed.
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        guard case .output(let line) = facts.evidence else {
            Issue.record("an output match shows no output")
            return
        }
        #expect(line == match)
        #expect(!line.contains("\n"))
    }

    @Test func aWatchDeliveryShowsWhatItDelivered() throws {
        let send = try notification("""
            <job-notification job_id="job_7" event="watch_send" trigger="output_match: PASS">
            Watch frame
            watch_id: watch_parent_7
            trigger: output_match: PASS
            note: Check the deployment.
            event:
              kind: communicate
              message: CI finished.
            excerpt:
            test integration ... PASS
            </job-notification>
            """)
        #expect(NotificationRowFacts(send).evidence == .report("CI finished."))
        let tick = try notification(
            #"<job-notification job_id="job_7" event="watch_send" trigger="progress_tick">Still running</job-notification>"#)
        #expect(NotificationRowFacts(tick).evidence == .report("Still running"))
    }

    @Test func aWatchWhoseBodyIsItsContentShowsIt() throws {
        let timer = try notification(
            #"<job-notification job_id="" event="watch" status="watch" reason="after" watch_id="w">Timer fired after 300s.</job-notification>"#)
        #expect(NotificationRowFacts(timer).evidence == .words("Timer fired after 300s."))
        let ended = try notification(
            #"<job-notification job_id="job_1" event="watch" status="watch" reason="watch ended: job finished" watch_id="w">Watch ended: watch ended: job finished</job-notification>"#)
        #expect(NotificationRowFacts(ended).evidence == .words("Watch ended: watch ended: job finished"))
        let custom = try notification(
            #"<job-notification job_id="job_1" event="watch" status="watch" reason="custom" watch_id="w">Job job_1 watch.</job-notification>"#)
        #expect(NotificationRowFacts(custom).evidence == .words("custom"))
    }

    @Test func aWatchReportingAFinishedJobShowsItsOutput() throws {
        let finished = try notification("""
            <job-notification job_id="job_8" event="command_exited_nonzero" job_type="shell" description="Race detector pass" status="command_exited_nonzero" reason="exit_nonzero" intent="Run the tree tests under -race" output_bytes="96" exit_code="1" transcript_ref="job:job_8" watch_id="watch_1">
            Job job_8 command_exited_nonzero. Complete output below.
            excerpt:
            --- FAIL: TestTreeSettle (0.02s)
                tree_test.go:88: drain ran before settle
            FAIL
            </job-notification>
            """)
        #expect(NotificationRowFacts(finished).evidence == .output("FAIL"))
    }

    @Test func aDelegateReportingThroughAJobFrameShowsItsWords() throws {
        let excerpt = #"{"message":"hi","data":{"status":"completed"}}"#
        let delegate = try notification(
            "<job-notification job_id=\"j\" job_type=\"delegate\" status=\"completed\">Done.\nexcerpt:\n\(excerpt)</job-notification>")
        #expect(NotificationRowFacts(delegate).evidence == .report("hi"))
    }

    @Test func anObserverCallbackShowsItsMessage() throws {
        let callback = try notification(
            "Observer callback:\nmessage: x\noutput: {\"message\":\"ok\",\"data\":{\"status\":\"completed\"}}")
        #expect(NotificationRowFacts(callback).evidence == .report("ok"))
    }

    @Test func anOutputMatchWithNoExcerptShowsTheMatchedText() throws {
        let facts = NotificationRowFacts(try notification(watchFire(reason: "output_match: --- FAIL: endpoint_07")))
        #expect(facts.evidence == .output("--- FAIL: endpoint_07"))
    }

    @Test func aJobShowsTheLastLineOfItsOutput() throws {
        let frame = """
            <job-notification job_id="job_9" event="completed" job_type="shell" description="Build the app" status="completed" reason="" intent="" output_bytes="40" exit_code="1">
            Job job_9 completed. Complete output below.
            excerpt:
            compiling
            \u{1b}[31merror: missing symbol\u{1b}[0m

            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.name == "Build the app")
        #expect(facts.evidence == .output("error: missing symbol"))
    }

    @Test func aJobWithNoOutputHasNoEvidence() throws {
        let frame = """
            <job-notification job_id="job_9" event="completed" job_type="shell" description="" status="completed" reason="" intent="Ship it" output_bytes="0" exit_code="0">
            Job job_9 completed.
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.name == "Ship it")
        #expect(facts.evidence == nil)
    }

    @Test func anAgentsReportShowsItsOwnWords() throws {
        let frame = #"<delegate-notification delegate_id="dlg_1" name="retry-survey" kind="update" authority="x">Found three endpoints.</delegate-notification>"#
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.name == "retry-survey")
        #expect(facts.evidence == .report("Found three endpoints."))
    }

    @Test func aQuietAgentHasNoEvidence() throws {
        let frame = #"<delegate-notification delegate_id="dlg_1" name="retry-survey">quiet for 5m; last activity: 2026-12-01T10:00:00Z</delegate-notification>"#
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.name == "retry-survey")
        #expect(facts.evidence == nil)
    }

    @Test func theRemindersListOfQuietJobsIsItsEvidence() throws {
        let frame = """
            <job-notification job_id="" event="watch" job_type="" description="" status="watch" reason="long_running_jobs" intent="" output_bytes="0">
            job_1 has been quiet for 12m
            job_2 has been quiet for 30m
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.name == nil)
        guard case .words(let words) = facts.evidence else {
            Issue.record("the reminder shows none of its words")
            return
        }
        #expect(words.split(separator: "\n").count == 2)
        // It goes nowhere and its words are the system's, so it folds as a notice.
        #expect(facts.isNotice)
    }

    @Test func onlyTheSystemsWordsThatGoNowhereFoldAsANotice() throws {
        // A watch's own words still go to its details.
        let ended = try notification(
            #"<job-notification job_id="job_1" event="watch" status="watch" reason="custom" watch_id="w">Job job_1 watch.</job-notification>"#)
        #expect(!NotificationRowFacts(ended).isNotice)
        // An agent's words and a job's output are never a notice.
        let report = try notification(
            #"<delegate-notification delegate_id="dlg_1" name="audit" status="completed">{"message":"Done."}</delegate-notification>"#)
        #expect(!NotificationRowFacts(report).isNotice)
        let tick = try notification(watchFire(reason: "progress_tick"))
        #expect(!NotificationRowFacts(tick).isNotice)
    }

    @Test func aReportsConcernsShowBesideItsWords() throws {
        let envelope = #"{"data":{"concerns":["Bulk replays were not run."],"status":"completed"},"message":"Replays bypass the limit."}"#
        let frame = #"<delegate-notification delegate_id="dlg_1" name="audit" status="completed">"# + envelope
            + "</delegate-notification>"
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.evidence == .report("Replays bypass the limit."))
        #expect(facts.concerns == ["Bulk replays were not run."])
        #expect(facts.searchText.contains("Bulk replays were not run."))
    }

    @Test func findReadsTheNameAndTheEvidence() throws {
        let frame = #"<delegate-notification delegate_id="dlg_1" name="retry-survey" kind="update" authority="x">Found three endpoints.</delegate-notification>"#
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("retry-survey"))
        #expect(facts.searchText.contains("Found three endpoints."))
    }

    @Test func findReadsTheWholeDeliveredOutputBeyondThePreview() throws {
        let frame = """
            <job-notification job_id="job_9" event="completed" job_type="shell" description="Build the app" status="completed" reason="" intent="" output_bytes="40" exit_code="0">
            Job job_9 completed. Complete output below.
            excerpt:
            compiling earlier
            linked the app
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("compiling earlier"))
        // The preview line belongs to the output once, not twice.
        #expect(facts.searchText.components(separatedBy: "linked the app").count == 2)
    }

    @Test func findReadsARealOutputMatchFrameAndItsNoteOnce() throws {
        let match = "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)"
        let frame = """
            <job-notification job_id="job_7" event="watch" job_type="watch" description="" status="watch" reason="output_match: \(match)" intent="" output_bytes="0" watch_id="watch_1">
            Job job_7 watch. Output is available through read_transcript(transcript_ref="job:job_7") if needed.
            Note: Tell me if the race run fails
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains(match))
        #expect(facts.searchText.contains("Output is available through read_transcript"))
        // The note names the row and the frame body also carries it; Find reads it once.
        #expect(occurrences(of: "Tell me if the race run fails", in: facts.searchText) == 1)
        #expect(occurrences(of: match, in: facts.searchText) == 1)
    }

    @Test func findReadsARealWatchSendFramesToolOutputAndError() throws {
        let frame = """
            <job-notification job_id="job_tool" event="watch_send" delivery_id="wd_tool" trigger="event: assistant.tool">
            Watch frame
            watch_id: watch_tool
            delivery_id: wd_tool
            job_id: job_tool
            trigger: event: assistant.tool
            note: Watch the build
            provenance: external
            event:
              kind: assistant.tool
              tool_name: bash
              call_id: call-1
              status: error
              arguments_json: {"command":"go test ./..."}
              output: BUILD_OUTPUT_NEEDLE_7f3a
              output_truncated: false
              error: TOOL_ERROR_NEEDLE_9c1b
              error_truncated: false
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("BUILD_OUTPUT_NEEDLE_7f3a"))
        #expect(facts.searchText.contains("TOOL_ERROR_NEEDLE_9c1b"))
        #expect(occurrences(of: "Watch the build", in: facts.searchText) == 1)
        // The delivered frame is searchable without changing what the row shows.
        #expect(facts.evidence == nil)
    }

    @Test func findReadsWatchSendAssistantToolTextAcrossATerminalStyleChange() throws {
        let outputPhrase = "BUILD_OUTPUT_NEEDLE_7f3a"
        let errorPhrase = "TOOL_ERROR_NEEDLE_9c1b"
        let frame = """
            <job-notification job_id="job_tool" event="watch_send" delivery_id="wd_tool" trigger="event: assistant.tool">
            Watch frame
            watch_id: watch_tool
            delivery_id: wd_tool
            job_id: job_tool
            trigger: event: assistant.tool
            note: Watch the build
            provenance: external
            event:
              kind: assistant.tool
              tool_name: bash
              call_id: call-1
              status: error
              arguments_json: {"command":"go test ./..."}
              output: BUILD_\u{1b}[31mOUTPUT_\u{1b}[0mNEEDLE_7f3a
              output_truncated: false
              error: TOOL_\u{1b}[1mERROR_\u{1b}[0mNEEDLE_9c1b
              error_truncated: false
            </job-notification>
            """
        let parsed = try notification(frame)
        let facts = NotificationRowFacts(parsed)
        #expect(facts.searchText.contains(outputPhrase))
        #expect(facts.searchText.contains(errorPhrase))
        #expect(facts.searchText.contains("bash"))
        #expect(facts.searchText.contains("go test ./..."))
        #expect(parsed.rawText.contains("\u{1b}[31m"))
        #expect(facts.evidence == nil)
    }

    @Test func aWatchSendCommunicateMessageIsSearchedOnceThroughItsPreview() throws {
        let frame = """
            <job-notification job_id="job_7" event="watch_send" delivery_id="wd_1" trigger="event: communicate">
            Watch frame
            watch_id: watch_comm
            delivery_id: wd_1
            job_id: job_7
            trigger: event: communicate
            note: Check CI
            provenance: external
            event:
              kind: communicate
              message: CI finished.
                All checks passed.
              end_turn: false
              truncated: false
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.evidence == .report("CI finished.\nAll checks passed."))
        #expect(occurrences(of: "All checks passed.", in: facts.searchText) == 1)
        #expect(occurrences(of: "Check CI", in: facts.searchText) == 1)
    }

    @Test func findReadsARealWatchSendFramesRosterAndHubPayloads() throws {
        let roster = """
            <job-notification job_id="hub:roster" event="watch_send" delivery_id="wd_roster" trigger="roster revision 12, 1 changes">
            Watch frame
            watch_id: watch_roster
            delivery_id: wd_roster
            job_id: hub:roster
            trigger: roster revision 12, 1 changes
            note: Watch the fleet roster
            provenance: external
            roster_initial: true
            roster_events: [{"ref":"local:worker","title":"ROSTER_TITLE_NEEDLE_4a1c","level":"needs_you","kind":"needs_you","askPending":true,"pendingQuestion":{"question":"ROSTER_QUESTION_NEEDLE_8e2d","count":1}}]
            </job-notification>
            """
        let rosterFacts = NotificationRowFacts(try notification(roster))
        #expect(rosterFacts.searchText.contains("ROSTER_TITLE_NEEDLE_4a1c"))
        #expect(rosterFacts.searchText.contains("ROSTER_QUESTION_NEEDLE_8e2d"))
        #expect(occurrences(of: "Watch the fleet roster", in: rosterFacts.searchText) == 1)

        let question = """
            <job-notification job_id="worker-instance/7@worker/terminal" event="watch_send" delivery_id="wd_question" trigger="question">
            Watch frame
            watch_id: watch_question
            delivery_id: wd_question
            job_id: worker-instance/7@worker/terminal
            trigger: question
            note: Watch the worker's questions
            provenance: external
            event:
              kind: question
              question: QUESTION_NEEDLE_Ship it?
                Really?
              options:
                - QUESTION_OPTION_NEEDLE_Deploy, then monitor
                - Wait
              count: 2
              status: awaiting
              active_turn_id: turn-q
            </job-notification>
            """
        let questionFacts = NotificationRowFacts(try notification(question))
        #expect(questionFacts.searchText.contains("QUESTION_NEEDLE_Ship it?"))
        #expect(questionFacts.searchText.contains("QUESTION_OPTION_NEEDLE_Deploy, then monitor"))

        let approval = """
            <job-notification job_id="worker-instance/7@worker/terminal" event="watch_send" delivery_id="wd_approval" trigger="approval">
            Watch frame
            watch_id: watch_approval
            delivery_id: wd_approval
            job_id: worker-instance/7@worker/terminal
            trigger: approval
            note: Watch the worker's approvals
            provenance: external
            event:
              kind: approval
              escalation_id: esc_1
              tool: shell
              command: rm -rf /tmp/APPROVAL_COMMAND_NEEDLE_2b3c
            </job-notification>
            """
        let approvalFacts = NotificationRowFacts(try notification(approval))
        #expect(approvalFacts.searchText.contains("/tmp/APPROVAL_COMMAND_NEEDLE_2b3c"))

        let job = """
            <job-notification job_id="job_worker" event="watch_send" delivery_id="wd_job" trigger="event: job.notification">
            Watch frame
            watch_id: watch_job
            delivery_id: wd_job
            job_id: job_worker
            trigger: event: job.notification
            note: Watch the worker's jobs
            provenance: external
            event:
              kind: job.notification
              job_id: job_worker
              job_type: delegate
              status: failed
              reason: exit_nonzero
              intent: JOB_INTENT_NEEDLE_6d7e
              exit_code: 2
              output_bytes: 42
            </job-notification>
            """
        let jobFacts = NotificationRowFacts(try notification(job))
        #expect(jobFacts.searchText.contains("JOB_INTENT_NEEDLE_6d7e"))
    }

    @Test func findDecodesEscapedManagerRosterSessionTitle() throws {
        let roster = #"""
            <job-notification job_id="hub:roster" event="watch_send" delivery_id="wd_roster" trigger="roster revision 12, 1 changes">
            Watch frame
            watch_id: watch_roster
            delivery_id: wd_roster
            job_id: hub:roster
            trigger: roster revision 12, 1 changes
            note: Watch the fleet roster
            provenance: external
            roster_initial: true
            roster_events: [{"ref":"local:manager","title":"Build \u0026 Test","level":"needs_you","kind":"needs_you","askPending":true,"pendingQuestion":{"question":"Ship it \u0026 relax?","count":1}}]
            </job-notification>
            """#
        let facts = NotificationRowFacts(try notification(roster))
        #expect(facts.searchText.contains("Build & Test"))
        #expect(facts.searchText.contains("Ship it & relax?"))
        #expect(occurrences(of: "Build & Test", in: facts.searchText) == 1)
        #expect(!facts.searchText.contains(#"Build \u0026 Test"#))
    }

    @Test func findDecodesAssistantToolArgumentsJSONQuotedText() throws {
        let frame = #"""
            <job-notification job_id="job_tool" event="watch_send" delivery_id="wd_tool" trigger="event: assistant.tool">
            Watch frame
            watch_id: watch_tool
            delivery_id: wd_tool
            job_id: job_tool
            trigger: event: assistant.tool
            note: Watch the build
            provenance: external
            event:
              kind: assistant.tool
              tool_name: bash
              call_id: call-1
              status: ok
              arguments_json: {"command":"printf \"READY\" && echo \"hello world\""}
              output: ok
              output_truncated: false
            </job-notification>
            """#
        let phrase = #"printf "READY" && echo "hello world""#
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains(phrase))
        #expect(occurrences(of: phrase, in: facts.searchText) == 1)
        #expect(!facts.searchText.contains(#"printf \"READY\""#))
        #expect(facts.searchText.contains("bash"))
        #expect(occurrences(of: "Watch the build", in: facts.searchText) == 1)
    }

    @Test func truncatedWatchSendJSONStaysSearchable() throws {
        let frame = """
            <job-notification job_id="job_tool" event="watch_send" delivery_id="wd_tool" trigger="event: assistant.tool">
            Watch frame
            watch_id: watch_tool
            delivery_id: wd_tool
            job_id: job_tool
            trigger: event: assistant.tool
            note: Watch the build
            provenance: external
            roster_events: [{"ref":"local:worker","title":"TRUNCATED_ROSTER_TITLE_4b2e"
            roster_dropped: 1
            event:
              kind: assistant.tool
              tool_name: bash
              call_id: call-1
              status: ok
              arguments_json: {"command":"TRUNCATED_ARGUMENT_NEEDLE_8f1a
                [truncated]
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("TRUNCATED_ROSTER_TITLE_4b2e"))
        #expect(facts.searchText.contains("TRUNCATED_ARGUMENT_NEEDLE_8f1a"))
        #expect(facts.searchText.contains("bash"))
        #expect(facts.searchText.utf8.count <= jobOutputPageMaxBytes)
    }

    @Test func findReadsAWatchEventsReasonAndProgressTrigger() throws {
        let event = """
            <job-notification job_id="job_1" event="watch" job_type="watch" description="" status="watch" reason="event: assistant.tool" intent="" output_bytes="0" watch_id="watch_1">
            Job job_1 watch. Output is available through read_transcript(transcript_ref="job:job_1") if needed.
            </job-notification>
            """
        #expect(NotificationRowFacts(try notification(event)).searchText.contains("assistant.tool"))

        let progress = """
            <job-notification job_id="job_1" event="watch" job_type="watch" description="" status="watch" reason="progress_tick" intent="" output_bytes="0" watch_id="watch_1">
            Job job_1 watch. Output is available through read_transcript(transcript_ref="job:job_1") if needed.
            </job-notification>
            """
        #expect(NotificationRowFacts(try notification(progress)).searchText.contains("progress_tick"))
    }

    @Test func findReadsAValidatedStructuredResultAndARefusedResultsReason() throws {
        let valid = """
            <delegate-notification delegate_id="dlg_9" name="audit">{"kind":"reported","message":"Reviewed.","structured_result":{"verdict":"ship","findings":["one"]},"structured_result_valid":true}</delegate-notification>
            """
        let validFacts = NotificationRowFacts(try notification(valid))
        #expect(validFacts.searchText.contains("verdict"))
        #expect(validFacts.searchText.contains("ship"))
        #expect(validFacts.searchText.contains("findings"))
        #expect(validFacts.searchText.contains("one"))

        let refused = """
            <delegate-notification delegate_id="dlg_9" name="audit">{"kind":"reported","message":"Reviewed.","structured_result_valid":false,"structured_result_reason":"schema mismatch"}</delegate-notification>
            """
        #expect(NotificationRowFacts(try notification(refused)).searchText.contains("schema mismatch"))
    }

    @Test func findReadsAQuotedPhraseFromAStructuredResultsSummary() throws {
        let phrase = #"expected "ready""#
        let summaries: [JSONValue] = [
            .string(phrase),
            .object(["note": .string(phrase)]),
            .array([.string(phrase)]),
        ]
        for summary in summaries {
            let packet = JSONValue.object([
                "kind": .string("reported"),
                "message": .string("Checked the deploy."),
                "structured_result": .object(["summary": summary]),
                "structured_result_valid": .bool(true),
            ])
            let body = try String(decoding: JSONEncoder().encode(packet), as: UTF8.self)
            let frame = """
                <delegate-notification delegate_id="dlg_1" name="audit">\(body)</delegate-notification>
                """
            let text = NotificationRowFacts(try notification(frame)).searchText
            #expect(text.contains(phrase))
            #expect(!text.contains(#"expected \"ready\""#))
        }
    }

    @Test func findReadsADelegateStructuredResultThatFailedValidation() throws {
        let needle = "REJECTED_STRUCTURED_NEEDLE_5b1d"
        let refused = """
            <delegate-notification delegate_id="dlg_9" name="audit">{"kind":"reported","message":"Reviewed.","structured_result":{"verdict":"\(needle)"},"structured_result_valid":false,"structured_result_reason":"schema mismatch"}</delegate-notification>
            """
        let notification = try notification(refused)
        #expect(notification.structuredResult == nil)
        #expect(notification.structuredResultValid == false)
        #expect(notification.structuredResultReason == "schema mismatch")
        let text = NotificationRowFacts(notification).searchText
        #expect(text.contains(needle))
        #expect(occurrences(of: needle, in: text) == 1)
        #expect(text.contains("schema mismatch"))
    }

    @Test func aDefaultEnvelopeStructuredResultSearchesTheReportOnceAndKeepsDistinctFields() throws {
        let summary = "DEFAULT_DATA_SUMMARY_9f2a"
        let artifact = "DEFAULT_ARTIFACT_4b7c"
        func searchText(report: String) throws -> String {
            let packet = JSONValue.object([
                "kind": .string("reported"),
                "message": .string(report),
                "structured_result": .object([
                    "message": .string(report),
                    "data": .object(["summary": .string(summary)]),
                    "artifacts": .array([.string(artifact)]),
                ]),
                "structured_result_valid": .bool(true),
                "structured_result_source": .string("default_envelope"),
            ])
            let body = try String(decoding: JSONEncoder().encode(packet), as: UTF8.self)
            let frame = """
                <delegate-notification delegate_id="dlg_1" name="audit">\(body)</delegate-notification>
                """
            let text = NotificationRowFacts(try notification(frame)).searchText
            #expect(text.contains(summary))
            #expect(text.contains(artifact))
            #expect(!text.contains("\"message\""))
            return text
        }

        let singleLine = "Reviewed the patch."
        let single = try searchText(report: singleLine)
        #expect(single.split(separator: "\n", omittingEmptySubsequences: false).map(String.init).contains(singleLine))

        let multiline = "First report line.\nSecond report line."
        let multi = try searchText(report: multiline)
        #expect(occurrences(of: "First report line.", in: multi) == 1)
        #expect(occurrences(of: "Second report line.", in: multi) == 1)
        #expect(!multi.contains("\\n"))

        let custom = JSONValue.object([
            "kind": .string("reported"),
            "message": .string("Human report"),
            "structured_result": .object([
                "message": .string("Machine custom"),
                "summary": .string("CUSTOM_SCHEMA_SUMMARY_7d3e"),
            ]),
            "structured_result_valid": .bool(true),
            "structured_result_source": .string("schema"),
        ])
        let customBody = try String(decoding: JSONEncoder().encode(custom), as: UTF8.self)
        let customFrame = """
            <delegate-notification delegate_id="dlg_1" name="audit">\(customBody)</delegate-notification>
            """
        let customText = NotificationRowFacts(try notification(customFrame)).searchText
        #expect(customText.contains("Human report"))
        #expect(customText.contains("Machine custom"))
        #expect(customText.contains("CUSTOM_SCHEMA_SUMMARY_7d3e"))
    }

    @Test func defaultEnvelopeArtifactsStaySearchableBeforeTheRowsResultUnwraps() throws {
        let report = "Reviewed the patch."
        let artifact = "/tmp/artifacts/FIND_ARTIFACT_PATH_4c2d.txt"
        let envelope = JSONValue.object([
            "message": .string(report),
            "data": .object(["verdict": .string("ship")]),
            "artifacts": .array([.string(artifact)]),
        ])
        let storedMessage = try String(decoding: JSONEncoder().encode(envelope), as: UTF8.self)
        let packet = JSONValue.object([
            "kind": .string("reported"),
            "message": .string(storedMessage),
            "structured_result": envelope,
            "structured_result_valid": .bool(true),
            "structured_result_source": .string("default_envelope"),
        ])
        let body = try String(decoding: JSONEncoder().encode(packet), as: UTF8.self)
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit">\(body)</delegate-notification>
            """
        let notification = try notification(frame)
        #expect(notification.message == report)
        #expect(notification.structuredResult == ["verdict": "ship"])
        let text = NotificationRowFacts(notification).searchText
        #expect(text.contains(artifact))
        #expect(text.contains("ship"))
        #expect(occurrences(of: report, in: text) == 1)
        #expect(!text.contains("\"message\""))
    }

    @Test func recordedEnvelopeArtifactsStaySearchableWithoutStructuredResult() throws {
        let report = "Reviewed the patch."
        let artifact = "/tmp/artifacts/RECORDED_ARTIFACT_PATH_8e4b.txt"
        let decision = "RECORDED_DECISION_NEEDLE_1f9c"
        let envelope = JSONValue.object([
            "message": .string(report),
            "data": .object(["verdict": .string("ship")]),
            "artifacts": .array([.string(artifact)]),
            "decision": .string(decision),
        ])
        let storedMessage = try String(decoding: JSONEncoder().encode(envelope), as: UTF8.self)
        let packet = JSONValue.object([
            "kind": .string("reported"),
            "message": .string(storedMessage),
        ])
        let body = try String(decoding: JSONEncoder().encode(packet), as: UTF8.self)
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit">\(body)</delegate-notification>
            """
        let notification = try notification(frame)
        #expect(notification.message == report)
        #expect(notification.structuredResult == ["verdict": "ship"])
        let text = NotificationRowFacts(notification).searchText
        #expect(text.contains(artifact))
        #expect(text.contains(decision))
        #expect(text.contains("ship"))
        #expect(occurrences(of: report, in: text) == 1)
        #expect(!text.contains("\"message\""))
    }

    @Test func legacyDelegateEnvelopeArtifactsAndDecisionStaySearchable() throws {
        let report = "Reviewed the patch."
        let artifact = "/tmp/artifacts/LEGACY_ARTIFACT_PATH_6a2f.txt"
        let decision = "LEGACY_DECISION_NEEDLE_3b7c"
        let envelope = """
            {
              "message": "\(report)",
              "data": {"verdict": "ship"},
              "artifacts": ["\(artifact)"],
              "decision": "\(decision)"
            }
            """
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit" status="completed">\(envelope)</delegate-notification>
            """
        let parsed = try notification(frame)
        #expect(parsed.message == report)
        let text = NotificationRowFacts(parsed).searchText
        #expect(text.contains(artifact))
        #expect(text.contains(decision))
        #expect(text.contains("ship"))
        #expect(occurrences(of: report, in: text) == 1)
        #expect(!text.contains("\"message\""))
        #expect(!text.contains("\"artifacts\""))
    }

    @Test func aLargeReportWithASmallStructuredResultKeepsTheResultSearchable() throws {
        let cap = jobOutputPageMaxBytes
        let preview = NotificationRowFacts.searchDisplayLimit
        let marker = "REPORT_PREVIEW_MARKER_92c1"
        let tail = "REPORT_TAIL_DISTINCT_2e7a"
        let report = String(repeating: "r", count: 50 * 1024 - preview) + marker
            + String(repeating: "r", count: preview - marker.count - tail.count) + tail
        let needle = "STRUCTURED_ONLY_NEEDLE_8f4c"
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit" kind="report" authority="subagent output">{"kind":"reported","message":"\(report)","structured_result":{"verdict":"\(needle)"},"structured_result_valid":true}</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(needle))
        #expect(occurrences(of: needle, in: facts.searchText) == 1)
    }

    @Test func aStringStructuredResultSearchesItsRawLines() throws {
        let frame = #"""
            <delegate-notification delegate_id="dlg_1" name="audit">{"kind":"reported","message":"Reported.","structured_result":"first line\nsecond line","structured_result_valid":true}</delegate-notification>
            """#
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("first line\nsecond line"))
    }

    @Test func legacyDelegateEnvelopesSearchUnwrappedWordsOnceWithoutTransportJSON() throws {
        func expectUnwrapped(_ facts: NotificationRowFacts) {
            let text = facts.searchText
            #expect(occurrences(of: "Replays bypass the per-endpoint retry limit.", in: text) == 1)
            #expect(occurrences(of: "Bulk replays were not run.", in: text) == 1)
            #expect(!text.contains("\"message\""))
            #expect(!text.contains("\"concerns\""))
        }
        let item = DemoWorld.legacyDelegateReport(
            id: "dlg_audit", name: "replay-budget-audit",
            message: "Replays bypass the per-endpoint retry limit.",
            concerns: ["Bulk replays were not run."])
        let facts = NotificationRowFacts(try notification(item.text))
        expectUnwrapped(facts)

        let envelope = #"{"message":"Replays bypass the per-endpoint retry limit.","data":{"status":"completed","concerns":["Bulk replays were not run."]}}"#
        let jobFrame = """
            <job-notification job_id="job_16" event="completed" job_type="delegate" status="completed" reason="exit_zero" intent="Audit retries" output_bytes="96" exit_code="0">
            Job job_16 completed. Complete output below.
            excerpt:
            \(envelope)
            </job-notification>
            """
        let job = NotificationRowFacts(try notification(jobFrame))
        expectUnwrapped(job)
    }

    @Test func envelopePayloadDataStaysSearchableForLegacyAndJobDelegates() throws {
        func expectPayload(_ facts: NotificationRowFacts) {
            let text = facts.searchText
            #expect(text.contains("ENVELOPE_SUMMARY_NEEDLE_3f1a"))
            #expect(text.contains("verdict"))
            #expect(text.contains("ship"))
            #expect(text.contains("findings"))
            #expect(text.contains("one"))
            #expect(occurrences(of: "Reviewed.", in: text) == 1)
            #expect(!text.contains("\"message\""))
            #expect(!text.contains("\"concerns\""))
        }
        let envelope = """
            {
              "message": "Reviewed.",
              "data": {
                "verdict": "ship",
                "findings": ["one"],
                "summary": "ENVELOPE_SUMMARY_NEEDLE_3f1a"
              }
            }
            """
        let legacyFrame = """
            <delegate-notification delegate_id="dlg_1" name="audit" status="completed">\(envelope)</delegate-notification>
            """
        let legacy = NotificationRowFacts(try notification(legacyFrame))
        expectPayload(legacy)

        let jobFrame = """
            <job-notification job_id="job_16" event="completed" job_type="delegate" status="completed" reason="exit_zero" intent="Audit retries" output_bytes="\(envelope.utf8.count)" exit_code="0">
            Job job_16 completed. Complete output below.
            excerpt:
            \(envelope)
            </job-notification>
            """
        let job = NotificationRowFacts(try notification(jobFrame))
        expectPayload(job)

        let dataOnly = """
            <delegate-notification delegate_id="dlg_2" name="audit" status="completed">{"data":{"verdict":"ship","findings":["one"]}}</delegate-notification>
            """
        let dataOnlyFacts = NotificationRowFacts(try notification(dataOnly))
        #expect(dataOnlyFacts.searchText.contains("verdict"))
        #expect(dataOnlyFacts.searchText.contains("ship"))
        #expect(dataOnlyFacts.searchText.contains("findings"))
        #expect(dataOnlyFacts.searchText.contains("one"))
        #expect(!dataOnlyFacts.searchText.contains("\"verdict\""))
        #expect(!dataOnlyFacts.searchText.contains("\"data\""))
    }

    @Test func arbitraryJSONOutputStaysSearchableForLegacyAndJobDelegates() throws {
        let output = """
            {
              "service": "NEEDLE_SERVICE_9d2e",
              "nested": {"detail": "NESTED_JSON_NEEDLE_4c7f"}
            }
            """
        let legacyFrame = """
            <delegate-notification delegate_id="dlg_1" name="audit" status="completed">\(output)</delegate-notification>
            """
        let legacy = NotificationRowFacts(try notification(legacyFrame))

        let jobFrame = """
            <job-notification job_id="job_16" event="completed" job_type="delegate" status="completed" reason="exit_zero" intent="Audit retries" output_bytes="\(output.utf8.count)" exit_code="0">
            Job job_16 completed. Complete output below.
            excerpt:
            \(output)
            </job-notification>
            """
        let job = NotificationRowFacts(try notification(jobFrame))
        for facts in [legacy, job] {
            #expect(facts.searchText.contains("NEEDLE_SERVICE_9d2e"))
            #expect(facts.searchText.contains("NESTED_JSON_NEEDLE_4c7f"))
        }
    }

    @Test func findReadsADelegateTerminalErrorsReasonWhenItsMessageIsGone() throws {
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit">{"kind":"terminal_error","message":"","metadata":{"outcome":"failed","reason":"run_error_needle"}}</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("run_error_needle"))
    }

    @Test func observerCallbackEnvelopesSearchUnwrappedPayloadOnceWithoutRawJSON() throws {
        let frame = #"""
            Observer callback:
            message: x
            output: {"message":"first\nsecond","data":{"status":"completed","verdict":"OBSERVER_VERDICT_NEEDLE_6a9c"}}
            """#
        let parsed = try notification(frame)
        #expect(parsed.tone == .warning)
        let facts = NotificationRowFacts(parsed)
        #expect(facts.evidence == .report("first\nsecond"))
        #expect(occurrences(of: "first\nsecond", in: facts.searchText) == 1)
        #expect(facts.searchText.contains("OBSERVER_VERDICT_NEEDLE_6a9c"))
        #expect(!facts.searchText.contains(#"first\nsecond"#))
        #expect(!facts.searchText.contains("\"message\""))
        #expect(!facts.searchText.contains("\"status\""))

        let plain = """
            Observer callback:
            output: {"service":"OBSERVER_RAW_NEEDLE_4b7d"}
            """
        #expect(NotificationRowFacts(try notification(plain)).searchText.contains("OBSERVER_RAW_NEEDLE_4b7d"))
    }

    @Test func observerCallbackKeepsItsLeadingMessageSearchable() throws {
        let leading = "OBSERVER_LEADING_NOTE_2d4e"
        let frame = """
            Observer callback:
            message: \(leading)
            output: {"message":"The reply.","data":{"status":"completed","verdict":"OBSERVER_PAYLOAD_VERDICT_7c1a"}}
            """
        let parsed = try notification(frame)
        let facts = NotificationRowFacts(parsed)
        #expect(facts.evidence == .report("The reply."))
        #expect(facts.searchText.contains(leading))
        #expect(facts.searchText.contains("OBSERVER_PAYLOAD_VERDICT_7c1a"))
        #expect(occurrences(of: "The reply.", in: facts.searchText) == 1)
    }

    @Test func aWatchSendMessageAtTheDaemonLimitKeepsItsHeadAndTailSearchable() throws {
        let cap = jobOutputPageMaxBytes
        let head = "WATCH_SEND_MESSAGE_HEAD_NEEDLE_1a2b"
        let tail = "WATCH_SEND_MESSAGE_TAIL_NEEDLE_3c4d"
        let message = head + String(repeating: "x", count: 1_000 - head.count - tail.count) + tail
        let frame = """
            <job-notification job_id="job_long" event="watch_send" delivery_id="wd_long" trigger="event: communicate">
            Watch frame
            watch_id: watch_long
            delivery_id: wd_long
            job_id: job_long
            trigger: event: communicate
            note: Watch the long message
            provenance: external
            event:
              kind: communicate
              message: \(message)
              end_turn: false
              truncated: false
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.evidence == .report(message))
        #expect(facts.searchText.contains(head))
        #expect(facts.searchText.contains(tail))
        #expect(occurrences(of: head, in: facts.searchText) == 1)
        #expect(facts.searchText.utf8.count <= cap)
    }

    @Test func aPreviewLongerThanTheSearchCapKeepsItsTailSearchable() throws {
        let cap = jobOutputPageMaxBytes
        let early = "early-preview-needle-1a2b"
        let late = "late-preview-needle-3c4d"
        let preview = NotificationRowFacts.searchDisplayLimit
        let marker = "PREVIEW_TAIL_START_9d1e"
        let tail = marker + String(repeating: "p", count: preview - marker.count - late.count) + late
        let line = early + String(repeating: "x", count: cap) + tail
        let frame = """
            <delegate-notification delegate_id="dlg_cap_line" name="cap-line" kind="report" authority="subagent output">{"kind":"reported","message":"\(line)"}</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(late))
        #expect(!facts.searchText.contains("\u{FFFD}"))
    }

    @Test func aPreviewAtTheCapBoundaryKeepsWholeMultibyteCharacters() throws {
        let cap = jobOutputPageMaxBytes
        let start = "start-boundary-needle-5e6f"
        var tail = "tail-boundary-needle-7a8b"
        let preview = NotificationRowFacts.searchDisplayLimit
        while (preview - tail.utf8.count) % 3 == 0 { tail += "!" }
        let filler = (preview - tail.utf8.count + 2) / 3
        let line = start + String(repeating: "a", count: cap) + String(repeating: "界", count: filler) + tail
        let frame = """
            <delegate-notification delegate_id="dlg_cap_utf8" name="cap-utf8" kind="report" authority="subagent output">{"kind":"reported","message":"\(line)"}</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(line.utf8.count > cap)
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(start))
        #expect(facts.searchText.contains(tail))
        #expect(!facts.searchText.contains("\u{FFFD}"))
    }

    @Test func concernsStaySearchableWhenDeliveredOutputFillsTheCap() throws {
        let cap = jobOutputPageMaxBytes
        let concern = "Bulk replays were not run."
        let message = String(repeating: "m", count: cap)
        let envelope = try String(
            decoding: JSONEncoder().encode(JSONValue.object([
                "message": .string(message),
                "data": .object(["status": .string("completed"), "concerns": .array([.string(concern)])]),
            ])),
            as: UTF8.self)
        let frame = """
            <delegate-notification delegate_id="dlg_1" name="audit" status="completed">\(envelope)</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.concerns == [concern])
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(concern))
    }

    @Test func findCapsAVeryLargeDeliveredOutput() throws {
        let cap = jobOutputPageMaxBytes
        let early = "early-output-needle-7f3a"
        let late = "late-output-needle-9c1b"
        let preview = "final preview line"
        let filler = String(repeating: "x", count: cap)
        let result = try String(
            decoding: JSONEncoder().encode(JSONValue.object([
                "early": .string(early),
                "filler": .string(filler),
                "late": .string(late),
            ])),
            as: UTF8.self)
        let frame = """
            <delegate-notification delegate_id="dlg_cap" name="cap-check" kind="report" authority="subagent output">{"kind":"reported","message":"\(preview)","structured_result":\(result),"structured_result_valid":true}</delegate-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(early))
        #expect(!facts.searchText.contains(late))
        // The line the row shows stays searchable when its output is cut.
        #expect(facts.searchText.contains(preview))
    }
}
