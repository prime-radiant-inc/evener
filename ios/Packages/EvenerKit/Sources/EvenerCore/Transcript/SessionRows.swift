import AppWireTypes
import Foundation

// The conversation's rows as the screen shows them. Ported from
// mobile-native/src/session/transcriptRows.ts (sessionRows, timeMarker),
// transcriptPresentation.ts's member unrolling, and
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
                        let marker = timeMarker(byId: byId, turnId: turnId, previousId: lastTurn, calendar: calendar),
                        marker.startsDay || !joinsActionStretch(out.last, verbosity: verbosity)
                            || !joinsActionStretch(row, verbosity: verbosity)
                    {
                        out.append(marker.row)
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
                            position: row.position, turnId: row.turnId, timestamp: row.timestamp),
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

}

/// A run's key from its first step: the step's own key, else the run's
/// identity.
private func runKey(_ lead: TranscriptRow) -> String {
    if case .activity(let step) = lead.content, let key = step.key { return key }
    return lead.transcriptKey ?? "run:\(lead.id)"
}

private func timeMarker(
    byId: [String: TurnModel], turnId: String, previousId: String?, calendar: Calendar
) -> (row: TranscriptRow, startsDay: Bool)? {
    guard let start = byId[turnId]?.startedAt else { return nil }
    let previous = previousId.flatMap { byId[$0] }
    let previousEnd = previous?.completedAt ?? previous?.startedAt
    let startsDay = previousEnd.map { !calendar.isDate(start, inSameDayAs: $0) } ?? true
    let show = startsDay || previousEnd.map { start.timeIntervalSince($0) >= timeMarkerGap } ?? true
    guard show else { return nil }
    return (
        TranscriptRow(id: "time:\(turnId)", content: .time(start), transcriptKey: nil, position: nil, turnId: turnId),
        startsDay
    )
}

/// Whether a row continues a stretch of ordinary calls and thoughts, so a
/// quiet gap between turns needs no clock.
private func joinsActionStretch(_ row: TranscriptRow?, verbosity: TranscriptVerbosity) -> Bool {
    guard verbosity.arrangesActionGroups, let row else { return false }
    if case .run(let run) = row.content {
        guard let last = run.steps.last else { return false }
        return last.isThought || last.isOrdinaryAction
    }
    return row.isThought || row.isOrdinaryAction
}
