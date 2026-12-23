import AppWireTypes
import Foundation

// The rows a conversation shows. Ported from mobile-native/src/projectedRows.ts
// (projectedRow, rowForItem, the notice and failure rows, withRowKey,
// clusterActivityRun, projectTimeline, failureItem) and readerPosition.ts's
// readerKey. Rows carry facts and kinds; the views choose the words.

/// One row of the transcript.
public struct TranscriptRow: Hashable, Sendable, Identifiable {
    public var id: String
    public var content: Content
    /// The source item's stable identity across reads.
    public var transcriptKey: String?
    public var position: ThreadItemPosition?
    /// The turn the row belongs to: its item's turn, or the failing turn on a
    /// turn's failure row.
    public var turnId: String?
    /// When the item was recorded: its start, else its end.
    public var timestamp: Date? = nil
    /// A row the level hides that Find shows because it holds the words.
    /// Its stretch lists it and never counts it.
    public var revealedByFind = false
    /// Find is on and the row holds its words: the row's fold stays its own,
    /// open or closed as Find and the reader set it.
    public var heldByFind = false

    public enum Content: Hashable, Sendable {
        case user(UserMessage)
        /// The person's shared note as the daemon steered it in; "" when they
        /// cleared it. Never a message bubble.
        case note(text: String)
        case assistant(AssistantMessage)
        case activity(Activity)
        case notice(Notice)
        /// An ask_user call still waiting for an answer. The question dock
        /// shows it; `TranscriptRows.session` leaves it out.
        case question(callId: String)
        case failure(Failure)
        /// Images a row produced, shown after it.
        case attachments(Attachments)
        /// Consecutive steps, folded into one line.
        case run(Run)
        /// A time marker before a turn that starts after a gap or on a new
        /// day. `startsDay` says the turn before it was on an earlier day.
        case time(Date, startsDay: Bool = false)
        /// Only the turn accounting the hub supplied and the reader enabled.
        case metrics(durationMs: Int?, usage: EvenerUsage?, cost: String?)
    }

    /// The key a list keys this row by, stable from a reply's first streamed
    /// frame through its recording, and from a running step to its recorded
    /// call: a reply's round or call key, a step's call id, else the
    /// transcript key, else the id.
    public var key: String {
        switch content {
        case .time: return id
        case .assistant(let message): return message.displayKey ?? transcriptKey ?? id
        case .activity(let activity): return activity.key ?? transcriptKey ?? id
        case .failure(let failure): return failure.displayKey ?? transcriptKey ?? id
        case .run(let run): return run.key
        default: return transcriptKey ?? id
        }
    }
}

/// A message the person wrote: a user message, or a steer they sent while the
/// agent worked.
public struct UserMessage: Hashable, Sendable {
    public var files: [AttachedFile] = []
    public var inherited = false
    public var text: String
    public var actor: SessionActor?
    /// The item's 1-based place in the transcript's entry list.
    public var transcriptEntryIndex: Int?
    /// The message was steered into a running turn.
    public var steered: Bool
}

/// An agent reply, Markdown.
public struct AssistantMessage: Hashable, Sendable {
    /// The settled text plus any in-flight chunks.
    public var markdown: String
    public var streaming: Bool
    /// The key the reply keeps from its first streamed frame through its
    /// recording: "round:<roundId>:agentMessage", or
    /// "call:<callId>:agentMessage" for a communicate reply.
    public var displayKey: String?
}

/// A tool call, a thought, or an item of a type this build does not know.
public struct Activity: Hashable, Sendable {
    public enum Family: Hashable, Sendable {
        case tool, reasoning, unknown
    }

    public enum State: Hashable, Sendable {
        case running, completed, failed
    }

    /// From the item's type, never its name.
    public var family: Family
    public var state: State
    /// The source item: arguments, output, error and images. Evidence reads
    /// it (`ToolEvidence(item)`).
    public var item: ItemModel {
        get { itemStorage.item }
        set { itemStorage = SharedItem(newValue) }
    }
    /// The item behind a reference, so a row a frame reuses compares equal
    /// to its last copy in one pointer check, outputs and all.
    private var itemStorage: SharedItem
    /// The tool's name, trimmed; nil when blank and for non-tool rows.
    public var toolName: String?
    /// The tool's stated intent, trimmed; nil when blank.
    public var intent: String?
    public var intentOnly = false
    /// What the tool step did, for tool rows.
    public var summary: ToolSummary?
    /// The typed exit code, else a shell tool's footer.
    public var exitCode: Int?
    /// When the step ran, when both ends are known.
    public var startedAt: Date?
    public var completedAt: Date?
    /// A thought's text. Nil for the live thought, whose text stays out of
    /// sight while it streams.
    public var thought: String?
    /// Whether this is the thought the model is writing now.
    public var isStreamingThought = false
    /// For a reasoning row the projector's round key, so a thought keeps its
    /// row from stream to record; for a tool step its call id.
    public var key: String?
    /// Images the step produced, once a run folds them onto it.
    public var images: [AttachmentImage]
    /// The members when consecutive activities of one family were clustered.
    public var members: [TranscriptRow]?
    /// What a message to an agent said, read from the call when the row is
    /// built; nil for every other call.
    public var sentMessage: String?

    init(
        family: Family, state: State, item: ItemModel, toolName: String?, intent: String?, summary: ToolSummary?,
        exitCode: Int?, startedAt: Date?, completedAt: Date?, thought: String?, key: String?,
        images: [AttachmentImage], members: [TranscriptRow]?
    ) {
        self.family = family
        self.state = state
        self.itemStorage = SharedItem(item)
        self.toolName = toolName
        self.intent = intent
        self.summary = summary
        self.exitCode = exitCode
        self.startedAt = startedAt
        self.completedAt = completedAt
        self.thought = thought
        self.key = key
        self.images = images
        self.members = members
    }

    /// Whether this row and `other` hold the same item storage: true for a
    /// row a cached turn handed out again.
    func sharesItem(with other: Activity) -> Bool {
        itemStorage === other.itemStorage
    }

    /// How long the step took; the wire's times, else (for a thought) the
    /// times this client saw it stream.
    public var duration: TimeInterval? {
        if let startedAt, let completedAt { return completedAt.timeIntervalSince(startedAt) }
        guard family == .reasoning, let start = item.observedStartedAt, let end = item.observedCompletedAt else {
            return nil
        }
        return end.timeIntervalSince(start)
    }

    /// The lines an edit or a patch added and removed. The counts come from
    /// the call's arguments, which say what it asked for, so they stand for
    /// what it changed only once it completed without failing.
    public var appliedChanges: DiffStats? {
        guard state == .completed else { return nil }
        return switch summary {
        case .editFile(_, let diff): diff
        case .applyPatch(_, let diff): diff
        default: nil
        }
    }
}

/// An immutable item behind a reference. Equal when it is the same storage,
/// else when the items are equal; hashed by the item's id, which equal items
/// share.
private final class SharedItem: Hashable, Sendable {
    let item: ItemModel

    init(_ item: ItemModel) {
        self.item = item
    }

    static func == (lhs: SharedItem, rhs: SharedItem) -> Bool {
        lhs === rhs || lhs.item == rhs.item
    }

    func hash(into hasher: inout Hasher) {
        hasher.combine(item.id)
    }
}

/// A steer or a system event, drawn as a notice.
public struct Notice: Hashable, Sendable {
    public enum Origin: Hashable, Sendable {
        case steering, system
    }

    public enum Family: Hashable, Sendable {
        case informational, warning, hiddenInstruction, systemPrelude, lifecycle, diagnostic, approval, unknownSystem
    }

    public enum Tone: Hashable, Sendable {
        /// Every daemon steer.
        case info
        /// Loop detection, turn limits and error events.
        case warning
        /// A daemon warning a person should see.
        case attention
        /// Every other system event.
        case system
    }

    public var origin: Origin
    public var family: Family
    public var tone: Tone
    /// The wire's steering kind, verbatim.
    public var steeringKind: String?
    /// The steering kind when this build labels it.
    public var labelledSteeringKind: SteeringKind?
    /// A steer from the session's parent agent: conversation, not plumbing.
    public var fromParent: Bool
    public var eventKind: ThreadItemEventKind?
    public var exitCode: Int?
    /// The steer's text, without a system-reminder wrapper; for a system
    /// event, the item's text.
    public var text: String
    /// A system event's facts.
    public var event: SystemEvent?
    /// The notifications a steer delivers, in order with the text between.
    public var notifications: [SteeringFragment]?
    /// A warning's what-to-do.
    public var hint: String?
    /// When an approval decision was made.
    public var decidedAt: Date?

    /// Whether the notice is one a person should see. It is drawn as a
    /// warning, apart from the conversation's rows.
    public var needsAttention: Bool { tone == .attention || tone == .warning }
}

/// Something that went wrong, drawn as a failure row.
public struct Failure: Hashable, Sendable {
    public enum Kind: Hashable, Sendable {
        /// The turn's own error, at the end of the turn.
        case turn(TurnError)
        /// A warning item, drawn as attention, not failure. A nil title is
        /// the generic warning.
        case warning(WarningFacts)
        /// A thought the transcript does not show because its turn failed or
        /// it failed; its text opens behind a fold. `failed` tells a failed
        /// thought from one cut short by its turn. `preview` and
        /// `characterCount` are its outline metadata while its body is omitted.
        case thought(text: String, failed: Bool, preview: String?, characterCount: Int?)
    }

    public var kind: Kind
    /// For a thought, the round key it took while it was a trace row, so
    /// the thought keeps its row when its turn's end redacts it.
    public var displayKey: String? = nil
    /// For a turn's failure, whether Retry can still act on it, which makes
    /// it a card rather than a row. Arranging the transcript decides it.
    public internal(set) var isRetryable = false
}

/// One image a row produced.
public struct AttachmentImage: Hashable, Sendable, Identifiable {
    public var id: String
    public var image: ItemImage
}

/// The images a row produced.
public struct Attachments: Hashable, Sendable {
    public var images: [AttachmentImage]
    /// The producing row's transcript key, or an activity's id when it has
    /// none, so a reread that reissues the row under a new id keeps them.
    public var sourceTranscriptKey: String?
}

/// Consecutive steps of one turn, folded into one line. It keeps its first
/// step's identity.
public struct Run: Hashable, Sendable {
    public var steps: [TranscriptRow]
    /// The key the run keeps while it grows: its first step's, counting a
    /// step the liveness line still holds, so a step that finishes after the
    /// ones below it (parallel calls) joins the run without rekeying it.
    public var key: String
}

/// The identity of a turn's failure row.
public func failureRowID(turnId: String) -> String {
    "failure:\(turnId)"
}

// MARK: - Building rows from entries

private func isAskUser(_ item: ItemModel) -> Bool {
    item.type == "commandExecution" && item.toolName == "ask_user"
}

/// A thought's text as the reader sees it: the longer of the settled text and
/// the joined summaries. An omitted body has no text until it arrives; its
/// folded line shows the hub's preview separately.
func reasoningText(_ item: ItemModel) -> String {
    guard item.bodyOmitted != true else { return "" }
    let joined = (item.reasoningSummaries ?? []).map { $0.joined() }.filter { !$0.trimmed.isEmpty }
        .joined(separator: "\n\n")
    if joined.utf16.count > item.text.utf16.count { return joined }
    return item.text.isEmpty ? (item.outlineMeta?.thoughtPreview.nonEmpty ?? joined) : item.text
}

private func identified(_ item: ItemModel, _ content: TranscriptRow.Content, id: String? = nil) -> TranscriptRow {
    TranscriptRow(
        id: id ?? item.id, content: content, transcriptKey: item.transcriptKey, position: item.position,
        turnId: item.turnId.nonEmpty, timestamp: item.startedAt ?? item.completedAt)
}

private func activityState(_ item: ItemModel, turnStatus: String?) -> Activity.State {
    if hasItemFailure(item) { return .failed }
    if isActiveItem(item, turnStatus: turnStatus) { return .running }
    return .completed
}

private func activity(
    _ item: ItemModel, family: Activity.Family, state: Activity.State, cwd: String?, thought: String? = nil,
    key: String? = nil
) -> Activity {
    let timed = item.startedAt != nil && item.completedAt != nil
    var activity = Activity(
        family: family,
        state: state,
        item: item,
        toolName: family == .tool ? item.toolName?.trimmed.nonEmpty : nil,
        intent: item.description?.trimmed.nonEmpty,
        summary: family == .tool ? ToolSummary(item, cwd: cwd) : nil,
        exitCode: family == .reasoning ? nil : toolExitCode(item),
        startedAt: timed ? item.startedAt : nil,
        completedAt: timed ? item.completedAt : nil,
        thought: thought,
        key: key ?? item.callId.map { "step:\($0)" },
        images: [],
        members: nil
    )
    if family == .tool, toolFamily(activity.toolName ?? "") == .message { activity.sentMessage = AgentLink.sentWords(item) }
    return activity
}

private let warningEventKinds: Set<ThreadItemEventKind> = [.loopDetection, .turnLimit, .error]
private let lifecycleEventKinds: Set<ThreadItemEventKind> = [
    .pluginLoaded, .skillActivated, .hookCompleted, .contextCompaction, .compaction, .goalEnded, .forkSummary,
    .toolRepair, .modelSwitch, .interrupted, .notesContext, .memoryContext,
]

private func systemFamily(_ kind: ThreadItemEventKind?) -> Notice.Family {
    guard let kind, !kind.rawValue.isEmpty else { return .unknownSystem }
    if warningEventKinds.contains(kind) { return .warning }
    if kind == .systemPrompt || kind == .promptLoaded { return .hiddenInstruction }
    if kind == .environment { return .systemPrelude }
    if kind == .roundTimings { return .diagnostic }
    if lifecycleEventKinds.contains(kind) || kind == .quietYield { return .lifecycle }
    if kind == .approvalDecision { return .approval }
    return .unknownSystem
}

private func steeringNotice(_ item: ItemModel) -> Notice? {
    if isSuppressedSteeringKind(item.steeringKind) { return nil }
    let fromParent = isParentSteer(item.source)
    // A parent's message is conversation: notification tags in it are text.
    let preview = item.outlineMeta?.notificationHeaders.map(\.title).joined(separator: "\n") ?? ""
    let text = item.text.isEmpty ? preview : item.text
    let notifications = fromParent ? nil : steeringNotificationFragments(text)
    return Notice(
        origin: .steering,
        family: .informational,
        tone: .info,
        steeringKind: item.steeringKind,
        labelledSteeringKind: labelledSteeringKind(item.steeringKind),
        fromParent: fromParent,
        eventKind: nil,
        exitCode: nil,
        text: fromParent || notifications != nil ? text : strippingSystemReminder(text),
        event: nil,
        notifications: notifications,
        hint: nil,
        decidedAt: nil
    )
}

private func systemNotice(_ item: ItemModel) -> Notice {
    let event = SystemEvent(item)
    if case .attentionWarning(let warning) = event {
        return Notice(
            origin: .system, family: .warning, tone: .attention, steeringKind: nil, labelledSteeringKind: nil,
            fromParent: false, eventKind: .warning, exitCode: nil, text: warning.message, event: event,
            notifications: nil, hint: warning.hint, decidedAt: nil)
    }
    let family = item.eventKind == .memoryContext ? .lifecycle : systemFamily(item.eventKind)
    return Notice(
        origin: .system,
        family: family,
        tone: family == .warning ? .warning : .system,
        steeringKind: nil,
        labelledSteeringKind: nil,
        fromParent: false,
        eventKind: item.eventKind,
        exitCode: item.exitCode,
        text: item.text,
        event: event,
        notifications: nil,
        hint: nil,
        decidedAt: family == .approval ? item.startedAt : nil
    )
}

private func informationalWarningNotice(_ item: ItemModel) -> Notice? {
    guard let words = WarningFacts(text: item.text, title: item.warning?.title, hint: item.warning?.hint) else {
        return nil
    }
    return Notice(
        origin: .system, family: .informational, tone: .system, steeringKind: nil, labelledSteeringKind: nil,
        fromParent: false, eventKind: nil, exitCode: nil, text: words.message, event: nil, notifications: nil,
        hint: words.hint, decidedAt: nil)
}

/// The row an item becomes, or nil for one with nothing to show.
private func row(
    for item: ItemModel, turnStatus: String?, openAskCalls: Set<PendingAskCall>, cwd: String?, roundKey: String? = nil
) -> TranscriptRow? {
    if item.type == "steering" && item.source == "user" && item.steeringKind == SteeringKind.humanNote.rawValue {
        return identified(item, .note(text: noteFromSteer(item.text)))
    }
    // A person's steer shares their message's presentation.
    if item.type == "userMessage" || (item.type == "steering" && item.source == "user") {
        let message = UserMessage(
            files: item.files ?? [], inherited: item.authorship?.inherited == true,
            text: item.text,
            actor: item.actor,
            transcriptEntryIndex: item.type == "userMessage" ? item.transcriptEntryIndex : nil,
            steered: item.type == "steering"
        )
        return identified(item, .user(message))
    }
    if item.type == "agentMessage" {
        // A live reply's pending text is its whole text so far (the overlay
        // mints it from the text every delta extends), so it replaces the
        // text rather than following it.
        let markdown = item.pendingText?.joined() ?? item.text
        return identified(
            item,
            .assistant(
                AssistantMessage(
                    markdown: markdown, streaming: isActiveItem(item, turnStatus: turnStatus), displayKey: nil)))
    }
    if item.type == "reasoning" {
        // A thought never reads as failed; its turn's failure is the news.
        let state: Activity.State = isActiveItem(item, turnStatus: turnStatus) ? .running : .completed
        return identified(
            item, .activity(activity(item, family: .reasoning, state: state, cwd: cwd, thought: reasoningText(item), key: roundKey)))
    }
    // A still-answerable ask_user call belongs to the question dock.
    if isAskUser(item), openAskCalls.contains(PendingAskCall(item: item)) {
        return identified(item, .question(callId: item.callId ?? item.id))
    }
    if item.type == "commandExecution" {
        return identified(
            item, .activity(activity(item, family: .tool, state: activityState(item, turnStatus: turnStatus), cwd: cwd)))
    }
    if item.type == "steering" {
        return steeringNotice(item).map { identified(item, .notice($0)) }
    }
    if item.type == "systemMessage" { return identified(item, .notice(systemNotice(item))) }
    if item.type == "warning" {
        if isInformationalWarning(item) { return informationalWarningNotice(item).map { identified(item, .notice($0)) } }
        guard let words = WarningFacts(text: item.text, title: item.warning?.title, hint: item.warning?.hint) else {
            return nil
        }
        return identified(item, .failure(Failure(kind: .warning(words))))
    }
    // An item type this build does not know: a neutral activity that never
    // disappears.
    return identified(
        item, .activity(activity(item, family: .unknown, state: activityState(item, turnStatus: turnStatus), cwd: cwd)))
}

private func entryRow(
    _ entry: ProjectedEntry, turnStatus: String, openAskCalls: Set<PendingAskCall>, cwd: String?
) -> TranscriptRow? {
    let item = entry.item
    switch entry.kind {
    case .intent:
        var tool = activity(item, family: .tool, state: activityState(item, turnStatus: turnStatus), cwd: cwd)
        tool.intentOnly = true
        return identified(item, .activity(tool))
    case .item:
        return row(for: item, turnStatus: turnStatus, openAskCalls: openAskCalls, cwd: cwd, roundKey: entry.displayKey)
    case .thinking(let live):
        // The live thought stays a content-free placeholder; a settled one
        // carries its text.
        let thought = live ? nil : reasoningText(item)
        return identified(
            item,
            .activity(
                activity(
                    item, family: .reasoning, state: live ? .running : .completed, cwd: cwd, thought: thought,
                    key: entry.displayKey)))
    case .critical(let redacted):
        if item.type == "reasoning" {
            if redacted {
                return identified(
                    item,
                    .failure(
                        Failure(
                            kind: .thought(
                                text: reasoningText(item), failed: hasFailureStatus(item),
                                preview: item.outlineMeta?.thoughtPreview,
                                characterCount: item.outlineMeta?.thoughtCharCount),
                            displayKey: entry.displayKey)))
            }
            return identified(
                item,
                .activity(
                    activity(
                        item, family: .reasoning, state: .failed, cwd: cwd, thought: reasoningText(item),
                        key: entry.displayKey)))
        }
        return row(for: item, turnStatus: turnStatus, openAskCalls: openAskCalls, cwd: cwd)
    }
}

/// A streaming reply keys by its round until history records it with a new
/// id; a communicate preview keys by its call, which the recorded message
/// carries. Only the first reply of a round or call takes the key.
private func withRowKey(_ row: TranscriptRow, item: ItemModel, keyed: inout Set<String>) -> TranscriptRow {
    guard case .assistant(var message) = row.content else { return row }
    let key: String
    if let callId = item.callId {
        key = "call:\(callId):agentMessage"
    } else if let roundId = item.roundId {
        key = "round:\(roundId):agentMessage"
    } else {
        return row
    }
    guard keyed.insert(key).inserted else { return row }
    message.displayKey = key
    var keyedRow = row
    keyedRow.content = .assistant(message)
    return keyedRow
}

/// The images an item's row carries alongside it: a person's message's
/// input images, and a tool call's output images.
private func itemImages(_ item: ItemModel) -> [AttachmentImage] {
    if item.type == "userMessage" || (item.type == "steering" && item.source == "user") {
        return (item.images ?? []).enumerated().map { AttachmentImage(id: "\(item.id):\($0.offset)", image: $0.element) }
    }
    if item.type == "commandExecution" {
        return (item.outputImages ?? []).enumerated().map {
            AttachmentImage(id: "\(item.id):out:\($0.offset)", image: $0.element)
        }
    }
    return []
}

private func attachmentsRow(after source: TranscriptRow, images: [AttachmentImage], fallbackToId: Bool) -> TranscriptRow
{
    TranscriptRow(
        id: "\(source.id):attachments",
        content: .attachments(
            Attachments(images: images, sourceTranscriptKey: source.transcriptKey ?? (fallbackToId ? source.id : nil))),
        transcriptKey: nil,
        position: nil,
        turnId: source.turnId
    )
}

/// The cluster family a row joins. Failed tools and failed unknown items
/// never cluster; thoughts cluster together; completed and running tools
/// cluster as tools.
private func clusterFamily(_ row: TranscriptRow, itemType: String) -> String? {
    guard case .activity(let activity) = row.content else { return nil }
    if activity.state == .failed && (activity.family == .tool || activity.family == .unknown) {
        return "failed:\(row.id)"
    }
    switch activity.family {
    case .reasoning: return "unknown:reasoning"
    case .tool: return "tool"
    case .unknown: return "unknown:\(itemType)"
    }
}

/// One run of consecutive same-family activities as one row: the first
/// member's identity, running when any member runs, with the members.
private func clusterActivityRun(_ run: [TranscriptRow]) -> TranscriptRow? {
    guard var first = run.first, case .activity(var activity) = first.content else { return nil }
    if run.count == 1 { return first }
    let running = run.contains { row in
        if case .activity(let member) = row.content { return member.state == .running }
        return false
    }
    activity.state = running ? .running : .completed
    activity.members = run
    first.content = .activity(activity)
    return first
}

/// A turn's error as its failure row, at the end of the turn.
private func turnFailureRow(_ error: TurnError, turnId: String) -> TranscriptRow {
    TranscriptRow(
        id: failureRowID(turnId: turnId), content: .failure(Failure(kind: .turn(error))), transcriptKey: nil,
        position: nil, turnId: turnId.nonEmpty)
}

/// One turn's rows before clustering, with what clustering needs.
private struct TimelineEntry {
    var row: TranscriptRow
    var clusterFamily: String?
    var images: [AttachmentImage]
}

/// The keys `withRowKey` could give a turn's replies.
private func rowKeyCandidates(_ turn: TurnModel) -> Set<String> {
    var keys = Set<String>()
    for item in turn.items where item.type == "agentMessage" {
        if let callId = item.callId {
            keys.insert("call:\(callId):agentMessage")
        } else if let roundId = item.roundId {
            keys.insert("round:\(roundId):agentMessage")
        }
    }
    return keys
}

/// The ask_user calls a turn holds, by the id an open question names them by.
private func askCalls(_ turn: TurnModel) -> Set<PendingAskCall> {
    Set(turn.items.filter(isAskUser).map(PendingAskCall.init(item:)))
}

/// One turn's rows before clustering. `keyedRounds` and `keyedRows` hold the
/// round and reply keys earlier turns took; the keys this turn takes are
/// added to them.
private func timelineEntries(
    _ turn: TurnModel, openAskCalls: Set<PendingAskCall>, cwd: String?, keyedRounds: inout Set<String>,
    keyedRows: inout Set<String>, verbosity: TranscriptVerbosity
) -> [TimelineEntry] {
    var entries: [TimelineEntry] = []
    for entry in projectTurn(turn, keyedRounds: &keyedRounds, verbosity: verbosity).entries {
        // A reload carries a failed turn's failure twice; the turn's own
        // failure row says it once.
        if echoesTurnError(entry.item, turn.error) { continue }
        guard let built = entryRow(entry, turnStatus: turn.status, openAskCalls: openAskCalls, cwd: cwd)
        else { continue }
        var row = withRowKey(built, item: entry.item, keyed: &keyedRows)
        if entry.item.type == "reasoning", case .activity(var thought) = row.content {
            thought.isStreamingThought = isLiveCurrentReasoning(entry.item, in: turn)
            row.content = .activity(thought)
        }
        let redactedThought: Bool
        if case .critical(true) = entry.kind, entry.item.type == "reasoning" {
            redactedThought = true
        } else {
            redactedThought = false
        }
        entries.append(
            TimelineEntry(
                row: row, clusterFamily: clusterFamily(row, itemType: entry.item.type),
                images: redactedThought ? [] : itemImages(entry.item)))
    }
    // A failed turn shows at every level; Chat leaves out the turn's numbers.
    if let error = turn.error {
        entries.append(TimelineEntry(row: turnFailureRow(error, turnId: turn.id), clusterFamily: nil, images: []))
    }
    guard !verbosity.chatOnly else { return entries }
    let flags = verbosity.advanced
    let duration = flags.roundTimings ? turn.durationMs : nil
    let usage = flags.tokenCounts ? turn.usage : nil
    let cost = flags.estimatedCost ? turn.cost?.nonEmpty : nil
    if duration != nil || usage != nil || cost != nil {
        let metrics = TranscriptRow(id: "metrics:\(turn.id)", content: .metrics(durationMs: duration, usage: usage, cost: cost), turnId: turn.id)
        entries.append(TimelineEntry(row: metrics, clusterFamily: nil, images: []))
    }
    return entries
}

/// Remembers each turn's rows between frames, so a frame rebuilds only the
/// turns that changed: in a streaming conversation, the last one. Building a
/// turn's rows parses tool arguments, synthesizes edit diffs and reads
/// steering notifications; reusing them also keeps each unchanged row's
/// storage, so comparing it with the last frame's copy is cheap.
///
/// A turn's rows depend on the turn, the session's directory, which of its
/// ask_user calls are still open, and which of its round and reply keys
/// earlier turns already took. A turn is rebuilt when any of those changed.
/// Not thread-safe: one owner uses it.
public final class TranscriptTimelineCache {
    /// What a turn's rows read from outside the turn.
    private struct Inputs: Equatable {
        var verbosity: TranscriptVerbosity
        var openAsks: Set<PendingAskCall>
        var takenRounds: Set<String>
        var takenRows: Set<String>
    }

    private struct Entry {
        var turn: TurnModel
        var cwd: String?
        // The ids and keys the turn could share with the outside, found once.
        var askCalls: Set<PendingAskCall>
        var roundCandidates: Set<String>
        var rowCandidates: Set<String>
        // The inputs it was built with (nil before it is built), what it
        // built, and the keys it took.
        var inputs: Inputs?
        var entries: [TimelineEntry] = []
        var roundsTaken: Set<String> = []
        var rowsTaken: Set<String> = []
    }

    private var entries: [String: Entry] = [:]

    public init() {}

    /// `TranscriptRows.timeline`, rebuilding only the turns whose inputs
    /// changed since the last call. Turns no longer present are forgotten.
    public func timeline(
        turns: [TurnModel], openAskCalls: Set<PendingAskCall> = [], cwd: String? = nil, verbosity: TranscriptVerbosity = .tools
    ) -> [TranscriptRow] {
        var keyedRounds = Set<String>()
        var keyedRows = Set<String>()
        var next: [String: Entry] = [:]
        var built: [TimelineEntry] = []
        for turn in turns {
            var entry: Entry
            if let cached = next[turn.id] ?? entries[turn.id], cached.turn == turn, cached.cwd == cwd {
                entry = cached
            } else {
                entry = Entry(
                    turn: turn, cwd: cwd, askCalls: askCalls(turn), roundCandidates: roundKeyCandidates(turn),
                    rowCandidates: rowKeyCandidates(turn))
            }
            let inputs = Inputs(
                verbosity: verbosity,
                openAsks: openAskCalls.intersection(entry.askCalls),
                takenRounds: keyedRounds.intersection(entry.roundCandidates),
                takenRows: keyedRows.intersection(entry.rowCandidates)
            )
            if entry.inputs != inputs {
                var rounds = inputs.takenRounds
                var rows = inputs.takenRows
                entry.entries = timelineEntries(
                    turn, openAskCalls: inputs.openAsks, cwd: cwd, keyedRounds: &rounds, keyedRows: &rows, verbosity: verbosity)
                entry.inputs = inputs
                entry.roundsTaken = rounds.subtracting(inputs.takenRounds)
                entry.rowsTaken = rows.subtracting(inputs.takenRows)
            }
            keyedRounds.formUnion(entry.roundsTaken)
            keyedRows.formUnion(entry.rowsTaken)
            built += entry.entries
            next[turn.id] = entry
        }
        entries = next
        return clusteredTimeline(built)
    }
}

/// Rows built from a thread's turns.
public enum TranscriptRows {
    /// Every turn's rows, with consecutive activities of one family
    /// clustered and each row's images after it. `openAskCalls` names the
    /// ask_user calls still waiting for an answer (their rows become
    /// question rows); `cwd` is the session's directory. A view that
    /// rebuilds rows every frame keeps a `TranscriptTimelineCache` instead.
    public static func timeline(
        turns: [TurnModel], openAskCalls: Set<PendingAskCall> = [], cwd: String? = nil
    ) -> [TranscriptRow] {
        TranscriptTimelineCache().timeline(turns: turns, openAskCalls: openAskCalls, cwd: cwd)
    }
}

/// Clusters consecutive activities of one family and places each row's
/// images after it.
private func clusteredTimeline(_ ordered: [TimelineEntry]) -> [TranscriptRow] {
    var rows: [TranscriptRow] = []
    var run: [TranscriptRow] = []
    var runFamily: String?
    var runAttachments: [TranscriptRow] = []
    func flush() {
        if let clustered = clusterActivityRun(run) { rows.append(clustered) }
        rows += runAttachments
        run = []
        runFamily = nil
        runAttachments = []
    }
    for entry in ordered {
        if let family = entry.clusterFamily {
            if family != runFamily { flush() }
            run.append(entry.row)
            runFamily = family
            if !entry.images.isEmpty {
                runAttachments.append(attachmentsRow(after: entry.row, images: entry.images, fallbackToId: true))
            }
        } else {
            flush()
            rows.append(entry.row)
            if !entry.images.isEmpty {
                rows.append(attachmentsRow(after: entry.row, images: entry.images, fallbackToId: false))
            }
        }
    }
    flush()
    return rows
}
