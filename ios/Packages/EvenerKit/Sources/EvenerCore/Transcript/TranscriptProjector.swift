import AppWireTypes
import Foundation

// Visibility follows appwire-client/typescript/transcriptProjector.ts.

/// One visible item, classified.
public struct ProjectedEntry: Hashable, Sendable {
    public enum Kind: Hashable, Sendable {
        /// An ordinary row of its own kind.
        case item
        /// A tool's stated intent. Its source still opens the call's evidence.
        case intent
        /// A reasoning item as a compact trace row. `live` is true only for
        /// the in-progress turn's active tail thought.
        case thinking(live: Bool)
        /// An attention row: a question or approval call, a warning, a steer,
        /// a failed or interrupted thought, a nonzero hook exit, an error
        /// notice. `redacted` marks a thought whose text must not show.
        case critical(redacted: Bool)
    }

    public var kind: Kind
    public var item: ItemModel
    public var turnId: String
    /// The round display key a streaming reply or thought keeps from its
    /// first streamed frame through the recording of its round
    /// ("round:<roundId>:<type>"), when this entry took it.
    public var displayKey: String?

    public var id: String { item.id }
    /// The key a renderer keys this entry by.
    public var key: String { displayKey ?? item.id }
}

/// One turn's visible entries.
public struct ProjectedTurn: Hashable, Sendable {
    public var turn: TurnModel
    public var entries: [ProjectedEntry]

    public var id: String { turn.id }
}

/// The interaction tools: questions and approvals are attention rows.
/// ask_user is the current one; the rest are compatible clients' names.
let interactionToolNames: Set<String> = [
    "ask_user",
    "approval",
    "permission_request",
    "request_approval",
    "sandbox_approval",
    "sandbox_escalation",
]

/// A named tool call that stands in the transcript as an ordinary action: a
/// question, an approval, a subagent launch and an indistinct call stay out.
func isOrdinaryToolName(_ name: String?) -> Bool {
    guard let name, !name.isEmpty else { return false }
    return !interactionToolNames.contains(name) && !ownRowToolNames.contains(name)
}

private enum Decision {
    case item, intent, thinking, critical, hidden
}

private func isTerminalTurn(_ turn: TurnModel) -> Bool {
    turn.status == "failed" || turn.status == "interrupted"
}

/// The live rule for a reasoning item: the turn is in progress, the item is
/// active, and it is the turn's tail. A superseded thought, or one on a turn
/// that settled, is not live.
public func isLiveCurrentReasoning(_ item: ItemModel, in turn: TurnModel) -> Bool {
    isInProgressStatus(turn.status) && isActiveItem(item, turnStatus: turn.status) && turn.items.last == item
}

private func isToolRepairNotice(_ item: ItemModel) -> Bool {
    item.type == "systemMessage" && item.eventKind == .toolRepair
}

/// A steer the daemon sent: never the person's own (source "user"), the
/// parent agent's message (source "parent") or another session's (source "peer").
func isDaemonSteer(_ item: ItemModel) -> Bool {
    item.type == "steering" && item.source != "user" && !isParentSteer(item.source)
        && item.source != SteeringSource.peer
}

/// The steer a session records when the person stops a turn
/// (agent/session_lifecycle.go): the transcript's mark of the interruption.
private func isInterruptMarker(_ item: ItemModel) -> Bool {
    item.type == "steering"
        && (item.steeringKind == SteeringKind.interrupted.rawValue
            || item.steeringKind == SteeringKind.interruptedSalvage.rawValue)
}

private let criticalSystemEventKinds:Set<ThreadItemEventKind> = [.error, .warning, .interrupted, .turnUncertain]

private func systemDecision(_ item: ItemModel, verbosity: TranscriptVerbosity) -> Decision {
    guard let kind = item.eventKind, !kind.rawValue.isEmpty, ThreadItemEventKind.allKnown.contains(kind) else {
        // An event this build does not know renders rather than disappears.
        return .item
    }
    if kind == .memoryContext { return verbosity.vector.toolCalls ? .item : .hidden }
    if isToolRepairNotice(item) || isInformationalWarning(item) { return verbosity.showsInformational ? .critical : .hidden }
    if criticalSystemEventKinds.contains(kind) { return .critical }
    // A person's Allow or Deny is a decision they made.
    if kind == .approvalDecision { return .item }
    if kind == .quietYield { return .item }
    let advanced = verbosity.advanced
    if kind == .hookCompleted {
        if advanced.hookExits == .all { return .item }
        if isNonZeroExit(item.exitCode) { return .critical }
        return advanced.hookExits == .successful && item.exitCode == 0 ? .item : .hidden
    }
    if kind == .systemPrompt || kind == .promptLoaded { return advanced.promptEvents ? .item : .hidden }
    if kind == .roundTimings { return advanced.roundTimings ? .item : .hidden }
    if kind == .notesContext && verbosity.chatOnly { return .hidden }
    return advanced.systemEvents ? .item : .hidden
}

/// A system item Chat shows although it shows no other machinery: an
/// approval decision, a warning, an error, a quiet note. A hook that exited
/// nonzero stays too, in its stretch (`decision(for:in:verbosity:)`).
private func keptAtChat(_ item: ItemModel) -> Bool {
    if item.type == "warning" { return true }
    guard item.type == "systemMessage", let kind = item.eventKind else { return false }
    switch kind {
    case .approvalDecision, .quietYield, .error, .warning: return true
    default: return false
    }
}

private func decision(for item: ItemModel, in turn: TurnModel, verbosity: TranscriptVerbosity) -> Decision {
    if verbosity.chatOnly {
        if item.type == "userMessage" || item.type == "agentMessage" { return .item }
        if item.type == "steering", !isDaemonSteer(item) { return .critical }
        // Chat keeps ordinary actions, behind their stretch's count line,
        // in the form Intent gives them, a failed one included. Starting an
        // agent shows only when it failed, in that form too. A question or
        // approval keeps its dedicated presentation.
        if item.type == "commandExecution" {
            let failedStart = item.toolName == "delegate" && hasItemFailure(item)
            return failedStart || isOrdinaryToolName(item.toolName) ? .intent : .hidden
        }
        // A hook that failed stays in its stretch, as at every level. Chat
        // still hides other failed items, such as a failed question.
        if item.type == "systemMessage", item.eventKind == .hookCompleted, isNonZeroExit(item.exitCode) {
            return .critical
        }
        // What a person must not miss stays: a decision they made, a warning,
        // an error, and the agent's quiet note. Each is then shown as the
        // other levels show it.
        guard keptAtChat(item) else { return .hidden }
    }
    if item.type == "userMessage" || item.type == "agentMessage" { return .item }
    if item.type == "commandExecution" {
        if interactionToolNames.contains(item.toolName ?? "") { return .critical }
        if verbosity.vector.toolCalls { return .item }
        // With intent and calls both off, a call that failed still shows, as
        // Intent shows it.
        if verbosity.vector.toolIntent || hasItemFailure(item) { return .intent }
        if isActiveItem(item, turnStatus: turn.status) || isTerminalTurn(turn) { return .critical }
        return item.description?.trimmed.nonEmpty == nil ? .critical : .hidden
    }
    if item.type == "reasoning" {
        if verbosity.vector.reasoning { return .item }
        if isLiveCurrentReasoning(item, in: turn) { return .thinking }
        if hasFailureStatus(item) || isTerminalTurn(turn) { return .critical }
        // A settled healthy thought, or a stale in-progress one on a settled
        // turn, stays a compact trace row.
        return .thinking
    }
    if item.type == "systemMessage" {
        // A Stop that cuts a round short leaves a live notice for the lost
        // round and the session's recorded interrupt marker in the same
        // turn. The marker says it and stays; the notice would say it twice.
        if item.eventKind == .interrupted, turn.items.contains(where: isInterruptMarker) { return .hidden }
        return systemDecision(item, verbosity: verbosity)
    }
    if item.type == "warning" { return isInformationalWarning(item) && !verbosity.showsInformational ? .hidden : .critical }
    if item.type == "steering" { return .critical }
    // Item types this build does not know render rather than disappear.
    return .item
}

/// A streaming reply or thought is an overlay item until its round is
/// recorded, when it becomes a history item with a new id. Both carry the
/// round's id, so the round's first item of each type takes a key the stream
/// and the recorded item share. Only the first takes it (a round can record
/// two replies); a call-bearing communicate preview takes none, since its
/// message records with no round id.
private func displayKey(for item: ItemModel, keyedRounds: inout Set<String>) -> String? {
    guard item.type == "agentMessage" || item.type == "reasoning", let roundId = item.roundId, item.callId == nil
    else { return nil }
    let key = "round:\(roundId):\(item.type)"
    guard !keyedRounds.contains(key) else { return nil }
    keyedRounds.insert(key)
    return key
}

/// The entry a terminal turn shows when nothing else in it is visible, so a
/// failed or interrupted turn never renders empty. It never resurrects an
/// informational notice where the turn's error will render, nor a hidden
/// shared-notes snapshot. Chat has no fallback, because it would revive the
/// transcript machinery that its filter removed.
private func terminalFallbackEntry(_ turn: TurnModel, verbosity: TranscriptVerbosity) -> ProjectedEntry? {
    guard isTerminalTurn(turn), let source = turn.items.last else { return nil }
    if verbosity.chatOnly { return nil }
    if (isInformationalWarning(source) || isToolRepairNotice(source)) && turn.error != nil { return nil }
    if source.type == "systemMessage" && source.eventKind == .notesContext { return nil }
    return ProjectedEntry(
        kind: .critical(redacted: source.type == "reasoning"),
        item: source,
        turnId: turn.id,
        displayKey: nil
    )
}

/// Every turn's visible entries, in turn and item order.
public func projectTranscript(_ turns: [TurnModel], verbosity: TranscriptVerbosity = .tools) -> [ProjectedTurn] {
    // Rounds whose first reply or thought already took the round key.
    var keyedRounds = Set<String>()
    return turns.map { projectTurn($0, keyedRounds: &keyedRounds, verbosity: verbosity) }
}

/// One turn's visible entries. `keyedRounds` holds the round keys earlier
/// turns took; the keys this turn takes are added to it.
func projectTurn(_ turn: TurnModel, keyedRounds: inout Set<String>, verbosity: TranscriptVerbosity) -> ProjectedTurn {
    var entries: [ProjectedEntry] = []
    for item in turn.items {
        let kind: ProjectedEntry.Kind
        switch decision(for: item, in: turn, verbosity: verbosity) {
        case .hidden: continue
        case .item: kind = .item
        case .intent: kind = .intent
        case .thinking: kind = .thinking(live: isLiveCurrentReasoning(item, in: turn))
        case .critical: kind = .critical(redacted: item.type == "reasoning")
        }
        let key = displayKey(for: item, keyedRounds: &keyedRounds)
        entries.append(ProjectedEntry(kind: kind, item: item, turnId: turn.id, displayKey: key))
    }
    if entries.isEmpty, let fallback = terminalFallbackEntry(turn, verbosity: verbosity) {
        entries.append(fallback)
    }
    return ProjectedTurn(turn: turn, entries: entries)
}

/// The round keys a turn's replies and thoughts could take
/// (`displayKey(for:keyedRounds:)`), whether or not they are visible.
func roundKeyCandidates(_ turn: TurnModel) -> Set<String> {
    var keys = Set<String>()
    for item in turn.items where item.type == "agentMessage" || item.type == "reasoning" {
        if let roundId = item.roundId, item.callId == nil { keys.insert("round:\(roundId):\(item.type)") }
    }
    return keys
}
