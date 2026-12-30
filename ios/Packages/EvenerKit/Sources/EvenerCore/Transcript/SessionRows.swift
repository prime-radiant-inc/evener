// The conversation's rows as the screen shows them. Ported from
// mobile-native/src/session/transcriptRows.ts (sessionRows),
// transcriptPresentation.ts's member unrolling, and
// timeline.ts's run row:
// - consecutive steps fold into one run, never across a turn change;
// - a live thought and an unknown item in progress are left to the liveness
//   line; a call in progress is listed from its start;
// - a question still waiting is left to the question dock.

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

/// Lower detail levels keep an ongoing thought or unknown item in the dock;
/// a thought belongs in the transcript when its details are visible. A tool
/// call is listed in its stretch from its start, at every level.
private func inLivenessLine(_ row: TranscriptRow, verbosity: TranscriptVerbosity) -> Bool {
    guard case .activity(let activity) = row.content else { return false }
    if activity.family == .tool { return false }
    if activity.family == .reasoning && (verbosity.vector.reasoning || verbosity.vector.thinkingOpenByDefault) { return false }
    return activity.state == .running && !ownRowToolNames.contains(stepLabel(activity))
}

extension TranscriptRows {
    /// The rows the conversation shows, from `timeline`'s rows: clustered
    /// activities unrolled with each member's images beside it, then steps
    /// folded into runs, the liveness line's rows and open questions left
    /// out. Each step keeps its own timestamp.
    public static func session(
        _ rows: [TranscriptRow], verbosity: TranscriptVerbosity = .tools
    ) -> [TranscriptRow] {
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
                closeRun()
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
