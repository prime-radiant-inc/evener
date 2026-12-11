import AppWireTypes
import Foundation

// Per-tool readers the summaries and evidence share. Ported from
// askShared.ts (parseAskUserQuestions), taskListData.ts (parseTaskListData),
// taskListStep.ts (mutationRows), activityData.ts (jobStatusDisplay),
// jobSteps.ts and jobWatchSteps.ts (jobWatchOperation).

// MARK: - ask_user

/// One question an ask_user call put.
public struct AskUserQuestion: Hashable, Sendable {
    /// Position in the original batch, including when malformed arguments were skipped.
    let number: Int
    /// Nil when the call gave none; a view names it by its position.
    public var header: String?
    public var question: String
    public var options: [AskOption]
    public var multiSelect: Bool
    public var why: String?
    public var ifUnanswered: String?
}

private func askQuestion(_ value: JSONValue, number: Int, recorded: Bool) -> AskUserQuestion? {
    guard value.objectMembers != nil else { return nil }
    let header = value["header"]
    if let header, header.stringValue == nil { return nil }
    guard let question = value["question"]?.stringValue, let options = value["options"]?.arrayElements else {
        return nil
    }
    let parsed = options.compactMap { AskOption(wire: $0, recorded: recorded) }
    guard !parsed.isEmpty, !recorded || parsed.count == options.count else { return nil }
    return AskUserQuestion(
        number: number,
        header: header?.stringValue,
        question: question,
        options: parsed,
        multiSelect: value["multi_select"]?.boolValue == true,
        why: value["why"]?.stringValue,
        ifUnanswered: value["if_unanswered"]?.stringValue
    )
}

/// The successful executor records its questions after argument repair and hooks.
/// A stripped outline must be hydrated before an absent result can be established.
func askUserQuestions(in item: ItemModel) -> [AskUserQuestion]? {
    if let state = item.raw {
        guard state["version"]?.intValue == 1, let list = state["questions"]?.arrayElements,
              !list.isEmpty else { return nil }
        let questions = list.enumerated().compactMap { askQuestion($1, number: $0 + 1, recorded: true) }
        return questions.count == list.count ? questions : nil
    }
    guard item.bodyOmitted != true else { return nil }
    return askUserQuestions(argumentsJSON: item.argumentsJSON)
}

/// The questions an ask_user call's arguments put, or nil when none parse.
/// The registry's single-question shorthand ({question, options, ...} at the
/// top level) is wrapped the way NormalizeAskUserArgs wraps it, so a call the
/// tool accepted never reads as unavailable.
public func askUserQuestions(argumentsJSON: String?) -> [AskUserQuestion]? {
    let args = parseArguments(argumentsJSON)
    var list = args["questions"]?.arrayElements
    if list == nil, let question = args["question"]?.stringValue, let options = args["options"],
        options.arrayElements != nil
    {
        var wrapped: [String: JSONValue] = ["question": .string(question), "options": options]
        if let header = args.string("header"), !header.isEmpty { wrapped["header"] = .string(header) }
        if let why = args.string("why"), !why.isEmpty { wrapped["why"] = .string(why) }
        if let ifUnanswered = args.string("if_unanswered"), !ifUnanswered.isEmpty {
            wrapped["if_unanswered"] = .string(ifUnanswered)
        }
        if args["multi_select"]?.boolValue == true { wrapped["multi_select"] = true }
        list = [.object(wrapped)]
    }
    guard let list else { return nil }
    let questions = list.enumerated().compactMap { askQuestion($1, number: $0 + 1, recorded: false) }
    return questions.isEmpty ? nil : questions
}

// MARK: - task_list

/// A task as a task_list call's returned list carries it: what a checklist
/// draws, plus the markers a mutation snapshot adds.
public struct TaskSnapshotRow: Hashable, Sendable {
    public var id: Int
    /// An open value: a newer daemon may send a status this build does not
    /// know, which stays as written.
    public var status: String
    public var description: String
    /// Whether this call moved the task into in_progress (mutation snapshots
    /// only).
    public var started: Bool?
    /// Whether this call moved the task into done or cancelled (mutation
    /// snapshots only).
    public var settled: Bool?
}

/// The task list a task_list call returned (its raw state), or nil when the
/// call returned none: unknown, never "no tasks". Malformed rows are dropped.
public func taskSnapshot(_ raw: JSONValue?) -> [TaskSnapshotRow]? {
    guard let rows = raw?.arrayElements else { return nil }
    return rows.compactMap { row in
        guard row.objectMembers != nil,
            let id = row["id"]?.wholeNumberValue,
            row["type"]?.stringValue != nil,
            let description = row["description"]?.stringValue,
            row["prompt"]?.stringValue != nil,
            let status = row["status"]?.stringValue
        else { return nil }
        return TaskSnapshotRow(
            id: id, status: status, description: description,
            started: row["started"]?.boolValue, settled: row["settled"]?.boolValue)
    }
}

/// What a task_list call did to one task.
public struct TaskTouch: Hashable, Sendable {
    public enum Change: Hashable, Sendable {
        case added, done, cancelled, started
    }

    public var change: Change
    /// The task's description. Nil for an update when the call returned no
    /// list to look its id up in; the view then names the task by `id`.
    public var description: String?
    /// The id of the task an update touched; an added task has none yet.
    public var id: Int?
    public var note: String?
}

/// Whether a task_list call asked for a change rather than only reading.
func taskListChanges(_ args: [String: JSONValue]) -> Bool {
    func nonEmpty(_ value: JSONValue?) -> Bool { !(value?.arrayElements?.isEmpty ?? true) }
    switch args.string("action") ?? "" {
    case "": return nonEmpty(args["add"]) || nonEmpty(args["update"])
    case "append": return nonEmpty(args["tasks"])
    case "update": return nonEmpty(args["updates"])
    default: return false
    }
}

private func objectArray(_ value: JSONValue?) -> [[String: JSONValue]] {
    value?.arrayElements?.compactMap(\.objectMembers) ?? []
}

/// One status touch per task id from its last update carrying a status, with
/// the id's last note riding it; ordered by where each id's batch ends.
private func finalUpdates(_ updates: [[String: JSONValue]]) -> [[String: JSONValue]] {
    var latest: [Int: (index: Int, update: [String: JSONValue])] = [:]
    var unmarked: [(index: Int, update: [String: JSONValue])] = []
    var lastNotes: [Int: (index: Int, update: [String: JSONValue])] = [:]
    var order: [Int] = []
    for (index, update) in updates.enumerated() {
        guard let id = update["id"]?.wholeNumberValue, update["id"]?.numberValue != nil else {
            unmarked.append((index, update))
            continue
        }
        if update.string("status")?.isEmpty == false {
            if latest[id] == nil { order.append(id) }
            latest[id] = (index, update)
        }
        if update.string("notes")?.isEmpty == false { lastNotes[id] = (index, update) }
    }
    var marked: [(index: Int, update: [String: JSONValue])] = []
    for id in order {
        guard let entry = latest[id] else { continue }
        guard let note = lastNotes[id] else {
            marked.append(entry)
            continue
        }
        var update = entry.update
        update["notes"] = note.update["notes"]
        marked.append((max(entry.index, note.index), update))
    }
    return (marked + unmarked).sorted { $0.index < $1.index }.map(\.update)
}

private let touchByStatus: [String: TaskTouch.Change] = [
    "done": .done, "cancelled": .cancelled, "in_progress": .started,
]

private func appendTouches(_ tasks: [[String: JSONValue]], legacy: Bool) -> [TaskTouch] {
    tasks.map { task in
        let description =
            task.string("description") ?? task.string("title") ?? (legacy ? task.string("prompt") : nil)
        return TaskTouch(change: .added, description: description, id: nil, note: nil)
    }
}

private func updateTouches(_ raw: JSONValue?, _ updates: [[String: JSONValue]]) -> [TaskTouch] {
    let state = taskSnapshot(raw)
    var touches: [TaskTouch] = []
    var touchedIds = Set<Int>()
    var completedAny = false
    for update in updates {
        guard let change = touchByStatus[update.string("status") ?? ""] else { continue }
        let id = update["id"]?.wholeNumberValue
        let stateTask = id.flatMap { id in state?.first { $0.id == id } }
        if let id { touchedIds.insert(id) }
        // A false marker is a reassertion carrying notes, not news.
        if change == .started && stateTask?.started == false { continue }
        if (change == .done || change == .cancelled) && stateTask?.settled == false { continue }
        if change == .done || change == .cancelled { completedAny = true }
        touches.append(
            TaskTouch(
                change: change, description: stateTask.map(\.description).flatMap(\.nonEmpty), id: id,
                note: update.string("notes")?.nonEmpty))
    }
    // The daemon may advance another task to in_progress as a side effect of
    // completing one; that task is found in the returned state.
    if let state, completedAny {
        let current = state.filter { $0.status == "in_progress" }
        let started =
            current.contains { $0.started != nil }
            ? current.first { $0.started == true && !touchedIds.contains($0.id) }
            : state.first { $0.status == "in_progress" && !touchedIds.contains($0.id) }
        if let started {
            touches.append(TaskTouch(change: .started, description: started.description.nonEmpty, id: started.id))
        }
    }
    return touches
}

/// What a task_list call did, in order, or nil when it changed no task's
/// status (a view, a malformed call, a reopen, a notes-only touch).
public func taskListTouches(argumentsJSON: String?, raw: JSONValue?) -> [TaskTouch]? {
    let args = parseArguments(argumentsJSON)
    let action = args.string("action") ?? ""
    if action == "append" {
        let tasks = objectArray(args["tasks"])
        return tasks.isEmpty ? nil : appendTouches(tasks, legacy: true)
    }
    if action == "update" {
        let updates = finalUpdates(objectArray(args["updates"]))
        return updates.isEmpty ? nil : updateTouches(raw, updates)
    }
    guard action.isEmpty else { return nil }
    let adds = objectArray(args["add"])
    let updates = finalUpdates(objectArray(args["update"]))
    if adds.isEmpty && updates.isEmpty { return nil }
    return appendTouches(adds, legacy: false) + updateTouches(raw, updates)
}

// MARK: - jobs

/// A job's status as every job surface reads it: the supervised command's own
/// outcome is named apart from the job system's statuses.
public enum JobOutcome: Hashable, Sendable {
    case commandFailed
    case commandKilled
    /// Any other status, as the daemon wrote it.
    case other(String)

    /// Includes legacy "failed" records whose reason names the command's
    /// outcome.
    public init(status: String, reason: String?) {
        switch status {
        case "command_exited_nonzero": self = .commandFailed
        case "command_killed": self = .commandKilled
        case "failed":
            let reason = reason?.trimmed ?? ""
            if reason == "exit_nonzero" {
                self = .commandFailed
            } else if reason.hasPrefix("killed_by_signal") {
                self = .commandKilled
            } else {
                self = .other(status)
            }
        default: self = .other(status)
        }
    }
}

/// The job a call named: `target`, or job_id in the retired job_read_output.
func namedJob(_ args: [String: JSONValue]) -> String? {
    args.string("target") ?? args.string("job_id")
}

/// The leading "[...]" footer a job_stop result opens with.
private let stopFooter = try! NSRegularExpression(pattern: #"^\[([^\]\n]*)\]"#)

/// The status a job_stop result's footer reports, and the reason beside it
/// unless that reason is a "was ..." phrase.
func jobStopStatus(_ output: String?) -> JobOutcome? {
    let output = output ?? ""
    let segments = stopFooter.firstMatch(in: output)?.group(1, in: output)?.components(separatedBy: " · ") ?? []
    guard segments.count > 1, !segments[1].isEmpty else { return nil }
    let reason = segments.count > 3 && !segments[3].hasPrefix("was ") ? segments[3] : nil
    return JobOutcome(status: segments[1], reason: reason)
}

// MARK: - job_watch

/// The result fields that mark job_watch raw state as one this build reads.
private let watchResultFields = [
    "watching", "watches", "recent_watches", "watch_id", "source", "after_seconds", "repeat_seconds",
    "output_match", "events", "event_filter", "every", "progress_interval_ms", "note", "deliveries", "created_at",
    "end_reason", "ended_at", "terminal_catchup", "fired", "status", "replaced_existing",
]

/// Whether job_watch raw state is a shape the producer writes.
func isRecognizedWatchResult(_ raw: [String: JSONValue]) -> Bool {
    watchResultFields.contains { raw[$0] != nil }
}

/// The operation a job_watch step ran: the call's own operation argument,
/// else what the result's shape says it was. "" when neither says.
func jobWatchOperation(_ args: [String: JSONValue], raw: [String: JSONValue]?) -> String {
    if let operation = args.string("operation"), !operation.isEmpty { return operation }
    guard let raw else { return "" }
    if raw["watches"]?.arrayElements != nil || raw["recent_watches"]?.arrayElements != nil { return "list" }
    if raw["deliveries"]?.numberValue != nil || raw["created_at"]?.stringValue != nil
        || raw["end_reason"]?.stringValue != nil
    {
        return "inspect"
    }
    // A terminal catch-up carries watch_id and watching:false too, so it is
    // read before the clear fallback.
    if raw["terminal_catchup"]?.boolValue == true { return "create" }
    // A clear needs a create/clear marker beyond watching:false and watch_id;
    // an inspect that found nothing has exactly that shape.
    if raw["watching"]?.boolValue == false, raw["watch_id"]?.stringValue != nil {
        return raw["replaced_existing"] != nil || raw["fired"] != nil ? "clear" : "inspect"
    }
    if raw["watching"]?.boolValue == true || raw["note"]?.stringValue != nil || raw["output_match"]?.stringValue != nil {
        return "create"
    }
    return ""
}
