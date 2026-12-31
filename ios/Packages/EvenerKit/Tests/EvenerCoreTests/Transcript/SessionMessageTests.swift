import AppWireTypes
@testable import EvenerCore
import Foundation
import Testing

/// Messages between sessions: the one that arrives, and the one sent.
@Suite struct SessionMessageTests {
    private let resolver = InlineAgentResolver(ref: "work:here", model: nil)

    private func frame(from: String, name: String = "Parser &quot;fix&quot;", hub: String? = nil) -> String {
        let sendingHub = hub.map { " from_hub=\"\($0)\"" } ?? ""
        return """
        <agent-peer-message from="\(from)" name="\(name)"\(sendingHub) project="evener" message_id="m1" authority="another session">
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
        let local = InlineAgentResolver(ref: "local:here", model: nil, hosts: ["alpha"])
        #expect(local.inlineAgent(for: try received(frame(from: "alpha:sender")))?.target == .session("alpha:sender"))
    }

    /// A hub that dialed this one is recorded by its hub ID, which is no host
    /// this hub lists: its sender is no link from any transcript, and the row
    /// names the sending hub instead. A listed host links from a local
    /// transcript alone: a host name a remote hub recorded is that hub's name
    /// for a machine, which this hub may spell differently.
    @Test func aSenderOnAHubThatIsNoListedHostIsNoLink() throws {
        let host = InlineAgentResolver(ref: "local:here", model: nil, servingHubID: "host-hub", hosts: ["alpha"])
        for viewed in [host, InlineAgentResolver(ref: "alpha:here", model: nil, hosts: ["alpha", "beta"])] {
            #expect(viewed.inlineAgent(for: try received(frame(from: "ctrl-hub:x", hub: "magic-kingdom"))) == nil)
            #expect(viewed.inlineAgent(for: try received(frame(from: "beta:sender", hub: "beta"))) == nil)
        }
        #expect(host.inlineAgent(for: try received(frame(from: "alpha:sender")))?.target == .session("alpha:sender"))
        #expect(host.inlineAgent(for: try received(frame(from: "local:sender")))?.target == .session("local:sender"))
        #expect(host.inlineAgent(for: try received(frame(from: "host-hub:x")))?.target == .session("local:x"))
        let facts = NotificationRowFacts(try received(frame(from: "ctrl-hub:x", hub: "magic-kingdom")))
        #expect(facts.name == "Parser \"fix\"")
        #expect(facts.nameWithSendingHub == "Parser \"fix\" · magic-kingdom")
    }

    /// The frame names the hub that sent it when the daemon recorded one.
    @Test func aReceivedMessageNamesTheHubThatSentIt() throws {
        #expect(try received(frame(from: "hub-abc:x", hub: "magic &amp; kingdom")).fromHub == "magic & kingdom")
        #expect(try received(frame(from: "hub-abc:x")).fromHub == nil)
    }

    /// The hub's name is shown beside the sender, so a search for that hub
    /// finds the message by its decoded name.
    @Test func aReceivedMessageIsSearchableByTheHubThatSentIt() throws {
        let message = try received(frame(from: "ctrl-hub:x", hub: "magic &amp; kingdom"))
        #expect(message.searchableText?.contains("magic & kingdom") == true)
        #expect(try received(frame(from: "ctrl-hub:y", hub: "magic-kingdom")).searchableText?.contains("magic-kingdom") == true)
    }

    /// A sender on the serving hub's own sessions is named by the hub's ID and
    /// opens as its local session from any transcript; from a hub this client
    /// can neither call its own nor reach, the sender is no link.
    @Test func aSenderOnTheServingHubOpensAsItsLocalSession() throws {
        let controller = InlineAgentResolver(ref: "work:here", model: nil, servingHubID: "hub-abc")
        #expect(controller.inlineAgent(for: try received(frame(from: "hub-abc:x")))?.target == .session("local:x"))
        #expect(controller.inlineAgent(for: try received(frame(from: "hub-abc:x")))?.name == "Parser \"fix\"")
        let other = InlineAgentResolver(ref: "work:here", model: nil, servingHubID: "hub-other")
        #expect(other.inlineAgent(for: try received(frame(from: "hub-abc:x"))) == nil)
    }

    /// A message this conversation cannot open still says which hub sent it.
    @Test func anUnopenableSendersNameNamesItsHub() throws {
        let facts = NotificationRowFacts(try received(frame(from: "other-hub:x", hub: "magic-kingdom")))
        #expect(facts.name == #"Parser "fix""#)
        #expect(facts.nameWithSendingHub == #"Parser "fix" · magic-kingdom"#)
        let local = NotificationRowFacts(try received(frame(from: "work:sender")))
        #expect(local.nameWithSendingHub == #"Parser "fix""#)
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
