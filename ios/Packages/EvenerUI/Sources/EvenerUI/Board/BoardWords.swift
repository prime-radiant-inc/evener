import EvenerCore
import EvenerDesign
import SwiftUI

// The Board's words. The stores say what is so, as kinds, counts, instants
// and spans; this file says it, the same way wherever it shows. Each has a
// short form for the eye and a spoken one for VoiceOver, which reads "4m" as
// four metres.

enum BoardWords {
    /// A span of time at a glance: "40s", "4m", "2h". Spoken: "4 minutes".
    static func span(_ span: Duration, spoken: Bool = false) -> String {
        span.formatted(
            .units(allowed: [.hours, .minutes, .seconds], width: spoken ? .wide : .narrow, maximumUnitCount: 1))
    }

    /// How long ago `date` was, as of `now`: "now", "12m", "3h", "2d", then
    /// the day itself. Spoken: "12 minutes ago".
    static func age(of date: Date, now: Date, spoken: Bool = false) -> Text {
        let elapsed = max(0, now.timeIntervalSince(date))
        if elapsed < 60 {
            return spoken
                ? Text("just now", comment: "Spoken age of something under a minute old.")
                : Text("now", comment: "Age of something under a minute old, as short as it can be said.")
        }
        if elapsed < 7 * 24 * 3600 {
            let span = Duration.seconds(elapsed).formatted(
                .units(allowed: [.days, .hours, .minutes], width: spoken ? .wide : .narrow, maximumUnitCount: 1))
            return spoken
                ? Text("\(span) ago", comment: "Spoken age. The placeholder is a span such as 12 minutes.")
                : Text(verbatim: span)
        }
        return Text(date, format: spoken ? .dateTime.day().month(.wide) : .dateTime.day().month(.abbreviated))
    }

    /// The facts a row shows on one line, a dot between each; nil when there
    /// are none.
    static func joined(_ facts: [Text?]) -> Text? {
        let present = facts.compactMap(\.self)
        guard let first = present.first else { return nil }
        return present.dropFirst().reduce(first) { line, fact in
            Text("\(line) · \(fact)", comment: "Two facts on one line of a Board row, such as its project and its age.")
        }
    }

    /// The instant a usage limit lifts: the time, with the weekday when it is
    /// not today.
    static func instant(_ date: Date) -> String {
        Calendar.current.isDateInToday(date)
            ? date.formatted(.dateTime.hour().minute())
            : date.formatted(.dateTime.weekday(.abbreviated).hour().minute())
    }
}

extension BoardReason {
    /// What a working session is doing, in one line; nil when there is no
    /// more to say than that it is working, which its mark already says.
    func words(spoken: Bool = false) -> Text? {
        switch self {
        case .quotaWait(let resumesAt):
            // The wait holds until the session's daemon clears it, so it can
            // outlast the instant. The eye's line is cut at its end, so it
            // leads with the time.
            spoken
                ? Text(
                    "Waiting on a usage limit that lifts at \(BoardWords.instant(resumesAt))",
                    comment: "Spoken state of a working session. The placeholder is a time, with a weekday when it is not today.")
                : Text(
                    "Resumes at \(BoardWords.instant(resumesAt)) · usage limit",
                    comment: "A working session's state line: it waits on a usage limit. The placeholder is the time the limit lifts, with a weekday when it is not today.")
        case .runningSubagents(let count):
            count == 1
                ? Text("1 agent running", comment: "A working session's state line: one of its agents is running.")
                : Text("\(count) agents running", comment: "A working session's state line. The placeholder is how many of its agents are running.")
        case .stuck(let silence):
            spoken
                ? Text(
                    "No updates for \(BoardWords.span(silence, spoken: true)). It may be stuck.",
                    comment: "Spoken state of a working session after a long silence. The placeholder is a span such as 12 minutes.")
                : Text(
                    "May be stuck · no updates for \(BoardWords.span(silence))",
                    comment: "A working session's state line after a long silence. The placeholder is a span such as 12m.")
        case .quiet(let silence):
            Text(
                "Quiet for \(BoardWords.span(silence, spoken: spoken))",
                comment: "A working session's state line. The placeholder is a span such as 40s.")
        case .intent(let intent), .jobIntent(let intent):
            Text(verbatim: intent)
        case .jobCommand(let command):
            Text(
                "Running \(Text(verbatim: command).font(.system(.subheadline, design: .monospaced)))",
                comment: "A working session's state line. The placeholder is the shell command a job runs.")
        case .armedWatches(let count):
            count == 1
                ? Text("1 watch armed", comment: "A waiting session's state line: one armed watch stands ready to wake it.")
                : Text("\(count) watches armed", comment: "A waiting session's state line. The placeholder is how many armed watches stand ready to wake it.")
        case .working, .attention:
            nil
        }
    }

    /// A session quiet for so long that someone should look.
    var asksForALook: Bool {
        if case .stuck = self { true } else { false }
    }
}

extension BoardRow {
    /// The session's name, or what stands in for one it does not have yet.
    var titleText: Text {
        title.isEmpty ? Text(StateWords.untitled) : Text(verbatim: title)
    }

    /// When the session last finished a turn, else when it last changed.
    var settledAt: Date? { turnEndedAt ?? updatedAt }

    /// The line under the title, for a row in any state: what a working
    /// session is doing, why a session needs the person, or the opening of
    /// an idle session's last message. Nil when there is nothing to say.
    func secondLine(spoken: Bool = false) -> Text? {
        if summary.offline { return Text("Host offline") }
        switch state {
        case .working:
            return reason?.words(spoken: spoken)
        case .question, .awaitingAnswer:
            return state.word?.fontWeight(.semibold).foregroundStyle(Signal.needsYou.ink)
        case .failed, .approval, .warning, .restartNeeded:
            guard let word = state.word, let signal = state.signal else { return needsYouReason }
            return Text(
                "\(word.fontWeight(.semibold).foregroundStyle(signal.ink))  \(needsYouReason)",
                comment: "A row's second line for a session that needs the person: its state word, then why. Keep the order the sentence reads in.")
        case .waiting:
            return reason?.words(spoken: spoken) ?? state.word
        case .idle, .shutDown:
            return lastMessageText
        }
    }

    /// The line under a Needs-you row's title: the state word in its
    /// signal's ink, then the project, then the age when the line carries it.
    /// The question's words and what an approval is for stay off it: they are
    /// read where they are answered.
    func needsYouLine(age: Text?) -> Text? {
        let marked = state.word.map { $0.fontWeight(.semibold).foregroundStyle(state.signal?.ink ?? Theme.inkSecondary) }
        return BoardWords.joined([marked, project.isEmpty ? nil : Text(verbatim: project), age])
    }

    /// A Needs-you row for VoiceOver: the name, the state, the project, and
    /// how long it has waited. Like the row, it leaves out what is asked.
    func needsYouSpokenLabel(now: Date) -> Text {
        var parts: [Text] = [titleText]
        if summary.manager { parts.append(Text("Manager")) }
        if let word = state.word { parts.append(word) }
        if !project.isEmpty { parts.append(Text(verbatim: project)) }
        if let updatedAt { parts.append(BoardWords.age(of: updatedAt, now: now, spoken: true)) }
        return Self.spokenSentence(parts)
    }

    /// The opening of the agent's last message, as a preview's few lines
    /// show it; nil when it has no words.
    var lastMessageText: Text? { lastMessageWords.map { Text($0) } }

    /// The message is Markdown, so its inline marks (code, emphasis, links)
    /// are set rather than shown as backticks and asterisks; text that does
    /// not parse shows as written.
    var lastMessageWords: AttributedString? {
        guard let lastMessage else { return nil }
        let source = lastMessage.split(whereSeparator: \.isNewline).filter(Self.hasWords).joined(separator: "\n")
        guard !source.isEmpty else { return nil }
        let options = AttributedString.MarkdownParsingOptions(interpretedSyntax: .inlineOnlyPreservingWhitespace)
        guard var words = try? AttributedString(markdown: source, options: options) else { return AttributedString(source) }
        // A tap on the row opens the session, never a link inside it.
        words.link = nil
        return words
    }

    /// Whether a line is worth one of a preview's few lines: a blank one and
    /// a code fence are not.
    private static func hasWords(_ line: Substring) -> Bool {
        let line = line.drop { $0.isWhitespace }
        if line.hasPrefix("~~~") { return false }
        // Backticks that close again on the same line are inline code.
        if line.hasPrefix("```") { return line.drop { $0 == "`" }.contains("`") }
        return !line.isEmpty
    }

    /// The whole row for VoiceOver, as one sentence-like label: the name,
    /// then its state, then what the eye reads beside it.
    func spokenLabel(now: Date, includeProject: Bool) -> Text {
        var parts: [Text] = [titleText]
        if summary.manager { parts.append(Text("Manager")) }
        switch state {
        case .working:
            parts.append(Text("Working", comment: "Spoken state of a session whose agent is working."))
            if let line = reason?.words(spoken: true) { parts.append(line) }
        case .question, .awaitingAnswer:
            if let word = state.word { parts.append(word) }
        case .failed, .approval, .warning, .restartNeeded:
            if let word = state.word { parts.append(word) }
            parts.append(needsYouReason)
        case .waiting:
            if let word = state.word { parts.append(word) }
            if let line = reason?.words(spoken: true) { parts.append(line) }
            // A row that shows the working pulse shows no age.
            if signal != .working, let settledAt { parts.append(BoardWords.age(of: settledAt, now: now, spoken: true)) }
        case .idle, .shutDown:
            if unseen { parts.append(Text("Unread", comment: "Spoken mark of a session with a reply the person has not seen.")) }
            if summary.offline { parts.append(Text("Host offline")) }
            if let lastMessageText { parts.append(lastMessageText) }
            if let settledAt { parts.append(BoardWords.age(of: settledAt, now: now, spoken: true)) }
        }
        if includeProject, !project.isEmpty { parts.append(Text(verbatim: project)) }
        return Self.spokenSentence(parts)
    }

    /// Parts read one after another, a comma between each.
    private static func spokenSentence(_ parts: [Text]) -> Text {
        parts.dropFirst().reduce(parts[0]) { sentence, part in Text("\(sentence), \(part)") }
    }
}
