import AppWireTypes
import EvenerMarkdown
import Foundation
import Testing
@testable import EvenerCore

// Translated from toolEvidence.test.ts and editDiff.test.ts, and replayed on
// the recorded toolwire calls.

@Suite struct ToolEvidenceWireTests {
    let wire: ToolWire

    init() throws {
        wire = try ToolWire.load()
    }

    private func evidence(_ callId: String) throws -> ToolEvidence {
        ToolEvidence(try wire.step(callId), cwd: wire.cwd)
    }

    @Test func anEditShowsADiffSynthesizedFromItsStrings() throws {
        guard case .edit(let path, let diff, let stats) = try evidence("call_edit_file") else {
            Issue.record("not an edit")
            return
        }
        #expect(path == "agent/tree.go")
        #expect(stats == DiffStats(added: 3, removed: 1))
        #expect(diff.lines.filter { $0.kind == .added }.count == 3)
        #expect(diff.lines.filter { $0.kind == .removed }.count == 1)
        #expect(diff.lines.prefix(2).allSatisfy { $0.kind == .fileHeader })
    }

    @Test func aPatchShowsItsFilesAndChanges() throws {
        guard case .patch(let files, let diff, let stats) = try evidence("call_apply_patch") else {
            Issue.record("not a patch")
            return
        }
        #expect(files == ["agent/tree.go", "agent/tree_drain.go"])
        #expect(stats == DiffStats(added: 2, removed: 0))
        #expect(diff.lines.filter { $0.kind == .added }.count == 2)
    }

    @Test func aFileSearchLooksInTheWorkingFolderWhenItNamesNoFolder() throws {
        guard case .search(let glob) = try evidence("call_glob") else {
            Issue.record("not a search")
            return
        }
        #expect(glob.place == ".")
        guard case .search(let grep) = try evidence("call_grep_capped") else {
            Issue.record("not a search")
            return
        }
        #expect(grep.place == "agent/tree.go")
        let blank = SearchEvidence(tool: .listDir, pattern: nil, path: "", globFilter: nil, lines: [])
        #expect(blank.place == ".")
    }

    @Test func aWebSearchLooksInNoFolder() {
        let web = SearchEvidence(tool: .webSearch, pattern: "swift", path: "src", globFilter: nil, lines: [])
        #expect(web.place == nil)
    }

    @Test func aSearchWithAPatternShowsItsFolderBesideThePattern() throws {
        guard case .search(let grep) = try evidence("call_grep_capped") else {
            Issue.record("not a search")
            return
        }
        #expect(grep.placeBesidePattern == grep.place)
        // Without a pattern the folder is the page's subject, not a second line.
        let bare = SearchEvidence(tool: .listDir, pattern: nil, path: "agent", globFilter: nil, lines: [])
        #expect(bare.placeBesidePattern == nil)
        let web = SearchEvidence(tool: .webSearch, pattern: "swift", path: "src", globFilter: nil, lines: [])
        #expect(web.placeBesidePattern == nil)
    }

    @Test func aWriteShowsItsContent() throws {
        #expect(try evidence("call_write_file") == .written(path: "agent/tree_order.go", content: "package agent\n"))
    }

    @Test func aCommandShowsItsOutputWithoutTheFooterAndItsExit() throws {
        let step = try wire.step("call_shell_failed")
        guard case .command(let command) = ToolEvidence(step, cwd: wire.cwd) else {
            Issue.record("not a command")
            return
        }
        #expect(command.command == "test -f agent/missing.go")
        #expect(command.exitCode == toolExitCode(step))
        #expect(command.exitCode != 0)
        #expect(!command.output.text.contains("[exit"))

        guard case .command(let windowed) = try evidence("call_shell_windowed") else {
            Issue.record("not a command")
            return
        }
        #expect(windowed.output.windowed)
        guard case .command(let timedOut) = try evidence("call_shell_timeout") else {
            Issue.record("not a command")
            return
        }
        #expect(timedOut.output.timedOut)
        #expect(timedOut.output.stillRunning)
        #expect(!timedOut.output.stoppedOnTimeout)
    }

    @Test func aReadShowsTheFileContent() throws {
        let step = try wire.step("call_read_file")
        #expect(ToolEvidence(step) == .file(path: "agent/tree.go", content: step.output, images: []))
    }

    @Test func searchesShowTheirParametersAndLines() throws {
        guard case .search(let grep) = try evidence("call_grep") else {
            Issue.record("not a search")
            return
        }
        #expect(grep.tool == .grep)
        #expect(grep.pattern == "func settle")
        #expect(grep.path == "agent")
        #expect(grep.globFilter == "*.go")
        #expect(!grep.lines.isEmpty)
        guard case .search(let webSearch) = try evidence("call_web_search") else {
            Issue.record("not a search")
            return
        }
        #expect(webSearch.tool == .webSearch)
        #expect(webSearch.lines.count == 2)
    }

    @Test func aFetchShowsItsUrlSizeAndAnswer() throws {
        guard case .fetch(let url, let bytes, let text) = try evidence("call_web_fetch") else {
            Issue.record("not a fetch")
            return
        }
        #expect(url == "https://example.com/release-notes")
        #expect(bytes == 48213)
        #expect(text?.isEmpty == false)
    }

    @Test func aSkillShowsWhatItLoaded() throws {
        guard case .skill(let context) = try evidence("call_use_skill") else {
            Issue.record("not a skill")
            return
        }
        #expect(context.name == "systematic-debugging")
        #expect(!context.instructions.isEmpty)
    }

    @Test func aPageIsAboutWhatItsCallActedOn() throws {
        #expect(try evidence("call_use_skill").subject == "systematic-debugging")
        #expect(try evidence("call_edit_file").subject == "agent/tree.go")
        // A patch of several files has no one subject.
        #expect(try evidence("call_apply_patch").subject == nil)
        // A search is about its pattern, in the working folder it named or `.`.
        #expect(try evidence("call_glob").subject == "agent/**/*_test.go")
        #expect(try evidence("call_list_dir").subject == "agent")
        let bare = ToolEvidence.search(SearchEvidence(tool: .listDir, pattern: nil, path: nil, globFilter: nil, lines: []))
        #expect(bare.subject == ".")
        let web = ToolEvidence.search(SearchEvidence(tool: .webSearch, pattern: nil, path: "src", globFilter: nil, lines: []))
        #expect(web.subject == nil)
    }

    @Test func aSkillCompanionDocumentIsStillAboutTheSkillItWasAskedFor() throws {
        let item = makeItem("doc", "commandExecution") {
            $0.toolName = "use_skill"
            $0.argumentsJSON = #"{"skill_name":"systematic-debugging","doc":"notes.md"}"#
            $0.output = #"<skill-doc>{"path":"notes.md"}</skill-doc>"#
        }
        let evidence = ToolEvidence(item)
        #expect(evidence.subject == nil)
        #expect(evidence.subject(requestedBy: ToolSummary(item), agent: nil) == "systematic-debugging")
        // The canonical name wins when the skill itself was loaded.
        let loaded = try self.evidence("call_use_skill")
        let requested = ToolSummary.useSkill(name: "alias")
        #expect(loaded.subject(requestedBy: requested, agent: nil) == loaded.subject)
    }

    @Test func aNamedLaunchBeforeItsReceiptIsAboutTheNameItWasGiven() {
        func launch(_ arguments: String) -> (ToolEvidence, ToolSummary) {
            // As recorded in progress (agent/testdata/subagentwire/calls.json).
            let item = makeItem("launch", "commandExecution") {
                $0.toolName = "delegate"
                $0.argumentsJSON = arguments
            }
            return (ToolEvidence(item), ToolSummary(item))
        }
        let (named, namedSummary) = launch(#"{"intent":"Fix race","name":" settle-race ","prompt":"p"}"#)
        #expect(named.subject(requestedBy: namedSummary, agent: nil) == "settle-race")
        let (blank, blankSummary) = launch(#"{"intent":"Fix race","name":"  ","prompt":"p"}"#)
        #expect(blank.subject(requestedBy: blankSummary, agent: nil) == nil)
        let (missing, missingSummary) = launch(#"{"prompt":"p"}"#)
        #expect(missing.subject(requestedBy: missingSummary, agent: nil) == nil)
        // A resolved agent's name wins; an agent known only by its id is no subject.
        let resolved = InlineAgent(target: .transcript("work:survey"), name: "survey")
        #expect(named.subject(requestedBy: namedSummary, agent: resolved) == "survey")
        let idOnly = InlineAgent(target: .delegateID("dlg_1"), name: "dlg_1")
        #expect(named.subject(requestedBy: namedSummary, agent: idOnly) == "settle-race")
        #expect(missing.subject(requestedBy: missingSummary, agent: idOnly) == nil)
    }

    @Test func taskListsShowWhatChangedAndTheList() throws {
        guard case .taskList(let touches, let tasks) = try evidence("call_task_list_done") else {
            Issue.record("not a task list")
            return
        }
        #expect(touches.map(\.change) == [.done, .started])
        #expect(tasks?.isEmpty == false)
        guard case .taskList(let viewed, _) = try evidence("call_task_list_view") else {
            Issue.record("not a task list")
            return
        }
        #expect(viewed.isEmpty)
    }

    @Test func questionsAndWatchesShowTheirStructure() throws {
        guard case .questions(let questions) = try evidence("call_ask_user") else {
            Issue.record("not questions")
            return
        }
        #expect(questions.first?.header == "Deploy")
        #expect(questions.first?.options.isEmpty == false)
        guard case .watch(let operation, let state) = try evidence("call_watch_list") else {
            Issue.record("not a watch")
            return
        }
        #expect(operation == "list")
        let list = try #require(WatchToolResult(operation: operation, state: state))
        #expect(list.rows.map(\.id) == ["watch_fixture_1", "watch_fixture_2"])
        #expect(list.rows.map(\.source) == ["self", "self"])
        #expect(list.rows.map(\.state) == [.watching, .watching])
        for (callID, expected) in [("call_watch_timer", WatchToolResult.Row.State.watching),
                                   ("call_watch_inspect", .watching), ("call_watch_clear", .cleared)] {
            guard case .watch(let operation, let state) = try evidence(callID) else {
                Issue.record("Missing watch result for \(callID)")
                continue
            }
            let row = try #require(WatchToolResult(operation: operation, state: state)?.rows.first)
            #expect(row.id == "watch_fixture_1")
            #expect(row.state == expected)
            if operation == "create" { #expect(row.delay == 300) }
        }
    }

    @Test func mcpAndUnknownToolsShowTheirRawArgumentsAndOutput() throws {
        for callId in ["call_mcp", "call_mcp_hyphenated", "call_unknown"] {
            let step = try wire.step(callId)
            #expect(ToolEvidence(step) == .raw(argumentsJSON: step.argumentsJSON, output: step.output), "\(callId)")
        }
    }

    @Test func notesPreferTheStoredTextAndKeepOnlyAdditionalEvidence() throws {
        var step = try wire.step("call_unknown")
        step.toolName = "notes_agent_set"
        step.argumentsJSON = #"{"content":"attempt","intent":"  audit  ","extra":3}"#
        step.description = "audit"
        step.raw = ["agentNote": "  **stored**"]
        step.output = "confirmation\n\nrepeat warning"
        guard case .housekeeping(let body) = ToolEvidence(step) else { Issue.record("missing note"); return }
        #expect(body.change == .note("  **stored**"))
        #expect(body.intent == nil && body.additionalArguments == ["extra": 3])
        #expect(body.output == "repeat warning")
        step.error = "denied"
        #expect(ToolEvidence(step) == .raw(argumentsJSON: step.argumentsJSON, output: step.output))
    }

    @Test func notesReadContentAndAcceptTheLegacyNoteSpelling() throws {
        var step = try wire.step("call_unknown")
        step.toolName = "notes_agent_set"
        step.description = "clear"
        step.argumentsJSON = #"{"content":"","intent":"clear"}"#
        step.raw = ["agentNote": ""]
        guard case .housekeeping(let cleared) = ToolEvidence(step) else { Issue.record("missing cleared note"); return }
        #expect(cleared.change == .note(nil))
        #expect(cleared.additionalArguments.isEmpty)

        step.raw = nil
        step.argumentsJSON = #"{"note":"legacy wording"}"#
        guard case .housekeeping(let legacy) = ToolEvidence(step) else { Issue.record("missing legacy note"); return }
        #expect(legacy.change == .note("legacy wording"))
        #expect(legacy.additionalArguments.isEmpty)
    }

    @Test func compactionDistinguishesAnEmptySkillSelectionAndPreservesMalformedFields() throws {
        var step = try wire.step("call_unknown")
        step.toolName = "compact_context"
        step.argumentsJSON = #"{"note_to_self":" ","compaction_instructions":7,"reload_skills":[],"intent":false}"#
        guard case .housekeeping(let body) = ToolEvidence(step) else { Issue.record("missing request"); return }
        #expect(body.change == .compaction(note: " ", instructions: nil, reloadSkills: []))
        #expect(body.additionalArguments == ["compaction_instructions": 7, "intent": false])
        #expect(ToolSummary(step) == .housekeeping(.compact, target: nil))
        step.argumentsJSON = "[]"
        guard case .housekeeping(let original) = ToolEvidence(step) else { Issue.record("missing raw arguments"); return }
        #expect(original.rawArguments == step.argumentsJSON)
    }

    @Test func linkEvidenceUsesTheAcceptedIdentityAndKeepsTheRequestedIDOnFailure() throws {
        var step = try wire.step("call_unknown")
        step.toolName = "urls_add"
        step.argumentsJSON = #"{"url":"https://requested.test","label":"requested","intent":"check link"}"#
        step.raw = ["id": "url-2", "url": "https://stored.test"]
        guard case .housekeeping(let body) = ToolEvidence(step) else { Issue.record("missing link"); return }
        #expect(body.change == .addedURL("https://stored.test", label: nil, id: "url-2"))
        #expect(body.intent == "check link" && body.additionalArguments.isEmpty)
        step.toolName = "urls_remove"
        step.argumentsJSON = #"{"id":"url-1"}"#
        guard case .housekeeping(let removed) = ToolEvidence(step) else { Issue.record("missing removal"); return }
        #expect(removed.change == .removedURL(id: "url-2"))
        step.status = "failed"
        #expect(ToolEvidence(step) == .raw(argumentsJSON: step.argumentsJSON, output: step.output))
    }

    @Test func aMarkdownPreviewKeepsWholeScalarsAtItsUTF16Budget() {
        let text = String(repeating: "x", count: 7_999)
        #expect(HousekeepingEvidence.preview(text + "🧑‍💻") == text + "…")
        #expect(HousekeepingEvidence.preview(text + "q") == text + "q")
    }
}

@Suite struct ToolOutputRuleTests {
    @Test func theShellFooterIsReadOnlyFromTheTail() {
        let read = shellOutput("hello\n[exit 2 · timed out]\n")
        #expect(read.text == "hello")
        #expect(read.exitCode == 2)
        #expect(read.timedOut)
        #expect(read.stoppedOnTimeout)
        // A bracket the command printed itself is output.
        let printed = shellOutput("[exit 9] in the middle\nmore output")
        #expect(printed.exitCode == nil)
        #expect(printed.text == "[exit 9] in the middle\nmore output")
        let running = shellOutput("partial\n[still running as job_3]")
        #expect(running.stillRunning)
        // A system reminder before the footer is not output.
        let reminded = shellOutput("out\n<system-reminder>be careful</system-reminder>\n[exit 0]")
        #expect(reminded.text == "out")
        // An intervention after a blank line is not the tool's tail.
        let intervened = shellOutput("out\n[exit 1]\n\nYou have now made this same call 3 times.")
        #expect(intervened.exitCode == 1)
        #expect(intervened.text == "out")
    }

    @Test func theBufferedTrailerReadsTooAndDropsTheEnvironmentsBlock() {
        let buffered = shellOutput(
            "partial\n[ERROR: Command timed out after 500ms. Partial output is shown above.]\nexit_code=-1 duration_ms=500 timed_out=true\n"
        )
        #expect(buffered.text == "partial")
        #expect(buffered.exitCode == -1)
        #expect(buffered.timedOut)
        let crlf = shellOutput("a\r\nexit_code=3 duration_ms=1 timed_out=false")
        #expect(crlf.text == "a")
        #expect(crlf.exitCode == 3)
    }

    @Test func outputTailsCutAtEachBlankLineFromTheEnd() {
        #expect(outputTails("a\n\nb\n\nc") == ["a\n\nb\n\nc", "a\n\nb", "a"])
        #expect(outputTails("plain") == ["plain"])
    }

    @Test func aJSONResultIsReadBeforeAnIntervention() {
        #expect(toolJSONResult(#"{"id":"job_1"}"#)?.string("id") == "job_1")
        #expect(toolJSONResult("{\"id\":\"job_1\"}\n\nYou have now made this same call twice.")?.string("id") == "job_1")
        #expect(toolJSONResult("not json") == nil)
    }

    @Test func webFetchResultsNeedOneOfTheirFields() {
        #expect(webFetchResult(#"{"answer":"A","url":"https://x","size_bytes":12}"#) == WebFetchResult(text: "A", url: "https://x", bytes: 12))
        #expect(webFetchResult(#"{"content":"raw page"}"#)?.text == "raw page")
        #expect(webFetchResult(#"{"other":1}"#) == nil)
    }

    @Test func readRangesComeFromBoundsOrNumberedOutput() {
        #expect(readLineRange(["offset": 5, "limit": 3], output: "") == LineRange(first: 5, last: 7))
        #expect(readLineRange([:], output: "     1\ta\n     2\tb\n     3\tc") == LineRange(first: 1, last: 3))
        #expect(readLineRange([:], output: "a\nb\n") == LineRange(first: 1, last: 2))
        #expect(readLineRange([:], output: "") == nil)
        #expect(readLineRange(["offset": .int(.max), "limit": .int(.max)], output: "") == nil)
        #expect(readLineRange(["offset": .int(.max), "limit": 2], output: "") == nil)
        #expect(readLineRange([:], output: "0\ta\n9223372036854775807\tb") == nil)
        #expect(readLineRange(["offset": 2_000_000, "limit": 500], output: "") == LineRange(first: 2_000_000, last: 2_000_499))
        #expect(isBinaryPayload("[image: shot.png, base64 data follows]\niVBOR"))
    }

    @Test func diffStatsSkipTheFlatDiffsHeaders() {
        let text = editDiff(path: "a.go", edits: [EditOperation(oldString: "x\ny", newString: "z")]).patchText
        #expect(text == "--- a.go\n+++ a.go\n-x\n-y\n+z")
        #expect(diffStats(text) == DiffStats(added: 1, removed: 2))
        let deletion = editDiff(path: "a.go", edits: [EditOperation(oldString: "x\n", newString: "")]).patchText
        #expect(deletion == "--- a.go\n+++ a.go\n-x")
        #expect(diffStats(deletion) == DiffStats(added: 0, removed: 1))
        #expect(editDiff(path: "a.go", edits: [EditOperation(oldString: "", newString: "x")]).patchText == "--- a.go\n+++ a.go\n+x")
        let blank = editDiff(path: "a.go", edits: [EditOperation(oldString: "x\n", newString: "z\n\n")]).patchText
        #expect(blank == "--- a.go\n+++ a.go\n-x\n+z\n+")
        #expect(diffStats(blank) == DiffStats(added: 2, removed: 1))
        let blankEnding = editDiff(path: "a.go", edits: [EditOperation(oldString: "\r", newString: "\r\n")])
        #expect(DiffStats(blankEnding) == DiffStats(added: 1, removed: 1))
        #expect(diffStats(blankEnding.patchText) == DiffStats(added: 1, removed: 1))
        let batch = editDiff(
            path: "a.go", edits: [EditOperation(oldString: "a", newString: "b"), EditOperation(oldString: "c", newString: "d")]).patchText
        #expect(batch.contains("@@ edit 1 @@"))
        #expect(batch.contains("@@ edit 2 @@"))
        #expect(diffStats(batch) == DiffStats(added: 2, removed: 2))
        // A removed line that looks like a header is still a removal.
        #expect(diffStats(editDiff(path: "a", edits: [EditOperation(oldString: "-- x", newString: "")]).patchText) == DiffStats(added: 0, removed: 1))
    }

    @Test func editOperationsReadEditsOrTheHistoricalPair() {
        #expect(editOperations(["edits": [["old_string": "a", "new_string": "b"]]]) == [EditOperation(oldString: "a", newString: "b")])
        #expect(editOperations(["edits": []]) == nil)
        #expect(editOperations(["edits": [["old_string": "a"]]]) == nil)
        #expect(editOperations(["edits": [["old_string": "a", "new_string": "b", "replace_all": "yes"]]]) == nil)
        #expect(editOperations(["new_string": "b"]) == [EditOperation(oldString: "", newString: "b")])
        #expect(editOperations([:]) == nil)
    }

    @Test func patchFilesComeFromTheirHeadersOnce() {
        let patch = "*** Begin Patch\n*** Update File: a.go\n@@\n-x\n+y\n*** Add File: b.go\n+z\n*** Update File: a.go\n*** End Patch"
        #expect(patchFiles(patch) == ["a.go", "b.go"])
    }

    @Test func patchFilesHaveNoWhitespaceAroundTheirPaths() {
        let patch = "*** Begin Patch\n*** Update File:  release notes.md \n@@\n-x\n+y\n*** Update File: release notes.md\n@@\n-y\n+z\n*** End Patch"
        #expect(patchFiles(patch) == ["release notes.md"])
    }

    @Test func commandOutputCarriesItsANSIStyling() {
        let evidence = CommandEvidence(command: "ls", output: ShellOutput(text: "\u{1B}[1mbold\u{1B}[0m"), exitCode: 0)
        #expect(String(evidence.styledOutput.characters) == "bold")
    }
}

/// The subject of a page about a job, a watch or a message: a name a person
/// knows the thing by, never an id.
@Suite struct CallSubjectTests {
    let wire: ToolWire

    init() throws {
        wire = try ToolWire.load()
    }

    private func subject(_ item: ItemModel, agent: InlineAgent? = nil, jobs: [JobActivityJob] = [],
                         delegates: [SessionDelegate] = [], watches: [SessionWatch] = []) -> CallSubject? {
        CallSubject(summary: ToolSummary(item), evidence: ToolEvidence(item), agent: agent,
                    session: SessionSubjects(jobs: jobs, delegates: delegates, watches: watches))
    }

    private func watchCall(_ operation: String, raw: JSONValue) -> ItemModel {
        makeItem("watch", "commandExecution") {
            $0.toolName = "job_watch"
            $0.argumentsJSON = #"{"operation":"\#(operation)","watch_id":"watch_1"}"#
            $0.raw = raw
        }
    }

    private func sessionWatch(id: String, receiver: String, source: String, note: String = "") -> SessionWatch {
        SessionWatch(ownerRef: receiver, sourceRef: receiver, receiverRef: receiver, state: .ended,
                     watch: EvenerWatchInfo(id: id, source: source, target: "self", note: note))
    }

    private let vet = JobActivityJob(jobId: "job_fixture_1", description: "Vet the dispatcher", command: "  go vet ./...\n")
    private let survey = SessionDelegate(name: "retry-survey", delegateId: "dlg_survey", childRef: "work:survey")

    @Test func aJobCheckedOrStoppedIsAboutItsCommand() throws {
        for callID in ["call_job_status", "call_job_stop"] {
            #expect(subject(try wire.step(callID), jobs: [vet]) == .command("go vet ./..."), "\(callID)")
        }
    }

    @Test func anAgentsJobIsAboutTheAgent() throws {
        let status = try wire.step("call_job_status")
        let agent = InlineAgent(target: .transcript("work:survey"), name: "retry-survey")
        #expect(subject(status, agent: agent, jobs: [vet]) == .agent("retry-survey"))
        let byRoster = makeItem("status", "commandExecution") {
            $0.toolName = "job_status"
            $0.argumentsJSON = #"{"job_id":"dlg_survey"}"#
        }
        #expect(subject(byRoster, delegates: [survey]) == .agent("retry-survey"))
    }

    @Test func aJobTheSessionDoesNotNameHasNoSubject() throws {
        // The call names the job only by its id, and an id is never a subject.
        #expect(subject(try wire.step("call_job_status")) == nil)
        let idOnly = InlineAgent(target: .delegateID("dlg_1"), name: "dlg_1")
        #expect(subject(try wire.step("call_job_stop"), agent: idOnly) == nil)
        let commandless = JobActivityJob(jobId: "job_fixture_1", description: "Vet the dispatcher")
        #expect(subject(try wire.step("call_job_status"), jobs: [commandless]) == nil)
        let unnamed = SessionDelegate(delegateId: "dlg_survey", childRef: "work:survey")
        let byRoster = makeItem("status", "commandExecution") {
            $0.toolName = "job_status"
            $0.argumentsJSON = #"{"job_id":"dlg_survey"}"#
        }
        #expect(subject(byRoster, delegates: [unnamed]) == nil)
        // A delegate id under two child sessions names neither agent.
        let twin = SessionDelegate(name: "retry-survey-2", delegateId: "dlg_survey", childRef: "work:survey-2")
        #expect(subject(byRoster, delegates: [survey, twin]) == nil)
    }

    @Test func anInspectedWatchIsAboutItsNote() throws {
        #expect(subject(try wire.step("call_watch_inspect"), jobs: [vet]) == .note("Check the deploy finished."))
    }

    @Test func aWatchWithoutANoteIsAboutWhatItWatches() {
        func inspected(_ source: String) -> CallSubject? {
            subject(watchCall("inspect", raw: ["watch_id": "watch_1", "source": .string(source), "watching": true]),
                    jobs: [vet], delegates: [survey])
        }
        #expect(inspected("job_fixture_1") == .command("go vet ./..."))
        #expect(inspected("dlg_survey") == .agent("retry-survey"))
        #expect(inspected("self") == .thisSession)
        #expect(inspected("parent") == .parentSession)
        // A watch the app knows only by ids has no subject.
        #expect(inspected("job_unlisted") == nil)
    }

    @Test func aClearedWatchIsNamedByTheOneSessionWatchWithItsId() throws {
        let clear = try wire.step("call_watch_clear")
        let found = sessionWatch(id: "watch_fixture_1", receiver: "local:a", source: "job_fixture_1",
                                 note: "Tell me if vet fails")
        #expect(subject(clear, jobs: [vet], watches: [found]) == .note("Tell me if vet fails"))
        let noteless = sessionWatch(id: "watch_fixture_1", receiver: "local:a", source: "job_fixture_1")
        #expect(subject(clear, jobs: [vet], watches: [noteless]) == .command("go vet ./..."))
        // Two watches with that id: the app cannot tell which, so it names
        // what the clear's result says was watched.
        let other = sessionWatch(id: "watch_fixture_1", receiver: "local:b", source: "job_fixture_1",
                                 note: "Another receiver's watch")
        #expect(subject(clear, jobs: [vet], watches: [found, other]) == .thisSession)
        // A watch the session no longer lists is named by what it watched.
        #expect(subject(clear, jobs: [vet]) == .thisSession)
    }

    @Test func aClearOfAWatchKnownOnlyByIdsHasNoSubject() {
        let clear = watchCall("clear", raw: ["watch_id": "watch_1", "source": "job_unlisted", "watching": false,
                                             "replaced_existing": false, "fired": false])
        #expect(subject(clear) == nil)
    }

    @Test func aMessageIsAboutItsRecipient() {
        let send = makeItem("send", "commandExecution") {
            $0.toolName = "delegate_send"
            $0.argumentsJSON = #"{"to":"dlg_load","content":"Check every endpoint."}"#
        }
        let recipient = InlineAgent(target: .transcript("work:load"), name: "backoff-load-test")
        #expect(subject(send, agent: recipient) == .agent("backoff-load-test"))
        // A recipient known only by its id is no subject.
        let idOnly = InlineAgent(target: .delegateID("dlg_load"), name: "dlg_load")
        #expect(subject(send, agent: idOnly) == nil)
        #expect(subject(send) == nil)
        // The call's own record names a recipient the session cannot resolve.
        let named = makeItem("send", "commandExecution") {
            $0.toolName = "delegate_send"
            $0.argumentsJSON = #"{"to":"dlg_load","content":"Check every endpoint."}"#
            $0.raw = ["delegate_id": "dlg_load", "name": "backoff-load-test"]
        }
        #expect(subject(named) == .agent("backoff-load-test"))
    }

    @Test func aMessageSentWithTheRetiredToolIsAboutItsRecipient() {
        let send = makeItem("send", "commandExecution") {
            $0.toolName = "job_send_message"
            $0.argumentsJSON = #"{"target":"dlg_load","message":"Check every endpoint."}"#
        }
        #expect(ToolSummary(send) == .message(to: "dlg_load"))
        let recipient = InlineAgent(target: .transcript("work:load"), name: "backoff-load-test")
        #expect(subject(send, agent: recipient) == .agent("backoff-load-test"))
        #expect(subject(send) == nil)
    }

    @Test func onlyARecordedNameNamesAMessagesRecipient() {
        #expect(ToolSummary.message(to: "backoff-load-test").recipientName == "backoff-load-test")
        // An id or a session's ref is an address, not a name.
        #expect(ToolSummary.message(to: "dlg_load").recipientName == nil)
        #expect(ToolSummary.message(to: "local:worker").recipientName == nil)
        // So are the targets only the retired send took: a job's id and the
        // session aliases.
        for target in ["job_01KTYH8CF9ZCBHR8WCA3HHK8A7", "caller", "main", "watched"] {
            #expect(ToolSummary.message(to: target).recipientName == nil, "\(target)")
        }
        #expect(ToolSummary.message(to: nil).recipientName == nil)
    }

    @Test func otherCallsAreNotNamedHere() throws {
        #expect(subject(try wire.step("call_shell_failed"), jobs: [vet]) == nil)
        #expect(subject(try wire.step("call_watch_list"), jobs: [vet]) == nil)
    }
}
