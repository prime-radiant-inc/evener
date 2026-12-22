import Foundation

/// A call that starts an agent or sends one a message, drawn as one row that
/// goes to the agent. It is one only once its agent resolves. A call with no
/// agent, in flight or not, and one that failed, is a step, which opens to
/// what it did.
public struct AgentLink: Equatable, Sendable {
    static let tools: Set<String> = ["delegate", "delegate_send"]

    public enum Kind: Equatable, Sendable {
        case started, message
    }

    public let kind: Kind
    /// Where the row goes.
    public let agent: InlineAgent
    /// What the row calls the agent; nil when the app holds no name for it.
    /// Neither its id nor its description is shown as a name.
    public var name: String? { agent.isNamedByDescription ? nil : agent.knownName }
    /// What a message said, as written.
    public let message: String?
    /// The call has not returned: a launch until its receipt, a message
    /// until the agent answers.
    public let isRunning: Bool

    init?(_ activity: Activity, agents: [InlineAgent]) {
        guard activity.state != .failed, let agent = agents.first else { return nil }
        switch activity.toolName {
        case "delegate":
            kind = .started
            message = nil
        case "delegate_send":
            kind = .message
            message = activity.sentMessage
        default:
            return nil
        }
        self.agent = agent
        isRunning = activity.state == .running
    }

    /// The words a message to an agent said, its parts joined; nil when it
    /// said none.
    static func sentWords(_ item: ItemModel) -> String? {
        let words = ToolPayload(item).outgoingMessage.compactMap { part -> String? in
            if case .text(let text) = part { return text }
            return nil
        }
        return words.isEmpty ? nil : words.joined(separator: "\n\n")
    }
}

extension SessionScope {
    /// The link a row is drawn as, when it starts an agent or messages one.
    /// Only such a call reads the live agents, so no other step changes
    /// when they do.
    public func agentLink(for row: TranscriptRow) -> AgentLink? {
        guard case .activity(let activity) = row.content, AgentLink.tools.contains(activity.toolName ?? ""),
              activity.state != .failed
        else { return nil }
        return AgentLink(activity, agents: inlineAgents(for: activity.item))
    }
}
