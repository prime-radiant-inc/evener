import AppWireTypes
import EvenerCore
import Foundation
import SwiftUI

// The words and glyphs for the transcript's machinery: thoughts, tool calls
// and the runs they fold into. The stores carry facts; this file is where
// they become something to read.

/// What one tool call's line says: a glyph for the kind of tool, what the
/// agent said it was doing, and what it acted on.
struct StepWords: Equatable {
    var symbol: String
    /// The agent's stated intent, else what the tool does in a few words.
    var intent: String
    /// What the call acted on, set in SF Mono: a file's name, a pattern, a
    /// command.
    var target: String?
    init(_ activity: Activity, cwd: String?) {
        let family = toolFamily(activity.toolName ?? "")
        let summary = activity.summary
        symbol = Self.symbol(summary: summary, family: family, known: activity.family != .unknown)
        switch summary {
        case .other(let name):
            target = activity.item.outlineMeta?.summaryTarget ?? (activity.intent == nil ? nil : name)
        case .mcp(let name) where activity.intent != nil:
            target = [name.server, name.tool].joined(separator: " · ")
        default:
            target = summary.flatMap { Self.target($0, cwd: cwd) }
        }
        let fallback = Self.fallbackIntent(activity, family: family)
        intent = activity.intent ?? fallback
        // A target the intent already names is not said twice: a call that
        // states no intent is named by its tool, and an intent may name the
        // file it reads.
        if let named = target, intent.localizedCaseInsensitiveContains(named) { target = nil }
    }

    private static func symbol(summary: ToolSummary?, family: ToolFamily, known: Bool) -> String {
        guard known else { return "circle.dashed" }
        switch summary {
        case .readFile: return "doc.text"
        case .grep, .glob: return "magnifyingglass"
        case .listDir: return "folder"
        case .editFile, .writeFile, .applyPatch: return "pencil"
        case .shell: return "terminal"
        case .webFetch, .webSearch: return "globe"
        case .useSkill: return "book.closed"
        case .taskList: return "checklist"
        case .askUser: return "questionmark.bubble"
        case .jobWatch: return "eye"
        case .jobStatus, .jobList, .jobStop, .job: return "gearshape.2"
        case .delegate: return "person.2"
        case .mcp: return "puzzlepiece.extension"
        case .housekeeping(let action, _): return action.symbol
        case .other, nil:
            switch family {
            case .memory: return "brain"
            case .transcript, .sessions: return "text.page"
            case .worktree: return "arrow.triangle.branch"
            case .message: return "bubble.left"
            default: return "wrench.and.screwdriver"
            }
        }
    }

    /// Keep the parent directories that distinguish similarly named files.
    private static func workspacePath(_ path: String?, cwd: String?) -> String? {
        guard let path, !path.isEmpty else { return nil }
        if let cwd, !cwd.isEmpty {
            let prefix = cwd.hasSuffix("/") ? cwd : cwd + "/"
            if path.hasPrefix(prefix), path.count > prefix.count { return String(path.dropFirst(prefix.count)) }
        }
        return path
    }

    private static func target(_ summary: ToolSummary, cwd: String?) -> String? {
        switch summary {
        case .readFile(let path, _), .editFile(let path, _), .writeFile(let path):
            return workspacePath(path, cwd: cwd)
        case .grep(let pattern, _, _, _), .glob(let pattern, _):
            return pattern
        case .listDir(let path, let pattern, _):
            return pattern ?? workspacePath(path, cwd: cwd)
        case .applyPatch(let files, _):
            guard let first = workspacePath(files.first, cwd: cwd) else { return nil }
            return files.count > 1 ? String(localized: "\(first) + \(files.count - 1)", comment: "A patch's target: the first file's name, then how many more files it changed.") : first
        case .shell(let command):
            return command
        case .webFetch(let url, _):
            return url
        case .webSearch(let query, _):
            return query
        case .useSkill(let name):
            return name
        case .jobStatus(let job, _), .jobStop(let job, _):
            return job
        case .jobWatch(_, let watchId):
            return watchId
        case .mcp(let name):
            return name.server
        case .housekeeping(_, let target): return target
        case .job(let toolName, _):
            return toolName.isEmpty ? nil : toolName
        case .taskList, .askUser, .jobList, .delegate, .other:
            return nil
        }
    }

    /// What a call that states no intent is called.
    private static func fallbackIntent(_ activity: Activity, family: ToolFamily) -> String {
        switch activity.summary {
        case .readFile: return String(localized: "Read a file", comment: "A tool call with no stated intent: it read a file.")
        case .grep, .glob: return String(localized: "Searched", comment: "A tool call with no stated intent: it searched files.")
        case .listDir: return String(localized: "Listed a folder", comment: "A tool call with no stated intent: it listed a folder.")
        case .editFile, .applyPatch: return String(localized: "Edited", comment: "A tool call with no stated intent: it edited files.")
        case .writeFile: return String(localized: "Wrote a file", comment: "A tool call with no stated intent: it wrote a file.")
        case .shell: return String(localized: "Ran a command", comment: "A tool call with no stated intent: it ran a shell command.")
        case .webFetch: return String(localized: "Fetched a page", comment: "A tool call with no stated intent: it fetched a web page.")
        case .webSearch: return String(localized: "Searched the web", comment: "A tool call with no stated intent: it searched the web.")
        case .useSkill: return String(localized: "Used a skill", comment: "A tool call with no stated intent: it used a skill.")
        case .taskList: return String(localized: "Updated its tasks", comment: "A tool call with no stated intent: it touched its task list.")
        case .askUser: return String(localized: "Asked a question", comment: "A tool call with no stated intent: it asked the person a question.")
        case .jobWatch(let operation, _):
            if case let .watch(_, state) = ToolEvidence(activity.item),
               let result = WatchToolResult(operation: operation, state: state),
               !ToolPayload(activity.item).isError {
                return WatchToolWords.summary(operation: operation, result: result)
            }
            return WatchToolWords.summary(operation: operation, result: nil)
        case .jobStatus, .jobList, .job: return String(localized: "Checked a job", comment: "A tool call with no stated intent: it looked at a background job.")
        case .jobStop: return String(localized: "Stopped a job", comment: "A tool call with no stated intent: it stopped a background job.")
        case .delegate: return String(localized: "Started an agent", comment: "A tool call with no stated intent: it started a delegate agent.")
        case .mcp(let name): return name.tool
        case .housekeeping(let action, _): return String(localized: action.words.settled)
        case .other(let toolName): return toolName.isEmpty ? unnamed(activity) : toolNameWords(toolName)
        case nil: return unnamed(activity)
        }
    }

    /// An item of a kind this build does not know is named by its wire type,
    /// which is all there is to say about it.
    private static func unnamed(_ activity: Activity) -> String {
        activity.item.type.isEmpty
            ? String(localized: "Activity", comment: "A transcript item of a kind this version does not know.")
            : activity.item.type
    }
}

enum MachineryWords {
    /// "Thought · 12s", or "Thought" when nobody timed it.
    static func thought(duration: TimeInterval?) -> Text {
        guard let duration, duration >= 1 else {
            return Text("Thought", comment: "A folded line of agent reasoning with no known duration.")
        }
        return Text(
            "Thought · \(Self.duration(duration))",
            comment: "A folded line of agent reasoning. The placeholder is how long it took, like 12s.")
    }

    /// A length of time in the narrowest units that say it: 12s, 3m, 1h 4m.
    static func duration(_ interval: TimeInterval) -> String {
        let seconds = Int(interval.rounded())
        let duration = Duration.seconds(seconds)
        if seconds < 60 {
            return duration.formatted(.units(allowed: [.seconds], width: .narrow))
        }
        if seconds < 3600 {
            return duration.formatted(.units(allowed: [.minutes], width: .narrow))
        }
        return duration.formatted(.units(allowed: [.hours, .minutes], width: .narrow))
    }

    /// Describe a single kind of work where it fits. A mixed run opens to
    /// the ordered calls, so its label only needs the count.
    static func fold(_ summary: RunSummary) -> String {
        let count = summary.steps
        if summary.parts.count == 1, let only = summary.parts.first, only.count == count {
            switch only.family {
            case .read: return inflected("^[\(count) file read](inflect: true)")
            case .edit: return inflected("^[\(count) edit](inflect: true)")
            case .search: return inflected("^[\(count) search](inflect: true)")
            default: break
            }
        }
        return inflected("^[\(count) tool call](inflect: true)")
    }

    static func foldDetail(_ summary: RunSummary) -> String {
        var details = summary.parts.map(part)
        if let elapsed = summary.duration, elapsed >= 1 { details.append(duration(elapsed)) }
        return details.formatted(.list(type: .and, width: .narrow))
    }

    private static func part(_ part: RunPart) -> String {
        let count = part.count
        switch part.family {
        case .read: return inflected("read ^[\(count) file](inflect: true)")
        case .edit: return inflected("edited ^[\(count) file](inflect: true)")
        case .search: return inflected("^[\(count) search](inflect: true)")
        case .fetch: return inflected("fetched ^[\(count) page](inflect: true)")
        case .webSearch: return inflected("^[\(count) web search](inflect: true)")
        case .shell:
            if let name = part.name { return String(localized: "ran \(name)", comment: "Part of a run's summary. The placeholder is a program, like go test.") }
            return inflected("ran ^[\(count) command](inflect: true)")
        case .skill:
            if let name = part.name { return String(localized: "used \(name)", comment: "Part of a run's summary. The placeholder is a skill's or a tool server's name.") }
            return inflected("used ^[\(count) skill](inflect: true)")
        case .tasks:
            return part.changedTasks
                ? String(localized: "updated tasks", comment: "Part of a run's summary: the agent changed its task list.")
                : String(localized: "checked tasks", comment: "Part of a run's summary: the agent read its task list.")
        case .transcript, .sessions: return inflected("read ^[\(count) transcript](inflect: true)")
        case .worktree: return String(localized: "managed a worktree", comment: "Part of a run's summary.")
        case .ask: return inflected("asked ^[\(part.questions) question](inflect: true)")
        case .jobs: return String(localized: "checked jobs", comment: "Part of a run's summary: the agent looked at background jobs.")
        case .memory:
            return part.memoryChanges > 0
                ? String(localized: "updated memory", comment: "Part of a run's summary.")
                : String(localized: "read memory", comment: "Part of a run's summary.")
        case .message: return String(localized: "messaged an agent", comment: "Part of a run's summary.")
        case .mcp:
            if let name = part.name { return String(localized: "used \(name)", comment: "Part of a run's summary. The placeholder is a skill's or a tool server's name.") }
            return inflected("used ^[\(count) tool](inflect: true)")
        case .tool:
            let name = part.toolName.map(toolNameWords) ?? String(localized: "tool", comment: "A tool with no name, in a run's summary.")
            return count > 1 ? "\(name) × \(count)" : name
        }
    }

    /// A localized phrase with its counted noun agreed to the count.
    private static func inflected(_ phrase: String.LocalizationValue) -> String {
        String(AttributedString(localized: phrase).inflected().characters)
    }
}
