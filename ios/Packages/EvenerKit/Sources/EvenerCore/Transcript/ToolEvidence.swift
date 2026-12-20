import AppWireTypes
import EvenerMarkdown
import Foundation

// What tapping a tool step shows: its evidence, as values a view renders.
// The readers come from toolEvidence.ts and editDiff.ts; which evidence each
// tool shows follows the per-tool table in the porting map (the web's tool
// bodies). Diffs are read by EvenerMarkdown's UnifiedDiff, and command
// output's ANSI styling by EvenerMarkdown's ANSI reader.

/// A step's evidence.
public enum ToolEvidence: Equatable, Sendable {
    /// An edit_file call's replacements as a diff synthesized from its old
    /// and new strings.
    case edit(path: String, diff: UnifiedDiff, stats: DiffStats)
    /// An apply_patch call's patch with the files its headers name.
    case patch(files: [String], diff: UnifiedDiff, stats: DiffStats)
    /// A write_file call's content, when its arguments carry it.
    case written(path: String?, content: String?)
    /// A shell call's command, its output without the tool's footer, and its
    /// exit code.
    case command(CommandEvidence)
    /// A read_file call's content, and any images it returned. `content` is
    /// nil for an image or document read, whose bytes arrive as images.
    case file(path: String?, content: String?, images: [ItemImage])
    /// A search's parameters and the lines it returned.
    case search(SearchEvidence)
    /// A web_fetch call's page: the answer (or the raw page) and its size.
    case fetch(url: String?, bytes: Int?, text: String?)
    /// The skill a use_skill call loaded.
    case skill(SkillContext)
    /// What a task_list call changed, and the list it returned (nil when it
    /// returned none).
    case taskList(touches: [TaskTouch], tasks: [TaskSnapshotRow]?)
    /// The questions an ask_user call put.
    case questions([AskUserQuestion])
    /// A job_watch call's structured state.
    case watch(operation: String, state: JSONValue)
    case housekeeping(HousekeepingEvidence)
    /// Everything else, MCP and unknown tools among them: the arguments and
    /// output as recorded.
    case raw(argumentsJSON: String?, output: String?)
}

/// A shell step's evidence.
public struct CommandEvidence: Equatable, Sendable {
    /// The command, without a leading cd into the session's directory.
    public var command: String
    public var output: ShellOutput
    /// The typed exit code, else the footer's.
    public var exitCode: Int?

    /// The output with its ANSI escapes read as styling.
    public var styledOutput: AttributedString { ANSI.attributedString(output.text) }
}

extension ToolEvidence {
    /// What the call acted on, in full: a path, a command, an address, a
    /// skill's name.
    public var subject: String? {
        switch self {
        case .edit(let path, _, _): path
        case .patch(let files, _, _): files.count == 1 ? files.first : nil
        case .written(let path, _): path
        case .command(let command): command.command.isEmpty ? nil : command.command
        case .file(let path, _, _): path
        case .fetch(let url, _, _): url
        // A search is about its pattern; a listing without one, its folder.
        case .search(let search):
            if let pattern = search.pattern, !pattern.isEmpty { pattern } else { search.place }
        case .skill(let context): context.name
        case .taskList, .questions, .watch, .housekeeping, .raw: nil
        }
    }
}

extension ToolEvidence {
    /// `subject`, or what the call asked for when its result does not name
    /// it: a skill's name for a companion document, an agent's name before
    /// the launch returns a receipt. A launch's resolved `agent` names itself;
    /// an agent known only by its id has no name, and an id is never a subject.
    public func subject(requestedBy summary: ToolSummary, agent: InlineAgent?) -> String? {
        if let subject { return subject }
        switch summary {
        case .useSkill(let name):
            return name
        case .delegate(_, let name):
            if let agent, agent.name != agent.id { return agent.name }
            return name
        default:
            return nil
        }
    }
}

/// A search step's parameters and results.
public struct SearchEvidence: Equatable, Sendable {
    public enum Tool: Equatable, Sendable {
        case grep, glob, listDir, webSearch
    }

    public var tool: Tool
    /// The pattern, glob or query.
    public var pattern: String?
    /// Where it looked.
    public var path: String?
    public var globFilter: String?
    /// The output's lines, the trailing empty line after a final newline
    /// left out.
    public var lines: [String]

    /// The folder or file a file search looked in: the working folder, `.`,
    /// when the call named none. A web search looks in no folder.
    public var place: String? {
        guard tool != .webSearch else { return nil }
        return path?.nonEmpty ?? "."
    }

    /// The folder a search with a pattern looked in. The pattern is that
    /// page's subject, so the folder is shown beside the results. A search
    /// without a pattern has the folder as its subject instead.
    public var placeBesidePattern: String? {
        guard pattern?.isEmpty == false else { return nil }
        return place
    }
}

private func outputLines(_ output: String?) -> [String] {
    guard let output, !output.isEmpty else { return [] }
    var lines = output.components(separatedBy: "\n")
    if lines.last == "" { lines.removeLast() }
    return lines
}

extension ToolEvidence {
    /// The evidence of a tool step. `cwd` is the session's directory.
    public init(_ item: ItemModel, cwd: String? = nil) {
        let name = item.toolName ?? ""
        let args = parseArguments(item.argumentsJSON)
        switch name {
        case "notes_agent_set", "urls_add", "urls_remove", "compact_context":
            if let fields = HousekeepingEvidence(item, arguments: args) {
                self = .housekeeping(fields)
                return
            }
        case "edit_file":
            if let path = filePath(args), let edits = editOperations(args) {
                let diff = editDiff(path: path, edits: edits)
                self = .edit(path: path, diff: diff, stats: DiffStats(diff))
                return
            }
        case "apply_patch":
            if let patch = args.string("patch"), !patch.isEmpty {
                self = .patch(files: patchFiles(patch), diff: UnifiedDiff(parsing: patch), stats: diffStats(patch))
                return
            }
        case "write_file":
            self = .written(path: filePath(args), content: args.string("content"))
            return
        case "shell", "exec_command", "run_shell_command":
            self = .command(
                CommandEvidence(
                    command: strippingRedundantCd(shellCommand(args), cwd: cwd).trimmed,
                    output: shellOutput(item.output ?? ""),
                    exitCode: toolExitCode(item)
                ))
            return
        case "read_file":
            let output = item.output
            self = .file(
                path: filePath(args), content: isBinaryPayload(output) ? nil : output, images: item.outputImages ?? [])
            return
        case "grep", "grep_files", "grep_search":
            self = .search(
                SearchEvidence(
                    tool: .grep, pattern: args.string("pattern"), path: args.string("path"),
                    globFilter: args.string("glob_filter"), lines: outputLines(item.output)))
            return
        case "glob", "find_files":
            self = .search(
                SearchEvidence(
                    tool: .glob, pattern: args.string("pattern")?.nonEmpty ?? args.string("glob"), path: args.string("path"),
                    globFilter: nil, lines: outputLines(item.output)))
            return
        case "list_dir", "list_directory":
            self = .search(
                SearchEvidence(
                    tool: .listDir, pattern: args.string("pattern"), path: args.string("path"), globFilter: nil,
                    lines: outputLines(item.output)))
            return
        case "web_search":
            self = .search(
                SearchEvidence(
                    tool: .webSearch, pattern: args.string("query")?.nonEmpty ?? args.string("q"), path: nil,
                    globFilter: nil, lines: outputLines(item.output).filter { !$0.trimmed.isEmpty }))
            return
        case "web_fetch":
            let output = item.output ?? ""
            let result = webFetchResult(output)
            self = .fetch(
                url: args.string("url") ?? result?.url,
                bytes: output.isEmpty ? nil : result?.bytes ?? (output as NSString).length,
                text: result == nil ? output.nonEmpty : result?.text)
            return
        case "use_skill":
            if let context = skillContext(item.output ?? "") {
                self = .skill(context)
                return
            }
        case "task_list":
            self = .taskList(
                touches: taskListTouches(argumentsJSON: item.argumentsJSON, raw: item.raw) ?? [],
                tasks: taskSnapshot(item.raw))
            return
        case "ask_user":
            if let questions = askUserQuestions(in: item) {
                self = .questions(questions)
                return
            }
        case "job_watch":
            if let raw = item.raw, let members = raw.objectMembers, isRecognizedWatchResult(members) {
                self = .watch(operation: jobWatchOperation(args, raw: members), state: raw)
                return
            }
        default:
            break
        }
        self = .raw(argumentsJSON: item.argumentsJSON, output: item.output)
    }
}
