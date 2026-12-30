import AppWireTypes
import Foundation

// The demo's world: fictional projects and the work a person would recognize
// in them. Everything is authored here and recorded through the same engine
// that plays live turns, so recorded and live history have the same shape.

extension DemoScenario {
    func build(in world: DemoWorld) {
        switch self {
        case .empty:
            return
        case .standard, .steadyBands:
            let steady = self == .steadyBands
            world.addProjects()
            world.addRecentWork()
            world.addRetryBudgetSession(live: true)
            world.addStreamingExportsSession(live: !steady)
            world.addColdStartProfiling()
            world.addCachePolicyQuestion()
            world.addBillingClientApproval()
            world.addSchedulerFailure()
            if steady {
                let working = DemoSessionAlias.working.identity
                world.sessions[DemoWorld.sessionID(title: working.title, in: working.project)]?.playback = nil
            }
        case .busy:
            world.addProjects()
            world.addRecentWork()
            world.addRetryBudgetSession(live: true)
            world.addStreamingExportsSession(live: true)
            world.addColdStartProfiling()
            world.addRollupBackfillSession()
            world.addReferenceDocsSession()
            world.addCachePolicyQuestion()
            world.addRateLimitQuestion()
            world.addBillingClientApproval()
            world.addSnapshotFileApproval()
            world.addSchedulerFailure()
            world.addLinkCheckFailure()
            world.addSmokeTestRun()
        case .idle:
            world.addProjects()
            world.addRecentWork()
            world.addRetryBudgetSession(live: false)
            world.addStreamingExportsSession(live: false)
        case .pagedActivity:
            DemoScenario.idle.build(in: world)
            world.delegatePageSize = 1
        case .transcriptRows:
            DemoScenario.idle.build(in: world)
            world.addTranscriptRowsSession()
            world.addManyFailuresSession()
            world.addLongErrorSession()
        case .approvalTesting:
            DemoScenario.standard.build(in: world)
            let working = DemoSessionAlias.working.identity
            world.sessions[DemoWorld.sessionID(title: working.title, in: working.project)]?.playback = nil

            let approval = DemoSessionAlias.approval.identity
            guard let session = world.sessions[DemoWorld.sessionID(title: approval.title, in: approval.project)] else {
                return
            }
            let path = "/Users/demo/src/shared-schemas/billing/v2/tax.proto"
            // Queue an independent request before the one that pauses the scripted turn.
            session.escalations.insert(SandboxEscalationRequested(
                threadId: session.id, ref: session.ref, escalationId: "esc_demo_tax_schema",
                mode: "workspace-write", tool: "edit_file", kind: "file_tool",
                deniedPath: path, requestedPath: path, command: ""), at: 0)
        case .queuedApproval:
            DemoScenario.approvalTesting.build(in: world)
            let approval = DemoSessionAlias.approval.identity
            guard let session = world.sessions[DemoWorld.sessionID(title: approval.title, in: approval.project)] else {
                return
            }
            for (name, text) in [
                ("changelog", "Update the billing client changelog."),
                ("totals", "Then check the invoice totals."),
                ("release", "Add a line to the release notes."),
            ] {
                session.queue.append(DemoQueueEntry(
                    id: "queue_\(session.nextQueueNumber)", clientMutationId: "demo-billing-\(name)",
                    text: text, input: [InputItem(type: "text", text: text)]))
                session.nextQueueNumber += 1
            }
            session.queueRevision += 1
        case .managerMessages:
            world.addProjects()
            let review = world.addSession("Review the fixes", in: DemoProjects.harbor, minutesAgo: 25, id: "review")
            review.manager = true
            world.addHistory(review, [world.exchange("Review the changes.", [], answer: "I assigned the [review](task:1).")])
            let release = world.addSession("Prepare the release", in: DemoProjects.harbor, minutesAgo: 20, id: "release")
            release.source = "studio"
            release.manager = true
            world.addHistory(release, [world.exchange("Prepare a release.", [], answer: "I assigned the [release notes](task:2).")])
            let worker = world.addSession("Write release notes", in: DemoProjects.harbor, minutesAgo: 15, id: "worker")
            let sender = SessionActor(kind: "manager", managerRef: release.ref)
            let summary = world.exchange("Summarize the fixes.", [], answer: "The summary is ready.", actor: sender)
            world.addHistory(worker, [summary])
            worker.pendingSteers = [PendingMutation(
                actor: SessionActor(kind: "manager", managerRef: review.ref), clientMutationId: "review-notes",
                method: WireMethod.turnSteer.name, input: [InputItem(type: "text", text: "Check the examples.")])]
            let text = "Add the upgrade steps."
            worker.queue = [DemoQueueEntry(id: "queue_1", clientMutationId: "upgrade", text: text,
                                           input: [InputItem(type: "text", text: text)], actor: sender)]
            worker.nextQueueNumber = 2
            worker.queueRevision = 1
        case .partialDelete:
            world.addPartialDeleteScenario()
        }
    }
}

enum DemoProjects {
    static let smokeTest = DemoProject(key: "proj-e04022b9bf", name: "harbor smoke tests",
        workingDir: "/Users/demo/tmp/evener-tests/harbor", branch: "main")
    static let harbor = DemoProject(key: "proj-7f3a91c2e0", name: "harbor", workingDir: "/Users/demo/src/harbor",
                                    branch: "retry-budget")
    static let ledgerline = DemoProject(key: "proj-2b84d07e19", name: "ledgerline",
                                        workingDir: "/Users/demo/src/ledgerline", branch: "streaming-exports")
    static let tidewater = DemoProject(key: "proj-c51e6a4f83", name: "tidewater",
                                       workingDir: "/Users/demo/src/tidewater", branch: "offline-tables")
    static let orchard = DemoProject(key: "proj-94d2b7f601", name: "orchard", workingDir: "/Users/demo/src/orchard",
                                     branch: "main")
    static let beaconDocs = DemoProject(key: "proj-e08c3d5a72", name: "beacon-docs",
                                        workingDir: "/Users/demo/src/beacon-docs", branch: "main")
    static let all = [harbor, ledgerline, tidewater, orchard, beaconDocs]
}

/// Tool calls with their arguments built by DemoToolArguments.
enum DemoTools {
    static func read(_ path: String, _ intent: String, _ output: String) -> DemoTool {
        DemoTool(name: "read_file", arguments: DemoToolArguments.readFile(path), intent: intent, output: output)
    }

    static func grep(_ pattern: String, in path: String, glob: String = "", _ intent: String, _ output: String)
        -> DemoTool
    {
        DemoTool(name: "grep", arguments: DemoToolArguments.grep(pattern, path: path, glob: glob), intent: intent,
                 output: output)
    }

    static func list(_ path: String, _ intent: String, _ output: String) -> DemoTool {
        DemoTool(name: "list_dir", arguments: DemoToolArguments.listDir(path), intent: intent, output: output)
    }

    static func shell(_ command: String, _ intent: String, _ output: String, exit: Int = 0) -> DemoTool {
        DemoTool(name: "shell", arguments: DemoToolArguments.shell(command), intent: intent, output: output,
                 exitCode: exit)
    }

    static func edit(_ path: String, old: String, new: String, _ intent: String) -> DemoTool {
        DemoTool(name: "edit_file", arguments: DemoToolArguments.editFile(path, old: old, new: new), intent: intent,
                 output: "Applied 1 edit to \(path).")
    }

    static func patch(_ patch: String, _ intent: String, _ output: String) -> DemoTool {
        DemoTool(name: "apply_patch", arguments: DemoToolArguments.applyPatch(patch), intent: intent, output: output)
    }

    /// web_fetch answers with a record: the cheap model's answer and the
    /// page's size (agent/tool_web_fetch.go).
    static func fetch(_ url: String, question: String, _ intent: String, answer: String, sizeBytes: Int) -> DemoTool {
        DemoTool(name: "web_fetch", arguments: DemoToolArguments.webFetch(url, question: question), intent: intent,
                 output: String(decoding: DemoWire.encode(WebFetchRecord(
                     answer: answer, url: url, contentType: "text/html", sizeBytes: sizeBytes)), as: UTF8.self))
    }

    private struct WebFetchRecord: Encodable {
        let answer: String
        let url: String
        let contentType: String
        let sizeBytes: Int
        enum CodingKeys: String, CodingKey {
            case answer, url
            case contentType = "content_type"
            case sizeBytes = "size_bytes"
        }
    }

    static func delegate(_ name: String?, prompt: String, id: String, child: String, _ intent: String) -> DemoTool {
        DemoTool(name: "delegate", arguments: DemoToolArguments.delegate(name: name, prompt: prompt), intent: intent,
                 output: "{\"delegate_id\":\"\(id)\",\"child_session_id\":\"\(child)\",\"status\":\"running\",\"transcript_ref\":\"local:\(child)\"}")
    }

    static func ask(_ question: DemoQuestion, _ intent: String) -> DemoTool {
        // The tool's acknowledgement (agent/session_tools_ask.go:26).
        DemoTool(name: "ask_user", arguments: DemoToolArguments.askUser(question), intent: intent,
                 output: "questions posted; answers arrive in the user's reply after your turn ends",
                 question: question)
    }

    /// A background test run that keeps writing output as a shell job.
    static func backgroundJob(_ command: String, _ intent: String, lines: [String], exit: Int = 0) -> DemoTool {
        DemoTool(name: "shell", arguments: DemoToolArguments.shell(command, background: true), intent: intent,
                 output: "Started background job.\n",
                 job: DemoJobScript(command: command, intent: intent, lines: lines, interval: .milliseconds(2500),
                                    exitCode: exit))
    }
}

/// ANSI color for command output, as terminals print it.
enum DemoANSI {
    static func green(_ text: String) -> String { "\u{1B}[32m\(text)\u{1B}[0m" }
    static func red(_ text: String) -> String { "\u{1B}[31m\(text)\u{1B}[0m" }
}

// MARK: Building blocks

extension DemoWorld {
    func addProjects() {
        projects = DemoProjects.all
    }

    /// An ended parent with two ended children, one of whose transcript
    /// cleanup fails, so a tree delete removes one child and keeps the other
    /// child and the parent.
    func addPartialDeleteScenario() {
        addProjects()
        let parent = addSession("Rework the webhook retry budget", in: DemoProjects.harbor, minutesAgo: 70,
                                id: "partial-parent")
        addHistory(parent, [exchange("The dispatcher retries the same delivery three times.",
                                     [], answer: "I capped the budget at two retries; the third waits in the queue.")])
        let ended = addDelegate(
            to: parent, name: "retry-budget-audit", description: "Audit the retry budget",
            task: "Read the dispatcher's retry budget and list what spends it.", running: false,
            minutesAgo: 55, report: "Two retries spend the budget; the third is a queue wait.",
            id: "partial-ended-child")
        let cleanup = addDelegate(
            to: parent, name: "backoff-load-test", description: "Measure backoff under load",
            task: "Run the backoff load test and report the tail latency.", running: false,
            minutesAgo: 45, report: "The receiver dropped the last batch; the retry stayed queued.",
            id: "partial-cleanup-child")
        ended.status = .ended
        cleanup.status = .ended
        parent.status = .ended
        markSeen(ended)
        markSeen(cleanup)
        markSeen(parent)
        deletesChildTranscripts = true
        cleanupFailureChildID = cleanup.id
    }

    func addSmokeTestRun() {
        projects.append(DemoProjects.smokeTest)
        let session = addSession("Verify the release build", in: DemoProjects.smokeTest, minutesAgo: 30)
        addHistory(session, [exchange("Run the release smoke tests.", [], answer: "All 18 checks passed.")])
        session.status = .ended
        markSeen(session)
    }

    @discardableResult
    func addSession(_ title: String, in project: DemoProject, minutesAgo: Int, model: DemoModelChoice? = nil,
                    parentID: String? = nil, id explicitID: String? = nil) -> DemoSession {
        let id = explicitID ?? Self.sessionID(title: title, in: project)
        let session = DemoSession(id: id, title: title, project: project, model: model ?? Self.models[0],
                                  parentID: parentID, status: .idle, createdAt: nowMs - minutesAgo * 60_000)
        sessions[id] = session
        return session
    }

    /// A session's id, fixed by the project and the title it starts with. It
    /// has the shape of a hub's own session ids, 22 letters and digits, which
    /// is what a client recognises a local session's ref by: a row with any
    /// other id cannot be archived.
    static func sessionID(title: String, in project: DemoProject) -> String {
        DemoIDs.hex(of: "\(project.key):\(title)", count: 22)
    }

    /// Adds one of the sessions other code opens by name.
    @discardableResult
    func addSession(_ alias: DemoSessionAlias, minutesAgo: Int, model: DemoModelChoice? = nil) -> DemoSession {
        addSession(alias.identity.title, in: alias.identity.project, minutesAgo: minutesAgo, model: model)
    }

    /// Records `scripts` one after another, the first `startMinutes` after
    /// the session's creation and the rest a few minutes apart, and returns
    /// when the last one ended.
    @discardableResult
    func addHistory(_ session: DemoSession, _ scripts: [DemoTurnScript], startMinutes: Int = 0,
                    gapMinutes: Int = 4) -> Int {
        var ms = session.createdAt + startMinutes * 60_000
        for script in scripts {
            ms = record(script, on: session, startMs: ms) + gapMinutes * 60_000
            if session.playback != nil { break }
        }
        session.contextUsed = min(150_000, session.snapshotLength * 3)
        return ms
    }

    /// The person has read everything the session said.
    func markSeen(_ session: DemoSession) {
        session.seenThrough = session.turnEndedAt
    }

    /// A short exchange: the agent receives a request, works, and answers.
    func exchange(_ ask: String, _ rounds: [DemoRound], answer: String, actor: SessionActor? = nil) -> DemoTurnScript {
        DemoTurnScript(input: .user(ask, actor: actor), rounds: rounds + [DemoRound(prose: answer)])
    }

    /// A delegate of `parent`, with the child session it runs in.
    @discardableResult
    func addDelegate(to parent: DemoSession, name: String, description: String, task: String, running: Bool,
                     minutesAgo: Int, report: String, id sessionID: String? = nil) -> DemoSession {
        let child = addSession(description, in: project(parent.projectKey) ?? DemoProjects.harbor,
                               minutesAgo: minutesAgo, model: Self.models[1], parentID: parent.id, id: sessionID)
        let id = "dlg_\(DemoIDs.hex(of: "delegate:\(parent.id):\(name)", count: 12))"
        let started = DemoTime.rfc3339(child.createdAt)
        // A stable delegate row (agent/session_activity_delegates.go:227-244):
        // `status` equals `lifecycle`, and a settled run has its outcome.
        let row = SessionDelegate(
            name: name, runGeneration: 1, projectionRevision: running ? 4 : 9,
            reportPreview: running ? "" : report, delegateId: id, ownerRef: parent.ref, rootRef: parent.ref,
            childRef: child.ref, description: description, task: task, type: "delegate",
            lifecycle: running ? DelegatePhase.running.rawValue : DelegatePhase.idle.rawValue,
            phase: running ? DelegatePhase.running.rawValue : DelegatePhase.idle.rawValue,
            status: running ? DelegatePhase.running.rawValue : DelegatePhase.idle.rawValue,
            outcome: running ? "" : DelegateOutcome.completed.rawValue, terminal: !running, resumable: true,
            model: child.model.modelRef, reasoningEffort: child.model.defaultEffort, runStartedAt: started,
            runEndedAt: running ? "" : DemoTime.rfc3339(child.createdAt + 9 * 60_000),
            latestActivityAt: DemoTime.rfc3339(running ? nowMs : child.createdAt + 9 * 60_000),
            latestIntent: running ? "Run the backoff load test against a failing receiver" : "",
            usage: EvenerUsage(inputTokens: 48_210, outputTokens: 6_930, cacheReadTokens: 31_400, totalTokens: 55_140))
        parent.delegates.append(DemoDelegate(row: row, childID: child.id))
        return child
    }

    /// A background job already running when the demo starts.
    func addRunningJob(to session: DemoSession, command: String, intent: String, startedMinutesAgo: Int,
                       written: [String], pending: [String]) {
        let started = nowMs - startedMinutesAgo * 60_000
        let jobID = "job_\(DemoIDs.hex(of: "job:\(session.id):\(command)", count: 12))"
        let row = JobActivityJob(
            jobId: jobID, ownerSessionId: session.id, ownerRef: session.ref, transcriptRef: "job:\(jobID)",
            type: "shell", status: JobStatus.running.rawValue, background: true, hasOutput: true,
            description: intent, command: command, startedAt: DemoTime.rfc3339Seconds(started),
            outputBytes: written.joined().utf8.count, lastOutputAt: DemoTime.rfc3339Seconds(nowMs))
        let job = DemoJob(row: row, intent: intent, lines: pending, startsAt: now + .seconds(3),
                          lineInterval: .seconds(3), exitCode: 0)
        job.output = written.joined()
        session.jobs.append(job)
    }

    /// A finished background job.
    func addFinishedJob(to session: DemoSession, command: String, intent: String, minutesAgo: Int, output: String,
                        exitCode: Int) {
        let started = nowMs - minutesAgo * 60_000
        let jobID = "job_\(DemoIDs.hex(of: "job:\(session.id):\(command):done", count: 12))"
        let row = JobActivityJob(
            jobId: jobID, ownerSessionId: session.id, ownerRef: session.ref, transcriptRef: "job:\(jobID)",
            type: "shell",
            status: exitCode == 0 ? JobStatus.completed.rawValue : JobStatus.commandExitedNonzero.rawValue,
            outcome: exitCode == 0 ? "success" : "failure", terminal: true, background: true, hasOutput: true,
            description: intent, command: command, startedAt: DemoTime.rfc3339Seconds(started),
            endedAt: DemoTime.rfc3339Seconds(started + 140_000), exitCode: exitCode, outputBytes: output.utf8.count,
            lastOutputAt: DemoTime.rfc3339Seconds(started + 140_000))
        let job = DemoJob(row: row, intent: intent, lines: [], startsAt: .zero, lineInterval: .seconds(3),
                          exitCode: exitCode)
        job.output = output
        session.jobs.append(job)
    }

    /// Starts the session's current turn and keeps it cycling through
    /// `scripts` while the demo runs.
    func keepWorking(_ session: DemoSession, _ scripts: [DemoTurnScript], idleGap: Duration = .seconds(25)) {
        session.cycle = DemoCycle(scripts: scripts, next: 1, idleGap: idleGap)
        play(scripts[0], on: session)
    }
}
