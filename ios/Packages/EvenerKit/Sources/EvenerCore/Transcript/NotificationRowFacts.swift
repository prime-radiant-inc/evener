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
    /// The explanation a row carries beside its evidence, such as why a
    /// completed job kept a nonzero exit code.
    public var detail: String?
    /// What a report says may be wrong, which shows under its words in the
    /// attention ink.
    public var concerns: [String]
    /// Whether the row is the system talking about a watch with nowhere to
    /// go, like the reminder about quiet jobs: it folds like any notice,
    /// its words beneath its line.
    public var isNotice: Bool

    /// How much of a matched line before the match leads into it.
    static let matchLeadIn = 24

    /// `watchedJobName` is what the job a watch names runs, when the
    /// session's activity knows; it names the job in place of its id.
    public init(_ notification: SteeringNotification, watchedJobName: String? = nil) {
        let excerpt = plainOutput(notification.excerpt)
        evidence = nil
        detail = nil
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
            detail = notification.prose?.nonBlank?.trimmed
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

    /// The words Find reads in the row: its name, its evidence and its
    /// concerns.
    public var searchText: String {
        var fields = [name]
        switch evidence {
        case .output(let text), .report(let text), .words(let text): fields.append(text)
        case nil: break
        }
        fields.append(detail)
        return (fields.compactMap { $0 } + concerns).joined(separator: "\n")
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
