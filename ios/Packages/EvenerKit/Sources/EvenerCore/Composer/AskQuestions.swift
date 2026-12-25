import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/askShared.ts (parseAskUserQuestions,
// isUserAuthoredSteer), deriveAskQuestions.ts, askAnswers.ts,
// reconcileBatches.ts, and mobile-native/src/questionAnswers.ts
// (composeQuestionAnswers, seedQuestionAnswers).

/// One option an ask_user question offers.
public struct AskOption: Hashable, Sendable {
    public var label: String
    public var detail: String
    public var recommended: Bool

    public init(label: String, detail: String, recommended: Bool = false) {
        self.label = label
        self.detail = detail
        self.recommended = recommended
    }

    init?(wire: JSONValue, recorded: Bool) {
        guard let label = wire["label"]?.stringValue else { return nil }
        // The result's Go encoder omits an empty option description.
        let omitted = recorded && wire["description"] == nil && wire["detail"] == nil
        guard let description = wire["description"]?.stringValue ?? wire["detail"]?.stringValue ?? (omitted ? "" : nil) else { return nil }
        self.init(label: label, detail: description, recommended: wire["recommended"]?.boolValue == true)
    }
}

extension PendingAskCall {
    /// A recorded question without a provider call ID uses its transcript item ID.
    init(item: ItemModel) {
        self.init(turnId: item.turnId, callId: item.callId ?? item.id)
    }
}

/// One individually answerable question within an execution turn's tool call.
public struct AskQuestion: Hashable, Sendable, Identifiable {
    public struct ID: Hashable, Sendable {
        public let call: PendingAskCall
        public let index: Int
    }

    public let key: ID
    public var header: String
    public var question: String
    public var options: [AskOption]
    public var multiSelect: Bool
    public var why: String?
    /// The agent's stated fallback; only a question that carries one offers
    /// "do your stated fallback".
    public var ifUnanswered: String?

    public var id: ID { key }

    public init(
        key: ID,
        header: String,
        question: String,
        options: [AskOption],
        multiSelect: Bool = false,
        why: String? = nil,
        ifUnanswered: String? = nil
    ) {
        self.key = key
        self.header = header
        self.question = question
        self.options = options
        self.multiSelect = multiSelect
        self.why = why
        self.ifUnanswered = ifUnanswered
    }
}

/// How the person resolved one question. No resolution composes the same as
/// a skip.
public enum AskResolution: Hashable, Sendable, Codable {
    case option(labels: [String])
    case free(text: String)
    case decide(leaning: String)
    case fallback
    case skip
}

/// One question's answer in progress.
public struct AskAnswer: Hashable, Sendable, Codable {
    public var resolution: AskResolution?
    public var note: String

    public init(resolution: AskResolution? = nil, note: String = "") {
        self.resolution = resolution
        self.note = note
    }
}

public enum AskQuestions {
    // MARK: The live set

    /// An ask_user call that settled without error. Status alone is no
    /// failure signal: a denied call also reads completed.
    static func isAckedAskUser(_ item: ItemModel) -> Bool {
        item.type == ThreadItemTypeValue.commandExecution && item.toolName == AskUserValue.toolName
            && item.status == AskUserValue.completedStatus && item.error == nil
    }

    /// A steer that is the person speaking: user-sourced, and not a
    /// human-note update.
    static func isUserAuthoredSteer(_ item: ItemModel) -> Bool {
        item.source == AskUserValue.userSource && item.steeringKind != SteeringKind.humanNote.rawValue
    }

    /// A person's reply or an interrupt resolves the pending questions.
    /// Agent-authored instructions share the user message type.
    static func isResolution(_ item: ItemModel) -> Bool {
        if item.type == ThreadItemTypeValue.userMessage { return item.authorship?.author.kind != .agent }
        guard item.type == ThreadItemTypeValue.steering else { return false }
        if item.steeringKind == SteeringKind.interrupted.rawValue { return true }
        return isUserAuthoredSteer(item)
    }

    /// The questions the session waits on: none unless the hub says a
    /// question is pending; otherwise every acked ask_user call after the
    /// last resolution item, flattened in transcript order.
    public static func live(in thread: ThreadModel) -> [AskQuestion] {
        pendingCalls(in: thread).flatMap(questions(of:))
    }

    static func pendingCalls(in thread: ThreadModel) -> [ItemModel] {
        guard thread.askPending else { return [] }
        var calls: [ItemModel] = []
        for turn in thread.turns.reversed() {
            for item in turn.items.reversed() {
                if isResolution(item) { return calls.reversed() }
                if isAckedAskUser(item) { calls.append(item) }
            }
        }
        return calls.reversed()
    }

    static func questions(of item: ItemModel) -> [AskQuestion] {
        let call = PendingAskCall(item: item)
        return (askUserQuestions(in: item) ?? []).enumerated().map { index, parsed in
            AskQuestion(
                key: AskQuestion.ID(call: call, index: index),
                header: parsed.header ?? "Question \(parsed.number)",
                question: parsed.question,
                options: parsed.options,
                multiSelect: parsed.multiSelect,
                why: parsed.why,
                ifUnanswered: parsed.ifUnanswered
            )
        }
    }

    // MARK: The reply

    private static let answersMarker = "[answers]"

    /// The text the composer takes of a refused reply. The marker names a reply,
    /// and a question that has one takes no other: without it the words go out as
    /// an ordinary message.
    static func refusedReplyText(_ text: String) -> String {
        let marker = answersMarker + "\n"
        return text.hasPrefix(marker) ? String(text.dropFirst(marker.count)) : text
    }

    /// The `[answers]` reply, byte for byte as the daemon parses it: one line
    /// per question, numbered across the whole set in posting order, each
    /// with its header and an optional note.
    public static func composeAnswers(_ items: [(header: String?, answer: AskAnswer, ifUnanswered: String?)]) -> String {
        var lines = [answersMarker]
        for (index, item) in items.enumerated() {
            var line = "\(index + 1). [\(answerHeader(item.header, index: index))] → \(resolutionText(item.answer.resolution, ifUnanswered: item.ifUnanswered))"
            if !isBlankAfterJavaScriptTrim(item.answer.note) {
                line += " — note: \(quoteGoString(item.answer.note))"
            }
            lines.append(line)
        }
        return lines.joined(separator: "\n")
    }

    /// A header with `]` or a line break is JSON-encoded so the reply's
    /// framing stays parseable.
    static func answerHeader(_ header: String?, index: Int) -> String {
        let value = header ?? "Question \(index + 1)"
        // Scalars, not Characters: a combining mark joins a "]" into a
        // grapheme that no longer equals "]".
        guard value.unicodeScalars.contains(where: { $0 == "]" || $0 == "\r" || $0 == "\n" }) else { return value }
        return javaScriptStringLiteral(value)
    }

    /// Whether JavaScript's `String.prototype.trim` would leave nothing: the
    /// reference decides a note or a leaning is absent this way, and its set
    /// differs from Foundation's (it removes U+FEFF and keeps U+0085).
    static func isBlankAfterJavaScriptTrim(_ value: String) -> Bool {
        value.unicodeScalars.allSatisfy { scalar in
            switch scalar {
            case "\t", "\n", "\u{0B}", "\u{0C}", "\r", "\u{FEFF}", "\u{2028}", "\u{2029}": true
            default: scalar.properties.generalCategory == .spaceSeparator
            }
        }
    }

    private static func resolutionText(_ resolution: AskResolution?, ifUnanswered: String?) -> String {
        switch resolution {
        case .option(let labels) where !labels.isEmpty:
            labels.map(quoteGoString).joined(separator: ", ")
        case .free(let text):
            "free text: \(quoteGoString(text))"
        case .decide(let leaning):
            isBlankAfterJavaScriptTrim(leaning)
                ? "you decide" : "you decide — leaning: \(quoteGoString(leaning))"
        case .fallback:
            "do your stated fallback (\(quoteGoString(ifUnanswered ?? "")))"
        case .option, .skip, nil:
            "skipped (no answer)"
        }
    }

    /// Go's `%q` for the reply's purposes: backslash, quote, \n, \t and \r
    /// get their own escapes, every other C0 control becomes `\xHH`, and
    /// everything else passes through.
    public static func quoteGoString(_ value: String) -> String {
        var out = "\""
        for unit in value.unicodeScalars {
            switch unit {
            case "\\": out += "\\\\"
            case "\"": out += "\\\""
            case "\n": out += "\\n"
            case "\t": out += "\\t"
            case "\r": out += "\\r"
            case _ where unit.value < 0x20: out += String(format: "\\x%02x", unit.value)
            default: out.unicodeScalars.append(unit)
            }
        }
        return out + "\""
    }

    /// `JSON.stringify` of a string, with U+2028 and U+2029 escaped as well.
    static func javaScriptStringLiteral(_ value: String) -> String {
        var out = "\""
        for unit in value.unicodeScalars {
            switch unit {
            case "\"": out += "\\\""
            case "\\": out += "\\\\"
            case "\n": out += "\\n"
            case "\r": out += "\\r"
            case "\t": out += "\\t"
            case "\u{08}": out += "\\b"
            case "\u{0C}": out += "\\f"
            case "\u{2028}": out += "\\u2028"
            case "\u{2029}": out += "\\u2029"
            case _ where unit.value < 0x20: out += String(format: "\\u%04x", unit.value)
            default: out.unicodeScalars.append(unit)
            }
        }
        return out + "\""
    }

    /// The reply for `questions` with `answers`, or nil when it is not ready:
    /// with several questions every one needs an answer, an option answer
    /// must name offered labels (one, unless multi-select, no repeats), and a
    /// fallback needs a question that states one.
    public static func reply(to questions: [AskQuestion], answers: [AskQuestion.ID: AskAnswer]) -> String? {
        guard !questions.isEmpty else { return nil }
        for question in questions {
            guard let resolution = answers[question.key]?.resolution else {
                if questions.count > 1 { return nil }
                continue
            }
            switch resolution {
            case .option(let labels):
                let offered = Set(question.options.map(\.label))
                if labels.isEmpty || (!question.multiSelect && labels.count != 1) || Set(labels).count != labels.count
                    || labels.contains(where: { !offered.contains($0) })
                {
                    return nil
                }
            case .fallback where question.ifUnanswered?.isEmpty ?? true:
                return nil
            default:
                break
            }
        }
        return composeAnswers(questions.map { question in
            (question.header, answers[question.key] ?? AskAnswer(), question.ifUnanswered)
        })
    }

    /// Starts each question with no answer yet at its recommended options,
    /// so the person edits a default instead of building every answer.
    /// Never overwrites an answer, even a cleared one.
    public static func seeded(_ answers: [AskQuestion.ID: AskAnswer], for questions: [AskQuestion]) -> [AskQuestion.ID: AskAnswer] {
        var seeded = answers
        for question in questions where seeded[question.key] == nil {
            let labels = question.options.filter(\.recommended).map(\.label)
            if !labels.isEmpty { seeded[question.key] = AskAnswer(resolution: .option(labels: labels)) }
        }
        return seeded
    }
}

// MARK: Batches

/// Questions answered and sent together. A sending batch is frozen: never
/// pruned and never joined until its own send settles, so its own echo and a
/// sibling question arriving at the same time cannot be confused.
public struct AskBatch: Hashable, Sendable, Identifiable {
    public var id: String
    public var questions: [AskQuestion]
    public var sending: Bool
}

extension AskBatch {
    /// Folds the live set into the batches (reconcileBatches): open batches
    /// drop questions no longer live, sending ones keep theirs, and any new
    /// question joins the one open batch or, when every batch is sending,
    /// starts a new one.
    static func reconcile(_ batches: [AskBatch], live: [AskQuestion], mintID: () -> String) -> [AskBatch] {
        let liveKeys = Set(live.map(\.key))
        let pruned = batches.compactMap { batch -> AskBatch? in
            guard !batch.sending else { return batch }
            var kept = batch
            kept.questions = batch.questions.filter { liveKeys.contains($0.key) }
            return kept.questions.isEmpty ? nil : kept
        }
        let tracked = Set(pruned.flatMap { $0.questions.map(\.key) })
        let fresh = live.filter { !tracked.contains($0.key) }
        guard !fresh.isEmpty else { return pruned }
        guard let open = pruned.firstIndex(where: { !$0.sending }) else {
            return pruned + [AskBatch(id: mintID(), questions: fresh, sending: false)]
        }
        var result = pruned
        result[open].questions += fresh
        return result
    }
}
