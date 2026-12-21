import AppWireTypes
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
    private let notification: SteeringNotification

    /// How much of a matched line before the match leads into it.
    static let matchLeadIn = 24
    /// How many UTF-8 bytes of a notification's delivered output Find reads.
    /// This is the hub's largest job-output page (`jobOutputPageMaxBytes`,
    /// 64 KiB), so very large outputs keep Find bounded.
    static let searchOutputLimit = jobOutputPageMaxBytes
    /// Most of Find's budget any displayed field (name, preview, concerns)
    /// may take. This keeps those visible fields searchable without letting
    /// one of them crowd the delivered output out of the same budget.
    static let searchDisplayLimit = searchOutputLimit / 4

    /// `watchedJobName` is what the job a watch names runs, when the
    /// session's activity knows; it names the job in place of its id.
    public init(_ notification: SteeringNotification, watchedJobName: String? = nil) {
        self.notification = notification
        let excerpt = Self.plainExcerpt(of: notification)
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
    /// outputs. Parsing computes and caches this once per notification.
    public var searchText: String {
        Self.searchText(for: notification)
    }

    static func searchText(for notification: SteeringNotification) -> String {
        if let cached = notification.searchableText { return cached }
        return NotificationRowFacts(notification).makeSearchText()
    }

    /// Builds the search text without using the parse-time cache.
    func makeSearchText() -> String {
        var shown: String?
        switch evidence {
        case .output(let text), .report(let text), .words(let text): shown = text
        case nil: break
        }
        let preview = shown.map { previewForSearch($0) }
        let excerpt = Self.plainExcerpt(of: notification)
        return Self.assemble(
            name: name.map { Self.capped($0, toBytes: Self.searchDisplayLimit) },
            preview: preview.map { Self.tailCapped($0, toBytes: Self.searchDisplayLimit) },
            concerns: concerns.isEmpty ? nil : Self.capped(
                concerns.joined(separator: "\n"), toBytes: Self.searchDisplayLimit),
            output: Self.searchableOutput(notification, excerpt: excerpt))
    }

    private func previewForSearch(_ shown: String) -> String {
        guard notification.source == .watch else { return shown }
        return Self.removingWatchNoteSuffix(shown, note: notification.watchNote)
    }

    private static func assemble(name: String?, preview: String?, concerns: String?, output: String?) -> String {
        var fields: [String] = []
        appendDistinct(name, to: &fields)
        appendDistinct(preview, to: &fields)
        appendDistinct(concerns, to: &fields)
        guard let output, !output.isEmpty else { return fields.joined(separator: "\n") }

        let complete = fields.filter { !covered($0, by: output) } + [output]
        let used = complete.reduce(0) { $0 + $1.utf8.count } + max(0, complete.count - 1)
        if used <= searchOutputLimit {
            return complete.joined(separator: "\n")
        }

        var prefix = fields
        func remaining(for prefix: [String]) -> Int {
            let used = prefix.reduce(0) { $0 + $1.utf8.count } + max(0, prefix.count - 1)
            return max(0, searchOutputLimit - used - (prefix.isEmpty ? 0 : 1))
        }
        var full = capped(output, toBytes: remaining(for: prefix))
        while true {
            let kept = prefix.filter { !covered($0, by: full) }
            if kept.count == prefix.count { break }
            prefix = kept
            full = capped(output, toBytes: remaining(for: prefix))
        }
        var parts = prefix
        if !full.isEmpty { parts.append(full) }
        return parts.joined(separator: "\n")
    }

    /// Whether the delivered output Find reads already holds the field. A
    /// matched output line's preview leads with an ellipsis when the match
    /// sits late in a long line.
    private static func covered(_ field: String, by output: String) -> Bool {
        if output.contains(field) { return true }
        return field.hasPrefix("…") && output.contains(String(field.dropFirst()))
    }

    private static func searchableOutput(_ notification: SteeringNotification, excerpt: String?) -> String? {
        var fields: [String?] = []
        switch notification.source {
        case .delegate, .job:
            fields.append(notification.message)
            fields.append(notification.prose)
            if notification.source == .delegate { fields.append(notification.reason?.nonBlank) }
            if !notification.excerptIsStructuredEnvelope { fields.append(excerpt) }
        case .watch:
            fields.append(proseWithoutWatchNote(notification))
            fields.append(excerpt)
        case .watchSend:
            fields.append(watchSendSearchBody(notification))
            fields.append(notification.message)
            fields.append(excerpt)
        case .observerCallback:
            fields.append(notification.message)
            if !notification.excerptIsStructuredEnvelope { fields.append(excerpt) }
        }
        fields.append(notification.error)
        switch notification.watchBody {
        case .outputMatched(let text, _):
            fields.append(text.flatMap(plainOutput))
        case .teardown(let reason), .reason(let reason):
            fields.append(reason.nonBlank)
        case .eventTriggered(let event, _):
            fields.append(event.nonBlank)
        case .progressTick:
            fields.append(notification.reason?.nonBlank)
        case .prose, nil:
            break
        }
        if let reason = notification.structuredResultReason?.nonBlank { fields.append(reason) }
        if let result = structuredResultText(for: notification) { fields.append(result) }
        return joinedUnique(fields, limit: searchOutputLimit)
    }

    /// A default-envelope structured result repeats the report in its message;
    /// Find reads that message once as the report's own lines and keeps the
    /// distinct fields around it.
    private static func structuredResultText(for notification: SteeringNotification) -> String? {
        guard let result = notification.deliveredStructuredResult ?? notification.structuredResult else { return nil }
        if case .object(var members) = result,
            let message = members["message"]?.stringValue,
            let report = notification.message?.trimmed,
            message.trimmed == report
        {
            members.removeValue(forKey: "message")
            guard !members.isEmpty else { return nil }
            return JSONValue.object(members).displayText.nonBlank
        }
        return result.displayText.nonBlank
    }

    private static func joinedUnique(_ fields: [String?], limit: Int) -> String? {
        var unique: [String] = []
        for field in fields.compactMap({ $0 }) where !field.isEmpty {
            let piece = capped(field, toBytes: limit)
            guard !piece.isEmpty else { continue }
            appendDistinct(piece, to: &unique)
        }
        guard !unique.isEmpty else { return nil }
        return capped(unique.joined(separator: "\n"), toBytes: limit)
    }

    private static func appendDistinct(_ text: String?, to values: inout [String]) {
        guard let text, !text.isEmpty else { return }
        if values.contains(where: { $0.contains(text) }) { return }
        values.removeAll { text.contains($0) }
        values.append(text)
    }

    private static func plainExcerpt(of notification: SteeringNotification) -> String? {
        if let cached = notification.plainExcerpt { return cached.nonBlank }
        return plainOutput(notification.excerpt)
    }

    private static func proseWithoutWatchNote(_ notification: SteeringNotification) -> String? {
        guard let prose = notification.prose else { return nil }
        return removingWatchNoteSuffix(prose, note: notification.watchNote).nonBlank
    }

    private static func removingWatchNoteSuffix(_ text: String, note: String?) -> String {
        guard let note, let marker = text.range(of: "\nNote: "),
              String(text[marker.upperBound...]).trimmed == note
        else { return text }
        return String(text[..<marker.lowerBound])
    }

    private static func watchSendSearchBody(_ notification: SteeringNotification) -> String? {
        guard let body = notification.watchSendBody?.nonBlank else { return nil }
        var lines = body.split(separator: "\n", omittingEmptySubsequences: false)
        // The frame's top-level note already names the row.
        removeField(in: &lines, prefix: "note: ", continuation: "  ")
        // A message the row already shows is searched once through the row's
        // preview, not again through its indented frame field.
        if notification.message != nil {
            removeField(in: &lines, prefix: "  message: ", continuation: "    ")
            removeField(in: &lines, prefix: "  text: ", continuation: "    ")
        }
        return lines.joined(separator: "\n").nonBlank
    }

    private static func removeField(in lines: inout [Substring], prefix: String, continuation: String) {
        guard let start = lines.firstIndex(where: { $0.hasPrefix(prefix) }) else { return }
        var end = start + 1
        while end < lines.count, lines[end].hasPrefix(continuation) { end += 1 }
        lines.removeSubrange(start..<end)
    }

    /// `text` cut to at most `limit` UTF-8 bytes without splitting a character.
    private static func capped(_ text: String, toBytes limit: Int) -> String {
        guard limit > 0 else { return "" }
        guard text.utf8.count > limit else { return text }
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

    /// `text`'s end cut to at most `limit` UTF-8 bytes without splitting a
    /// character, for a preview whose tail holds the words that matter.
    private static func tailCapped(_ text: String, toBytes limit: Int) -> String {
        guard limit > 0 else { return "" }
        guard text.utf8.count > limit else { return text }
        var used = 0
        var start = text.endIndex
        while start > text.startIndex {
            let previous = text.index(before: start)
            let bytes = text[previous..<start].utf8.count
            guard used + bytes <= limit else { break }
            used += bytes
            start = previous
        }
        return String(text[start...])
    }
}

/// Output as it reads, its terminal escapes read away; nil when blank.
func plainOutput(_ raw: String) -> String? {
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
