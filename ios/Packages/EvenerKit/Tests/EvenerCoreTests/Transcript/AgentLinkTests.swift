import AppWireTypes
@testable import EvenerCore
import Foundation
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
        #expect(launch.agent?.ref == child)
        #expect(launch.message == nil)

        let sendItem = try calls.step("call_send_2")
        let send = try #require(try link(sendItem))
        #expect(send.kind == .message)
        #expect(send.agent?.ref == child)
        #expect(send.message == parseArguments(sendItem.argumentsJSON).string("content"))
    }

    @Test func aLaunchWithNoReceiptYetGoesNowhereAndCarriesTheNameItGave() throws {
        let launch = makeItem("launch", "commandExecution", status: "inProgress") {
            $0.toolName = "delegate"
            $0.callId = "call_launch"
            $0.argumentsJSON = #"{"name":"settle-race","prompt":"Find the race."}"#
        }
        let link = try #require(try link(launch))
        #expect(link.kind == .started)
        #expect(link.agent == nil)
        #expect(link.name == "settle-race")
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

    @Test func otherCallsAreNotAgentLinks() throws {
        let calls = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json")
        #expect(try link(calls.step("call_shell_1")) == nil)
        #expect(try link(calls.step("call_tasks_1")) == nil)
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
        #expect(launch.agent != nil)
        #expect(send.agent != nil)
        // The launch and the message go to the two agents the turn used.
        #expect(launch.agent?.id != send.agent?.id)
        #expect(send.message?.isEmpty == false)
    }

    @Test @MainActor func theRateLimiterReviewsLaunchGoesNowhere() async throws {
        let (harness, hub) = try await AppHarness.exploring(.idle)
        harness.app.router.open(Self.rateLimiterReviewRef)
        let scope = try #require(hub.conversation)
        await eventually {
            scope.thread.model != nil && !scope.thread.isReading && scope.transcript.loaded
                && !scope.transcript.showingSavedHistory
        }
        let links = scope.transcript.rows.compactMap(scope.agentLink(for:))
        let launch = try #require(links.first)
        #expect(launch.kind == .started)
        #expect(launch.agent == nil)
        #expect(launch.name != nil)
    }

    private static let rateLimiterReviewRef = "local:" + DemoWorld.sessionID(
        title: "Review the rate limiter pull request", in: DemoProjects.harbor)
}
