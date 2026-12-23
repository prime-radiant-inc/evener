import AppWireTypes

/// What a page about a job, a watch or a message names as its subject: the
/// thing the call was about, by a name a person knows it by. Never an id.
public enum CallSubject: Hashable, Sendable {
    /// A job's command.
    case command(String)
    /// An agent's name.
    case agent(String)
    /// The note a watch was given.
    case note(String)
    /// The session the call belongs to.
    case thisSession
    /// The session that started this one.
    case parentSession
}

/// What the session has loaded that a call may name: its jobs, its agents
/// and its watches.
public struct SessionSubjects: Sendable {
    public var jobs: [JobActivityJob]
    public var delegates: [SessionDelegate]
    public var watches: [SessionWatch]

    public init(jobs: [JobActivityJob], delegates: [SessionDelegate], watches: [SessionWatch]) {
        self.jobs = jobs
        self.delegates = delegates
        self.watches = watches
    }
}

extension CallSubject {
    /// The subject of a job checked or stopped, a watch inspected or
    /// cleared, or a message sent; nil for any other call, and when the app
    /// knows the thing only by an id. `agent` is the agent the call names,
    /// as `SessionScope.inlineAgents(for:)` resolves it.
    public init?(summary: ToolSummary, evidence: ToolEvidence, agent: InlineAgent?, session: SessionSubjects) {
        let subject: CallSubject?
        switch summary {
        case .jobStatus(let job, _), .jobStop(let job, _):
            subject = agent?.knownName.map(CallSubject.agent) ?? job.flatMap(session.named)
        case .message:
            subject = (agent?.knownName ?? summary.recipientName).map(CallSubject.agent)
        case .jobWatch:
            subject = Self.watch(evidence, in: session)
        default:
            subject = nil
        }
        guard let subject else { return nil }
        self = subject
    }

    /// The job a page must read by its id to name its subject: the call's
    /// job, or the one its watch watched, when the app has no other name for
    /// it and none of the loaded jobs has that id.
    public static func unloadedJob(
        summary: ToolSummary, evidence: ToolEvidence, agent: InlineAgent?, session: SessionSubjects
    ) -> String? {
        guard CallSubject(summary: summary, evidence: evidence, agent: agent, session: session) == nil else {
            return nil
        }
        let id: String?
        switch summary {
        case .jobStatus(let job, _), .jobStop(let job, _): id = job
        case .jobWatch: id = watchRow(evidence)?.row.source
        default: id = nil
        }
        guard let id, id.hasPrefix("job_"), !session.jobs.contains(where: { $0.jobId == id }) else { return nil }
        return id
    }

    /// The watch an inspect or a clear was about, as its result records it.
    private static func watchRow(_ evidence: ToolEvidence) -> (operation: String, row: WatchToolResult.Row)? {
        guard case .watch(let operation, let state) = evidence, operation == "inspect" || operation == "clear",
              let row = WatchToolResult(operation: operation, state: state)?.rows.first else { return nil }
        return (operation, row)
    }

    /// A watch inspected is named by what its result says; a watch cleared,
    /// whose result carries no note, by the one session watch with its id,
    /// else by what its result says it watched.
    private static func watch(_ evidence: ToolEvidence, in session: SessionSubjects) -> CallSubject? {
        guard let found = watchRow(evidence) else { return nil }
        let (operation, row) = found
        if let note = row.note { return .note(note) }
        if operation == "clear", let id = row.id {
            let matches = session.watches.filter { $0.watch.id == id }
            if matches.count == 1, let watch = matches.first,
               let subject = WatchRow(watch).note.map(CallSubject.note) ?? session.watched(watch.watchedSource) {
                return subject
            }
        }
        return row.source.flatMap(session.watched)
    }
}

extension ToolSummary {
    /// The name a message's call recorded for its recipient; nil when it
    /// recorded only an address (an id, a session's ref, or an alias such as
    /// "caller"), and for any other call.
    public var recipientName: String? {
        guard case .message(let to?) = self, !isDelegateID(to), !isValidTranscriptRef(to),
              !to.hasPrefix("job_"), !["caller", "main", "watched"].contains(to)
        else { return nil }
        return to
    }
}

extension SessionSubjects {
    /// What a watch's source names: the session itself, its parent, or a
    /// job or agent the session has loaded.
    func watched(_ source: String) -> CallSubject? {
        switch source {
        case "self": .thisSession
        case "parent": .parentSession
        default: named(source)
        }
    }

    /// A job's command or an agent's name, for the job or delegate id given.
    func named(_ id: String) -> CallSubject? {
        if let job = jobs.first(where: { $0.jobId == id }) {
            let subject = jobLogSubject(job: job, jobId: id)
            if subject.isCommand { return .command(subject.text) }
        }
        // A delegate id alone can repeat under two child sessions; then it
        // names neither agent.
        let matches = delegates.filter { $0.delegateId == id }
        guard matches.count == 1, let delegate = matches.first else { return nil }
        // A delegate with no name, description or task is titled by its ref.
        let title = subagentTitle(delegate)
        return title == delegate.childRef ? nil : .agent(title)
    }
}

extension InlineAgent {
    /// The agent's name, unless it is known only by its id.
    var knownName: String? { name == id ? nil : name }
}
