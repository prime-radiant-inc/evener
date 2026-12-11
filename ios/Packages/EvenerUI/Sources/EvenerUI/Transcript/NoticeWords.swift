import AppWireTypes
import EvenerCore
import EvenerDesign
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

    init(_ notice: Notice) {
        switch notice.origin {
        case .system: self = Self.system(notice)
        case .steering: self = Self.steering(notice)
        }
    }

    private init(caption: Text, target: String? = nil, folded: String? = nil, body: String? = nil) {
        self.caption = caption
        self.target = target
        self.folded = folded
        self.body = body
    }

    private static func system(_ notice: Notice) -> NoticeWords {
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
        case .quietYield(let label, let commentary):
            let caption = label.map { Text(verbatim: $0) } ?? Text("Waiting quietly", comment: "Transcript caption: the agent yielded without a message.")
            return NoticeWords(caption: caption, folded: commentary)
        case .compactionSummary(let markdown):
            return NoticeWords(
                caption: Text("Summary of the earlier conversation", comment: "Transcript caption that opens to a compaction's summary."),
                folded: markdown)
        case .notesContext(let text):
            return NoticeWords(
                caption: Text("Notes given to the agent", comment: "Transcript caption that opens to the shared notes the agent was shown."),
                folded: text)
        case .memoryContext(let text, _):
            return NoticeWords(
                caption: Text("Memory refreshed", comment: "Transcript caption that opens to the memory the agent was shown."),
                folded: text)
        case .attentionWarning(let warning):
            return NoticeWords(caption: Text(verbatim: warning.message), folded: warning.hint)
        case .other(let kind, let text):
            let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty, !trimmed.contains("\n"), trimmed.count <= 140 {
                return NoticeWords(caption: Text(verbatim: trimmed))
            }
            // Long text is the agent's to read; the caption names it and
            // the text opens behind it.
            return NoticeWords(caption: eventKind(kind), folded: trimmed.isEmpty ? nil : trimmed)
        case nil:
            // An informational warning.
            return NoticeWords(caption: Text(verbatim: notice.text), folded: notice.hint)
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
        return NoticeWords(caption: caption, folded: text.isEmpty ? nil : text)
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
        case .delegateNudge: Text("Reminded of its agents", comment: "Transcript caption: the agent was reminded of its delegates.")
        default: Text("Note to the agent", comment: "Transcript caption over a note the system gave the agent.")
        }
    }
}

/// What a notification's row says.
struct NotificationWords {
    /// What kind of thing reported: its glyph.
    var symbol: String
    /// Who or what the card is about: a delegate's name, a job's purpose.
    var title: String
    /// What happened to it, in a word or two.
    var outcome: Text
    /// The signal the outcome shows in; nil for one with no color.
    var signal: Signal?
    var body: String?
    /// Output, set in SF Mono.
    var excerpt: String?
    var concerns: [String]
    var match: WatchMatch?
    /// What a watch's progress update or output match is about: what the
    /// job runs, or this session. Nil for every other notification.
    var subject: String?

    struct WatchMatch {
        let text: String?
        let excerpt: String?
        let note: String?
        let message: String?
    }

    /// `watchedJob` is what the job a watch's notification names runs, when
    /// the session's activity knows; the card says it in place of the id.
    init(_ notification: SteeringNotification, watchedJob: String? = nil) {
        switch notification.source {
        case .delegate:
            symbol = "person.2"
            title = notification.name ?? notification.description
                ?? String(localized: "Agent", comment: "Title of a delegate's report card when the delegate has no name.")
        case .job:
            symbol = "terminal"
            title = notification.description ?? notification.intent ?? notification.jobId
                ?? String(localized: "Job", comment: "Title of a job's outcome card when nothing names the job.")
        case .watch, .watchSend, .observerCallback:
            symbol = "eye"
            title = notification.description ?? notification.intent
                ?? String(localized: "Watch", comment: "Title of a watch's delivery card.")
        }
        outcome = Self.outcome(notification, watchedJob: watchedJob)
        signal =
            switch notification.tone {
            case .error: .failed
            case .warning: .needsYou
            case .success, .neutral: nil
            }
        body = Self.body(notification)
        let output = notification.excerpt.trimmingCharacters(in: .whitespacesAndNewlines)
        excerpt = output.isEmpty || output == body ? nil : output
        concerns = notification.concerns
        switch notification.headline {
        case .watchProgress(let job?):
            subject = notification.intent ?? notification.description
                ?? Self.job(job, watchedJob: watchedJob).capitalizedSentence
            // A watch with no name of its own is named by its job.
            if notification.description == nil, notification.intent == nil, let subject { title = subject }
        case .outputMatched(let job):
            subject = notification.intent ?? notification.description ?? watchedJob
                ?? (job == "self" ? String(localized: "This session") : nil)
            // A watch with no name of its own is named by its job.
            if notification.description == nil, notification.intent == nil, let subject { title = subject }
            let matched: String? = if case .outputMatched(let text, _) = notification.watchBody { text } else { nil }
            match = WatchMatch(text: matched, excerpt: output.isEmpty ? nil : notification.excerpt,
                               note: notification.watchNote, message: notification.message)
            body = nil
            excerpt = nil
        default:
            break
        }
    }

    /// A watch's target in words: this session, what the job runs, or, when
    /// nothing says that, the job's id.
    private static func job(_ id: String, watchedJob: String?) -> String {
        id == "self"
            ? String(localized: "this session", comment: "A watch's target when it is the session itself.")
            : watchedJob ?? id
    }

    private static func outcome(_ notification: SteeringNotification, watchedJob: String?) -> Text {
        let target = { (id: String) in Self.job(id, watchedJob: watchedJob) }
        switch notification.headline {
        case .delegateQuiet:
            if let silence = notification.quiet?.silence {
                return Text("Quiet for \(silence)", comment: "On a delegate's card: it has been silent this long. The placeholder is a duration like 5m.")
            }
            return Text("Quiet", comment: "On a delegate's card: it has been silent for a while.")
        case .delegateUpdate: return Text("Update", comment: "On a delegate's card: a report made while it still works.")
        case .delegateOutcome(.completed): return Text("Finished", comment: "On a card: the delegate or job finished.")
        case .delegateOutcome(.failed): return Text("Failed", comment: "On a card: the delegate or job failed.")
        case .delegateOutcome(.stopped): return Text("Stopped", comment: "On a card: the delegate or job was stopped.")
        case .delegateOutcome(nil): return Text("Reported", comment: "On a delegate's card: it reported, and how it ended is not known.")
        case .delegateStatus(let status):
            if let status, !status.isEmpty { return Text(verbatim: toolNameWords(status).capitalizedSentence) }
            return Text("Update", comment: "On a delegate's card: a report made while it still works.")
        case .watchDelivered: return Text("Watch delivered", comment: "On a watch's card.")
        case .longRunningJobs: return Text("Jobs still running", comment: "On a card: background jobs have been running a long time.")
        case .watchEnded: return Text("Watch ended", comment: "On a watch's card.")
        case .watchAutoCleared: return Text("Watch cleared", comment: "On a watch's card: the watch was cleared automatically.")
        case .watchDeliveryFailed: return Text("Watch delivery failed", comment: "On a watch's card.")
        case .outputMatched: return Text("Output matched")
        case .watchProgress:
            // The row's title, or the line under it, names what the update is about.
            return Text("Progress update", comment: "On a periodic watch update.")
        case .timerFired: return Text("Timer fired", comment: "On a watch's card.")
        case .watchEvent(let job, let event): return Text("\(toolNameWords(event).capitalizedSentence) on \(target(job))", comment: "On a watch's card. The first placeholder is an event's name, the second what a job runs (else its id) or the words this session.")
        case .watchFired(let job): return Text("Watch fired on \(target(job))", comment: "On a watch's card. The placeholder is what a job runs (else its id), or the words this session.")
        case .watchTriggered: return Text("Watch fired", comment: "On a watch's card.")
        case .jobEnded(.commandFailed):
            if let code = notification.exitCode { return Text("Failed · exit \(code)", comment: "On a job's card. The placeholder is the command's exit status.") }
            return Text("Failed", comment: "On a card: the delegate or job failed.")
        case .jobEnded(.commandKilled): return Text("Killed", comment: "On a job's card: the command was killed.")
        case .jobEnded(.other(let status)):
            if status == "completed" || status == "done" { return Text("Finished", comment: "On a card: the delegate or job finished.") }
            return Text(verbatim: toolNameWords(status).capitalizedSentence)
        case .jobEnded(nil): return Text("Ended", comment: "On a job's card: the job ended, and how is not known.")
        case .observerCallback: return Text("Callback", comment: "On a card: an observer's callback arrived.")
        }
    }

    private static func body(_ notification: SteeringNotification) -> String? {
        var parts: [String] = []
        switch notification.watchBody {
        case .outputMatched:
            break
        case .teardown(let reason), .reason(let reason):
            if !reason.isEmpty { parts.append(reason) }
        case .eventTriggered, .progressTick:
            // The card's head already says which event on which job.
            break
        case .prose, nil:
            if let message = notification.message ?? notification.error ?? notification.prose { parts.append(message) }
        }
        if let note = notification.watchNote { parts.append(note) }
        let text = parts.joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines)
        return text.isEmpty ? nil : text
    }
}

extension String {
    /// The string with its first letter capitalized and the rest as written.
    fileprivate var capitalizedSentence: String {
        prefix(1).localizedUppercase + dropFirst()
    }
}
