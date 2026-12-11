import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

// What the system says in a transcript: notices as small captions,
// warnings as amber chips, what a delegate, a job or a watch delivered as
// rows, a failed turn's cap, time markers, and the seen divider.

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

/// What a delegate, a job or a watch delivered, as a row at the
/// transcript's margin: who and what happened on a line that opens what is
/// behind it (a delegate's transcript, a job's log, a watch), and a little
/// of what it said under that. The rest is in what the line opens.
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
        row(words)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.notification")
            // A watch's notification names its job only by id; the session's
            // jobs say what it runs.
            .onAppear {
                if watchedJob != nil, jobs == nil { jobs = scope.activity.observe(.jobs) }
                if notification.watchId != nil, (watchedJob != nil || words.match != nil), watches == nil {
                    watches = scope.activity.observe(.watches)
                }
            }
            .onDisappear {
                jobs?.release()
                jobs = nil
                watches?.release()
                watches = nil
            }
    }

    @ViewBuilder private func row(_ words: NotificationWords) -> some View {
        if isRoutineReport, let body = words.body, let action {
            RoutineAgentReport(words: words, finding: body, openAgent: action)
        } else if notification.source == .delegate {
            // A report with more to say than a routine one gets more room
            // for its own words.
            NotificationRow(words: words, action: action, hint: actionHint, identifier: headerIdentifier,
                            detailTakesTouches: true) {
                EmptyView()
            } detail: {
                ReportDetail(words: words, proseLines: 4, excerptLines: 3, isAgentProse: true,
                             opensMore: action != nil)
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("transcript.agentReport")
        } else if let match = words.match {
            NotificationRow(words: words, action: action, hint: actionHint, identifier: headerIdentifier,
                            trailing: sourceJobButton(words)) {
                EmptyView()
            } detail: {
                WatchMatchDetails(match: match)
            }
        } else {
            NotificationRow(words: words, action: action, hint: actionHint, identifier: headerIdentifier,
                            trailing: notification.watchId != nil ? sourceJobButton(words) : nil) {
                if let subject = words.subject, subject != words.title {
                    Text(verbatim: subject).textStyle(.supporting).foregroundStyle(Theme.inkSecondary).lineLimit(1)
                }
            } detail: {
                if words.subject == nil {
                    ReportDetail(words: words, proseLines: 2, excerptLines: 2, isAgentProse: false,
                                 opensMore: action != nil)
                }
            }
        }
    }

    /// The job a watch reports on, as the one other place its row goes.
    private func sourceJobButton(_ words: NotificationWords) -> NotificationAction? {
        guard let sourceJob else { return nil }
        return .init(
            symbol: "terminal",
            label: words.subject.map { Text("Log of \($0)", comment: "VoiceOver label of the button on a watch's row that opens the log of the job it watches. The placeholder is what the job runs.") }
                ?? Text("Source job log", comment: "VoiceOver label of the button on a watch's row that opens the log of the job it watches."),
            hint: Text("Opens the source job log"), identifier: "transcript.watch.sourceJob", perform: sourceJob)
    }

    private var actionHint: Text {
        switch notification.source {
        case .delegate: Text("Opens the agent transcript")
        case .job: Text("Opens the job log")
        case .watch, .watchSend, .observerCallback:
            notification.watchId != nil ? Text("Opens watch details") : Text("Opens the source job log")
        }
    }

    private var isRoutineReport: Bool {
        guard notification.source == .delegate, notification.concerns.isEmpty,
              notification.error == nil, notification.excerpt.isEmpty,
              notification.structuredResult == nil, notification.structuredResultValid != false,
              notification.tone == .neutral || notification.tone == .success else { return false }
        switch notification.headline {
        case .delegateUpdate, .delegateOutcome(.completed): return true
        default: return false
        }
    }

    /// What the job a watch's card is about runs, named as Overview names
    /// it, when it is one of the session's.
    private var watchedJobTitle: String? {
        guard let watchedJob, case .job(let title) = scope.activity.watchSubject(watchedJob) else { return nil }
        return title
    }

    private var headerIdentifier: String {
        if case .outputMatched = notification.headline { return "transcript.watch.match" }
        guard notification.watchId != nil else { return "transcript.card" }
        if case .watchProgress = notification.headline { return "transcript.watch.progress" }
        return "transcript.watch.notification"
    }

    private var watchRow: WatchRow? {
        guard let id = notification.watchId, let watch = scope.activity.watches.rows.first(where: {
            $0.receiverRef == scope.ref && $0.watch.id == id
        }) else { return nil }
        return WatchRow(watch)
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
            if case .outputMatched = notification.headline { return nil }
            return sourceJob
        }
    }

    private var sourceJob: (() -> Void)? {
        guard let id = watchedJob else { return nil }
        let knownJob = scope.activity.jobs.rows.first { $0.jobId == id }
        if id.hasPrefix("job_"), let watch = watchRow?.watch,
           watch.watch.source == id, !watch.sourceRef.isEmpty {
            return { app.router.push(.jobLog(ownerRef: watch.sourceRef, jobId: id)) }
        }
        if let owner = knownJob?.ownerRef, !owner.isEmpty {
            return { app.router.push(.jobLog(ownerRef: owner, jobId: id)) }
        }
        guard let link = SessionEntityLink(id), case .job = link else { return nil }
        return { Task { await app.router.open(link, from: scope) } }
    }
}

/// The one other place a notification's row goes, as a button at the end of
/// its title line.
private struct NotificationAction {
    let symbol: String
    /// Where the button goes, for VoiceOver.
    let label: Text
    let hint: Text?
    let identifier: String
    let perform: () -> Void
}

extension VerticalAlignment {
    /// The bottom of the words in a notification's title target. Where
    /// nothing inside says, the bottom of the whole target.
    private enum NotificationWordsBottom: AlignmentID {
        static func defaultValue(in dimensions: ViewDimensions) -> CGFloat { dimensions[.bottom] }
    }

    fileprivate static let notificationWordsBottom = VerticalAlignment(NotificationWordsBottom.self)
}

/// A notification as a row at the transcript's margin. Its title line (the
/// kind's symbol, who or what reported, how it went) is the target that
/// opens what is behind it, and `summary` reads as part of that target.
/// `detail` goes under it. A `trailing` button at the end of the title line
/// goes to the one other place the row can go.
private struct NotificationRow<Summary: View, Detail: View>: View {
    let words: NotificationWords
    let action: (() -> Void)?
    let hint: Text
    let identifier: String
    var trailing: NotificationAction?
    /// Whether the start of the detail has gestures of its own (links,
    /// selection). Such a detail starts under the targets; any other lies
    /// over their lower part, and what lies there must let a touch through
    /// to them (`allowsHitTesting(false)`).
    var detailTakesTouches = false
    @ViewBuilder let summary: Summary
    @ViewBuilder let detail: Detail
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // The title line sits at the top of its target, and the trailing
        // button's symbol at the top of its own, so the two read as one line
        // however many lines the target holds. Each target reaches down,
        // never up into the row above. A detail that takes no touches starts
        // under the target's words rather than under the target, so a
        // 44-point target opens no gap under a one-line title.
        ZStack(alignment: Alignment(horizontal: .leading, vertical: .notificationWordsBottom)) {
            HStack(alignment: .top, spacing: 4) {
                primary
                if let trailing {
                    Button(action: trailing.perform) {
                        Image(systemName: trailing.symbol)
                            .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget, alignment: .top)
                            .contentShape(Rectangle())
                    }
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityLabel(trailing.label)
                    .accessibilityHint(trailing.hint ?? Text(""))
                    .accessibilityIdentifier(trailing.identifier)
                }
            }
            .alignmentGuide(.notificationWordsBottom) { [detailTakesTouches] in
                detailTakesTouches ? $0[.bottom] : $0[.notificationWordsBottom]
            }
            VStack(alignment: .leading, spacing: 2) { detail }
                .alignmentGuide(.notificationWordsBottom) { $0[.top] - 2 }
        }
        .multilineTextAlignment(.leading)
    }

    @ViewBuilder private var primary: some View {
        let lines = VStack(alignment: .leading, spacing: 2) {
            titleLine
            summary
        }
        .alignmentGuide(.notificationWordsBottom) { $0[.bottom] }
        if let action {
            Button(action: action) {
                lines.frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .topLeading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(CardButtonStyle())
            .accessibilityHint(hint)
            .accessibilityIdentifier(identifier)
        } else {
            lines.frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier(identifier)
        }
    }

    /// One line when it fits; else the outcome under the title.
    private var titleLine: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                title
                outcome
            }
            VStack(alignment: .leading, spacing: 2) {
                title
                outcome
            }
        }
    }

    // The whole title line is one size, the outcome's: a label on an event,
    // quieter than the agent's own replies around it.
    private var title: some View {
        HStack(alignment: .firstTextBaseline, spacing: 7) {
            Image(systemName: words.symbol)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
            Text(verbatim: words.title)
                .fontWeight(.semibold)
                .textStyle(.supporting)
                .foregroundStyle(action == nil ? Theme.ink : Theme.accentInk)
                // At the largest sizes two lines hold only a word or two.
                .lineLimit(dynamicTypeSize.isAccessibilitySize ? nil : 2)
        }
    }

    private var outcome: some View {
        HStack(alignment: .center, spacing: 6) {
            if let signal = words.signal { StatusMark(signal) }
            words.outcome
                .textStyle(.supporting)
                .foregroundStyle(words.signal?.ink ?? Theme.inkSecondary)
        }
    }
}

/// The finding stays beside its parent reply. The agent and the original report
/// are separate destinations so reading the evidence preserves the parent's position.
private struct RoutineAgentReport: View {
    let words: NotificationWords
    let finding: String
    let openAgent: () -> Void
    @State private var expanded = false
    @State private var content = MarkdownContent()

    var body: some View {
        NotificationRow(
            words: words, action: openAgent, hint: Text("Opens the agent transcript"),
            identifier: "transcript.agentReport",
            trailing: NotificationAction(
                symbol: expanded ? "text.justify.left" : "doc.text",
                label: expanded ? Text("Collapse report") : Text("Read full report"), hint: nil,
                identifier: "transcript.reportDetail", perform: { expanded.toggle() }),
            detailTakesTouches: true
        ) {
            if !expanded {
                Text(verbatim: String(MarkdownLinks.inline(String(finding.prefix(512))).characters))
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary).lineLimit(1)
            }
        } detail: {
            if expanded {
                MarkdownView(content, compactHeadings: true)
                    .environment(\.wrapsToolContent, true)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("transcript.reportText")
                    .task(id: finding) { await content.update(finding, isStreaming: false).value }
            }
        }
    }
}

/// What a report said, within the lines its row gives it: its words, each
/// concern in the attention ink, and its output.
private struct ReportDetail: View {
    let words: NotificationWords
    let proseLines: Int
    let excerptLines: Int
    /// Whether the words are an agent's Markdown, whose links open and whose
    /// text can be selected.
    let isAgentProse: Bool
    /// Whether the row's title opens a place that holds the rest. A row that
    /// opens nothing (the reminder about quiet jobs) shows all it says.
    let opensMore: Bool

    var body: some View {
        if let body = words.body {
            Group {
                if isAgentProse { SessionMarkdownText(body, style: .supporting) }
                else { Text(verbatim: body).textStyle(.supporting) }
            }
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(opensMore ? proseLines : nil)
            // Anything else leaves a touch to the targets it lies over.
            .allowsHitTesting(isAgentProse)
        }
        ForEach(words.concerns, id: \.self) { concern in
            SessionMarkdownText(concern, style: .supporting)
                .foregroundStyle(Signal.needsYou.ink)
                .lineLimit(2)
                .allowsHitTesting(isAgentProse)
        }
        // An agent's output is the envelope its words came from, so it shows
        // only when there are no words.
        if let excerpt = words.excerpt, !isAgentProse || words.body == nil {
            Text(verbatim: excerpt)
                .textStyle(.code)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(opensMore ? excerptLines : nil)
                .allowsHitTesting(false)
        }
    }
}

/// What an output match caught: the matched output, set where it matched,
/// and what the watch says about it. The job's log has the rest.
struct WatchMatchDetails: View {
    let match: NotificationWords.WatchMatch

    var body: some View {
        let matched = match.text.map { String(ANSI.attributedString($0).characters) }
        let excerpt = match.excerpt.map { String(ANSI.attributedString($0).characters) }
        if let matched, !matched.isEmpty {
            if let excerpt, let range = excerpt.range(of: matched) {
                outputText(Text(Self.highlightedOutput(excerpt, match: range)))
            } else {
                outputText(Text(verbatim: matched).bold())
            }
        } else {
            Text("Matched text unavailable")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .allowsHitTesting(false)
                .accessibilityIdentifier("transcript.watch.matchUnavailable")
            if let excerpt, !excerpt.isEmpty { excerptText(excerpt) }
        }
        if let message = match.message {
            SessionMarkdownText(message, style: .supporting)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(1)
                .accessibilityIdentifier("transcript.watch.message")
        } else if let note = match.note {
            Text(verbatim: note)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(1)
                .accessibilityIdentifier("transcript.watch.note")
        }
    }

    /// How much of the matched line before the match leads into it.
    static let leadIn = 24

    /// The matched text with a little of its own line before it, so the
    /// match starts on the first of the lines shown however long that line
    /// runs before it.
    static func highlightedOutput(_ excerpt: String, match: Range<String.Index>) -> AttributedString {
        let left = excerpt[..<match.lowerBound]
        let right = excerpt[match.upperBound...]
        let line = left.split(separator: "\n", omittingEmptySubsequences: false).last ?? ""
        let before = line.suffix(leadIn)
        let after = right.prefix(320)
        var output = AttributedString((before.count < left.count ? "…" : "") + before)
        var emphasis = AttributedString(String(excerpt[match]))
        emphasis.inlinePresentationIntent = .stronglyEmphasized
        output.append(emphasis)
        output.append(AttributedString(String(after) + (after.endIndex < right.endIndex ? "…" : "")))
        return output
    }

    private func excerptText(_ excerpt: String) -> some View {
        outputText(Text(verbatim: excerpt), identifier: "transcript.watch.outputExcerpt")
    }

    private func outputText(_ text: Text, identifier: String = "transcript.watch.matchedOutput") -> some View {
        text.textStyle(.code)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(2)
            .frame(maxWidth: .infinity, alignment: .leading)
            // It lies over the title line's target, which a touch here
            // reaches; the job's log is where to select output.
            .allowsHitTesting(false)
            .accessibilityIdentifier(identifier)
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
