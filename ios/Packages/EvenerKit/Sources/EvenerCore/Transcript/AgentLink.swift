import Foundation

/// A call that starts an agent or sends one a message, drawn as one row that
/// goes to the agent. Only a call still running may wait for its agent with
/// nowhere to go yet. A call that failed, or one that finished without
/// naming its agent, is not one: it stays a step, which opens to what it did.
public struct AgentLink: Equatable, Sendable {
    static let tools: Set<String> = ["delegate", "delegate_send"]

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
    /// The call has not returned: a launch until its receipt, a message
    /// until the agent answers.
    public let isRunning: Bool

    init?(_ activity: Activity, agents: [InlineAgent]) {
        let agent = agents.first
        guard activity.state != .failed, agent != nil || activity.state == .running else { return nil }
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
        isRunning = activity.state == .running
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
