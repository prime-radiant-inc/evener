import EvenerMarkdown
import Foundation

/// What a notification's row shows, as facts: what names it and the little
/// evidence under its line. The views choose the words around them.
public struct NotificationRowFacts: Equatable, Sendable {
    /// The evidence under a row's line.
    public enum Evidence: Equatable, Sendable {
        /// One line of output, set in mono.
        case output(String)
        /// An agent's own words.
        case report(String)
        /// What the system said about a watch or its jobs, which no other
        /// place holds.
        case words(String)
    }

    /// What the row is about: a watch's own note, a job's purpose, an agent's
    /// name. Nil when nothing names it.
    public var name: String?
    public var evidence: Evidence?
    /// What a report says may be wrong, which shows under its words in the
    /// attention ink.
    public var concerns: [String]
    /// Whether the row is the system talking about a watch with nowhere to
    /// go, like the reminder about quiet jobs: it folds like any notice,
    /// its words beneath its line.
    public var isNotice: Bool
    /// The delivered output Find searches beyond the line the row shows.
    private let fullOutput: String?

    /// How much of a matched line before the match leads into it.
    static let matchLeadIn = 24
    /// How many UTF-8 bytes of a notification's delivered output Find reads.
    /// This is the hub's largest job-output page (`jobOutputPageMaxBytes`,
    /// 64 KiB), so very large outputs keep Find bounded.
    static let searchOutputLimit = jobOutputPageMaxBytes

    /// `watchedJobName` is what the job a watch names runs, when the
    /// session's activity knows; it names the job in place of its id.
    public init(_ notification: SteeringNotification, watchedJobName: String? = nil) {
        let excerpt = plainOutput(notification.excerpt)
        fullOutput = Self.searchableOutput(notification, excerpt: excerpt)
        evidence = nil
        concerns = notification.concerns
        isNotice = false
        switch notification.source {
        case .delegate:
            name = notification.name ?? notification.description
            if case .delegateQuiet = notification.headline {
                // The line already says how long it has been quiet.
                break
            }
            // An agent's output is the envelope its words came from, so it
            // shows only when there are no words.
            if let words = (notification.message ?? notification.error)?.nonBlank {
                evidence = .report(words.trimmed)
            } else if let line = excerpt.flatMap(lastLine) {
                evidence = .output(line)
            }
        case .job:
            name = notification.description ?? notification.intent ?? notification.jobId
            // A delegate's job frame carries its words; a shell job's, its output.
            evidence = notification.message?.nonBlank.map { .report($0.trimmed) }
                ?? excerpt.flatMap(lastLine).map(Evidence.output)
        case .watch, .watchSend, .observerCallback:
            var watchedJob: String?
            if let job = notification.jobId, job != "self" {
                watchedJob = watchedJobName ?? notification.intent ?? notification.description ?? job
            }
            // The note says why the agent is watching, which is what makes
            // the row make sense; the job names it only when there is none.
            name = notification.watchNote ?? watchedJob
            evidence = Self.watchEvidence(notification, excerpt: excerpt)
            if case .words = evidence, notification.watchId == nil, watchedJob == nil { isNotice = true }
        }
    }

    /// What a watch delivered, else what the system said about it, else the
    /// output that fired it.
    private static func watchEvidence(_ notification: SteeringNotification, excerpt: String?) -> Evidence? {
        // A delivery carries the words the agent or the watch sent.
        if let message = notification.message?.nonBlank { return .report(message.trimmed) }
        switch notification.watchBody {
        case .outputMatched(let text, _):
            return matchedLine(text.flatMap(plainOutput), in: excerpt).map(Evidence.output)
        case .teardown(let reason), .reason(let reason):
            return reason.nonBlank.map { .words($0.trimmed) }
        case .prose:
            if let words = (notification.error ?? notification.prose)?.nonBlank { return .words(words.trimmed) }
        case nil:
            // A job's completion delivered to a watch: its output, else what
            // the frame says.
            if let line = excerpt.flatMap(lastLine) { return .output(line) }
            if let words = (notification.error ?? notification.prose)?.nonBlank { return .words(words.trimmed) }
        case .eventTriggered, .progressTick:
            break
        }
        return excerpt.flatMap(lastLine).map(Evidence.output)
    }

    /// The words Find reads in the row: its name, its evidence, its concerns
    /// and the notification's whole delivered output, capped for very large
    /// outputs.
    public var searchText: String {
        var fields = [name]
        var shown: String?
        switch evidence {
        case .output(let text), .report(let text), .words(let text): shown = text
        case nil: break
        }
        // The row's own line stays searchable even when its output is cut.
        if let shown, !outputCovers(shown) { fields.append(shown) }
        fields.append(fullOutput)
        fields += concerns
        let joined = fields.compactMap { $0 }.filter { !$0.isEmpty }.joined(separator: "\n")
        return Self.capped(joined, toBytes: Self.searchOutputLimit)
    }

    /// Whether the delivered output Find reads already contains the line the
    /// row shows. A matched output line's preview leads with an ellipsis when
    /// the match sits late in a long line.
    private func outputCovers(_ shown: String) -> Bool {
        guard let fullOutput else { return false }
        if shown.hasPrefix(fullOutput) || shown.hasPrefix(fullOutput.trimmed) { return true }
        if fullOutput.contains(shown) { return true }
        return shown.hasPrefix("…") && fullOutput.contains(String(shown.dropFirst()))
    }

    private static func searchableOutput(_ notification: SteeringNotification, excerpt: String?) -> String? {
        var fields: [String?] = [notification.message, notification.prose, excerpt, notification.error]
        switch notification.watchBody {
        case .outputMatched(let text, _):
            if let text = text.flatMap(plainOutput), excerpt?.contains(text) != true { fields.append(text) }
        case .teardown(let reason), .reason(let reason):
            fields.append(reason.nonBlank)
        case .prose, .eventTriggered, .progressTick, nil:
            break
        }
        var seen = Set<String>()
        var unique: [String] = []
        for field in fields.compactMap({ $0 }) where !field.isEmpty {
            let piece = capped(field, toBytes: searchOutputLimit)
            guard !piece.isEmpty, seen.insert(piece).inserted else { continue }
            unique.append(piece)
        }
        guard !unique.isEmpty else { return nil }
        return capped(unique.joined(separator: "\n"), toBytes: searchOutputLimit)
    }

    /// `text` cut to at most `limit` UTF-8 bytes without splitting a character.
    private static func capped(_ text: String, toBytes limit: Int) -> String {
        var used = 0
        var end = text.startIndex
        while end < text.endIndex {
            let next = text.index(after: end)
            let bytes = text[end..<next].utf8.count
            guard used + bytes <= limit else { break }
            used += bytes
            end = next
        }
        return end == text.endIndex ? text : String(text[..<end])
    }
}

/// Output as it reads, its terminal escapes read away; nil when blank.
private func plainOutput(_ raw: String) -> String? {
    let text = raw.contains("\u{1b}") ? TerminalOutput(parsing: raw).plainText : raw
    return text.nonBlank
}

private func lastLine(_ text: String) -> String? {
    text.split(whereSeparator: \.isNewline).last { !$0.allSatisfy(\.isWhitespace) }
        .map { $0.trimmingCharacters(in: .whitespaces) }
}

/// The line an output match caught, from a little before the match so the
/// match shows however long the line runs before it.
private func matchedLine(_ matched: String?, in excerpt: String?) -> String? {
    guard let matched else { return excerpt.flatMap(lastLine) }
    let first = matched.split(whereSeparator: \.isNewline).first { !$0.allSatisfy(\.isWhitespace) }.map(String.init)
        ?? matched
    guard let excerpt, let range = excerpt.range(of: first) else { return first.trimmed.nonBlank }
    let lineStart = excerpt[..<range.lowerBound].lastIndex(where: \.isNewline).map { excerpt.index(after: $0) }
        ?? excerpt.startIndex
    let lineEnd = excerpt[range.upperBound...].firstIndex(where: \.isNewline) ?? excerpt.endIndex
    let before = excerpt[lineStart..<range.lowerBound]
    let lead = before.suffix(NotificationRowFacts.matchLeadIn)
    let line = (lead.count < before.count ? "…" : "") + lead + excerpt[range.lowerBound..<lineEnd]
    return line.trimmingCharacters(in: .whitespaces).nonBlank
}
