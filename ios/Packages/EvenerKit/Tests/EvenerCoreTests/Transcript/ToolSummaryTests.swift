import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/toolSummaries.test.ts. Each wire
// case reads a settled step the daemon sends (agent/testdata/toolwire),
// folded as a client holds it; where the reference compares a sentence, this
// compares the facts the sentence is made of.

@Suite struct ToolSummaryWireTests {
    let wire: ToolWire

    init() throws {
        wire = try ToolWire.load()
    }

    private func summary(_ callId: String) throws -> ToolSummary {
        ToolSummary(try wire.step(callId), cwd: wire.cwd)
    }

    @Test func fileReadsNameTheFileAndTheLinesRead() throws {
        #expect(try summary("call_read_file") == .readFile(path: "agent/tree.go", lines: LineRange(first: 1, last: 3)))
        #expect(
            try summary("call_read_file_range") == .readFile(path: "agent/tree.go", lines: LineRange(first: 2, last: 3)))
    }

    @Test func searchesCountOnlyTheirResultLines() throws {
        #expect(try summary("call_grep") == .grep(pattern: "func settle", path: "agent", globFilter: "*.go", hits: 2))
        // A note after the hits, past a blank line, is not one of them.
        #expect(
            try summary("call_grep_capped") == .grep(pattern: "package|func", path: "agent/tree.go", globFilter: nil, hits: 1))
        #expect(try summary("call_glob") == .glob(pattern: "agent/**/*_test.go", matches: 2))
        #expect(try summary("call_glob_excluded") == .glob(pattern: "**/plan.md", matches: 0))
    }

    @Test func listingsCountWhatTheirFooterStates() throws {
        #expect(try summary("call_list_dir") == .listDir(path: "agent", pattern: nil, entries: 3))
        #expect(try summary("call_list_dir_empty") == .listDir(path: "empty", pattern: nil, entries: 0))
        #expect(try summary("call_list_dir_page") == .listDir(path: "agent", pattern: nil, entries: 2))
    }

    @Test func editsCountTheirSynthesizedDiff() throws {
        #expect(try summary("call_edit_file") == .editFile(path: "agent/tree.go", diff: DiffStats(added: 3, removed: 1)))
        #expect(try summary("call_write_file") == .writeFile(path: "agent/tree_order.go"))
        #expect(
            try summary("call_apply_patch")
                == .applyPatch(files: ["agent/tree.go", "agent/tree_drain.go"], diff: DiffStats(added: 2, removed: 0)))
    }

    @Test func shellStepsNameTheirCommandWithoutTheSessionsCd() throws {
        #expect(try summary("call_shell") == .shell(command: "cat agent/tree_order.go"))
        #expect(try summary("call_shell_failed") == .shell(command: "test -f agent/missing.go"))
        // Another directory's cd is part of the command.
        let elsewhere = ToolSummary(try wire.step("call_shell"), cwd: "/elsewhere")
        guard case .shell(let command) = elsewhere else {
            Issue.record("not a shell summary")
            return
        }
        #expect(command?.hasPrefix("cd ") == true)
    }

    @Test func webStepsNameTheirUrlOrQueryAndWhatCameBack() throws {
        #expect(try summary("call_web_fetch") == .webFetch(url: "https://example.com/release-notes", bytes: 48213))
        #expect(try summary("call_web_search") == .webSearch(query: "go race detector settle drain", results: 2))
        #expect(try summary("call_use_skill") == .useSkill(name: "systematic-debugging"))
    }

    @Test func taskListStepsNameTheirLatestTouch() throws {
        guard case .taskList(let added, true) = try summary("call_task_list_add") else {
            Issue.record("add did not change the list")
            return
        }
        #expect(added?.change == .added)
        #expect(added?.description == "Run the race detector again")

        guard case .taskList(let started, true) = try summary("call_task_list_start") else {
            Issue.record("start did not change the list")
            return
        }
        #expect(started?.change == .started)
        #expect(started?.description == "Reproduce the settle race")

        // The daemon's own start of the next task is the latest touch when a
        // completion set one off.
        guard case .taskList(let advanced, true) = try summary("call_task_list_done") else {
            Issue.record("done did not change the list")
            return
        }
        #expect(advanced?.change == .started)
        #expect(advanced?.description == "Order the drain before settle")

        #expect(try summary("call_task_list_view") == .taskList(lastTouch: nil, changes: false))
    }

    @Test func jobStepsNameTheirJobAndStatus() throws {
        guard case .jobStatus(let job, let status) = try summary("call_job_status") else {
            Issue.record("not a job status")
            return
        }
        #expect(job?.isEmpty == false)
        #expect(status != nil)
        guard case .jobStop(let stopped, _) = try summary("call_job_stop") else {
            Issue.record("not a job stop")
            return
        }
        #expect(stopped?.isEmpty == false)
        guard case .jobList = try summary("call_job_list") else {
            Issue.record("not a job list")
            return
        }
    }

    @Test func watchStepsNameTheirOperation() throws {
        let cases = [
            ("call_watch_timer", "create"), ("call_watch_repeat", "create"), ("call_watch_list", "list"),
            ("call_watch_inspect", "inspect"), ("call_watch_clear", "clear"),
        ]
        for (callId, operation) in cases {
            guard case .jobWatch(let read, let watchId) = try summary(callId) else {
                Issue.record("\(callId) is not a watch")
                continue
            }
            #expect(read == operation, "\(callId)")
            if operation == "inspect" || operation == "clear" { #expect(watchId?.isEmpty == false, "\(callId)") }
        }
    }

    @Test func askUserStepsNameTheirQuestionHeaders() throws {
        guard case .askUser(let headers) = try summary("call_ask_user") else {
            Issue.record("not an ask")
            return
        }
        #expect(headers == ["Deploy"])
    }

    @Test func mcpAndUnknownToolsReadByName() throws {
        #expect(try summary("call_mcp") == .mcp(try #require(MCPToolName(try wire.step("call_mcp").toolName ?? ""))))
        guard case .mcp(let hyphenated) = try summary("call_mcp_hyphenated") else {
            Issue.record("not an MCP tool")
            return
        }
        #expect(!hyphenated.server.contains("_"))
        guard case .other(let name) = try summary("call_unknown") else {
            Issue.record("not an unknown tool")
            return
        }
        #expect(name == (try wire.step("call_unknown").toolName))
    }

    /// The recorded tools with no summary or evidence form of their own.
    @Test func onlyTheseRecordedToolsFallBackToTheGenericForms() {
        var unsummarized: Set<String> = []
        var raw: Set<String> = []
        for step in wire.folded where step.type == "commandExecution" {
            let tool = step.toolName ?? ""
            if case .other = ToolSummary(step, cwd: wire.cwd) { unsummarized.insert(tool) }
            if case .raw = ToolEvidence(step, cwd: wire.cwd) { raw.insert(tool) }
        }
        #expect(
            unsummarized == ["find_session_transcripts", "manage_worktree", "read_transcript", "reindex_workspace"])
        #expect(
            raw == unsummarized.union([
                "doctor_evener", "github__create_issue", "job_list", "job_status", "job_stop",
                "linear_app__list_issues", "model_list", "notes_read", "update_goal",
            ]))
    }
}

@Suite struct ToolSummaryRuleTests {
    @Test func toolFamiliesFollowTheTable() {
        #expect(toolFamily("read_file") == .read)
        for name in ["edit_file", "write_file", "apply_patch"] { #expect(toolFamily(name) == .edit) }
        for name in ["grep", "grep_files", "grep_search", "glob", "list_dir", "list_directory"] {
            #expect(toolFamily(name) == .search)
        }
        #expect(toolFamily("web_fetch") == .fetch)
        #expect(toolFamily("web_search") == .webSearch)
        for name in ["shell", "exec_command", "run_shell_command"] { #expect(toolFamily(name) == .shell) }
        #expect(toolFamily("use_skill") == .skill)
        #expect(toolFamily("task_list") == .tasks)
        for name in ["read_transcript", "read_session_transcript"] { #expect(toolFamily(name) == .transcript) }
        #expect(toolFamily("find_session_transcripts") == .sessions)
        #expect(toolFamily("manage_worktree") == .worktree)
        #expect(toolFamily("ask_user") == .ask)
        for name in ["job_status", "job_read_output", "job_list", "job_stop", "job_watch", "job_frobnicate"] {
            #expect(toolFamily(name) == .jobs)
        }
        for name in ["delegate_send", "job_send_message"] { #expect(toolFamily(name) == .message) }
        #expect(toolFamily("github__create_issue") == .mcp)
        #expect(toolFamily("compact_context") == .tool)
        #expect(toolFamily("delegate") == .tool)
    }

    /// Each provider wire name in agent/internal/tool/wirenames/wirenames.go
    /// reads exactly as its canonical tool does.
    @Test func wireNamesReadAsTheirCanonicalTools() {
        let canonicalByWire = [
            "exec_command": "shell", "run_shell_command": "shell", "grep_files": "grep", "grep_search": "grep",
            "find_files": "glob", "list_directory": "list_dir",
        ]
        func step(_ tool: String) -> ItemModel {
            makeItem("x", "commandExecution") {
                $0.toolName = tool
                $0.argumentsJSON = #"{"command":"ls","pattern":"*.go","path":"a"}"#
                $0.output = "a/b.go\na/c.go\na/d.go\na/e.go\n"
            }
        }
        for (wire, canonical) in canonicalByWire {
            #expect(toolFamily(wire) == toolFamily(canonical), "\(wire)")
            #expect(ToolSummary(step(wire), cwd: "/w") == ToolSummary(step(canonical), cwd: "/w"), "\(wire)")
            #expect(ToolEvidence(step(wire), cwd: "/w") == ToolEvidence(step(canonical), cwd: "/w"), "\(wire)")
        }
    }

    @Test func mcpNamesSplitAtTheFirstDoubleUnderscore() {
        #expect(MCPToolName("github__create_issue")?.server == "github")
        #expect(MCPToolName("github__create_issue")?.tool == "create issue")
        #expect(MCPToolName("linear_app__list_issues")?.server == "linear app")
        #expect(MCPToolName("__leading") == nil)
        #expect(MCPToolName("trailing__") == nil)
        #expect(toolNameWords("foo-bar_baz") == "foo bar baz")
    }

    @Test func theTypedExitWinsAndOnlyShellReadsTheFooter() {
        func item(_ tool: String, exit: Int? = nil, output: String) -> ItemModel {
            makeItem("x", "commandExecution") {
                $0.toolName = tool
                $0.exitCode = exit
                $0.output = output
            }
        }
        #expect(toolExitCode(item("shell", exit: 0, output: "done\n[exit 5]")) == 0)
        #expect(toolExitCode(item("shell", output: "boom\n[exit 3]")) == 3)
        #expect(toolExitCode(item("shell", output: "out\nexit_code=2 duration_ms=1 timed_out=false")) == 2)
        #expect(toolExitCode(item("shell", output: "ok\n[exit 0]")) == 0)
        #expect(toolExitCode(item("read_file", output: "boom\n[exit 3]")) == nil)
    }

    @Test func listDirCountsOnlyItsFooterHeader() {
        func listed(_ output: String) -> Int? {
            guard case .listDir(_, _, let entries) = ToolSummary(makeItem("l", "commandExecution") {
                $0.toolName = "list_dir"
                $0.argumentsJSON = #"{"path":"a"}"#
                $0.output = output
            }) else { return nil }
            return entries
        }
        #expect(listed("b.go\t3\n\n1 entries") == 1)
        #expect(listed("b.go\t3\nc.go\t4\n\n2 entries") == 2)
        #expect(listed("0 entries") == 0)
        #expect(listed("b.go\t3\nc.go\t4\n\n2 of 5 entries (offset 0) — more with list_dir(offset=2)") == 2)
        #expect(listed("0 of 5 entries (offset 5) — more with list_directory(offset=5)") == 0)
        #expect(listed("d.go\t3\n\n1 of 5 entries (offset 4)") == 1)
        #expect(listed("2 entries.md\t9\nb.go\t3\nc.go\t4\n\n3 entries") == 3)
        #expect(listed("0 entries.md\t9\n\n1 of 4 entries (offset 3)") == 1)
        #expect(listed("b.go\t3\nc.go\t4\n\n2 entries\n") == 2)
        #expect(listed("2 entries.md\t9\n") == 1)
        #expect(listed("b.go\t3\nc.go\t4\n2 entries.md\t9") == 3)
        #expect(listed("0 entries\nb.go\nc.go") == 3)
        #expect(listed("2 entries (notes)\t9\n") == 1)
        #expect(listed("b.go\t3\n2 of 5 entries (draft)\t9") == 2)
        #expect(listed("b.go\nc.go\n") == 2)
    }

    @Test func taskListChangesOnlyForANonEmptyChange() {
        let reads: [[String: JSONValue]] = [
            [:], ["action": "view"], ["action": "append", "tasks": []], ["action": "update", "updates": []],
            ["action": "frobnicate", "tasks": [["description": "x"]]], ["add": [], "update": []],
        ]
        for args in reads { #expect(!taskListChanges(args)) }
        #expect(taskListChanges(["add": [["description": "x"]]]))
        #expect(taskListChanges(["update": [["id": 1, "notes": "n"]]]))
        #expect(taskListChanges(["action": "append", "tasks": [["description": "x"]]]))
    }

    @Test func jobStatusesNameTheCommandsOwnOutcome() {
        #expect(JobOutcome(status: "command_exited_nonzero", reason: nil) == .commandFailed)
        #expect(JobOutcome(status: "command_killed", reason: nil) == .commandKilled)
        #expect(JobOutcome(status: "failed", reason: "exit_nonzero") == .commandFailed)
        #expect(JobOutcome(status: "failed", reason: "killed_by_signal: SIGKILL") == .commandKilled)
        #expect(JobOutcome(status: "failed", reason: "launch") == .other("failed"))
        #expect(JobOutcome(status: "running", reason: nil) == .other("running"))
    }

    @Test func otherJobToolsNameTheirOperation() {
        let step = makeItem("j", "commandExecution") {
            $0.toolName = "job_frobnicate"
            $0.argumentsJSON = #"{"operation":"spin"}"#
        }
        #expect(ToolSummary(step) == .job(toolName: "job_frobnicate", operation: "spin"))
        let list = makeItem("l", "commandExecution") {
            $0.toolName = "job_list"
            $0.argumentsJSON = #"{"status":["running","failed"]}"#
        }
        #expect(ToolSummary(list) == .jobList(statusFilter: ["running", "failed"]))
        let read = makeItem("r", "commandExecution") {
            $0.toolName = "job_read_output"
            $0.argumentsJSON = #"{"job_id":"job_x"}"#
        }
        #expect(ToolSummary(read) == .jobStatus(job: "job_x", status: nil))
    }

    @Test func askUserReadsTheShorthandAndRejectsMalformedQuestions() {
        func summary(_ json: String) -> ToolSummary {
            ToolSummary(makeItem("a", "commandExecution") {
                $0.toolName = "ask_user"
                $0.argumentsJSON = json
            })
        }
        let option = #"{"label":"Yes","detail":"Do it"}"#
        #expect(
            summary(#"{"questions":[{"header":"Deploy","question":"Ship?","options":[\#(option)]},{"header":"Notify","question":"Tell?","options":[\#(option)]}]}"#)
                == .askUser(headers: ["Deploy", "Notify"]))
        #expect(summary(#"{"question":"Ship?","options":[\#(option)],"header":"Deploy"}"#) == .askUser(headers: ["Deploy"]))
        #expect(summary(#"{"questions":[{"question":"no options, no header"}]}"#) == .askUser(headers: nil))
        #expect(summary(#"{"questions":[{"question":"Ship?","options":[\#(option)]}]}"#) == .askUser(headers: [nil]))
        #expect(summary("not json") == .askUser(headers: nil))
    }

    @Test func aDelegateCallReadsAsItsIntent() {
        let step = makeItem("d", "commandExecution") {
            $0.toolName = "delegate"
            $0.description = "  Fix the race  "
        }
        #expect(ToolSummary(step) == .delegate(intent: "Fix the race", name: nil))
    }

    @Test func aCallThatNamesNothingHasNoTarget() {
        func summary(_ tool: String) -> ToolSummary {
            ToolSummary(makeItem("x", "commandExecution") {
                $0.toolName = tool
                $0.argumentsJSON = "{}"
            })
        }
        #expect(summary("read_file") == .readFile(path: nil, lines: nil))
        #expect(summary("grep") == .grep(pattern: nil, path: ".", globFilter: nil, hits: nil))
        #expect(summary("list_dir") == .listDir(path: nil, pattern: nil, entries: nil))
        #expect(summary("edit_file") == .editFile(path: nil, diff: nil))
        #expect(summary("shell") == .shell(command: nil))
        #expect(summary("web_fetch") == .webFetch(url: nil, bytes: nil))
        #expect(summary("use_skill") == .useSkill(name: nil))
        #expect(summary("compact_context") == .housekeeping(.clearCompactionNote, target: nil))
    }

    @Test func aRejectedGoalTransitionPreservesItsRecordedOutcome() {
        let step = makeItem("goal", "commandExecution") {
            $0.toolName = "update_goal"
            $0.argumentsJSON = #"{"status":"blocked"}"#
            $0.output = "The goal for this session is already terminal (complete)."
        }
        #expect(ToolSummary(step) == .housekeeping(.unchangedGoal, target: nil))
    }
}
