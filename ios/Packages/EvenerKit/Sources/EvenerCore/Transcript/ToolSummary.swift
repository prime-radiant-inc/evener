import AppWireTypes
import Foundation

// What a tool step did, as data. Ported from toolSummaries.ts (the TOOLS
// table, toolFamily, toolExitCode, toolStepWords and each tool's words
// function) and jobSteps.ts. The reference composes each step into a
// sentence ("Read agent/tree.go · lines 1-40"); this stops at the facts the
// sentence is made of (the tool, its target, its counts) and leaves the
// words to the views.

/// The kind of work a tool performs.
public enum ToolFamily: String, Hashable, Sendable, CaseIterable {
    case read, edit, search, fetch, webSearch, shell, skill, tasks, transcript, sessions, worktree, ask, jobs, memory,
        message, mcp, tool
}

private let toolFamilies: [String: ToolFamily] = [
    "read_file": .read,
    "edit_file": .edit,
    "write_file": .edit,
    "apply_patch": .edit,
    "grep": .search,
    "grep_files": .search,
    "grep_search": .search,
    "glob": .search,
    "find_files": .search,
    "list_dir": .search,
    "list_directory": .search,
    "web_fetch": .fetch,
    "web_search": .webSearch,
    "shell": .shell,
    "exec_command": .shell,
    "run_shell_command": .shell,
    "use_skill": .skill,
    "task_list": .tasks,
    "read_transcript": .transcript,
    "read_session_transcript": .transcript,
    "find_session_transcripts": .sessions,
    "manage_worktree": .worktree,
    "ask_user": .ask,
    "job_status": .jobs,
    // The retired name for reading a job; old transcripts still carry it.
    "job_read_output": .jobs,
    "job_list": .jobs,
    "job_stop": .jobs,
    "job_watch": .jobs,
    "memory_write": .memory,
    "memory_edit": .memory,
    "memory_read": .memory,
    "memory_search": .memory,
    "memory_delete": .memory,
    "delegate": .tool,
    "delegate_send": .message,
    // The retired name for messaging a delegate; old transcripts still carry it.
    "job_send_message": .message,
]

/// An MCP tool's server and tool, split at the first "__" of the name the
/// MCP manager gives it (<server>__<tool>), each with underscores and hyphens
/// read as spaces. Nil for any other name.
public struct MCPToolName: Hashable, Sendable {
    public var server: String
    public var tool: String

    public init?(_ toolName: String) {
        guard let split = toolName.range(of: "__"), split.lowerBound > toolName.startIndex,
            split.upperBound < toolName.endIndex
        else { return nil }
        server = toolNameWords(String(toolName[..<split.lowerBound]))
        tool = toolNameWords(String(toolName[split.upperBound...]))
    }
}

private let toolNameSeparators = transcriptPattern(#"[_-]+"#)

/// A tool name with its underscores and hyphens read as spaces.
public func toolNameWords(_ name: String) -> String {
    toolNameSeparators.replacing(in: name, with: " ").trimmed
}

/// The family used to present this tool's activity and evidence.
public func toolFamily(_ toolName: String) -> ToolFamily {
    if let family = toolFamilies[toolName] { return family }
    if toolName.hasPrefix("job_") { return .jobs }
    return MCPToolName(toolName) == nil ? .tool : .mcp
}

/// The process exit code a tool call records: the typed wire field first,
/// else, for a shell tool from a daemon that did not send it, the "[exit N]"
/// footer its output ends with. Nil for other tools, so a stray "[exit 3]" a
/// non-shell tool echoed never reads as an exit.
public func toolExitCode(_ item: ItemModel) -> Int? {
    if let exitCode = item.exitCode { return exitCode }
    guard toolFamily(item.toolName ?? "") == .shell else { return nil }
    return shellOutput(item.output ?? "").exitCode
}

/// The command a shell step ran, from whichever argument names it.
func shellCommand(_ args: [String: JSONValue]) -> String {
    args.string("command") ?? args.string("cmd") ?? ""
}

/// The command without a leading `cd <cwd> && ` that only repeats the
/// session's own directory.
public func strippingRedundantCd(_ command: String, cwd: String?) -> String {
    guard let cwd, !cwd.isEmpty else { return command }
    let prefix = "cd \(cwd) && "
    guard command.hasPrefix(prefix) else { return command }
    let rest = String(command.dropFirst(prefix.count))
    return rest.isEmpty ? command : rest
}

/// The file a step names: file_path, or the older path alias. Nil when the
/// named one is empty.
func filePath(_ args: [String: JSONValue]) -> String? {
    (args.string("file_path") ?? args.string("path"))?.nonEmpty
}

/// What one tool step did: which tool, what it acted on, and what it found.
/// A nil target means the call named none.
public enum ToolSummary: Hashable, Sendable {
    /// `lines` is nil for an image or document read, and for a read that
    /// returned nothing yet.
    case readFile(path: String?, lines: LineRange?)
    /// `path` is where the search looked ("." when the call named none).
    /// `hits` is nil until there is output to count.
    case grep(pattern: String?, path: String, globFilter: String?, hits: Int?)
    case glob(pattern: String?, matches: Int?)
    case listDir(path: String?, pattern: String?, entries: Int?)
    /// `diff` is nil when the arguments carry no readable edit, or when an
    /// edit replaces every match, which changes an unknown number of places.
    case editFile(path: String?, diff: DiffStats?)
    case writeFile(path: String?)
    /// `diff` is nil when the arguments carry no patch, as when the history
    /// outline left out a large call's arguments, or when the patch deletes a
    /// file without recording its lines.
    case applyPatch(files: [String], diff: DiffStats?)
    /// The command without a redundant leading cd, trimmed; nil when blank.
    case shell(command: String?)
    /// `bytes` is web_fetch's size_bytes, else the output's length; nil
    /// before there is output.
    case webFetch(url: String?, bytes: Int?)
    /// `results` counts the output's non-blank lines; nil before there is
    /// output.
    case webSearch(query: String?, results: Int?)
    case useSkill(name: String?)
    /// `lastTouch` is the most recent task the call changed; `changes` is
    /// whether it asked to change the list at all.
    case taskList(lastTouch: TaskTouch?, changes: Bool)
    /// The headers of the questions it put; nil when none parse.
    case askUser(headers: [String?]?)
    /// The job its result echoes, else the one the call named, and its
    /// status once the result says.
    case jobStatus(job: String?, status: JobOutcome?)
    /// The statuses a list was filtered by.
    case jobList(statusFilter: [String])
    case jobStop(job: String?, status: JobOutcome?)
    /// The watch operation (create, list, inspect, clear; "" when unknown)
    /// and the watch it acted on.
    case jobWatch(operation: String, watchId: String?)
    /// Any other job_* tool, with the operation its arguments name.
    case job(toolName: String, operation: String?)
    /// A delegate call reads as the model's own intent for it. `name` is the
    /// one its arguments gave the agent.
    case delegate(intent: String?, name: String?)
    case message(to: String?)
    case mcp(MCPToolName)
    case housekeeping(HousekeepingAction, target: String?)
    /// A tool no summary covers, by name.
    case other(toolName: String)
}

extension ToolSummary {
    /// The summary of a tool step. `cwd` is the session's directory, which a
    /// shell step's leading cd only repeats.
    public init(_ item: ItemModel, cwd: String? = nil) {
        let name = item.toolName ?? ""
        let args = parseArguments(item.argumentsJSON)
        let output = item.output ?? ""
        if let action = HousekeepingAction(item, args: args) {
            self = .housekeeping(action, target: action.target(args))
            return
        }
        switch name {
        case "read_file":
            let path = filePath(args)
            let lines = path == nil || isBinaryPayload(output) ? nil : readLineRange(args, output: output)
            self = .readFile(path: path, lines: lines)
        case "edit_file":
            let path = filePath(args)
            let diff = path.flatMap { path in
                editOperations(args).flatMap { edits in
                    edits.contains(where: \.replaceAll) ? nil : DiffStats(editDiff(path: path, edits: edits))
                }
            }
            self = .editFile(path: path, diff: diff)
        case "write_file":
            self = .writeFile(path: filePath(args))
        case "apply_patch":
            let patch = args.string("patch")
            self = .applyPatch(files: patch.map(patchFiles) ?? [], diff: patch.flatMap(knownPatchStats))
        case "grep", "grep_files", "grep_search":
            let pattern = args.string("pattern")?.nonEmpty
            self = .grep(
                pattern: pattern,
                path: args.string("path") ?? ".",
                globFilter: args.string("glob_filter")?.nonEmpty,
                hits: pattern == nil ? nil : searchResultCount(item.output)
            )
        case "glob", "find_files":
            let pattern = args.string("pattern")?.nonEmpty ?? args.string("glob")?.nonEmpty
            self = .glob(pattern: pattern, matches: pattern == nil ? nil : searchResultCount(item.output))
        case "list_dir", "list_directory":
            let path = args.string("path")?.nonEmpty
            let pattern = args.string("pattern")?.nonEmpty
            let named = path != nil || pattern != nil
            self = .listDir(
                path: named ? (path ?? ".") : nil, pattern: pattern, entries: named ? listDirCount(item.output) : nil)
        case "web_fetch":
            let url = args.string("url")?.nonEmpty
            let bytes = url == nil || output.isEmpty ? nil : (webFetchResult(output)?.bytes ?? (output as NSString).length)
            self = .webFetch(url: url, bytes: bytes)
        case "web_search":
            let query = args.string("query")?.nonEmpty ?? args.string("q")?.nonEmpty
            let results =
                query == nil || output.isEmpty
                ? nil : output.components(separatedBy: "\n").filter { !$0.trimmed.isEmpty }.count
            self = .webSearch(query: query, results: results)
        case "shell", "exec_command", "run_shell_command":
            self = .shell(command: strippingRedundantCd(shellCommand(args), cwd: cwd).trimmed.nonEmpty)
        case "use_skill":
            self = .useSkill(name: (args.string("skill_name") ?? args.string("name"))?.nonEmpty)
        case "task_list":
            let touches = taskListTouches(argumentsJSON: item.argumentsJSON, raw: item.raw)
            self = .taskList(lastTouch: touches?.last, changes: taskListChanges(args))
        case "ask_user":
            self = .askUser(headers: askUserQuestions(in: item)?.map(\.header))
        case "job_status", "job_read_output":
            let result = toolJSONResult(item.output)
            let job = (result.flatMap { $0.string("id") ?? $0.string("job_id") }) ?? namedJob(args)
            let status = result?.string("status")?.nonEmpty.map { JobOutcome(status: $0, reason: result?.string("reason")) }
            self = .jobStatus(job: job?.nonEmpty, status: status)
        case "job_list":
            let filter = args["status"]?.arrayElements?.compactMap(\.stringValue) ?? []
            self = .jobList(statusFilter: filter)
        case "job_stop":
            self = .jobStop(job: namedJob(args)?.nonEmpty, status: jobStopStatus(item.output))
        case "job_watch":
            let raw = item.raw?.objectMembers
            if let raw, isRecognizedWatchResult(raw) {
                let operation = jobWatchOperation(args, raw: raw)
                let watchId = operation == "create" ? nil : raw["watch_id"]?.stringValue ?? args.string("watch_id")
                self = .jobWatch(operation: operation, watchId: watchId?.nonEmpty)
            } else {
                self = .jobWatch(operation: args.string("operation") ?? "", watchId: nil)
            }
        case "delegate":
            self = .delegate(intent: item.description?.trimmed.nonEmpty, name: args.string("name")?.trimmed.nonEmpty)
        case _ where toolFamily(name) == .message:
            // The retired send names its recipient `target`.
            self = .message(to: item.raw?["name"]?.stringValue?.nonEmpty ?? args.string("to")?.nonEmpty
                ?? args.string("target")?.nonEmpty)
        default:
            if name.hasPrefix("job_") {
                self = .job(toolName: name, operation: args.string("operation")?.nonEmpty)
            } else if let mcp = MCPToolName(name) {
                self = .mcp(mcp)
            } else {
                self = .other(toolName: name)
            }
        }
    }
}
