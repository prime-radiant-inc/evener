import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI
import UIKit

struct TranscriptTime: ViewModifier {
    let timestamp: Date?
    @Environment(\.transcriptTimeReveal) private var timeReveal
    @ScaledMetric(relativeTo: .caption) private var timeGutter: CGFloat = 88

    func body(content: Content) -> some View {
        content.disabled(timeReveal > 0)
            .overlay(alignment: .topTrailing) {
                if let timestamp {
                    // Keep the clock in bounds for VoiceOver even at rest.
                    Text(timestamp, style: .time)
                        .textStyle(.caption)
                        .foregroundStyle(timeReveal > 0 ? Theme.inkTertiary : Color.clear)
                        .fixedSize()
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
    var matchedMessage: TranscriptMatch?
    let scope: SessionScope
    let shelf: TranscriptImageShelf
    let openImage: (AttachmentImage) -> Void

    @Environment(AppModel.self) private var app
    // Gaps are set in points at the default text size and grow with the text.
    @Environment(\.comfortableSpacing) private var comfortableSpacing
    @ScaledMetric(relativeTo: .body) private var unit: CGFloat = 1
    /// The kind glyph's box, scaled with the caption it is set in, so the
    /// images an opened step produced stand in the same column as its words.
    @ScaledMetric(relativeTo: .caption) private var markSlot: CGFloat = StepColumn.mark

    nonisolated static func == (lhs: TranscriptBlockView, rhs: TranscriptBlockView) -> Bool {
        lhs.block == rhs.block && lhs.isFound == rhs.isFound && lhs.findWords == rhs.findWords
            && lhs.matchedProse == rhs.matchedProse && lhs.matchedMessage == rhs.matchedMessage
            && lhs.scope === rhs.scope
    }

    var body: some View {
        // One container whatever the block holds, so the lazy stack counts
        // blocks without building them.
        VStack(alignment: .leading, spacing: 0) {
            content
        }
        // An open group's members stand in from its header, so the eye
        // sees where the group ends.
        .padding(.leading, block.memberOf == nil ? 0 : Metrics.listMemberIndent)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background {
            if isFound {
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .fill(Theme.wash)
                    .padding(.horizontal, -8)
                    .padding(.vertical, -4)
                    .accessibilityHidden(true)
            }
        }
        .modifier(TranscriptTime(timestamp: block.memberOf == nil ? block.timestamp : nil))
        .padding(.top, gap * unit * (comfortableSpacing ? 1 : 0.65))
    }

    @ViewBuilder private var content: some View {
        switch block.content {
        case .prose(let prose):
            ReplyRowView(prose: prose, findWords: findWords, matched: matchedProse, passage: { block.searchText })
        case .row(let row, let isOpen):
            rowContent(row, isOpen: isOpen)
        case .actionGroup(let count, let isOpen):
            ActionGroupLine(count: count, isOpen: isOpen) { toggleDisclosure(isOpen: isOpen) }
        case .step(let step, let isOpen):
            stepLine(step, isOpen: isOpen)
        case .seenDivider:
            SeenDivider()
        case .pending(let pending):
            PendingBubble(pending: pending)
                .equatable()
            let images = pending.images(sessionRoute: scope.thread.model?.imageSessionRoute)
            if !images.isEmpty {
                ImageStrip(images: images, fromSender: true, shelf: shelf,
                           read: { [scope] in try await scope.imageData(for: $0) }, open: openImage)
            }
        case .moreQueued(let count):
            MoreQueuedLine(count: count)
        case .warning(let warning):
            WarningChip(title: warning.warning.title, message: Text(verbatim: warning.text), hint: warning.warning.hint)
        }
    }

    @ViewBuilder
    private func rowContent(_ row: TranscriptRow, isOpen: Bool) -> some View {
        switch row.content {
        case .user(let message):
            if !message.files.isEmpty {
                VStack(alignment: .trailing, spacing: 0) {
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
                .frame(maxWidth: .infinity, alignment: .trailing)
            }
            PersonBubble(message: message, findWords: findWords, findMatch: matchedMessage, scope: scope, sourceItemKey: row.transcriptKey)
                .equatable()
        case .note(let text):
            NoteLine(text: text)
        case .activity(let activity):
            if activity.family == .reasoning {
                ThoughtLine(
                    text: activity.thought ?? "",
                    recordedLength: activity.item.bodyOmitted == true ? activity.item.outlineMeta?.thoughtCharCount : nil,
                    duration: activity.duration, isOpen: isOpen, toggle: toggle)
                    .equatable()
            } else {
                // A delegate's start, an answered question, an item of a kind
                // this build does not know: each a line of its own.
                stepLine(row, isOpen: isOpen)
            }
        case .notice(let notice):
            NoticeView(
                notice: notice, isOpen: isOpen, toggle: toggle, scope: scope,
                openDelegate: openAgent,
                openJob: { app.router.push(.jobLog(ownerRef: scope.ref, jobId: $0)) })
        case .failure(let failure):
            switch failure.kind {
            case .turn(let error):
                TurnFailure(scope: scope, error: error, turnId: row.turnId)
            case .warning(let warning):
                WarningChip(title: warning.title, message: Text(verbatim: warning.message), hint: warning.hint)
            case .thought(let text, _):
                ThoughtLine(text: text, recordedLength: nil, duration: nil, isOpen: isOpen, toggle: toggle)
                    .equatable()
            }
        case .attachments(let attachments):
            // Only a tool's output image names a source; the rest are the
            // person's, and sit under their message.
            ImageStrip(
                images: attachments.images, fromSender: attachments.images.allSatisfy { $0.image.source == nil },
                shelf: shelf, read: { [scope] in try await scope.imageData(for: $0) }, open: openImage)
        case .time(let date):
            TimeMarker(date: date)
        case .metrics(let duration, let usage, let cost):
            ViewThatFits(in: .horizontal) {
                HStack { turnFacts(duration, usage: usage, cost: cost) }
                VStack(alignment: .leading) { turnFacts(duration, usage: usage, cost: cost) }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .accessibilityElement(children: .combine)
        case .assistant, .run, .question:
            // A reply is its rows, a run its calls, and a waiting question
            // the dock's: none is ever a block.
            EmptyView()
        }
    }

    @ViewBuilder
    private func turnFacts(_ duration: Int?, usage: EvenerUsage?, cost: String?) -> some View {
        if let duration { Text(verbatim: elapsed(Double(duration) / 1000)) }
        if let usage {
            Text("↑\(usage.inputTokens.formatted()) ↓\(usage.outputTokens.formatted())")
                .accessibilityLabel(Text("\(usage.inputTokens) input tokens, \(usage.outputTokens) output tokens"))
        }
        if let cost { Text(verbatim: cost) }
    }

    @ViewBuilder
    private func stepLine(_ step: TranscriptRow, isOpen: Bool) -> some View {
        if case .activity(let activity) = step.content {
            StepLine(step: step, scope: scope, agents: isOpen ? scope.inlineAgents(for: step) : [], isOpen: isOpen,
                     toggle: { toggleDisclosure(isOpen: isOpen) },
                     file: isOpen ? workingFile(in: step) : nil, openFile: { app.router.push(.document($0)) },
                     openAgent: openAgent) {
                app.router.push(.evidence(ref: scope.ref, rowKey: step.key))
            }
            .equatable()
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.call.\(activity.toolName ?? activity.item.type).\(step.key)")
            if isOpen, !activity.images.isEmpty {
                ImageStrip(
                    images: activity.images, fromSender: false, shelf: shelf,
                    read: { [scope] in try await scope.imageData(for: $0) }, open: openImage
                )
                .padding(.leading, StepColumn.width(mark: markSlot))
                .padding(.bottom, 8)
            }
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

    private var toggle: () -> Void {
        { [presentation = scope.presentation, id = block.id] in presentation.toggle(id) }
    }

    private func toggleDisclosure(isOpen: Bool) {
        // Keep the control where the reader tapped as the content below it grows.
        if !isOpen { scope.presentation.leftEnd() }
        toggle()
    }

    /// The space above the block at the default text size.
    ///
    /// Small things in a row sit a small gap apart; a different kind of thing
    /// stands a full gap from its neighbours. A machinery line is a tap
    /// target tall and brings the small gap itself, so beside one an aside
    /// needs no more, and `smallGap` more reads as a full gap.
    private var gap: CGFloat {
        switch block.lead {
        case .first, .besideMachinery:
            return 0
        case .continues:
            if block.content.isMachinery { return 0 }
            switch block.content {
            // A reply's rows bring the gaps their Markdown calls for.
            case .prose: return 0
            case .moreQueued: return 6
            default: return 8
            }
        case .followsAside, .followsMachinery:
            return Self.smallGap
        case .follows:
            if block.content.isMachinery { return Self.smallGap }
            switch block.content {
            case .seenDivider:
                return 28
            case .row(let row, _):
                if case .time = row.content { return 28 }
                return 22
            default:
                return 22
            }
        }
    }

    private static let smallGap: CGFloat = 10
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

/// A failed turn's cap. Retry belongs to the conversation's last turn only,
/// so only that turn's cap asks the session whether it may.
private struct TurnFailure: View {
    let scope: SessionScope
    let error: TurnError
    let turnId: String?

    var body: some View {
        let isLast = turnId != nil && scope.thread.model?.turns.last?.id == turnId
        FailureCap(error: error, retry: isLast ? scope.retryEligibility : nil) {
            scope.retry()
        }
    }
}
