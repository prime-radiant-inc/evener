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
        Group {
            if isRoutineReport, let body = words.body, let action {
                RoutineAgentReport(words: words, finding: body, openAgent: action)
            } else {
                CardBody(words: words, action: action, agentProse: notification.source == .delegate,
                         sourceJob: notification.watchId != nil || words.match != nil ? sourceJob : nil,
                         headerIdentifier: headerIdentifier)
            }
        }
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

/// The finding stays beside its parent reply. The agent and the original report
/// are separate destinations so reading the evidence preserves the parent's position.
private struct RoutineAgentReport: View {
    let words: NotificationWords
    let finding: String
    let openAgent: () -> Void
    @State private var expanded = false
    @State private var content = MarkdownContent()

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 4) {
                Button(action: openAgent) {
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(alignment: .firstTextBaseline, spacing: 6) {
                            Text(verbatim: words.title).textStyle(.rowTitle).foregroundStyle(Theme.accentInk)
                            words.outcome.textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                        }
                        if !expanded {
                            Text(verbatim: String(MarkdownLinks.inline(String(finding.prefix(512))).characters))
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary).lineLimit(1)
                        }
                    }
                    .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(CardButtonStyle())
                .accessibilityHint("Opens the agent transcript")
                .accessibilityIdentifier("transcript.agentReport")
                Button {
                    expanded.toggle()
                } label: {
                    Image(systemName: expanded ? "text.justify.left" : "doc.text")
                        .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                }
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityLabel(expanded ? Text("Collapse report") : Text("Read full report"))
                .accessibilityIdentifier("transcript.reportDetail")
            }
            if expanded {
                MarkdownView(content, compactHeadings: true)
                    .environment(\.wrapsToolContent, true)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("transcript.reportText")
                    .task(id: finding) { await content.update(finding, isStreaming: false).value }
            }
        }
        .multilineTextAlignment(.leading)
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
                Button(action: action) {
                    header.frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                        .contentShape(Rectangle())
                }
                    .buttonStyle(CardButtonStyle())
                    .accessibilityElement(children: .combine)
                    .accessibilityHint(words.match != nil ? Text("Opens watch details") : Text(""))
                    .accessibilityIdentifier(headerIdentifier)
            } else {
                header.accessibilityElement(children: .combine).accessibilityIdentifier(headerIdentifier)
            }
            if let match = words.match {
                WatchMatchDetails(match: match)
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
                    Label {
                        words.match?.subject.map { Text(verbatim: $0) }
                            ?? (words.match != nil ? Text("Source job") : Text("Open source job"))
                    } icon: {
                        Image(systemName: "terminal")
                    }
                    .textStyle(.caption)
                    .frame(minHeight: Metrics.minimumTarget)
                }
                .accessibilityHint(Text("Opens the source job log"))
                .accessibilityIdentifier("transcript.watch.sourceJob")
            } else if let subject = words.match?.subject {
                Text(verbatim: subject).textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            }
        }
        .multilineTextAlignment(.leading)
        .padding(14)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
        .background(Theme.raised, in: shape)
        .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
        .contentShape(shape)
    }

    @ViewBuilder private var header: some View {
        if words.match != nil {
            HStack(alignment: .firstTextBaseline) {
                Text(verbatim: words.title).textStyle(.rowTitle).foregroundStyle(Theme.ink)
                if action != nil {
                    Spacer()
                    Text("View watch").textStyle(.caption).foregroundStyle(Theme.accentInk)
                }
            }
        } else {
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

private struct WatchMatchDetails: View {
    let match: NotificationWords.WatchMatch

    var body: some View {
        let matched = match.text.map { String(ANSI.attributedString($0).characters) }
        let excerpt = match.excerpt.map { String(ANSI.attributedString($0).characters) }
        if let matched, !matched.isEmpty {
            if let excerpt, let range = excerpt.range(of: matched) {
                outputText(Text(highlightedOutput(excerpt, match: range)))
            } else {
                outputText(Text(verbatim: matched).bold())
                if let excerpt, !excerpt.isEmpty { excerptText(excerpt) }
            }
        } else {
            Text("Matched text unavailable")
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityIdentifier("transcript.watch.matchUnavailable")
            if let excerpt, !excerpt.isEmpty { excerptText(excerpt) }
        }
        if let message = match.message {
            SessionMarkdownText(message, style: .supporting)
                .textSelection(.enabled)
                .accessibilityIdentifier("transcript.watch.message")
        }
        if let note = match.note {
            Text(verbatim: note)
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .lineLimit(3)
                .accessibilityIdentifier("transcript.watch.note")
        }
    }

    private func highlightedOutput(_ excerpt: String, match: Range<String.Index>) -> AttributedString {
        let left = excerpt[..<match.lowerBound]
        let right = excerpt[match.upperBound...]
        let before = left.suffix(120).split(separator: "\n", omittingEmptySubsequences: false)
            .suffix(2).joined(separator: "\n")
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
            .foregroundStyle(Theme.ink)
            .lineLimit(6)
            .textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier(identifier)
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
