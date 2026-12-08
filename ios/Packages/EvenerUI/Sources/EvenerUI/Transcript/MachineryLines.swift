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

/// The title opens this call in place. Only its destinations navigate away.
struct StepLine: View, Equatable {
    @Environment(AppModel.self) private var app
    let step: TranscriptRow
    let scope: SessionScope
    let agents: [InlineAgent]
    let isOpen: Bool
    let toggle: () -> Void
    let file: WorkingFile?
    let openFile: (WorkingFile) -> Void
    let openAgent: (InlineAgent) -> Void
    let openEvidence: () -> Void

    nonisolated static func == (lhs: StepLine, rhs: StepLine) -> Bool {
        lhs.step == rhs.step && lhs.scope === rhs.scope && lhs.agents == rhs.agents && lhs.isOpen == rhs.isOpen && lhs.file == rhs.file
    }

    var body: some View {
        if case .activity(let activity) = step.content {
            let words = StepWords(activity, cwd: scope.thread.model?.cwd)
            Button(action: toggle) {
                let intent = Text(verbatim: words.intent).italic()
                let mark = Text(Image(systemName: isOpen ? "chevron.down" : "chevron.forward"))
                    .font(.caption.weight(.semibold))
                Text("\(intent)\u{00A0}\(mark)")
                    .textStyle(.prose)
                    .foregroundStyle(Theme.inkSecondary)
                    .multilineTextAlignment(.leading)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(Text(verbatim: words.intent))
            .accessibilityValue(foldedValue(isOpen))
            .accessibilityIdentifier("transcript.step")

            if activity.state == .failed {
                Label("Failed", systemImage: "exclamationmark.circle")
                    .textStyle(.caption).foregroundStyle(Signal.failed.ink)
            }
            if !activity.intentOnly || isOpen {
                VStack(alignment: .leading, spacing: 3) {
                    HStack(spacing: 5) {
                        let input = StepInput(activity: activity, words: words)
                        if let file, isOpen {
                            Button { openFile(file) } label: {
                                input.frame(minHeight: Metrics.minimumTarget).contentShape(Rectangle())
                            }
                            .buttonStyle(.plain)
                            .foregroundStyle(Theme.accentInk)
                            .accessibilityHint(Text("Opens the current working file"))
                            .accessibilityIdentifier("transcript.step.file." + file.name)
                        } else {
                            input.foregroundStyle(Theme.inkSecondary)
                                .accessibilityIdentifier("transcript.step.input")
                        }
                        if isOpen {
                            Spacer(minLength: 0)
                            Button(action: openEvidence) {
                                Label("Full tool details", systemImage: "doc.text.magnifyingglass")
                                    .labelStyle(.iconOnly)
                                    .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                            }
                            .buttonStyle(.plain)
                            .foregroundStyle(Theme.inkSecondary)
                            .accessibilityIdentifier("transcript.step.evidence")
                        }
                    }
                    if isOpen { result(activity) }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.bottom, 6)
                .background {
                    if isOpen {
                        RoundedRectangle(cornerRadius: 8).fill(Theme.inset).padding(.horizontal, -6)
                    }
                }
            }
        }
    }

    @ViewBuilder private func result(_ activity: Activity) -> some View {
        if let list = scope.recordedJobList(for: activity.item) {
            RecordedJobRows(list: list, scope: scope, showEvidence: openEvidence)
        } else if let job = scope.recordedJobStatus(for: activity.item), case .log = job.destination,
                  let destination = job.destination {
            Button {
                Task { await app.router.open(destination, from: scope) }
            } label: { RecordedJobRow(job: job, isAction: true).textSelection(.disabled) }
            .buttonStyle(.plain)
            .accessibilityHint(Text("Opens the job log"))
            .accessibilityIdentifier("transcript.job.\(job.id)")
        } else {
            let statusAgent: InlineAgent? = if case .agent(let agent) = scope.recordedJobStatus(for: activity.item)?.destination { agent } else { nil }
            if activity.toolName == "job_list", !agents.isEmpty {
                AgentTranscriptRows(agents: agents, identifier: "transcript.listAgent", showAll: openEvidence, open: openAgent)
            } else if let agent = agents.first ?? statusAgent {
                AgentTranscriptRows(agents: [agent], identifier: "transcript.agent", open: openAgent)
            }
            if (agents.isEmpty && statusAgent == nil) || activity.state == .failed || activity.toolName == "job_list" {
                InlineToolPreview(activity: activity, scope: scope)
            }
        }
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

/// A request at a glance. The evidence page owns the full recorded input.
private struct StepInput: View {
    let activity: Activity
    let words: StepWords
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            title.textStyle(.caption).fontWeight(.semibold)
            if let target = words.target ?? activity.item.outlineMeta?.summaryTarget {
                Text(verbatim: target)
                    .textStyle(literal ? .code : .caption)
                    .lineLimit(dynamicTypeSize.isAccessibilitySize ? nil : 1)
                    .truncationMode(.middle)
            }
        }
        .multilineTextAlignment(.leading)
        .accessibilityElement(children: .combine)
    }

    private var title: Text {
        switch activity.summary {
        case .readFile: Text("Read")
        case .editFile, .applyPatch: Text("Edit")
        case .writeFile: Text("Write")
        case .grep, .glob: Text("Search")
        case .listDir: Text("List")
        case .shell: Text("Shell")
        default: activity.summary?.evidenceTitle ?? Text(verbatim: activity.toolName.map(toolNameWords) ?? activity.item.type)
        }
    }

    private var literal: Bool {
        switch activity.summary {
        case .readFile, .editFile, .applyPatch, .writeFile, .grep, .glob, .listDir, .shell: true
        default: false
        }
    }
}

struct ActionGroupLine: View {
    let count: Int
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        let countLabel = Text("^[\(count) action](inflect: true)")
        Button(action: toggle) {
            HStack(spacing: 8) {
                rule
                countLabel.textStyle(.supporting).fontWeight(.medium).layoutPriority(1)
                Image(systemName: isOpen ? "chevron.down" : "chevron.forward").font(.caption.weight(.semibold))
                rule
            }
            .foregroundStyle(Theme.inkSecondary)
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(countLabel)
        .accessibilityValue(foldedValue(isOpen))
        .accessibilityIdentifier("transcript.actionGroup")
    }

    private var rule: some View { Rectangle().fill(Theme.hairline).frame(height: 1).accessibilityHidden(true) }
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
                MachineryLine(title: words, symbol: text.isEmpty ? nil : (isOpen ? "chevron.down" : "chevron.forward")) {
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
