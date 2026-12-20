import AppWireTypes
import Testing
@testable import EvenerCore

@Suite struct TranscriptVerbosityTests {
    @Test func cachedTurnsChangeDetailWithoutLosingTheConversation() throws {
        let tool = try ToolWire.load(path: "agent/testdata/subagentwire/calls.json").step("call_delegate_1")
        let notification = try notificationWire().item("delegate-reported")
        let thought = makeItem("thought", "reasoning", text: "Check the existing call") { $0.roundId = "round-1" }
        let reply = makeItem("reply", "agentMessage", text: "Ready to inspect")
        let turn = makeTurn([thought, tool, notification, reply])
        let cache = TranscriptTimelineCache()
        for level in [TranscriptVerbosity.tools, .chat, .intent, .activity, .full, .tools] {
            let rows = TranscriptRows.unrolled(cache.timeline(turns: [turn], verbosity: level))
            #expect(rows.contains { $0.id == reply.id })
            #expect(rows.contains { $0.id == thought.id } == (level != .chat))
            if level != .chat {
                #expect(rows.first(where: { $0.id == thought.id })?.key == "round:round-1:reasoning")
            }
            #expect(rows.contains { $0.id == notification.id } == (level != .chat))
            if level == .chat {
                #expect(!rows.contains { $0.id == tool.id })
                continue
            }
            let call = try #require(rows.first { $0.id == tool.id })
            guard case .activity(let activity) = call.content else { Issue.record(); return }
            #expect(activity.intentOnly == (level == .intent))
        }
    }

    @Test @MainActor func thePhoneFollowsMobileDefaultsAndRetainsAnExplicitOverride() {
        let persistence = InMemoryPersistence()
        let settings = AppSettings(persistence: persistence)
        #expect(settings.transcriptOverride == nil)
        settings.transcriptOverride = .full
        #expect(AppSettings(persistence: persistence).transcriptOverride == .full)
    }

    @Test func presetsKeepParentHandoffsAndSeparateRoutineDiagnosticsFromRepairs() throws {
        let events = try systemEventWire()
        let repair = try events.item("tool-repair")
        let parent = try events.item("steer-from-parent")
        let report = try notificationWire().item("delegate-reported")
        let timing = makeItem("timing", "systemMessage") { $0.eventKind = .roundTimings }
        let turn = makeTurn([repair, parent, report, timing])
        for level in TranscriptVerbosity.allCases {
            let ids = projectTranscript([turn], verbosity: level).flatMap(\.entries).map(\.id)
            #expect(ids.contains(parent.id))
            #expect(ids.contains(report.id) == (level != .chat))
            #expect(ids.contains(repair.id) == (level == .full))
            #expect(!ids.contains(timing.id))
        }
        let terminal = makeTurn([report], status: "failed")
        #expect(projectTranscript([terminal], verbosity: .chat).flatMap(\.entries).isEmpty)
    }

    @Test func chatKeepsAuthoredConversationWhileHidingTranscriptMachinery() {
        let user = makeItem("user", "userMessage", text: "Fix the parser")
        let humanSteer = makeItem("human-steer", "steering", text: "Keep the change small") { $0.source = "user" }
        let thought = makeItem("thought", "reasoning", text: "Inspect the parser")
        let tool = makeItem("tool", "commandExecution") { $0.toolName = "shell"; $0.description = "Run the checks" }
        let reply = makeItem("reply", "agentMessage", text: "The parser is fixed")
        let question = makeItem("question", "commandExecution") { $0.toolName = "ask_user" }
        let approval = makeItem("approval", "commandExecution") { $0.toolName = "approval" }
        let notice = makeItem("notice", "systemMessage") { $0.eventKind = .pluginLoaded }
        let daemonSteer = makeItem("daemon-steer", "steering") { $0.source = "daemon" }
        let parentSteer = makeItem("parent-steer", "steering", text: "The parent found the parser") { $0.source = "parent" }
        let turn = makeTurn(
            [user, humanSteer, thought, tool, reply, question, approval, notice, daemonSteer, parentSteer])

        #expect(projectTranscript([turn], verbosity: .chat).flatMap(\.entries).map(\.id)
            == [user.id, humanSteer.id, tool.id, reply.id, parentSteer.id])
        let rows = TranscriptTimelineCache().timeline(turns: [turn], verbosity: .chat)
        #expect(rows.map(\.id) == [user.id, humanSteer.id, tool.id, reply.id, parentSteer.id])
        #expect(rows.allSatisfy { row in
            switch row.content {
            case .user, .assistant: true
            case .notice(let notice): notice.origin == .steering
            case .activity(let activity): activity.intentOnly && !isOwnRowTool(activity)
            default: false
            }
        })

    }

    @Test func chatKeepsWhatThePersonMustNotMiss() {
        let user = makeItem("user", "userMessage", text: "Fix the parser")
        let decision = makeItem("decision", "systemMessage") { $0.eventKind = .approvalDecision }
        let warning = makeItem("warning", "warning", text: "Rate limited")
        let error = makeItem("error", "systemMessage", text: "The sandbox refused a write") { $0.eventKind = .error }
        let attention = makeItem("attention", "systemMessage", text: "The context window is almost full") {
            $0.eventKind = .warning
        }
        let quiet = makeItem("quiet", "systemMessage", text: "Nothing to do yet.") { $0.eventKind = .quietYield }
        let failedHook = makeItem("failed-hook", "systemMessage", text: "exit 127") {
            $0.eventKind = .hookCompleted
            $0.exitCode = 127
        }
        let hook = makeItem("hook", "systemMessage", text: "ok") {
            $0.eventKind = .hookCompleted
            $0.exitCode = 0
        }
        let context = makeItem("context", "steering", text: "Run make lint.") {
            $0.steeringKind = SteeringKind.hookContext.rawValue
        }
        let handoff = makeItem("handoff", "steering", text: "Keep it short.") {
            $0.steeringKind = SteeringKind.noteHandoff.rawValue
        }
        let plugin = makeItem("plugin", "systemMessage") { $0.eventKind = .pluginLoaded }
        let turn = makeTurn(
            [user, decision, warning, error, attention, quiet, failedHook, hook, context, handoff, plugin],
            status: "failed", error: TurnError(message: "The model provider is overloaded"))
        var allHooks = TranscriptVerbosity.chat
        allHooks.advanced.hookExits = .all

        for chat in [TranscriptVerbosity.chat, allHooks] {
            let rows = TranscriptTimelineCache().timeline(turns: [turn], verbosity: chat)
            // Decisions, warnings, errors and quiet notes stay; so does a hook
            // that failed. Hook context, handed-over notes, a hook that
            // succeeded and routine notices stay out, as before.
            #expect(rows.map(\.id) == [
                user.id, decision.id, warning.id, error.id, attention.id, quiet.id, failedHook.id,
                failureRowID(turnId: turn.id),
            ])
        }
    }

    @Test func aFailedCallAtChatIsTheRowIntentShows() throws {
        let failed = makeItem("failed", "commandExecution") {
            $0.toolName = "memory_write"; $0.description = "Save what I learned"; $0.status = "failed"
        }
        let turn = makeTurn([failed])
        func call(at level: TranscriptVerbosity) -> Activity? {
            let rows = TranscriptRows.unrolled(TranscriptTimelineCache().timeline(turns: [turn], verbosity: level))
            guard case .activity(let activity) = rows.first(where: { $0.id == failed.id })?.content else { return nil }
            return activity
        }
        let chat = try #require(call(at: .chat))
        let intent = try #require(call(at: .intent))
        #expect(intent.intentOnly)
        #expect(chat.intentOnly == intent.intentOnly)
        #expect(chat.state == .failed)
    }

    private func isOwnRowTool(_ activity: Activity) -> Bool {
        activity.family == .tool && ["ask_user", "delegate"].contains(activity.toolName)
    }

    @Test @MainActor func changingTheOpenConversationPreservesItsDraftAndResetsDisclosures() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        harness.app.router.open(DemoHub.ref(of: .long))
        let scope = try #require(hub.conversation)
        let presentation = scope.presentation
        try await settled("demo conversation loaded") { presentation.isReady }
        try scope.composer.setText("Check the next attempt")
        func thoughts() -> [(id: String, open: Bool)] {
            presentation.blocks.compactMap { block in
                guard case .row(let row, let open) = block.content, case .activity(let item) = row.content,
                      item.family == .reasoning else { return nil }
                return (block.id, open)
            }
        }
        let thought = try #require(thoughts().first)
        #expect(!thought.open)
        hub.transcriptDisplay.setLocal(.activity)
        try await settled("the open conversation adopts Activity") { presentation.arrangedVerbosity == .activity }
        #expect(thoughts().allSatisfy { !$0.open })
        hub.transcriptDisplay.setLocal(.full)
        try await settled("thought opens") { thoughts().contains { $0.id == thought.id && $0.open } }
        presentation.toggle(thought.id)
        #expect(thoughts().contains { $0.id == thought.id && !$0.open })
        presentation.leftEnd()
        presentation.settled(on: thought.id)
        hub.transcriptDisplay.setLocal(.chat)
        try await settled("chat hides the thought") { thoughts().isEmpty }
        #expect(presentation.startBlockID != nil && presentation.startBlockID != thought.id)
        #expect(scope.composer.draft.text == "Check the next attempt")
    }

    @Test func customCategoriesAndTurnAccountingChangeAnAlreadyProjectedTurn() throws {
        let call = makeItem("call", "commandExecution") { $0.toolName = "shell"; $0.description = "test fixture" }
        let hook = makeItem("hook", "systemMessage") { $0.eventKind = .hookCompleted; $0.exitCode = 0 }
        let prompt = makeItem("prompt", "systemMessage") { $0.eventKind = .systemPrompt }
        let notice = makeItem("env", "systemMessage") { $0.eventKind = .environment }
        var turn = makeTurn([call, hook, prompt, notice])
        turn.durationMs = 456
        turn.usage = EvenerUsage(inputTokens: 72, outputTokens: 15)
        turn.cost = "$0.001"
        var detail = TranscriptVerbosity.tools
        detail.content = .init(kind: .custom, custom: .init())
        let cache = TranscriptTimelineCache()
        #expect(cache.timeline(turns: [turn], verbosity: detail).isEmpty)
        detail.content.custom?.toolIntent = true
        detail.advanced = .init(roundTimings: true, tokenCounts: true, estimatedCost: true,
                                systemEvents: true, promptEvents: true, hookExits: .successful)
        let rows = cache.timeline(turns: [turn], verbosity: detail)
        #expect(Set(rows.map(\.id)).isSuperset(of: [call.id, hook.id, prompt.id, notice.id]))
        guard case let .metrics(duration, usage, cost) = rows.last?.content else { Issue.record(); return }
        #expect(duration == turn.durationMs && usage == turn.usage && cost == turn.cost)
        detail.advanced.tokenCounts = false
        guard case let .metrics(_, hidden, _) = cache.timeline(turns: [turn], verbosity: detail).last?.content else {
            Issue.record(); return
        }
        #expect(hidden == nil)
    }

    @Test func chatHidesTurnAccountingWhilePreservingDiagnosticSelections() {
        let reply = makeItem("reply", "agentMessage", text: "Ready")
        var turn = makeTurn([reply])
        turn.durationMs = 456
        turn.usage = EvenerUsage(inputTokens: 72, outputTokens: 15)
        turn.cost = "$0.001"
        var display = TranscriptVerbosity.tools
        display.advanced = .init(roundTimings: true, tokenCounts: true, estimatedCost: true, hookExits: .noneValue)
        let cache = TranscriptTimelineCache()

        display.content.level = .chat
        #expect(cache.timeline(turns: [turn], verbosity: display).map(\.id) == [reply.id])

        display.content.level = .tools
        let rows = cache.timeline(turns: [turn], verbosity: display)
        guard case let .metrics(duration, usage, cost) = rows.last?.content else { Issue.record(); return }
        #expect(duration == turn.durationMs && usage == turn.usage && cost == turn.cost)
    }

    @Test @MainActor func aLongToolRunGroupsClosedAtChatAndOpenedElsewhere() throws {
        let calls = (0..<5).map { i in
            makeItem("shell-\(i)", "commandExecution") {
                $0.toolName = "shell"
                $0.callId = $0.id
            }
        }
        let turn = makeTurn(calls)
        let rows = TranscriptRows.session(TranscriptRows.timeline(turns: [turn]), turns: [turn], calendar: .current)
        func group(_ level: TranscriptVerbosity, toggled: Set<String> = []) throws -> (id: String, open: Bool) {
            let blocks = TranscriptBlock.arrange(rows: rows, opened: toggled, verbosity: level) { _ in nil }
            for block in blocks {
                if case .actionGroup(_, let open) = block.content { return (block.id, open) }
            }
            throw FixtureError.malformed("missing action group")
        }
        let chat = try group(.chat)
        #expect(!chat.open)
        #expect(try group(.intent).open)
        let opened = TranscriptBlock.arrange(rows: rows, opened: [chat.id], verbosity: .chat) { _ in nil }
        #expect(opened.compactMap { block -> Bool? in
            if case .step(_, let open) = block.content { return open }
            return nil
        } == [false, false, false, false, false])

        for level in [TranscriptVerbosity.tools, .activity, .full] {
            let blocks = TranscriptBlock.arrange(rows: rows, verbosity: level) { _ in nil }
            #expect(try group(level).open)
            let steps = blocks.compactMap { block -> Bool? in
                if case .step(_, let open) = block.content { return open }
                return nil
            }
            #expect(steps.count == calls.count)
            #expect(steps.allSatisfy { $0 == (level != .tools) })
        }
    }
}
