import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Ports of `sessionAttention.test.ts`, `liveAttention.test.ts`, and
/// `sessionActivity.test.ts`. Assertions are on states, bands, orders, and
/// reasons, never on the words a view would show.
@Suite struct AttentionTests {
    func row(_ ref: String, _ edit: (inout NavigationSessionSummary) -> Void = { _ in }) -> NavigationSessionSummary {
        NavFixture.session(ref) { row in
            row.project = "evener"
            row.live = true
            edit(&row)
        }
    }

    /// 2026-09-26T12:<minutes>:00Z.
    func at(_ minutes: Int) -> String {
        String(format: "2026-09-26T12:%02d:00.000Z", minutes)
    }

    func state(
        _ wire: String, ask: Bool = false, approval: Bool = false, awaiting: Bool = false, children: Bool = false,
        wake: Bool = false, jobs: Bool = false, watches: Bool = false, offline: Bool = false
    ) -> BoardState {
        Attention.state(
            wire,
            AttentionFacts(
                askPending: ask, approvalPending: approval, awaitingAnswer: awaiting, runningChildren: children,
                wakePending: wake, runningJobs: jobs, armedWatches: watches, offline: offline))
    }

    // MARK: sessionAttention.test.ts

    @Test func normalizesTheRawThreadVocabulary() {
        #expect(Attention.normalize("closed") == "ended")
        #expect(Attention.normalize("systemError") == "errored")
        for wire in ["active", "awaiting", "warning", "restartRequired", "errored", "ended", "notLoaded", "idle"] {
            #expect(Attention.normalize(wire) == wire)
        }
        #expect(state("systemError") == state("errored"))
        #expect(state("closed") == state("ended"))
    }

    @Test func followsThePrecedenceOrder() {
        #expect(state("errored") == .failed)
        #expect(state("errored", ask: true, approval: true, children: true) == .failed)
        #expect(state("restartRequired") == .restartNeeded)
        #expect(state("restartRequired", approval: true) == .restartNeeded)
        #expect(state("restartRequired", ask: true) == .restartNeeded)
        #expect(state("ended", approval: true) == .shutDown)
        #expect(state("notLoaded", approval: true) == .shutDown)
        #expect(state("ended", children: true) == .shutDown)
        #expect(state("warning") == .warning)
        #expect(state("warning", approval: true) == .warning)
        #expect(state("warning", ask: true) == .warning)
        #expect(state("warning", children: true) == .working)
        #expect(state("warning", approval: true, children: true) == .warning)
        #expect(state("awaiting", ask: true) == .question)
        #expect(state("awaiting", ask: true, approval: true) == .question)
        #expect(state("awaiting", approval: true) == .approval)
        #expect(state("active", approval: true) == .approval)
        #expect(state("idle", approval: true) == .approval)
        #expect(state("active", ask: true) == .working)
        #expect(state("awaiting") == .idle)
        // A finished turn with a live wake source is waiting, not working:
        // the session itself is done and something else will wake it.
        #expect(state("awaiting", children: true) == .waiting)
        #expect(state("awaiting", wake: true) == .waiting)
        #expect(state("idle", children: true) == .waiting)
        #expect(state("idle", wake: true) == .waiting)
        #expect(state("idle", jobs: true) == .waiting)
        #expect(state("idle", watches: true) == .waiting)
        #expect(state("idle", children: true, wake: true, jobs: true, watches: true) == .waiting)
        // An in-flight turn keeps working, wake facts or not.
        #expect(state("active") == .working)
        #expect(state("active", children: true, wake: true, jobs: true, watches: true) == .working)
        // A nonblocking warning keeps yielding to the live work behind it.
        #expect(state("warning", wake: true) == .working)
        #expect(state("warning", jobs: true) == .working)
        #expect(state("warning", watches: true) == .working)
        // Needs-you states ignore wake facts.
        #expect(state("warning", ask: true, wake: true) == .warning)
        #expect(state("awaiting", awaiting: true, jobs: true) == .awaitingAnswer)
        #expect(state("awaiting", ask: true, watches: true) == .question)
        #expect(state("idle", approval: true, jobs: true) == .approval)
        #expect(state("errored", wake: true) == .failed)
        #expect(state("restartRequired", jobs: true) == .restartNeeded)
        #expect(state("ended", watches: true) == .shutDown)
        #expect(state("notLoaded", wake: true) == .shutDown)
        #expect(state("idle") == .idle)
        #expect(state("") == .idle)
        #expect(state("someFutureState") == .idle)
        // An unknown state with a wake fact is a rest like idle.
        #expect(state("someFutureState", jobs: true) == .waiting)
        #expect(state("active", offline: true) == .shutDown)
        #expect(state("awaiting", ask: true, approval: true, offline: true) == .shutDown)
    }

    @Test func theNeedsYouFamilyIsTheStatesSomeoneMustLookAt() {
        let all: [BoardState] = [
            .failed, .question, .approval, .warning, .restartNeeded, .working, .waiting, .idle, .shutDown,
        ]
        #expect(all.filter(\.needsYou) == [.question, .approval, .warning, .restartNeeded])
    }

    struct ApprovalCase: Decodable {
        let state: String
        let approval_pending: Bool
        let want: String
    }

    // The hub's hubapi.AttentionState test reads this fixture too: a state
    // the hub leaves unescalated is one approvalWaiting refuses.
    @Test func approvalWaitingAgreesWithTheHubsFixture() throws {
        let cases = try JSONDecoder().decode(
            [ApprovalCase].self, from: RepositoryFiles.data("testdata/attention/approval_state.json"))
        #expect(cases.count > 10)
        for item in cases {
            #expect(
                Attention.approvalWaiting(state: item.state, approvalPending: item.approval_pending)
                    == (item.approval_pending && item.want == "awaiting"), "\(item.state)")
        }
    }

    struct NeedsActionCase: Decodable {
        let state: String
        let ask_pending: Bool
        let approval_pending: Bool
        let awaiting_answer: Bool
        let running_children: Bool
        let offline: Bool
        let wake_pending: Bool?
        let running_jobs: Bool?
        let armed_watches: Bool?
        let attention_class: String
    }

    // A class name in the hub's shared fixture this port cannot map fails
    // rather than passing silently.
    func boardStateNamed(_ name: String) -> BoardState? {
        switch name {
        case "failed": .failed
        case "question": .question
        case "approval": .approval
        case "awaitingAnswer": .awaitingAnswer
        case "warning": .warning
        case "restartNeeded": .restartNeeded
        case "working": .working
        case "waiting": .waiting
        case "idle": .idle
        case "shutDown": .shutDown
        default: nil
        }
    }

    // The hub's needs_action fixture holds the cases both sides run
    // (attention_class is this client's display ladder).
    @Test func attentionStateAgreesWithTheHubsNeedsActionFixture() throws {
        let cases = try JSONDecoder().decode(
            [NeedsActionCase].self, from: RepositoryFiles.data("testdata/attention/needs_action.json"))
        #expect(cases.count > 20)
        for item in cases {
            #expect(
                Attention.state(
                    item.state,
                    AttentionFacts(
                        askPending: item.ask_pending,
                        approvalPending: item.approval_pending,
                        awaitingAnswer: item.awaiting_answer,
                        runningChildren: item.running_children,
                        wakePending: item.wake_pending ?? false,
                        runningJobs: item.running_jobs ?? false,
                        armedWatches: item.armed_watches ?? false,
                        offline: item.offline)
                ) == boardStateNamed(item.attention_class), "\(item.state)")
        }
    }

    // MARK: liveAttention.test.ts: a row's state

    @Test func classifiesARow() {
        let cases: [((inout NavigationSessionSummary) -> Void, Bool, BoardState)] = [
            ({ $0.state = "errored" }, false, .failed),
            ({ $0.state = "awaiting"; $0.askPending = true }, true, .question),
            ({ $0.state = "active" }, true, .approval),
            ({ $0.state = "active" }, false, .working),
            ({ $0.state = "awaiting" }, false, .idle),
            ({ $0.state = "idle"; $0.dormant = true }, false, .idle),
            ({ $0.state = "ended" }, false, .shutDown),
            ({ $0.state = "active"; $0.offline = true }, true, .shutDown),
            ({ $0.state = "active"; $0.approvalPending = true }, false, .approval),
            ({ $0.state = "active"; $0.offline = true; $0.approvalPending = true }, false, .shutDown),
            ({ $0.state = "errored"; $0.approvalPending = true }, false, .failed),
            // A rest that owns a wake source is waiting: the hub's own flag,
            // or the job, watch and child counts an older hub already sends.
            ({ $0.state = "idle"; $0.wakePending = true }, false, .waiting),
            ({ $0.state = "idle"; $0.runningJobCount = 1 }, false, .waiting),
            ({ $0.state = "idle"; $0.armedWatchCount = 2 }, false, .waiting),
            ({ $0.state = "awaiting"; $0.wakePending = true }, false, .waiting),
            // A pending approval outranks any wake fact, and an in-flight
            // turn keeps working beside one.
            ({ $0.state = "idle"; $0.wakePending = true }, true, .approval),
            ({ $0.state = "active"; $0.wakePending = true }, false, .working),
            // A nonblocking warning keeps yielding to the live work behind it.
            ({ $0.state = "warning"; $0.runningJobCount = 1 }, false, .working),
            ({ $0.state = "warning"; $0.armedWatchCount = 1 }, false, .working),
        ]
        for (edit, approval, expected) in cases {
            #expect(Attention.boardState(row("s", edit), approval: approval) == expected)
        }
    }

    @Test func onlyTheLiveRootTallyContributesWork() {
        let mixed = NavigationSubagentTally(running: 1, failed: 1, done: 0)
        let cases: [((inout NavigationSessionSummary) -> Void, BoardState)] = [
            ({ $0.subagents = mixed }, .waiting),
            ({ $0.subagents = mixed; $0.state = "awaiting" }, .waiting),
            ({ $0.subagents = mixed; $0.dormant = true }, .waiting),
            ({ $0.subagents = mixed; $0.state = "warning" }, .working),
            ({ $0.subagents = mixed; $0.state = "warning"; $0.askPending = true }, .warning),
            ({ $0.subagents = mixed; $0.live = false }, .idle),
            ({ $0.subagents = mixed; $0.kind = "subagent" }, .idle),
            ({ $0.subagents = mixed; $0.kind = "fork" }, .idle),
            ({ $0.subagents = NavigationSubagentTally(running: 0, failed: 1, done: 1) }, .idle),
            ({ $0.children = [NavFixture.session("child", state: "active")] }, .idle),
        ]
        for (edit, expected) in cases {
            #expect(Attention.boardState(row("s", edit), approval: false) == expected)
        }
    }

    @Test func bandsFollowTheState() {
        #expect(BoardBand.allCases == [.needsYou, .working, .waiting, .idle])
        #expect([BoardState.failed, .question, .approval, .warning, .restartNeeded].allSatisfy { $0.band == .needsYou })
        #expect(BoardState.working.band == .working)
        #expect(BoardState.waiting.band == .waiting)
        #expect(BoardState.idle.band == .idle)
        #expect(BoardState.shutDown.band == nil)
    }

    @Test func anAwaitedReplyWithRunningJobsUsesLiveOrderAlongsideWarnings() {
        let waiting = row("reply") { $0.state = "awaiting"; $0.awaitingAnswer = true; $0.runningJobCount = 2 }
        let warning = row("warning") { $0.state = "warning"; $0.updatedAt = at(1) }
        #expect(bands([warning, waiting]).needsYou.map(\.ref) == ["warning", "reply"])
        #expect(bands([waiting]).needsYou.first?.state == .awaitingAnswer)
        var busy = waiting
        busy.state = "active"
        #expect(bands([busy]).working.map(\.ref) == ["reply"])
        busy.state = "warning"
        #expect(bands([busy]).needsYou.first?.state == .warning)
        var blocked = waiting
        blocked.approvalPending = true
        #expect(bands([blocked]).needsYou.first?.state == .approval)
        blocked.askPending = true
        #expect(bands([blocked]).needsYou.first?.state == .question)
    }

    @Test func aBackgroundWakePreservesOnlyTheSameAwaitedReplyAlert() throws {
        let waiting = row("session") { $0.state = "awaiting"; $0.awaitingAnswer = true }
        var active = waiting
        active.state = "active"

        var tracker = tracker()
        #expect(tracker.update(bands([waiting]), complete: true).raised.isEmpty)
        #expect(tracker.update(bands([active]), complete: true).raised.isEmpty)
        #expect(tracker.holdsAwaitedReply(waiting.ref))
        #expect(tracker.update(bands([waiting]), complete: true).raised.isEmpty)
        active.awaitingAnswer = false
        #expect(tracker.update(bands([active]), complete: true).raised.isEmpty)
        #expect(!tracker.holdsAwaitedReply(waiting.ref))
        active.awaitingAnswer = true
        #expect(tracker.update(bands([active]), complete: true).raised.isEmpty)
        #expect(!tracker.holdsAwaitedReply(waiting.ref))
        #expect(tracker.update(bands([waiting]), complete: true).raised.map(\.state) == [.awaitingAnswer])

        // A background turn ends with a newer turn end; the reply it awaits
        // is the same one.
        var interrupted = waiting
        interrupted.turnEndedAt = at(1)
        interrupted.state = "active"
        #expect(tracker.update(bands([interrupted]), complete: true).raised.isEmpty)
        interrupted.state = "awaiting"
        interrupted.turnEndedAt = at(2)
        let after = tracker.update(bands([interrupted]), complete: true)
        #expect(after.raised.isEmpty && after.ended.isEmpty)
    }

    @Test func aHostThatGoesOfflineKeepsItsRequestsNotification() throws {
        let question = row("session") { $0.state = "awaiting"; $0.askPending = true; $0.turnEndedAt = at(2) }
        var tracker = tracker()
        _ = tracker.update(bands([row("session") { $0.state = "active" }]), complete: true)
        let id = try #require(tracker.update(bands([question]), complete: true).raised.first).id
        var offline = question
        offline.offline = true
        let away = tracker.update(bands([offline]), complete: true)
        #expect(away.ended.isEmpty)
        #expect(tracker.active == [id])
        let back = tracker.update(bands([question]), complete: true)
        #expect(back.raised.isEmpty && back.ended.isEmpty)
    }

    @Test func aRequestOnAHostThatDisconnectsStandsWhileItsRowIsGone() throws {
        let question = row("remote:session") {
            $0.hostId = "remote"; $0.state = "awaiting"; $0.askPending = true; $0.turnEndedAt = at(2)
        }
        var tracker = tracker()
        _ = tracker.update(bands([row("remote:session") { $0.hostId = "remote"; $0.state = "active" }]), complete: true)
        let id = try #require(tracker.update(bands([question]), complete: true).raised.first).id
        // The hub leaves an offline host's sessions out of Live, and can
        // say so before its manifest says the host is offline: while a read
        // is out, a missing session is not yet known to be gone.
        let early = tracker.update(bands([]), complete: true, readsSettled: false)
        #expect(early.ended.isEmpty)
        let away = tracker.update(bands([]), complete: true, offlineHosts: ["remote"])
        #expect(away.ended.isEmpty)
        #expect(tracker.active == [id])
        let back = tracker.update(bands([question]), complete: true)
        #expect(back.raised.isEmpty && back.ended.isEmpty)
    }

    @Test func aStopThePersonReadBeforeItWasMarkedUnreadRaisesNothing() {
        let working = row("session") { $0.state = "active" }
        let stopped = row("session") { $0.state = "idle"; $0.turnEndedAt = at(5) }
        var tracker = tracker()
        _ = tracker.update(bands([working]), complete: true)
        // The turn ends while the person watches it.
        #expect(tracker.update(bands([stopped], seen: { _ in true }), complete: true).raised.isEmpty)
        #expect(tracker.update(bands([stopped]), complete: true).raised.isEmpty)
    }

    /// What can wake a resting session.
    enum WakeSource: CaseIterable, Sendable {
        case children, job, watch, hubFlag

        func arm(_ row: inout NavigationSessionSummary) {
            switch self {
            case .children: row.subagents = NavigationSubagentTally(running: 1, failed: 0, done: 0)
            case .job: row.runningJobCount = 1
            case .watch: row.armedWatchCount = 1
            case .hubFlag: row.wakePending = true
            }
        }
    }

    @Test(arguments: WakeSource.allCases)
    func aTurnThatEndsWaitingRaisesNoStopUntilNothingWillWakeIt(wake: WakeSource) throws {
        let working = row("session") { $0.state = "active" }
        var waiting = row("session") { $0.state = "idle"; $0.turnEndedAt = at(5) }
        wake.arm(&waiting)
        let rested = row("session") { $0.state = "idle"; $0.turnEndedAt = at(5) }
        var tracker = tracker()
        _ = tracker.update(bands([working]), complete: true)
        #expect(bands([waiting]).waiting.first?.state == .waiting)
        #expect(tracker.update(bands([waiting]), complete: true).raised.isEmpty)
        // The wake source spends itself and the session truly rests: the stop
        // is raised now, once.
        let stop = tracker.update(bands([rested]), complete: true)
        #expect(stop.raised.map(\.kind) == [.stopped])
        #expect(stop.raised.first?.state == .idle)
    }

    @Test func anUnreadStopEndsWhenItsSessionRestsWaitingOnAnIncompleteBoard() throws {
        let working = row("session") { $0.state = "active" }
        let stopped = row("session") { $0.state = "idle"; $0.turnEndedAt = at(5) }
        var waiting = stopped
        waiting.runningJobCount = 1
        var tracker = tracker()
        _ = tracker.update(bands([working]), complete: true)
        let stop = tracker.update(bands([stopped]), complete: true)
        #expect(stop.raised.map(\.kind) == [.stopped])
        let id = try #require(stop.raised.first).id
        #expect(bands([waiting]).waiting.map(\.ref) == ["session"])
        // Live has more pages, so only the row loop can end the stop: the
        // missing-session loop leaves a stopped cause alone while incomplete.
        let changes = tracker.update(bands([waiting]), complete: false)
        #expect(changes.ended == [id])
    }

    @Test func aStopRaisedOnceIsNotRaisedAgainByReadingOrPaging() throws {
        let working = row("session") { $0.state = "active" }
        let stopped = row("session") { $0.state = "idle"; $0.turnEndedAt = at(5) }
        let other = row("other") { $0.state = "idle"; $0.turnEndedAt = at(1) }
        var tracker = tracker()
        _ = tracker.update(bands([working, other]), complete: true)

        let stop = tracker.update(bands([stopped, other]), complete: true)
        #expect(stop.raised.map(\.kind) == [.stopped])
        let id = try #require(stop.raised.first).id
        // Read: the stop ends, and marking it unread raises nothing again.
        let read = tracker.update(bands([stopped, other], seen: { $0.ref == stopped.ref }), complete: true)
        #expect(read.ended == [id])
        #expect(tracker.update(bands([stopped, other]), complete: true).raised.isEmpty)
        // A session on a Live page not read yet has not left the Board.
        #expect(tracker.update(bands([other]), complete: false).ended.isEmpty)
        #expect(tracker.update(bands([stopped, other]), complete: true).raised.isEmpty)
        // A Board read whole without it: it left, and coming back is new.
        #expect(tracker.update(bands([other]), complete: true).ended.isEmpty)
        #expect(tracker.update(bands([stopped, other]), complete: true).raised.count == 1)
    }

    @Test func aRecordedCauseOutlivesTheTracker() throws {
        let persistence = InMemoryPersistence()
        let hub = UUID()
        let question = row("session") { $0.state = "awaiting"; $0.askPending = true; $0.turnEndedAt = at(2) }
        var first = SessionEventTracker(hub: hub, persistence: persistence)
        _ = first.update(bands([row("session") { $0.state = "active" }]), complete: true)
        #expect(first.update(bands([question]), complete: true).raised.count == 1)
        first.save(to: persistence)

        var second = SessionEventTracker(hub: hub, persistence: persistence)
        #expect(second.active == first.active)
        #expect(second.update(bands([question]), complete: true).raised.isEmpty)
        var failed = question
        failed.state = "errored"
        failed.askPending = false
        let changes = second.update(bands([failed]), complete: true)
        #expect(changes.raised.map(\.kind) == [.failed])
        #expect(changes.ended == Array(first.active))
    }

    private func tracker() -> SessionEventTracker {
        SessionEventTracker(hub: UUID(), persistence: InMemoryPersistence())
    }

    @Test func approvalsAreInferredFromTheNeedsYouSection() {
        let section = [
            row("a") { $0.state = "awaiting" }, row("b") { $0.state = "warning" },
            row("c") { $0.state = "restartRequired" }, row("d") { $0.state = "errored" },
            row("e") { $0.state = "active" }, row("f") { $0.state = "idle" },
        ]
        #expect(Set(Attention.approvalRows(section).keys) == ["e", "f"])
    }

    // MARK: liveAttention.test.ts: bands

    func bands(
        _ live: [NavigationSessionSummary],
        _ needsYou: [NavigationSessionSummary] = [],
        order: ProjectSessionOrder = .created,
        seen: @escaping (NavigationSessionSummary) -> Bool = { _ in false },
        moved: @escaping (NavigationSessionSummary) -> Bool = { _ in false },
        activity: @escaping (String) -> SessionActivity? = { _ in nil }
    ) -> BoardBands {
        BoardClassifier(needsYouSection: needsYou, isSeen: seen, movedSinceSeen: moved, activity: activity)
            .bands(live: live, needsYou: needsYou, order: order)
    }

    @Test func includesOwnErrorsWhileDelegateFailuresStayOut() {
        let settled = NavigationSubagentTally(running: 0, failed: 3, done: 0)
        let result = bands([
            row("question") { $0.state = "awaiting"; $0.askPending = true; $0.updatedAt = at(1); $0.subagents = settled },
            row("error") { $0.state = "errored"; $0.askPending = true; $0.updatedAt = at(8); $0.subagents = settled },
            row("approval") { $0.state = "active"; $0.approvalPending = true; $0.updatedAt = at(2); $0.subagents = settled },
            row("working") { $0.state = "active"; $0.askPending = true; $0.subagents = settled },
            row("offline") { $0.state = "errored"; $0.offline = true; $0.askPending = true; $0.subagents = settled },
        ])
        #expect(result.needsYou.map(\.ref) == ["error", "approval", "question"])
        #expect(result.needsYou.map(\.state) == [.failed, .approval, .question])
        #expect(result.working.map(\.ref) == ["working"])
    }

    @Test func needsYouUsesTheUpdateWhenAHubOmitsCreationDates() {
        let live = [
            row("f-new") { $0.state = "errored"; $0.updatedAt = at(8) },
            row("f-old") { $0.state = "errored"; $0.updatedAt = at(7) },
            row("q-new") { $0.state = "awaiting"; $0.askPending = true; $0.updatedAt = at(6) },
            row("a") { $0.state = "active"; $0.approvalPending = true; $0.updatedAt = at(5) },
            row("q-old") { $0.state = "awaiting"; $0.askPending = true; $0.updatedAt = at(4) },
            row("w-new") { $0.state = "warning"; $0.updatedAt = at(3) },
            row("r") { $0.state = "restartRequired"; $0.updatedAt = at(2) },
            row("w-old") { $0.state = "warning"; $0.updatedAt = at(1) },
        ]
        #expect(bands(live).needsYou.map(\.ref) == ["f-new", "f-old", "q-new", "a", "q-old", "w-new", "r", "w-old"])
    }

    @Test func aWarningThatAsksKeepsItsMark() {
        let result = bands([
            row("w-plain") { $0.state = "warning"; $0.updatedAt = at(5) },
            row("w-asking") { $0.state = "warning"; $0.askPending = true; $0.updatedAt = at(30) },
        ])
        #expect(result.needsYou.map(\.ref) == ["w-asking", "w-plain"])
        #expect(result.needsYou.first?.state == .warning)
    }

    @Test func aRestartWithAStaleApprovalKeepsItsMarkAndOrder() {
        let result = bands([
            row("r-stale") { $0.state = "restartRequired"; $0.approvalPending = true; $0.updatedAt = at(1) },
            row("q") { $0.state = "awaiting"; $0.askPending = true; $0.updatedAt = at(30) },
            row("r-plain") { $0.state = "restartRequired"; $0.updatedAt = at(5) },
        ])
        #expect(result.needsYou.map(\.ref) == ["q", "r-plain", "r-stale"])
        #expect(result.needsYou.first { $0.ref == "r-stale" }?.state == .restartNeeded)
    }

    @Test func anInferredApprovalKeepsItsLiveOrder() {
        let result = bands(
            [row("w") { $0.state = "warning"; $0.updatedAt = at(30) }, row("inferred") { $0.state = "active"; $0.updatedAt = at(1) }],
            [row("inferred") { $0.state = "active" }])
        #expect(result.needsYou.map(\.ref) == ["w", "inferred"])
        #expect(result.needsYou.last?.state == .approval)
    }

    @Test func ordersIdleAndWorkingNewestFirst() {
        let result = bands(
            [
                row("work-b") { $0.state = "active"; $0.updatedAt = at(1) },
                row("done-old") { $0.updatedAt = at(2) },
                row("work-a") { $0.state = "active"; $0.updatedAt = at(40) },
                row("done-new") { $0.updatedAt = at(50) },
                row("seen-old") { $0.updatedAt = at(3) },
                row("seen-new") { $0.updatedAt = at(4) },
            ],
            seen: { $0.ref.hasPrefix("seen") })
        #expect(result.working.map(\.ref) == ["work-a", "work-b"])
        #expect(result.idle.map(\.ref) == ["done-new", "seen-new", "seen-old", "done-old"])
        #expect(result.idle.map(\.unseen) == [true, false, false, true])
    }

    @Test func liveProjectManagersLeadEveryBandInBothDateOrders() {
        func manager(_ ref: String, state: String = "idle", _ edit: (inout NavigationSessionSummary) -> Void = { _ in })
            -> NavigationSessionSummary
        {
            row(ref) { summary in
                summary.state = state
                summary.manager = true
                summary.projectManager = true
                edit(&summary)
            }
        }
        let needsYou = [
            row("needs-old") { $0.state = "awaiting"; $0.askPending = true; $0.createdAt = at(10); $0.updatedAt = at(30) },
            manager("needs-pm", state: "awaiting") {
                $0.askPending = true; $0.createdAt = at(1); $0.updatedAt = at(2)
            },
            row("needs-new") { $0.state = "awaiting"; $0.askPending = true; $0.createdAt = at(20); $0.updatedAt = at(21) },
        ]
        let live = [
            row("work-old") { $0.state = "active"; $0.createdAt = at(10); $0.updatedAt = at(30) },
            manager("work-pm", state: "active") { $0.createdAt = at(1); $0.updatedAt = at(2) },
            row("work-new") { $0.state = "active"; $0.createdAt = at(20); $0.updatedAt = at(21) },
            row("wait-old") { $0.wakePending = true; $0.createdAt = at(10); $0.updatedAt = at(30) },
            manager("wait-pm") { $0.wakePending = true; $0.createdAt = at(1); $0.updatedAt = at(2) },
            row("wait-new") { $0.wakePending = true; $0.createdAt = at(20); $0.updatedAt = at(21) },
            row("idle-new") { $0.createdAt = at(20); $0.updatedAt = at(21) },
            manager("idle-pm-a") { $0.createdAt = at(2); $0.updatedAt = at(5) },
            manager("idle-pm-b") { $0.createdAt = at(1); $0.updatedAt = at(8) },
            row("idle-old") { $0.createdAt = at(10); $0.updatedAt = at(30) },
        ]

        let created = bands(live, needsYou, order: .created)
        #expect(created.needsYou.map(\.ref) == ["needs-pm", "needs-new", "needs-old"])
        #expect(created.working.map(\.ref) == ["work-pm", "work-new", "work-old"])
        #expect(created.waiting.map(\.ref) == ["wait-pm", "wait-new", "wait-old"])
        #expect(created.idle.map(\.ref) == ["idle-pm-a", "idle-pm-b", "idle-new", "idle-old"])

        let active = bands(live, needsYou, order: .lastActivity)
        #expect(active.needsYou.map(\.ref) == ["needs-pm", "needs-old", "needs-new"])
        #expect(active.working.map(\.ref) == ["work-pm", "work-old", "work-new"])
        #expect(active.waiting.map(\.ref) == ["wait-pm", "wait-old", "wait-new"])
        #expect(active.idle.map(\.ref) == ["idle-pm-b", "idle-pm-a", "idle-old", "idle-new"])
        for band in BoardBand.allCases {
            #expect(created[band].map(\.ref).sorted() == active[band].map(\.ref).sorted())
        }
    }

    @Test @MainActor func splitsAnActiveARestingWakeAndADeadRestIntoWorkingWaitingAndIdle() {
        let result = bands([
            row("active") { $0.state = "active" },
            row("wake") { $0.wakePending = true },
            row("dead"),
        ])
        #expect(result.working.map(\.ref) == ["active"])
        #expect(result.waiting.map(\.ref) == ["wake"])
        #expect(result.idle.map(\.ref) == ["dead"])
        // The order every reader walks: waiting between working and idle.
        #expect(ConversationRefresher.ordered(result).map(\.ref) == ["active", "wake", "dead"])
        #expect(ConversationRefresher.row("wake", in: result)?.ref == "wake")
    }

    /// The rests that will wake, from the hub's wake_pending flag or, against
    /// an older hub, from the counts alone.
    func restsThatWillWake(hubFlag: Bool) -> [NavigationSessionSummary] {
        [
            row("children") {
                $0.subagents = NavigationSubagentTally(running: 2, failed: 0, done: 0)
                $0.wakePending = hubFlag; $0.turnEndedAt = self.at(7)
            },
            row("job") { $0.runningJobCount = 1; $0.wakePending = hubFlag; $0.turnEndedAt = self.at(9) },
            row("watch") { $0.armedWatchCount = 1; $0.wakePending = hubFlag; $0.turnEndedAt = self.at(3) },
            row("finished") {
                $0.state = "awaiting"; $0.runningJobCount = 1; $0.wakePending = hubFlag; $0.turnEndedAt = self.at(5)
            },
        ]
    }

    @Test(arguments: [true, false])
    func filesARestThatWillWakeInItsOwnWaitingBand(hubFlag: Bool) {
        let result = bands(
            [row("dead-new") { $0.turnEndedAt = at(10) }] + restsThatWillWake(hubFlag: hubFlag)
                + [row("dead-old") { $0.turnEndedAt = at(1) }])
        #expect(result.working.isEmpty)
        #expect(result.waiting.map(\.ref) == ["children", "job", "watch", "finished"])
        #expect(result.waiting.allSatisfy { $0.state == .waiting })
        #expect(result.idle.map(\.ref) == ["dead-new", "dead-old"])
        #expect(result.needsYou.isEmpty)
    }

    @Test func onlyARestWaitingOnRunningSubagentsShowsWorkInFlight() {
        let rows = bands(restsThatWillWake(hubFlag: true) + [
            row("turn") { $0.state = "active"; $0.subagents = NavigationSubagentTally(running: 1, failed: 0, done: 0) },
            row("dead"),
        ])
        let all = rows.working + rows.waiting + rows.idle
        #expect(Set(all.filter(\.waitsOnRunningSubagents).map(\.ref)) == ["children"])
    }

    @Test func filesARestTheHubFlagsAsWakingWithNoCountBehindIt() {
        let result = bands([row("flagged") { $0.wakePending = true }])
        #expect(result.working.isEmpty)
        #expect(result.waiting.map(\.ref) == ["flagged"])
        #expect(result.waiting.first?.state == .waiting)
    }

    @Test func aStuckSignalDoesNotReorderWorkOrMoveAWaitingRest() {
        let result = bands(
            [
                row("wait-old") { $0.wakePending = true; $0.turnEndedAt = self.at(2); $0.updatedAt = self.at(20) },
                row("work-a") { $0.state = "active"; $0.updatedAt = self.at(1) },
                row("wait-new") { $0.runningJobCount = 1; $0.turnEndedAt = self.at(8); $0.updatedAt = self.at(9) },
                row("work-b-stuck") { $0.state = "active"; $0.updatedAt = self.at(3) },
                row("work-c") { $0.state = "active"; $0.updatedAt = self.at(4) },
                // A waiting rest the activity read calls stuck still stays
                // in Waiting: its own turn is over.
                row("wait-mid-stuck") { $0.armedWatchCount = 1; $0.turnEndedAt = self.at(5) },
            ],
            activity: { ref in
                ref.hasSuffix("-stuck") ? self.activity(ref, quietFor: SessionActivityRules.stuckAfter) : nil
            })
        #expect(result.working.map(\.ref) == ["work-c", "work-b-stuck", "work-a"])
        #expect(result.waiting.map(\.ref) == ["wait-old", "wait-new", "wait-mid-stuck"])
    }

    @Test func keepsASessionBlockedOnAPersonInNeedsYouWhateverWillWakeIt() {
        func waking(_ edit: @escaping (inout NavigationSessionSummary) -> Void) -> (inout NavigationSessionSummary) -> Void {
            { row in
                row.wakePending = true
                row.runningJobCount = 1
                row.armedWatchCount = 1
                row.subagents = NavigationSubagentTally(running: 3, failed: 0, done: 0)
                edit(&row)
            }
        }
        let result = bands([
            row("question", waking { $0.state = "awaiting"; $0.askPending = true }),
            row("answer", waking { $0.state = "awaiting"; $0.awaitingAnswer = true }),
            row("approval", waking { $0.approvalPending = true }),
            row("restart", waking { $0.state = "restartRequired" }),
            row("failed", waking { $0.state = "errored" }),
        ])
        #expect(Set(result.needsYou.map(\.ref)) == ["question", "answer", "approval", "restart", "failed"])
        #expect(result.working.isEmpty)
        #expect(result.waiting.isEmpty)
        #expect(result.idle.isEmpty)
    }

    @Test func dotsALiveSessionWithAnythingNewAndNothingElse() {
        let result = bands(
            [
                row("work-hub-unseen") { $0.state = "active"; $0.unseen = true; $0.turnEndedAt = at(1) },
                row("work-device-unseen") { $0.state = "active" },
                row("work-moved") { $0.state = "active" },
                row("ask-unseen") { $0.state = "awaiting"; $0.askPending = true },
                row("done-unseen"),
                row("seen-moved"),
                row("never-ran") { $0.dormant = true },
                row("offline-unseen") { $0.offline = true },
                row("seen-work") { $0.state = "active" },
            ],
            seen: { $0.ref.hasPrefix("seen") },
            moved: { $0.ref == "work-moved" || $0.ref == "seen-moved" })
        let dotted = (result.needsYou + result.working + result.waiting + result.idle).filter(\.unseen).map(\.ref).sorted()
        #expect(dotted == ["ask-unseen", "done-unseen", "seen-moved", "work-hub-unseen", "work-moved"])
    }

    @Test func dotsNoSessionThatIsNotLiveOfflineArchivedOrNeverRan() {
        let classifier = BoardClassifier(isSeen: { _ in false }, movedSinceSeen: { _ in true })
        let edits: [(inout NavigationSessionSummary) -> Void] = [
            { $0.state = "ended"; $0.live = false },
            { $0.live = false },
            { $0.offline = true },
            { $0.state = "notLoaded" },
            { $0.dormant = true },
            { $0.state = "active"; $0.archived = true; $0.turnEndedAt = self.at(1) },
        ]
        for edit in edits { #expect(!classifier.row(row("r", edit)).unseen) }
        #expect(classifier.row(row("pinned-live") { $0.state = "active"; $0.turnEndedAt = at(1) }).unseen)
    }

    @Test func anActiveSessionReadsTheHubAlone() {
        let hubSeen = BoardClassifier(isSeen: { _ in true })
        #expect(
            !hubSeen.row(row("asking") { $0.state = "active"; $0.askPending = true; $0.turnEndedAt = at(1); $0.unseen = true })
                .unseen)
        let deviceUnseen = BoardClassifier(isSeen: { _ in false })
        #expect(!deviceUnseen.row(row("approval") { $0.state = "active"; $0.approvalPending = true }).unseen)
    }

    func activity(_ ref: String, running: Int = 0, quietFor: Duration? = nil, intent: String = "") -> SessionActivity {
        SessionActivity(
            ref: ref, minutes: [0, 0, 0, 0, 0, 0, 0], runningSubagents: running,
            quietForMs: quietFor.map { Int($0.components.seconds * 1000) }, latestIntent: intent)
    }

    @Test func stuckSessionsKeepTheirPlaceAmongOtherWorkingSessions() {
        let live = ["work-a", "work-b-stuck", "work-c", "work-d-stuck"].enumerated().map { index, ref in
            row(ref) { $0.state = "active"; $0.updatedAt = self.at(index + 1) }
        }
        let result = bands(
            live,
            activity: { ref in
                ref.hasSuffix("-stuck") ? self.activity(ref, quietFor: SessionActivityRules.stuckAfter) : nil
            })
        #expect(result.working.map(\.ref) == ["work-d-stuck", "work-c", "work-b-stuck", "work-a"])
        #expect(bands(live).working.map(\.ref) == result.working.map(\.ref))
    }

    @Test func turnEndDoesNotOverrideTheLiveOrder() {
        let result = bands(
            [
                row("done-renamed") { $0.updatedAt = at(59); $0.turnEndedAt = at(10); $0.unseen = true },
                row("done-ended") { $0.updatedAt = at(20); $0.turnEndedAt = at(30); $0.unseen = true },
                row("done-older-hub") { $0.updatedAt = at(20) },
                row("seen-renamed") { $0.updatedAt = at(58); $0.turnEndedAt = at(1) },
                row("seen-ended") { $0.updatedAt = at(2); $0.turnEndedAt = at(40) },
                row("seen-garbled") { $0.updatedAt = at(5); $0.turnEndedAt = "not a time" },
                row("f-ended-late") { $0.state = "errored"; $0.updatedAt = at(5); $0.turnEndedAt = at(50) },
                row("f-ended-early") { $0.state = "errored"; $0.updatedAt = at(6); $0.turnEndedAt = at(1) },
            ],
            seen: { $0.ref.hasPrefix("seen") })
        #expect(
            result.idle.map(\.ref) == [
                "done-renamed", "seen-renamed", "done-ended", "done-older-hub", "seen-garbled", "seen-ended",
            ])
        #expect(result.needsYou.map(\.ref) == ["f-ended-early", "f-ended-late"])
    }

    @Test func sortsAMissingOrUnreadableUpdateAsTheOldest() {
        let result = bands([
            row("done-dated") { $0.updatedAt = at(10) },
            row("done-missing"),
            row("done-garbled") { $0.updatedAt = "not a time" },
            row("failed-dated") { $0.state = "errored"; $0.updatedAt = at(10) },
            row("failed-missing") { $0.state = "errored" },
        ])
        #expect(result.idle.map(\.ref) == ["done-dated", "done-missing", "done-garbled"])
        #expect(result.needsYou.map(\.ref) == ["failed-dated", "failed-missing"])
    }

    @Test func showsASessionThatNeedsYouPastTheLoadedLivePages() {
        let result = bands(
            [row("loaded") { $0.state = "active" }], [row("later") { $0.state = "awaiting"; $0.askPending = true }])
        #expect(result.needsYou.map(\.ref) == ["later"])
    }

    @Test func aRowInBothKeepsItsLiveCopy() {
        let result = bands(
            [row("x") { $0.state = "active"; $0.title = "live copy" }], [row("x") { $0.state = "active" }])
        #expect(result.needsYou.count == 1)
        #expect(result.needsYou.first?.state == .approval)
        #expect(result.needsYou.first?.title == "live copy")
    }

    @Test func anImmediateAlertCarriesTheApprovalThatPromotedItsLiveRow() throws {
        let working = row("local:worker") { $0.state = "active"; $0.updatedAt = at(1) }
        var waiting = working
        waiting.updatedAt = at(2)
        waiting.approvalPending = true
        waiting.approvalTool = "write_file"
        waiting.approvalTarget = "/project/README.md"
        var tracker = tracker()
        _ = tracker.update(bands([working]), complete: true)
        let alert = try #require(tracker.update(bands([working], [waiting]), complete: true).raised.first)
        #expect(alert.state == .approval)
        #expect(alert.detail == waiting.approvalTarget)
        #expect(alert.row?.approval == BoardApproval(tool: waiting.approvalTool, target: waiting.approvalTarget))

        var resumed = working
        resumed.updatedAt = at(3)
        let afterResolution = bands([resumed], [waiting])
        #expect(afterResolution.working.first?.ref == resumed.ref)
        #expect(afterResolution.needsYou.isEmpty)
        let resolved = tracker.update(afterResolution, complete: true)
        #expect(resolved.raised.isEmpty)
        #expect(resolved.ended == [alert.id])

        var replacement = working
        replacement.sessionId = "different-instance"
        let reopened = bands([replacement], [waiting])
        #expect(reopened.working.first?.summary.sessionId == replacement.sessionId)
        #expect(reopened.needsYou.isEmpty)
    }

    @Test func liveKeepsUnavailableSessionsAndRestsABackgroundJobAsWaiting() {
        let result = bands([
            row("offline") { $0.state = "active"; $0.offline = true },
            row("unloaded") { $0.state = "notLoaded" },
            row("job") { $0.state = "idle"; $0.runningJobCount = 1 },
            row("warning") { $0.state = "warning"; $0.runningJobCount = 1 },
            row("failed") { $0.state = "errored"; $0.runningJobCount = 1 },
        ])
        #expect(result.idle.map(\.ref) == ["offline", "unloaded"])
        #expect(result.working.map(\.ref) == ["warning"])
        #expect(result.waiting.map(\.ref) == ["job"])
        #expect(result.waiting.first?.state == .waiting)
        #expect(result.needsYou.map(\.ref) == ["failed"])
    }

    // MARK: liveAttention.test.ts: reasons

    func reason(_ row: NavigationSessionSummary, _ read: SessionActivity? = nil, sinceRead: Duration = .zero)
        -> BoardReason?
    {
        BoardClassifier(activity: { _ in read }, sinceRead: sinceRead).row(row).reason
    }

    @Test func eachAttentionStateGivesItsOwnReason() {
        #expect(reason(row("s") { $0.state = "errored" }) == .attention(.failed))
        #expect(reason(row("s") { $0.state = "awaiting"; $0.askPending = true }) == .attention(.question))
        #expect(reason(row("s") { $0.state = "active"; $0.approvalPending = true }) == .attention(.approval))
        #expect(reason(row("s") { $0.state = "warning" }) == .attention(.warning))
        #expect(reason(row("s") { $0.state = "restartRequired" }) == .attention(.restartNeeded))
        #expect(reason(row("s")) == nil)
    }

    @Test func aWaitingRestSaysWhatWillWakeIt() {
        // Subagents lead: a person can watch them finish.
        #expect(
            reason(row("s") {
                $0.wakePending = true
                $0.subagents = NavigationSubagentTally(running: 2)
                $0.runningJobCount = 1
                $0.armedWatchCount = 3
            }) == .runningSubagents(2))
        // Then the running job's intent or command.
        #expect(
            reason(row("s") {
                $0.runningJobCount = 1
                $0.runningJobIntent = "Checking the rail's row tests."
                $0.armedWatchCount = 3
            }) == .jobIntent("Checking the rail's row tests."))
        #expect(
            reason(row("s") { $0.runningJobCount = 1; $0.runningJobCommand = "go test ./agent/..." })
                == .jobCommand("go test ./agent/..."))
        // Then the armed watch count.
        #expect(reason(row("s") { $0.wakePending = true; $0.armedWatchCount = 2 }) == .armedWatches(2))
        // A wake fact the row cannot name says only that it waits.
        #expect(reason(row("s") { $0.wakePending = true }) == nil)
    }

    @Test func aQuotaWaitLeadsWhetherItsResumeIsAheadOrPassed() {
        for resumes in ["2026-09-26T14:00:00Z", "2020-01-01T00:00:00Z"] {
            let waiting = row("s") {
                $0.state = "active"
                $0.failure = NavigationFailure(title: "Usage limit", causeKind: "provider", status: 429, resumesAt: resumes)
            }
            #expect(reason(waiting) == .quotaWait(resumesAt: HubTimestamp.date(resumes)!))
        }
    }

    @Test func aWorkingRowWithoutAReadSaysWhatItCarries() {
        #expect(reason(row("s") { $0.state = "active"; $0.subagents = NavigationSubagentTally(running: 3) }) == .runningSubagents(3))
        let job = row("s") { $0.state = "active"; $0.runningJobCount = 1; $0.runningJobCommand = "go test ./agent/..." }
        #expect(reason(job) == .jobCommand("go test ./agent/..."))
        #expect(reason(row("s") { $0.state = "active"; $0.subagents = NavigationSubagentTally(failed: 1, done: 11) }) == .working)
        var withIntent = job
        withIntent.runningJobIntent = "Checking the rail's row tests."
        #expect(reason(withIntent) == .jobIntent("Checking the rail's row tests."))
    }

    @Test func aWorkingRowReadsTheActivityRead() {
        let working = row("s") { $0.state = "active" }
        let stale = row("s") { $0.state = "active"; $0.subagents = NavigationSubagentTally(running: 1) }
        #expect(reason(stale, activity("s", running: 3)) == .runningSubagents(3))
        // A read of zero running wins over the row's own tally.
        #expect(reason(stale, activity("s")) == .working)
        #expect(reason(working, activity("s", quietFor: SessionActivityRules.quietAfter)) == .quiet(silence: .seconds(180)))
        #expect(reason(working, activity("s", quietFor: SessionActivityRules.stuckAfter)) == .stuck(silence: .seconds(600)))
        // Time since the read counts toward the silence.
        #expect(reason(working, activity("s", quietFor: .seconds(120)), sinceRead: .seconds(60)) == .quiet(silence: .seconds(180)))
        // Never quiet or stuck while a subagent runs.
        #expect(reason(working, activity("s", running: 1, quietFor: .seconds(900))) == .runningSubagents(1))
        let job = row("s") {
            $0.state = "active"
            $0.runningJobCommand = "go test ./agent/..."
            $0.runningJobIntent = "Checking the rail's row tests."
        }
        #expect(reason(job, activity("s", intent: "Fixing it.")) == .intent("Fixing it."))
        #expect(reason(job, activity("s")) == .jobIntent("Checking the rail's row tests."))
        #expect(reason(working, activity("s", intent: "Reading.")) == .intent("Reading."))
    }

    @Test func aRowCarriesItsFacts() {
        let summary = row("s") {
            $0.state = "awaiting"
            $0.askPending = true
            $0.question = NavigationQuestion(text: "Keep or drop?", options: ["Drop", "Keep"], count: 2)
            $0.approvalTool = "write_file"
            $0.approvalTarget = "/tmp/x"
            $0.lastMessage = "Done."
            $0.turnEndedAt = "2026-09-26T11:58:00.123Z"
        }
        let item = BoardClassifier().row(summary)
        #expect(item.question?.count == 2)
        #expect(item.question?.options.count == 2)
        #expect(item.approval == BoardApproval(tool: "write_file", target: "/tmp/x"))
        #expect(item.lastMessage == "Done.")
        #expect(item.turnEndedAt == Date(timeIntervalSince1970: 1_790_423_880.123))
        #expect(BoardClassifier().row(row("plain")).approval == nil)
        #expect(BoardClassifier().row(row("plain")).lastMessage == nil)
    }
}

@Suite struct SessionActivityRulesTests {
    func activity(running: Int = 0, quietForMs: Int? = nil) -> SessionActivity {
        SessionActivity(ref: "s", minutes: [1], runningSubagents: running, quietForMs: quietForMs)
    }

    @Test func quietFromThreeMinutesAndStuckFromTen() {
        #expect(SessionActivityRules.quiet(activity(quietForMs: 179_999), sinceRead: .zero) == nil)
        #expect(SessionActivityRules.quiet(activity(quietForMs: 180_000), sinceRead: .zero) == .quiet(for: .seconds(180)))
        #expect(SessionActivityRules.quiet(activity(quietForMs: 600_000), sinceRead: .zero) == .stuck(for: .seconds(600)))
        #expect(SessionActivityRules.quiet(activity(), sinceRead: .seconds(900)) == nil)
    }

    @Test func stuckNeverWhileASubagentRuns() {
        #expect(SessionActivityRules.isStuck(silence: .seconds(600), runningSubagents: 0))
        #expect(!SessionActivityRules.isStuck(silence: .seconds(600), runningSubagents: 1))
        #expect(SessionActivityRules.quiet(activity(running: 1, quietForMs: 900_000), sinceRead: .zero) == nil)
    }

    @Test func timeSinceTheReadCounts() {
        #expect(SessionActivityRules.quiet(activity(quietForMs: 120_000), sinceRead: .seconds(60)) == .quiet(for: .seconds(180)))
        #expect(SessionActivityRules.quiet(activity(quietForMs: 120_000), sinceRead: .seconds(-60)) == nil)
    }

    @Test func dropsAMalformedSessionNeverTheWholeRead() {
        let good = SessionActivity(ref: "a", minutes: [0, 1, 2], runningSubagents: 0, latestIntent: "Reading.", lastMovedAt: 5)
        let response = ActivityReadResponse(sessions: [
            good,
            SessionActivity(ref: "", minutes: [1], runningSubagents: 0),
            SessionActivity(ref: "b", minutes: [], runningSubagents: 0),
            SessionActivity(ref: "c", minutes: Array(repeating: 0, count: 61), runningSubagents: 0),
            SessionActivity(ref: "d", minutes: [-1], runningSubagents: 0),
            SessionActivity(ref: "e", minutes: [1], runningSubagents: -1),
            SessionActivity(
                ref: "f", minutes: [1], runningSubagents: 0,
                latestIntent: String(repeating: "i", count: SessionActivityRules.maxIntentCodePoints + 1)),
            SessionActivity(
                ref: "g", minutes: [1], runningSubagents: 0,
                latestIntent: String(repeating: "😀", count: SessionActivityRules.maxIntentCodePoints)),
        ])
        #expect(SessionActivityRules.validSessions(response).map(\.ref) == ["a", "g"])
    }
}
