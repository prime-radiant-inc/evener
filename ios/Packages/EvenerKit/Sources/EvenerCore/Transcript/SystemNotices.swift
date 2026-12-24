import AppWireTypes
import Foundation

// System events, warnings, approval decisions, quiet yields, memory refreshes
// and daemon steering as facts. Ported from warnings.ts, warningText.ts,
// quietYield.ts, approvalDecision.ts, memoryContext.ts, steeringLabels.ts and
// systemEventCopy.ts. The reference clients turn these into words here; this
// port stops at the facts and leaves the words to the views.
//
// The raw payload keys and warning codes below are untyped JSON the hub
// forwards from the daemon (AppWireTypes models raw as JSONValue), so they
// are carried over verbatim from the reference client.

// MARK: - Warnings

/// The warning codes that mark a notice as informational: detail for the full
/// view, never an alarm (warnings.ts INFORMATIONAL_WARNING_CODES, bound there
/// to agent/events/payloads.go).
let informationalWarningCodes: Set<String> = [
    "context_budget",
    "plugin_compatibility",
    "delegate_attention_restore",
    "delegate_attention_drive_refused",
    "mcp_reconnected",
    "context_window_assumed",
]

/// Whether a warning is informational rather than actionable. A warning
/// reaches a client as a `warning` item (its code on `item.warning`) or as the
/// daemon's overlay notice, a systemMessage with eventKind "warning" and its
/// code on raw.warning.code. A warning with no code, or another code, stays
/// actionable.
public func isInformationalWarning(_ item: ItemModel) -> Bool {
    if item.type == "warning" {
        guard let code = item.warning?.code else { return false }
        return informationalWarningCodes.contains(code)
    }
    guard item.type == "systemMessage", item.eventKind == .warning,
        let code = item.raw?["warning"]?["code"]?.stringValue
    else { return false }
    return informationalWarningCodes.contains(code)
}

/// A warning's message, title and hint, each only when it is non-blank. The
/// message is the warning's text, else its hint, else its title; a title or
/// hint equal to the message is left out so nothing repeats.
public struct WarningFacts: Hashable, Sendable {
    public var message: String
    public var title: String?
    public var hint: String?

    /// Nil when there is nothing to show.
    public init?(text: String?, title: String?, hint: String?) {
        guard let message = [text, hint, title].lazy.compactMap({ $0?.nonBlank }).first else { return nil }
        self.message = message
        self.title = title.flatMap(\.nonBlank).flatMap { $0 == message ? nil : $0 }
        self.hint = hint.flatMap(\.nonBlank).flatMap { $0 == message ? nil : $0 }
    }

    /// Whether the warning has more to show than its line: a title, whose
    /// line folds the message under it, or a hint.
    public var opens: Bool { title != nil || hint != nil }
}

extension UnplacedWarning {
    /// What the warning says, read as every warning is read; nil when it
    /// says nothing.
    public var facts: WarningFacts? { WarningFacts(text: text, title: warning.title, hint: warning.hint) }
}

/// A daemon warning notice (a systemMessage with eventKind "warning") that is
/// not informational, with its words from its text and raw.warning's title
/// and hint. Nil for anything else.
public func attentionWarningFacts(_ item: ItemModel) -> WarningFacts? {
    guard item.type == "systemMessage", item.eventKind == .warning, !isInformationalWarning(item) else { return nil }
    let fields = item.raw?["warning"]
    return WarningFacts(text: item.text, title: fields?["title"]?.stringValue, hint: fields?["hint"]?.stringValue)
}

// MARK: - Approval decisions

/// A person's Allow or Deny on a sandbox escalation, as the
/// approval_decision system item's raw.approvalDecision records it.
public struct ApprovalDecision: Hashable, Sendable {
    public var escalationId: String
    public var approved: Bool
    /// The tool the sandbox denied, e.g. "write_file".
    public var tool: String
    /// The approval card's kind, e.g. "file_tool".
    public var kind: String
    public var deniedPath: String

    /// Nil for any other item, and for one whose raw lacks the decision.
    public init?(_ item: ItemModel) {
        guard item.eventKind == .approvalDecision, let decision = item.raw?["approvalDecision"],
            decision.objectMembers != nil,
            let approved = decision["approved"]?.boolValue,
            let tool = decision["tool"]?.stringValue,
            let deniedPath = decision["deniedPath"]?.stringValue
        else { return nil }
        self.escalationId = decision["escalationId"]?.stringValue ?? ""
        self.approved = approved
        self.tool = tool
        self.kind = decision["kind"]?.stringValue ?? ""
        self.deniedPath = deniedPath
    }
}

// MARK: - Memory refreshes

/// An automatic memory refresh's decoded index observation
/// (raw.memoryContext). Absent when the payload does not validate; the row
/// then shows the item's complete recorded text.
public struct MemoryContextObservation: Hashable, Sendable {
    public enum Scope: String, Hashable, Sendable { case personal, project }
    public enum State: String, Hashable, Sendable { case current, missing, revoked, unavailable }

    public var scope: Scope
    public var state: State
    public var truncated: Bool
    public var content: String

    /// Every field must be present and well typed; unknown extra fields are
    /// ignored.
    public init?(raw: JSONValue?) {
        guard let observation = raw?["memoryContext"], observation.objectMembers != nil,
            let scope = observation["scope"]?.stringValue.flatMap(Scope.init(rawValue:)),
            let state = observation["state"]?.stringValue.flatMap(State.init(rawValue:)),
            let truncated = observation["truncated"]?.boolValue,
            let content = observation["content"]?.stringValue
        else { return nil }
        self.scope = scope
        self.state = state
        self.truncated = truncated
        self.content = content
    }
}

// MARK: - Steering

/// Whether a steer's wire source is the session's parent agent.
public func isParentSteer(_ source: String?) -> Bool {
    source == "parent"
}

/// The steering kinds a transcript leaves out: the current task and the task
/// list, which the tasks surfaces show.
public func isSuppressedSteeringKind(_ kind: String?) -> Bool {
    kind == SteeringKind.currentTask.rawValue || kind == SteeringKind.taskList.rawValue
}

/// A daemon steer's kind when this build labels it: a known kind, less the
/// suppressed ones and "notification", which shows as its cards. Nil for an
/// unknown kind (a daemon newer than this client) or none.
public func labelledSteeringKind(_ kind: String?) -> SteeringKind? {
    guard let kind else { return nil }
    let value = SteeringKind(rawValue: kind)
    guard SteeringKind.allKnown.contains(value), value != .notification, !isSuppressedSteeringKind(kind) else {
        return nil
    }
    return value
}

/// The text of a steer without the <SYSTEM-REMINDER> wrapper the daemon may
/// put around it.
public func strippingSystemReminder(_ text: String) -> String {
    var result = text
    if let open = systemReminderOpen.firstMatch(in: result), let range = Range(open.range, in: result) {
        result.removeSubrange(range)
    }
    if let close = systemReminderClose.firstMatch(in: result), let range = Range(close.range, in: result) {
        result.removeSubrange(range)
    }
    return result.trimmed
}

private let systemReminderOpen = transcriptPattern(#"^\s*<SYSTEM-REMINDER>\s*"#, options: .caseInsensitive)
private let systemReminderClose = transcriptPattern(#"\s*</SYSTEM-REMINDER>\s*$"#, options: .caseInsensitive)

/// The daemon's shared-notes steer opens with this prefix (last-resort
/// provenance; agent/session_notes_selfecho.go's humanNoteSteerPrefix); a
/// multi-line note's continuation lines carry a two-space indent.
let noteSteerPrefix = "human updated their whiteboard: "
/// What the shared-notes steer says for an emptied note.
let noteSteerCleared = "(whiteboard cleared)"

/// The person's note a human-note steer carries: its prefix and continuation
/// indent removed, and "" for a cleared note.
public func noteFromSteer(_ text: String) -> String {
    let stripped =
        text.hasPrefix(noteSteerPrefix)
        ? String(text.dropFirst(noteSteerPrefix.count)).replacingOccurrences(of: "\n  ", with: "\n")
        : text
    return stripped == noteSteerCleared ? "" : stripped
}

// MARK: - System events

/// What a system item is, with the facts its row shows. Ported from
/// systemEventWords: the reference composes words here; this stops at facts.
public enum SystemEvent: Hashable, Sendable {
    /// A plugin load. `name` is raw.pluginLoaded.name trimmed, nil when the
    /// plugin had none. `text` is the item's own text when the daemon sent no
    /// structure.
    case pluginLoaded(name: String?, text: String?)
    /// A compaction pass with its numbers from raw.compaction. Zero means the
    /// pass did not report that number.
    case contextCompacted(tokensBefore: Double, tokensAfter: Double, turnsBefore: Double, turnsAfter: Double)
    /// A compaction pass the daemon reported only in words; nil when those
    /// words only said the pass ran.
    case contextCompactedText(String?)
    case approvalDecision(ApprovalDecision)
    /// A quiet communicate({}) yield. `label` is the item's own text, nil when
    /// blank. `commentary` is the companion prose demoted onto the item, which
    /// opens as Markdown.
    case quietYield(label: String?, commentary: String?)
    /// A compaction's summary or checkpoint, which folds and opens to its
    /// Markdown text.
    case compactionSummary(markdown: String)
    /// A shared-notes snapshot, which folds and opens to its text.
    case notesContext(text: String)
    /// An automatic memory refresh: its complete recorded text, and the
    /// decoded observation when the raw validates.
    case memoryContext(text: String, observation: MemoryContextObservation?)
    /// A daemon warning a person should see.
    case attentionWarning(WarningFacts)
    /// Every other event: its kind (nil when it has none) and text.
    case other(kind: ThreadItemEventKind?, text: String)

    public init(_ item: ItemModel) {
        if let warning = attentionWarningFacts(item) {
            self = .attentionWarning(warning)
            return
        }
        switch item.eventKind ?? ThreadItemEventKind(rawValue: "") {
        case .memoryContext:
            self = .memoryContext(text: item.text, observation: MemoryContextObservation(raw: item.raw))
        case .pluginLoaded:
            if let plugin = item.raw?["pluginLoaded"], plugin.objectMembers != nil {
                self = .pluginLoaded(name: plugin["name"]?.stringValue?.trimmed.nonBlank, text: nil)
            } else {
                self = .pluginLoaded(name: nil, text: item.text.nonBlank.map(\.trimmed))
            }
        case .contextCompaction:
            if let pass = item.raw?["compaction"], pass.objectMembers != nil {
                // A count past the wire bound reads as none, so every count
                // the words format converts to an Int.
                func count(_ key: String) -> Double {
                    guard let value = pass[key]?.numberValue, (0...Double(maxWireCount)).contains(value) else { return 0 }
                    return value
                }
                self = .contextCompacted(
                    tokensBefore: count("est_tokens_before"),
                    tokensAfter: count("est_tokens_after"),
                    turnsBefore: count("turns_before"),
                    turnsAfter: count("turns_after")
                )
            } else {
                // apptranscript's ContextCompactionAnnouncement text for a pass
                // that carried no numbers says only that the pass ran.
                let text = item.text.trimmed
                self = .contextCompactedText(text.isEmpty || text == "Context compaction ran" ? nil : item.text)
            }
        case .approvalDecision:
            if let decision = ApprovalDecision(item) {
                self = .approvalDecision(decision)
            } else {
                self = .other(kind: item.eventKind, text: item.text)
            }
        case .quietYield:
            let commentary = item.raw?["commentary"]?.stringValue?.trimmed.nonBlank
            self = .quietYield(label: item.text.trimmed.nonBlank, commentary: commentary)
        case .compaction:
            self = .compactionSummary(markdown: item.text)
        case .notesContext:
            self = .notesContext(text: item.text)
        default:
            self = .other(kind: item.eventKind, text: item.text)
        }
    }
}

/// What a failure with no message reads as: apptranscript's
/// FailedTurnFallbackText, the failure item's text and turn.error's message
/// both. Matched, never shown.
let failedTurnFallbackText = "The turn failed."

/// Whether an error systemMessage repeats its turn's error: a reload carries
/// a failed turn's failure twice, as turn.error and as an error item whose
/// text is the failure's message. Another error in the same turn is news of
/// its own.
public func echoesTurnError(_ item: ItemModel, _ error: TurnError?) -> Bool {
    guard let error, item.type == "systemMessage", item.eventKind == .error else { return false }
    let message = error.message.trimmed
    return item.text.trimmed == (message.isEmpty ? failedTurnFallbackText : message)
}

extension Notice {
    /// The text the notice's line opens to in place; nil for a notice whose
    /// line says it all.
    public var foldedText: String? {
        switch origin {
        case .steering:
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !fromParent, notifications == nil else { return nil }
            return trimmed.isEmpty ? nil : trimmed
        case .system:
            switch event {
            case .quietYield(_, let commentary): return commentary
            case .compactionSummary(let markdown): return markdown
            case .notesContext(let text), .memoryContext(let text, _): return text
            case .attentionWarning(let warning): return warning.hint
            case .other(_, let text):
                let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
                // A failed hook's detail is what its command printed, so it
                // is always behind the line, however short.
                if failedHook { return trimmed.isEmpty ? nil : trimmed }
                // Short text is the caption itself; long text is the agent's
                // to read, and opens behind a caption that names it.
                if !trimmed.isEmpty, !trimmed.contains("\n"), trimmed.count <= 140 { return nil }
                return trimmed.isEmpty ? nil : trimmed
            case nil: return hint
            case .pluginLoaded, .contextCompacted, .contextCompactedText, .approvalDecision: return nil
            }
        }
    }

    /// Whether a long notice's own words are its line, folded to their first
    /// words and opening in the line itself. A system prompt, a loaded
    /// prompt and an environment are the agent's to read: a line names them
    /// and their text opens under it, as do a failed hook's output and
    /// every other folded text.
    ///
    /// - Parameter folded: the notice's `foldedText`, which can be a whole
    ///   system prompt, so a caller that draws the notice reads it once.
    public func opensInItsLine(folding folded: String?) -> Bool {
        guard origin == .system, case .other(let kind, _) = event, !failedHook, folded != nil else { return false }
        guard let kind else { return true }
        return ![ThreadItemEventKind.systemPrompt, .promptLoaded, .environment].contains(kind)
    }

    /// A hook that exited nonzero.
    public var failedHook: Bool { eventKind == .hookCompleted && (exitCode ?? 0) != 0 }

    /// Whether the notice reports that something failed: an error event, or
    /// a hook that exited nonzero. It is drawn as a failure. A notice that
    /// needs attention without reporting a failure (a warning, a loop, a
    /// turn limit) is a concern.
    public var reportsFailure: Bool {
        failedHook || (origin == .system && eventKind == .error)
    }

    /// The agent speaking quietly: a quiet yield with words of its own (its
    /// label, and its commentary when it wrote any). It is the agent's voice,
    /// set as a reply is. A quiet yield with no words is a plain row.
    public var isQuietNote: Bool {
        if case .quietYield(let label, _) = event { return label != nil }
        return false
    }

    /// Whether the folded text is a command's own output, to be set as code.
    public var foldedIsLiteral: Bool { failedHook }
}
