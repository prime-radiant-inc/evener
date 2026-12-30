import AppWireTypes
@testable import EvenerCore
import Foundation
import Testing

/// Messages between sessions: the one that arrives, and the one sent.
@Suite struct SessionMessageTests {
    private let resolver = InlineAgentResolver(ref: "work:here", model: nil)

    private func frame(from: String, name: String = "Parser &quot;fix&quot;") -> String {
        """
        <agent-peer-message from="\(from)" name="\(name)" project="evener" message_id="m1" authority="another session">
        Are you touching &lt;Parser>?
        Second line
        </agent-peer-message>
        """
    }

    private func received(_ text: String) throws -> SteeringNotification {
        let fragments = try #require(steeringNotificationFragments(text))
        guard case .notification(let notification)? = fragments.first, fragments.count == 1 else {
            throw CocoaError(.coderInvalidValue)
        }
        return notification
    }

    private func send(_ arguments: String, output: String? = nil) -> ItemModel {
        makeItem("send", "commandExecution") {
            $0.toolName = "delegate_send"
            $0.argumentsJSON = arguments
            $0.output = output
        }
    }

    @Test func aReceivedMessageShowsItsSenderAndItsWords() throws {
        let message = try received(frame(from: "local:sender"))
        #expect(message.source == .session)
        let facts = NotificationRowFacts(message)
        #expect(facts.name == #"Parser "fix""#)
        #expect(facts.evidence == .report("Are you touching <Parser>?\nSecond line"))
        #expect(facts.searchText.contains("Second line"))
        #expect(!facts.searchText.contains("another session"))
    }

    @Test func aReceivedMessageOpensItsSenderOnTheHostThatRecordedIt() throws {
        #expect(resolver.inlineAgent(for: try received(frame(from: "local:sender")))?.target == .session("work:sender"))
        for unreachable in ["other:sender", "local:here", "nonsense"] {
            #expect(resolver.inlineAgent(for: try received(frame(from: unreachable))) == nil)
        }
    }

    /// The hub reaches its hosts by the names its own sessions record.
    @Test func aLocalSessionOpensASenderOnAConnectedHost() throws {
        let local = InlineAgentResolver(ref: "local:here", model: nil)
        #expect(local.inlineAgent(for: try received(frame(from: "alpha:sender")))?.target == .session("alpha:sender"))
    }

    @Test func chatShowsAReceivedMessage() {
        let turn = makeTurn([
            makeItem("peer", "steering", text: frame(from: "local:sender")) {
                $0.source = "peer"
                $0.steeringKind = SteeringKind.sessionMessage.rawValue
            },
        ])
        #expect(!isDaemonSteer(turn.items[0]))
    }

    @Test func aSentMessageOpensItsRecipient() {
        let targets = resolver.inlineAgents(for: send(#"{"to":"local:other","content":"hello"}"#)).map(\.target)
        #expect(targets == [.session("work:other")])
    }

    @Test func aSentMessagesReceiptIsNotAReply() {
        let payload = ToolPayload(send(#"{"to":"local:other","content":"hello"}"#, output: #"{"delivery":"woken","messageId":"m1"}"#))
        #expect(payload.outgoingMessage == [.text("hello")])
        #expect(payload.result.isEmpty)
        #expect(payload.metadata["messageId"] == "m1")
    }
}
