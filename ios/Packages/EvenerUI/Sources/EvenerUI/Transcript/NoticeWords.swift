import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import Foundation
import SwiftUI

// The words for the transcript's notices: system events, steers from the
// daemon, and the notifications a delegate, a job or a watch delivers.

/// What a notice's caption says, and the text it folds, if any.
struct NoticeWords {
    var caption: Text
    /// A path or a name the caption ends with, set in SF Mono.
    var target: String?
    /// Text the caption opens to when tapped.
    var folded: String?
    /// The notice's own words, shown under the caption without a tap: what
    /// a parent agent said.
    var body: String?

    /// Whether the folded text is a command's own output, set as code.
    var foldedIsLiteral = false
    /// The notice's whole text when the caption is that text, too long for
    /// one line: folded, the line shows its first words; open, the line
    /// itself shows the rest, with nothing under it.
    var wholeText: String?
    var opensInPlace: Bool { wholeText != nil }
    /// Whether the folded text is notes an agent wrote for an agent, set in
    /// the agent's face.
    var foldedIsAgentNotes = false
    /// The status mark in the column ahead of the words: the failed mark on
    /// a hook that failed, whether or not it printed anything to open.
    var mark: Signal?

    /// Whether the notice has anything to open.
    var opens: Bool { folded != nil || opensInPlace }

    init(_ notice: Notice) {
        // Read once per notice: a folded text can be a whole system prompt.
        let foldedText = notice.foldedText
        switch notice.origin {
        case .system: self = Self.system(notice, folding: foldedText)
        case .steering: self = Self.steering(notice)
        }
        if !opensInPlace { folded = foldedText }
        foldedIsLiteral = notice.foldedIsLiteral
        foldedIsAgentNotes = notice.labelledSteeringKind == .noteHandoff
        mark = notice.failedHook ? .failed : nil
    }

    private init(caption: Text, target: String? = nil, body: String? = nil, wholeText: String? = nil) {
        self.caption = caption
        self.target = target
        self.body = body
        self.wholeText = wholeText
    }

    /// - Parameter folded: the notice's `foldedText`.
    private static func system(_ notice: Notice, folding folded: String?) -> NoticeWords {
        switch notice.event {
        case .pluginLoaded(let name, let text):
            if let name {
                return NoticeWords(caption: Text("Loaded the plugin \(name)", comment: "Transcript caption. The placeholder is a plugin's name."))
            }
            if let text { return NoticeWords(caption: Text(verbatim: text)) }
            return NoticeWords(caption: Text("Loaded a plugin", comment: "Transcript caption: a plugin with no name loaded."))
        case .contextCompacted(let before, let after, _, _):
            guard before > 0, after > 0 else {
                return NoticeWords(caption: Text("Context compacted", comment: "Transcript caption: the agent's context was compacted."))
            }
            return NoticeWords(
                caption: Text(
                    "Context compacted · \(tokens(before)) to \(tokens(after)) tokens",
                    comment: "Transcript caption. The placeholders are token counts before and after, like 48K and 12K."))
        case .contextCompactedText(let text):
            if let text { return NoticeWords(caption: Text(verbatim: text.trimmingCharacters(in: .whitespacesAndNewlines))) }
            return NoticeWords(caption: Text("Context compacted", comment: "Transcript caption: the agent's context was compacted."))
        case .approvalDecision(let decision):
            let caption =
                decision.approved
                ? Text("Allowed once: \(toolNameWords(decision.tool))", comment: "Transcript caption. The placeholder is a tool's name, like write file.")
                : Text("Denied: \(toolNameWords(decision.tool))", comment: "Transcript caption. The placeholder is a tool's name, like write file.")
            return NoticeWords(caption: caption, target: decision.deniedPath.isEmpty ? nil : decision.deniedPath)
        case .quietYield(let label, _):
            let caption = label.map { Text(MarkdownLinks.inline($0)) } ?? Text("Waiting quietly", comment: "Transcript caption: the agent yielded without a message.")
            return NoticeWords(caption: caption)
        case .compactionSummary:
            return NoticeWords(
                caption: Text("Summary of the earlier conversation", comment: "Transcript caption that opens to a compaction's summary."))
        case .notesContext:
            return NoticeWords(
                caption: Text("Notes given to the agent", comment: "Transcript caption that opens to the shared notes the agent was shown."))
        case .memoryContext:
            return NoticeWords(
                caption: Text("Memory refreshed", comment: "Transcript caption that opens to the memory the agent was shown."))
        case .attentionWarning(let warning):
            return NoticeWords(caption: Text(verbatim: warning.message))
        case .other(let kind, let text):
            if notice.failedHook {
                return NoticeWords(
                    caption: Text("A hook failed", comment: "Transcript caption: a hook exited with a failure status. Its raw detail opens behind it.")
                        .foregroundStyle(Signal.failed.ink))
            }
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            let opensInItsLine = notice.opensInItsLine(folding: folded)
            // A long prompt or environment is named, and its text opens
            // under the name (`Notice.opensInItsLine(folding:)`).
            if trimmed.isEmpty || (folded != nil && !opensInItsLine) {
                return NoticeWords(caption: eventKind(kind))
            }
            // Any other notice is its own words, whatever their length:
            // long ones fold behind their first words.
            return NoticeWords(caption: Text(verbatim: trimmed), wholeText: opensInItsLine ? trimmed : nil)
        case nil:
            // An informational warning.
            return NoticeWords(caption: Text(verbatim: notice.text))
        }
    }

    private static func steering(_ notice: Notice) -> NoticeWords {
        let text = notice.text.trimmingCharacters(in: .whitespacesAndNewlines)
        if notice.fromParent {
            return NoticeWords(
                caption: Text("From the parent agent", comment: "Transcript caption over a message the session's parent agent sent it."),
                body: text)
        }
        let caption =
            notice.labelledSteeringKind.map(steeringKind)
            ?? Text("Note to the agent", comment: "Transcript caption over a note the system gave the agent.")
        return NoticeWords(caption: caption)
    }

    private static func tokens(_ count: Double) -> String {
        Int(count).formatted(.number.notation(.compactName))
    }

    private static func eventKind(_ kind: ThreadItemEventKind?) -> Text {
        switch kind ?? ThreadItemEventKind(rawValue: "") {
        case .interrupted: Text("Interrupted", comment: "Transcript caption: the turn was interrupted.")
        case .modelSwitch: Text("Model changed", comment: "Transcript caption: the session's model changed.")
        case .goalEnded: Text("Goal ended", comment: "Transcript caption: the session's goal ended.")
        case .skillActivated: Text("Skill activated", comment: "Transcript caption: the agent activated a skill.")
        case .hookCompleted: Text("Hook ran", comment: "Transcript caption: a hook ran.")
        case .forkSummary: Text("Forked from another session", comment: "Transcript caption: this session began as a fork.")
        case .toolRepair: Text("Tool call repaired", comment: "Transcript caption: a malformed tool call was repaired.")
        case .loopDetection: Text("Loop detected", comment: "Transcript caption: the agent was repeating itself.")
        case .turnLimit: Text("Turn limit reached", comment: "Transcript caption: the turn hit its round limit.")
        case .error: Text("Error", comment: "Transcript caption: an error event.")
        default: Text("System notice", comment: "Transcript caption over a system event of a kind this version does not name.")
        }
    }

    private static func steeringKind(_ kind: SteeringKind) -> Text {
        switch kind {
        case .interrupted, .interruptedSalvage: Text("Interrupted", comment: "Transcript caption: the turn was interrupted.")
        case .hookContext, .precompactHook: Text("A hook added context", comment: "Transcript caption: a hook gave the agent context.")
        case .compactNudge: Text("Asked to compact its context", comment: "Transcript caption: the agent was nudged to compact.")
        case .imageDescription: Text("Image described", comment: "Transcript caption: an image was described for the agent.")
        case .noToolCalls: Text("Reminded to keep working", comment: "Transcript caption: the agent stopped without calling a tool and was reminded.")
        case .loopDetected: Text("Loop detected", comment: "Transcript caption: the agent was repeating itself.")
        case .tasksDone: Text("All tasks done", comment: "Transcript caption: the agent's task list is complete.")
        case .taskInactive: Text("No task in progress", comment: "Transcript caption: the agent has no task in progress.")
        case .noteHandoff: Text("Notes handed over", comment: "Transcript caption: notes were handed to the agent.")
        case .goalObjective: Text("Goal restated", comment: "Transcript caption: the session's goal was restated to the agent.")
        case .transcriptPointer: Text("Pointed to an earlier transcript", comment: "Transcript caption: the agent was pointed at an earlier transcript.")
        case .providerFailure: Text("The model provider failed", comment: "Transcript caption: a model provider call failed.")
        case .sessionMessage: Text("Message from another session", comment: "Transcript caption over a message another session sent this one, when its sender cannot be read.")
        case .delegateNudge: Text("Reminded of its agents", comment: "Transcript caption: the agent was reminded of its delegates.")
        default: Text("Note to the agent", comment: "Transcript caption over a note the system gave the agent.")
        }
    }
}

/// What happened, as a notification's row says it before the name of what
/// it happened to, and the signal it shows in.
struct NotificationWords {
    var event: Text
    /// Nil for one with no color.
    var signal: Signal?

    init(_ notification: SteeringNotification) {
        event = Self.event(notification)
        signal =
            switch notification.tone {
            case .error: .failed
            case .warning: .needsYou
            case .success, .neutral: nil
            }
    }

    private static func event(_ notification: SteeringNotification) -> Text {
        switch notification.headline {
        case .delegateQuiet:
            if let silence = notification.quiet?.silence {
                return Text("Agent quiet for \(silence)", comment: "A delegate's row: it has been silent this long. The placeholder is a duration like 5m.")
            }
            return Text("Agent quiet", comment: "A delegate's row: it has been silent for a while.")
        case .delegateUpdate, .delegateOutcome(nil):
            return Text("Agent reported", comment: "A delegate's row: it reported.")
        case .delegateOutcome(.completed): return Text("Agent finished", comment: "A delegate's row: it finished.")
        case .delegateOutcome(.failed): return Text("Agent failed", comment: "A delegate's row: it failed.")
        case .delegateOutcome(.stopped): return Text("Agent stopped", comment: "A delegate's row: it was stopped.")
        case .delegateStatus(let status):
            guard let status, !status.isEmpty else { return Text("Agent reported", comment: "A delegate's row: it reported.") }
            if status == "completed" || status == "done" { return Text("Agent finished", comment: "A delegate's row: it finished.") }
            return Text("Agent \(toolNameWords(status))", comment: "A delegate's row. The placeholder is the status it reported, like completed.")
        case .watchDelivered: return Text("Watch delivered", comment: "A watch's row: it delivered.")
        case .longRunningJobs: return Text("Jobs still running", comment: "A row: background jobs have been running a long time.")
        case .watchEnded: return Text("Watch ended", comment: "A watch's row: it ended.")
        case .watchAutoCleared: return Text("Watch cleared", comment: "A watch's row: it was cleared automatically.")
        case .watchDeliveryFailed: return Text("Watch delivery failed", comment: "A watch's row: it could not deliver.")
        case .outputMatched: return Text("Watch matched", comment: "A watch's row: the output it watches matched its rule.")
        case .watchProgress: return Text("Watch update", comment: "A watch's row: a periodic update.")
        case .timerFired: return Text("Timer fired", comment: "A watch's row: its timer fired.")
        case .watchEvent(_, let event):
            return Text("Watch saw \(toolNameWords(event))", comment: "A watch's row. The placeholder is the event it saw, like exited.")
        case .watchFired, .watchTriggered: return Text("Watch fired", comment: "A watch's row: it fired.")
        case .jobEnded(.commandFailed):
            if let code = notification.exitCode {
                return Text("Job failed · exit \(code)", comment: "A job's row. The placeholder is the command's exit status.")
            }
            return Text("Job failed", comment: "A job's row: it failed.")
        case .jobEnded(.commandKilled): return Text("Job killed", comment: "A job's row: its command was killed.")
        case .jobEnded(.other(let status)):
            if status == "completed" || status == "done" { return Text("Job finished", comment: "A job's row: it finished.") }
            return Text("Job \(toolNameWords(status))", comment: "A job's row. The placeholder is the status it ended in, like cancelled.")
        case .jobEnded(nil): return Text("Job ended", comment: "A job's row: it ended, and how is not known.")
        case .sessionMessage:
            if notification.name != nil {
                return Text("Message from", comment: "A transcript row over a message another session sent, before that session's name.")
            }
            return Text("Message from another session", comment: "A transcript row over a message another session sent, when the session has no name.")
        case .observerCallback: return Text("Callback", comment: "A row: an observer's callback arrived.")
        }
    }
}
