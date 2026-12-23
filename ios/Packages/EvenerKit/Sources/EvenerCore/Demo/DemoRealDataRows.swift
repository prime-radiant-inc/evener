import AppWireTypes
import Foundation

// A session shaped like a real hub's transcript, where the rows are less
// tidy than the authored stories: a failed call inside an action group, a
// hook that exited nonzero, notices in a run, a watch whose note is a whole
// sentence, a job's ending that starts a turn of its own, a quiet note, a
// notice too long for one line beside a short one, and a warning with no
// place in a turn. Beside it, a session most of whose many calls failed, and
// one that ends in an error too long for one line.
// Only the `transcriptRows` scenario holds them.

extension DemoHub {
    /// The ref of the transcript-rows scenario's session with the uneven rows.
    public nonisolated static var transcriptRowsRef: String {
        let identity = DemoWorld.transcriptRowsIdentity
        return "\(DemoValue.localSource):\(DemoWorld.sessionID(title: identity.title, in: identity.project))"
    }
}

extension DemoWorld {
    static let transcriptRowsIdentity = (project: DemoProjects.harbor, title: "Tidy the hook notes and watch the build")

    func addTranscriptRowsSession() {
        let session = addSession(Self.transcriptRowsIdentity.title, in: Self.transcriptRowsIdentity.project, minutesAgo: 20)
        let note = "Tell me as soon as the race run reports a failing test in the dispatcher package, and include which endpoint it was retrying"
        addFinishedJob(to: session, command: "go test ./internal/dispatch/... -race -count=5",
                       intent: "Run the dispatcher tests under the race detector", minutesAgo: 6,
                       output: "--- FAIL: TestRetryBudget/endpoint_07 (0.00s)\n", exitCode: 1)
        let job = session.jobs.last!.row
        let watchID = "watch_\(DemoIDs.hex(of: "watch:\(session.id)", count: 8))"
        session.watches = [SessionWatch(
            ownerRef: session.ref, sourceRef: session.ref, receiverRef: session.ref, state: .armed,
            watch: EvenerWatchInfo(id: watchID, source: job.jobId, target: "self", note: note,
                                   outputMatch: #"(?m)^--- FAIL:[^\n]*"#, deliveries: 1,
                                   createdAt: DemoTime.rfc3339(nowMs - 6 * 60_000), active: true))]
        let hookFailed = ThreadItem(
            type: DemoValue.systemMessage,
            text: "PostToolUse hook impeccable Edit|Write command exit 127",
            description: "Hook ran", status: DemoValue.completed, exitCode: 127, eventKind: .hookCompleted)
        func steer(_ text: String, _ kind: SteeringKind) -> ThreadItem {
            ThreadItem(type: DemoValue.steering, text: text, status: DemoValue.completed, steeringKind: kind.rawValue)
        }
        addHistory(session, [DemoTurnScript(input: .user("Tidy the hook notes, then watch the dispatcher tests."), rounds: [
            // Four ordinary calls fold into an action group, including the
            // call that fails.
            DemoRound(prose: "Reading the notes before touching them.", tools: [
                DemoTools.read("docs/hooks.md", "Read the hook notes", "# Hooks\n"),
                DemoTools.read("docs/watches.md", "Read the watch notes", "# Watches\n"),
                DemoTools.grep("hook", in: "docs", "Look for other mentions", "docs/hooks.md:1:# Hooks\n"),
                DemoTool(name: "memory_write", arguments: #"{"scope":"personal"}"#, intent: "Save what I learned",
                         error: "memory_write: arguments did not match the schema.\nRequired arguments: file_path (string), when (string)",
                         summaryTarget: "memory_write"),
            ]),
            DemoRound(preface: [hookFailed], prose: "Editing the hook notes.", tools: [
                DemoTools.edit("docs/hooks.md", old: "# Hooks", new: "# Hooks and watches", "Retitle the notes"),
            ]),
            // Two notices in a row, a note to the agent, then a thought.
            DemoRound(preface: [
                steer("Run make lint before pushing.", .hookContext),
                steer("The docs build checks every relative link.", .hookContext),
                steer("Keep the summary to two sentences.", .noteHandoff),
            ], thinking: "The notes are tidy. What is left is to see whether the race run passes.",
                      prose: "Checking on the race run."),
            DemoRound(preface: [Self.watchFire(jobID: job.jobId, watchID: watchID,
                                               reason: "output_match: --- FAIL: TestRetryBudget/endpoint_07 (0.00s)",
                                               note: note)],
                      prose: "The run failed on endpoint 07, as the watch said."),
        ]),
        // The race run's ending reaches the agent as a turn of its own,
        // whose first row stands straight under the last turn's reply.
        DemoTurnScript(input: .none, rounds: [
            DemoRound(preface: [Self.jobEnded(session.jobs.last!)],
                      prose: "The race run has ended; endpoint 07 is its only failure."),
        ]),
        // The agent ends a turn quietly, with a note and its commentary.
        DemoTurnScript(input: .none, rounds: [DemoRound(preface: [quietNote])]),
        // A system notice too long for one line, then a short one, an error
        // in a turn that went on, and a warning.
        DemoTurnScript(input: .none, rounds: [DemoRound(preface: [longNotice, shortNotice, errorNotice, warningNotice])]),
        ])
        markSeen(session)
    }

    /// A conversation with one action group, whose count and failed count
    /// have two digits each: together they do not fit one line of a phone at
    /// the largest text size the app draws. Most of its reads fail as
    /// read_file does on a file that is not there: with the system's error
    /// (agent/execenv/local_files.go, ReadFileRichAndBytesCtx).
    func addManyFailuresSession() {
        let project = DemoProjects.harbor
        let session = addSession("Collect the receivers' retry notes", in: project, minutesAgo: 500)
        let documented = ["billing", "orders", "payouts", "shipping"]
        let undocumented = [
            "alerts", "carts", "catalog", "coupons", "email", "fraud", "inventory", "ledger", "loyalty", "pricing",
            "profiles", "push", "refunds", "reports", "returns", "reviews", "search", "sms", "support", "tax",
        ]
        let reads = (documented + undocumented).sorted().map { receiver -> DemoTool in
            let path = "receivers/\(receiver)/retries.md"
            var read = DemoTools.read(path, "Read the \(receiver) notes", "1\t# Retries\n")
            if undocumented.contains(receiver) {
                read.output = ""
                read.error = "open \(project.workingDir)/\(path): no such file or directory"
            }
            return read
        }
        addHistory(session, [exchange(
            "Which receivers have retry notes?", [DemoRound(prose: "Reading them all.", tools: reads)],
            answer: "Four of the 24 do: billing, orders, payouts and shipping.")])
        markSeen(session)
    }

    /// A conversation that ends in an error too long for one line: the
    /// session stopped because its last turn's completion never reached the
    /// disk (agent/session_fail_closed.go, announceFailClosedOn).
    func addLongErrorSession() {
        let project = DemoProjects.harbor
        let session = addSession("Rotate the delivery logs", in: project, minutesAgo: 510)
        let transcript = "/Users/demo/.local/state/evener/projects/\(project.key)/sessions/\(session.id).transcript.jsonl"
        let stopped = ThreadItem(
            type: DemoValue.systemMessage,
            text: "session stopped: its transcript cannot record what it shows: a turn completion could not be made durable after retrying: sync transcript durability barrier: sync \(transcript): input/output error",
            description: "Session stopped", status: DemoValue.completed, eventKind: .error)
        addHistory(session, [DemoTurnScript(input: .user("Rotate the delivery logs weekly."), rounds: [
            DemoRound(prose: "The delivery logs now rotate every Sunday."),
            DemoRound(preface: [stopped]),
        ])])
        markSeen(session)
    }

    /// An error the session reported in a turn that did not fail, as the
    /// hub's overlay records one (internal/appoverlay/notices.go).
    private var errorNotice: ThreadItem {
        ThreadItem(
            type: DemoValue.systemMessage, text: "The race run's log could not be copied to the hub.",
            description: "Log copy failed", status: DemoValue.completed, eventKind: .error)
    }

    /// A warning the session raised in a turn, as the hub's overlay records
    /// one: its message as the text, its title and hint on raw.warning.
    private var warningNotice: ThreadItem {
        ThreadItem(
            type: DemoValue.systemMessage, text: "The host's disk is 96% full.", description: "Low disk space",
            status: DemoValue.completed,
            raw: ["warning": ["source": "daemon", "title": "Low disk space",
                              "hint": "Free space on the host before the next build."]],
            eventKind: .warning)
    }

    private var quietNote: ThreadItem {
        ThreadItem(
            type: DemoValue.systemMessage, text: "The race run is at 40 of 100 passes with no failures. Nothing to do yet.",
            status: DemoValue.completed,
            raw: ["commentary": "Two tests are skipped on purpose; neither touches the retry budget."],
            eventKind: .quietYield)
    }

    private var longNotice: ThreadItem {
        ThreadItem(
            type: DemoValue.systemMessage,
            text: "The daemon restarted while this turn was running, so it cannot tell whether the last tool call finished; run `git diff` on the hook notes before trusting the edit.",
            status: DemoValue.completed, eventKind: .turnUncertain)
    }

    private var shortNotice: ThreadItem {
        ThreadItem(
            type: DemoValue.systemMessage, text: "Stopped by the person.", status: DemoValue.completed,
            eventKind: .interrupted)
    }
}
