import AppWireTypes
import EvenerCore
import EvenerDesign
import Foundation
import SwiftUI

/// The stated intent and the recorded target are separate reading levels.
struct StepWords: Equatable {
    /// The agent's stated intent, else what the tool does in a few words.
    var intent: String
    /// What the call acted on, set in SF Mono: a file's name, a pattern, a
    /// command.
    var target: String?
    /// For a patch of several files, its target's two halves: the first
    /// file's path and the words that count the other files.
    var severalFiles: SeveralFiles?
    struct SeveralFiles: Equatable {
        var firstPath: String
        var others: String
    }

    init(_ activity: Activity, cwd: String?) {
        let summary = activity.summary
        switch summary {
        case .other:
            target = activity.item.outlineMeta?.summaryTarget
        case .mcp(let name) where activity.intent != nil:
            target = [name.server, name.tool].joined(separator: " · ")
        case .applyPatch(let files, _) where files.count > 1:
            guard let first = Self.workspacePath(files.first, cwd: cwd) else { break }
            let others = String(localized: "and \(files.count - 1) more", comment: "After the first file's name on a patch's tool call line: how many more files the patch changed. It is said in words because counts of changed lines can follow it. The variable is the number of other files.")
            severalFiles = SeveralFiles(firstPath: first, others: others)
            target = String(localized: "\(first) \(others)", comment: "A patch's target on a tool call's line: the first file's name, then the words saying how many more files it changed. The first variable is the file's name, the second those words.")
        default:
            target = summary.flatMap { Self.target($0, cwd: cwd) }
        }
        // A row's words are one run, and Find searches the intent as it is
        // drawn here. The activity keeps its intent as recorded, for the
        // call's full details.
        intent = (activity.intent ?? Self.fallbackIntent(activity)).onOneLine
    }

    /// What an opened step's input line shows after its title. A tool with no
    /// friendlier title is titled by its own name, which its target is not
    /// shown to repeat.
    func inputTarget(_ activity: Activity) -> String? {
        let shown = target ?? activity.item.outlineMeta?.summaryTarget
        switch activity.summary {
        case .other(let toolName), .job(let toolName, _): return shown == toolName ? nil : shown
        default: return shown
        }
    }

    /// Keep the parent directories that distinguish similarly named files.
    static func workspacePath(_ path: String?, cwd: String?) -> String? {
        guard let path, !path.isEmpty else { return nil }
        return WorkingFile.pathFromWorkingDirectory(path, workingDirectory: cwd)
    }

    private static func target(_ summary: ToolSummary, cwd: String?) -> String? {
        switch summary {
        case .readFile(let path, _), .editFile(let path, _), .writeFile(let path):
            return workspacePath(path, cwd: cwd)
        case .grep(let pattern, let path, _, _):
            guard path != ".", let location = workspacePath(path, cwd: cwd) else { return pattern }
            return pattern.map { "\($0) · \(location)" } ?? location
        case .glob(let pattern, _):
            return pattern
        case .listDir(let path, let pattern, _):
            return pattern ?? workspacePath(path, cwd: cwd)
        case .applyPatch(let files, _):
            return workspacePath(files.first, cwd: cwd)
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
        case .housekeeping(_, let target), .message(let target): return target
        case .job(let toolName, _):
            return toolName.isEmpty ? nil : toolName
        case .taskList, .askUser, .jobList, .delegate, .other:
            return nil
        }
    }

    /// What a call that states no intent is called.
    private static func fallbackIntent(_ activity: Activity) -> String {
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
        case .message(let to):
            if let to { return String(localized: "Message to \(to)") }
            return String(localized: "Agent message")
        case .mcp(let name): return name.tool
        case .housekeeping(.updateNote, _) where activity.state != .completed: return String(localized: "Whiteboard")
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
    /// A thought's line by the plain word: "Thought · ~300 tokens · 12s",
    /// with what is known of its size and time.
    static func thought(tokens: Int? = nil, duration: TimeInterval?) -> Text {
        let word = Text("Thought", comment: "The line of agent reasoning, by the plain word.")
        let timed = duration.flatMap { $0 >= 1 ? Self.duration($0) : nil }
        switch (tokens.flatMap { $0 > 0 ? $0 : nil }, timed) {
        case (nil, nil):
            return word
        case (nil, let duration?):
            return Text(
                "\(word) · \(duration)",
                comment: "A line of agent reasoning. The placeholder is how long it took, like 12s.")
        case (let tokens?, nil):
            return Text(
                "\(word) · \(Self.tokens(tokens))",
                comment: "A line of agent reasoning, then about how many tokens it is, like ~300 tokens.")
        case (let tokens?, let duration?):
            return Text(
                "\(word) · \(Self.tokens(tokens)) · \(duration)",
                comment: "A line of agent reasoning, about how many tokens it is, then how long it took, like 12s.")
        }
    }

    /// A folded thought by the hub's preview words, in the agent's voice as a
    /// step's intent is, then about how long it is and how long it took in
    /// the app's: "Weighing the retry budget… · ~300 tokens · 12s".
    static func thought(preview: String, tokens: Int, duration: TimeInterval?, readingScale: CGFloat) -> Text {
        let words = Text(verbatim: preview).font(TextStyle.aside.font.scaled(by: readingScale)).italic()
        let size = Self.tokens(tokens)
        guard let duration, duration >= 1, let took = Self.duration(duration) else {
            return Text(
                "\(words) · \(size)",
                comment: "A folded thought: its preview words, then about how many tokens it is, like ~300 tokens.")
        }
        return Text(
            "\(words) · \(size) · \(took)",
            comment: "A folded thought: its preview words, about how many tokens it is, then how long it took, like 12s.")
    }

    /// What VoiceOver says of a folded thought, whose visible words do not
    /// say that it is one.
    static func thoughtLabel(preview: String, tokens: Int, duration: TimeInterval?) -> Text {
        let size = Self.tokens(tokens)
        guard let duration, duration >= 1, let took = Self.duration(duration) else {
            return Text("Thought: \(preview). \(size)", comment: "VoiceOver label of a folded thought: its preview words, then about how many tokens it is.")
        }
        return Text(
            "Thought: \(preview). \(size), \(took)",
            comment: "VoiceOver label of a folded thought: its preview words, about how many tokens it is, then how long it took.")
    }

    /// An estimated token count, marked as one: "~300 tokens", "~2K tokens".
    private static func tokens(_ count: Int) -> Text {
        Text(
            "~\(count.formatted(.number.notation(.compactName))) tokens",
            comment: "About how many tokens a thought is, estimated from its length. The placeholder is a rounded count like 300 or 2K.")
    }

    /// A length of time in the narrowest units that say it: 12s, 3m, 1h 4m.
    /// None for a negative length or one no whole count of seconds holds.
    static func duration(_ interval: TimeInterval) -> String? {
        guard let seconds = Int64(exactly: interval.rounded()), seconds >= 0 else { return nil }
        let duration = Duration.seconds(seconds)
        if seconds < 60 {
            return duration.formatted(.units(allowed: [.seconds], width: .narrow))
        }
        if seconds < 3600 {
            return duration.formatted(.units(allowed: [.minutes], width: .narrow))
        }
        return duration.formatted(.units(allowed: [.hours, .minutes], width: .narrow))
    }
}
