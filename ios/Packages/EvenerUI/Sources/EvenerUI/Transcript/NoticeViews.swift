import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

// What the system says in a transcript: notices as small captions,
// warnings as amber chips, what a delegate, a job or a watch delivered as
// cards, a failed turn's cap, time markers, and the seen divider.

/// A system notice or a steer: a small caption. One that holds
/// text for the agent opens to it in place.
struct NoticeView: View {
    let notice: Notice
    let isOpen: Bool
    let toggle: () -> Void
    /// The session's activity, which knows what its jobs run.
    let scope: SessionScope
    let openDelegate: (InlineAgent) -> Void
    let openJob: (String) -> Void

    var body: some View {
        if case .quietYield(let label, let commentary) = notice.event {
            VStack(alignment: .leading, spacing: 4) {
                HStack(alignment: .firstTextBaseline) {
                    if let label {
                        SessionMarkdownText(label, style: .caption)
                    } else { Text("Waiting quietly").textStyle(.caption) }
                    if commentary != nil {
                        Button(action: toggle) {
                            Image(systemName: isOpen ? "chevron.up" : "chevron.down")
                                .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                        }
                        .accessibilityLabel("Wait note")
                        .accessibilityValue(foldedValue(isOpen))
                    }
                }
                if isOpen, let commentary {
                    SessionMarkdownText(commentary, style: .supporting)
                        .accessibilityIdentifier("transcript.opened")
                }
            }
            .foregroundStyle(Theme.inkSecondary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("transcript.row.notice")
        } else if let fragments = notice.notifications {
            VStack(alignment: .leading, spacing: 10) {
                ForEach(Array(fragments.enumerated()), id: \.offset) { _, fragment in
                    switch fragment {
                    case .notification(let notification):
                        NotificationCard(
                            notification: notification, scope: scope, openDelegate: openDelegate, openJob: openJob)
                    case .text(let text):
                        SessionMarkdownText(text.trimmingCharacters(in: .whitespacesAndNewlines), style: .caption)
                    }
                }
            }
        } else if notice.tone == .attention || notice.tone == .warning {
            WarningChip(title: nil, message: NoticeWords(notice).caption, hint: notice.hint)
        } else {
            FoldingCaption(words: NoticeWords(notice), isOpen: isOpen, toggle: toggle)
        }
    }
}

/// A small caption.
private struct Caption: View {
    let text: Text
    var target: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            text
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
            if let target {
                Text(verbatim: target)
                    .font(.system(.caption, design: .monospaced, weight: .regular))
                    .foregroundStyle(Theme.inkTertiary)
                    .lineLimit(2)
                    .truncationMode(.middle)
            }
        }
        .multilineTextAlignment(.leading)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
    }
}

/// A caption that may hold more: text it shows under itself, or text it
/// folds until tapped.
private struct FoldingCaption: View {
    let words: NoticeWords
    let isOpen: Bool
    let toggle: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            if let folded = words.folded {
                Button(action: toggle) {
                    HStack(alignment: .firstTextBaseline, spacing: 5) {
                        words.caption
                        (isOpen ? Text("Hide") : Text("Show"))
                            .foregroundStyle(Theme.accentInk)
                    }
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                    .multilineTextAlignment(.leading)
                    .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityValue(foldedValue(isOpen))
                if isOpen {
                    SessionMarkdownText(folded, style: .supporting)
                        .font(.system(.footnote, design: .serif, weight: .regular))
                        .lineHeight(.multiple(factor: 1.4))
                        .foregroundStyle(Theme.inkSecondary)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .accessibilityIdentifier("transcript.opened")
                }
            } else {
                Caption(text: words.caption, target: words.target)
                if let body = words.body {
                    SessionMarkdownText(body, style: .supporting)
                        .font(.system(.subheadline, design: .serif, weight: .regular))
                        .lineHeight(.multiple(factor: 1.4))
                        .foregroundStyle(Theme.inkSecondary)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("transcript.row.notice")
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

/// What a delegate, a job or a watch delivered, as a card: who, what
/// happened, and what it said. A card that has more behind it (a delegate's
/// transcript, a job's log) opens it when tapped.
struct NotificationCard: View {
    let notification: SteeringNotification
    let scope: SessionScope
    let openDelegate: (InlineAgent) -> Void
    let openJob: (String) -> Void

    /// The session's jobs, read while a watch's card names one.
    @State private var jobs: ActivityObservation?
    @State private var watches: ActivityObservation?
    @Environment(AppModel.self) private var app

    var body: some View {
        let words = NotificationWords(notification, watchedJob: watchedJobTitle)
        CardBody(words: words, action: action, agentProse: notification.source == .delegate,
                 sourceJob: notification.watchId != nil ? sourceJob : nil,
                 headerIdentifier: headerIdentifier)
        // A watch's notification names its job only by id; the session's
        // jobs say what it runs.
        .onAppear {
            if watchedJob != nil, jobs == nil { jobs = scope.activity.observe(.jobs) }
            if watchedJob != nil, notification.watchId != nil, watches == nil { watches = scope.activity.observe(.watches) }
        }
        .onDisappear {
            jobs?.release()
            jobs = nil
            watches?.release()
            watches = nil
        }
    }

    /// What the job a watch's card is about runs, named as Overview names
    /// it, when it is one of the session's.
    private var watchedJobTitle: String? {
        guard let watchedJob, case .job(let title) = scope.activity.watchSubject(watchedJob) else { return nil }
        return title
    }

    private var headerIdentifier: String {
        guard notification.watchId != nil else { return "transcript.card" }
        if case .watchProgress = notification.headline { return "transcript.watch.progress" }
        return "transcript.watch.notification"
    }

    /// The job a watch's card is about, when it is one of the session's.
    private var watchedJob: String? {
        switch notification.source {
        case .watch, .watchSend, .observerCallback:
            guard let job = notification.jobId, job != "self" else { return nil }
            return job
        case .delegate, .job:
            return nil
        }
    }

    private var action: (() -> Void)? {
        switch notification.source {
        case .delegate:
            guard let agent = scope.inlineAgent(for: notification) else { return nil }
            return { openDelegate(agent) }
        case .job:
            guard let job = notification.jobId, job != "self" else { return nil }
            return { openJob(job) }
        case .watch, .watchSend, .observerCallback:
            if let id = notification.watchId {
                return { app.router.openWatch(id, receiverRef: scope.ref) }
            }
            return sourceJob
        }
    }

    private var sourceJob: (() -> Void)? {
        guard let id = watchedJob else { return nil }
        let knownJob = scope.activity.jobs.rows.first { $0.jobId == id }
        if let watchID = notification.watchId,
           id.hasPrefix("job_"),
           let watch = scope.activity.watches.rows.first(where: {
               $0.receiverRef == scope.ref && $0.watch.id == watchID && $0.watch.source == id
           }), !watch.sourceRef.isEmpty {
            return { app.router.push(.jobLog(ownerRef: watch.sourceRef, jobId: id)) }
        }
        if let owner = knownJob?.ownerRef, !owner.isEmpty {
            return { app.router.push(.jobLog(ownerRef: owner, jobId: id)) }
        }
        guard let link = SessionEntityLink(id), case .job = link else { return nil }
        return { Task { await app.router.open(link, from: scope) } }
    }
}

private struct CardBody: View {
    let words: NotificationWords
    let action: (() -> Void)?
    let agentProse: Bool
    let sourceJob: (() -> Void)?
    let headerIdentifier: String

    var body: some View {
        if let action, agentProse {
            // A link within the report and a long press to select text have their own gestures.
            card.onTapGesture(perform: action)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("transcript.agentReport")
        } else {
            card
        }
    }

    private var card: some View {
        let shape = RoundedRectangle(cornerRadius: 16, style: .continuous)
        return VStack(alignment: .leading, spacing: 8) {
            if let action {
                Button(action: action) { header.frame(minHeight: Metrics.minimumTarget).contentShape(Rectangle()) }
                    .buttonStyle(CardButtonStyle())
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier(headerIdentifier)
            } else {
                header.accessibilityElement(children: .combine).accessibilityIdentifier("transcript.card")
            }
            if let body = words.body {
                Group {
                    if agentProse, action != nil { AgentReportPreview(source: body) }
                    else if agentProse { SessionMarkdownText(body, style: .supporting) }
                    else { Text(verbatim: body).textStyle(.supporting) }
                }
                    .foregroundStyle(Theme.ink)
                    .lineLimit(8)
            }
            ForEach(words.concerns, id: \.self) { concern in
                SessionMarkdownText(concern, style: .supporting)
                    .foregroundStyle(Signal.needsYou.ink)
            }
            if let excerpt = words.excerpt {
                Text(verbatim: excerpt)
                    .textStyle(.code)
                    .foregroundStyle(Theme.inkSecondary)
                    .lineLimit(6)
            }
            if let sourceJob {
                Button(action: sourceJob) {
                    Label("Open source job", systemImage: "terminal")
                        .textStyle(.caption)
                        .frame(minHeight: Metrics.minimumTarget)
                }
                .accessibilityIdentifier("transcript.watch.sourceJob")
            }
        }
        .multilineTextAlignment(.leading)
        .padding(14)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .background(Theme.raised, in: shape)
        .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
        .contentShape(shape)
    }

    private var header: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                title
                outcome
                Spacer(minLength: 8)
            }
            VStack(alignment: .leading, spacing: 2) {
                title
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    outcome
                    Spacer(minLength: 0)
                }
            }
        }
    }

    private var title: some View {
        HStack(alignment: .firstTextBaseline, spacing: 7) {
            Image(systemName: words.symbol)
                .font(.system(.footnote, design: .default, weight: .regular))
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
            Text(verbatim: words.title)
                .textStyle(.rowTitle)
                .foregroundStyle(action == nil ? Theme.ink : Theme.accentInk)
                .lineLimit(2)
        }
    }

    private var outcome: some View {
        HStack(alignment: .center, spacing: 6) {
            if let signal = words.signal { StatusMark(signal) }
            words.outcome
                .textStyle(.state)
                .foregroundStyle(words.signal?.ink ?? Theme.inkSecondary)
        }
    }

}

/// A short reading sample of the report. The card opens the complete conversation.
private struct AgentReportPreview: View {
    let source: String
    @State private var content = MarkdownContent()

    var body: some View {
        let excerpt = source.prefix(512)
        MarkdownView(content, compactHeadings: true, maximumRows: 2)
            .lineLimit(4)
            .environment(\.wrapsToolContent, true)
            .task(id: excerpt) { await content.update(String(excerpt), isStreaming: false).value }
    }
}

private struct CardButtonStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .opacity(configuration.isPressed ? 0.6 : 1)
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
