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
                if let destination = job.destination {
                    Button {
                        Task { await app.router.open(destination, from: scope) }
                    } label: {
                        RecordedJobRow(job: job, isAction: true, showsIdentity: showsIdentity)
                            .textSelection(.disabled)
                    }
                    .buttonStyle(.plain)
                    .accessibilityHint(hint(to: destination))
                    .accessibilityIdentifier(identifier(job, to: destination))
                } else {
                    RecordedJobRow(job: job, isAction: false, showsIdentity: showsIdentity)
                }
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

    private func identifier(_ job: RecordedJob, to destination: RecordedJob.Destination) -> String {
        switch destination {
        case .agent(let agent):
            return area == "evidence" ? "evidence.agent.\(agent.id)" : "transcript.listAgent.\(agent.id)"
        case .log:
            return "\(area).job.\(job.id)"
        }
    }

    private func hint(to destination: RecordedJob.Destination) -> Text {
        switch destination {
        case .agent: Text("Opens the agent’s conversation")
        case .log: Text("Opens the job log")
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

struct RecordedJobRow: View {
    let job: RecordedJob
    let isAction: Bool
    var showsIdentity = false

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: job.type == "delegate" ? "person" : "terminal")
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 3) {
                Text(verbatim: job.title)
                    .textStyle(.rowTitle)
                    .foregroundStyle(isAction ? Theme.accentInk : Theme.ink)
                    .lineLimit(2)
                if showsIdentity { Text(verbatim: job.id).textStyle(.caption).foregroundStyle(Theme.inkSecondary) }
                if let state = job.state {
                    status(state).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                }
                if let phase = job.phase, phase != "process_running" {
                    Text(verbatim: toolNameWords(phase)).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                }
                if let description = job.description {
                    Text(verbatim: description).textStyle(.supporting).lineLimit(2)
                }
            }
            Spacer(minLength: 0)
        }
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(.interaction, Rectangle())
    }

    private func status(_ state: JobOutcome) -> Text {
        switch state {
        case .commandFailed: Text("Command failed")
        case .commandKilled: Text("Command killed")
        case .other(let value): Text(verbatim: toolNameWords(value))
        }
    }
}
