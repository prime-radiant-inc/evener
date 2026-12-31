import AppWireTypes
import Foundation

/// A conversation a tool call or a daemon notification names: a child's, or
/// another session's that messages went to or came from.
public struct InlineAgent: Hashable, Identifiable, Sendable {
    public enum Target: Hashable, Sendable {
        case transcript(String)
        case delegateID(String)
        /// Another session, which is no agent of this one.
        case session(String)
    }
    public let target: Target
    /// What a list of agents calls it: its name, else its description, else
    /// its id.
    public let name: String
    /// `name` is the agent's description, because the app holds no name for it.
    var isNamedByDescription = false
    public var id: String { target.id }
    /// Whether it is another session rather than an agent of this one.
    public var isSession: Bool {
        if case .session = target { return true }
        return false
    }
    var ref: String? {
        if case .transcript(let ref) = target { return ref }
        return nil
    }

    /// The agent's state as `roster` lists it, or nil when the roster does
    /// not name exactly one entry for it. A delegate id alone can repeat
    /// under two child sessions; a child session cannot.
    public func state(in roster: [SessionDelegate]) -> ActivityRowState? {
        target.entry(in: roster).map(subagentState)
    }

    /// Whether the agent's roster entry (see `state(in:)`) ended in a stop.
    public func endedInStop(in roster: [SessionDelegate]) -> Bool {
        target.entry(in: roster).map(EvenerCore.endedInStop) ?? false
    }
}

extension InlineAgent.Target {
    var id: String {
        switch self {
        case .transcript(let ref), .delegateID(let ref), .session(let ref): ref
        }
    }

    /// The one entry `roster` holds for the agent, or nil when it holds none
    /// or several.
    fileprivate func entry(in roster: [SessionDelegate]) -> SessionDelegate? {
        let entries = roster.filter { entry in
            switch self {
            case .transcript(let ref): entry.childRef == ref
            case .delegateID(let id): entry.delegateId == id
            case .session: false
            }
        }
        return entries.count == 1 ? entries.first : nil
    }
}

/// What a launching call's page says about the call and its agent.
public enum LaunchedAgentPageState: Hashable, Sendable {
    case callRunning, callFailed, agentRunning, agentFailed, agentStopped, agentFinished, agentUnknown
}

/// The state a launch's page shows. The launch's own run or failure comes
/// first; once it has run cleanly, its state is its agent's, when the
/// roster lists the agent.
public func launchedAgentPageState(call: Activity.State, agent: ActivityRowState?, agentStopped: Bool) -> LaunchedAgentPageState {
    switch call {
    case .running: return .callRunning
    case .failed: return .callFailed
    case .completed:
        switch agent {
        case .running: return .agentRunning
        case .failed: return .agentFailed
        case .done: return agentStopped ? .agentStopped : .agentFinished
        case nil: return .agentUnknown
        }
    }
}

extension SessionScope {
    private var agentResolver: InlineAgentResolver {
        InlineAgentResolver(ref: ref, model: thread.model,
                            servingHubID: context.session.initializeResult?.serverInfo.hubId.nonEmpty,
                            hosts: Set(context.listedHosts()), roster: delegates.delegates.rows)
    }

    /// Ordinary tool steps don't depend on the live delegate projection.
    public func inlineAgents(for row: TranscriptRow) -> [InlineAgent] {
        guard case .activity(let activity) = row.content else { return [] }
        return inlineAgents(for: activity.item)
    }

    public func inlineAgents(for item: ItemModel) -> [InlineAgent] {
        guard InlineAgentResolver.tools.contains(item.toolName ?? "") else { return [] }
        return agentResolver.inlineAgents(for: item)
    }

    public func inlineAgent(for notification: SteeringNotification) -> InlineAgent? {
        agentResolver.inlineAgent(for: notification)
    }

    public func inlineAgent(inJobListEntry entry: JSONValue) -> InlineAgent? {
        agentResolver.jobAgent(entry)
    }

    func linkedAgent(id: String) async -> String? {
        if let known = agentResolver.agent(id: id, ref: nil, name: nil)?.ref { return known }
        return await delegates.lookupChild(id, sessionID: thread.model?.imageSessionId)
    }
}

extension ActivityCollection where Row == SessionDelegate {
    /// A descendant can be opened only through an unbroken chain of owned
    /// child sessions on this source. An orphaned or ambiguous row waits.
    func childRef(for id: String, owner: String) -> String? {
        let matches = rows.filter { $0.delegateId == id }
        guard !matches.isEmpty else { return nil }
        let source = owner.prefix { $0 != ":" }
        let byChild = Dictionary(grouping: rows, by: \.childRef)
        func owned(_ row: SessionDelegate) -> Bool {
            var row = row
            var visited: Set<String> = [owner]
            while isValidTranscriptRef(row.childRef), row.childRef.prefix(while: { $0 != ":" }) == source,
                  visited.insert(row.childRef).inserted {
                if row.ownerRef == owner { return true }
                guard let parents = byChild[row.ownerRef], parents.count == 1, let parent = parents.first,
                      parent.rootRef == row.rootRef,
                      row.parentDelegateId.isEmpty || row.parentDelegateId == parent.delegateId else { return false }
                row = parent
            }
            return false
        }
        let targets = Set(matches.filter(owned).map(\.childRef))
        return targets.count == 1 ? targets.first : nil
    }
}

extension ThreadModel {
    var agentResolver: InlineAgentResolver { InlineAgentResolver(ref: ref, model: self) }
}

/// A recorded receipt can identify its child even when the parent is offline.
/// Resolving a bare delegate id needs the owner's live projection.
struct InlineAgentResolver {
    let ref: String
    let model: ThreadModel?
    /// The ID of the hub serving this client, when the session's handshake
    /// named it. The hub names its own sessions by that ID in what a bridge
    /// delivers to a host, and they are this client's local sessions.
    var servingHubID: String?
    /// The source IDs the hub's navigation manifest lists. A sender recorded
    /// in one of this hub's own sessions opens when its ref names one of
    /// them: a hub that dialed this one is recorded by its hub ID, which names
    /// no host this hub lists, and this client cannot open a session there. A
    /// host name recorded in a remote hub's session is that hub's name for a
    /// machine, which this hub may spell differently, so it opens nothing.
    var hosts: Set<String> = []
    /// The session's agents as its Agents list holds them, as far as they are
    /// loaded. They name an agent the record itself does not.
    var roster: [SessionDelegate] = []
    static let tools: Set<String> = ["delegate", "delegate_send", "job_send_message", "job_status", "job_read_output", "job_list", "job_stop"]

    func inlineAgents(for item: ItemModel) -> [InlineAgent] {
        guard item.type == "commandExecution", item.prevalOnly != true else { return [] }
        switch item.toolName ?? "" {
        case let tool where AgentLink.covers(tool):
            let launch = item.toolName == "delegate"
            let state = item.raw?.objectMembers
            guard state?.string("type").map({ $0 == "delegate" }) != false else { return [] }
            // Only a launch's output is a receipt. A send's output is the delegate's own prose.
            let receipt = launch ? parseJSONObject(item.output) : nil
            let outline = item.outlineMeta?.delegate
            let arguments = parseArguments(item.argumentsJSON)
            if let recipient = messagedSession(arguments) { return [session(recipient, name: nil)].compactMap { $0 } }
            let id = state?.string("delegate_id") ?? receipt?.string("delegate_id") ?? outline?.delegateId.nonBlank
                ?? (launch ? nil : arguments.string("to") ?? arguments.string("target"))
            guard id?.nonBlank != nil else { return [] }
            let recorded = state?.string("transcript_ref") ?? receipt?.string("transcript_ref")
            let child = recordedChildRef(recorded) ?? outline?.transcriptRef.nonBlank
            let name = state?.string("name") ?? receipt?.string("name") ?? arguments.string("name")
            return [agent(id: id, ref: child, name: name)].compactMap { $0 }
        case "job_status", "job_read_output", "job_stop":
            return [jobAgent(item.raw)].compactMap { $0 }
        case "job_list":
            var seen: Set<InlineAgent.Target> = []
            return (item.raw?["items"]?.arrayElements ?? []).compactMap { jobAgent($0) }
                .filter { seen.insert($0.target).inserted }
        default:
            return []
        }
    }

    func inlineAgent(for notification: SteeringNotification) -> InlineAgent? {
        if notification.source == .session { return session(notification.transcriptRef, name: notification.name) }
        guard notification.source == .delegate else { return nil }
        return agent(id: notification.delegateId, ref: recordedChildRef(notification.transcriptRef), name: notification.name)
    }

    /// Another session on the host that recorded `recorded`, on a host this
    /// hub lists, or on the serving hub's own sessions; nil for one this
    /// conversation cannot reach.
    private func session(_ recorded: String?, name: String?) -> InlineAgent? {
        if let recorded, let hub = servingHubID, recorded.hasPrefix(hub + ":") {
            let own = "local:" + recorded.dropFirst(hub.count + 1)
            return InlineAgent(target: .session(own), name: name ?? own)
        }
        guard let other = recordedChildRef(recorded), isValidTranscriptRef(other), other != ref else { return nil }
        let source = other.prefix { $0 != ":" }
        let viewed = ref.prefix { $0 != ":" }
        guard source == viewed || (viewed == "local" && hosts.contains(String(source))) else { return nil }
        return InlineAgent(target: .session(other), name: name ?? other)
    }

    /// A producer records its own children as local. A controller may have
    /// qualified the receipt already. Only the producer's local spelling is relative.
    private func recordedChildRef(_ child: String?) -> String? {
        guard let child, child.hasPrefix("local:"), let colon = ref.firstIndex(of: ":") else { return child }
        return String(ref[..<colon]) + String(child.dropFirst("local".count))
    }

    func jobAgent(_ row: JSONValue?) -> InlineAgent? {
        guard row?["type"]?.stringValue == "delegate" else { return nil }
        let child = recordedChildRef(row?["transcript_ref"]?.stringValue)
        return agent(id: row?["id"]?.stringValue, ref: child,
                     name: row?["name"]?.stringValue ?? row?["description"]?.stringValue)
    }

    fileprivate func agent(id: String?, ref explicitRef: String?, name: String?) -> InlineAgent? {
        let source = ref.prefix(while: { $0 != ":" })
        func labelled(_ target: InlineAgent.Target, description: String? = nil) -> InlineAgent {
            if let known = name?.trimmed.nonBlank ?? target.entry(in: roster)?.name.trimmed.nonBlank {
                return InlineAgent(target: target, name: known)
            }
            guard let description = description?.trimmed.nonBlank else { return InlineAgent(target: target, name: target.id) }
            return InlineAgent(target: target, name: description, isNamedByDescription: true)
        }
        func target(_ child: String, description: String? = nil) -> InlineAgent? {
            guard isValidTranscriptRef(child), child != ref, source != "job",
                  child.prefix(while: { $0 != ":" }) == source else { return nil }
            return labelled(.transcript(child), description: description)
        }
        if let explicitRef = explicitRef?.nonBlank { return target(explicitRef) }
        guard let id = id?.nonBlank, isDelegateID(id) else { return nil }
        var match: InlineAgent?
        for row in model?.delegates ?? [] where row.delegateId == id {
            guard let model, let ref = row.ownedChildRef(of: model),
                  let child = target(ref, description: row.description) else { continue }
            if let match, match.ref != child.ref { return nil }
            match = child
        }
        if let retained = model?.delegateRefs[id] {
            guard retained.count == 1, let child = retained.first, match == nil || match?.ref == child else { return nil }
            return match ?? target(child)
        }
        return match ?? labelled(.delegateID(id))
    }
}

/// The session a `delegate_send` call messages, as recorded; nil when it
/// messages an agent. A Manager's send, which carries an `input_mode`, gives a
/// session its person's input and is no message between sessions.
func messagedSession(_ arguments: [String: JSONValue]) -> String? {
    guard arguments["input_mode"] == nil, let to = arguments.string("to"), isValidTranscriptRef(to) else { return nil }
    return to
}
