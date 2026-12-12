import EvenerCore
import EvenerDesign
import SwiftUI

struct RecordedJobRows: View {
    let list: RecordedJobList
    let scope: SessionScope
    var showEvidence: (() -> Void)?
    @State private var evidenceLimit = 20
    @Environment(AppModel.self) private var app

    private var area: String { showEvidence == nil ? "evidence" : "transcript" }

    var body: some View {
        let visible = list.jobs.prefix(showEvidence == nil ? evidenceLimit : 3)
        let titles = Dictionary(grouping: list.jobs, by: \.title)
        VStack(alignment: .leading, spacing: 4) {
            ForEach(visible.indices, id: \.self) { index in
                let job = visible[index]
                let showsIdentity = (titles[job.title]?.count ?? 0) > 1 && job.title != job.id
                RecordedJobRow(job: job, area: area, showsIdentity: showsIdentity,
                               go: job.destination.map { destination in
                                   { Task { await app.router.open(destination, from: scope) } }
                               })
                if showEvidence == nil, let assignment = job.assignment,
                   assignment != job.description, assignment != job.title {
                    DisclosureGroup("Recorded assignment") {
                        Text(verbatim: assignment)
                            .textStyle(.supporting)
                            .textSelection(.enabled)
                    }
                    .textStyle(.caption)
                    .accessibilityIdentifier("evidence.job.assignment.\(job.id)")
                }
            }
            if visible.count < list.jobs.count {
                Button {
                    if let showEvidence { showEvidence() } else { evidenceLimit += 20 }
                } label: {
                    Label("Show more recorded jobs", systemImage: "list.bullet")
                        .textStyle(.supporting)
                        .frame(minHeight: Metrics.minimumTarget)
                }
                .accessibilityIdentifier("\(area).jobs.more")
            }
            count(visible: visible.count)
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("\(area).jobs.count")
        }
    }

    private func count(visible: Int) -> Text {
        if let total = list.total {
            if visible != list.jobs.count { return Text("\(visible) shown · \(list.jobs.count) of \(total) recorded") }
            return Text("\(list.jobs.count) of \(total) jobs recorded")
        }
        if visible != list.jobs.count { return Text("\(visible) shown · \(list.jobs.count) recorded") }
        return Text("^[\(list.jobs.count) recorded job](inflect: true)")
    }
}

/// A recorded job as a row that goes to it: a delegate's to its
/// conversation, any other to its log. What the record says of it sits
/// under its name.
struct RecordedJobRow: View {
    let job: RecordedJob
    /// The screen the row is on, which starts its identifier.
    let area: String
    var showsIdentity = false
    let go: (() -> Void)?

    var body: some View {
        DestinationRow(kind: kind, name: job.title, identifier: kind.identifier(area, target), go: go) {
            VStack(alignment: .leading, spacing: 3) {
                if showsIdentity { Text(verbatim: job.id).textStyle(.caption) }
                if let state = job.state { status(state).textStyle(.caption) }
                if let phase = job.phase, phase != "process_running" {
                    Text(verbatim: toolNameWords(phase)).textStyle(.caption)
                }
                if let description = job.description {
                    Text(verbatim: description).textStyle(.supporting).lineLimit(2)
                }
            }
            .foregroundStyle(Theme.inkSecondary)
        }
        .textSelection(.disabled)
    }

    private var kind: DestinationKind {
        switch job.destination {
        case .agent: .agent
        case .log: .job
        case nil: job.type == "delegate" ? .agent : .job
        }
    }

    /// The agent's ref for a row that opens an agent, else the job's id.
    private var target: String {
        if case .agent(let agent) = job.destination { return agent.id }
        return job.id
    }

    private func status(_ state: JobOutcome) -> Text {
        switch state {
        case .commandFailed: Text("Command failed")
        case .commandKilled: Text("Command killed")
        case .other(let value): Text(verbatim: toolNameWords(value))
        }
    }
}
