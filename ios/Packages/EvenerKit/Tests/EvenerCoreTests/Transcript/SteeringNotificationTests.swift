import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/steeringNotifications.test.ts
// against the frames the daemon writes (agent/testdata/notificationwire).
// Where the reference compares a card's title, this compares its headline.

private func notifications(_ fragments: [SteeringFragment]) -> [SteeringNotification] {
    fragments.compactMap { fragment in
        if case .notification(let notification) = fragment { return notification }
        return nil
    }
}

@Suite struct SteeringNotificationWireTests {
    let wire: CaseFixture

    init() throws {
        wire = try notificationWire()
    }

    private func parsed(_ name: String) throws -> [SteeringNotification] {
        notifications(parseSteeringNotifications(try wire.item(name).text))
    }

    @Test func noRecordedFrameLeavesMarkupInAnyFragment() {
        for (name, item) in wire.items {
            for fragment in parseSteeringNotifications(item.text) {
                guard case .notification = fragment else {
                    Issue.record("\(name) left a text fragment")
                    continue
                }
            }
        }
    }

    @Test func literalSenderEntitiesSurviveTheRoundTrip() throws {
        let sender = #"& < &lt; &amp; &amp;lt; " > ' &quot; &gt; &#39;"#
        #expect(try parsed("job-literal-entities").first?.excerpt == sender)
        let update = try #require(try parsed("delegate-update-literal-entities").first)
        #expect(update.message == sender)
        #expect(update.name == sender)
        #expect(try parsed("watch-note-literal-entities").first?.prose?.contains("Note: \(sender)") == true)
        #expect(try parsed("watch-note-literal-entities").first?.watchNote == sender)
    }

    @Test func aSubagentsReportParsesItsNameOutcomeAndMessage() throws {
        let all = try parsed("delegate-reported")
        #expect(all.count == 1)
        let report = try #require(all.first)
        #expect(report.source == .delegate)
        #expect(report.headline == .delegateOutcome(.completed))
        #expect(report.tone == .success)
        #expect(report.outcome == .completed)
        #expect(report.delegateId == "dlg_1")
        #expect(report.name == "Fix race in tree settle")
        #expect(report.message == "Done: the settle pass now waits for the drain.\n\nTests: go test ./agent/... passes.")
        #expect(report.structuredResult == nil)
        #expect(report.structuredResultValid == nil)
        #expect(report.rawText == (try wire.item("delegate-reported").text))
    }

    @Test func anUnnamedFailureCarriesItsErrorAndNoRepeatedMessage() throws {
        let failure = try #require(try parsed("delegate-failed-unnamed").first)
        #expect(failure.headline == .delegateOutcome(.failed))
        #expect(failure.tone == .error)
        #expect(failure.outcome == .failed)
        #expect(failure.delegateId == "dlg_2")
        #expect(failure.name == nil)
        #expect(failure.error == "go test exited 1 three times")
        // The message is the head's ending; a body repeating its head is gone.
        #expect(failure.message == nil)
    }

    @Test func stoppedSubagentsReadAsStoppedWithoutMachineryMessages() throws {
        let stopped = try #require(try parsed("delegate-stopped").first)
        #expect(stopped.tone == .warning)
        #expect(stopped.outcome == .stopped)
        #expect(stopped.name == "Check drain ordering")
        #expect(stopped.message == nil)
        for name in ["delegate-stopped-by-parent", "delegate-stopped-by-parent-mid-run"] {
            let parent = try #require(try parsed(name).first)
            #expect(parent.headline == .delegateOutcome(.stopped))
            #expect(parent.message == nil)
        }
    }

    @Test func anExhaustedSubagentFailedAndKeepsItsMessage() throws {
        let exhausted = try #require(try parsed("delegate-exhausted").first)
        #expect(exhausted.headline == .delegateOutcome(.failed))
        #expect(exhausted.outcome == .failed)
        #expect(exhausted.name == "Sweep the flaky tests")
        #expect(exhausted.message == "max_turns exhausted at limit 40")
    }

    @Test func theQuietWatchdogParsesItsSilence() throws {
        let quiet = try #require(try parsed("delegate-quiet").first)
        #expect(quiet.headline == .delegateQuiet)
        #expect(quiet.tone == .neutral)
        #expect(quiet.delegateId == "dlg_1")
        #expect(quiet.quiet == SteeringNotification.Quiet(silence: "10m", lastActivityAt: "2026-09-28T20:01:00Z"))
        #expect(quiet.outcome == nil)
        #expect(quiet.message == nil)
    }

    @Test func anUpdateCarriesTheDelegatesMessageAndNoOutcome() throws {
        let update = try #require(try parsed("delegate-update").first)
        #expect(update.headline == .delegateUpdate)
        #expect(update.tone == .neutral)
        #expect(update.name == "Fix race in tree settle")
        #expect(
            update.message
                == "Which table holds the drain cursor: tree_state or drain_log? I need it before I add the index for seq < head.")
        #expect(update.outcome == nil)
        #expect(update.quiet == nil)
    }

    @Test func jobsParseToTheirOutcomes() throws {
        let completed = try #require(try parsed("job-shell-completed").first)
        #expect(completed.source == .job)
        #expect(completed.outcome == .completed)
        #expect(completed.intent == "Run the agent tests")
        #expect(completed.excerpt.contains("ok  "))
        #expect(completed.transcriptRef == "job:job_7")
        #expect(completed.prose == nil)

        let failed = try #require(try parsed("job-shell-failed").first)
        #expect(failed.headline == .jobEnded(.commandFailed))
        #expect(failed.tone == .error)
        #expect(failed.outcome == .failed)
        #expect(failed.exitCode == 1)

        let killed = try #require(try parsed("job-shell-killed").first)
        #expect(killed.headline == .jobEnded(.commandKilled))
        #expect(killed.outcome == .failed)
        #expect(killed.tone == .error)

        #expect(try parsed("job-shell-cancelled").first?.outcome == .stopped)
        let attention = try #require(try parsed("job-shell-attention").first)
        #expect(attention.outcome == .completed)
        #expect(attention.intent == "Run the settle tests")
    }

    @Test func aPairKeepsBothNotificationsInOrder() throws {
        let pair = try parsed("job-pair")
        #expect(pair.count == 2)
        #expect(pair.first?.source == .job)
        #expect(pair.first?.outcome == .stopped)
        #expect(pair.first?.intent == "Tail the hub log")
        #expect(pair.last?.source == .watch)
        #expect(pair.last?.headline == .timerFired)
        #expect(pair.last?.outcome == nil)
    }

    @Test func aWatchSendIsADeliveryWithNoOutcome() throws {
        let send = try #require(try parsed("job-watch-send").first)
        #expect(send.source == .watchSend)
        #expect(send.headline == .outputMatched(job: "job_7"))
        #expect(send.watchBody == .outputMatched(text: "PASS", job: "job_7"))
        #expect(send.message == "CI finished: 3 checks passed.")
        #expect(send.outcome == nil)
        #expect(send.tone == .neutral)
        let progress = notifications(parseSteeringNotifications(
            #"<job-notification job_id="job_7" event="watch_send" trigger="progress_tick">Still running</job-notification>"#
        )).first
        #expect(progress?.headline == .watchProgress(job: "job_7"))
        #expect(progress?.message == "Still running")

        let frame = notifications(parseSteeringNotifications("""
            <job-notification job_id="job_7" event="watch_send" trigger="output_match: PASS">
            Watch frame
            watch_id: watch_parent_7
            trigger: output_match: PASS
            note: Check the deployment.
              Keep the logs.
            provenance: external
            event:
              kind: communicate
              message: CI finished.
                All checks passed.
            excerpt:
            test integration ... PASS
            </job-notification>
            """)).first
        #expect(frame?.watchBody == .outputMatched(text: "PASS", job: "job_7"))
        #expect(frame?.watchId == "watch_parent_7")
        #expect(frame?.watchNote == "Check the deployment.\nKeep the logs.")
        #expect(frame?.message == "CI finished.\nAll checks passed.")
        #expect(frame?.excerpt == "test integration ... PASS")
    }

    @Test func aMissedWatchDeliveryAndAFiringOnAFailedJobHaveDistinctOutcomes() throws {
        for name in ["job-watch-send-failed", "job-watch-output-dropped", "job-watch-attach-scan-skipped",
                     "job-watch-child-unreachable", "job-watch-runaway-dropped"] {
            let notification = try #require(try parsed(name).first)
            #expect(notification.source == .watch)
            #expect(notification.headline == .watchDeliveryFailed)
            #expect(notification.tone == .warning)
            #expect(notification.outcome == nil)
            #expect(notification.watchTrigger == .deliveryFailed(reason: notification.reason ?? ""))
        }

        let observedJob = try #require(try parsed("job-watch-exit-nonzero").first)
        #expect(observedJob.source == .watch)
        #expect(observedJob.tone == .neutral)
        #expect(observedJob.outcome == nil)
        // The watch delivers how its job ended, so the row can say so.
        #expect(observedJob.headline == .jobEnded(.commandFailed))
        #expect(observedJob.exitCode == 1)

        let failedJob = try #require(try parsed("job-record-child-unreachable-failed").first)
        #expect(failedJob.source == .job)
        #expect(failedJob.tone == .warning)
        #expect(failedJob.outcome == .failed)
    }

    @Test func fragmentsOnlyForASteerCarryingMarkup() throws {
        let text = try wire.item("delegate-reported").text
        #expect(steeringNotificationFragments(text)?.count == 1)
        #expect(steeringNotificationFragments("Remember the open task.") == nil)
        // A truncated frame never parses but is still markup.
        let truncated = String(text.prefix(60))
        #expect(steeringNotificationFragments(truncated) == [.text(truncated)])
        #expect(isNotificationRemnant(truncated))
    }
}

@Suite struct SteeringNotificationRuleTests {
    private func one(_ text: String) -> SteeringNotification? {
        notifications(parseSteeringNotifications(text)).first
    }

    private func packet(_ fields: [String: JSONValue], name: String = "") -> String {
        let json = String(decoding: try! JSONEncoder().encode(JSONValue.object(fields)), as: UTF8.self)
        let nameAttribute = name.isEmpty ? "" : #" name="\#(name)""#
        return #"<delegate-notification delegate_id="dlg_9"\#(nameAttribute)>\#(json)</delegate-notification>"#
    }

    @Test func theBodyDecoderDecodesOnlyLtAndAmpOnce() {
        #expect(
            decodeNotificationEntities("&lt; &amp; &amp;lt; &amp;amp;lt; &quot; &gt; &#39; &#x27;")
                == "< & &lt; &amp;lt; &quot; &gt; &#39; &#x27;")
    }

    @Test func aBarePacketFallsBackToWhatItsKindImplies() {
        let bare = one(packet(["kind": "terminal_error", "message": "stopped by parent"]))
        #expect(bare?.headline == .delegateOutcome(.failed))
        #expect(bare?.outcome == .failed)
        // A stub is never a report.
        #expect(bare?.message == nil)
        #expect(one(packet(["kind": "progress", "message": "x"]))?.outcome == nil)
    }

    @Test func packetOutcomesMapToTheThreeEndings() {
        let cases: [(String, NotificationOutcome?)] = [
            ("completed", .completed), ("failed", .failed), ("exhausted", .failed), ("cancelled", .stopped),
            ("stopped", .stopped), ("timed_out_someday", nil),
        ]
        for (outcome, expected) in cases {
            let parsed = one(packet(["kind": "terminal_error", "message": "x", "metadata": ["outcome": .string(outcome)]]))
            #expect(parsed?.outcome == expected, "\(outcome)")
            #expect(parsed?.headline == .delegateOutcome(expected), "\(outcome)")
        }
    }

    @Test func machineryStubsAreNotAFailedRunsMessage() {
        for stub in ["stopped by parent", "Stopped by the user.", "context canceled"] {
            let stopped = one(packet(["kind": "terminal_error", "message": .string(stub), "metadata": ["outcome": "cancelled"]]))
            #expect(stopped?.message == nil, "\(stub)")
            let reported = one(packet(["kind": "reported", "message": .string(stub), "metadata": ["outcome": "completed"]]))
            #expect(reported?.message == stub, "\(stub)")
        }
    }

    @Test func aReportedEnvelopeUnwrapsToItsMessageAndValidatedResult() {
        let envelope = #"{"message":"Reviewed.","data":{"verdict":"ship"},"artifacts":[]}"#
        let valid = one(
            packet([
                "kind": "reported", "message": .string(envelope), "structured_result": ["verdict": "ship"],
                "structured_result_valid": true,
            ]))
        #expect(valid?.message == "Reviewed.")
        #expect(valid?.structuredResult == ["verdict": "ship"])
        #expect(valid?.structuredResultValid == true)

        let refused = one(
            packet([
                "kind": "reported", "message": .string(envelope), "structured_result_valid": false,
                "structured_result_reason": "schema mismatch",
            ]))
        #expect(refused?.structuredResult == nil)
        #expect(refused?.structuredResultValid == false)
        #expect(refused?.structuredResultReason == "schema mismatch")

        // A no-schema delegate's capture of its whole default envelope
        // unwraps to the envelope's data.
        let captured = one(
            packet([
                "kind": "reported", "message": .string(envelope),
                "structured_result": ["message": "Reviewed.", "data": ["verdict": "ship"], "artifacts": []],
            ]))
        #expect(captured?.structuredResult == ["verdict": "ship"])

        // A present null is a result.
        let null = one(packet(["kind": "reported", "message": "done", "structured_result": .null]))
        #expect(null?.structuredResult == .null)

        // A terminal_error carries no verdict whatever it holds.
        let failed = one(packet(["kind": "terminal_error", "message": "x", "structured_result": ["a": 1]]))
        #expect(failed?.structuredResult == nil)
    }

    @Test func aDelegateBodyThatIsNeitherShapeKeepsItsBody() {
        for body in ["{oops", "[1,2]", "something the daemon wrote"] {
            let parsed = one(#"<delegate-notification delegate_id="dlg_9">\#(body)</delegate-notification>"#)
            #expect(parsed?.source == .delegate)
            #expect(parsed?.delegateId == "dlg_9")
            #expect(parsed?.excerpt == body)
        }
    }

    @Test func onlyRecognizedEnvelopesAreUnwrappedAsTransportJSON() throws {
        let legacy = try #require(one(
            #"<delegate-notification delegate_id="dlg_1" name="audit">{"service":"NEEDLE_SERVICE"}</delegate-notification>"#))
        #expect(legacy.message == nil)
        #expect(NotificationRowFacts(legacy).searchText.contains("NEEDLE_SERVICE"))

        let job = try #require(one("""
            <job-notification job_id="job_1" event="completed" job_type="delegate" status="completed">
            Job job_1 completed. Complete output below.
            excerpt:
            {"service":"NEEDLE_SERVICE"}
            </job-notification>
            """))
        #expect(job.message == nil)
        #expect(NotificationRowFacts(job).searchText.contains("NEEDLE_SERVICE"))

        let recognized = try #require(one(
            #"<delegate-notification delegate_id="dlg_1" name="audit">{"message":"Reviewed.","data":{"verdict":"ship"}}</delegate-notification>"#))
        #expect(recognized.message == "Reviewed.")
        let text = NotificationRowFacts(recognized).searchText
        #expect(text.contains("verdict"))
        #expect(text.contains("ship"))
        #expect(text.components(separatedBy: "Reviewed.").count == 2)
        #expect(!text.contains("\"message\""))
    }

    @Test func aLegacyAttributeFrameKeepsItsStatusAndReasonCode() {
        let parsed = one(
            #"<delegate-notification delegate_id="dlg_2" name="Split the retry loop" status="failed" reason="exit_nonzero"></delegate-notification>"#
        )
        #expect(parsed?.headline == .delegateStatus("failed"))
        #expect(parsed?.outcome == .failed)
        #expect(parsed?.reason == "exit_nonzero")
        #expect(parsed?.error == nil)
    }

    @Test func watchFramesNameWhatTheyFiredOn() {
        func watch(_ attrs: String, _ body: String = "Job job_1 watch.") -> SteeringNotification? {
            one("<job-notification \(attrs)>\n\(body)\n</job-notification>")
        }
        let matched = watch(#"job_id="job_1" event="watch" status="watch" reason="output_match: PASS""#)
        #expect(matched?.headline == .outputMatched(job: "job_1"))
        #expect(matched?.watchTrigger == .outputMatch("PASS"))
        #expect(matched?.tone == .neutral)

        let event = watch(#"job_id="job_1" event="watch" reason="event: tool_call""#)
        #expect(event?.headline == .watchEvent(job: "job_1", event: "tool_call"))
        #expect(event?.watchTrigger == .event("tool_call"))

        let timer = watch(#"job_id="" event="watch" status="watch" reason="after" watch_id="w_1""#, "Timer fired after 300s.\nNote: check CI")
        #expect(timer?.headline == .timerFired)
        #expect(timer?.watchTrigger == .timer(seconds: 300, repeats: false))
        #expect(timer?.watchNote == "check CI")
        #expect(timer?.watchId == "w_1")

        let ended = watch(#"job_id="job_1" event="watch" reason="watch ended: job finished""#)
        #expect(ended?.headline == .watchEnded)

        let failed = watch(#"job_id="job_1" event="watch" reason="watch send failed: closed""#)
        #expect(failed?.headline == .watchDeliveryFailed)
        #expect(failed?.tone == .warning)

        let reminder = watch(#"job_id="" event="watch" reason="long_running_jobs""#, "Jobs still running.")
        #expect(reminder?.headline == .longRunningJobs)
        #expect(reminder?.watchTrigger == nil)

        // A watch id on a completion frame makes it a watch delivery, toned
        // neutral whatever the job's exit, and headed by how the job ended.
        let completion = watch(#"job_id="self" event="completed" status="completed" reason="exit_zero" watch_id="w_2" exit_code="1""#)
        #expect(completion?.source == .watch)
        #expect(completion?.tone == .neutral)
        #expect(completion?.outcome == nil)
        let asAJob = one(#"<job-notification job_id="self" event="completed" status="completed" reason="exit_zero" exit_code="1">x</job-notification>"#)
        #expect(completion?.headline == asAJob?.headline)
        let finished = watch(#"job_id="job_1" event="completed" status="completed" reason="exit_zero" watch_id="w_2" exit_code="0""#)
        #expect(finished?.headline == .jobEnded(.other("completed")))
    }

    @Test func aJobTargetedWatchFireNamesTheFactsItsSentenceIsBuiltFrom() {
        func watch(_ attrs: String, _ body: String = "Job job_1 watch.\nNote: check CI") -> SteeringNotification? {
            one("<job-notification \(attrs)>\n\(body)\n</job-notification>")
        }
        let matched = watch(#"job_id="job_1" event="watch" status="watch" reason="output_match: PASS &amp; ok""#)
        #expect(matched?.watchBody == .outputMatched(text: "PASS & ok", job: "job_1"))
        #expect(matched?.watchNote == "check CI")
        let matchWithContext = watch(
            #"job_id="job_1" event="watch" job_type="watch" description="" status="watch" reason="output_match:     --- FAIL: TestRetryBudget (0.00s)  " intent="" output_bytes="0" watch_id="w_context""#,
            "Job job_1 watch. Output is available through read_transcript(transcript_ref=\"job:job_1\") if needed.\nNote: Verify retries.")
        #expect(matchWithContext?.watchBody == .outputMatched(text: "    --- FAIL: TestRetryBudget (0.00s)  ", job: "job_1"))
        #expect(matchWithContext?.watchTrigger == .outputMatch("    --- FAIL: TestRetryBudget (0.00s)  "))
        #expect(matchWithContext?.watchNote == "Verify retries.")
        #expect(matchWithContext?.excerpt == "")
        let missing = watch(#"job_id="self" event="watch" reason="output_match:""#)
        #expect(missing?.headline == .outputMatched(job: "self"))
        #expect(missing?.watchBody == .outputMatched(text: nil, job: "self"))

        #expect(watch(#"job_id="self" event="watch" reason="event: tool_call""#)?.watchBody
            == .eventTriggered(event: "tool_call", job: "self"))
        let progress = watch(#"job_id="job_1" event="watch" reason="progress_tick" watch_id="w_progress""#)
        #expect(progress?.headline == .watchProgress(job: "job_1"))
        #expect(progress?.watchBody == .progressTick(job: "job_1"))
        #expect(progress?.watchId == "w_progress")

        // A teardown keeps a body that already says why, else names its reason.
        #expect(watch(#"job_id="job_1" event="watch" reason="watch ended: job finished""#)?.watchBody
            == .teardown(reason: "watch ended: job finished"))
        #expect(watch(#"job_id="job_1" event="watch" reason="watch ended: job finished""#, "Watch ended: watch ended: job finished")?
            .watchBody == .prose)

        // Any other reason stands in only for the generic sentence.
        #expect(watch(#"job_id="job_1" event="watch" reason="custom""#)?.watchBody == .reason("custom"))
        #expect(watch(#"job_id="job_1" event="watch" reason="custom""#, "Something specific happened.")?.watchBody == .prose)
        #expect(watch(#"job_id="job_1" event="watch" reason="""#, "Job job_1 watch.")?.watchBody == .prose)
        // The reference keeps the note alone when the reason is blank.
        #expect(watch(#"job_id="job_1" event="watch" reason="""#)?.watchBody == .reason(""))

        // A timer, or any fire with no job, is its own content.
        #expect(watch(#"job_id="" event="watch" reason="after" watch_id="w""#, "Timer fired after 300s.")?.watchBody == .prose)
        #expect(watch(#"job_id="job_1" event="watch" reason="output_match: x""#, "Timer fired after 3s.")?.watchBody == .prose)

        // A completion delivered to a watch, and a plain job, carry no fire.
        #expect(watch(#"job_id="self" event="completed" status="completed" reason="exit_zero" watch_id="w_2""#)?.watchBody == nil)
        #expect(one(#"<job-notification job_id="job_1" status="completed">done</job-notification>"#)?.watchBody == nil)
    }

    @Test func aCompletedJobWithANonzeroExitIsTheCommandsFailure() {
        let parsed = one(#"<job-notification job_id="job_1" event="completed" status="completed" exit_code="2">done</job-notification>"#)
        #expect(parsed?.headline == .jobEnded(.commandFailed))
        #expect(parsed?.outcome == .failed)
        let signalled = one(#"<job-notification job_id="job_1" status="stopped" exit_code="-1">x</job-notification>"#)
        #expect(signalled?.headline == .jobEnded(.other("stopped")))
        #expect(signalled?.tone == .warning)
    }

    @Test func onlyADelegateJobCarriesACommunicateEnvelope() {
        let excerpt = #"{"message":"hi","data":{"status":"completed","concerns":["flaky"]}}"#
        let delegate = one("<job-notification job_id=\"j\" job_type=\"delegate\" status=\"completed\">Done.\nexcerpt:\n\(excerpt)</job-notification>")
        #expect(delegate?.message == "hi")
        #expect(delegate?.concerns == ["flaky"])
        #expect(delegate?.tone == .warning)
        let shell = one("<job-notification job_id=\"j\" job_type=\"shell\" status=\"completed\">Done.\nexcerpt:\n\(excerpt)</job-notification>")
        #expect(shell?.message == nil)
        #expect(shell?.excerpt == excerpt)
    }

    @Test func textBetweenCardsKeepsItsPlace() {
        let fragments = parseSteeringNotifications(
            #"Before.<job-notification job_id="a" status="completed">x</job-notification>Between.<job-notification job_id="b" status="completed">y</job-notification>After."#
        )
        let shape = fragments.map { fragment -> String in
            switch fragment {
            case .text(let text): text
            case .notification(let notification): notification.jobId ?? "?"
            }
        }
        #expect(shape == ["Before.", "a", "Between.", "b", "After."])
    }

    @Test func aHistoricObserverCallbackStillParses() {
        let parsed = one("Observer callback:\nmessage: the build went green")
        #expect(parsed?.source == .observerCallback)
        #expect(parsed?.excerpt == "the build went green")
        let enveloped = one(#"Observer callback:\nmessage: x\noutput: {"message":"ok","data":{"status":"completed"}}"#.replacingOccurrences(of: "\\n", with: "\n"))
        #expect(enveloped?.message == "ok")
        // A callback firing at all is worth noticing.
        #expect(enveloped?.tone == .warning)
    }

    @Test func aMalformedTranscriptRefIsNeverALink() {
        func ref(_ value: String) -> String? {
            one("<job-notification job_id=\"j\" status=\"completed\" transcript_ref=\"\(value)\">x</job-notification>")?
                .transcriptRef
        }
        #expect(ref("job:job_7") == "job:job_7")
        for malformed in ["job:job_7\n", "job:", ":job_7", "job:../x", "job:a b", "job"] {
            #expect(ref(malformed) == nil, "\(malformed.debugDescription)")
        }
    }

    @Test func aFailedNotificationIsFoundAmongFragments() {
        let failed = parseSteeringNotifications(#"<job-notification job_id="a" status="failed">x</job-notification>"#)
        #expect(hasFailedNotification(failed))
        let fine = parseSteeringNotifications(#"<job-notification job_id="a" status="completed">x</job-notification>"#)
        #expect(!hasFailedNotification(fine))
        #expect(!hasFailedNotification(nil))
    }
}
