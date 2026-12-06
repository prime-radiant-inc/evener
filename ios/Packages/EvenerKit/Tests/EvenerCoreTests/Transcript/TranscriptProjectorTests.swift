import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from appwire-client/typescript/transcriptProjector.test.ts, the
// cases that hold at the tools preset.

@Suite struct TranscriptProjectorTests {
    @Test func toolCallsAreFullItemsWhetherFailedOrActive() {
        let projected = entries([
            makeTurn([
                makeItem("failed-tool", "commandExecution", status: "failed") { $0.description = "Run checks" },
                makeItem("active-tool", "commandExecution", status: "inProgress") { $0.description = "Keep checking" },
                makeItem("blank-intent", "commandExecution") { $0.description = "   " },
            ])
        ])
        #expect(projected.map(\.id) == ["failed-tool", "active-tool", "blank-intent"])
        #expect(projected.map(\.kind.name) == ["item", "item", "item"])
    }

    @Test func questionsAndApprovalsAreCriticalAtEveryState() {
        let names = ["ask_user", "approval", "permission_request", "request_approval", "sandbox_approval", "sandbox_escalation"]
        let projected = entries([
            makeTurn(names.map { name in makeItem(name, "commandExecution") { $0.toolName = name } })
        ])
        #expect(projected.map(\.kind.name) == Array(repeating: "critical", count: names.count))
    }

    @Test func preservesConversationAndUnknownItemsInSourceOrder() {
        let projected = entries([
            makeTurn([
                makeItem("u", "userMessage", text: "hi"),
                makeItem("a", "agentMessage", text: "hello"),
                makeItem("future", "futureItem", text: "?"),
                makeItem("w", "warning", text: "careful"),
                makeItem("s", "steering", text: "steer") { $0.steeringKind = "hook-context" },
            ])
        ])
        #expect(projected.map(\.id) == ["u", "a", "future", "w", "s"])
        #expect(projected.map(\.kind.name) == ["item", "item", "item", "critical", "critical"])
    }

    @Test func informationalWarningsAndRepairNoticesAreHidden() {
        let projected = entries([
            makeTurn([
                makeItem("budget", "warning", text: "Clamped") { $0.warning = ItemWarning(code: "context_budget") },
                makeItem("notice", "systemMessage", text: "Clamped") {
                    $0.eventKind = .warning
                    $0.raw = ["warning": ["code": "mcp_reconnected"]]
                },
                makeItem("repair", "systemMessage", text: "Fixed") { $0.eventKind = .toolRepair },
                makeItem("uncoded", "warning", text: "Look") { $0.warning = ItemWarning(code: nil) },
                makeItem("uncoded-notice", "systemMessage", text: "Look") { $0.eventKind = .warning },
            ])
        ])
        #expect(projected.map(\.id) == ["uncoded", "uncoded-notice"])
        #expect(projected.map(\.kind.name) == ["critical", "critical"])
    }

    @Test func routineSystemEventsHideAndUnknownEventsRender() {
        let kinds: [ThreadItemEventKind] = [
            .systemPrompt, .promptLoaded, .roundTimings, .notesContext, .environment, .pluginLoaded, .contextCompaction,
            .compaction, .skillActivated, .goalEnded, .forkSummary, .modelSwitch, .turnLimit, .loopDetection,
        ]
        var items = kinds.map { kind in makeItem(kind.rawValue, "systemMessage") { $0.eventKind = kind } }
        items.append(makeItem("future-event", "systemMessage") { $0.eventKind = ThreadItemEventKind(rawValue: "from_the_future") })
        items.append(makeItem("no-kind", "systemMessage", text: "plain"))
        let projected = entries([makeTurn(items)])
        #expect(projected.map(\.id) == ["future-event", "no-kind"])
    }

    @Test func criticalAndDecisionEventsShow() {
        let projected = entries([
            makeTurn([
                makeItem("error", "systemMessage") { $0.eventKind = .error },
                makeItem("warning", "systemMessage") { $0.eventKind = .warning },
                makeItem("interrupted", "systemMessage") { $0.eventKind = .interrupted },
                // An unconfirmed outcome's explanation is a terminal notice like
                // the interrupted marker: the row is the only place the turn
                // says its result was never confirmed, so it survives a
                // system-events-off verbosity instead of folding away.
                makeItem("uncertain", "systemMessage", text: "The harness stopped before its outcome was confirmed.") {
                    $0.eventKind = .turnUncertain
                },
                makeItem("decision", "systemMessage") { $0.eventKind = .approvalDecision },
                makeItem("quiet", "systemMessage") { $0.eventKind = .quietYield },
                makeItem("memory", "systemMessage") { $0.eventKind = .memoryContext },
            ])
        ])
        #expect(projected.map(\.kind.name) == ["critical", "critical", "critical", "critical", "item", "item", "item"])
    }

    @Test func onlyANonzeroHookExitShows() {
        let projected = entries([
            makeTurn([
                makeItem("clean", "systemMessage") {
                    $0.eventKind = .hookCompleted
                    $0.exitCode = 0
                },
                makeItem("silent", "systemMessage") { $0.eventKind = .hookCompleted },
                makeItem("failed", "systemMessage") {
                    $0.eventKind = .hookCompleted
                    $0.exitCode = 2
                },
            ])
        ])
        #expect(projected.map(\.id) == ["failed"])
        #expect(projected.map(\.kind.name) == ["critical"])
    }

    @Test func daemonSteeringAndPeopleSteeringBothShow() {
        let projected = entries([
            makeTurn([
                makeItem("daemon", "steering") { $0.steeringKind = "hook-context" },
                makeItem("human", "steering") { $0.source = "user" },
                makeItem("parent", "steering") { $0.source = "parent" },
            ])
        ])
        #expect(projected.map(\.kind.name) == ["critical", "critical", "critical"])
    }

    @Test func aLiveCurrentThoughtIsALiveTraceRow() {
        let live = makeTurn(
            [makeItem("think", "reasoning", text: "in flight", status: "inProgress")], status: "inProgress")
        #expect(entries([live]).map(\.kind.name) == ["thinking-live"])
    }

    @Test func settledSupersededAndStaleThoughtsAreSettledTraceRows() {
        let settled = makeTurn([
            makeItem("a", "reasoning", text: "first"), makeItem("b", "reasoning", text: "second"),
        ])
        #expect(entries([settled]).map(\.kind.name) == ["thinking", "thinking"])

        let superseded = makeTurn(
            [makeItem("think", "reasoning", status: "inProgress"), makeItem("agent", "agentMessage", text: "answer")],
            status: "inProgress")
        #expect(entries([superseded]).map(\.kind.name) == ["thinking", "item"])

        let stale = makeTurn([makeItem("think", "reasoning", text: "stale", status: "inProgress")])
        #expect(entries([stale]).map(\.kind.name) == ["thinking"])
    }

    @Test func aThoughtOnATerminalTurnOrAFailedThoughtIsRedacted() {
        let interrupted = makeTurn(
            [makeItem("think", "reasoning", text: "cut short", status: "inProgress")], status: "interrupted")
        #expect(entries([interrupted]).map(\.kind.name) == ["critical-redacted"])

        let failed = makeTurn([makeItem("think", "reasoning", text: "broke", status: "failed")])
        #expect(entries([failed]).map(\.kind.name) == ["critical-redacted"])
    }

    @Test func statusFieldsDecideActivityNotProse() {
        let turn = makeTurn(
            [
                makeItem("active", "reasoning", text: "not an active marker", status: "inProgress"),
                makeItem("failed", "futureItem", text: "not a failure marker", status: "failed"),
            ], status: "interrupted")
        #expect(entries([turn]).map(\.kind.name) == ["critical-redacted", "item"])
    }

    @Test func aTerminalTurnWithNothingVisibleKeepsItsLastItem() {
        let interrupted = makeTurn(
            [makeItem("hidden-system", "systemMessage") { $0.eventKind = .pluginLoaded }], status: "interrupted",
            error: TurnError(message: "structured interruption"))
        let projected = entries([interrupted])
        #expect(projected.map(\.id) == ["hidden-system"])
        #expect(projected.map(\.kind.name) == ["critical"])

        let failedThought = makeTurn([makeItem("prompt", "systemMessage") { $0.eventKind = .promptLoaded }], status: "failed")
        #expect(entries([failedThought]).map(\.id) == ["prompt"])
    }

    @Test func theFallbackNeverResurrectsAHiddenNoticeWhereTheErrorRenders() {
        let budget = makeItem("budget", "warning", text: "Clamped") { $0.warning = ItemWarning(code: "context_budget") }
        let repair = makeItem("repair", "systemMessage") { $0.eventKind = .toolRepair }
        for item in [budget, repair] {
            let withError = makeTurn([item], status: "failed", error: TurnError(message: "model call failed"))
            #expect(entries([withError]).isEmpty)
            // Without an error there is no end cap, so the turn keeps its row.
            let errorless = makeTurn([item], status: "failed")
            #expect(entries([errorless]).map(\.id) == [item.id])
        }
        let notes = makeTurn([makeItem("notes", "systemMessage") { $0.eventKind = .notesContext }], status: "failed")
        #expect(entries([notes]).isEmpty)
    }

    @Test func aMemoryRefreshShowsEvenInAFailedTurn() {
        for status in ["failed", "interrupted"] {
            let turn = makeTurn(
                [makeItem("memory", "systemMessage") { $0.eventKind = .memoryContext }], status: status,
                error: TurnError(message: "model call failed"))
            #expect(entries([turn]).map(\.kind.name) == ["item"])
        }
    }

    @Test func aStreamedReplyKeepsItsKeyWhenHistoryRecordsItsRound() {
        let streaming = makeItem("stream:r1/0:agentMessage", "agentMessage", text: "Looking", status: "inProgress") {
            $0.roundId = "r1"
        }
        let recorded = makeItem("item_assistant_1_0", "agentMessage", text: "Looking") { $0.roundId = "r1" }
        let live = entries([makeTurn([streaming])]).last?.key
        #expect(live == "round:r1:agentMessage")
        #expect(entries([makeTurn([recorded])]).last?.key == live)
    }

    @Test func onlyARoundsFirstReplyTakesTheRoundKey() {
        let projected = entries([
            makeTurn([
                makeItem("stream:r1/0:agentMessage", "agentMessage", text: "first") { $0.roundId = "r1" },
                makeItem("item_assistant_1_1", "agentMessage", text: "second") { $0.roundId = "r1" },
                makeItem("stream:preview", "agentMessage", text: "preview") {
                    $0.roundId = "r2"
                    $0.callId = "call_1"
                },
            ])
        ])
        #expect(projected.map(\.key) == ["round:r1:agentMessage", "item_assistant_1_1", "stream:preview"])
    }

    @Test func aThoughtKeepsItsKeyAcrossAttemptResetAndRecording() {
        func thought(_ id: String, _ status: String) -> ProjectedEntry? {
            entries([makeTurn([makeItem(id, "reasoning", status: status) { $0.roundId = "r-thought" }])]).first
        }
        let keys = [
            thought("stream:r-thought/0:reasoning", "inProgress"),
            thought("stream:r-thought/1:reasoning", "inProgress"),
            thought("item_reasoning_1_0", "completed"),
        ].map { $0?.key }
        #expect(keys == Array(repeating: "round:r-thought:reasoning", count: 3))

        let multiple = entries([
            makeTurn([
                makeItem("item_reasoning_1_0", "reasoning") { $0.roundId = "r-thought" },
                makeItem("item_reasoning_1_1", "reasoning") { $0.roundId = "r-thought" },
                makeItem("item_assistant_1_0", "agentMessage") { $0.roundId = "r-thought" },
            ])
        ])
        #expect(multiple.map(\.key) == ["round:r-thought:reasoning", "item_reasoning_1_1", "round:r-thought:agentMessage"])
    }

    @Test func roundKeysAreClaimedOnceAcrossTurns() {
        let projected = entries([
            makeTurn([makeItem("a", "agentMessage") { $0.roundId = "r1" }], id: "t1"),
            makeTurn([makeItem("b", "agentMessage") { $0.roundId = "r1" }], id: "t2"),
        ])
        #expect(projected.map(\.key) == ["round:r1:agentMessage", "b"])
    }
}

@Suite struct ItemFailureTests {
    @Test func errorTextOrFailureStatusIsAFailureAndAnExitAloneIsNot() {
        #expect(hasItemFailure(makeItem("e", "commandExecution") { $0.error = "denied" }))
        #expect(!hasItemFailure(makeItem("blank", "commandExecution") { $0.error = "  \n" }))
        #expect(hasItemFailure(makeItem("f", "commandExecution", status: "failed")))
        #expect(hasItemFailure(makeItem("i", "commandExecution", status: "interrupted")))
        let exitOnly = makeItem("x", "commandExecution") { $0.exitCode = 1 }
        #expect(!hasItemFailure(exitOnly))
        #expect(isExitOnly(exitOnly))
        #expect(!isExitOnly(makeItem("clean", "commandExecution") { $0.exitCode = 0 }))
        #expect(!isExitOnly(makeItem("both", "commandExecution") {
            $0.exitCode = 1
            $0.error = "boom"
        }))
    }

    @Test func anItemWithoutItsOwnStatusFollowsItsTurn() {
        let bare = makeItem("bare", "commandExecution", status: nil)
        #expect(isActiveItem(bare, turnStatus: "inProgress"))
        #expect(!isActiveItem(bare, turnStatus: "completed"))
        #expect(!isActiveItem(makeItem("done", "commandExecution"), turnStatus: "inProgress"))
        #expect(isActiveItem(makeItem("running", "commandExecution", status: "inProgress"), turnStatus: "completed"))
    }

    @Test func anOpenTurnShowsRunningOnlyWhileItIsTheRunningTurn() {
        let open = makeTurn([], id: "t1", status: "inProgress")
        #expect(displayTurnStatus(open, runningTurnId: "t1") == "inProgress")
        #expect(displayTurnStatus(open, runningTurnId: nil) == "interrupted")
        #expect(displayTurnStatus(makeTurn([], id: "t2", status: "failed"), runningTurnId: nil) == "failed")
    }
}
