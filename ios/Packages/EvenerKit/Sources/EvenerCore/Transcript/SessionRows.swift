import AppWireTypes
import Foundation

// The conversation's rows as the screen shows them. Ported from
// mobile-native/src/session/transcriptRows.ts (sessionRows, runSummary,
// timeMarker), transcriptPresentation.ts's member unrolling, and
// timeline.ts's run row:
// - consecutive steps fold into one run, never across a turn change;
// - the step in progress and a live thought are left to the liveness line;
// - a question still waiting is left to the question dock;
// - a time marker introduces the first turn (once no older history is left
//   to load), a turn that starts after ten quiet minutes, and a new day.

/// A turn that starts this long after the one before it gets a time marker.
public let timeMarkerGap: TimeInterval = 10 * 60

/// A subagent and a question are rows of their own, never steps or ordinary
/// actions.
let ownRowToolNames: Set<String> = ["delegate", "ask_user"]

/// The label the reference reads a step's tool by: its name, else its
/// intent, else the generic tool; an unknown item is the generic activity.
private func stepLabel(_ activity: Activity) -> String {
    switch activity.family {
    case .tool: activity.toolName ?? activity.intent ?? "Tool"
    case .reasoning: "Reasoning"
    case .unknown: "Activity"
    }
}

private func isStep(_ row: TranscriptRow) -> Bool {
    guard case .activity(let activity) = row.content else { return false }
    return activity.family != .reasoning && !ownRowToolNames.contains(stepLabel(activity))
}

/// Lower detail levels keep ongoing work in the dock. Expanded calls and
/// thoughts also belong in the transcript when their details are visible.
private func inLivenessLine(_ row: TranscriptRow, verbosity: TranscriptVerbosity) -> Bool {
    guard case .activity(let activity) = row.content else { return false }
    if activity.family == .tool && verbosity.expandsTools { return false }
    if activity.family == .reasoning && (verbosity.vector.reasoning || verbosity.vector.thinkingOpenByDefault) { return false }
    return activity.state == .running && !ownRowToolNames.contains(stepLabel(activity))
}

extension TranscriptRows {
    /// The rows the conversation shows, from `timeline`'s rows: clustered
    /// activities unrolled with each member's images beside it, then steps
    /// folded into runs, the liveness line's rows and open questions left
    /// out, and time markers added. `olderToLoad` says older history is still
    /// to load above, so the first loaded turn gets no marker yet.
    /// `calendar` decides where a day starts.
    public static func session(
        _ rows: [TranscriptRow], turns: [TurnModel], olderToLoad: Bool = false, calendar: Calendar,
        verbosity: TranscriptVerbosity = .tools
    ) -> [TranscriptRow] {
        let byId = Dictionary(turns.map { ($0.id, $0) }, uniquingKeysWith: { _, last in last })
        var out: [TranscriptRow] = []
        // The run still growing, held apart from `out` so each step appends
        // in place; it is written to `out` when something else follows.
        var open: (row: TranscriptRow, run: Run)?
        func closeRun() {
            guard var closed = open else { return }
            closed.row.content = .run(closed.run)
            out.append(closed.row)
            open = nil
        }
        var lastTurn: String?
        var marked = Set<String>()
        // A step the liveness line holds that will open the next run: parallel
        // calls can finish out of order, and the run must already carry the
        // key it keeps once that step joins it.
        var heldLead: TranscriptRow?
        for row in unrolled(rows) {
            if case .question = row.content { continue }
            if inLivenessLine(row, verbosity: verbosity) {
                if !isStep(row) {
                    // A live thought ends the run once it settles.
                    heldLead = nil
                } else if heldLead == nil, open == nil || row.turnId != lastTurn {
                    heldLead = row
                }
                continue
            }
            if let turnId = row.turnId, turnId != lastTurn {
                // A run never spans a turn change, marked or not.
                closeRun()
                // One turn can own rows another turn's row sits between, so a
                // turn is marked at most once.
                if marked.insert(turnId).inserted {
                    let firstLoadedTurn = lastTurn == nil
                    if !(olderToLoad && firstLoadedTurn),
                        let marker = timeMarker(byId: byId, turnId: turnId, previousId: lastTurn, calendar: calendar)
                    {
                        out.append(marker)
                    }
                }
                lastTurn = turnId
            }
            if isStep(row) {
                if open != nil {
                    open?.run.steps.append(row)
                } else {
                    let lead = heldLead.flatMap { $0.turnId == row.turnId ? $0 : nil } ?? row
                    heldLead = nil
                    let run = Run(steps: [row], key: runKey(lead))
                    open = (
                        TranscriptRow(
                            id: "run:\(row.id)", content: .run(run), transcriptKey: row.transcriptKey,
                            position: row.position, turnId: row.turnId),
                        run
                    )
                }
                continue
            }
            if case .attachments(let attachments) = row.content, open != nil,
                let owner = open?.run.steps.firstIndex(where: {
                    ($0.transcriptKey ?? $0.id) == attachments.sourceTranscriptKey
                }),
                case .activity(var step) = open?.run.steps[owner].content
            {
                step.images += attachments.images
                open?.run.steps[owner].content = .activity(step)
                continue
            }
            closeRun()
            heldLead = nil
            out.append(row)
        }
        closeRun()
        return out
    }

    /// Clustered activities as their members, each followed by the images it
    /// produced.
    static func unrolled(_ rows: [TranscriptRow]) -> [TranscriptRow] {
        var memberKeys = Set<String>()
        for row in rows {
            guard case .activity(let activity) = row.content else { continue }
            for member in activity.members ?? [] { memberKeys.insert(member.transcriptKey ?? member.id) }
        }
        var attachmentsByMember: [String: [TranscriptRow]] = [:]
        for row in rows {
            guard case .attachments(let attachments) = row.content, let key = attachments.sourceTranscriptKey,
                memberKeys.contains(key)
            else { continue }
            attachmentsByMember[key, default: []].append(row)
        }
        var out: [TranscriptRow] = []
        for row in rows {
            if case .activity(let activity) = row.content, let members = activity.members, !members.isEmpty {
                for member in members {
                    out.append(member)
                    out += attachmentsByMember[member.transcriptKey ?? member.id] ?? []
                }
            } else if case .attachments(let attachments) = row.content, let key = attachments.sourceTranscriptKey,
                attachmentsByMember[key] != nil
            {
                continue
            } else {
                out.append(row)
            }
        }
        return out
    }

    /// The run still growing: the last run of the turn in progress.
    public static func liveRunID(_ rows: [TranscriptRow], activeTurnId: String?) -> String? {
        guard let activeTurnId else { return nil }
        return rows.last { row in
            if case .run = row.content { return row.turnId == activeTurnId }
            return false
        }?.id
    }
}

/// A run's key from its first step: the step's own key, else the run's
/// identity.
private func runKey(_ lead: TranscriptRow) -> String {
    if case .activity(let step) = lead.content, let key = step.key { return key }
    return lead.transcriptKey ?? "run:\(lead.id)"
}

private func timeMarker(
    byId: [String: TurnModel], turnId: String, previousId: String?, calendar: Calendar
) -> TranscriptRow? {
    guard let start = byId[turnId]?.startedAt else { return nil }
    let previous = previousId.flatMap { byId[$0] }
    let previousEnd = previous?.completedAt ?? previous?.startedAt
    let show =
        previousEnd.map { end in
            start.timeIntervalSince(end) >= timeMarkerGap || !calendar.isDate(start, inSameDayAs: end)
        } ?? true
    guard show else { return nil }
    return TranscriptRow(id: "time:\(turnId)", content: .time(start), transcriptKey: nil, position: nil, turnId: turnId)
}

// MARK: - Run summaries

/// What a run did, part by part: one part per family, except that each plain
/// tool, and each MCP server's tools together, get their own.
public struct RunSummary: Hashable, Sendable {
    public var steps: Int
    /// From the first step's start to the last step's end, only when every
    /// step carries both times.
    public var duration: TimeInterval?
    public var parts: [RunPart]
    public var failed: Int

    public init(steps rows: [TranscriptRow]) {
        let activities = rows.compactMap { row -> Activity? in
            if case .activity(let activity) = row.content { return activity }
            return nil
        }
        var parts: [RunPart] = []
        var indexByKey: [String: Int] = [:]
        var failed = 0
        for step in activities {
            let label = stepLabel(step)
            let family = toolFamily(label)
            let key = family == .tool ? "tool:\(toolNameWords(label))" : family.rawValue
            let index: Int
            if let existing = indexByKey[key] {
                index = existing
            } else {
                index = parts.count
                indexByKey[key] = index
                // The label stands in for a missing name only to group steps;
                // it is an intent or a placeholder, never a tool's name.
                parts.append(RunPart(key: key, family: family, toolName: family == .tool ? step.toolName : nil))
            }
            parts[index].count += 1
            if step.state == .failed {
                parts[index].failed += 1
                failed += 1
            }
            let args = parseArguments(step.item.argumentsJSON)
            if family == .tasks && taskListChanges(args) { parts[index].changedTasks = true }
            if family == .memory && isMemoryMutation(label) { parts[index].memoryChanges += 1 }
            // A call whose questions do not parse still asked one.
            if case .askUser(let headers) = step.summary { parts[index].questions += headers?.count ?? 1 }
            if family == .shell || family == .skill || family == .mcp {
                if let name = namedBy(family, step: step, label: label) {
                    parts[index].names.insert(name)
                } else {
                    parts[index].unnamed += 1
                }
            }
        }
        self.steps = activities.count
        self.parts = parts
        self.failed = failed
        let starts = activities.map(\.startedAt)
        let ends = activities.map(\.completedAt)
        if !activities.isEmpty, starts.allSatisfy({ $0 != nil }), ends.allSatisfy({ $0 != nil }),
            let first = starts.compactMap({ $0 }).min(), let last = ends.compactMap({ $0 }).max()
        {
            self.duration = last.timeIntervalSince(first)
        } else {
            self.duration = nil
        }
    }
}

/// One part of a run's summary.
public struct RunPart: Hashable, Sendable {
    /// The part's identity while the run grows.
    public var key: String
    public var family: ToolFamily
    /// For a plain tool's part, the tool it counts; nil when its steps name
    /// no tool.
    public var toolName: String?
    /// How many of the run's steps the part holds.
    public var count: Int = 0
    /// How many of them failed.
    public var failed: Int = 0
    /// For a task-list part, whether a step changed the list.
    public var changedTasks: Bool = false
    /// For a memory part, how many steps changed memory.
    public var memoryChanges: Int = 0
    /// For a question part, how many questions its calls asked.
    public var questions: Int = 0
    /// The programs a shell part ran, the skills a skill part used, or the
    /// servers an MCP part's tools are on.
    var names: Set<String> = []
    var unnamed: Int = 0

    /// The one program, skill or MCP server every step names, when they all
    /// name the same one.
    public var name: String? {
        names.count == 1 && unnamed == 0 ? names.first : nil
    }
}

private let subcommandWord = transcriptPattern(#"^[a-z][\w-]*$"#, options: .caseInsensitive)

/// "go test ./agent/..." runs "go test"; "ls -la" runs "ls".
func programOf(_ command: String?) -> String? {
    let words = (command ?? "").trimmed.split(whereSeparator: \.isWhitespace).map(String.init)
    guard let first = words.first else { return nil }
    if words.count > 1, subcommandWord.matches(words[1]) {
        return "\(first) \(words[1])"
    }
    return first
}

private func namedBy(_ family: ToolFamily, step: Activity, label: String) -> String? {
    switch family {
    case .shell:
        if case .shell(let command) = step.summary { return programOf(command) }
        return nil
    case .skill:
        let args = parseArguments(step.item.argumentsJSON)
        return (args.string("skill_name") ?? args.string("name"))?.nonEmpty
    case .mcp:
        return MCPToolName(label)?.server
    default:
        return nil
    }
}
