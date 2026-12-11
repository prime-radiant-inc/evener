import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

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
                // The agent's own words, so New York, but an aside's size:
                // its errands read quieter than its replies. The chevron
                // rides in the text, so it wraps with the last word.
                let intent = Text(verbatim: words.intent).italic()
                let mark = Text(FoldMark(isOpen: isOpen).image)
                    .font(FoldMark.font).foregroundStyle(FoldMark.ink)
                Text("\(intent)\u{00A0}\(mark)")
                    .textStyle(.aside)
                    .foregroundStyle(Theme.inkSecondary)
                    .multilineTextAlignment(.leading)
                    .fixedSize(horizontal: false, vertical: true)
                    // Inset as a fold line's words are, so wrapped intents
                    // in a run never read as one paragraph.
                    .padding(.vertical, FoldLine.inset)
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
        let status = scope.recordedJobStatus(for: activity.item)
        if let list = scope.recordedJobList(for: activity.item) {
            RecordedJobRows(list: list, scope: scope, showEvidence: openEvidence)
        } else if let job = status, let destination = job.destination, case .log = destination {
            Button {
                Task { await app.router.open(destination, from: scope) }
            } label: { RecordedJobRow(job: job, isAction: true).textSelection(.disabled) }
            .buttonStyle(.plain)
            .accessibilityHint(Text("Opens the job log"))
            .accessibilityIdentifier("transcript.job.\(job.id)")
        } else {
            let statusAgent: InlineAgent? = if case .agent(let agent) = status?.destination { agent } else { nil }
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
            FoldLine(words: countLabel, isOpen: isOpen)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(countLabel)
        .accessibilityValue(foldedValue(isOpen))
        .accessibilityIdentifier("transcript.actionGroup")
    }
}

/// The line of something in the transcript's machinery that folds, in the
/// app's own words: "Thought", "3 actions". SF a size under prose, in
/// secondary ink, from the leading margin, with the chevron that says
/// whether it is open.
private struct FoldLine: View {
    let words: Text
    let isOpen: Bool
    var folds = true

    /// How far a machinery line's words stand in from the top and bottom of
    /// its tap target, which they fill only at the largest text sizes.
    static let inset: CGFloat = 6

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 5) {
            words.textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
            if folds {
                FoldMark(isOpen: isOpen).image
                    .font(FoldMark.font).foregroundStyle(FoldMark.ink).accessibilityHidden(true)
            }
        }
        .padding(.vertical, Self.inset)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(Rectangle())
    }
}

/// The chevron every machinery line folds by.
private struct FoldMark {
    let isOpen: Bool
    static let font = Font.caption
    static let ink = Theme.inkTertiary

    var image: Image { Image(systemName: isOpen ? "chevron.down" : "chevron.forward") }
}

/// A thought, folded to one line that opens to its text.
struct ThoughtLine: View, Equatable {
    let text: String
    let duration: TimeInterval?
    let isOpen: Bool
    let toggle: () -> Void
    /// Parsed while the line is still folded, so it opens already set.
    @State private var content = MarkdownContent()

    nonisolated static func == (lhs: ThoughtLine, rhs: ThoughtLine) -> Bool {
        lhs.text == rhs.text && lhs.duration == rhs.duration && lhs.isOpen == rhs.isOpen
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Button(action: toggle) {
                FoldLine(words: words, isOpen: isOpen, folds: !text.isEmpty)
            }
            .buttonStyle(.plain)
            .disabled(text.isEmpty)
            .accessibilityElement(children: .combine)
            .accessibilityLabel(words)
            .accessibilityValue(foldedValue(isOpen))
            if isOpen {
                OpenedThought(content: content)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.thought")
        .task(id: text) { await content.update(text, isStreaming: false).value }
    }

    private var words: Text {
        MachineryWords.thought(duration: duration)
    }
}

/// A thought reads from the same margin as the surrounding conversation,
/// quieter than a reply.
private struct OpenedThought: View {
    let content: MarkdownContent

    var body: some View {
        MarkdownView(content, quiet: true)
            // Before its first parse lands, a thought that opens with the
            // transcript holds its source's height and shows none of it, so
            // its raw Markdown never flashes.
            .opacity(content.rows.isEmpty ? 0 : 1)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.bottom, 10)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.opened")
    }
}

/// What VoiceOver says of something that folds.
func foldedValue(_ isOpen: Bool) -> Text {
    isOpen
        ? Text("Open", comment: "VoiceOver value of something in the transcript that folds, when it is open.")
        : Text("Folded", comment: "VoiceOver value of something in the transcript that folds, when it is folded.")
}
