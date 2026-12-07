import AppWireTypes
import Foundation

/// The search terms understood by the session's Agents, Jobs and Saved links lists.
public struct SessionObjectQuery {
    private let term: String

    public init(_ text: String) {
        term = text.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    public var isActive: Bool { !term.isEmpty }

    public func matches(_ agent: SubagentRow) -> Bool {
        contains(
            agent.title, agent.delegate.name, agent.delegateId, agent.childRef,
            agent.parentTitle ?? "", agent.parentRef, agent.delegate.parentDelegateId
        )
    }

    public func matches(_ job: ShellJobRow) -> Bool {
        contains(job.title, job.job.description, job.job.command, job.job.jobId)
    }

    public func matches(_ link: SessionURL) -> Bool {
        contains(link.label, link.url)
    }

    private func contains(_ fields: String...) -> Bool {
        !isActive || fields.contains { $0.localizedStandardContains(term) }
    }
}
