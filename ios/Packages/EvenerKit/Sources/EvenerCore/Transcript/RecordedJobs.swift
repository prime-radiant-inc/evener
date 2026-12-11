import AppWireTypes

/// A snapshot from a job tool result, in the producer's order and scope.
public struct RecordedJobList: Sendable {
    public let jobs: [RecordedJob]
    public let total: Int?
}

public struct RecordedJob: Sendable {
    public enum Destination: Equatable, Sendable {
        case agent(InlineAgent)
        case log(ownerRef: String, jobID: String)
    }

    public let id: String
    public let title: String
    public let description: String?
    public let assignment: String?
    public let type: String?
    public let state: JobOutcome?
    public let phase: String?
    public let destination: Destination?

    fileprivate init?(_ row: JSONValue, resolver: InlineAgentResolver) {
        guard let id = (row["id"] ?? row["job_id"])?.stringValue?.nonEmpty else { return nil }
        self.id = id
        type = row["type"]?.stringValue?.nonEmpty
        let details = row["description"]?.stringValue?.nonEmpty ?? row["task"]?.stringValue?.nonEmpty
        assignment = type == "delegate" ? row["task"]?.stringValue?.nonEmpty ?? details : nil
        let description = if type == "delegate", let details {
            Self.delegateSummary(details)
        } else { details }
        let title = row["name"]?.stringValue?.nonEmpty ?? description ?? id
        self.title = title
        self.description = description == title ? nil : description
        let status = row["status"]?.stringValue?.trimmed.nonEmpty
        state = status.map { JobOutcome(status: $0, reason: row["reason"]?.stringValue) }
        let phase = row["phase"]?.stringValue?.trimmed.nonEmpty
        self.phase = phase.flatMap { Self.normalizedState($0) == status.map(Self.normalizedState) ? nil : $0 }
        if let agent = resolver.jobAgent(row) {
            destination = .agent(agent)
        } else if type == "shell" {
            destination = Self.logDestination(id: id, row: row, ref: resolver.ref)
        } else {
            destination = nil
        }
    }

    private static func delegateSummary(_ text: String) -> String? {
        let summary = firstLine(text)
        let preview = summary.prefix(180)
        return (preview.endIndex == summary.endIndex ? summary : String(preview) + "…").nonEmpty
    }

    private static func normalizedState(_ text: String) -> String {
        toolNameWords(text.lowercased()).split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    private static func logDestination(id: String, row: JSONValue, ref: String) -> Destination? {
        guard id.hasPrefix("job_"), isValidTranscriptRef("job:\(id)"),
              let colon = ref.firstIndex(of: ":"), ref[..<colon] != "job" else { return nil }
        let recordedOwner = row["owner_session_id"]?.stringValue?.nonEmpty
        let owner: String
        if case .job(_, let encodedOwner) = SessionEntityLink(id) {
            guard recordedOwner == nil || recordedOwner == encodedOwner else { return nil }
            owner = encodedOwner
        } else if let recordedOwner {
            owner = recordedOwner
        } else { return nil }
        let ownerRef = "\(ref[..<colon]):\(owner)"
        guard isValidTranscriptRef(ownerRef) else { return nil }
        return .log(ownerRef: ownerRef, jobID: id)
    }
}

extension SessionScope {
    public func recordedJobList(for item: ItemModel) -> RecordedJobList? {
        InlineAgentResolver(ref: ref, model: thread.model).recordedJobList(for: item)
    }

    public func recordedJobStatus(for item: ItemModel) -> RecordedJob? {
        InlineAgentResolver(ref: ref, model: thread.model).recordedJobStatus(for: item)
    }
}

extension AppRouter {
    public func open(_ destination: RecordedJob.Destination, from scope: SessionScope) async {
        switch destination {
        case .agent(let agent): await open(agent, from: scope)
        case .log(let ownerRef, let jobID): push(.jobLog(ownerRef: ownerRef, jobId: jobID))
        }
    }
}

extension InlineAgentResolver {
    func recordedJobList(for item: ItemModel) -> RecordedJobList? {
        guard item.toolName == "job_list", !hasItemFailure(item), let state = item.raw?.objectMembers,
              let rows = state["items"]?.arrayElements else { return nil }
        let jobs = rows.compactMap { RecordedJob($0, resolver: self) }
        guard jobs.count == rows.count else { return nil }
        let total = state["total"]?.wholeNumberValue.flatMap { $0 >= jobs.count ? $0 : nil }
        return RecordedJobList(jobs: jobs, total: total)
    }

    func recordedJobStatus(for item: ItemModel) -> RecordedJob? {
        guard ["job_status", "job_read_output"].contains(item.toolName ?? ""), !hasItemFailure(item),
              let state = item.raw ?? toolJSONResult(item.output).map(JSONValue.object) else { return nil }
        return RecordedJob(state, resolver: self)
    }
}
