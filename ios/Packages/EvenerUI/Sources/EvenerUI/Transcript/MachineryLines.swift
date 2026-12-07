import EvenerCore
import EvenerDesign
import SwiftUI

/// The title, target and preview share the conversation's reading edge.
struct MachineryLine<Detail: View>: View {
    let title: Text
    var symbol: String?
    var titleInk: Color = Theme.inkSecondary
    var titleLineLimit: Int?
    @ViewBuilder let detail: Detail

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            HStack(alignment: .firstTextBaseline, spacing: 5) {
                title
                    .textStyle(.supporting)
                    .foregroundStyle(titleInk)
                    .lineLimit(titleLineLimit)
                    .multilineTextAlignment(.leading)
                if let symbol {
                    Image(systemName: symbol)
                        .font(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
            }
            detail
        }
        .padding(.vertical, 6)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(Rectangle())
    }
}

/// One tool call: its glyph, the agent's stated intent, and its target.
struct StepLine: View, Equatable {
    @Environment(AppModel.self) private var app
    let step: TranscriptRow
    let scope: SessionScope
    let agents: [InlineAgent]
    let expandsTools: Bool
    let file: WorkingFile?
    let openFile: (WorkingFile) -> Void
    let openAgent: (InlineAgent) -> Void
    let openEvidence: () -> Void

    nonisolated static func == (lhs: StepLine, rhs: StepLine) -> Bool {
        lhs.step == rhs.step && lhs.scope === rhs.scope && lhs.agents == rhs.agents && lhs.expandsTools == rhs.expandsTools && lhs.file == rhs.file
    }

    var body: some View {
        if case .activity(let activity) = step.content {
            let recordedJobs = activity.intentOnly ? nil : scope.recordedJobList(for: activity.item)
            let recordedStatus = activity.intentOnly ? nil : scope.recordedJobStatus(for: activity.item)
            let statusAgent: InlineAgent? = if case .agent(let agent) = recordedStatus?.destination { agent } else { nil }
            let shellStatus: RecordedJob? = if case .log = recordedStatus?.destination { recordedStatus } else { nil }
            let words = StepWords(activity, cwd: scope.thread.model?.cwd)
            let failed = activity.state == .failed
            let summaryTarget: String? = if case .askUser(let headers) = activity.summary {
                headers?.first ?? nil
            } else {
                activity.item.outlineMeta?.summaryTarget
            }
            let agentName = agents.count == 1 ? agents[0].name : statusAgent?.name
            let target = agentName ?? (activity.intentOnly ? nil : (words.target ?? summaryTarget))
            // A command with no authored intent can speak for itself. The
            // terminal symbol supplies the context on the compact row.
            let commandTitle: String? = if case .shell = activity.summary, activity.intent == nil { target } else { nil }
            let linksFile = file != nil && agents.isEmpty
            let label = MachineryLine(
                title: commandTitle.map { Text(verbatim: $0).monospaced() } ?? Text(verbatim: words.intent),
                symbol: words.symbol,
                titleInk: failed ? Signal.failed.ink : Theme.accentInk,
                titleLineLimit: commandTitle == nil ? nil : 2
            ) {
                StepTarget(
                    target: commandTitle == nil && !linksFile ? target : nil, exitCode: activity.exitCode, failed: failed)
            }
            if let list = recordedJobs {
                Button(action: openEvidence) { label }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("transcript.step")
                RecordedJobRows(list: list, scope: scope, showEvidence: openEvidence)
            } else if let job = shellStatus, let destination = job.destination {
                HStack(spacing: 8) {
                    Button {
                        Task { await app.router.open(destination, from: scope) }
                    } label: {
                        RecordedJobRow(job: job, isAction: true)
                            .textSelection(.disabled)
                    }
                    .buttonStyle(.plain)
                    .accessibilityHint(Text("Opens the job log"))
                    .accessibilityIdentifier("transcript.job.\(job.id)")
                    Button(action: openEvidence) {
                        Label("Show tool details", systemImage: "doc.text.magnifyingglass")
                            .labelStyle(.iconOnly)
                            .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                    }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("transcript.step")
                }
            } else if activity.toolName == "job_list", !agents.isEmpty {
                Button(action: openEvidence) { label }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("transcript.step")
                AgentTranscriptRows(agents: agents, identifier: "transcript.listAgent", showAll: openEvidence, open: openAgent)
            } else if let agent = agents.first ?? statusAgent {
                Button { openAgent(agent) } label: { label }
                    .buttonStyle(.plain)
                    .accessibilityElement(children: .combine)
                    .accessibilityHint(Text("Opens the agent’s conversation"))
                    .accessibilityIdentifier("transcript.agent.\(agent.id)")
                    .contextMenu { evidenceAction }
            } else {
                VStack(alignment: .leading, spacing: 0) {
                    Button(action: openEvidence) { label }
                        .buttonStyle(.plain)
                        .accessibilityElement(children: .combine)
                        .accessibilityHint(Text("Shows what the call did"))
                        .accessibilityIdentifier("transcript.step")
                    if let file {
                        Button { openFile(file) } label: {
                            Text(verbatim: target ?? file.name)
                                .underline()
                                .textStyle(.code)
                                .multilineTextAlignment(.leading)
                                .fixedSize(horizontal: false, vertical: true)
                                .frame(minHeight: Metrics.minimumTarget, alignment: .leading)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .foregroundStyle(Theme.accentInk)
                        .accessibilityHint(Text("Opens the current working file"))
                        .accessibilityIdentifier("transcript.step.file." + file.name)
                    }
                }
            }
            if expandsTools, !activity.intentOnly, recordedJobs == nil, shellStatus == nil, statusAgent == nil,
               agents.isEmpty || failed || activity.toolName == "job_list" {
                InlineToolPreview(activity: activity, scope: scope)
            }
        }
    }

    private var evidenceAction: some View {
        Button(action: openEvidence) { Label("Show tool details", systemImage: "doc.text.magnifyingglass") }
    }
}

/// Each agent a recorded call names can be opened independently, even if two share a display name.
struct AgentTranscriptRows: View {
    let agents: [InlineAgent]
    let identifier: String
    var showAll: (() -> Void)?
    let open: (InlineAgent) -> Void
    @State private var evidenceLimit = 20

    var body: some View {
        let displayed = agents.prefix(showAll == nil ? evidenceLimit : 3)
        let names = Dictionary(grouping: displayed, by: \.name)
        ForEach(displayed) { agent in
            Button { open(agent) } label: {
                HStack(spacing: 8) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(verbatim: agent.name).textStyle(.supporting).foregroundStyle(Theme.accentInk)
                        if (names[agent.name]?.count ?? 0) > 1, agent.name != agent.id {
                            Text(verbatim: agent.id).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    Image(systemName: "person").foregroundStyle(Theme.inkTertiary).accessibilityHidden(true)
                    Spacer()
                }
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityHint(Text("Opens the agent’s conversation"))
            .accessibilityIdentifier("\(identifier).\(agent.id)")
        }
        if displayed.count < agents.count {
            Button {
                if let showAll { showAll() } else { evidenceLimit += 20 }
            } label: {
                Text("Show ^[\(showAll == nil ? min(20, agents.count - displayed.count) : agents.count - displayed.count) more agent](inflect: true)")
                    .textStyle(.supporting)
                    .frame(minHeight: Metrics.minimumTarget)
            }
            .accessibilityIdentifier(identifier + ".more")
        }
    }
}

/// What follows a step's intent: its target in SF Mono, and how it ended
/// when that is worth saying.
private struct StepTarget: View {
    let target: String?
    /// A command's exit status, shown only when it is not zero.
    let exitCode: Int?
    let failed: Bool
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        if target != nil || failed || (exitCode ?? 0) != 0 {
            VStack(alignment: .leading, spacing: 3) {
                if let target {
                    Text(verbatim: target)
                        .textStyle(.code)
                        .lineLimit(dynamicTypeSize.isAccessibilitySize ? 4 : 1)
                        .truncationMode(.middle)
                        .fixedSize(horizontal: false, vertical: true)
                }
                Group {
                    if let exitCode, exitCode != 0 {
                        Text("Exit \(exitCode)", comment: "The command's nonzero exit status.")
                    } else if failed {
                        Text("Failed", comment: "Mark on a tool call that failed, in the transcript.")
                    }
                }
                .textStyle(.caption)
                .fontWeight(.medium)
                .foregroundStyle(failed ? Signal.failed.ink : Theme.inkSecondary)
                .layoutPriority(1)
            }
            .foregroundStyle(Theme.inkTertiary)
        }
    }
}

/// The line a long settled run folds to. Tapping it opens the run in place.
struct FoldLine: View, Equatable {
    let fold: RunFold
    let toggle: () -> Void

    nonisolated static func == (lhs: FoldLine, rhs: FoldLine) -> Bool {
        lhs.fold == rhs.fold
    }

    var body: some View {
        Button(action: toggle) {
            MachineryLine(
                title: fold.isOpen ? Text("Hide \(MachineryWords.fold(fold.summary))") : Text("Show \(MachineryWords.fold(fold.summary))"),
                titleInk: Theme.accentInk
            ) {
                if fold.summary.failed > 0 {
                    Text("\(fold.summary.failed) failed", comment: "On a folded run of tool calls: how many of them failed.")
                        .textStyle(.caption)
                        .fontWeight(.medium)
                        .foregroundStyle(Signal.failed.ink)
                }
            }
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .combine)
        .accessibilityValue(foldedValue(fold.isOpen))
        .accessibilityHint(Text(verbatim: MachineryWords.foldDetail(fold.summary)))
        .accessibilityIdentifier("transcript.fold")
    }
}

/// A thought, folded to one line that opens to its text.
struct ThoughtLine: View, Equatable {
    let text: String
    let duration: TimeInterval?
    let isOpen: Bool
    let toggle: () -> Void

    nonisolated static func == (lhs: ThoughtLine, rhs: ThoughtLine) -> Bool {
        lhs.text == rhs.text && lhs.duration == rhs.duration && lhs.isOpen == rhs.isOpen
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Button(action: toggle) {
                MachineryLine(title: text.isEmpty ? words : (isOpen ? Text("\(words) · Hide") : Text("\(words) · Show")),
                              titleInk: text.isEmpty ? Theme.inkSecondary : Theme.accentInk) {
                    EmptyView()
                }
            }
            .buttonStyle(.plain)
            .disabled(text.isEmpty)
            .accessibilityElement(children: .combine)
            .accessibilityLabel(words)
            .accessibilityValue(foldedValue(isOpen))
            if isOpen {
                OpenedText(text: text)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.thought")
    }

    private var words: Text {
        MachineryWords.thought(duration: duration)
    }

}

/// A thought reads from the same margin as the surrounding conversation.
struct OpenedText: View {
    let text: String

    var body: some View {
        Text(verbatim: text)
            .font(.system(.subheadline, design: .serif, weight: .regular))
            .lineHeight(.multiple(factor: 1.4))
            .foregroundStyle(Theme.inkSecondary)
            .textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.bottom, 10)
            .accessibilityIdentifier("transcript.opened")
    }
}

/// What VoiceOver says of something that folds.
func foldedValue(_ isOpen: Bool) -> Text {
    isOpen
        ? Text("Open", comment: "VoiceOver value of something in the transcript that folds, when it is open.")
        : Text("Folded", comment: "VoiceOver value of something in the transcript that folds, when it is folded.")
}
