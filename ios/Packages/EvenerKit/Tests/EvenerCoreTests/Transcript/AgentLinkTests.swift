import AppWireTypes
@testable import EvenerCore
import Foundation
import Observation
import Synchronization
import Testing

/// Starting an agent and sending one a message are each one row that goes
/// to the agent.
@Suite struct AgentLinkTests {
    private let resolver = InlineAgentResolver(ref: "work:parent", model: nil)

    private func link(_ item: ItemModel) throws -> AgentLink? {
        let row = try #require(TranscriptRows.timeline(turns: [makeTurn([item])]).first)
        guard case .activity(let activity) = row.content else { return nil }
        return AgentLink(activity, agents: resolver.inlineAgents(for: item))
    }

    @Test func aLaunchAndASendEachGoToTheAgentTheyName() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let child = "work:02wMz5TxvChildSession1"
        let launch = try #require(try link(calls.step("call_delegate_1")))
        #expect(launch.kind == .started)
        #expect(launch.agent.ref == child)
        #expect(launch.message == nil)

        let sendItem = try calls.step("call_send_2")
        let send = try #require(try link(sendItem))
        #expect(send.kind == .message)
        #expect(send.agent.ref == child)
        #expect(send.message == parseArguments(sendItem.argumentsJSON).string("content"))
    }

    /// A message's words are read once, when its row is built; a link only
    /// adds the agent.
    @Test func aMessageRowCarriesItsWordsFromWhenItIsBuilt() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        let sendItem = try calls.step("call_send_2")
        let row = try #require(TranscriptRows.timeline(turns: [makeTurn([sendItem])]).first)
        guard case .activity(let send) = row.content else { Issue.record("not a call"); return }
        #expect(send.sentMessage == parseArguments(sendItem.argumentsJSON).string("content"))
        #expect(try link(sendItem)?.message == send.sentMessage)

        let launchRow = try #require(TranscriptRows.timeline(turns: [makeTurn([try calls.step("call_delegate_1")])]).first)
        guard case .activity(let launch) = launchRow.content else { Issue.record("not a call"); return }
        #expect(launch.sentMessage == nil)
    }

    @Test func aLaunchWithNoReceiptYetIsAStep() throws {
        let launch = makeItem("launch", "commandExecution", status: "inProgress") {
            $0.toolName = "delegate"
            $0.callId = "call_launch"
            $0.argumentsJSON = #"{"name":"settle-race","prompt":"Find the race."}"#
        }
        let row = try #require(TranscriptRows.timeline(turns: [makeTurn([launch])]).first)
        guard case .activity(let activity) = row.content else { Issue.record("not a call"); return }
        #expect(activity.state == .running)
        #expect(try link(launch) == nil)
    }

    @Test func aFinishedLaunchThatNamesNoAgentStaysAStep() throws {
        let launch = makeItem("finished", "commandExecution", status: "completed") {
            $0.toolName = "delegate"
            $0.callId = "call_finished"
            $0.argumentsJSON = #"{"name":"settle-race","prompt":"Find the race."}"#
        }
        #expect(try link(launch) == nil)
    }

    @Test func aLaunchGainsItsAgentWhenItsReceiptArrives() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        var item = try calls.step("call_delegate_1")
        let receipted = try #require(try link(item)?.agent)
        item.status = "inProgress"
        item.output = ""
        item.raw = nil
        item.outlineMeta = nil
        let waiting = try #require(TranscriptRows.timeline(turns: [makeTurn([item])]).first)
        // With no agent the launch is a step.
        #expect(try link(item) == nil)
        let arrived = try #require(TranscriptRows.timeline(turns: [makeTurn([try calls.step("call_delegate_1")])]).first)
        // The same row, now a link to its agent.
        #expect(arrived.key == waiting.key)
        let link = try #require(try link(calls.step("call_delegate_1")))
        #expect(link.agent == receipted)
    }

    @Test func aFailedLaunchOrSendStaysAStep() throws {
        for tool in ["delegate", "delegate_send"] {
            let item = makeItem("failed-\(tool)", "commandExecution", status: "failed") {
                $0.toolName = tool
                $0.callId = "call_\(tool)"
                $0.argumentsJSON = #"{"to":"dlg_02wMz5TxvSettleRace001","content":"Stop.","prompt":"Go."}"#
                $0.error = "unknown delegate"
            }
            #expect(try link(item) == nil, "a failed \(tool) became a link")
        }
    }

    /// Saved history holds sends made with `job_send_message`, whose
    /// arguments are `target` and `message`.
    @Test func aSendWithTheRetiredToolGoesToTheAgentItNames() throws {
        var item = Self.retiredSend(to: "dlg_02wMz5TxvSettleRace001")
        let byTarget = try #require(try link(item))
        #expect(byTarget.kind == .message)
        #expect(byTarget.agent.target == .delegateID("dlg_02wMz5TxvSettleRace001"))
        #expect(byTarget.message == "Stop and report.")

        // A send addressed to a job carries the agent in its recorded state.
        item = Self.retiredSend(to: "job_01KTYH8CF9ZCBHR8WCA3HHK8A7")
        item.raw = ["type": "delegate", "delegate_id": "dlg_02wMz5TxvSettleRace001", "transcript_ref": "local:child"]
        #expect(try #require(try link(item)).agent.ref == "work:child")
    }

    /// An observer's send to its caller names no agent.
    @Test func aSendToTheCallerIsNoLink() throws {
        var item = Self.retiredSend(to: "caller")
        item.raw = ["target": "caller", "delivered": true, "action": "sent", "message_type": "runtime"]
        #expect(resolver.inlineAgents(for: item).isEmpty)
        #expect(try link(item) == nil)
    }

    @Test func otherCallsAreNotAgentLinks() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        #expect(try link(calls.step("call_shell_1")) == nil)
        #expect(try link(calls.step("call_tasks_1")) == nil)
    }

    @Test func aLinkToANamedAgentCarriesItsName() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        for id in ["call_delegate_1", "call_send_2"] {
            let link = try #require(try link(calls.step(id)))
            #expect(link.name == link.agent.name)
        }
    }

    /// A launch need not name its agent. The agent is then known only by an
    /// id, which is where the link goes and never its name.
    @Test @MainActor func aLinkToAnAgentKnownOnlyByItsIDCarriesNoName() async throws {
        let (harness, scope) = try await conversation("local:" + DemoWorld.sessionID(
            title: "Upgrade the date library", in: DemoProjects.ledgerline))
        defer { withExtendedLifetime(harness) {} }
        let links = Self.calls(in: scope.transcript.rows).compactMap(scope.agentLink(for:))
        try #require(links.map(\.kind) == [.started, .message])
        #expect(links.allSatisfy { $0.name == nil })
        // Both still go to the agent the launch started.
        #expect(links[0].agent.ref != nil)
        #expect(links[0].agent.target == links[1].agent.target)
    }

    /// A message in flight carries only the agent's id, and a call whose body
    /// the outline left out only its id and transcript. The session's list of
    /// agents, once it is loaded, still names both.
    @Test @MainActor func aCallThatNamesNoAgentTakesTheNameTheAgentsListHolds() async throws {
        let (harness, scope) = try await conversation(DemoHub.ref(of: .working))
        defer { withExtendedLifetime(harness) {} }
        let agents = scope.delegates.observe(.delegates)
        defer { agents.release() }
        try await settled("the agents are listed") { scope.delegates.delegates.rows.contains { !$0.name.isEmpty } }
        let listed = try #require(scope.delegates.delegates.rows.first { !$0.name.isEmpty })

        let sending = try #require(try link(Self.sendInFlight(to: listed.delegateId), in: scope))
        #expect(sending.name == listed.name)
        #expect(sending.isRunning)
        for tool in ["delegate", "delegate_send"] {
            let outlined = try #require(try link(Self.outlined(tool, listed), in: scope))
            #expect(outlined.name == listed.name, "\(tool)")
            #expect(outlined.agent.ref == listed.childRef, "\(tool)")
        }
    }

    @Test @MainActor func anAgentTheAgentsListDoesNotNameHasNoName() async throws {
        let (harness, scope) = try await conversation("local:" + DemoWorld.sessionID(
            title: "Upgrade the date library", in: DemoProjects.ledgerline))
        defer { withExtendedLifetime(harness) {} }
        let agents = scope.delegates.observe(.delegates)
        defer { agents.release() }
        try await settled("the agents are listed") { !scope.delegates.delegates.rows.isEmpty }
        let listed = try #require(scope.delegates.delegates.rows.first { $0.name.isEmpty })
        // The list titles such an agent by its task, which is no name.
        try #require(!listed.task.isEmpty)
        for item in [Self.sendInFlight(to: listed.delegateId), Self.outlined("delegate", listed)] {
            #expect(try #require(try link(item, in: scope)).name == nil)
        }
    }

    /// What an agent was asked to do can stand for it where the conversation
    /// lists agents, but the row that goes to it never calls it that.
    @Test func anAgentKnownByItsDescriptionHasNoNameOnItsLink() throws {
        var thread = ThreadModel(ref: "local:root", threadId: "root", lastFrameAt: .distantPast)
        thread.delegates = [EvenerDelegateInfo(
            delegateId: "dlg_02wMz5TxvSettleRace001", ownerSessionId: "root", childRef: "local:child",
            description: "Find the race")]
        let item = Self.sendInFlight(to: "dlg_02wMz5TxvSettleRace001")
        let row = try #require(TranscriptRows.timeline(turns: [makeTurn([item])]).first)
        guard case .activity(let activity) = row.content else { Issue.record("not a call"); return }
        let link = try #require(AgentLink(activity, agents: thread.agentResolver.inlineAgents(for: item)))
        #expect(link.agent.ref == "local:child")
        #expect(link.name == nil)
    }

    @MainActor private func link(_ item: ItemModel, in scope: SessionScope) throws -> AgentLink? {
        scope.agentLink(for: try #require(TranscriptRows.timeline(turns: [makeTurn([item])]).first))
    }

    private static func sendInFlight(to id: String) -> ItemModel {
        makeItem("sending", "commandExecution", status: "inProgress") {
            $0.toolName = "delegate_send"
            $0.callId = "call_sending"
            $0.argumentsJSON = #"{"content":"Is drain ordering safe now?","to":"\#(id)"}"#
        }
    }

    private static func retiredSend(to target: String) -> ItemModel {
        makeItem("retired", "commandExecution", status: "completed") {
            $0.toolName = "job_send_message"
            $0.callId = "call_retired"
            $0.argumentsJSON = #"{"target":"\#(target)","message":"Stop and report."}"#
        }
    }

    private static func outlined(_ tool: String, _ agent: SessionDelegate) -> ItemModel {
        makeItem("outlined-\(tool)", "commandExecution", status: "completed") {
            $0.toolName = tool
            $0.callId = "call_outlined_\(tool)"
            $0.bodyOmitted = true
            $0.outlineMeta = ThreadItemOutlineMeta(delegate: OutlineDelegateMeta(
                delegateId: agent.delegateId, transcriptRef: agent.childRef))
        }
    }

    @Test @MainActor func theWorkingConversationsLaunchAndSendGoToTheirAgents() async throws {
        // At rest the working conversation's turn holds both calls.
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        await eventually {
            scope.thread.model != nil && !scope.thread.isReading && scope.transcript.loaded
                && !scope.transcript.showingSavedHistory
        }
        let calls = scope.transcript.rows.flatMap { row -> [TranscriptRow] in
            switch row.content {
            case .activity(let activity): [row] + (activity.members ?? [])
            case .run(let run): run.steps
            default: []
            }
        }
        let links = calls.compactMap(scope.agentLink(for:))
        let launch = try #require(links.first { $0.kind == .started })
        let send = try #require(links.first { $0.kind == .message })
        // Each goes to the agent its own call used: the turn launched the
        // survey into its child conversation, and messaged the load test by
        // its delegate id.
        let survey = "local:" + DemoWorld.sessionID(title: "Survey retry call sites", in: DemoProjects.harbor)
        let parent = DemoHub.ref(of: .working).split(separator: ":").last.map(String.init) ?? ""
        let loadTest = "dlg_" + DemoIDs.hex(of: "delegate:\(parent):backoff-load-test", count: 12)
        #expect(!launch.isRunning && !send.isRunning)
        #expect(launch.agent.target == .transcript(survey))
        #expect(send.agent.target == .delegateID(loadTest))
        #expect(send.message?.isEmpty == false)
    }

    /// Words Find stops on: a launch's prompt, a message's reply, and the
    /// last line of a message longer than its row shows.
    @Test(arguments: [TranscriptVerbosity.intent, .chat])
    @MainActor func findHoldsALaunchOrAMessageThatHoldsTheWords(_ level: TranscriptVerbosity) async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(DemoHub.ref(of: .working))
        let presentation = try #require(hub.conversation).presentation
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(level)
        try await settled("the transcript uses the level") { presentation.arrangedVerbosity == level }
        func held() -> [String] {
            presentation.blocks.compactMap { block -> String? in
                let row: TranscriptRow
                switch block.content {
                case .step(let step, _), .row(let step, _): row = step
                default: return nil
                }
                guard row.heldByFind, case .activity(let activity) = row.content else { return nil }
                return activity.toolName
            }
        }
        presentation.beginFind()
        for (words, tool) in [("outbound request", "delegate"), ("background", "delegate_send"),
                              ("window takes", "delegate_send")] {
            presentation.setFindQuery(words, near: nil)
            #expect(held().contains(tool), "\(words) at \(level)")
        }
        presentation.endFind()
        #expect(held().isEmpty)
    }

    /// A tap on a launch or message Find holds toggles it like any step,
    /// and it stays a step while it matches. Once the words no longer
    /// match, with Find still on, it goes to its agent again.
    @Test(arguments: ["delegate", "delegate_send"])
    @MainActor func aTapOnALaunchOrMessageFindHoldsKeepsItAStep(_ tool: String) async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(DemoHub.ref(of: .working))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        /// Whether the row is drawn as a link to its agent rather than as a step.
        func goesToItsAgent(_ row: TranscriptRow) -> Bool {
            !row.heldByFind && scope.agentLink(for: row) != nil
        }
        try await settled("the transcript is arranged") { presentation.isReady }
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the transcript uses the level") { presentation.arrangedVerbosity == .intent }
        func call() -> (id: String, row: TranscriptRow, isOpen: Bool)? {
            for block in presentation.blocks {
                switch block.content {
                case .step(let row, let open), .row(let row, let open):
                    if case .activity(let activity) = row.content, activity.toolName == tool {
                        return (block.id, row, open)
                    }
                default: continue
                }
            }
            return nil
        }
        presentation.beginFind()
        presentation.setFindQuery(tool == "delegate" ? "outbound request" : "background", near: nil)
        let found = try #require(call())
        try #require(found.row.heldByFind)
        #expect(!goesToItsAgent(found.row))
        presentation.toggle(found.id)
        let tapped = try #require(call())
        #expect(tapped.row.heldByFind)
        #expect(!goesToItsAgent(tapped.row))
        #expect(tapped.isOpen != found.isOpen)
        presentation.toggle(found.id)
        let again = try #require(call())
        #expect(again.row.heldByFind)
        #expect(again.isOpen == found.isOpen)
        // Find stays on; the words no longer match this row.
        presentation.setFindQuery(tool == "delegate" ? "background" : "outbound request", near: nil)
        let unmatched = try #require(call())
        #expect(!unmatched.row.heldByFind)
        #expect(goesToItsAgent(unmatched.row))
        presentation.endFind()
        let ended = try #require(call())
        #expect(!ended.row.heldByFind)
        #expect(goesToItsAgent(ended.row))
    }

    @Test @MainActor func onlyALaunchOrAMessageReadsTheLiveAgents() async throws {
        let (harness, scope) = try await conversation(DemoHub.ref(of: .working))
        defer { withExtendedLifetime(harness) {} }
        let others = Self.calls(in: scope.transcript.rows).filter { row in
            guard case .activity(let activity) = row.content else { return false }
            return !["delegate", "delegate_send"].contains(activity.toolName)
        }
        let job = try #require(others.first { row in
            guard case .activity(let activity) = row.content else { return false }
            return activity.toolName?.hasPrefix("job_") == true
        })
        let othersChanged = Mutex(false)
        let jobsAgentsChanged = Mutex(false)
        withObservationTracking {
            for row in others { _ = scope.agentLink(for: row) }
        } onChange: {
            othersChanged.withLock { $0 = true }
        }
        withObservationTracking { _ = scope.inlineAgents(for: job) } onChange: {
            jobsAgentsChanged.withLock { $0 = true }
        }
        try scope.composer.setText("Then update the changelog.")
        try scope.composer.send()
        try await settled("the conversation changes") { jobsAgentsChanged.withLock { $0 } }
        #expect(!othersChanged.withLock { $0 })
    }

    @Test @MainActor func theRateLimiterReviewsLaunchesWithNoAgentAreSteps() async throws {
        let (harness, scope) = try await conversation(Self.rateLimiterReviewRef)
        defer { withExtendedLifetime(harness) {} }
        let launches = Self.calls(in: scope.transcript.rows).filter { row in
            guard case .activity(let activity) = row.content else { return false }
            return activity.toolName == "delegate"
        }
        try #require(launches.count == 2)
        // One finished without naming its agent, one still runs: each is a
        // step, as any call.
        let states = launches.compactMap { row -> Activity.State? in
            if case .activity(let activity) = row.content { return activity.state }
            return nil
        }
        #expect(Set(states) == [.completed, .running])
        for launch in launches {
            #expect(scope.agentLink(for: launch) == nil)
        }
    }

    @MainActor private func conversation(_ ref: String) async throws -> (AppHarness, SessionScope) {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(ref)
        let scope = try #require(hub.conversation)
        await eventually {
            scope.thread.model != nil && !scope.thread.isReading && scope.transcript.loaded
                && !scope.transcript.showingSavedHistory
        }
        return (harness, scope)
    }

    private static func calls(in rows: [TranscriptRow]) -> [TranscriptRow] {
        rows.flatMap { row -> [TranscriptRow] in
            switch row.content {
            case .activity(let activity): [row] + (activity.members ?? [])
            case .run(let run): run.steps
            default: []
            }
        }
    }

    private static let rateLimiterReviewRef = "local:" + DemoWorld.sessionID(
        title: "Review the rate limiter pull request", in: DemoProjects.harbor)
}
