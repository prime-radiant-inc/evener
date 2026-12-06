import EvenerCore
import EvenerDesign
import SwiftUI

// The transcript's machinery: one quiet line for each thought, tool call and
// folded run. Every line is a control at least a tap target tall, and its
// glyph sits in one column so a stack of lines reads as a list.

/// The shape every machinery line shares: a glyph, what the line says, and
/// what follows it at the trailing edge.
struct MachineryLine<Detail: View>: View {
    let symbol: String
    var symbolInk: Color = Theme.inkTertiary
    /// A fold's chevron points down while what it folds is open.
    var symbolTurnedDown = false
    /// A call leads to its evidence and gives its command or path a line of its own.
    var opensEvidence = false
    var showsChevron = true
    var titleLineLimit: Int?
    let title: Text
    @ViewBuilder let detail: Detail

    // The glyph column is as wide as a footnote symbol needs at the text
    // size in use, so the titles of a stack of lines share one edge.
    @ScaledMetric(relativeTo: .footnote) private var glyphWidth: CGFloat = 20
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // At the largest sizes a line holds a few words, so what follows the
        // title goes under it instead of squeezing it.
        let layout = opensEvidence || dynamicTypeSize.isAccessibilitySize
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: 2))
            : AnyLayout(HStackLayout(alignment: .firstTextBaseline, spacing: 8))
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: symbol)
                .font(.system(.footnote, design: .default, weight: .regular))
                .foregroundStyle(symbolInk)
                .rotationEffect(.degrees(symbolTurnedDown ? 90 : 0))
                .frame(width: glyphWidth)
                .accessibilityHidden(true)
            layout {
                title
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .lineLimit(titleLineLimit)
                    .multilineTextAlignment(.leading)
                detail
            }
            if opensEvidence && showsChevron {
                Spacer(minLength: 0)
                Image(systemName: "chevron.forward")
                    .font(.caption2.weight(.semibold))
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityHidden(true)
            }
        }
        .padding(.vertical, 6)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .contentShape(Rectangle())
    }
}

/// One tool call: its glyph, the agent's stated intent, and its target.
struct StepLine: View, Equatable {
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
            let words = StepWords(activity, cwd: scope.thread.model?.cwd)
            let failed = activity.state == .failed
            let summaryTarget: String? = if case .askUser(let headers) = activity.summary {
                headers?.first ?? nil
            } else {
                activity.item.outlineMeta?.summaryTarget
            }
            let target = agents.count == 1 ? agents[0].name : (activity.intentOnly ? nil : (words.target ?? summaryTarget))
            // A command with no authored intent can speak for itself. The
            // terminal symbol supplies the context on the compact row.
            let commandTitle: String? = if case .shell = activity.summary, activity.intent == nil { target } else { nil }
            let label = MachineryLine(
                symbol: failed ? "exclamationmark.triangle" : words.symbol,
                symbolInk: failed ? Signal.failed.ink : Theme.inkTertiary,
                opensEvidence: true,
                showsChevron: file == nil || !agents.isEmpty,
                titleLineLimit: commandTitle == nil ? nil : 2,
                title: commandTitle.map { Text(verbatim: $0).monospaced() } ?? Text(verbatim: words.intent)
            ) {
                StepTarget(
                    target: commandTitle == nil ? target : nil, exitCode: activity.exitCode, failed: failed)
            }
            if activity.toolName == "job_list", !agents.isEmpty {
                Button(action: openEvidence) { label }
                    .buttonStyle(.plain)
                    .accessibilityIdentifier("transcript.step")
                AgentTranscriptRows(agents: agents, identifier: "transcript.listAgent", showAll: openEvidence, open: openAgent)
                    .padding(.leading, 28)
            } else if let agent = agents.first {
                Button { openAgent(agent) } label: { label }
                    .buttonStyle(.plain)
                    .accessibilityElement(children: .combine)
                    .accessibilityHint(Text("Opens the agent’s conversation"))
                    .accessibilityIdentifier("transcript.agent.\(agent.id)")
                    .contextMenu { evidenceAction }
            } else {
                HStack(spacing: 4) {
                    Button(action: openEvidence) { label }
                        .buttonStyle(.plain)
                        .accessibilityElement(children: .combine)
                        .accessibilityHint(Text("Shows what the call did"))
                        .accessibilityIdentifier("transcript.step")
                    if let file {
                        Button { openFile(file) } label: {
                            Label("Open \(file.name)", systemImage: "folder")
                                .labelStyle(.iconOnly)
                                .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                        }
                        .buttonStyle(.plain)
                        .foregroundStyle(Theme.accentInk)
                        .accessibilityIdentifier("transcript.step.file." + file.name)
                    }
                }
            }
            if expandsTools, !activity.intentOnly, agents.isEmpty || failed || activity.toolName == "job_list" {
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
                    Image(systemName: "person").foregroundStyle(Theme.inkTertiary)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(verbatim: agent.name).textStyle(.supporting)
                        if (names[agent.name]?.count ?? 0) > 1, agent.name != agent.id {
                            Text(verbatim: agent.id).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    Spacer()
                    PushChevron()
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
                symbol: "chevron.right", symbolTurnedDown: fold.isOpen,
                title: Text(verbatim: MachineryWords.fold(fold.summary))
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
                // The chevron is part of the words, so it stays at their end
                // where the largest sizes set a line's detail under it.
                MachineryLine(symbol: "sparkle", title: Text("\(words) \(chevron)", comment: "A thought's line: its words, then the chevron that opens it.")) {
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

    private var chevron: Text {
        Text(Image(systemName: isOpen ? "chevron.down" : "chevron.right"))
            .font(.system(.caption2, design: .default, weight: .semibold))
            .foregroundStyle(Theme.inkTertiary)
    }
}

/// What a fold opens to: the text it held back, set quieter than a reply
/// and hung under the line it belongs to.
struct OpenedText: View {
    let text: String

    @ScaledMetric(relativeTo: .footnote) private var indent: CGFloat = 28

    var body: some View {
        Text(verbatim: text)
            .font(.system(.subheadline, design: .serif, weight: .regular))
            .lineHeight(.multiple(factor: 1.4))
            .foregroundStyle(Theme.inkSecondary)
            .textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.leading, indent)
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
