import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from systemEventCopy.test.ts, warnings.test.ts,
// approvalDecision.test.ts and memoryContext.test.ts against the recorded
// systemeventwire, memorycontextwire and summaryfailurewire fixtures. The
// reference compares the words; this compares the facts.

@Suite struct SystemEventWireTests {
    let wire: CaseFixture

    init() throws {
        wire = try systemEventWire()
    }

    @Test func aPluginLoadNamesThePluginOrNone() throws {
        #expect(SystemEvent(try wire.item("plugin-loaded")) == .pluginLoaded(name: "superpowers", text: nil))
        #expect(SystemEvent(try wire.item("plugin-loaded-unnamed")) == .pluginLoaded(name: nil, text: nil))
    }

    @Test func aCompactionReportsTokensElseTurnsElseNothing() throws {
        #expect(
            SystemEvent(try wire.item("context-compaction"))
                == .contextCompacted(tokensBefore: 412_000, tokensAfter: 38_000, turnsBefore: 40, turnsAfter: 5))
        #expect(
            SystemEvent(try wire.item("context-compaction-turns"))
                == .contextCompacted(tokensBefore: 0, tokensAfter: 0, turnsBefore: 40, turnsAfter: 5))
        #expect(SystemEvent(try wire.item("context-compaction-bare")) == .contextCompactedText(nil))
    }

    /// A count past any the hub sends reads as no count, so the notice says
    /// only that the pass ran instead of naming a number no Int holds.
    @Test func aCompactionCountPastTheWireBoundReadsAsNone() throws {
        var item = try wire.item("context-compaction")
        for huge: JSONValue in [.int(.max), .double(1e300), .int(-1)] {
            item.raw = ["compaction": ["est_tokens_before": huge, "est_tokens_after": 38_000, "turns_before": huge, "turns_after": 5]]
            #expect(SystemEvent(item) == .contextCompacted(tokensBefore: 0, tokensAfter: 38_000, turnsBefore: 0, turnsAfter: 5))
        }
        item.raw = ["compaction": ["est_tokens_before": .int(Int64(maxWireCount)), "est_tokens_after": 38_000]]
        #expect(SystemEvent(item) == .contextCompacted(tokensBefore: Double(maxWireCount), tokensAfter: 38_000, turnsBefore: 0, turnsAfter: 0))
    }

    @Test func compactionSummariesOpenToTheirMarkdown() throws {
        for name in ["compaction-summary", "compaction-checkpoint"] {
            let item = try wire.item(name)
            #expect(SystemEvent(item) == .compactionSummary(markdown: item.text))
        }
    }

    @Test func approvalsCarryTheirDecision() throws {
        guard case .approvalDecision(let allowed) = SystemEvent(try wire.item("approval-allowed")),
            case .approvalDecision(let denied) = SystemEvent(try wire.item("approval-denied"))
        else {
            Issue.record("approval events did not decode")
            return
        }
        #expect(allowed.approved)
        #expect(allowed.tool == "write_file")
        #expect(allowed.deniedPath == "/Users/j/sites/docs/index.md")
        #expect(!denied.approved)
        #expect(denied.tool == "read_file")
        #expect(denied.deniedPath == "/etc/hosts")
    }

    @Test func everyOtherEventKeepsItsText() throws {
        let repair = try wire.item("tool-repair")
        #expect(SystemEvent(repair) == .other(kind: .toolRepair, text: repair.text))
    }

    @Test func aLongNoticeOpensInItsLineUnlessItIsTheAgentsToRead() {
        func notice(_ kind: ThreadItemEventKind, _ text: String) -> Notice {
            Notice(
                origin: .system, family: .lifecycle, tone: .system, steeringKind: nil, labelledSteeringKind: nil,
                fromParent: false, eventKind: kind, exitCode: nil, text: text,
                event: .other(kind: kind, text: text), notifications: nil, hint: nil, decidedAt: nil)
        }
        func opensInItsLine(_ notice: Notice) -> Bool { notice.opensInItsLine(folding: notice.foldedText) }
        let long = String(repeating: "word ", count: 40)
        #expect(opensInItsLine(notice(.turnUncertain, long)))
        #expect(!opensInItsLine(notice(.turnUncertain, "short")))
        // A prompt or an environment is named by its line and opens under it.
        for kind in [ThreadItemEventKind.systemPrompt, .promptLoaded, .environment] {
            let prompt = notice(kind, long)
            #expect(!opensInItsLine(prompt), "\(kind.rawValue)")
            #expect(prompt.foldedText != nil, "\(kind.rawValue)")
        }
    }

    @Test func aHookUnfoldsToItsRawDetailLiterally() {
        func notice(text: String, exitCode: Int) -> Notice {
            Notice(
                origin: .system, family: .lifecycle, tone: .system, steeringKind: nil, labelledSteeringKind: nil,
                fromParent: false, eventKind: .hookCompleted, exitCode: exitCode, text: text,
                event: .other(kind: .hookCompleted, text: text), notifications: nil, hint: nil, decidedAt: nil)
        }
        let failed = notice(text: "PostToolUse hook x command exit 127", exitCode: 127)
        #expect(failed.foldedText == "PostToolUse hook x command exit 127")
        #expect(failed.foldedIsLiteral)
        // A hook that succeeded is a short caption of its own.
        #expect(notice(text: "ran", exitCode: 0).foldedText == nil)
        #expect(!notice(text: "ran", exitCode: 0).failedHook)
        #expect(failed.failedHook)
    }

    @Test func theFailedTurnsErrorItemEchoesItsError() throws {
        let failed = try systemEventWireTurn("failed_turn")
        let echo = try #require(failed.items.first { $0.eventKind == .error })
        #expect(echoesTurnError(echo, failed.error))
        #expect(!echoesTurnError(echo, nil))

        let withOther = try systemEventWireTurn("failed_turn_with_other_error")
        let errors = withOther.items.filter { $0.eventKind == .error }
        #expect(errors.map { echoesTurnError($0, withOther.error) } == [false, true])
        #expect(!echoesTurnError(try wire.item("tool-repair"), failed.error))
    }

    @Test func steersCarryTheirLabelledKindOrNone() throws {
        let labelled = [
            "steer-hook-context": SteeringKind.hookContext, "steer-precompact-hook": .precompactHook,
            "steer-compact-nudge": .compactNudge, "steer-no-tool-calls": .noToolCalls, "steer-loop-detected": .loopDetected,
            "steer-provider-failure": .providerFailure, "steer-transcript-pointer": .transcriptPointer,
            "steer-note-handoff": .noteHandoff,
        ]
        for (name, kind) in labelled {
            #expect(labelledSteeringKind(try wire.item(name).steeringKind) == kind, "\(name)")
        }
        for name in ["steer-current-task", "steer-task-list"] {
            let item = try wire.item(name)
            #expect(isSuppressedSteeringKind(item.steeringKind))
            #expect(labelledSteeringKind(item.steeringKind) == nil)
        }
        #expect(isParentSteer(try wire.item("steer-from-parent").source))
        #expect(labelledSteeringKind("agent-message") == nil)
        #expect(labelledSteeringKind(SteeringKind.notification.rawValue) == nil)
    }
}

@Suite struct SystemNoticeRuleTests {
    @Test func noStructureKeepsTheDaemonsOwnText() {
        let plugin = makeItem("p", "systemMessage", text: "Loaded plugin tools") { $0.eventKind = .pluginLoaded }
        #expect(SystemEvent(plugin) == .pluginLoaded(name: nil, text: "Loaded plugin tools"))
        let compaction = makeItem("c", "systemMessage", text: "Layer: summary\nTurns: 40 -> 5") {
            $0.eventKind = .contextCompaction
        }
        #expect(SystemEvent(compaction) == .contextCompactedText("Layer: summary\nTurns: 40 -> 5"))
        let decision = makeItem("d", "systemMessage", text: "Denied write_file access to /x") {
            $0.eventKind = .approvalDecision
            $0.raw = [:]
        }
        #expect(SystemEvent(decision) == .other(kind: .approvalDecision, text: "Denied write_file access to /x"))
    }

    @Test func aQuietYieldFoldsItsCommentaryBehindItsLabel() {
        func yield(_ raw: JSONValue?) -> SystemEvent {
            SystemEvent(makeItem("q", "systemMessage", text: "quiet-label") {
                $0.eventKind = .quietYield
                $0.raw = raw
            })
        }
        #expect(yield(nil) == .quietYield(label: "quiet-label", commentary: nil))
        #expect(yield(["commentary": "   "]) == .quietYield(label: "quiet-label", commentary: nil))
        #expect(yield(["commentary": "  commentary  "]) == .quietYield(label: "quiet-label", commentary: "commentary"))
    }

    @Test func aFailureWithNoMessageEchoesTheFallback() {
        let fallback = makeItem("e", "systemMessage", text: "The turn failed.") { $0.eventKind = .error }
        #expect(echoesTurnError(fallback, TurnError(message: "")))
        let other = makeItem("e", "systemMessage", text: "Another error") { $0.eventKind = .error }
        #expect(!echoesTurnError(other, TurnError(message: "")))
    }

    @Test func warningsAreInformationalOnlyByTheirCode() {
        for code in informationalWarningCodes {
            #expect(isInformationalWarning(makeItem("w", "warning") { $0.warning = ItemWarning(code: code) }))
            #expect(isInformationalWarning(makeItem("n", "systemMessage") {
                $0.eventKind = .warning
                $0.raw = ["warning": ["code": .string(code)]]
            }))
        }
        #expect(!isInformationalWarning(makeItem("w", "warning") { $0.warning = ItemWarning(code: "summary_failure") }))
        #expect(!isInformationalWarning(makeItem("w", "warning")))
        #expect(!isInformationalWarning(makeItem("n", "systemMessage") { $0.eventKind = .warning }))
    }

    @Test func warningFactsLeaveOutRepeatsAndBlanks() {
        #expect(WarningFacts(text: " ", title: "", hint: nil) == nil)
        let full = WarningFacts(text: "Disk low", title: "Storage", hint: "Free space")
        #expect(full?.message == "Disk low")
        #expect(full?.title == "Storage")
        #expect(full?.hint == "Free space")
        let titleOnly = WarningFacts(text: "", title: "Storage", hint: nil)
        #expect(titleOnly?.message == "Storage")
        #expect(titleOnly?.title == nil)
        let repeatedHint = WarningFacts(text: "Free space", title: nil, hint: "Free space")
        #expect(repeatedHint?.hint == nil)
    }

    @Test func aWarningWithNoPlaceSaysWhatEveryWarningSays() {
        func unplaced(_ text: String, title: String? = nil, hint: String? = nil) -> UnplacedWarning {
            UnplacedWarning(id: 1, text: text, warning: ItemWarning(title: title, hint: hint), afterItem: nil)
        }
        // Words that are only a hint or only a title are its line, with
        // nothing more to open.
        let hintOnly = unplaced("", hint: "Free space")
        #expect(hintOnly.facts == WarningFacts(text: nil, title: nil, hint: "Free space"))
        #expect(hintOnly.facts?.opens == false)
        let titleOnly = unplaced("", title: "Storage")
        #expect(titleOnly.facts == WarningFacts(text: nil, title: "Storage", hint: nil))
        #expect(titleOnly.facts?.opens == false)
        // A title or a hint beside its message opens.
        #expect(unplaced("Disk low", title: "Storage").facts?.opens == true)
        #expect(unplaced("Disk low", hint: "Free space").facts?.opens == true)
        #expect(unplaced("Disk low").facts?.opens == false)
    }

    @Test func anUncodedDaemonWarningIsAnAttentionWarning() {
        let notice = makeItem("n", "systemMessage", text: "MCP server down") {
            $0.eventKind = .warning
            $0.raw = ["warning": ["title": "MCP", "hint": "Restart it"]]
        }
        guard case .attentionWarning(let facts) = SystemEvent(notice) else {
            Issue.record("not an attention warning")
            return
        }
        #expect(facts.message == "MCP server down")
        #expect(facts.hint == "Restart it")
        let informational = makeItem("i", "systemMessage", text: "Clamped") {
            $0.eventKind = .warning
            $0.raw = ["warning": ["code": "context_budget"]]
        }
        #expect(attentionWarningFacts(informational) == nil)
    }

    @Test func aHumanNoteSteerIsTheNoteItself() {
        #expect(noteFromSteer("human updated their whiteboard: Ship it") == "Ship it")
        #expect(noteFromSteer("human updated their whiteboard: (whiteboard cleared)") == "")
        #expect(noteFromSteer("no prefix") == "no prefix")
        #expect(noteFromSteer("human updated their whiteboard: line one\n  line two") == "line one\nline two")
    }

    @Test func theSystemReminderWrapperComesOff() {
        #expect(strippingSystemReminder("  <SYSTEM-REMINDER>\nBe brief.\n</SYSTEM-REMINDER> ") == "Be brief.")
        #expect(strippingSystemReminder("<system-reminder>x</system-reminder>") == "x")
        #expect(strippingSystemReminder("plain") == "plain")
    }
}

/// The string value of the Go constant `name` declared in `path`, read from
/// the source so the hand-carried vocabulary stays bound to the daemon's.
private func goConstant(_ name: String, in path: String) throws -> String {
    let source = String(decoding: try RepositoryFiles.data(path), as: UTF8.self)
    let pattern = try NSRegularExpression(pattern: #"(?:^|\n)\s*(?:const\s+)?\#(name)(?:\s+\w+)?\s*=\s*"([^"]+)""#)
    let ns = source as NSString
    guard let match = pattern.firstMatch(in: source, range: NSRange(location: 0, length: ns.length)) else {
        throw FixtureError.malformed("\(path) has no \(name)")
    }
    return ns.substring(with: match.range(at: 1))
}

@Suite struct SystemNoticeGoBindingTests {
    @Test func theInformationalCodesAreTheDaemonsOwn() throws {
        let names = [
            "WarningCodeContextBudget", "WarningCodePluginCompatibility", "WarningCodeDelegateAttentionRestore",
            "WarningCodeDelegateAttentionDriveRefused", "WarningCodeMCPReconnected", "WarningCodeContextWindowAssumed",
        ]
        let daemon = Set(try names.map { try goConstant($0, in: "agent/events/payloads.go") })
        #expect(informationalWarningCodes == daemon)
    }

    @Test func theFailedTurnFallbackIsApptranscriptsOwn() throws {
        #expect(
            failedTurnFallbackText
                == (try goConstant("FailedTurnFallbackText", in: "internal/apptranscript/apptranscript.go")))
    }
}

@Suite struct MemoryContextWireTests {
    @Test func everyRecordedRefreshKeepsItsTextAndDecodesOnlyAValidIndex() throws {
        let wire = try memoryContextWire()
        #expect(!wire.items.isEmpty)
        for (name, wireItem) in wire.items {
            let item = ItemModel(wire: wireItem)
            guard case .memoryContext(let text, let observation) = SystemEvent(item) else {
                Issue.record("\(name) is not a memory refresh")
                continue
            }
            #expect(text == item.text, "\(name)")
            let rawObservation = item.raw?["memoryContext"]
            if observation != nil {
                #expect(rawObservation?["content"]?.stringValue == observation?.content, "\(name)")
                #expect(rawObservation?["state"]?.stringValue == observation?.state.rawValue, "\(name)")
            }
            // Its row is a standalone lifecycle notice from the tools view up.
            let rows = TranscriptRows.timeline(turns: [makeTurn([item])])
            guard case .notice(let notice) = rows.first?.content else {
                Issue.record("\(name) has no notice row")
                continue
            }
            #expect(notice.family == .lifecycle, "\(name)")
            #expect(notice.text == item.text, "\(name)")
        }
    }

    @Test func aMalformedObservationStaysUndecoded() {
        #expect(MemoryContextObservation(raw: ["memoryContext": ["scope": "personal", "state": "current", "truncated": false]]) == nil)
        #expect(MemoryContextObservation(raw: ["memoryContext": ["scope": "team", "state": "current", "truncated": false, "content": ""]]) == nil)
        let valid = MemoryContextObservation(raw: [
            "memoryContext": ["scope": "project", "state": "revoked", "truncated": true, "content": "", "extra": 1]
        ])
        #expect(valid?.scope == .project)
        #expect(valid?.state == .revoked)
        #expect(valid?.truncated == true)
    }
}

@Suite struct SummaryFailureWireTests {
    /// agent/testdata/summaryfailurewire: a summary failure warning, its
    /// overlay item and its recovery.
    @Test func theRecordedSummaryFailureIsAnAttentionRow() throws {
        let value = try JSONDecoder().decode(
            JSONValue.self, from: RepositoryFiles.data("agent/testdata/summaryfailurewire/events.json"))
        let item = ItemModel(wire: try decodeWire(try #require(value["item"])))
        let projected = entries([makeTurn([item])])
        #expect(projected.count == 1)
        let rows = TranscriptRows.timeline(turns: [makeTurn([item])])
        #expect(rows.count == 1)
        guard case .notice(let notice) = rows.first?.content else {
            Issue.record("the summary failure has no notice row")
            return
        }
        #expect(notice.tone == .attention)
        #expect(notice.family == .warning)
        #expect(notice.text == item.text)
        #expect(notice.hint == item.raw?["warning"]?["hint"]?.stringValue)

        // Its recovery is a routine compaction pass, hidden with system
        // events off.
        let recovery = ItemModel(wire: try decodeWire(try #require(value["recovery"])))
        #expect(entries([makeTurn([recovery])]).isEmpty)
    }
}
