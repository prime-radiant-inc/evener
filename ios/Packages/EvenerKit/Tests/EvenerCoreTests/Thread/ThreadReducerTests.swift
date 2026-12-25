import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Translated from appwire-client/typescript/reducer.test.ts: the folds for
/// everything but versioned history (ThreadHistoryTests covers that).
struct ThreadReducerTests {
    typealias K = Kit

    /// A thread read with no snapshot, as reducer.test.ts's testHydrate makes.
    private func plain(
        status: String = "idle",
        activeTurnId: String = "",
        turns: [Turn] = [],
        _ configure: (inout EvenerThread) -> Void = { _ in }
    ) -> ThreadSyncState {
        var response = K.read(turns)
        response.snapshot = nil
        response.thread.status = ThreadStatus(type: status)
        response.thread.evener.activeTurnId = activeTurnId
        configure(&response.thread.evener)
        return K.hydrate(response)
    }

    private func quotaRetry(
        waitStartedAt: UInt = 0,
        resumesAt: Int = 0,
        delayMs: Int = 21_600_000,
        turnId: String = "",
        model: String = ""
    ) -> ThreadNotification {
        .modelRetry(
            ThreadModelRetryParams(
                threadId: K.threadId, ref: K.ref, turnId: turnId, attempt: 1, maxAttempts: 3, delayMs: delayMs,
                errorClass: "quota_exceeded", model: model, groupElapsedMs: 10, attemptCap: 3,
                waitStartedAt: waitStartedAt, resumesAt: resumesAt))
    }

    private func status(_ type: String, activeTurnId: String = "", endedTurnId: String = "") -> ThreadNotification {
        .statusChanged(
            ThreadStatusChangedParams(
                threadId: K.threadId, ref: K.ref, status: ThreadStatus(type: type), activeTurnId: activeTurnId,
                endedTurnId: endedTurnId))
    }

    // MARK: Routing

    @Test func aNotificationForAnotherThreadChangesNothing() {
        let model = plain()
        let other = ThreadNotification.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: "ref_other", name: "x"))
        #expect(model.applying(other) == model)
    }

    @Test func routingMatchesOnRefThenFallsBackToTheThreadId() {
        let byRef = ThreadNotification.nameChanged(ThreadNameChangedParams(threadId: "thr_other", ref: K.ref, name: "x"))
        #expect(byRef.targets(ref: K.ref, threadId: K.threadId))
        let byThread = ThreadNotification.nameChanged(ThreadNameChangedParams(threadId: K.threadId, name: "x"))
        #expect(byThread.targets(ref: K.ref, threadId: K.threadId))
        let neither = ThreadNotification.nameChanged(ThreadNameChangedParams(name: "x"))
        #expect(!neither.targets(ref: K.ref, threadId: K.threadId))
    }

    @Test func aMethodWithNoFoldIsTranscriptShapedAndScalarFramesAreNot() {
        let unknown = ThreadNotification.other(
            method: "evener/thread/somethingNew", routing: ThreadUnsubscribeParams(ref: K.ref))
        #expect(unknown.touchesTranscript)
        #expect(plain().applying(unknown).model.turns == plain().model.turns)
        #expect(!K.status("idle").touchesTranscript)
        #expect(K.updated([]).touchesTranscript)
        let undecodedStatus = ThreadNotification.other(
            method: WireNotification.threadStatusChanged.name, routing: ThreadUnsubscribeParams(ref: K.ref))
        #expect(!undecodedStatus.touchesTranscript)
    }

    // MARK: Thread scalars

    @Test func goalUpdatedReplacesAndExplicitlyClearsTheGoal() {
        let model = plain { $0.goal = GoalState(objective: "old objective", status: "active", iterations: 3) }
        let goal = GoalState(objective: "ship focus sentence", status: "active", iterations: 1)
        let updated = model.applying(
            .goalUpdated(GoalUpdatedParams(threadId: K.threadId, ref: K.ref, goal: goal)), now: K.instant(2000))
        #expect(updated.model.goal == goal)
        #expect(updated.model.lastFrameAt == K.instant(2000))
        let cleared = updated.applying(
            .goalUpdated(GoalUpdatedParams(threadId: K.threadId, ref: K.ref, goal: nil)), now: K.instant(3000))
        #expect(cleared.model.goal == nil)
        #expect(cleared.model.lastFrameAt == K.instant(3000))
    }

    @Test func notesAndUrlsReplaceTheirFieldsAndStampLiveness() {
        let model = plain()
        let notes = model.applying(
            .notesUpdated(NotesUpdatedParams(threadId: K.threadId, ref: K.ref, humanNote: "mine", agentNote: "theirs")),
            now: K.instant(2000))
        #expect(notes.model.humanNote == "mine")
        #expect(notes.model.agentNote == "theirs")
        #expect(notes.model.lastFrameAt == K.instant(2000))
        let url = SessionURL(id: "u1", url: "https://example.test")
        let urls = notes.applying(.urlsUpdated(UrlsUpdatedParams(threadId: K.threadId, ref: K.ref, urls: [url])))
        #expect(urls.model.sessionUrls == [url])
        let cleared = urls.applying(.urlsUpdated(UrlsUpdatedParams(threadId: K.threadId, ref: K.ref)))
        #expect(cleared.model.sessionUrls.isEmpty)
    }

    @Test func statusChangedCarriesCapabilitiesAskPendingAndFailuresAndAbsenceLeavesThemAlone() {
        let model = plain { $0.askPending = true; $0.failedToolCalls = 2 }
        let quiet = model.applying(K.status("idle"))
        #expect(quiet.model.askPending)
        #expect(quiet.model.failedToolCalls == 2)
        #expect(quiet.model.capabilities == model.model.capabilities)
        #expect(quiet.model.capabilitySource == .read)
        var running = K.capabilities
        running.send = false
        let active = model.applying(
            .statusChanged(
                ThreadStatusChangedParams(
                    threadId: K.threadId, ref: K.ref, status: ThreadStatus(type: "active"), failedToolCalls: 0,
                    askPending: false, capabilities: running, activeTurnId: "turn_1")))
        #expect(!active.model.askPending)
        #expect(active.model.failedToolCalls == 0)
        #expect(active.model.capabilities == running)
        #expect(active.model.capabilitySource == .statusFrame)
        #expect(active.model.runningTurnId == "turn_1")
        #expect(active.model.status == ThreadStatus(type: "active"))
    }

    /// The figures a turn moves come with the status, complete, so a phone
    /// that was open through the turn holds what a read returns.
    @Test func aStatusChangeCarriesTheFiguresAReadReturns() {
        func read(_ type: String, _ meters: ThreadMeters) -> ThreadModel {
            plain(status: type) {
                $0.contextPressure = meters.contextPressure
                $0.contextUsed = meters.contextUsed
                $0.contextWindow = meters.contextWindow
                $0.contextAssumed = meters.contextAssumed
                $0.compactionThreshold = meters.compactionThreshold
                $0.usage = meters.usage
                $0.cost = meters.cost
                $0.workMillis = meters.workMillis
                $0.activeTurnStartedAt = meters.activeTurnStartedAt
            }.model
        }
        let before = ThreadMeters(
            contextPressure: 0.5, contextUsed: 50, contextWindow: 100, contextAssumed: true, compactionThreshold: 80,
            usage: EvenerUsage(inputTokens: 1, outputTokens: 1, totalTokens: 2), cost: "~$0.01", workMillis: 10)
        var running = before
        running.activeTurnStartedAt = 1_000_000
        let after = ThreadMeters(
            contextPressure: 0.3, contextUsed: 60, contextWindow: 200,
            usage: EvenerUsage(inputTokens: 7, outputTokens: 5, totalTokens: 12), cost: "~$0.07", workMillis: 40)
        var state = plain { $0.contextUsed = 1 }
        for (type, meters) in [("idle", before), ("active", running), ("idle", after), ("idle", ThreadMeters())] {
            state = state.applying(
                .statusChanged(
                    ThreadStatusChangedParams(
                        threadId: K.threadId, ref: K.ref, status: ThreadStatus(type: type), meters: meters)))
            let model = state.model
            let fresh = read(type, meters)
            #expect(model.contextPressure == fresh.contextPressure)
            #expect(model.contextUsed == fresh.contextUsed)
            #expect(model.contextWindow == fresh.contextWindow)
            #expect(model.contextAssumed == fresh.contextAssumed)
            #expect(model.compactionThreshold == fresh.compactionThreshold)
            #expect(model.usage == fresh.usage)
            #expect(model.cost == fresh.cost)
            #expect(model.workMillis == fresh.workMillis)
            #expect(model.activeTurnStartedAt == fresh.activeTurnStartedAt)
        }
    }

    @Test func aNonActiveStatusClearsTheWorkClockAnchorAndAnActiveOneKeepsIt() {
        let model = plain(status: "active") { $0.activeTurnStartedAt = 1_000_000 }
        #expect(model.model.activeTurnStartedAt == K.instant(1_000_000))
        #expect(model.applying(status("active")).model.activeTurnStartedAt == K.instant(1_000_000))
        #expect(model.applying(status("idle")).model.activeTurnStartedAt == nil)
    }

    @Test func modelChangedReplacesTheReasoningProfileAndContextFigures() {
        let model = plain {
            $0.reasoningEffortLevels = ["low"]
            $0.supportsReasoning = true
            $0.defaultReasoningEffort = "low"
            $0.contextUsed = 50
            $0.contextWindow = 100
            $0.contextPressure = 0.5
        }
        let omitted = model.applying(
            .modelChanged(ThreadModelChangedParams(threadId: K.threadId, ref: K.ref, modelProvider: "p", model: "m")))
        #expect(omitted.model.model == "m")
        #expect(omitted.model.modelProvider == "p")
        #expect(omitted.model.modelProfile == "p")
        #expect(omitted.model.reasoningEffortLevels.isEmpty)
        #expect(!omitted.model.supportsReasoning)
        #expect(omitted.model.defaultReasoningEffort == nil)
        // No window named: the held context figures stand.
        #expect(omitted.model.contextUsed == 50)
        #expect(omitted.model.contextWindow == 100)
        #expect(omitted.model.contextPressure == 0.5)
        let newWindow = model.applying(
            .modelChanged(
                ThreadModelChangedParams(
                    threadId: K.threadId, ref: K.ref, modelProvider: "p", model: "m", contextWindow: 200)))
        // A new window with no usage is a fresh, empty window.
        #expect(newWindow.model.contextWindow == 200)
        #expect(newWindow.model.contextUsed == 0)
        #expect(newWindow.model.contextPressure == 0)
    }

    @Test func reasoningEffortVisionModelAndNameUpdate() {
        let next = plain()
            .applying(
                .reasoningEffortChanged(
                    ThreadReasoningEffortChangedParams(threadId: K.threadId, ref: K.ref, reasoningEffort: "high")))
            .applying(
                .visionModelChanged(ThreadVisionModelChangedParams(threadId: K.threadId, ref: K.ref, visionModel: "v")))
            .applying(.nameChanged(ThreadNameChangedParams(threadId: K.threadId, ref: K.ref, name: "renamed")))
        #expect(next.model.reasoningEffort == "high")
        #expect(next.model.visionModel == "v")
        #expect(next.model.name == "renamed")
    }

    @Test func taskUpdatedDerivesTheRemainingCountOnlyWhenCancelledIsNamed() {
        let model = plain()
        let bare = model.applying(.taskUpdated(TaskUpdatedParams(threadId: K.threadId, ref: K.ref, total: 5, done: 2)))
        #expect(bare.model.tasks == TaskAggregate(total: 5, done: 2))
        let cancelled = model.applying(
            .taskUpdated(TaskUpdatedParams(threadId: K.threadId, ref: K.ref, total: 5, done: 2, cancelled: 1)))
        #expect(cancelled.model.tasks == TaskAggregate(total: 5, done: 2, cancelled: 1, remaining: 2))
        let named = model.applying(
            .taskUpdated(TaskUpdatedParams(threadId: K.threadId, ref: K.ref, total: 5, done: 2, cancelled: 1, remaining: 4)))
        #expect(named.model.tasks?.remaining == 4)
    }

    @Test func taskCountsNoIntCanSubtractDeriveNoRemainingCount() {
        let model = plain()
        for (total, done) in [(Int.min, 1), (-1, Int.max)] {
            let next = model.applying(
                .taskUpdated(TaskUpdatedParams(threadId: K.threadId, ref: K.ref, total: total, done: done, cancelled: 1)))
            #expect(next.model.tasks?.remaining == 0)
        }
    }

    @Test func queueAndProvenanceReplaceTheirState() {
        let queue = QueueState(depth: 1, revision: 2, ids: ["q1"])
        let next = plain()
            .applying(.queueChanged(ThreadQueueChangedParams(threadId: K.threadId, ref: K.ref, queue: queue)))
        #expect(next.model.queue == queue)
        let provenance = ConversationProvenanceState(version: 1, revision: 3, retiredInputs: ["m1"])
        let withProvenance = next.applying(
            .provenanceChanged(
                ConversationProvenanceChangedParams(threadId: K.threadId, ref: K.ref, provenance: provenance)))
        #expect(withProvenance.model.conversationProvenance == provenance)
        // A null provenance leaves the last value told.
        let kept = withProvenance.applying(
            .provenanceChanged(ConversationProvenanceChangedParams(threadId: K.threadId, ref: K.ref)))
        #expect(kept.model.conversationProvenance == provenance)
    }

    @Test func pendingMutationsReplaceTheWholeSet() {
        let steer = PendingMutation(clientMutationId: "steer", method: "turn/steer")
        let told = plain().applying(
            .pendingMutationsChanged(
                PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref, pendingMutations: [steer])))
        #expect(told.model.pendingMutations == [steer])
        let taken = told.applying(
            .pendingMutationsChanged(PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref)))
        #expect(taken.model.pendingMutations.isEmpty)
    }

    private func waiting(_ id: String, _ method: String, place: Int? = nil, state: String = "accepted") -> PendingMutation {
        PendingMutation(
            clientMutationId: id, method: method, executionState: state, turnId: place.map { "turn_m\($0)" } ?? "")
    }

    /// The state each start in `model` shows, by its id.
    private func startStates(_ model: ThreadModel) -> [String: PendingRow.State] {
        let rows = PendingRows(
            queue: model.queue, statusType: model.status.type, pending: [], projected: model.pendingMutations,
            startsBehindParked: model.startsBehindParked)
        let starts = Set(model.pendingMutations.filter { $0.method == "turn/start" }.map(\.clientMutationId))
        return rows.shown.reduce(into: [:]) { states, row in
            if let id = row.clientMutationId, starts.contains(id) { states[id] = row.state }
        }
    }

    @Test func aReadStartBehindSomethingParkedGoesWithTheNextTurn() {
        let queue = QueueState(depth: 1, ids: ["queue_1"])
        let queued = waiting("queued", "turn/queue")
        let start = waiting("start", "turn/start", place: 10)
        func state(_ status: String, _ queue: QueueState, _ pending: [PendingMutation]) -> PendingRow.State? {
            let read = plain(status: status) {
                $0.queue = queue
                $0.pendingMutations = pending
            }
            return startStates(read.model)["start"]
        }
        for status in ["idle", "systemError"] {
            #expect(state(status, queue, [queued, start]) == .nextTurn)
            for method in ["turn/steer", "turn/drainAsSteer", "turn/promoteQueuedAsSteer"] {
                #expect(state(status, QueueState(), [start, waiting("steer", method, place: 9)]) == .nextTurn)
            }
            #expect(state(status, QueueState(), [start]) == .sending)
            // The steer came later, or does not say when, or has its turn.
            #expect(state(status, QueueState(), [start, waiting("steer", "turn/steer", place: 11)]) == .sending)
            #expect(state(status, QueueState(), [start, waiting("steer", "turn/steer")]) == .sending)
            #expect(state(status, QueueState(), [start, waiting("steer", "turn/steer", place: 9, state: "claimed")]) == .sending)
        }
        for status in ["active", "awaiting"] {
            #expect(state(status, queue, [queued, start]) == .sending)
        }
        #expect(state("idle", queue, [queued, waiting("start", "turn/start", place: 10, state: "claimed")]) == .sending)
    }

    @Test func theFramesTellAStartThatBeginsAtOnceFromOneAStopLeftBehindTheQueue() {
        func lists(_ pending: PendingMutation...) -> ThreadNotification {
            .pendingMutationsChanged(
                PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref, pendingMutations: pending))
        }
        let queued = waiting("queued", "turn/queue")
        let start = waiting("start", "turn/start", place: 3)
        let second = waiting("second", "turn/start", place: 5)
        func withQueue(_ status: String) -> ThreadSyncState {
            plain(status: status) {
                $0.queue = QueueState(depth: 1, ids: ["queue_1"])
                $0.pendingMutations = [queued]
            }
        }
        // Accepted at rest: it released the hold and runs first.
        let fresh = withQueue("idle").applying(lists(queued, start))
        #expect(startStates(fresh.model) == ["start": .sending])
        #expect(startStates(fresh.applying(lists(queued, start)).model) == ["start": .sending])

        // A read keeps that while the start waits, and not once a turn took it.
        func read(_ pending: PendingMutation...) -> ThreadModel {
            var next = withQueue("idle").model
            next.pendingMutations = pending
            next.keepWaitingInput(of: fresh.model)
            return next
        }
        #expect(startStates(read(queued, start)) == ["start": .sending])
        #expect(startStates(read(queued, second)) == ["second": .nextTurn])

        // One accepted behind it waits with the queue when a Stop ends its turn.
        let stopped = fresh.applying(lists(queued, start, second)).applying(status("active"))
            .applying(lists(queued, second)).applying(status("idle"))
        #expect(startStates(stopped.model) == ["second": .nextTurn])

        // Accepted during a turn, behind the queue and ahead of it.
        let behind = withQueue("active").applying(lists(queued, start)).applying(status("idle"))
        #expect(startStates(behind.model) == ["start": .nextTurn])
        let ahead = plain(status: "active").applying(lists(start))
            .applying(
                .queueChanged(
                    ThreadQueueChangedParams(
                        threadId: K.threadId, ref: K.ref, queue: QueueState(depth: 1, ids: ["queue_1"]))))
            .applying(lists(queued, start)).applying(status("idle"))
        #expect(startStates(ahead.model) == ["start": .sending])
    }

    @Test func aReadWaitingImageKeepsItsBytesOverTheFramesThatLeaveThemOut() {
        let text = InputItem(type: "text", text: "look")
        let photo = InputItem(type: "image", mediaType: "image/png", name: "shot.png", metadata: ["marker": "1"])
        var read = photo
        read.data = Data([1, 2, 3])
        func frame(_ pending: [PendingMutation]) -> ThreadNotification {
            .pendingMutationsChanged(
                PendingMutationsChangedParams(threadId: K.threadId, ref: K.ref, pendingMutations: pending))
        }
        func message(_ id: String, _ image: InputItem, state: String = "accepted") -> PendingMutation {
            PendingMutation(clientMutationId: id, method: "turn/queue", input: [text, image], executionState: state)
        }
        let held = plain { $0.pendingMutations = [message("photo", read)] }
        let later = message("later", photo)
        let told = held.applying(frame([message("photo", photo), later]))
            .applying(frame([message("photo", photo, state: "claimed"), later]))
        // Another message's image, and another image of this one, get no bytes.
        #expect(told.model.pendingMutations == [message("photo", read, state: "claimed"), later])
        var other = photo
        other.name = "other.png"
        #expect(told.applying(frame([message("photo", other)])).model.pendingMutations == [message("photo", other)])
    }

    // MARK: Escalations

    @Test func escalationRequestedAppendsAndReplacesInPlaceAndResolvedRemovesById() {
        let first = SandboxEscalationRequested(threadId: K.threadId, ref: K.ref, escalationId: "esc_1", tool: "write_file")
        let second = SandboxEscalationRequested(threadId: K.threadId, ref: K.ref, escalationId: "esc_2", tool: "shell")
        var next = plain().applying(.escalationRequested(first), now: K.instant(2000)).applying(.escalationRequested(second))
        #expect(next.model.pendingEscalations.map(\.escalationId) == ["esc_1", "esc_2"])
        var revised = first
        revised.deniedPath = "/etc/passwd"
        next = next.applying(.escalationRequested(revised))
        #expect(next.model.pendingEscalations == [revised, second])
        let resolved = next.applying(
            .escalationResolved(SandboxEscalationResolved(threadId: K.threadId, ref: K.ref, escalationId: "esc_1")),
            now: K.instant(3000))
        #expect(resolved.model.pendingEscalations == [second])
        #expect(resolved.model.lastFrameAt == K.instant(3000))
        let unknown = resolved.applying(
            .escalationResolved(SandboxEscalationResolved(threadId: K.threadId, ref: K.ref, escalationId: "esc_9")),
            now: K.instant(4000))
        #expect(unknown.model.pendingEscalations == [second])
        #expect(unknown.model.lastFrameAt == K.instant(4000))
    }

    // MARK: Jobs and delegates

    @Test func jobFramesStampJobsUpdatedAtAndTreeRevisionsOnlyMoveForward() {
        let job = EvenerJobParams(threadId: K.threadId, ref: K.ref, job: EvenerJobInfo(jobId: "j1"))
        let started = plain().applying(.jobStarted(job), now: K.instant(2000))
        #expect(started.model.jobsUpdatedAt == K.instant(2000))
        #expect(started.model.lastFrameAt == K.instant(2000))
        let tree = started.applying(
            .jobsTreeUpdated(JobsTreeUpdatedParams(threadId: K.threadId, ref: K.ref, revision: 4)), now: K.instant(3000))
        #expect(tree.model.jobsTreeRevision == 4)
        #expect(tree.model.jobsUpdatedAt == K.instant(3000))
        // A tree revision stamps no liveness.
        #expect(tree.model.lastFrameAt == K.instant(2000))
        let stale = tree.applying(
            .jobsTreeUpdated(JobsTreeUpdatedParams(threadId: K.threadId, ref: K.ref, revision: 4)), now: K.instant(4000))
        #expect(stale == tree)
    }

    @Test func delegateUpdatedMergesByRevisionAndActivityByTime() {
        let current = EvenerDelegateInfo(
            delegateId: "dlg_1", status: "running", projectionRevision: 2,
            latestActivityAt: "2026-11-07T14:30:00.000000500Z")
        let model = plain().applying(
            .delegateUpdated(EvenerDelegateParams(threadId: K.threadId, ref: K.ref, delegate: current)))
        #expect(model.model.delegates == [current])
        let lower = EvenerDelegateInfo(
            delegateId: "dlg_1", status: "stale", projectionRevision: 1,
            latestActivityAt: "2026-11-07T14:30:00.000000900Z")
        let merged = model.applying(
            .delegateUpdated(EvenerDelegateParams(threadId: K.threadId, ref: K.ref, delegate: lower)))
        // The lower revision keeps the snapshot, but its later activity wins.
        #expect(merged.model.delegates.first?.status == "running")
        #expect(merged.model.delegates.first?.latestActivityAt == "2026-11-07T14:30:00.000000900Z")
        let higher = EvenerDelegateInfo(delegateId: "dlg_1", status: "done", projectionRevision: 3)
        let replaced = merged.applying(
            .delegateUpdated(EvenerDelegateParams(threadId: K.threadId, ref: K.ref, delegate: higher)))
        #expect(replaced.model.delegates.first?.status == "done")
        #expect(replaced.model.delegates.first?.latestActivityAt == "2026-11-07T14:30:00.000000900Z")
    }

    @Test func activityInstantsFollowRFC3339Nano() {
        #expect(activityAfter("2026-11-07T14:30:01Z", "2026-11-07T14:30:00.999999999Z"))
        // Offsets apply: 15:29:59+01:00 is 14:29:59Z, 15:30:01+01:00 is 14:30:01Z.
        #expect(activityAfter("2026-11-07T14:30:00Z", "2026-11-07T15:29:59+01:00"))
        #expect(!activityAfter("2026-11-07T14:30:00Z", "2026-11-07T15:30:01+01:00"))
        #expect(!activityAfter("not a time", "2026-11-07T14:30:00Z"))
        #expect(!activityAfter("2026-02-31T14:30:00Z", "2026-11-07T14:30:00Z"))
        #expect(activityAfter("2026-11-07T14:30:00Z", " "))
        #expect(!activityAfter(" ", "2026-11-07T14:30:00Z"))
    }

    // MARK: Warnings

    @Test func aWarningMidTurnAppendsAnItemToTheActiveTurnOfAnUnversionedModel() {
        let model = plain(status: "active", activeTurnId: "turn_1", turns: [K.turn("turn_1", 0, status: "inProgress")])
        let first = model.applying(
            .warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "first", code: "c1", title: "T")))
        let second = first.applying(.warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "second")))
        let warnings = second.model.turns[0].items
        #expect(warnings.map(\.id) == ["item_warning_live_turn_1_0", "item_warning_live_turn_1_1"])
        #expect(warnings.map(\.text) == ["first", "second"])
        #expect(warnings[0].warning == ItemWarning(title: "T", code: "c1"))
        #expect(warnings[0].status == "completed")
    }

    @Test func aWarningWithNoActiveTurnOnlyStampsLiveness() {
        let model = plain()
        let next = model.applying(
            .warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "idle")), now: K.instant(2000))
        #expect(next.model.turns == model.model.turns)
        #expect(next.model.lastFrameAt == K.instant(2000))
    }

    @Test func theWarningFoldReadsTheNestedMessageAndFallsBackToTheFrame() throws {
        let nested = WarningFold(
            WarningParams(threadId: K.threadId, ref: K.ref, warning: try JSONValue(encoding: WarningParams(message: "inner"))))
        #expect(nested.text == "inner")
        let bare = WarningFold(WarningParams(threadId: K.threadId, ref: K.ref, warning: .string("bare")))
        #expect(bare.text == "bare")
        let titled = WarningFold(WarningParams(threadId: K.threadId, ref: K.ref, title: "Only a title"))
        #expect(titled.text.isEmpty)
        let blank = WarningFold(WarningParams(threadId: K.threadId, ref: K.ref, source: "  ", title: "\n"))
        #expect(blank.title == nil)
        #expect(blank.source == nil)
        // Neither a message nor a title: the frame itself, so it is visible.
        let raw = WarningFold(WarningParams(threadId: K.threadId, ref: K.ref, warning: .int(42)))
        #expect(raw.text.contains("42"))
        let huge = WarningFold(WarningParams(threadId: K.threadId, ref: K.ref, message: String(repeating: "x", count: 5000)))
        #expect(huge.text.unicodeScalars.count == warningTextLimit)
    }

    // MARK: Retries and usage-limit waits

    @Test func aModelRetryRecordsTheChipAndLeavesLivenessAlone() {
        let model = plain()
        let next = model.applying(
            .modelRetry(
                ThreadModelRetryParams(
                    threadId: K.threadId, ref: K.ref, turnId: "turn_1", attempt: 2, maxAttempts: 5, delayMs: 1000,
                    errorClass: "server_error", statusCode: 503, model: "m", groupElapsedMs: 10, attemptCap: 4)),
            now: K.instant(2000))
        let chip = next.model.modelRetry
        #expect(chip?.attempt == 2)
        #expect(chip?.statusCode == 503)
        #expect(chip?.turnId == "turn_1")
        #expect(chip?.receivedAt == K.instant(2000))
        #expect(next.model.lastFrameAt == model.model.lastFrameAt)
    }

    @Test func aStampedWaitStartInstallsStampAndDeadlineAndItsWakeClearsTheWholeRecord() {
        let resumesAt = 1_800_000_000_000
        var model = plain(status: "active", activeTurnId: "turn_1")
        model = model.applying(quotaRetry(waitStartedAt: 1, resumesAt: resumesAt, turnId: "turn_1"), now: K.instant(2000))
        #expect(model.model.quotaResumesAt == K.instant(resumesAt))
        #expect(model.model.quotaWaitStartedAt == 1)
        #expect(model.model.modelRetry?.receivedAt == K.instant(2000))
        model = model.applying(quotaRetry(waitStartedAt: 1, delayMs: 0, turnId: "turn_1"))
        #expect(model.model.quotaResumesAt == nil)
        #expect(model.model.quotaWaitStartedAt == nil)
        #expect(model.model.quotaWaitEndedStamp == 1)
        #expect(model.model.modelRetry?.delayMs == 0)
    }

    @Test func anOlderStampedWakeDoesNotClearANewerWaitOfTheSameTurn() {
        let deadline = 1_800_000_000_000
        var model = plain(status: "active", activeTurnId: "turn_1")
        model = model.applying(quotaRetry(waitStartedAt: 1, resumesAt: deadline, turnId: "turn_1"))
        model = model.applying(quotaRetry(waitStartedAt: 1, delayMs: 0, turnId: "turn_1"))
        model = model.applying(quotaRetry(waitStartedAt: 2, resumesAt: deadline, turnId: "turn_1"))
        #expect(model.model.quotaWaitStartedAt == 2)
        let stale = model.applying(quotaRetry(waitStartedAt: 1, delayMs: 0, turnId: "turn_1"))
        #expect(stale.model.quotaWaitStartedAt == 2)
        #expect(stale.model.quotaResumesAt == K.instant(deadline))
        let ended = model.applying(quotaRetry(waitStartedAt: 2, delayMs: 0, turnId: "turn_1"))
        #expect(ended.model.quotaWaitStartedAt == nil)
        #expect(ended.model.quotaWaitEndedStamp == 2)
    }

    @Test func anOlderStampedStartDoesNotOverwriteANewerWait() {
        let deadline = 1_800_000_000_000
        let other = 1_800_021_600_000
        var model = plain(status: "active", activeTurnId: "turn_1")
        model = model.applying(quotaRetry(waitStartedAt: 1, resumesAt: deadline, turnId: "turn_1"))
        model = model.applying(quotaRetry(waitStartedAt: 1, delayMs: 0, turnId: "turn_1"))
        model = model.applying(quotaRetry(waitStartedAt: 2, resumesAt: other, turnId: "turn_1", model: "other/model"))
        let regressed = model.applying(
            quotaRetry(waitStartedAt: 1, resumesAt: deadline, turnId: "turn_1", model: "first/model"))
        #expect(regressed.model.quotaWaitStartedAt == 2)
        #expect(regressed.model.quotaResumesAt == K.instant(other))
        #expect(regressed.model.modelRetry?.model == "other/model")
    }

    @Test func aLateStartWhoseStampTheWakeAlreadyEndedCannotRestampAWait() {
        var model = plain(status: "active", activeTurnId: "turn_1")
        model = model.applying(quotaRetry(waitStartedAt: 3, resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        model = model.applying(quotaRetry(waitStartedAt: 3, delayMs: 0, turnId: "turn_1"))
        #expect(model.model.quotaWaitEndedStamp == 3)
        let restamped = model.applying(quotaRetry(waitStartedAt: 2, resumesAt: 1_800_003_600_000, turnId: "turn_1"))
        #expect(restamped.model.quotaWaitStartedAt == nil)
        #expect(restamped.model.quotaResumesAt == nil)
    }

    @Test func anUnstampedStartInstallsNothing() {
        let model = plain(status: "active", activeTurnId: "turn_1")
            .applying(quotaRetry(resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        #expect(model.model.quotaResumesAt == nil)
        #expect(model.model.quotaWaitStartedAt == nil)
        #expect(model.model.modelRetry == nil)
    }

    @Test func anUnstampedWakeEndsOnlyTheWaitItsTurnOwns() {
        let held = plain(status: "active", activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 1, resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        let owned = held.applying(quotaRetry(delayMs: 0, turnId: "turn_1"))
        #expect(owned.model.quotaResumesAt == nil)
        #expect(owned.model.quotaWaitStartedAt == nil)
        let another = plain(status: "active", activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 1, resumesAt: 1_800_000_000_000, turnId: "turn_9"))
            .applying(quotaRetry(delayMs: 0, turnId: "turn_1"))
        #expect(another.model.quotaWaitStartedAt == 1)
    }

    @Test func aReadsStampedWaitHydratesAndALateUnstampedAnnouncementMovesNothing() {
        let model = plain(status: "active", activeTurnId: "turn_1") {
            $0.failure = ThreadFailure(resumesAt: 1_800_000_000_000, waitStartedAt: 1)
        }
        #expect(model.model.quotaWaitStartedAt == 1)
        let next = model.applying(quotaRetry(turnId: "turn_1"))
        #expect(next.model.quotaResumesAt == K.instant(1_800_000_000_000))
        #expect(next.model.quotaWaitStartedAt == 1)
        let unstamped = plain(status: "active") { $0.failure = ThreadFailure(resumesAt: 1_800_000_000_000) }
        #expect(unstamped.model.quotaResumesAt == nil)
    }

    @Test func aTerminalStatusClearsTheEndingTurnsQuotaChipWithItsWait() {
        let model = plain(status: "active", activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 3, resumesAt: 1_800_000_000_000, turnId: "turn_1", model: "wait/model"))
        #expect(model.model.modelRetry?.model == "wait/model")
        let stopped = model.applying(status("idle", endedTurnId: "turn_1"))
        #expect(stopped.model.quotaResumesAt == nil)
        #expect(stopped.model.quotaWaitStartedAt == nil)
        #expect(stopped.model.quotaWaitEndedStamp == 3)
        #expect(stopped.model.modelRetry == nil)
    }

    @Test func aTerminalStatusKeepsAnOrdinaryRetrysZeroDelayProgress() {
        let model = plain(status: "active", activeTurnId: "turn_1")
            .applying(
                .modelRetry(
                    ThreadModelRetryParams(
                        threadId: K.threadId, ref: K.ref, turnId: "turn_1", attempt: 2, maxAttempts: 3, delayMs: 0,
                        errorClass: "server_error", groupElapsedMs: 10_000, attemptCap: 3)))
        let stopped = model.applying(status("idle", endedTurnId: "turn_1"))
        #expect(stopped.model.modelRetry?.delayMs == 0)
        #expect(stopped.model.modelRetry?.errorClass == "server_error")
    }

    @Test func anATurnToBTurnReplacementClearsTheReplacedTurnsChipWithItsWait() {
        var response = K.read([], activeTurnId: "turn_a")
        response.thread.status = ThreadStatus(type: "active")
        let model = K.hydrate(response)
        #expect(model.model.runningTurnId == "turn_a")
        let waiting = model.applying(
            quotaRetry(waitStartedAt: 4, resumesAt: 1_800_000_000_000, turnId: "turn_a", model: "wait/model"))
        let replaced = waiting.applying(status("active", activeTurnId: "turn_b"))
        #expect(replaced.model.quotaResumesAt == nil)
        #expect(replaced.model.quotaWaitStartedAt == nil)
        #expect(replaced.model.quotaWaitEndedStamp == 4)
        #expect(replaced.model.modelRetry == nil)
        #expect(replaced.model.runningTurnId == "turn_b")
    }

    @Test func aWaitFreeReadEndsAHeldStampedWaitAndRecordsItsStamp() {
        let model = K.hydrate([], activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 5, resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        let (issued, generation) = model.issued()
        let next = issued.reading(K.read([], requestGeneration: generation, activeTurnId: "turn_1"))
        #expect(next.model.quotaWaitStartedAt == nil)
        #expect(next.model.quotaResumesAt == nil)
        #expect(next.model.quotaWaitEndedStamp == 5)
        #expect(next.model.modelRetry == nil)
    }

    @Test func aReadNamingANewerWaitAdoptsItAndARestartVoidsHeldStamps() {
        let model = K.hydrate([], activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 5, resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        let (issued, generation) = model.issued()
        var newer = K.read([], requestGeneration: generation, activeTurnId: "turn_1")
        newer.thread.evener.failure = ThreadFailure(resumesAt: 1_800_000_500_000, waitStartedAt: 6)
        let adopted = issued.reading(newer)
        #expect(adopted.model.quotaWaitStartedAt == 6)
        #expect(adopted.model.quotaResumesAt == K.instant(1_800_000_500_000))
        #expect(adopted.model.modelRetry == nil)

        // A restarted daemon numbers its waits from 1 again.
        let ended = model.applying(quotaRetry(waitStartedAt: 5, delayMs: 0, turnId: "turn_1"))
        #expect(ended.model.quotaWaitEndedStamp == 5)
        let (again, next) = ended.issued()
        var restarted = K.read([], bootGeneration: "2", requestGeneration: next, activeTurnId: "turn_1")
        restarted.thread.evener.failure = ThreadFailure(resumesAt: 1_800_000_600_000, waitStartedAt: 1)
        let fresh = again.reading(restarted)
        #expect(fresh.model.quotaWaitStartedAt == 1)
        #expect(fresh.model.quotaWaitEndedStamp == nil)
    }

    @Test func aSavedHistoryFallbackReadKeepsTheHeldWait() {
        let model = K.hydrate([], activeTurnId: "turn_1")
            .applying(quotaRetry(waitStartedAt: 5, resumesAt: 1_800_000_000_000, turnId: "turn_1"))
        let (issued, generation) = model.issued()
        var fallback = K.read([], bootGeneration: BootGeneration.daemonless, requestGeneration: generation)
        fallback.servedFrom = ThreadWireValues.ServedFrom.savedIndex
        fallback.fallbackReason = "live-read-failed"
        let next = issued.reading(fallback)
        #expect(next.model.quotaWaitStartedAt == 5)
        #expect(next.model.modelRetry != nil)
    }

    // MARK: Ephemeral rows

    @Test func aHistoryUpdateThatAdvancesTheSnapshotDropsThePriorLiveFlushRow() {
        let held = K.hydrate(K.read([], length: 1))
        let withFlush = held.applying(
            K.updated(
                [
                    ThreadItem(
                        type: "commandExecution", id: "flushed", position: ThreadItemPosition(entry: 1, item: 0),
                        turnId: "turn_1", toolName: "communicate", ephemeralFlush: true, status: "inProgress",
                        version: 1)
                ], length: 1))
        #expect(withFlush.model.history?.turns.flatMap(\.items).map(\.id).contains("flushed") == true)
        let advanced = withFlush.applying(
            K.updated(
                [
                    ThreadItem(
                        type: "agentMessage", id: "later", position: ThreadItemPosition(entry: 2, item: 0),
                        turnId: "turn_1", text: "later", version: 2)
                ], length: 2))
        let ids = advanced.model.history?.turns.flatMap(\.items).map(\.id) ?? []
        #expect(!ids.contains("flushed"))
        #expect(ids.contains("later"))
    }
}
