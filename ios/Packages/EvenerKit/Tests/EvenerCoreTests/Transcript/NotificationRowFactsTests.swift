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

    @Test func anOutputMatchShowsTheLineItCaughtFromJustBeforeTheMatch() throws {
        let match = "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)"
        let lead = String(repeating: "dispatch endpoint_07 attempt ", count: 6)
        let frame = """
            <job-notification job_id="job_7" event="watch" status="watch" reason="output_match: \(match)" output_bytes="0" watch_id="watch_1">
            Job job_7 watch.
            excerpt:
            === RUN   TestRetryBudget
            \(lead)\(match)
            ok
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        guard case .output(let line) = facts.evidence else {
            Issue.record("an output match shows no output")
            return
        }
        #expect(line.contains(match))
        #expect(!line.contains("\n"))
        #expect(line.count <= match.count + NotificationRowFacts.matchLeadIn + 1)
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

    @Test func findReadsTheWholeExcerptOfAWatchMatch() throws {
        let match = "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)"
        let frame = """
            <job-notification job_id="job_7" event="watch" status="watch" reason="output_match: \(match)" output_bytes="0" watch_id="watch_1">
            Job job_7 watch.
            excerpt:
            === RUN   TestRetryBudget
            \(match)
            ok
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.contains("=== RUN   TestRetryBudget"))
        #expect(facts.searchText.contains("ok"))
    }

    @Test func findCapsAVeryLargeDeliveredOutput() throws {
        let cap = jobOutputPageMaxBytes
        let early = "early-output-needle-7f3a"
        let late = "late-output-needle-9c1b"
        let preview = "final preview line"
        let filler = String(repeating: "x", count: cap)
        let frame = """
            <job-notification job_id="job_cap" event="completed" job_type="shell" description="Cap check" status="completed" reason="" intent="" output_bytes="\(filler.utf8.count)" exit_code="0">
            Job job_cap completed. Complete output below.
            excerpt:
            \(early)
            \(filler)
            \(late)
            \(preview)
            </job-notification>
            """
        let facts = NotificationRowFacts(try notification(frame))
        #expect(facts.searchText.utf8.count <= cap)
        #expect(facts.searchText.contains(early))
        #expect(!facts.searchText.contains(late))
        // The line the row shows stays searchable when its output is cut.
        #expect(facts.searchText.contains(preview))
    }
}
