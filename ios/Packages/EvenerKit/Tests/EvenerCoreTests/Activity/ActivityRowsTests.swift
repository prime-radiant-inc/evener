import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/sessionActivityPresentation.test.ts,
// stableDelegate.test.ts, delegateDetails.test.ts (timing) and
// mobile-native/src/subagents/subagentModel.test.ts. Word-level cases are
// left to the views.

private func delegate(_ id: String, owner: String, child: String, parent: String = "") -> SessionDelegate {
    var row = activityDelegate(id, childRef: child, ownerRef: owner)
    row.parentDelegateId = parent
    return row
}

private func complete<Row>(_ rows: [Row]) -> ActivityCollection<Row> {
    var collection = ActivityCollection<Row>()
    collection.rows = rows
    collection.complete = true
    collection.context = activityContext()
    return collection
}

private func project(_ delegates: [SessionDelegate], jobs: [JobActivityJob] = []) -> SessionActivityPresentation {
    projectSessionActivity(
        context: activityContext(), delegates: complete(delegates), jobs: complete(jobs), watches: complete([]),
        summaryPending: false
    )
}

private func delegateIds(_ node: ActivitySessionNode) -> [String] {
    node.entries.compactMap { entry in
        if case .delegate(let delegate) = entry { return delegate.delegate.delegateId }
        return nil
    }
}

private func firstDelegate(_ node: ActivitySessionNode?) -> ActivityDelegateNode? {
    node?.entries.lazy.compactMap { entry -> ActivityDelegateNode? in
        if case .delegate(let delegate) = entry { return delegate }
        return nil
    }.first
}

private func countEntries(_ node: ActivitySessionNode) -> Int {
    node.entries.reduce(0) { count, entry in
        if case .delegate(let delegate) = entry { return count + 1 + (delegate.child.map(countEntries) ?? 0) }
        return count + 1
    }
}

@Suite
struct ActivityRowsTests {
    @Test func aRosterRowOnlyOpensAnActualChildOnItsOwnSource() throws {
        let targets = ["remote:child", "", activityRef, "remote:../bad", "local:other", "job:log"]
        let rows = targets.map { delegate("dlg_child", owner: activityRef, child: $0) }
        let root = try #require(project(rows).root)
        let agents = flattenActivity(root).compactMap { entry -> SubagentRow? in
            if case .subagent(let row) = entry { return row }
            return nil
        }
        #expect(agents.compactMap { $0.transcript(in: activityRef) } == ["remote:child"])
    }

    // MARK: Tree

    @Test func orphanDescendantsStayVisibleUntilTheirParentPageArrives() {
        let child = delegate("child", owner: "remote:child", child: "remote:leaf", parent: "parent")
        let first = project([child])
        #expect(first.root.map(delegateIds) == ["child"])
        #expect(!first.complete)
        let parent = delegate("parent", owner: activityRef, child: "remote:child")
        let second = project([child, parent])
        #expect(second.root.map(delegateIds) == ["parent"])
        #expect(firstDelegate(second.root)?.child.map(delegateIds) == ["child"])
        #expect(second.complete)
    }

    @Test func equalDelegateIdsUnderDifferentSourcesStaySeparate() {
        let projected = project([
            delegate("same", owner: activityRef, child: "host-a:child"),
            delegate("same", owner: activityRef, child: "host-b:child"),
            delegate("nested", owner: "host-a:child", child: "host-a:leaf", parent: "same"),
            delegate("nested", owner: "host-b:unrelated", child: "host-b:leaf", parent: "same"),
        ])
        let root = try! #require(projected.root)
        #expect(root.entries.count == 3)
        #expect(countEntries(root) == 4)
        #expect(root.ref == activityRef)
    }

    @Test func deepDescendantsConnectWhenParentsArriveInReverse() {
        let rows = (0..<40).map { level in
            delegate(
                "d\(level)",
                owner: level == 0 ? activityRef : "remote:child-\(level - 1)",
                child: "remote:child-\(level)",
                parent: level == 0 ? "" : "d\(level - 1)"
            )
        }
        let projected = project(rows.reversed())
        let root = try! #require(projected.root)
        #expect(countEntries(root) == 40)
        #expect(root.entries.count == 1)
        #expect(projected.complete)
    }

    @Test func cyclicLineageStaysVisibleAsIncompleteEvidence() {
        let projected = project([
            delegate("a", owner: "remote:b", child: "remote:a", parent: "b"),
            delegate("b", owner: "remote:a", child: "remote:b", parent: "a"),
        ])
        let root = try! #require(projected.root)
        #expect(countEntries(root) == 2)
        #expect(root.entries.count == 2)
        #expect(!projected.complete)
    }

    @Test func shellJobsAttachToTheirActualOwner() {
        var childJob = activityJob("same", ownerRef: "remote:child")
        childJob.ownerSessionId = "child-id"
        childJob.transcriptRef = "remote:output"
        let projected = project(
            [delegate("parent", owner: activityRef, child: "remote:child")],
            jobs: [childJob, activityJob("same")]
        )
        let parent = try! #require(firstDelegate(projected.root))
        #expect(parent.child?.sessionId == "child-id")
        let rows = flattenActivity(try! #require(projected.root))
        let jobs = rows.compactMap { row -> ShellJobRow? in
            if case .job(let job) = row { return job }
            return nil
        }
        #expect(jobs.map(\.ownerRef) == ["remote:child", activityRef])
        #expect(jobs.map(\.job.transcriptRef) == ["remote:output", ""])
        #expect(jobs.map(\.owner) == [.subagent(title: "work"), .coordinator])
    }

    @Test func flatDelegatesCarryHowDeepTheyNest() {
        let projected = project([
            delegate("leaf", owner: "remote:child", child: "remote:leaf", parent: "parent"),
            delegate("parent", owner: activityRef, child: "remote:child"),
            delegate("sibling", owner: activityRef, child: "remote:sibling"),
        ])
        let rows = flattenActivity(try! #require(projected.root)).compactMap { row -> SubagentRow? in
            if case .subagent(let subagent) = row { return subagent }
            return nil
        }
        #expect(rows.map(\.delegateId) == ["parent", "leaf", "sibling"])
        #expect(rows.map(\.depth) == [0, 1, 0])
    }

    @Test func aJobRowSaysWhenItStarted() {
        var unstarted = activityJob("unstarted")
        unstarted.startedAt = ""
        let rows = flattenActivity(try! #require(project([], jobs: [activityJob("started"), unstarted]).root))
        let starts = rows.compactMap { row -> Date?? in
            if case .job(let job) = row { return job.startedAt }
            return nil
        }
        #expect(starts == [Date(timeIntervalSince1970: 1_790_769_600), nil])
    }

    @Test func lineageLinksNestedRowsRespectsRootRefsAndFlagsCycles() {
        let rows = [
            delegate("d1", owner: activityRef, child: "remote:p1"),
            delegate("d2", owner: "remote:p1", child: "remote:p2", parent: "d1"),
            delegate("d3", owner: "scope-alias", child: "remote:p3"),
            delegate("d-collision", owner: "remote:root-alias", child: "scope-alias"),
            delegate("ca", owner: "remote:cb", child: "remote:ca", parent: "cb"),
            delegate("cb", owner: "remote:ca", child: "remote:cb", parent: "ca"),
        ]
        let lineage = resolveDelegateParents(rows, rootRefs: [activityRef, "scope-alias"])
        #expect(lineage.parentOf[0] == nil)
        #expect(lineage.parentOf[1] == 0)
        #expect(lineage.parentOf[2] == nil)
        #expect(lineage.cyclic == [4, 5])
    }

    @Test func nodeCountsSumOwnAndDescendantWork() {
        var failed = delegate("failed", owner: "remote:parent", child: "remote:failed")
        failed.outcome = DelegateOutcome.failed.rawValue
        var running = delegate("parent", owner: activityRef, child: "remote:parent")
        running.terminal = false
        let projected = project([running, failed], jobs: [activityJob("j", ownerRef: "remote:parent")])
        let root = try! #require(projected.root)
        #expect(root.counts.active == 2)
        #expect(root.counts.failed == 1)
        #expect(root.counts.completed == 0)
    }

    @Test func noContextMeansNoTree() {
        let projected = projectSessionActivity(
            context: nil, delegates: complete([]), jobs: complete([]), watches: complete([]), summaryPending: true
        )
        #expect(projected.root == nil)
        #expect(projected.pending)
    }

    // MARK: States

    @Test func aSubagentsStateIsItsOwn() {
        var running = activityDelegate("a", terminal: false)
        #expect(subagentState(running) == .running)
        running.outcome = DelegateOutcome.failed.rawValue
        #expect(subagentState(running) == .running, "a resumed run keeps its old outcome but runs")
        var failed = activityDelegate("b")
        failed.outcome = DelegateOutcome.exhausted.rawValue
        #expect(subagentState(failed) == .failed)
        var done = activityDelegate("c")
        done.outcome = DelegateOutcome.completed.rawValue
        #expect(subagentState(done) == .done)
        var statusOnly = activityDelegate("d")
        statusOnly.status = DelegateRunStatus.failed.rawValue
        #expect(subagentState(statusOnly) == .failed)
    }

    @Test func aStopIsKnownByItsOutcomeOrElseItsStatus() {
        var stopped = activityDelegate("s")
        stopped.outcome = DelegateOutcome.stopped.rawValue
        #expect(endedInStop(stopped))
        var cancelled = activityDelegate("c")
        cancelled.outcome = DelegateOutcome.cancelled.rawValue
        #expect(endedInStop(cancelled))
        var statusOnly = activityDelegate("u")
        statusOnly.status = DelegateRunStatus.cancelled.rawValue
        #expect(endedInStop(statusOnly))
        #expect(!endedInStop(activityDelegate("d")))
        var running = activityDelegate("r", terminal: false)
        running.outcome = DelegateOutcome.stopped.rawValue
        #expect(!endedInStop(running))
    }

    @Test func aShellJobFailsByOutcomeOnceEndedAndByStatusWhileOpen() {
        #expect(shellJobState(activityJob()) == .running)
        var ended = activityJob(status: JobStatus.completed.rawValue)
        #expect(shellJobState(ended) == .done)
        ended.outcome = failedJobOutcome
        #expect(shellJobState(ended) == .failed)
        var open = activityJob()
        open.status = JobStatus.commandExitedNonzero.rawValue
        #expect(shellJobState(open) == .failed)
    }

    @Test func titlesPreferTheNameThenDescriptionThenTheBriefsFirstLineThenTheRef() {
        var row = activityDelegate("worker")
        row.name = "  Navigation observer  "
        #expect(subagentTitle(row) == "Navigation observer")
        row.name = " "
        #expect(subagentTitle(row) == row.description)
        row.description = "  "
        row.task = "\n  Fix the settle race.\nThen report."
        #expect(subagentTitle(row) == "Fix the settle race.")
        row.task = ""
        #expect(subagentTitle(row) == row.childRef)
        var job = activityJob("job-7")
        job.description = ""
        job.command = "\nmake test\nmore"
        #expect(shellJobTitle(job) == "make test")
        job.command = ""
        #expect(shellJobTitle(job) == "job-7")
    }

    @Test func aJobLogsHeadNamesTheCommandOrElseTheJobId() {
        var job = activityJob("job-7")
        job.command = "  make test \n"
        #expect(jobLogSubject(job: job, jobId: "job-7") == JobLogSubject(text: "make test", isCommand: true))
        job.command = " "
        #expect(jobLogSubject(job: job, jobId: "job-7") == JobLogSubject(text: "job-7", isCommand: false))
        // The job's metadata can be outside the jobs loaded; its log still loads.
        #expect(jobLogSubject(job: nil, jobId: "job-9") == JobLogSubject(text: "job-9", isCommand: false))
    }

    // MARK: Flat list

    @Test func delegateTriagePromotesFailedBranchesThroughFinishedAncestors() throws {
        let history = (0..<500).map { delegate("done-\($0)", owner: activityRef, child: "remote:done-\($0)") }
        var running = delegate("running", owner: activityRef, child: "remote:running")
        running.terminal = false
        var parent = delegate("parent", owner: activityRef, child: "remote:parent")
        parent.name = "parent"
        let routineChild = delegate("routine", owner: "remote:parent", child: "remote:routine", parent: "parent")
        var failed = delegate("failed", owner: "remote:parent", child: "remote:failed", parent: "parent")
        failed.outcome = DelegateOutcome.failed.rawValue

        let partial = try #require(project(history + [running, failed]).root)
        #expect(DelegateTriage(partial).priority.map(\.delegateId) == ["failed", "running"])

        let root = try #require(project(history + [running, parent, routineChild, failed]).root)
        let triage = DelegateTriage(root)
        #expect(triage.priority.map(\.delegateId) == ["parent", "failed", "running"])
        #expect(triage.priority[1].depth == 1)
        #expect(triage.priority[1].parentTitle == "parent")
        #expect(triage.finished.count == 501)
        #expect(triage.finished.last?.transcript(in: activityRef) == "remote:routine")
    }

    @Test func theFlatListWalksDepthFirstNamesParentsAndListsEachOnce() {
        var parent = delegate("parent", owner: activityRef, child: "remote:parent")
        parent.name = "Fix race"
        parent.outcome = DelegateOutcome.failed.rawValue
        var nested = delegate("nested", owner: "remote:parent", child: "remote:nested", parent: "parent")
        nested.terminal = false
        let other = delegate("other", owner: activityRef, child: "remote:other")
        let root = try! #require(project([parent, nested, other]).root)
        let rows = flattenActivity(root).compactMap { row -> SubagentRow? in
            if case .subagent(let subagent) = row { return subagent }
            return nil
        }
        #expect(rows.map(\.delegateId) == ["parent", "nested", "other"])
        #expect(rows.map(\.parentTitle) == [nil, "Fix race", nil])
        #expect(rows.map(\.order) == [0, 1, 2])
        #expect(rows.map(\.state) == [.failed, .running, .done])
        #expect(rows[0].active, "a failed parent with running work below it is still active")
        #expect(rows[0].childRef == "remote:parent")
        #expect(rows[1].parentRef == "remote:parent")
    }

    @Test func sectionsPutFailedRunningDoneEachNewestFirst() {
        func row(_ id: String, terminal: Bool, outcome: DelegateOutcome = .completed, started: String = "", ended: String = "") -> SessionDelegate {
            var row = delegate(id, owner: activityRef, child: "remote:\(id)")
            row.terminal = terminal
            row.outcome = terminal ? outcome.rawValue : ""
            row.runStartedAt = started
            row.runEndedAt = ended
            return row
        }
        let rows = [
            row("old failure", terminal: true, outcome: .failed, ended: "2026-09-30T11:30:00Z"),
            row("older run", terminal: false, started: "2026-09-30T11:50:00Z"),
            row("new failure", terminal: true, outcome: .failed, ended: "2026-09-30T11:58:00Z"),
            row("newer run", terminal: false, started: "2026-09-30T11:59:00Z"),
            row("done early", terminal: true, ended: "2026-09-30T11:10:00Z"),
            row("done late", terminal: true, ended: "2026-09-30T11:55:00Z"),
            row("never timed", terminal: false),
        ]
        let flat = flattenActivity(try! #require(project(rows).root))
        let sections = activitySections(flat)
        func ids(_ rows: [ActivityListRow]) -> [String] {
            rows.compactMap { row in
                if case .subagent(let subagent) = row { return subagent.delegateId }
                return nil
            }
        }
        #expect(ids(sections[.failed] ?? []) == ["new failure", "old failure"])
        #expect(ids(sections[.running] ?? []) == ["newer run", "older run", "never timed"])
        #expect(ids(sections[.done] ?? []) == ["done late", "done early"])
        let ordered = orderedActivitySections(flat)
        #expect(ordered.map(\.state) == [.failed, .running, .done])
        #expect(ordered.map { ids($0.rows) } == [
            ["new failure", "old failure"], ["newer run", "older run", "never timed"], ["done late", "done early"],
        ])
    }

    @Test func everySectionIsPresentInOrderEvenWhenEmpty() {
        #expect(orderedActivitySections([]).map(\.state) == [.failed, .running, .done])
        #expect(orderedActivitySections([]).map(\.rows.count) == [0, 0, 0])
    }

    @Test func flatRowIdsAreUniqueForEveryRowTheStoreCanHold() {
        let projected = project(
            [
                delegate("same", owner: activityRef, child: "host-a:child"),
                delegate("same", owner: activityRef, child: "host-b:child"),
            ],
            jobs: [activityJob("shell", ownerRef: "host-a:child"), activityJob("shell", ownerRef: "host-b:child")]
        )
        let rows = flattenActivity(try! #require(projected.root))
        let subagents = rows.compactMap { row -> SubagentRow? in
            if case .subagent(let subagent) = row { return subagent }
            return nil
        }
        let jobs = rows.compactMap { row -> ShellJobRow? in
            if case .job(let job) = row { return job }
            return nil
        }
        #expect(subagents.count == 2)
        #expect(jobs.count == 2)
        #expect(Set(subagents.map(\.id)).count == 2)
        #expect(Set(jobs.map(\.id)).count == 2)
        #expect(Set(rows.map(\.id)).count == 4)
        #expect(subagents.map(\.delegateId) == ["same", "same"])
    }

    @Test func theDrainHoldGatesTheWaitCounts() {
        var row = activityDelegate(terminal: false)
        row.runningJobCount = 2
        row.runningSubagentCount = 3
        let unheld = SubagentRow(title: "", state: .running, stopped: false, active: true, delegate: row, order: 0)
        #expect(unheld.heldByJobs == 0)
        #expect(unheld.heldBySubagents == 0)
        row.drainHeldByJobs = true
        row.drainHeldBySubagents = true
        var held = unheld
        held.delegate = row
        #expect(held.heldByJobs == 2)
        #expect(held.heldBySubagents == 3)
        row.terminal = true
        held.delegate = row
        #expect(held.heldByJobs == 0)
    }

    @Test func tallyAddsKnownCountsAndIsUnknownWhileAnyIs() {
        let counts = SessionActivityCounts(known: true, total: 501, active: 400, failed: 20, completed: 81)
        let tally = ActivityTally(counts, SessionActivityCounts(known: true, total: 2, active: 1, failed: 1))
        #expect(tally?.total == 503)
        #expect(tally?.running == 401)
        #expect(tally?.failed == 21)
        #expect(tally?.done == 81)
        var unknown = counts
        unknown.known = false
        #expect(ActivityTally(counts, unknown) == nil)
    }

    @Test func recordedOutcomesReadAsFailedDoneAndStopped() throws {
        let response = try recordedOutcomes().delegatesResponse
        var delegates = ActivityCollection<SessionDelegate>()
        delegates.rows = response.delegates
        delegates.complete = true
        let projected = projectSessionActivity(
            context: response.context, delegates: delegates, jobs: complete([]), watches: complete([]),
            summaryPending: false
        )
        let rows = flattenActivity(try #require(projected.root)).compactMap { row -> SubagentRow? in
            if case .subagent(let subagent) = row { return subagent }
            return nil
        }
        let byId = Dictionary(uniqueKeysWithValues: rows.map { ($0.delegateId, $0) })
        #expect(byId["dlg_failed"]?.state == .failed)
        #expect(byId["dlg_reported"]?.state == .done)
        #expect(byId["dlg_reported"]?.stopped == false)
        #expect(byId["dlg_stopped"]?.state == .done)
        #expect(byId["dlg_stopped"]?.stopped == true)
        #expect(byId["dlg_reported"]?.delegate.reportPreview.isEmpty == false)
        #expect(rows.allSatisfy { $0.parentRef == response.context.ref })
    }

    @Test func recordedResumedRunReadsAsRunningAndActive() throws {
        let response = try recordedOutcomes().resumedOpenDelegatesResponse
        let rows = response.delegates.map(subagentState)
        let reported = try #require(response.delegates.firstIndex { $0.delegateId == "dlg_reported" })
        #expect(rows[reported] == .running)
    }

    // MARK: Watches

    @Test func watchRowsKeepReceiverIdentityAndParsedDeliveries() {
        let watch = SessionWatch(
            ownerRef: "remote:receiver", sourceRef: "remote:producer", receiverRef: "remote:receiver", state: .unknown,
            watch: EvenerWatchInfo(
                id: "watch-1", note: "  ", deliveries: 2,
                deliveryTimes: ["2026-09-30T12:00:00Z", "invalid", "2026-09-30T11:59:00Z"],
                createdAt: "2026-09-30T11:58:00Z"
            )
        )
        let row = WatchRow(watch)
        #expect(row.note == nil)
        #expect(!row.armed)
        #expect(row.deliveryTimes.count == 2)
        #expect(row.deliveryTimes.first! < row.deliveryTimes.last!)
        #expect(row.createdAt != nil)
        #expect(row.id != WatchRow(SessionWatch(receiverRef: "remote:other", watch: watch.watch)).id)
    }

    @Test func watchSubjectNamesWhatIsWatchedNeverTheWatchId() {
        func subject(_ info: EvenerWatchInfo, jobs: [JobActivityJob] = [], delegates: [SessionDelegate] = []) -> WatchSubject {
            WatchRow(SessionWatch(watch: info), jobs: jobs, delegates: delegates).subject
        }
        let job = JobActivityJob(jobId: "job_1", description: "Run the tests", command: "go test")
        let agent = SessionDelegate(name: "Reviewer", delegateId: "dlg_1")
        #expect(subject(EvenerWatchInfo(id: "w", source: "job_1"), jobs: [job]) == .job(title: "Run the tests"))
        #expect(subject(EvenerWatchInfo(id: "w", source: "dlg_1"), delegates: [agent]) == .agent(title: "Reviewer"))
        #expect(subject(EvenerWatchInfo(id: "w", source: "job_gone")) == .unlistedJobOrAgent)
        #expect(subject(EvenerWatchInfo(id: "w", source: "self")) == .thisSession)
        #expect(subject(EvenerWatchInfo(id: "w", source: "parent")) == .parentSession)
        #expect(subject(EvenerWatchInfo(id: "w", target: "self")) == .thisSession)
        #expect(subject(EvenerWatchInfo(id: "w")) == .unknown)
    }

    @Test func watchNoteIsTrimmedAndBlankMeansNone() {
        #expect(WatchRow(SessionWatch(watch: EvenerWatchInfo(id: "w", note: "  Tell me  "))).note == "Tell me")
        #expect(WatchRow(SessionWatch(watch: EvenerWatchInfo(id: "w", note: " \n"))).note == nil)
    }
}

@Suite
struct DelegateFactsTests {
    @Test func activityInstantsOrderLikeTheProjector() throws {
        let a = try #require(activityInstant("2026-09-30T12:00:00.000000001Z"))
        let b = try #require(activityInstant("2026-09-30T12:00:00.000000002Z"))
        #expect(a < b)
        let offset = try #require(activityInstant("2026-09-30T14:00:00+02:00"))
        #expect(offset == activityInstant("2026-09-30T12:00:00Z"))
        for bad in ["2026-02-31T00:00:00Z", "2026-09-30T12:00:60Z", "2026-09-30 12:00:00Z", "2026-13-01T00:00:00Z", ""] {
            #expect(activityInstant(bad) == nil, "\(bad)")
        }
    }

    @Test func activityAfterTreatsBlanksAndUnparseablesAsTheProjectorDoes() {
        #expect(!activityAfter("", "2026-09-30T12:00:00Z"))
        #expect(activityAfter("2026-09-30T12:00:00Z", " "))
        #expect(!activityAfter("garbage", "2026-09-30T12:00:00Z"))
        #expect(activityAfter("2026-09-30T12:00:01Z", "2026-09-30T12:00:00Z"))
        #expect(!activityAfter("2026-09-30T12:00:00Z", "2026-09-30T12:00:00Z"))
    }

    @Test func theJoinTakesTheWinnersFieldsAndTheLaterActivity() {
        var newer = activityDelegate(revision: 3)
        newer.latestActivityAt = "2026-09-30T12:00:00Z"
        var older = activityDelegate(revision: 2, terminal: false)
        older.latestActivityAt = "2026-09-30T12:00:05Z"
        let joined = joinDelegateState(older, newer, incomingWins: false)
        #expect(joined.projectionRevision == 3)
        #expect(joined.latestActivityAt == "2026-09-30T12:00:05Z")
        let kept = joinDelegateState(newer, older, incomingWins: true)
        #expect(kept.latestActivityAt == "2026-09-30T12:00:05Z")
    }

    @Test func runningTimingIsLiveAndQuietOnlyWithActivityEvidence() {
        var row = activityDelegate(terminal: false)
        row.runStartedAt = "2026-09-07T00:00:00Z"
        let now = hubDate("2026-09-07T00:00:30Z")!
        let noEvidence = delegateTiming(row, now: now)
        #expect(noEvidence.duration == .seconds(30))
        #expect(noEvidence.quietFor == nil)
        row.latestActivityAt = "2026-09-07T00:00:10Z"
        #expect(delegateTiming(row, now: now).quietFor == .seconds(20))
        row.latestActivityAt = "not a time"
        #expect(delegateTiming(row, now: now).quietFor == .seconds(30), "an unreadable activity falls back to the start")
    }

    @Test func terminalTimingTrustsTheRunWindowOnly() {
        var row = activityDelegate()
        row.runStartedAt = "2026-09-07T00:00:00Z"
        row.runEndedAt = "2026-09-07T00:01:00Z"
        let timing = delegateTiming(row, now: hubDate("2026-09-08T00:00:00Z")!)
        #expect(timing.duration == .seconds(60))
        #expect(timing.endedAt != nil)
        #expect(timing.quietFor == nil)
        row.runEndedAt = "2026-09-06T00:00:00Z"
        #expect(delegateTiming(row, now: Date()).duration == nil)
        var resumed = row
        resumed.terminal = false
        #expect(delegateTiming(resumed, now: Date()).endedAt == nil)
    }

    @Test func hubDatesReadWithAndWithoutFractions() {
        #expect(hubDate("2026-09-07T00:00:00Z") != nil)
        #expect(hubDate("2026-09-07T00:00:00.123Z") != nil)
        #expect(hubDate("") == nil)
    }
}

/// A watch's card in the transcript and its row in Overview name what the
/// watch watches with one answer: the session's activity resolves a watch's
/// source the way a watch row does.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct WatchSubjectTests {
    let hub = activityHub()
    let demand = HeldDemand()

    @Test func theSessionResolvesASourceAsAWatchRowDoes() async {
        var described = activityJob("job_described")
        described.description = "Count 1 to 200, one number per line"
        described.command = "for i in $(seq 1 200); do echo $i; sleep 1; done"
        var commandOnly = activityJob("job_command")
        commandOnly.description = " "
        commandOnly.command = "make test\nmake lint"
        var bare = activityJob("job_bare")
        bare.description = ""
        bare.command = "\n"
        hub.on(.evenerThreadJobsList) { _ in jobsPage([described, commandOnly, bare]) }
        let store = SessionActivityStore(
            hub: hub, subscriptions: FakeSubscriptions(), ref: activityRef, scope: .session, clock: ManualClock())
        store.start()
        demand.keep(store.observe(.jobs))
        await eventually { store.jobs.complete && !store.jobs.read.loading }

        #expect(store.watchSubject("job_described") == .job(title: described.description))
        #expect(store.watchSubject("job_command") == .job(title: "make test"))
        #expect(store.watchSubject("job_unknown") == .unlistedJobOrAgent)
        for source in ["job_described", "job_command", "job_bare", "job_unknown", "self", "parent", ""] {
            let row = WatchRow(
                SessionWatch(watch: EvenerWatchInfo(id: "w", source: source)),
                jobs: store.jobs.rows, delegates: store.delegates.rows)
            #expect(store.watchSubject(source) == row.subject, "\(source)")
        }
    }
}
