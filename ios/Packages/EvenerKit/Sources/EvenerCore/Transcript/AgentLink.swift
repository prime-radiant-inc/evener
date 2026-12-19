import Foundation

/// A call that starts an agent or sends one a message, drawn as one row that
/// goes to the agent. A call that failed is not one: it stays a step, which
/// opens to its error.
public struct AgentLink: Equatable, Sendable {
    public enum Kind: Equatable, Sendable {
        case started, message
    }

    public let kind: Kind
    /// Where the row goes; nil until the agent exists.
    public let agent: InlineAgent?
    /// The agent's name, or until it exists the name the call gave it.
    public let name: String?
    /// What a message said, as written.
    public let message: String?

    init?(_ activity: Activity, agents: [InlineAgent]) {
        guard activity.state != .failed else { return nil }
        let agent = agents.first
        switch activity.toolName {
        case "delegate":
            kind = .started
            name = agent?.name ?? parseArguments(activity.item.argumentsJSON).string("name")?.trimmed.nonBlank
            message = nil
        case "delegate_send":
            kind = .message
            let recipient: String? = if case .message(let to) = activity.summary { to } else { nil }
            name = agent?.name ?? recipient
            let words = ToolPayload(activity.item).outgoingMessage.compactMap { part -> String? in
                if case .text(let text) = part { return text }
                return nil
            }
            message = words.isEmpty ? nil : words.joined(separator: "\n\n")
        default:
            return nil
        }
        self.agent = agent
    }
}

extension SessionScope {
    /// The link a row is drawn as, when it starts an agent or messages one.
    public func agentLink(for row: TranscriptRow) -> AgentLink? {
        guard case .activity(let activity) = row.content else { return nil }
        return AgentLink(activity, agents: inlineAgents(for: activity.item))
    }
}
