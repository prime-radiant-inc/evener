import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI
import UIKit

extension EnvironmentValues {
    @Entry var transcriptOpeners: Set<String> = []
}

struct TranscriptByline: View {
    let block: TranscriptBlock
    @Environment(\.transcriptOpeners) private var openers

    var body: some View {
        Group {
            switch block.content {
            case .prose where openers.contains(block.id):
                Label {
                    Text("Evener").accessibilityIdentifier("transcript.byline.agent")
                } icon: {
                    Image(systemName: "equal.circle.fill").accessibilityHidden(true)
                }
            case .row(let row, _):
                if case .user(let message) = row.content, message.actor?.managerSessionRef == nil,
                   message.actor?.kind != "agent" {
                    // The message already names its sender to VoiceOver.
                    Label("You", systemImage: "person.fill").accessibilityHidden(true)
                }
            default: EmptyView()
            }
        }
        .textStyle(.groupLabel)
        .foregroundStyle(Theme.inkSecondary)
        .padding(.bottom, Space.xs)
    }
}

struct TranscriptTime: ViewModifier {
    let timestamp: Date?
    @Environment(\.transcriptTimeReveal) private var timeReveal
    @ScaledMetric(relativeTo: .caption) private var timeGutter: CGFloat = 88

    func body(content: Content) -> some View {
        content.disabled(timeReveal > 0)
            .overlay(alignment: .topTrailing) {
                if let timestamp {
                    let format: Date.FormatStyle = Calendar.autoupdatingCurrent.isDateInToday(timestamp)
                        ? .dateTime.hour().minute()
                        : .dateTime.month(.twoDigits).day(.twoDigits).hour().minute()
                    // Keep the clock in bounds for VoiceOver even at rest.
                    Text(timestamp, format: format)
                        .textStyle(.caption)
                        .foregroundStyle(timeReveal > 0 ? Theme.inkTertiary : Color.clear)
                        .lineLimit(1)
                        .minimumScaleFactor(0.7)
                        .frame(width: timeGutter, alignment: .trailing)
                        .offset(x: timeReveal > 0 ? timeGutter : 0)
                        .allowsHitTesting(false)
                        .accessibilityIdentifier("transcript.timestamp")
                }
            }
            .offset(x: -min(timeReveal, timeGutter))
    }
}

/// One block of the transcript and the space above it.
///
/// The block is a value, and the view is Equatable on it: a block that did
/// not change is not drawn again when the list around it does. What changes
/// without the block changing, a streaming reply's text, is read by the one
/// view that shows it.
struct TranscriptBlockView: View, Equatable {
    let block: TranscriptBlock
    /// Find is on this block.
    let isFound: Bool
    /// The words Find looks for, marked where they stand; "" while Find is
    /// closed or empty.
    let findWords: String
    var matchedProse: MarkdownRow?
    var keptMatch: TranscriptMatch?
    var noticeFragmentRange: Range<Int>? = nil
    let scope: SessionScope
    let shelf: TranscriptImageShelf
    let openImage: (AttachmentImage) -> Void

    @Environment(AppModel.self) private var app
    // Gaps are set in points at the default text size and grow with the text.
    @Environment(\.comfortableSpacing) private var comfortableSpacing
    @ScaledMetric(relativeTo: .body) private var unit: CGFloat = 1
    /// A group's members that take no slot of their own stand under its words.
    private let column = MarkColumn()

    nonisolated static func == (lhs: TranscriptBlockView, rhs: TranscriptBlockView) -> Bool {
        lhs.block == rhs.block && lhs.isFound == rhs.isFound && lhs.findWords == rhs.findWords
            && lhs.matchedProse == rhs.matchedProse && lhs.keptMatch == rhs.keptMatch
            && lhs.noticeFragmentRange == rhs.noticeFragmentRange
            && lhs.scope === rhs.scope
    }

    var body: some View {
        // One container whatever the block holds, so the lazy stack counts
        // blocks without building them.
        VStack(alignment: .leading, spacing: 0) {
            content
        }
        .environment(\.keptBlockExpansion, keptBlockExpansion)
        .frame(maxWidth: .infinity, alignment: .leading)
        // An open group's members keep its header's edge. A line down
        // their marks joins them, so the eye sees where the group ends.
        // What stands among them and is not a row stands clear of that
        // line, on their words' edge.
        .padding(.leading, block.memberOf != nil && !block.content.takesSlot ? column.width : 0)
        .background(alignment: .topLeading) {
            if block.memberOf != nil {
                GroupRail(above: topSpace, hasMark: block.isCall || carriesMark, continues: !block.isLastMember)
            }
        }
        .background {
            if isFound {
                RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
                    .fill(Theme.wash)
                    .padding(.horizontal, -8)
                    .padding(.vertical, -4)
                    .accessibilityHidden(true)
            }
        }
        .modifier(TranscriptTime(timestamp: block.timestamp))
        .padding(.top, topSpace)
    }

    /// A code block of a reply is open or cut as the presentation says, so it
    /// stays so when its row is made anew. A list item or a quote can hold
    /// several code blocks, which each keep their own.
    private var keptBlockExpansion: Binding<Bool>? {
        guard block.isCode else { return nil }
        // Read here, in the body, so that a change draws this equatable view again.
        let isOpen = scope.presentation.openCodeBlocks.contains(block.id)
        return Binding(
            get: { isOpen },
            set: { [presentation = scope.presentation, id = block.id] in presentation.showCodeBlock(id, inFull: $0) })
    }

    @ViewBuilder private var content: some View {
        switch block.content {
        case .prose(let prose):
            TranscriptByline(block: block)
            ReplyRowView(prose: prose, findWords: findWords, matched: matchedProse, passage: { block.searchText })
        case .row(let row, let isOpen):
            rowContent(row, isOpen: isOpen)
        case .actionGroup(let tally, let isOpen):
            ActionGroupLine(tally: tally, isOpen: isOpen) { toggleDisclosure(isOpen: isOpen) }
        case .step(let step, let isOpen):
            stepLine(step, isOpen: isOpen)
        case .seenDivider:
            SeenDivider()
        case .pending(let pending):
            PendingBubble(pending: pending, model: scope.thread.model, composer: scope.composer)
                .equatable()
            let images = pending.images(sessionRoute: scope.thread.model?.imageSessionRoute)
            if !images.isEmpty {
                ImageStrip(images: images, fromSender: true, shelf: shelf,
                           read: { [scope] in try await scope.imageData(for: $0) }, open: openImage)
            }
        case .moreQueued(let count):
            MoreQueuedLine(count: count)
        case .warning(let warning, let isOpen):
            if let facts = warning.facts {
                AlertRow(
                    signal: .warning, title: facts.title, message: Text(verbatim: facts.message), hint: facts.hint,
                    isOpen: isOpen, toggle: toggle)
            }
        }
    }

    @ViewBuilder
    private func rowContent(_ row: TranscriptRow, isOpen: Bool) -> some View {
        switch row.content {
        case .user(let message):
            TranscriptByline(block: block)
            if let ref = message.actor?.managerSessionRef {
                ManagerSenderLink(ref: ref)
            }
            if !message.files.isEmpty {
                VStack(alignment: .leading, spacing: 0) {
                    ForEach(Array(message.files.enumerated()), id: \.offset) { _, attachment in
                        let label = Label(attachment.name, systemImage: "paperclip")
                        if let model = scope.thread.model,
                           let file = WorkingFile(attachment: attachment, inherited: message.inherited, model: model) {
                            Button { app.router.push(.document(file)) } label: { label }
                                .frame(minHeight: Metrics.minimumTarget)
                                .accessibilityIdentifier("transcript.openFile")
                        } else {
                            label.foregroundStyle(Theme.inkSecondary)
                        }
                    }
                }
            }
            PersonBubble(message: message, findWords: findWords, keptMatch: keptMatch, scope: scope, sourceItemKey: row.transcriptKey)
                .equatable()
        case .note(let text):
            NoteLine(text: text)
        case .activity(let activity):
            if activity.family == .reasoning {
                ThoughtLine(
                    text: activity.thought ?? "",
                    preview: activity.item.outlineMeta?.thoughtPreview,
                    characterCount: activity.item.outlineMeta?.thoughtCharCount,
                    duration: activity.duration, isStreaming: activity.isStreamingThought,
                    isOpen: isOpen, toggle: toggle)
                    .equatable()
            } else {
                // A delegate's start, an answered question, an item of a kind
                // this build does not know: each a line of its own.
                stepLine(row, isOpen: isOpen)
            }
        case .notice(let notice):
            NoticeView(
                notice: notice, isOpen: isOpen, toggle: toggle,
                openNotifications: block.openNotifications,
                toggleNotification: { [presentation = scope.presentation, block] index in
                    presentation.toggle(block.notificationFoldID(index))
                },
                scope: scope,
                openDelegate: openAgent,
                openJob: { app.router.push(.jobLog(ownerRef: scope.ref, jobId: $0)) },
                visibleFragmentRange: noticeFragmentRange)
        case .failure(let failure):
            switch failure.kind {
            case .turn(let error):
                TurnFailure(
                    scope: scope, error: error, retryable: block.isRetryableFailure, isOpen: isOpen, toggle: toggle)
            case .warning(let warning):
                AlertRow(
                    signal: .warning, title: warning.title, message: Text(verbatim: warning.message), hint: warning.hint,
                    isOpen: isOpen, toggle: toggle)
            case .thought(let text, _, let preview, let characterCount):
                ThoughtLine(
                    text: text, preview: preview, characterCount: characterCount, duration: nil, isOpen: isOpen,
                    toggle: toggle)
                    .equatable()
            }
        case .attachments(let attachments):
            // Only a tool's output image names a source; the rest are the
            // person's, and sit under their message.
            ImageStrip(
                images: attachments.images, fromSender: attachments.images.allSatisfy { $0.image.source == nil },
                shelf: shelf, read: { [scope] in try await scope.imageData(for: $0) }, open: openImage)
        case .metrics(let duration, let usage, let cost):
            // Keep the turn’s numbers on one line where they fit.
            ViewThatFits(in: .horizontal) {
                HStack(spacing: Space.xs) { turnFacts(duration, usage: usage, cost: cost, separated: true) }
                VStack(alignment: .leading) { turnFacts(duration, usage: usage, cost: cost, separated: false) }
            }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .combine)
        case .assistant, .run, .question:
            // A reply is its rows, a run its calls, and a waiting question
            // the dock's: none is ever a block.
            EmptyView()
        }
    }

    /// The turn's numbers, a dot between each two when `separated`.
    @ViewBuilder
    private func turnFacts(_ duration: Int?, usage: EvenerUsage?, cost: String?, separated: Bool) -> some View {
        let separator = Text(verbatim: "·").accessibilityHidden(true)
        let took = duration.flatMap { elapsed(Double($0) / 1000) }
        if let took { Text(verbatim: took) }
        if let usage {
            if separated, took != nil { separator }
            Text("↑\(usage.inputTokens.formatted()) ↓\(usage.outputTokens.formatted())")
                .accessibilityLabel(Text("\(usage.inputTokens) input tokens, \(usage.outputTokens) output tokens"))
        }
        if let cost {
            if separated, took != nil || usage != nil { separator }
            Text(verbatim: cost)
        }
    }

    @ViewBuilder
    private func stepLine(_ step: TranscriptRow, isOpen: Bool) -> some View {
        if case .activity(let activity) = step.content {
            let openEvidence = { app.router.push(.evidence(ref: scope.ref, rowKey: step.key)) }
            Group {
                // Starting an agent and messaging one go to the agent in one
                // tap; every other call opens in place. While Find holds such
                // a call it is a step again, so what matched shows.
                if !step.heldByFind, let link = scope.agentLink(for: step) {
                    AgentLinkRow(link: link, symbol: activity.symbol, open: openAgent, openEvidence: openEvidence)
                } else {
                    StepLine(step: step, scope: scope, agents: isOpen ? scope.inlineAgents(for: step) : [], isOpen: isOpen,
                             toggle: { toggleDisclosure(isOpen: isOpen) },
                             file: isOpen ? workingFile(in: step) : nil, openFile: { app.router.push(.document($0)) },
                             openAgent: openAgent, shelf: shelf, openImage: openImage,
                             openEvidence: openEvidence)
                    .equatable()
                    .environment(\.previewGrowth, PreviewGrowth(presentation: scope.presentation, blockID: block.id))
                }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.call.\(activity.toolName ?? activity.item.type).\(step.key)")
        }
    }

    private func openAgent(_ agent: InlineAgent) {
        Task { await app.router.open(agent, from: scope) }
    }

    private func workingFile(in step: TranscriptRow) -> WorkingFile? {
        guard case let .activity(activity) = step.content, let model = scope.thread.model else { return nil }
        let path: String?
        switch activity.summary {
        case .readFile(let value, _), .editFile(let value, _), .writeFile(let value): path = value
        default: return nil
        }
        return path.flatMap { WorkingFile(path: $0, model: model) }
    }

    /// Whether a row that is not a call has a status mark in its column: a
    /// hook that failed, or a warning.
    private var carriesMark: Bool {
        if block.content.isWarning { return true }
        guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
        return notice.failedHook || notice.needsAttention
    }

    private var toggle: () -> Void {
        { [presentation = scope.presentation, id = block.id] in presentation.toggle(id) }
    }

    private func toggleDisclosure(isOpen: Bool) {
        // Keep the control where the reader tapped as the content below it grows.
        if !isOpen { scope.presentation.leftEnd() }
        toggle()
    }

    /// The space above the block. Gaps are set at the default text size and
    /// grow with the text; the space a row's slot brings does not.
    ///
    /// Rows touch: a row's slot is a tap target tall and brings the space
    /// above and below its words, so a reply stands close beside one and
    /// that reads as a paragraph's gap. Small things that are not rows sit a
    /// small gap apart. A different kind of thing stands a turn's gap from
    /// its neighbours, measured from the words of a row above it, whose slot
    /// is already part of that gap. So does a turn's first block from the
    /// turn before, even beside a reply, measured from words to words.
    /// Between two rows a new turn is a gap between their slots, so its first
    /// row does not read as one more row of the turn before.
    private var topSpace: CGFloat {
        if let noticeFragmentRange, noticeFragmentRange.lowerBound > 0 { return 0 }
        let scale = unit * (comfortableSpacing ? 1 : 0.65)
        // A turn's numbers are a marker close under the turn's last line,
        // or under the slot of a row that ends it, which already holds that
        // space. Numbers that are all a turn shows begin it as anything does.
        if case .row(let row, _) = block.content, case .metrics = row.content, !block.startsTurn {
            switch block.lead {
            case .first, .besideRow, .followsRow: return 0
            case .continues, .followsAside, .follows: return Space.s * scale
            }
        }
        switch block.lead {
        case .first:
            return 0
        case .besideRow:
            return block.startsTurn ? Space.m * scale : 0
        case .continues:
            if block.content.takesSlot { return 0 }
            switch block.content {
            // A reply's rows bring the gaps their Markdown calls for.
            case .prose: return 0
            case .moreQueued: return 6 * scale
            default: return Space.s * scale
            }
        case .followsAside:
            return (block.startsTurn ? apart : Space.s) * scale
        case .followsRow:
            if case .prose = block.content, !block.startsTurn { return Space.xs * scale }
            return max(0, apart * scale - Metrics.rowLineInset)
        case .follows:
            guard block.content.takesSlot else { return apart * scale }
            return block.startsTurn ? max(0, apart * scale - Metrics.rowLineInset) : Space.xs * scale
        }
    }

    /// The divider between read and unread needs more room than a turn break.
    private var apart: CGFloat {
        if case .seenDivider = block.content { return Space.xxl }
        return Space.xl
    }
}

/// One row of a reply's Markdown. It reads the row from the reply, so text
/// streaming into the reply draws this view again and no other.
private struct ReplyRowView: View {
    let prose: ReplyRow
    let findWords: String
    let matched: MarkdownRow?
    let passage: () -> String

    var body: some View {
        if let row = prose.row {
            MarkdownRowView(
                matched ?? (findWords.isEmpty ? row : row.marking(findWords)),
                trailsCaret: prose.isLast && prose.reply.isStreaming
            )
                .equatable()
                .drawsMermaidDiagrams()
                // Touch and hold belongs to the menu, whose Select text…
                // opens a sheet to pick a range in.
                .markdownSelectionDisabled()
                .contextMenu {
                    MessageQuoteMenu(passage: passage, source: { prose.messageText })
                    ReplyMenu(reply: prose.reply)
                }
                .accessibilityIdentifier("transcript.row.assistant")
        }
    }
}

/// Copy and Share for a whole reply. A view of its own, so the reply's
/// source is read when the menu is built and not each time its text grows.
private struct ReplyMenu: View {
    let reply: MarkdownContent

    var body: some View {
        Button {
            UIPasteboard.general.string = reply.source
        } label: {
            Label {
                Text("Copy reply", comment: "Context menu on an agent's reply: copies the whole reply as Markdown.")
            } icon: {
                Image(systemName: "square.on.square")
            }
        }
        .accessibilityIdentifier("transcript.menu.copy")
        ShareLink(item: reply.source) {
            Label {
                Text("Share reply", comment: "Context menu on an agent's reply: shares the whole reply.")
            } icon: {
                Image(systemName: "square.and.arrow.up")
            }
        }
        .accessibilityIdentifier("transcript.menu.share")
    }
}

/// A failed turn: a card while Retry can still act on it, which asks the
/// session whether retrying would do something now; a row after that.
private struct TurnFailure: View {
    let scope: SessionScope
    let error: TurnError
    let retryable: Bool
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        if retryable {
            FailedTurnCard(
                error: error, retry: scope.failedTurnOffersRetry ?scope.retryEligibility : nil
            ) {
                scope.retry()
            }
        } else {
            FailedTurnRow(error: error, isOpen: isOpen, toggle: toggle)
        }
    }
}
