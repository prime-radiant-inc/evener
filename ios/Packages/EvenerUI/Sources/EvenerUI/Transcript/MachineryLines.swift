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
            let failed = activity.state == .failed
            // The row and what it opens are one stack, so nothing but the
            // row's own space stands between them.
            VStack(alignment: .leading, spacing: 0) {
                Button(action: toggle) {
                    // The kind of errand leads the row, as it does on the web: a
                    // run of calls then reads as its kinds before its words. A
                    // call that failed shows that where its kind would be.
                    RowSlot {
                        if failed { StatusMark(.failed) } else { RowGlyph(symbol: activity.symbol) }
                    } words: {
                        // The agent's own words, so New York, but a row's size:
                        // its errands read quieter than its replies.
                        FoldLine(
                            words: Text(verbatim: words.intent).italic(),
                            kept: failed
                                ? Text("· failed", comment: "After a tool call's words in the transcript, when the call failed.")
                                    .foregroundStyle(Signal.failed.ink)
                                : nil,
                            style: .rowAside, isOpen: isOpen)
                    }
                }
                .buttonStyle(.plain)
                .accessibilityLabel(failed ? Text("\(words.intent). Failed") : Text(verbatim: words.intent))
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
                                        .contentShape(Rectangle())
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
                    // Open, its first line holds controls.
                    .underRow(clearOfRow: isOpen)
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
            RowSlot { FoldLine(words: countLabel, isOpen: isOpen) }
        }
        .buttonStyle(.plain)
        .accessibilityLabel(countLabel)
        .accessibilityValue(foldedValue(isOpen))
        .accessibilityIdentifier("transcript.actionGroup")
    }
}

/// The words of a row that folds, with the chevron that says whether it is
/// open after them: "3 actions", "Goal restated", a call's intent. In
/// secondary ink; `style` says whose words they are.
///
/// At ordinary text sizes a folded row is one line. Words too long for it
/// are cut at their end, and what follows them stays: `kept`, then the
/// chevron. An open row shows all of its words. So does a row at
/// accessibility sizes, where a line holds only a few. Words that wrap carry
/// the chevron after the last of them.
struct FoldLine: View {
    let words: Text
    /// Words after `words` that are never cut, in the app's own voice: that
    /// a call failed.
    var kept: Text?
    var style = TextStyle.row
    let isOpen: Bool
    @Environment(\.dynamicTypeSize) private var textSize
    @Environment(\.readingTextScale) private var readingScale

    /// The space between a row's words and what follows them.
    private static let spacing: CGFloat = 5

    var body: some View {
        if isOpen || textSize.isAccessibilitySize {
            Self.text(run, style: style, isOpen: isOpen)
                .fixedSize(horizontal: false, vertical: true)
        } else {
            HStack(alignment: .firstTextBaseline, spacing: Self.spacing) {
                words.textStyle(style).lineLimit(1)
                kept?.textStyle(.row).fixedSize()
                FoldMark(isOpen: isOpen).image
                    .textStyle(.mark)
                    .foregroundStyle(FoldMark.ink)
                    .accessibilityHidden(true)
            }
            .foregroundStyle(Theme.inkSecondary)
        }
    }

    /// The words and what is kept after them as one run of text.
    private var run: Text {
        guard let kept else { return words }
        return Text("\(words) \(kept.font(TextStyle.row.font.scaled(by: readingScale)))")
    }

    /// The row's words and its chevron as one text, so the chevron follows
    /// the last word however the words wrap.
    static func text(_ words: Text, style: TextStyle = .row, isOpen: Bool, folds: Bool = true) -> some View {
        FoldRun(words: words, style: style, mark: folds ? FoldMark(isOpen: isOpen) : nil)
    }
}

/// A row's words with its chevron after the last of them, as one text.
private struct FoldRun: View {
    let words: Text
    let style: TextStyle
    /// The chevron, which a row with nothing to open has none of.
    let mark: FoldMark?
    @Environment(\.readingTextScale) private var readingScale

    var body: some View {
        text
            .textStyle(style)
            .foregroundStyle(Theme.inkSecondary)
            .multilineTextAlignment(.leading)
    }

    private var text: Text {
        guard let mark else { return words }
        // Inside a text the chevron takes no size from the words' style, so
        // it is sized here as a chevron beside a row's words is.
        let chevron = Text(mark.image)
            .font(TextStyle.mark.font.scaled(by: readingScale))
            .foregroundStyle(FoldMark.ink)
        return Text("\(words)\u{00A0}\(chevron)")
    }
}

/// The chevron every row that folds is opened by: forward while it is
/// folded, turned down while it is open.
struct FoldMark {
    let isOpen: Bool
    static let ink = Theme.inkTertiary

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
                RowSlot { line(facts) }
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

/// A thought reads under its line's words, quieter than a reply.
private struct OpenedThought: View {
    let content: MarkdownContent

    var body: some View {
        MarkdownView(content, quiet: true)
            // Before its first parse lands, a thought that opens with the
            // transcript holds its source's height and shows none of it, so
            // its raw Markdown never flashes.
            .opacity(content.rows.isEmpty ? 0 : 1)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.opened")
            .underRow()
    }
}

/// What VoiceOver says of something that folds.
func foldedValue(_ isOpen: Bool) -> Text {
    isOpen
        ? Text("Open", comment: "VoiceOver value of something in the transcript that folds, when it is open.")
        : Text("Folded", comment: "VoiceOver value of something in the transcript that folds, when it is folded.")
}
