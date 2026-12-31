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

    /// The row's name for a sender this conversation cannot open: its name,
    /// then the hub that sent it when the frame names one. A sender the row
    /// opens is named alone; the opened conversation says where it is.
    public var nameWithSendingHub: String? {
        [name, notification.fromHub].compactMap { $0 }.joined(separator: " · ").nonEmpty
    }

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
        case .session:
            name = notification.name
            evidence = notification.message?.nonBlank.map { .report($0.trimmed) }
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
        return NotificationRowFacts(notification).makeSearchText(
            report: notification.message, payload: notification.structuredResult)
    }

    /// Builds the search text. `report` is the decoded report as delivered and
    /// `payload` an intact JSON envelope or structured result; Find reads their
    /// decoded text, not the wire JSON the parser may have shown or unwrapped
    /// for the row. `details` are other decoded fields the row drops, such as
    /// observer prose or a watch-send frame.
    func makeSearchText(
        report: String? = nil, payload: JSONValue? = nil, details: [String?] = []
    ) -> String {
        var shown: String?
        switch evidence {
        case .output(let text), .report(let text), .words(let text): shown = text
        case nil: break
        }
        var preview = shown
        // A recognized envelope's raw excerpt is transport JSON, not a line
        // to search beside its decoded payload.
        if payload != nil, notification.message?.nonBlank == nil, notification.error?.nonBlank == nil {
            preview = nil
        }
        let excerpt = Self.plainExcerpt(of: notification)
        return Self.assemble(
            name: name.map { Self.capped($0, toBytes: Self.searchDisplayLimit) },
            preview: preview.map { Self.tailCapped($0, toBytes: Self.searchDisplayLimit) },
            concerns: concerns.isEmpty ? nil : Self.capped(
                concerns.joined(separator: "\n"), toBytes: Self.searchDisplayLimit),
            output: Self.searchableOutput(
                notification, excerpt: excerpt, report: report, payload: payload, details: details))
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

    /// The delivered content Find reads: the decoded report and any fields the
    /// row drops, then the intact payload (or plain excerpt), then facts the
    /// row shows. `joinedUnique` removes repeated fields and bounds the total.
    private static func searchableOutput(
        _ notification: SteeringNotification,
        excerpt: String?,
        report: String?,
        payload: JSONValue?,
        details: [String?]
    ) -> String? {
        var fields: [String?] = [report?.nonBlank]
        fields.append(contentsOf: details)
        fields.append(notification.prose)
        if let payload {
            fields.append(decodedSearchText(payload, omittingMessageMatching: report))
        } else {
            fields.append(excerpt)
        }
        fields.append(notification.error.flatMap(plainOutput))
        if notification.source == .delegate { fields.append(notification.reason?.nonBlank) }
        fields.append(notification.structuredResultReason?.nonBlank)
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
        return joinedUnique(fields, limit: searchOutputLimit)
    }

    /// A JSON payload as Find reads it: strings keep their quotes, line breaks
    /// and whitespace, while keys and non-string values stay searchable within
    /// the byte cap. A copy of the decoded report under a `message` key is left
    /// out so the report reads once.
    static func decodedSearchText(
        _ value: JSONValue, omittingMessageMatching report: String?
    ) -> String? {
        switch value {
        case .null: return "null"
        case .bool(let flag): return flag ? "true" : "false"
        case .int(let number): return String(number)
        case .double(let number): return String(number)
        case .string(let text): return text.nonBlank
        case .array(let elements):
            return elements.compactMap { decodedSearchText($0, omittingMessageMatching: report) }
                .joined(separator: "\n").nonBlank
        case .object(let members):
            var lines: [String] = []
            for (key, member) in members.sorted(by: { $0.key < $1.key }) {
                if key == "message", let report, member.stringValue?.trimmed == report.trimmed { continue }
                lines.append(key)
                if let text = decodedSearchText(member, omittingMessageMatching: report) {
                    lines.append(text)
                }
            }
            return lines.joined(separator: "\n").nonBlank
        }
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
