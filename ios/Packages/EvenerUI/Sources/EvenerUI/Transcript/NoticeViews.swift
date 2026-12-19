import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

// What the system says in a transcript: notices as rows, warnings as amber
// chips, what a delegate, a job or a watch delivered as rows that go to it,
// a failed turn's cap, time markers, and the seen divider.

/// A system notice or a steer: a row. One that holds text for the agent
/// opens to it in place.
struct NoticeView: View {
    let notice: Notice
    let isOpen: Bool
    let toggle: () -> Void
    /// The session's activity, which knows what its jobs run.
    let scope: SessionScope
    let openDelegate: (InlineAgent) -> Void
    let openJob: (String) -> Void

    var body: some View {
        if let fragments = notice.notifications {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(Array(fragments.enumerated()), id: \.offset) { _, fragment in
                    switch fragment {
                    case .notification(let notification):
                        NotificationRow(
                            notification: notification, isOpen: isOpen, toggle: toggle, scope: scope,
                            openDelegate: openDelegate, openJob: openJob)
                    case .text(let text):
                        RowSlot {
                            SessionMarkdownText(text.trimmingCharacters(in: .whitespacesAndNewlines), style: .row)
                                .foregroundStyle(Theme.inkSecondary)
                        }
                    }
                }
            }
        } else if notice.needsAttention {
            WarningChip(title: nil, message: NoticeWords(notice).caption, hint: notice.hint)
        } else {
            FoldingCaption(words: NoticeWords(notice), isOpen: isOpen, toggle: toggle)
                // A hook that failed is a counted failure of its stretch.
                .accessibilityIdentifier(notice.failedHook ? "transcript.row.notice.failedHook" : "transcript.row.notice")
        }
    }
}

/// A notice with nothing to open: a row that is not a button, with what it
/// is about under its words.
private struct PlainNotice: View {
    let text: Text
    var target: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            RowSlot {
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
            if let folded = words.folded {
                FoldedNotice(caption: words.caption, folded: folded, isLiteral: words.foldedIsLiteral, isOpen: isOpen, toggle: toggle)
            } else {
                PlainNotice(text: words.caption, target: words.target)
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

/// A notice's fold line, with the text it folds opening beneath it.
private struct FoldedNotice: View {
    let caption: Text
    let folded: String
    /// Whether the folded text is a command's own output, shown as code.
    var isLiteral = false
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Button(action: toggle) {
                RowSlot { FoldLine(words: caption, isOpen: isOpen) }
            }
            .buttonStyle(.plain)
            .accessibilityLabel(caption)
            .accessibilityValue(foldedValue(isOpen))
            if isOpen {
                Group {
                    if isLiteral {
                        Text(verbatim: folded).textStyle(.code)
                    } else {
                        SessionMarkdownText(folded, style: .supporting)
                            .font(.system(.footnote, design: .serif, weight: .regular))
                            .lineHeight(.multiple(factor: 1.4))
                    }
                }
                .foregroundStyle(Theme.inkSecondary)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityIdentifier("transcript.opened")
                .underRow()
            }
        }
    }
}

/// A warning: amber ink on an amber tint, with what to do about it when the
/// warning says. Amber means a person may be needed, which is what a warning
/// is.
struct WarningChip: View {
    let title: String?
    let message: Text
    let hint: String?

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.system(.footnote, design: .default, weight: .regular))
                .accessibilityLabel(Text("Warning", comment: "VoiceOver label of the mark on a warning in the transcript."))
            VStack(alignment: .leading, spacing: 2) {
                if let title {
                    Text(verbatim: title).fontWeight(.semibold)
                }
                message.fontWeight(.medium)
                if let hint {
                    Text(verbatim: hint)
                }
            }
            .textStyle(.caption)
            .multilineTextAlignment(.leading)
        }
        .foregroundStyle(Signal.needsYou.ink)
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .background(Signal.needsYou.tint, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("transcript.row.warning")
    }
}

/// What a delegate, a job or a watch delivered, as a row that goes to it: an
/// agent to its conversation, whose end is its report; a job to its log; a
/// watch to its details, which reach the job it watches.
struct NotificationRow: View {
    let notification: SteeringNotification
    /// The fold state of the notice it is in, which a row that is a notice
    /// folds by.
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
                    NotificationEvidence(evidence: facts.evidence, complete: destination == nil)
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
        case .delegate: .agent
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
        case .delegate, .job:
            return nil
        }
    }

    private var destination: (kind: DestinationKind, go: () -> Void)? {
        switch notification.source {
        case .delegate:
            guard let agent = scope.inlineAgent(for: notification) else { return nil }
            return (.agent, { openDelegate(agent) })
        case .job:
            guard let job = notification.jobId, job != "self" else { return nil }
            return (.job, { openJob(job) })
        case .watch, .watchSend, .observerCallback:
            if let id = notification.watchId {
                return (.watch, { app.router.openWatch(id, receiverRef: scope.ref, watchedJob: watchedJob) })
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

/// The little a notification's row shows of what it delivered: a line of
/// output, an agent's own words, or what the system said.
private struct NotificationEvidence: View {
    let evidence: NotificationRowFacts.Evidence?
    /// Whether the row goes nowhere, so shows all it has.
    let complete: Bool

    var body: some View {
        switch evidence {
        case .output(let line):
            Text(verbatim: line)
                .textStyle(.code)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(1)
                .truncationMode(.tail)
        case .report(let words):
            // The agent's voice, so New York; its rendered Markdown, read as
            // plain words, since the whole row is one target. A row that goes
            // nowhere is the only place its words can be read, so it shows
            // them all.
            Text(verbatim: String(MarkdownLinks.inline(complete ? words : String(words.prefix(1024))).characters))
                .textStyle(.aside)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(complete ? nil : 4)
        case .words(let words):
            Text(verbatim: words)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
        case nil:
            EmptyView()
        }
    }
}

/// The cap a failed turn ends in: that it failed, what failed, and Retry
/// when retrying would do something.
struct FailureCap: View {
    let error: TurnError
    /// Whether Retry shows, and whether it can be pressed; nil hides it.
    let retry: RetryEligibility?
    let onRetry: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Hairline()
            HStack(alignment: .center, spacing: 7) {
                StatusMark(.failed)
                Text(verbatim: title)
                    .textStyle(.state)
                    .foregroundStyle(Signal.failed.ink)
            }
            if let message {
                Text(verbatim: message)
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.ink)
                    .textSelection(.enabled)
            }
            if !error.hint.isEmpty {
                Text(verbatim: error.hint)
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
            }
            if retry == .allowed || retry == .pendingInputOwned || retry == .pendingNotReady {
                Button(action: onRetry) {
                    Text("Retry", comment: "Button under a failed turn: asks the agent to continue.")
                }
                // The one thing to do about a failed turn, as on its card on
                // the Board.
                .buttonStyle(.ink)
                .disabled(retry != .allowed)
                .accessibilityIdentifier("transcript.retry")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.failure")
    }

    private var title: String {
        error.title.isEmpty
            ? String(localized: "This turn failed", comment: "Heading of the cap under a failed turn that has no title of its own.")
            : error.title
    }

    /// The failure's message, unless it only repeats the title.
    private var message: String? {
        let message = error.message.trimmingCharacters(in: .whitespacesAndNewlines)
        return message.isEmpty || message == error.title ? nil : message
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
                HStack(spacing: 0) {
                    Spacer(minLength: 0)
                    Button(action: onRetry) {
                        Text("Retry", comment: "Button on the card of a failed turn: asks the agent to continue.")
                    }
                    .buttonStyle(.ink)
                    .disabled(retry != .allowed)
                    .accessibilityIdentifier("transcript.retry")
                }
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
