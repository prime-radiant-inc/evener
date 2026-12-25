import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

// What the system says in a transcript: notices and warnings as rows, what
// a delegate, a job or a watch delivered as rows that go to it, a failed
// turn as a card or a row, time markers, and the seen divider.

/// A system notice or a steer: a row. One that holds text for the agent
/// opens to it in place. Each notification a steer delivers is a row of its
/// own, and one that folds opens apart from the others.
struct NoticeView: View {
    let notice: Notice
    let isOpen: Bool
    let toggle: () -> Void
    /// Of a steer's notifications, the indexes into its fragments of the
    /// ones open.
    let openNotifications: Set<Int>
    let toggleNotification: (Int) -> Void
    /// The session's activity, which knows what its jobs run.
    let scope: SessionScope
    let openDelegate: (InlineAgent) -> Void
    let openJob: (String) -> Void
    var visibleFragmentRange: Range<Int>? = nil

    var body: some View {
        if let fragments = notice.notifications, visibleFragmentRange == nil, fragments.count > 1 {
            notifications(fragments)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("transcript.notifications")
        } else if let fragments = notice.notifications, let visibleFragmentRange {
            notifications(fragments, indexes: Array(visibleFragmentRange))
        } else if let fragments = notice.notifications {
            // A container over a single row takes the row's own identifier,
            // so a steer of one fragment has none.
            notifications(fragments)
        } else if case .quietYield(let note?, let commentary) = notice.event {
            QuietNote(note: note, commentary: commentary)
        } else if notice.needsAttention {
            let words = NoticeWords(notice)
            AlertRow(
                signal: notice.reportsFailure ? .failed : .needsYou, title: warningTitle,
                message: words.caption, hint: notice.hint, wholeText: notice.reportsFailure ? words.wholeText : nil,
                isOpen: isOpen, toggle: toggle)
        } else {
            FoldingCaption(words: NoticeWords(notice), isOpen: isOpen, toggle: toggle)
                // A hook that failed is a counted failure of its stretch.
                .accessibilityIdentifier(notice.failedHook ? "transcript.row.notice.failedHook" : "transcript.row.notice")
        }
    }

    /// A steer's fragments: each notification a row of its own, and the text
    /// between them.
    private func notifications(_ fragments: [SteeringFragment], indexes: [Int]? = nil) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            ForEach(indexes ?? Array(fragments.indices), id: \.self) { index in
                fragmentView(fragments[index], index: index)
            }
        }
    }

    @ViewBuilder
    private func fragmentView(_ fragment: SteeringFragment, index: Int) -> some View {
        switch fragment {
        case .notification(let notification):
            NotificationRow(
                notification: notification, isOpen: openNotifications.contains(index),
                toggle: { toggleNotification(index) }, scope: scope,
                openDelegate: openDelegate, openJob: openJob)
        case .text(let text):
            RowSlot {
                SessionMarkdownText(text.trimmingCharacters(in: .whitespacesAndNewlines), style: .row)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }

    /// A daemon warning's own title, which its row's line shows.
    private var warningTitle: String? {
        guard case .attentionWarning(let warning) = notice.event else { return nil }
        return warning.title
    }
}

/// The agent speaking quietly, ending its turn without asking for the
/// person: said as a reply is, on the voice edge, a step down in ink. Its
/// commentary follows it, set as a reply's Markdown is; nothing folds.
private struct QuietNote: View {
    let note: String
    let commentary: String?
    @State private var content = MarkdownContent()

    /// A quiet note's ink. A step down from a reply's is on trial; a reply's
    /// own `Theme.ink` is the fallback.
    private static let ink = Theme.inkSecondary

    var body: some View {
        VStack(alignment: .leading, spacing: Space.s) {
            SessionMarkdownText(note, style: .prose)
                .foregroundStyle(Self.ink)
            if commentary != nil {
                MarkdownView(content)
                    .environment(\.markdownInk, Self.ink)
                    .environment(\.markdownHeadingInk, Self.ink)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.quietNote")
        .task(id: commentary) {
            guard let commentary else { return }
            await content.update(commentary, isStreaming: false).value
        }
    }
}

/// A notice with nothing to open: a row that is not a button, with what it
/// is about under its words.
private struct PlainNotice: View {
    let text: Text
    var target: String?
    /// The status mark in the column ahead of the words, if any.
    var mark: Signal?

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            RowSlot {
                if let mark { StatusMark(mark).accessibilityIdentifier(mark.markIdentifier) }
            } words: {
                text
                    .textStyle(.row)
                    .foregroundStyle(Theme.inkSecondary)
                    .multilineTextAlignment(.leading)
            }
            if let target {
                Text(verbatim: target)
                    .font(.system(.caption, design: .monospaced, weight: .regular))
                    .foregroundStyle(Theme.inkTertiary)
                    .lineLimit(2)
                    .truncationMode(.middle)
                    .underRow()
            }
        }
        .accessibilityElement(children: .combine)
    }
}

/// A notice that may hold more: text it shows under itself, or text it
/// folds until tapped, behind a fold line like a thought's.
private struct FoldingCaption: View {
    let words: NoticeWords
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if words.opens {
                FoldedNotice(
                    caption: words.caption, folded: words.folded, isLiteral: words.foldedIsLiteral,
                    isAgentNotes: words.foldedIsAgentNotes, mark: words.mark, wholeText: words.wholeText,
                    isOpen: isOpen, toggle: toggle)
            } else {
                PlainNotice(text: words.caption, target: words.target, mark: words.mark)
                if let body = words.body {
                    SessionMarkdownText(body, style: .supporting)
                        .font(.system(.subheadline, design: .serif, weight: .regular))
                        .lineHeight(.multiple(factor: 1.4))
                        .foregroundStyle(Theme.inkSecondary)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .underRow()
                }
            }
        }
        .accessibilityElement(children: .contain)
    }
}

/// A notice's fold line, with the text it folds opening beneath it. A line
/// with no text folded behind it is the notice's own words, which open in
/// the line itself.
private struct FoldedNotice: View {
    let caption: Text
    let folded: String?
    /// Whether the folded text is a command's own output, shown as code.
    var isLiteral = false
    /// Whether the folded text is notes an agent wrote, in the agent's face.
    var isAgentNotes = false
    /// The status mark in the column ahead of the line, if any.
    var mark: Signal?
    /// The notice's whole text, when the line is that text opening in place.
    var wholeText: String?
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            ZStack(alignment: .topLeading) {
                if let mark {
                    RowSlotMark(signal: mark, identifier: mark.markIdentifier)
                }
                if let wholeText {
                    // A line that is the notice's own words offers on touch
                    // and hold what a message offers: Copy takes the whole
                    // notice, and Select text picks a range of it. The
                    // context menu holds no selection once it closes, so
                    // the next tap reaches the button and folds the line.
                    line.messageMenu(text: wholeText, drawnVerbatim: true)
                } else {
                    line
                }
            }
            if isOpen, let folded {
                // What a failed hook printed is code in full ink; notes an
                // agent handed over are in the agent's face; anything else
                // the system said is set as a row's words.
                Group {
                    if isLiteral {
                        Text(verbatim: folded)
                            .textStyle(.code)
                            .foregroundStyle(Theme.ink)
                    } else if isAgentNotes {
                        SessionMarkdownText(folded, style: .aside)
                            .foregroundStyle(Theme.inkSecondary)
                    } else {
                        SessionMarkdownText(folded, style: .row)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                }
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityIdentifier("transcript.opened")
                .underRow()
            }
        }
    }

    /// The fold line: one button that opens and folds the notice.
    private var line: some View {
        Button(action: toggle) {
            RowSlot { FoldLine(words: caption, isOpen: isOpen) }
        }
        .buttonStyle(.plain)
        .accessibilityLabel(caption)
        .accessibilityValue(foldedValue(isOpen))
    }
}

extension Signal {
    /// The identifier of this status mark in a notice's mark column.
    fileprivate var markIdentifier: String {
        self == .failed ? "transcript.mark.failed" : "transcript.mark.needsYou"
    }
}

/// A warning or an error: a row with a mark in its column and its words in
/// the mark's ink. A warning, where nothing has failed yet, carries the
/// needs-you mark; an error, which reports that something failed, carries
/// the failed mark. Its line is its title, or what it says when it has
/// none; it folds what else it says and what to do about it, opening them
/// under the line. An error that is only its own words, too long for one
/// line, folds and opens as a long notice does. One with nothing more to say
/// has nothing to open and is never cut.
struct AlertRow: View {
    let signal: Signal
    let title: String?
    let message: Text
    let hint: String?
    /// All it says, when that is its line and is too long for one.
    var wholeText: String?
    let isOpen: Bool
    let toggle: () -> Void

    private var markIdentifier: String { signal.markIdentifier }

    private var rowIdentifier: String {
        signal == .failed ? "transcript.row.error" : "transcript.row.warning"
    }

    var body: some View {
        let line = (title.map { Text(verbatim: $0) } ?? message).foregroundStyle(signal.ink)
        let opens = title != nil || hint != nil
        VStack(alignment: .leading, spacing: 0) {
            if opens {
                // The mark stands beside the line's button, so it is found
                // and read on its own.
                ZStack(alignment: .topLeading) {
                    RowSlotMark(signal: signal, identifier: markIdentifier)
                    Button(action: toggle) {
                        RowSlot { FoldLine(words: line, isOpen: isOpen) }
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(line)
                    .accessibilityValue(foldedValue(isOpen))
                }
                if isOpen {
                    VStack(alignment: .leading, spacing: Space.xs) {
                        if title != nil {
                            message
                                .textStyle(.supporting)
                                .foregroundStyle(signal.ink)
                        }
                        if let hint {
                            Text(verbatim: hint)
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                        }
                    }
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("transcript.opened")
                    .underRow()
                }
            } else if let wholeText {
                FoldedNotice(
                    caption: line, folded: nil, mark: signal, wholeText: wholeText, isOpen: isOpen, toggle: toggle)
            } else {
                RowSlot {
                    StatusMark(signal).accessibilityIdentifier(markIdentifier)
                } words: {
                    FoldLine.text(line, isOpen: false, folds: false)
                        .accessibilityElement(children: .combine)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(rowIdentifier)
    }
}

/// What a delegate, a job or a watch delivered, as a row that goes to it: an
/// agent to its conversation, whose end is its report; a job to its log; a
/// watch to its details, which reach the job it watches.
struct NotificationRow: View {
    let notification: SteeringNotification
    /// Whether a row that is a notice is open, apart from the other
    /// notifications of its steer.
    let isOpen: Bool
    let toggle: () -> Void
    let scope: SessionScope
    let openDelegate: (InlineAgent) -> Void
    let openJob: (String) -> Void

    /// The session's jobs, read while a watch's row names one.
    @State private var jobs: ActivityObservation?
    @Environment(AppModel.self) private var app

    var body: some View {
        let words = NotificationWords(notification)
        let facts = NotificationRowFacts(notification, watchedJobName: watchedJobTitle)
        let destination = destination
        let kind = destination?.kind ?? ownKind
        VStack(alignment: .leading, spacing: 0) {
            if facts.isNotice, case .words(let folded) = facts.evidence {
                FoldedNotice(caption: words.event, folded: folded, isOpen: isOpen, toggle: toggle)
            } else {
                DestinationRow(
                    kind: kind, event: words.event, name: facts.name, signal: words.signal, standsAlone: true,
                    identifier: identifier(kind), go: destination?.go
                ) {
                    // The sender's conversation need not show what it sent, so
                    // a session's message is read here.
                    NotificationEvidence(
                        evidence: facts.evidence, complete: destination == nil || notification.source == .session)
                    ForEach(facts.concerns, id: \.self) { concern in
                        Text(verbatim: String(MarkdownLinks.inline(concern).characters))
                            .textStyle(.aside)
                            .foregroundStyle(Signal.needsYou.ink)
                            .lineLimit(destination == nil ? nil : 2)
                    }
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.notification")
        // A watch's notification names its job only by id; the session's
        // jobs say what it runs, and who owns its log.
        .onAppear {
            if watchedJob != nil, jobs == nil { jobs = scope.activity.observe(.jobs) }
        }
        .onDisappear {
            jobs?.release()
            jobs = nil
        }
    }

    /// Tests tell a watch's match from its update by these.
    private func identifier(_ kind: DestinationKind) -> String {
        switch notification.headline {
        case .outputMatched: "transcript.watch.match"
        case .watchProgress: "transcript.watch.progress"
        default: kind.identifier("transcript")
        }
    }

    private var ownKind: DestinationKind {
        switch notification.source {
        case .delegate, .session: .agent
        case .job: .job
        case .watch, .watchSend, .observerCallback: .watch
        }
    }

    /// What the job a watch's row is about runs, named as Overview names
    /// it, when it is one of the session's.
    private var watchedJobTitle: String? {
        guard let watchedJob, case .job(let title) = scope.activity.watchSubject(watchedJob) else { return nil }
        return title
    }

    /// The job a watch's row is about, when it is one of the session's.
    private var watchedJob: String? {
        switch notification.source {
        case .watch, .watchSend, .observerCallback:
            guard let job = notification.jobId, job != "self" else { return nil }
            return job
        case .delegate, .session, .job:
            return nil
        }
    }

    private var destination: (kind: DestinationKind, go: () -> Void)? {
        switch notification.source {
        case .delegate, .session:
            guard let agent = scope.inlineAgent(for: notification) else { return nil }
            return (.agent, { openDelegate(agent) })
        case .job:
            guard let job = notification.jobId, job != "self" else { return nil }
            return (.job, { openJob(job) })
        case .watch, .watchSend, .observerCallback:
            if let id = notification.watchId {
                return (.watch, {
                    app.router.openWatch(id, receiverRef: scope.ref, watchedJob: watchedJob, note: notification.watchNote)
                })
            }
            return watchedJobLog.map { (.job, $0) }
        }
    }

    /// The log of the job a watch with no id of its own reports on.
    private var watchedJobLog: (() -> Void)? {
        guard let id = watchedJob else { return nil }
        if let owner = scope.activity.jobs.rows.first(where: { $0.jobId == id })?.ownerRef, !owner.isEmpty {
            return { app.router.push(.jobLog(ownerRef: owner, jobId: id)) }
        }
        guard let link = SessionEntityLink(id), case .job = link else { return nil }
        return { Task { await app.router.open(link, from: scope) } }
    }
}

/// The little a link row shows of what it stands for: a line of output, an
/// agent's own words or the words sent to it, or what the system said.
struct NotificationEvidence: View {
    let evidence: NotificationRowFacts.Evidence?
    /// Whether the row goes nowhere, so shows all it has.
    let complete: Bool

    var body: some View {
        switch evidence {
        case .output(let line):
            // A machine's words, quieter than the row they hang from.
            Text(verbatim: line)
                .textStyle(.code)
                .foregroundStyle(Theme.inkTertiary)
                .lineLimit(1)
                .truncationMode(.tail)
        case .report(let words):
            // The agent's voice, so New York; its rendered Markdown, read as
            // plain words, since the whole row is one target. Three lines,
            // the rest behind the row; a row that goes nowhere is the only
            // place its words can be read, so it shows them all.
            Text(verbatim: String(MarkdownLinks.inline(complete ? words : String(words.prefix(1024))).characters))
                .textStyle(.aside)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(complete ? nil : 3)
        case .words(let words):
            Text(verbatim: words)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        case nil:
            EmptyView()
        }
    }
}

/// What a failed turn says: its title, its message unless that only repeats
/// the title, and what to do about it.
private struct TurnFailureWords {
    let title: String?
    let message: String?
    let hint: String?

    init(_ error: TurnError) {
        let title = error.title.trimmingCharacters(in: .whitespacesAndNewlines)
        let message = error.message.trimmingCharacters(in: .whitespacesAndNewlines)
        let hint = error.hint.trimmingCharacters(in: .whitespacesAndNewlines)
        self.title = title.isEmpty ? nil : title
        self.message = message.isEmpty || message == title ? nil : message
        self.hint = hint.isEmpty ? nil : hint
    }
}

/// The failed turn Retry can still act on: a card, because retrying is
/// something to do, as the Board's deck shows it. Retry shows while the
/// session says retrying would do something, and can be pressed when the
/// session allows it now.
struct FailedTurnCard: View {
    let error: TurnError
    /// Whether Retry shows, and whether it can be pressed; nil hides it.
    let retry: RetryEligibility?
    let onRetry: () -> Void
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        let words = TurnFailureWords(error)
        // The design system's card; EvenerCore names the Board's deck entry
        // the same.
        EvenerDesign.NeedsYouCard(
            .failed,
            state: Text("Failed", comment: "State word on the card of a failed turn in the transcript."),
            session: words.title.map { Text(verbatim: $0) }
                ?? Text("This turn failed", comment: "Heading of the card of a failed turn that has no title of its own.")
        ) {
            if let message = words.message {
                Text(verbatim: message)
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .textSelection(.enabled)
            }
            if let hint = words.hint {
                Text(verbatim: hint)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        } actions: {
            if retry == .allowed || retry == .pendingInputOwned || retry == .pendingNotReady {
                // At the trailing edge, and the card's width at the
                // accessibility sizes.
                Button(action: onRetry) {
                    Text("Retry", comment: "Button on the card of a failed turn: asks the agent to continue.")
                        .frame(maxWidth: dynamicTypeSize.isAccessibilitySize ? .infinity : nil)
                }
                .buttonStyle(.ink)
                .disabled(retry != .allowed)
                .accessibilityIdentifier("transcript.retry")
                .frame(maxWidth: .infinity, alignment: .trailing)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.failure")
    }
}

/// An older failed turn, which Retry no longer acts on: a row with the
/// failed mark in its column. It opens in place to what failed and what to
/// do about it; one with nothing more to say opens to nothing and is never
/// cut.
struct FailedTurnRow: View {
    let error: TurnError
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        let words = TurnFailureWords(error)
        let opens = words.message != nil || words.hint != nil
        VStack(alignment: .leading, spacing: 0) {
            ZStack(alignment: .topLeading) {
                RowSlotMark(signal: .failed, identifier: "transcript.mark.failed")
                if opens {
                    Button(action: toggle) {
                        RowSlot { FoldLine(words: line(words), isOpen: isOpen) }
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(line(words))
                    .accessibilityValue(foldedValue(isOpen))
                } else {
                    RowSlot { FoldLine.text(line(words), isOpen: false, folds: false) }
                        .accessibilityElement(children: .combine)
                }
            }
            if opens, isOpen {
                VStack(alignment: .leading, spacing: Space.xs) {
                    if let message = words.message {
                        Text(verbatim: message)
                            .textStyle(.supporting)
                            .foregroundStyle(Theme.inkSecondary)
                            .textSelection(.enabled)
                    }
                    if let hint = words.hint {
                        Text(verbatim: hint)
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkTertiary)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("transcript.opened")
                .underRow()
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.failedTurn")
    }

    /// That the turn failed, in the failure's ink, then its title.
    private func line(_ words: TurnFailureWords) -> Text {
        let failed = Text("Turn failed", comment: "The row of an older failed turn, before the failure's title.")
            .foregroundStyle(Signal.failed.ink)
        guard let title = words.title else { return failed }
        return Text("\(failed) \(Text(verbatim: title))", comment: "The row of an older failed turn: that it failed, then the failure's title.")
    }
}

/// When a turn began, where the transcript pauses long enough to say.
struct TimeMarker: View {
    let date: Date

    var body: some View {
        // Today needs no date; an older turn says which day.
        let format: Date.FormatStyle =
            Calendar.autoupdatingCurrent.isDateInToday(date)
            ? .dateTime.hour().minute()
            : .dateTime.weekday(.abbreviated).month(.abbreviated).day().hour().minute()
        Text(date, format: format)
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("transcript.row.time")
    }
}

/// The line between what this phone has shown of the session and what came
/// while the person was away. Ink, like the unread dot it follows from.
struct SeenDivider: View {
    var body: some View {
        HStack(spacing: 10) {
            Text("New since you were here", comment: "Divider in a transcript above what arrived while the person was away.")
                .textStyle(.caption)
                .fontWeight(.semibold)
                .foregroundStyle(Theme.ink)
                .multilineTextAlignment(.leading)
                // The rule fills the space after the words.
                .layoutPriority(1)
            Hairline().frame(minWidth: 12)
        }
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(.isHeader)
        .accessibilityIdentifier("transcript.seen")
    }
}
