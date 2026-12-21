import AppWireTypes
@testable import EvenerCore
import Foundation
import Testing

@Suite struct InlineAgentTests {
    @Test @MainActor func aRecordedReportWithoutARefFindsItsChildThroughTheSessionRoster() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let router = harness.app.router
        router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        // The rows are projected a task after the model lands.
        await eventually {
            scope.thread.model != nil && !scope.thread.isReading && scope.transcript.loaded
                && !scope.transcript.showingSavedHistory
        }
        let reports = scope.transcript.rows.compactMap { row -> SteeringNotification? in
            guard case .notice(let notice) = row.content else { return nil }
            return notice.notifications?.compactMap { fragment in
                if case .notification(let notification) = fragment, notification.source == .delegate { return notification }
                return nil
            }.first
        }
        let report = try #require(reports.first)
        let card = try #require(InlineAgentResolver(ref: scope.ref, model: nil).inlineAgent(for: report))
        #expect(card.target == .delegateID(try #require(report.delegateId)))
        await router.open(card, from: scope)
        let roster = scope.delegates.delegates.rows
        let child = try #require(roster.first { $0.delegateId == report.delegateId })
        #expect(router.path == [.delegate(ref: child.childRef)])
        #expect(router.selectedSession == scope.ref)
    }

    @Test func aLaunchsOwnRunOrFailureOutranksItsAgentsState() {
        let agentStates: [ActivityRowState?] = [.running, .failed, .done, nil]
        for agent in agentStates {
            #expect(launchedAgentPageState(call: .running, agent: agent, agentStopped: false) == .callRunning)
            #expect(launchedAgentPageState(call: .failed, agent: agent, agentStopped: false) == .callFailed)
        }
    }

    @Test func aCleanLaunchTakesItsAgentsState() {
        #expect(launchedAgentPageState(call: .completed, agent: .running, agentStopped: false) == .agentRunning)
        #expect(launchedAgentPageState(call: .completed, agent: .failed, agentStopped: false) == .agentFailed)
        #expect(launchedAgentPageState(call: .completed, agent: .done, agentStopped: false) == .agentFinished)
        #expect(launchedAgentPageState(call: .completed, agent: nil, agentStopped: false) == .agentUnknown)
    }

    @Test func aLaunchsOwnRunOrFailureOutranksItsAgentBeingStopped() {
        #expect(launchedAgentPageState(call: .running, agent: .done, agentStopped: true) == .callRunning)
        #expect(launchedAgentPageState(call: .failed, agent: .done, agentStopped: true) == .callFailed)
        #expect(launchedAgentPageState(call: .completed, agent: .done, agentStopped: true) == .agentStopped)
    }

    @Test func aLaunchedAgentIsStoppedWhenItsRosterEntryEndedInAStop() {
        // As recorded for a user's stop (agent/testdata/subagentwire/outcomes.json).
        var stopped = activityDelegate("dlg_stopped", childRef: "work:stopped")
        stopped.outcome = DelegateOutcome.cancelled.rawValue
        stopped.status = "idle"
        let finished = activityDelegate("dlg_done", childRef: "work:done")
        let roster = [stopped, finished]
        #expect(InlineAgent(target: .transcript("work:stopped"), name: "stopped").endedInStop(in: roster))
        #expect(InlineAgent(target: .delegateID("dlg_stopped"), name: "stopped").endedInStop(in: roster))
        #expect(!InlineAgent(target: .transcript("work:done"), name: "done").endedInStop(in: roster))
        #expect(!InlineAgent(target: .transcript("work:gone"), name: "gone").endedInStop(in: roster))
        // A stopped entry that is still winding down is running, not stopped.
        var winding = activityDelegate("dlg_wind", childRef: "work:wind", terminal: false)
        winding.outcome = DelegateOutcome.stopped.rawValue
        #expect(!InlineAgent(target: .transcript("work:wind"), name: "wind").endedInStop(in: [winding]))
    }

    @Test func aLaunchedAgentTakesItsStateFromTheRosterEntryItNames() {
        let running = activityDelegate("dlg_survey", childRef: "work:survey", terminal: false)
        var failed = activityDelegate("dlg_review", childRef: "work:review")
        failed.outcome = DelegateOutcome.failed.rawValue
        let done = activityDelegate("dlg_done", childRef: "work:done")
        let roster = [running, failed, done]
        #expect(InlineAgent(target: .transcript("work:survey"), name: "retry-survey").state(in: roster) == .running)
        #expect(InlineAgent(target: .delegateID("dlg_review"), name: "dlg_review").state(in: roster) == .failed)
        #expect(InlineAgent(target: .transcript("work:done"), name: "done").state(in: roster) == .done)
        #expect(InlineAgent(target: .transcript("work:gone"), name: "gone").state(in: roster) == nil)
        #expect(InlineAgent(target: .delegateID("dlg_survey"), name: "retry-survey").state(in: []) == nil)
        // One id under two child sessions names neither.
        let twin = activityDelegate("dlg_review", childRef: "work:review-again", terminal: false)
        #expect(InlineAgent(target: .delegateID("dlg_review"), name: "dlg_review").state(in: roster + [twin]) == nil)
        #expect(InlineAgent(target: .transcript("work:review-again"), name: "review").state(in: roster + [twin]) == .running)
    }

    @Test func anOutlinedLaunchAndSendOpenTheSameChildBeforeBodyHydration() {
        let resolver = InlineAgentResolver(ref: "work:parent", model: nil)
        for tool in ["delegate", "delegate_send"] {
            let item = makeItem("outlined", "commandExecution") {
                $0.toolName = tool
                $0.bodyOmitted = true
                $0.outlineMeta = ThreadItemOutlineMeta(delegate: OutlineDelegateMeta(
                    delegateId: "dlg_survey", transcriptRef: "work:survey"))
            }
            #expect(resolver.inlineAgents(for: item).map(\.ref) == ["work:survey"])
        }
    }

    @Test func aRemoteParentOpensChildReceiptsFromTheProducingHub() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let resolver = InlineAgentResolver(ref: "work:parent", model: nil)
        let child = "work:02wMz5TxvChildSession1"
        #expect(resolver.inlineAgents(for: try calls.step("call_delegate_1")).map(\.ref) == [child])
        #expect(resolver.inlineAgents(for: try calls.step("call_send_2")).map(\.ref) == [child])
        var item = try calls.step("call_delegate_1")
        item.output = #"{"type":"delegate","delegate_id":"dlg_review","transcript_ref":"another:child"}"#
        #expect(resolver.inlineAgents(for: item).isEmpty)
        item.output = #"{"type":"delegate","delegate_id":"dlg_review","transcript_ref":"local:parent"}"#
        #expect(resolver.inlineAgents(for: item).isEmpty)
    }

    @Test func aRemoteReportUsesItsProducingHostAndRejectsForeignTargets() throws {
        let resolver = InlineAgentResolver(ref: "work:parent", model: nil)
        func target(_ ref: String) throws -> InlineAgent.Target? {
            let message = #"<delegate-notification delegate_id="dlg_review" transcript_ref="\#(ref)" status="completed">Done</delegate-notification>"#
            let report = try #require(parseSteeringNotifications(message).compactMap { fragment -> SteeringNotification? in
                if case .notification(let notification) = fragment { return notification }
                return nil
            }.first)
            return resolver.inlineAgent(for: report)?.target
        }
        #expect(try target("local:review") == .transcript("work:review"))
        #expect(try target("work:review") == .transcript("work:review"))
        #expect(try target("other:review") == nil)
        #expect(try target("local:parent") == nil)
    }

    @Test func nestedRemoteJobListHandlesOpenOnTheirProducingHost() {
        let resolver = InlineAgentResolver(ref: "lab:parent", model: nil)
        let item = makeItem("list", "commandExecution") {
            $0.toolName = "job_list"
            func row(_ type: String, _ id: String, _ ref: String) -> JSONValue {
                .object(["type": .string(type), "id": .string(id), "transcript_ref": .string(ref)])
            }
            $0.raw = .object(["items": .array([row("delegate", "dlg_a", "local:a"), row("shell", "job_b", "job:b"),
                                               row("delegate", "dlg_b", "local:b"), row("delegate", "dlg_a", "local:a"),
                                               row("delegate", "dlg_c", "other:other"), row("delegate", "dlg_self", "local:parent")])])
        }
        #expect(resolver.inlineAgents(for: item).map(\.ref) == ["lab:a", "lab:b"])
    }

    @Test func stopUsesTheDelegatesIdentityAndNeverTheShellJobTarget() {
        var thread = makeThread([])
        thread.delegateRefs["dlg_survey"] = ["local:survey"]
        var item = makeItem("stop", "commandExecution") {
            $0.toolName = "job_stop"
            $0.raw = .object(["type": .string("delegate"), "id": .string("dlg_survey")])
        }
        #expect(thread.agentResolver.inlineAgents(for: item).map(\.ref) == ["local:survey"])
        item.raw = .object(["type": .string("shell"), "id": .string("dlg_survey")])
        #expect(thread.agentResolver.inlineAgents(for: item).isEmpty)
    }

    @Test func savedReceiptsOpenTheirChildrenWithoutAnActiveThread() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let saved = InlineAgentResolver(ref: "local:parent", model: nil)
        let launch = saved.inlineAgents(for: try calls.step("call_delegate_1"))
        #expect(launch.map(\.ref) == ["local:02wMz5TxvChildSession1"])
        #expect(saved.inlineAgents(for: try calls.step("call_send_2")) == launch)
        #expect(saved.inlineAgents(for: try calls.step("call_send_1")).map(\.target) == [.delegateID("dlg_02wMz5TxvSettleRace001")])
    }

    @Test func recordedLaunchAndWaitOpenTheSameChild() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let thread = makeThread([])
        let launched = thread.agentResolver.inlineAgents(for: try calls.step("call_delegate_1"))
        let waited = thread.agentResolver.inlineAgents(for: try calls.step("call_send_2"))
        #expect(launched.map(\.ref) == ["local:02wMz5TxvChildSession1"])
        #expect(waited == launched)
        #expect(thread.agentResolver.inlineAgents(for: try calls.step("call_send_1")).map(\.target) == [.delegateID("dlg_02wMz5TxvSettleRace001")])
    }

    @Test func reportsResolveOnlyAgainstTheirOwner() throws {
        let notice = try notificationWire().item("delegate-reported")
        guard case .notification(let report) = parseSteeringNotifications(notice.text).first else {
            Issue.record("Missing recorded report")
            return
        }
        let projection = try JSONDecoder().decode(JSONValue.self, from: RepositoryFiles.data("agent/testdata/subagentwire/outcomes.json"))
        let payload = try #require(projection["resumedOpenNotification"]?["params"]?["delegate"])
        var delegate: EvenerDelegateInfo = try decodeWire(payload)
        delegate.delegateId = try #require(report.delegateId)
        var thread = ThreadModel(ref: "local:root", threadId: "root", lastFrameAt: .distantPast)
        thread.delegates = [delegate]
        #expect(report.transcriptRef == nil)
        #expect(thread.agentResolver.inlineAgent(for: report)?.ref == delegate.childRef)
        thread.delegates[0].logicalOwnerSessionId = "another-parent"
        #expect(thread.agentResolver.inlineAgent(for: report)?.target == .delegateID(delegate.delegateId))
    }

    @Test func mixedJobListOnlyOffersItsRealChildRefs() {
        let item = makeItem("list", "commandExecution") {
            $0.toolName = "job_list"
            func row(_ type: String, _ ref: String) -> JSONValue {
                .object(["type": .string(type), "status": .string("running"), "name": .string("review"),
                         "id": .string("activity"), "transcript_ref": .string(ref)])
            }
            $0.raw = .object(["items": .array([row("delegate", "local:a"), row("shell", "job:log"),
                                               row("delegate", "local:b"), row("delegate", "local:../bad"),
                                               row("delegate", "job:log"), row("delegate", "elsewhere:a"),
                                               row("delegate", "local:test")])])
        }
        #expect(makeThread([]).agentResolver.inlineAgents(for: item).map(\.ref) == ["local:a", "local:b"])
    }
}
