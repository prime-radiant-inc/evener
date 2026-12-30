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
    let shelf: TranscriptImageShelf
    let openImage: (AttachmentImage) -> Void
    let openEvidence: () -> Void
    private let column = MarkColumn()

    nonisolated static func == (lhs: StepLine, rhs: StepLine) -> Bool {
        lhs.step == rhs.step && lhs.scope === rhs.scope && lhs.agents == rhs.agents && lhs.isOpen == rhs.isOpen && lhs.file == rhs.file
            && lhs.shelf === rhs.shelf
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
                    // call that failed, or one still running, shows that where
                    // its kind would be.
                    RowSlot {
                        if failed {
                            StatusMark(.failed)
                        } else if activity.state == .running {
                            StatusMark(.working)
                        } else {
                            RowGlyph(symbol: activity.symbol)
                        }
                    } words: {
                        // The agent's intent reads at the quieter row size.
                        FoldLine(
                            words: Text(verbatim: words.intent).italic(),
                            failure: failed
                                ? Text("failed", comment: "After a tool call's words in the transcript and a dot, when the call failed.")
                                : nil,
                            style: .rowAside, isOpen: isOpen)
                    }
                }
                .buttonStyle(.plain)
                .accessibilityLabel(failed ? Text("\(words.intent). Failed") : Text(verbatim: words.intent))
                .accessibilityValue(foldedValue(isOpen))
                .accessibilityIdentifier("transcript.step")

                if isOpen {
                    // The call and what it did open together, in one block:
                    // the call's line, a glance at what it did, and the row
                    // that goes to all of it.
                    let details = InlineToolDetails(
                        activity.item, summary: activity.summary, intent: activity.intent,
                        completed: activity.state == .completed,
                        cwd: scope.thread.model?.cwd, scope: scope)
                    VStack(alignment: .leading, spacing: 0) {
                        // The block starts inside the intent row's space,
                        // and the row is in front there: a link on the
                        // call's line keeps a whole target below that.
                        callLine(activity, words: words)
                            .environment(\.linkTargetShift, callBlockOverlap)
                        // Selectable text takes touches a little beyond its
                        // own frame. Behind the rows around it, the call's
                        // line and the row to its details keep their whole
                        // targets.
                        VStack(alignment: .leading, spacing: 0) {
                            result(activity, details: details)
                        }
                        .zIndex(-1)
                        // The images the call returned are part of its glance.
                        if !activity.images.isEmpty {
                            ImageStrip(
                                images: activity.images, fromSender: false, shelf: shelf,
                                read: { [scope] in try await scope.imageData(for: $0) }, open: openImage
                            )
                            .padding(.bottom, Space.s)
                        }
                        FullDetailsRow(details: details, open: openEvidence)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .blockUnderRow()
                } else if !activity.intentOnly {
                    // Folded, the call's line is a row of its own under the
                    // intent, on the intent's words' edge.
                    StepInput(activity: activity, words: words, opensFile: false)
                        .accessibilityIdentifier("transcript.step.input")
                        .padding(.leading, column.width)
                }
            }
        }
    }

    /// An opened call's own line. Where it names something that lives
    /// elsewhere, the line goes there: the agent a message was sent to, the
    /// working file.
    @ViewBuilder private func callLine(_ activity: Activity, words: StepWords) -> some View {
        if case .message = activity.summary, let agent = agents.first {
            DestinationRow(kind: .agent, event: Text("Message to"), name: agent.name,
                           identifier: DestinationKind.agent.identifier("transcript", agent.id),
                           go: { openAgent(agent) })
        } else if let file {
            Button { openFile(file) } label: {
                StepInput(activity: activity, words: words, opensFile: true)
                    .linkTarget()
            }
            .buttonStyle(.plain)
            .accessibilityHint(Text("Opens the current working file"))
            .accessibilityIdentifier("transcript.step.file." + file.name)
        } else {
            StepInput(activity: activity, words: words, opensFile: false)
                .accessibilityIdentifier("transcript.step.input")
        }
    }

    @ViewBuilder private func result(_ activity: Activity, details: InlineToolDetails) -> some View {
        let status = scope.recordedJobStatus(for: activity.item)
        if case .message = activity.summary {
            InlineToolPreview(activity: activity, details: details, scope: scope)
        } else if let list = scope.recordedJobList(for: activity.item) {
            InlineToolArguments(arguments: details.arguments)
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
                InlineToolPreview(activity: activity, details: details, scope: scope)
            }
        }
    }
}

/// The last row of an opened call's block: the way to all of the call. It
/// carries what the glance above it leaves out and how the call ended.
struct FullDetailsRow: View {
    let details: InlineToolDetails
    let open: () -> Void

    /// What the way to all of a call is called, here and in the menu of a
    /// call whose row goes to its agent.
    static var title: Text {
        Text("Full details", comment: "Goes to everything a tool call recorded: the row at the end of an opened call, and the menu item on a call's row that opens an agent.")
    }

    var body: some View {
        Button(action: open) {
            HStack(alignment: .firstTextBaseline, spacing: 5) {
                // The facts follow the words on their line when the line
                // holds them whole; otherwise they take lines of their own
                // under the words, and the chevron stays on the first.
                ViewThatFits(in: .horizontal) {
                    HStack(alignment: .firstTextBaseline, spacing: 5) {
                        label
                        facts(afterWords: true).lineLimit(1)
                    }
                    VStack(alignment: .leading, spacing: 0) {
                        label
                        facts(afterWords: false)
                    }
                }
                .multilineTextAlignment(.leading)
                Spacer(minLength: 0)
                Image(systemName: "chevron.forward")
                    .textStyle(.mark)
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityHidden(true)
            }
            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("transcript.step.evidence")
    }

    private var label: some View {
        Self.title
            .textStyle(.row)
            .foregroundStyle(Theme.inkSecondary)
            .fixedSize()
    }

    /// The call's facts as one run, with a dot between each two. A run that
    /// follows the words on their line opens with a dot too; a run on lines
    /// of its own starts with its first fact.
    private func facts(afterWords: Bool) -> some View {
        let words = details.facts.compactMap(Self.words)
        var run = words.first ?? Text(verbatim: "")
        for fact in words.dropFirst() {
            run = Text("\(run) · \(fact)", comment: "Two facts on an opened tool call's details row, set off by a dot.")
        }
        if afterWords, !words.isEmpty {
            run = Text("· \(run)", comment: "The facts after the words Full details on an opened tool call, set off from them by a dot.")
        }
        return run
            .foregroundStyle(Theme.inkTertiary)
            .textStyle(.caption)
            .monospacedDigit()
    }

    /// A fact's words, or none for a length of time no clock reads.
    private static func words(_ fact: InlineToolDetails.Fact) -> Text? {
        switch fact {
        case .moreLines(let hidden):
            Text("^[\(hidden) more line](inflect: true)", comment: "On an opened tool call: how many lines its preview leaves out.")
                .foregroundStyle(Theme.inkTertiary)
        case .running:
            Text("running", comment: "On an opened shell call: the command has not finished.")
                .foregroundStyle(Signal.working.ink)
        case .timedOut:
            Text("timed out", comment: "On an opened shell call: the command ran out of time.")
                .foregroundStyle(Signal.failed.ink)
        case .stillRunning:
            Text("still running", comment: "On an opened shell call: the command outlived the wait and kept running as a job.")
                .foregroundStyle(Theme.inkTertiary)
        case .exit(let code):
            Text("exit \(code)", comment: "On an opened shell call: the command's recorded exit status. The variable is the status number.")
                .foregroundStyle(Theme.inkTertiary)
        case .duration(let duration):
            elapsed(duration).map { Text(verbatim: $0).foregroundStyle(Theme.inkTertiary) }
        case .error:
            Text("error", comment: "On an opened tool call: the call failed.").foregroundStyle(Signal.failed.ink)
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

/// A call's own line, a row tall: the kind of call, what it acted on, and
/// how much it changed. The evidence page owns the full recorded input.
private struct StepInput: View {
    let activity: Activity
    let words: StepWords
    /// Whether the line goes to the file it names, which is then set as a
    /// link.
    let opensFile: Bool
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // At accessibility sizes a line holds only a few characters, so the
        // kind, the target and the counts each take the block's width
        // rather than squeezing the target into what the others leave.
        let layout = dynamicTypeSize.isAccessibilitySize
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: 0))
            : AnyLayout(HStackLayout(alignment: .firstTextBaseline, spacing: 5))
        layout {
            title.textStyle(.caption).fontWeight(.semibold).foregroundStyle(Theme.inkSecondary)
            if let target = words.inputTarget(activity) {
                if dynamicTypeSize.isAccessibilitySize, namesPath {
                    // A path shows every one of its characters and never a
                    // hyphen. Each part starts a line, so a path breaks after
                    // "/" first, and inside a part only where the part is
                    // wider than the line. The words that count a patch's
                    // other files stand on a line of their own after the
                    // path. VoiceOver reads the target whole.
                    VStack(alignment: .leading, spacing: 0) {
                        let parts = pathParts(words.severalFiles?.firstPath ?? target)
                        ForEach(parts.indices, id: \.self) { index in
                            Text(verbatim: breakableAnywhere(parts[index]))
                                .accessibilityLabel(Text(verbatim: parts[index]))
                        }
                        if let others = words.severalFiles?.others {
                            Text(verbatim: others)
                        }
                    }
                    .textStyle(.code)
                    .foregroundStyle(opensFile ? Theme.accentInk : Theme.ink)
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel(Text(verbatim: target))
                } else {
                    Text(verbatim: target)
                        .textStyle(literal ? .code : .caption)
                        .foregroundStyle(opensFile ? Theme.accentInk : Theme.ink)
                        .lineLimit(dynamicTypeSize.isAccessibilitySize ? nil : 1)
                        .truncationMode(.middle)
                }
            }
            if let changes = activity.appliedChanges {
                Text(verbatim: "+\(changes.added) −\(changes.removed)")
                    .textStyle(.caption)
                    .monospacedDigit()
                    .foregroundStyle(Theme.inkTertiary)
                    .fixedSize()
                    .accessibilityLabel(Text("\(changes.added) added, \(changes.removed) removed", comment: "VoiceOver: how many lines an edit adds and removes."))
            }
        }
        .multilineTextAlignment(.leading)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        // VoiceOver's frame is the line's whole slot, not just its words.
        .contentShape(.accessibility, Rectangle())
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

    /// Whether the target is a path, or for a patch begins with one.
    private var namesPath: Bool {
        switch activity.summary {
        case .readFile, .editFile, .applyPatch, .writeFile, .listDir: true
        default: false
        }
    }

    /// The path's parts, each ending in the "/" after it.
    private func pathParts(_ path: String) -> [String] {
        var parts = [""]
        for character in path {
            parts[parts.count - 1].append(character)
            if character == "/" { parts.append("") }
        }
        if parts.last == "" { parts.removeLast() }
        return parts
    }
}

/// The text with a zero-width space between its characters, so a line can
/// break after any character and has no word to hyphenate.
func breakableAnywhere(_ text: String) -> String {
    text.map(String.init).joined(separator: "\u{200B}")
}

/// The line that heads a stretch of work and opens to it: how many actions
/// the stretch holds and how many of them failed, with the working ring
/// while any of its work runs, or else the failed mark, at the trailing edge.
struct ActionGroupLine: View {
    let tally: ActionTally
    let isOpen: Bool
    let toggle: () -> Void
    private let column = MarkColumn()

    var body: some View {
        ZStack(alignment: .topTrailing) {
            if let signal {
                RowSlotMark(
                    signal: signal,
                    identifier: signal == .working ? "transcript.actionGroup.working" : "transcript.actionGroup.failed")
            }
            Button(action: toggle) {
                FoldLine(words: Self.count(tally), failure: Self.failed(tally), isOpen: isOpen)
                    .padding(.trailing, signal == nil ? 0 : column.width)
                    .padding(.vertical, Metrics.rowLineInset)
                    .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            // One element however its words wrap.
            .accessibilityLabel(tally.failed > 0
                ? Text(
                    "^[\(tally.count) action](inflect: true), \(tally.failed) failed",
                    comment: "VoiceOver label of an action group's count line when some of its actions failed. The variables are how many actions it holds and how many of them failed.")
                : Self.count(tally))
            .accessibilityValue(foldedValue(isOpen))
            .accessibilityIdentifier("transcript.actionGroup")
        }
    }

    /// The mark the line carries: work still running outranks a failure,
    /// whose count stays after the words either way.
    private var signal: Signal? {
        if tally.isRunning { return .working }
        return tally.failed > 0 ? .failed : nil
    }

    /// How many actions the stretch holds.
    static func count(_ tally: ActionTally) -> Text {
        Text(
            "^[\(tally.count) action](inflect: true)",
            comment: "An action group's count line in the transcript: how many actions the agent took between two things it said.")
    }

    /// How many of them failed, when any did.
    static func failed(_ tally: ActionTally) -> Text? {
        guard tally.failed > 0 else { return nil }
        return Text(
            "\(tally.failed) failed",
            comment: "An action group's count line in the transcript: how many of its actions failed. The variable is that number.")
    }
}

/// The words of a row that folds, with the chevron that says whether it is
/// open after them: "3 actions", "Goal restated", a call's intent. In
/// secondary ink; `style` says whose words they are.
///
/// At ordinary text sizes a folded row is one line. Words too long for it
/// are cut at their end, and what follows them stays: the failure after
/// its dot, then the chevron. An open row shows all of its words. At
/// accessibility sizes, where a line holds only a few, a folded row's words
/// wrap to `foldedLines` before they are cut. Words that wrap and are not
/// cut carry the chevron after the last of them. A row with a failure that
/// does not fit one line there gives its words the whole width, and the
/// failure starts the next line with no dot, the chevron after it.
struct FoldLine: View {
    let words: Text
    /// How the row failed, in the app's own voice: "failed", "2 failed".
    /// It is never cut, and follows the words after a dot, in the failed
    /// ink.
    var failure: Text?
    var style = TextStyle.row
    let isOpen: Bool
    @Environment(\.dynamicTypeSize) private var textSize
    @Environment(\.readingTextScale) private var readingScale

    /// At accessibility sizes, the most lines the words keep while folded.
    private static let foldedLines = 3

    /// The space between a row's words and what follows them.
    private static let spacing: CGFloat = 5

    var body: some View {
        if textSize.isAccessibilitySize, let failure {
            // The run is one line, dot and all, when it fits. Otherwise the
            // words take the whole width and the failure starts the line
            // under them, so no line starts with a dot. The run fits only
            // where it would with either chevron, which differ in width, so
            // opening the row never moves its failure to another line.
            ViewThatFits(in: .horizontal) {
                ZStack(alignment: .topLeading) {
                    Self.text(run, style: style, isOpen: isOpen)
                    Self.text(run, style: style, isOpen: !isOpen).hidden().accessibilityHidden(true)
                }
                VStack(alignment: .leading, spacing: 0) {
                    words.textStyle(style)
                        .lineLimit(isOpen ? nil : Self.foldedLines)
                        .foregroundStyle(Theme.inkSecondary)
                        .fixedSize(horizontal: false, vertical: true)
                    Self.text(failure.foregroundStyle(Signal.failed.ink), isOpen: isOpen)
                }
            }
        } else if isOpen {
            whole
        } else if textSize.isAccessibilitySize {
            // Unseen, the whole run held to its lines sets the room the row
            // takes. The run shows whole when it fits that room, and cut,
            // with the failure and the chevron after the cut, when not.
            whole.lineLimit(Self.foldedLines).hidden().accessibilityHidden(true)
                .overlay(alignment: .topLeading) {
                    ViewThatFits(in: .vertical) {
                        whole
                        cut(lines: Self.foldedLines)
                    }
                }
        } else {
            cut(lines: 1)
        }
    }

    /// The words, the failure and the chevron as one run, every word shown.
    private var whole: some View {
        Self.text(run, style: style, isOpen: isOpen)
            .fixedSize(horizontal: false, vertical: true)
    }

    /// The words held to `lines`, cut at their end, then the failure and
    /// the chevron.
    private func cut(lines: Int) -> some View {
        HStack(alignment: .lastTextBaseline, spacing: Self.spacing) {
            words.textStyle(style).lineLimit(lines)
            dottedFailure?.textStyle(.row).fixedSize()
            FoldMark(isOpen: isOpen).image
                .textStyle(.mark)
                .foregroundStyle(FoldMark.ink)
                .accessibilityHidden(true)
        }
        .foregroundStyle(Theme.inkSecondary)
    }

    /// The words and the failure after them as one run of text.
    private var run: Text {
        guard let dottedFailure else { return words }
        return Text("\(words) \(dottedFailure.font(TextStyle.row.font.scaled(by: readingScale)))")
    }

    /// The failure after its dot, as it follows the words on their line.
    private var dottedFailure: Text? {
        failure.map {
            Text("· \($0)", comment: "After a row's words in the transcript, before how the row failed.")
                .foregroundStyle(Signal.failed.ink)
        }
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

/// A thought, folded to a line that opens to its text.
struct ThoughtLine: View, Equatable {
    let text: String
    /// The hub's preview and character count for the thought, kept while its
    /// body is omitted.
    let preview: String?
    let characterCount: Int?
    let duration: TimeInterval?
    var isStreaming = false
    let isOpen: Bool
    let toggle: () -> Void
    @Environment(\.dynamicTypeSize) private var textSize
    @Environment(\.readingTextScale) private var readingScale
    /// Parsed while the line is still folded, so it opens already set.
    @State private var content = MarkdownContent()

    nonisolated static func == (lhs: ThoughtLine, rhs: ThoughtLine) -> Bool {
        lhs.text == rhs.text && lhs.preview == rhs.preview && lhs.characterCount == rhs.characterCount
            && lhs.duration == rhs.duration && lhs.isStreaming == rhs.isStreaming
            && lhs.isOpen == rhs.isOpen
    }

    var body: some View {
        let facts = ThoughtLineFacts(
            text: text, preview: preview, characterCount: characterCount, isStreaming: isStreaming,
            isOpen: isOpen)
        VStack(alignment: .leading, spacing: 0) {
            Button(action: toggle) {
                RowSlot { line(facts) }
            }
            .buttonStyle(.plain)
            .disabled(text.isEmpty && facts.preview == nil)
            .accessibilityElement(children: .combine)
            // Folded, the visible words are the thought's own, so VoiceOver
            // says that it is a thought.
            .accessibilityLabel(facts.preview.map {
                MachineryWords.thoughtLabel(preview: Self.cut($0, to: Self.cuts[0]), tokens: facts.tokens, duration: duration)
            } ?? MachineryWords.thought(tokens: facts.tokens, duration: duration))
            .accessibilityValue(foldedValue(isOpen))
            if isOpen {
                if text.isEmpty && facts.preview != nil {
                    ProgressView()
                        .controlSize(.small)
                        .underRow()
                        .accessibilityLabel(
                            Text(
                                "Loading thought",
                                comment: "VoiceOver label of the progress mark shown while a thought loads."))
                } else {
                    OpenedThought(content: content)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.thought")
        .task(id: text) { await content.update(text, isStreaming: false).value }
    }

    /// The thought's preview words, its size and the chevron as one line
    /// of text; open, the plain word stands for the words its body shows.
    /// Long preview words are cut short so the size stays on the line;
    /// where even the shortest cut does not fit, the line wraps. Folded at
    /// accessibility sizes, the preview words wrap as a step's intent does,
    /// and the size and the time are left for the opened line.
    @ViewBuilder private func line(_ facts: ThoughtLineFacts) -> some View {
        if textSize.isAccessibilitySize, !isOpen, let preview = facts.preview {
            FoldLine(words: Text(verbatim: preview).italic(), style: .rowAside, isOpen: isOpen)
        } else if let preview = facts.preview {
            let words = { (length: Int) in
                MachineryWords.thought(
                    preview: Self.cut(preview, to: length), tokens: facts.tokens, duration: duration,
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
                MachineryWords.thought(tokens: facts.tokens, duration: duration), isOpen: isOpen,
                folds: !text.isEmpty)
        }
    }

    /// How many characters of its preview words a thought's line tries, longest first.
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
