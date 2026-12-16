import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// The title opens this call in place. Only its destinations navigate away.
struct StepLine: View, Equatable {
    @Environment(AppModel.self) private var app
    @ScaledMetric(relativeTo: .caption) private var markSlot: CGFloat = StepColumn.mark
    /// The column the kind glyph reserves; every line the step shows stands
    /// in it.
    private var column: CGFloat { StepColumn.width(mark: markSlot) }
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
                    .font(MachineryMark.font).foregroundStyle(MachineryMark.ink)
                // The kind of errand leads the line, as it does on the web: a
                // run of calls then reads as its kinds before its words. The
                // glyph holds its own column, and everything the step shows
                // stands in the column beside it, so a long intent keeps one
                // left edge.
                VStack(alignment: .leading, spacing: 0) {
                    HStack(alignment: .firstTextBaseline, spacing: StepColumn.gap) {
                        Image(systemName: activity.symbol)
                            .font(MachineryMark.font)
                            .foregroundStyle(MachineryMark.ink)
                            .frame(width: markSlot)
                            .accessibilityHidden(true)
                        Text("\(intent)\u{00A0}\(mark)")
                            .textStyle(.aside)
                            .foregroundStyle(Theme.inkSecondary)
                            .multilineTextAlignment(.leading)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    // A failure is part of the step: under its words, at its edge.
                    if activity.state == .failed {
                        Label("Failed", systemImage: "exclamationmark.circle")
                            .textStyle(.caption).foregroundStyle(Signal.failed.ink)
                            .padding(.top, 2)
                            .padding(.leading, column)
                    }
                }
                // Inset as a fold line's words are, so wrapped intents
                // in a run never read as one paragraph.
                .modifier(FoldLineTarget())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(
                activity.state == .failed ? Text("\(words.intent). Failed") : Text(verbatim: words.intent))
            .accessibilityValue(foldedValue(isOpen))
            .accessibilityIdentifier("transcript.step")

            if !activity.intentOnly || isOpen {
                VStack(alignment: .leading, spacing: 3) {
                    HStack(spacing: 5) {
                        let input = StepInput(activity: activity, words: words)
                        if isOpen, case .message = activity.summary, let agent = agents.first {
                            DestinationRow(kind: .agent, event: Text("Message to"), name: agent.name,
                                           identifier: DestinationKind.agent.identifier("transcript", agent.id),
                                           go: { openAgent(agent) })
                        } else if let file, isOpen {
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
                .padding(.leading, column)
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
        if case .message = activity.summary {
            InlineToolPreview(activity: activity, scope: scope)
        } else if let list = scope.recordedJobList(for: activity.item) {
            RecordedJobRows(list: list, scope: scope, showEvidence: openEvidence)
        } else if let job = status, let destination = job.destination, case .log = destination {
            RecordedJobRow(job: job, area: "transcript") {
                Task { await app.router.open(destination, from: scope) }
            }
        } else {
            let statusAgent: InlineAgent? = if case .agent(let agent) = status?.destination { agent } else { nil }
            if activity.toolName == "job_list", !agents.isEmpty {
                AgentTranscriptRows(agents: agents, area: "transcript", showAll: openEvidence, open: openAgent)
            } else if let agent = agents.first ?? statusAgent {
                AgentTranscriptRows(agents: [agent], area: "transcript", open: openAgent)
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
    /// The screen the rows are on, which starts their identifiers.
    let area: String
    var showAll: (() -> Void)?
    let open: (InlineAgent) -> Void
    @State private var evidenceLimit = 20

    var body: some View {
        let displayed = agents.prefix(showAll == nil ? evidenceLimit : 3)
        let names = Dictionary(grouping: displayed, by: \.name)
        ForEach(displayed) { agent in
            DestinationRow(kind: .agent, name: agent.name, identifier: DestinationKind.agent.identifier(area, agent.id),
                           go: { open(agent) }) {
                if (names[agent.name]?.count ?? 0) > 1, agent.name != agent.id {
                    Text(verbatim: agent.id).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                }
            }
        }
        if displayed.count < agents.count {
            Button {
                if let showAll { showAll() } else { evidenceLimit += 20 }
            } label: {
                Text("Show ^[\(showAll == nil ? min(20, agents.count - displayed.count) : agents.count - displayed.count) more agent](inflect: true)")
                    .textStyle(.supporting)
                    .frame(minHeight: Metrics.minimumTarget)
            }
            .accessibilityIdentifier("\(area).agents.more")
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
            if let target = words.inputTarget(activity) {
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
        case .message(.some): Text("Message to")
        case .housekeeping(.clearNote, _): Text("Cleared whiteboard")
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

/// The line of something in the transcript that folds, in the app's own
/// words: "Thought", "3 actions", "Goal restated". SF a size under prose, in
/// secondary ink, from the leading margin, with the chevron that says
/// whether it is open riding after the last word.
struct FoldLine: View {
    let words: Text
    let isOpen: Bool

    /// How far a machinery line's words stand in from the top and bottom of
    /// its tap target, which they fill only at the largest text sizes.
    static let inset: CGFloat = 6

    var body: some View {
        Self.text(words, isOpen: isOpen)
            .fixedSize(horizontal: false, vertical: true)
            .modifier(FoldLineTarget())
    }

    /// The line's words and its chevron as one text, so the chevron follows
    /// the last word however the words wrap.
    static func text(_ words: Text, isOpen: Bool, folds: Bool = true) -> some View {
        let mark = Text(FoldMark(isOpen: isOpen).image).font(FoldMark.font).foregroundStyle(FoldMark.ink)
        return (folds ? Text("\(words)\u{00A0}\(mark)") : words)
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .multilineTextAlignment(.leading)
    }
}

/// A fold line's tap target: the full width, and at least 44 points tall.
struct FoldLineTarget: ViewModifier {
    func body(content: Content) -> some View {
        content
            .padding(.vertical, FoldLine.inset)
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .contentShape(Rectangle())
    }
}

/// The quiet register a machinery line's marks share: its fold chevron and
/// the glyph of the kind of work the call did.
struct MachineryMark {
    static let font = Font.caption
    static let ink = Theme.inkTertiary
}

/// The column a step's kind glyph reserves at its leading edge: the glyph's
/// box plus the gap to the words beside it. Everything a step shows - its
/// words, a failure, its opened evidence, the images it produced - stands in
/// that column, so the step keeps one left edge, as the hub's web row
/// reserves its icon rail.
enum StepColumn {
    /// The glyph's box at the default text size; a caller scales it.
    static let mark: CGFloat = 16
    /// The gap between the glyph's box and the words beside it.
    static let gap: CGFloat = 6
    /// The column's width for a caller's scaled mark size.
    static func width(mark: CGFloat) -> CGFloat { mark + gap }
}

/// The chevron every machinery line folds by.
struct FoldMark {
    let isOpen: Bool
    static let font = MachineryMark.font
    static let ink = MachineryMark.ink

    var image: Image { Image(systemName: isOpen ? "chevron.down" : "chevron.forward") }
}

/// A thought, folded to one line that opens to its text.
struct ThoughtLine: View, Equatable {
    let text: String
    /// The thought's length in characters while only its outline is here.
    let recordedLength: Int?
    let duration: TimeInterval?
    let isOpen: Bool
    let toggle: () -> Void
    @Environment(\.readingTextScale) private var readingScale
    /// Parsed while the line is still folded, so it opens already set.
    @State private var content = MarkdownContent()

    nonisolated static func == (lhs: ThoughtLine, rhs: ThoughtLine) -> Bool {
        lhs.text == rhs.text && lhs.recordedLength == rhs.recordedLength && lhs.duration == rhs.duration
            && lhs.isOpen == rhs.isOpen
    }

    var body: some View {
        let facts = ThoughtLineFacts(text: text, recordedLength: recordedLength, isOpen: isOpen)
        VStack(alignment: .leading, spacing: 0) {
            Button(action: toggle) {
                line(facts).modifier(FoldLineTarget())
            }
            .buttonStyle(.plain)
            .disabled(text.isEmpty)
            .accessibilityElement(children: .combine)
            // Folded, the visible words are the thought's own, so VoiceOver
            // says that it is a thought.
            .accessibilityLabel(facts.opening.map {
                MachineryWords.thoughtLabel(opening: Self.cut($0, to: Self.cuts[0]), tokens: facts.tokens, duration: duration)
            } ?? MachineryWords.thought(tokens: facts.tokens, duration: duration))
            .accessibilityValue(foldedValue(isOpen))
            if isOpen {
                OpenedThought(content: content)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.thought")
        .task(id: text) { await content.update(text, isStreaming: false).value }
    }

    /// The thought's opening words, its size and the chevron as one line
    /// of text; open, the plain word stands for the words its body shows.
    /// Long opening words are cut short so the size stays on the line;
    /// where even the shortest cut does not fit, the line wraps.
    @ViewBuilder private func line(_ facts: ThoughtLineFacts) -> some View {
        if let opening = facts.opening {
            let words = { (length: Int) in
                MachineryWords.thought(
                    opening: Self.cut(opening, to: length), tokens: facts.tokens, duration: duration,
                    readingScale: readingScale)
            }
            ViewThatFits(in: .horizontal) {
                FoldLine.text(words(Self.cuts[0]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[1]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[2]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[3]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[4]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[5]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[6]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[7]), isOpen: isOpen).lineLimit(1).fixedSize()
                FoldLine.text(words(Self.cuts[8]), isOpen: isOpen).fixedSize(horizontal: false, vertical: true)
            }
        } else {
            FoldLine.text(
                MachineryWords.thought(tokens: facts.tokens, duration: duration), isOpen: isOpen, folds: !text.isEmpty)
        }
    }

    /// How many characters of its opening words a thought's line tries, longest first.
    private static let cuts = [140, 100, 76, 60, 50, 42, 34, 24, 14]

    private static func cut(_ opening: String, to length: Int) -> String {
        guard opening.count > length else { return opening }
        let prefix = opening.prefix(length)
        // At a word's end where one is near enough.
        let words = prefix.lastIndex(of: " ").map { prefix[..<$0] }.flatMap { $0.count > length / 2 ? $0 : nil } ?? prefix
        return words.trimmingCharacters(in: .whitespaces) + "…"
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
