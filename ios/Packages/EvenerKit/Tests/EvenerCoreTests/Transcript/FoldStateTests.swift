import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

/// Two stretches of one turn, each a call and the agent's words after it.
private let twoStretches = Kit.turn("turn-1", 15, [
    Kit.item("turn-1", 10) { $0.type = "userMessage"; $0.text = "Read both notes" },
    Kit.item("turn-1", 11) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-1" },
    Kit.item("turn-1", 12) { $0.text = "The first note is read." },
    Kit.item("turn-1", 13) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-3" },
    Kit.item("turn-1", 14) { $0.text = "Both notes are read." },
])

/// A job's ending and the reminder about two quiet shell jobs, delivered to
/// the agent together in one steer at `position` of turn-1. The reminder
/// folds; the ending goes to its job's log.
private func anEndingAndAReminder(at position: UInt) -> ThreadItem {
    let reminder = DemoWorld.silentJobsReminder("""
        2 shell job(s) have had no output for over 10 minutes and are still running. If one is stuck or \
        unexpected, stop it with job_stop.
        - job_2: running 26m, last output 12m ago: tail -f tests.log
        - job_3: running 14m, last output 11m ago: make watch
        """)
    var ending = reminder
    ending.text = """
        <job-notification job_id="job_1" event="completed" job_type="shell" description="Build" status="completed" reason="" intent="Build" output_bytes="6" exit_code="0" transcript_ref="job:job_1">
        Job job_1 completed. Complete output below.
        excerpt:
        built
        </job-notification>
        """
    let steer = DemoWorld.deliveredTogether(ending, reminder)
    return Kit.item("turn-1", position) {
        $0.type = steer.type
        $0.steeringKind = steer.steeringKind
        $0.text = steer.text
    }
}

/// Words only the reminder of `anEndingAndAReminder` holds.
private let reminderWords = "tests.log"

/// `twoStretches`, then a skill's activation, which Tools hides and Find
/// reveals.
private let stretchesThenASkill = Kit.turn("turn-1", 16, twoStretches.items + [
    Kit.item("turn-1", 15) { $0.type = "systemMessage"; $0.eventKind = .skillActivated; $0.text = "Loaded the release-notes skill" },
])

/// One stretch of three calls with a skill's activation and a steer of a
/// job's ending and a reminder between them, which most levels hide and Find
/// reveals.
private let aStretchAroundHiddenRows = Kit.turn("turn-1", 17, [
    Kit.item("turn-1", 10) { $0.type = "userMessage"; $0.text = "Read the notes" },
    Kit.item("turn-1", 11) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-1" },
    Kit.item("turn-1", 12) { $0.type = "systemMessage"; $0.eventKind = .skillActivated; $0.text = "Loaded the release-notes skill" },
    Kit.item("turn-1", 13) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-3" },
    anEndingAndAReminder(at: 14),
    Kit.item("turn-1", 15) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-5" },
    Kit.item("turn-1", 16) { $0.text = "All three notes are read." },
])

/// `twoStretches`, then a job's ending and a reminder delivered together.
private let stretchesThenReminders = Kit.turn("turn-1", 16, twoStretches.items + [anEndingAndAReminder(at: 15)])

/// The steer that delivers notifications, and the indexes of those that fold.
@MainActor
private func notificationSteer(_ presentation: TranscriptPresentation) -> (block: TranscriptBlock, indexes: [Int])? {
    for block in presentation.blocks {
        guard case .row(let row, _) = block.content, case .notice(let notice) = row.content,
              let fragments = notice.notifications else { continue }
        return (block, fragments.indices.filter { index in
            if case .notification(let notification) = fragments[index] { return NotificationRowFacts(notification).isNotice }
            return false
        })
    }
    return nil
}

/// What the person opened in a conversation of `stretchesThenReminders`
/// at a level that opens stretches: the first call, the second stretch
/// closed, the reminder, and a grown preview of the call.
@MainActor
private struct WhatWasOpened {
    let call: String
    let group: String
    let notification: Int

    init(in presentation: TranscriptPresentation) throws {
        let groups = presentation.blocks.filter(isActionGroup)
        try #require(groups.count == 2 && groups.allSatisfy(isOpenGroup))
        call = try #require(presentation.blocks.first { $0.memberOf == groups[0].id }).id
        group = groups[1].id
        let steer = try #require(notificationSteer(presentation))
        notification = try #require(steer.indexes.first)
        presentation.toggle(call)
        presentation.toggle(group)
        presentation.toggle(steer.block.notificationFoldID(notification))
        presentation.growPreview(call, at: "0")
        try #require(isStill(in: presentation))
    }

    /// The call is open, the second stretch closed, the notification open
    /// and the preview grown, whatever the level's defaults.
    func isStill(in presentation: TranscriptPresentation) -> Bool {
        let shown = folds(presentation)
        return shown[call] == true && shown[group] == false
            && notificationSteer(presentation)?.block.openNotifications == [notification]
            && presentation.previewGrowth(of: call, at: "0") == 1
    }

    /// Everything is back at the level's defaults.
    func isReset(in presentation: TranscriptPresentation, at level: TranscriptVerbosity) -> Bool {
        let shown = folds(presentation)
        return shown[call] == level.stepDetailsOpenByDefault && shown[group] == level.actionGroupOpensByDefault
            && notificationSteer(presentation)?.block.openNotifications.isEmpty == true
            && presentation.previewGrowth.isEmpty
    }
}

private func isOpenGroup(_ block: TranscriptBlock) -> Bool {
    if case .actionGroup(_, true) = block.content { return true }
    return false
}

/// A conversation read over a scripted hub whose app keeps what it saves in
/// `storage`, at `level`, the phone's own choice. A second call on the same
/// storage and hub is the app after a relaunch.
///
/// With `hubDefaults` the hub keeps the transcript defaults and the phone
/// asks for them as it connects; a `mobileDefault` answers that before the
/// conversation opens.
@MainActor
private func readConversation(
    on storage: InMemoryPersistence, hub saved: SavedHub? = nil, turn: Turn = twoStretches, olderCursor: String = "",
    level: TranscriptVerbosity? = .tools, hubDefaults: Bool = false, mobileDefault: TranscriptVerbosity? = nil
) async throws -> (BoardHarness, HubScope, SessionScope) {
    let wire = try BoardHarness(saved: saved, features: hubDefaults ? #"{"transcriptDisplaySettings":true}"# : "{}")
    let hub = HubScope(
        hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
        settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
    if let level { hub.transcriptDisplay.setLocal(level) }
    if hubDefaults { hub.transcriptDisplay.start() }
    try await wire.connect()
    if let mobileDefault {
        wire.reply(await wire.next(WireMethod.evenerSettingsTranscriptDisplayGet.name),
                   TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: mobileDefault)))
        try await settled("the phone reads the hub's defaults") { hub.transcriptDisplay.online }
    }
    hub.show(Kit.ref)
    let scope = try await answerRead(wire, hub, turn: turn, olderCursor: olderCursor)
    return (wire, hub, scope)
}

/// Answers the open conversation's read with `turn`.
@MainActor
private func answerRead(
    _ wire: BoardHarness, _ hub: HubScope, turn: Turn = twoStretches, olderCursor: String = ""
) async throws -> SessionScope {
    let scope = try #require(hub.conversation)
    let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
    let params = try frame.params(as: ThreadReadParams.self)
    wire.reply(frame, Kit.read([turn], requestGeneration: params.requestGeneration, olderCursor: olderCursor))
    try await settled("the conversation is arranged") { scope.presentation.isReady && !scope.presentation.blocks.isEmpty }
    return scope
}

/// The agent starts its next turn, and the conversation arranges it: every
/// change that came before has reached the transcript.
@MainActor
private func arrangeAnotherTurn(_ scope: SessionScope) async throws {
    let reply = Kit.item("turn-2", 15) { $0.text = "Starting on the next note." }
    scope.thread.receive(Kit.updated([reply], [Kit.turn("turn-2", 16)]))
    try await settled("the next turn is arranged") { scope.presentation.blocks.contains { $0.turnId == "turn-2" } }
}

private func isActionGroup(_ block: TranscriptBlock) -> Bool {
    if case .actionGroup = block.content { return true }
    return false
}

/// Whether each fold the transcript shows is open, by block id.
@MainActor
private func folds(_ presentation: TranscriptPresentation) -> [String: Bool] {
    var result: [String: Bool] = [:]
    for block in presentation.blocks {
        switch block.content {
        case .actionGroup(_, let open), .step(_, let open), .row(_, let open): result[block.id] = open
        default: break
        }
    }
    return result
}

@MainActor
@Suite(.timeLimit(.minutes(2)))
struct FoldStateTests {
    @Test func whatThePersonOpenedIsThereWhenTheyComeBack() async throws {
        let (harness, hub) = try await AppHarness.exploring()
        let ref = DemoHub.ref(of: .long)
        harness.app.router.open(ref)
        var scope = try #require(hub.conversation)
        try await settled("the transcript is arranged") { scope.presentation.isReady }
        let group = try #require(scope.presentation.blocks.first(where: isActionGroup))
        let step = try #require(scope.presentation.blocks.first { block in
            if case .step = block.content { return block.memberOf != group.id }
            return false
        })
        scope.presentation.toggle(group.id)
        scope.presentation.toggle(step.id)
        let toggled = folds(scope.presentation)

        // Closing the conversation closes its scope; opening it again builds
        // a new one from what was saved.
        harness.app.router.closeConversation()
        harness.app.router.open(DemoHub.ref(of: .approval))
        try await settled("another conversation is open") { hub.conversation?.ref == DemoHub.ref(of: .approval) }
        harness.app.router.open(ref)
        scope = try #require(hub.conversation)
        try await settled("the transcript is arranged again") { scope.presentation.isReady }

        // Coming back can add a time marker; every fold that was there is as it was left.
        let now = folds(scope.presentation)
        #expect(now[group.id] == false)
        #expect(now[step.id] == true)
        #expect(now.filter { toggled[$0.key] != nil } == toggled)
    }

    @Test func whatThePersonOpenedOutlivesARelaunch() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage)
        let groups = scope.presentation.blocks.filter(isActionGroup)
        let first = try #require(scope.presentation.blocks.first { $0.memberOf == groups[0].id })
        scope.presentation.toggle(first.id)
        scope.presentation.toggle(groups[1].id)
        let toggled = folds(scope.presentation)
        #expect(toggled[first.id] == true)
        #expect(toggled[groups[1].id] == false)
        hub.shutDown()
        await wire.close()

        let (again, relaunched, reopened) = try await readConversation(on: storage, hub: wire.session.hub)
        defer { relaunched.shutDown() }
        #expect(folds(reopened.presentation) == toggled)
        await again.close()
    }

    @Test func nothingButTheReadingItselfMovesWhatThePersonOpened() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage, turn: stretchesThenASkill, olderCursor: "previous")
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let groups = presentation.blocks.filter(isActionGroup)
        let first = try #require(presentation.blocks.first { $0.memberOf == groups[0].id })
        presentation.toggle(first.id)
        presentation.toggle(groups[1].id)
        let toggled = folds(presentation)
        func unchanged() -> Bool { folds(presentation).filter { toggled[$0.key] != nil } == toggled }

        // Older history loads above.
        let leave = scope.thread.olderPages.activate("reader")
        defer { leave() }
        _ = scope.thread.olderPages.request("reader")
        let page = try #require(await wire.next(WireMethod.evenerThreadHistoryTurnsList.name))
        wire.reply(page, Kit.page([Kit.turn("turn-0", 2, [Kit.item("turn-0", 1)])]))
        try await settled("the older turn is arranged") { presentation.blocks.contains { $0.turnId == "turn-0" } }
        #expect(unchanged())

        // New rows arrive: the agent's next turn.
        let next = Kit.item("turn-2", 15) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-5" }
        scope.thread.receive(Kit.updated([next], [Kit.turn("turn-2", 16)]))
        try await settled("the next turn is arranged") { presentation.blocks.contains { $0.turnId == "turn-2" } }
        #expect(unchanged())

        // Find reveals the skill's activation Tools hides, then puts
        // everything back.
        let shown = Set(presentation.blocks.map(\.id))
        presentation.beginFind()
        presentation.setFindQuery("release-notes", near: nil)
        #expect(presentation.blocks.contains { !shown.contains($0.id) }, "Find revealed nothing")
        presentation.endFind()
        #expect(unchanged())

        // The person leaves and comes back, which moves the unread divider.
        scope.transcript.leftFront()
        scope.transcript.cameToFront(openAtUnread: true)
        try await settled("the conversation is arranged again") { presentation.isReady }
        #expect(unchanged())

        // The connection drops and comes back, and the thread is read again.
        await wire.drop()
        try await wire.connect()
        let reread = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
        let params = try reread.params(as: ThreadReadParams.self)
        var latest = Kit.turn("turn-2", 16, [next])
        latest.status = "completed"
        wire.reply(reread, Kit.read([stretchesThenASkill, latest], requestGeneration: params.requestGeneration))
        try await settled("the reread is arranged") { !scope.thread.isReading && presentation.isReady }
        #expect(unchanged())

        // A level the person picks on the phone sets every fold to its default.
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the phone's level applies") { presentation.arrangedVerbosity == .intent }
        hub.transcriptDisplay.setLocal(.tools)
        try await settled("the phone's level applies again") { presentation.arrangedVerbosity == .tools }
        #expect(folds(presentation)[first.id] == false)
        #expect(folds(presentation)[groups[1].id] == true)
        await wire.close()
    }

    /// The transcript is already due to arrange again, here because older
    /// history was asked for, when the phone's level changes.
    @Test func aPhoneChangeResetsWhenAnArrangementIsAlreadyDue() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage, olderCursor: "previous")
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let groups = presentation.blocks.filter(isActionGroup)
        let first = try #require(presentation.blocks.first { $0.memberOf == groups[0].id })
        presentation.toggle(first.id)
        try #require(folds(presentation)[first.id] == true)
        try #require(!TranscriptVerbosity.intent.stepDetailsOpenByDefault)

        let leave = scope.thread.olderPages.activate("reader")
        defer { leave() }
        _ = scope.thread.olderPages.request("reader")
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the phone's level applies") { presentation.arrangedVerbosity == .intent }
        #expect(folds(presentation)[first.id] == false)
        await wire.close()
    }

    @Test func aDefaultSavedOnAnotherDeviceShowsAtOnceAndResetsNothing() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(
            on: storage, turn: stretchesThenReminders, level: nil, hubDefaults: true, mobileDefault: .tools)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        #expect(presentation.arrangedVerbosity == .tools)
        let opened = try WhatWasOpened(in: presentation)

        // Full opens calls by default, so only what the person set shows
        // the call open there as they left it.
        wire.notify(.evenerSettingsTranscriptDisplayChanged, .init(layout: .mobile, revision: 1, config: .full))
        try await settled("the new default shows in the open conversation") {
            presentation.arrangedVerbosity == .full
        }
        #expect(opened.isStill(in: presentation))

        hub.show(nil)
        hub.show(Kit.ref)
        let reopened = try #require(hub.conversation)
        try await settled("the conversation opens again at the new default") {
            reopened.presentation.arrangedVerbosity == .full
        }
        // A level from the hub resets nothing the person opened.
        #expect(opened.isStill(in: reopened.presentation))
        await wire.close()
    }

    @Test func leavingTheAppAndComingBackResetsNothing() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(
            on: storage, turn: stretchesThenReminders, level: nil, hubDefaults: true, mobileDefault: .tools)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let opened = try WhatWasOpened(in: presentation)
        wire.notify(.evenerSettingsTranscriptDisplayChanged, .init(layout: .mobile, revision: 1, config: .full))
        try await settled("the new default shows") { presentation.arrangedVerbosity == .full }

        await hub.suspend()
        await hub.resume()
        try await settled("the app is back") { hub.conversation?.presentation === presentation }
        #expect(opened.isStill(in: presentation))
        await wire.close()
    }

    @Test func editingADefaultWaitingToSaveIsAChangeMadeOnThePhone() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(
            on: storage, turn: stretchesThenReminders, level: nil, hubDefaults: true, mobileDefault: .tools)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let display = hub.transcriptDisplay
        await wire.drop()
        display.edit(.mobile, .intent)
        display.save(.mobile)
        try #require(display.waitingToSave(.mobile))
        try await settled("the saved default applies at once") { presentation.arrangedVerbosity == .intent }
        let opened = try WhatWasOpened(in: presentation)

        // A new edit takes the place of the default waiting to save, so the
        // phone shows the hub's default again.
        display.edit(.mobile, .full)
        try await settled("the phone's change applies at once") { presentation.arrangedVerbosity == .tools }
        #expect(opened.isReset(in: presentation, at: .tools))
        await wire.close()
    }

    @Test func aClosedConversationResetsAfterPhoneChangesThatEndAtItsLevel() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage, turn: stretchesThenReminders)
        let opened = try WhatWasOpened(in: scope.presentation)
        hub.show(nil)
        // Away from the conversation, and back to the level it was left at.
        hub.transcriptDisplay.setLocal(.intent)
        hub.transcriptDisplay.setLocal(.tools)
        hub.shutDown()
        await wire.close()

        let (again, relaunched, reopened) = try await readConversation(
            on: storage, hub: wire.session.hub, turn: stretchesThenReminders, level: nil)
        defer { relaunched.shutDown() }
        #expect(reopened.presentation.arrangedVerbosity == .tools)
        #expect(opened.isReset(in: reopened.presentation, at: .tools))
        await again.close()
    }

    @Test func theFirstReadAfterConnectingShowsAtOnce() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage, level: nil, hubDefaults: true)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let before = try #require(presentation.arrangedVerbosity)
        #expect(before != .full)

        wire.reply(await wire.next(WireMethod.evenerSettingsTranscriptDisplayGet.name),
                   TranscriptDisplayDefaults(desktop: .init(config: .tools), mobile: .init(config: .full)))
        try await settled("the hub's default shows in the open conversation") {
            presentation.arrangedVerbosity == .full
        }
        await wire.close()
    }

    /// Calls only: Custom hides system events, as every preset but Full does.
    nonisolated static let callsOnly: TranscriptVerbosity = {
        var level = TranscriptVerbosity.intent
        level.content = .init(kind: .custom, custom: .init(toolIntent: true, toolCalls: true))
        return level
    }()

    @Test(arguments: [TranscriptVerbosity.chat, .intent, callsOnly])
    func aRowOnlyFindRevealsLeavesEveryStretchAsItIs(_ level: TranscriptVerbosity) async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage, turn: aStretchAroundHiddenRows, level: level)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        /// Each stretch's count and whether it is open, by its id.
        func stretches() -> [String: String] {
            Dictionary(uniqueKeysWithValues: presentation.blocks.compactMap { block in
                guard case .actionGroup(let tally, let open) = block.content else { return nil }
                return (block.id, "\(tally.count) \(open)")
            })
        }
        let before = stretches()
        try #require(!before.isEmpty)
        let shown = Set(presentation.blocks.map(\.id))
        presentation.beginFind()
        for words in ["release-notes", reminderWords] {
            presentation.setFindQuery(words, near: nil)
            let blocks = presentation.blocks
            let new = blocks.filter { !shown.contains($0.id) && $0.actionTally == nil }
            if words == reminderWords && !level.chatOnly {
                // Only Chat hides the reminders; elsewhere they were shown.
                let steer = try #require(notificationSteer(presentation)?.block)
                #expect(shown.contains(steer.id) && new.isEmpty, "\(level.rawValue) hid the reminders")
            } else {
                #expect(!new.isEmpty, "revealing \(words) at \(level.rawValue) revealed nothing")
            }
            #expect(stretches() == before, "revealing \(words) at \(level.rawValue)")
            // Inside an open stretch, a revealed row is one of its members.
            for block in new where before[block.memberOf ?? ""] == nil {
                #expect(level.chatOnly, "revealing \(words) at \(level.rawValue) left a row outside its open stretch")
                // At Chat the stretch stays closed, and the row stands right
                // after its count line.
                let index = try #require(blocks.firstIndex { $0.id == block.id })
                let previous = index > 0 ? blocks[index - 1] : nil
                #expect(previous.map { before[$0.id] != nil } == true,
                        "revealing \(words) at \(level.rawValue) did not stand right after its stretch")
            }
        }
        presentation.endFind()
        #expect(stretches() == before)
        await wire.close()
    }

    /// A warning the thread could not place in a turn is known only to the
    /// thread store it reached, which numbers them from zero, so what the
    /// person opened of one goes with that store.
    @Test func aWarningOpenedWithNoPlaceInATurnOpensNoLaterOne() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage)
        func warn(_ wire: BoardHarness) {
            wire.notify(.warning, WarningParams(threadId: Kit.threadId, ref: Kit.ref, message: "The disk is nearly full",
                                                title: "Low disk space", hint: "Free space on the host"))
        }
        func warning(in presentation: TranscriptPresentation) -> (id: String, isOpen: Bool)? {
            for block in presentation.blocks {
                if case .warning(_, let isOpen) = block.content { return (block.id, isOpen) }
            }
            return nil
        }
        warn(wire)
        try await settled("the warning is arranged") { warning(in: scope.presentation) != nil }
        let opened = try #require(warning(in: scope.presentation))
        try #require(!opened.isOpen)
        scope.presentation.toggle(opened.id)
        try #require(warning(in: scope.presentation)?.isOpen == true)
        hub.shutDown()
        await wire.close()

        let (again, relaunched, reopened) = try await readConversation(on: storage, hub: wire.session.hub)
        defer { relaunched.shutDown() }
        warn(again)
        try await settled("a new warning is arranged") { warning(in: reopened.presentation) != nil }
        #expect(warning(in: reopened.presentation)?.isOpen == false)
        await again.close()
    }

    @Test func aGrownPreviewIsKeptAndResetAsFoldsAre() async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(on: storage)
        let groups = scope.presentation.blocks.filter(isActionGroup)
        let call = try #require(scope.presentation.blocks.first { $0.memberOf == groups[0].id })
        scope.presentation.toggle(call.id)
        #expect(scope.presentation.previewGrowth(of: call.id, at: "result/0") == 0)
        // Each Show more in the preview grows on its own, by its place.
        scope.presentation.growPreview(call.id, at: "result/0")
        scope.presentation.growPreview(call.id, at: "result/0")
        scope.presentation.growPreview(call.id, at: "result/1")
        #expect(scope.presentation.previewGrowth(of: call.id, at: "result/0") == 2)
        #expect(scope.presentation.previewGrowth(of: call.id, at: "result/1") == 1)
        hub.shutDown()
        await wire.close()

        let (again, relaunched, reopened) = try await readConversation(on: storage, hub: wire.session.hub)
        defer { relaunched.shutDown() }
        #expect(reopened.presentation.previewGrowth(of: call.id, at: "result/0") == 2)
        #expect(reopened.presentation.previewGrowth(of: call.id, at: "result/1") == 1)

        relaunched.transcriptDisplay.setLocal(.activity)
        try await settled("the phone's level applies") { reopened.presentation.arrangedVerbosity == .activity }
        #expect(reopened.presentation.previewGrowth.isEmpty)
        await again.close()
    }

    /// A conversation open at the hub's mobile default, Tools, with its first
    /// call opened.
    private func followingTheMobileDefault() async throws
        -> (BoardHarness, HubScope, SessionScope, String)
    {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(
            on: storage, level: nil, hubDefaults: true, mobileDefault: .tools)
        let presentation = scope.presentation
        let groups = presentation.blocks.filter(isActionGroup)
        let first = try #require(presentation.blocks.first { $0.memberOf == groups[0].id })
        presentation.toggle(first.id)
        try #require(folds(presentation)[first.id] == true)
        // Intent folds calls by default, so a reset there shows as a fold.
        try #require(!TranscriptVerbosity.intent.stepDetailsOpenByDefault)
        return (wire, hub, scope, first.id)
    }

    @Test func pickingALevelForThisPhoneAppliesAtOnce() async throws {
        let (wire, hub, scope, opened) = try await followingTheMobileDefault()
        defer { hub.shutDown() }
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the phone's level applies") { scope.presentation.arrangedVerbosity == .intent }
        #expect(folds(scope.presentation)[opened] == TranscriptVerbosity.intent.stepDetailsOpenByDefault)
        await wire.close()
    }

    @Test func followingTheMobileDefaultAgainAppliesItAtOnce() async throws {
        let (wire, hub, scope, opened) = try await followingTheMobileDefault()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        hub.transcriptDisplay.setLocal(.intent)
        try await settled("the phone's own level applies") { presentation.arrangedVerbosity == .intent }
        presentation.toggle(opened)
        try #require(folds(presentation)[opened] == true)
        // Tools folds calls by default too, so a reset there shows as a fold.
        try #require(!TranscriptVerbosity.tools.stepDetailsOpenByDefault)

        hub.transcriptDisplay.setLocal(nil)
        try await settled("the mobile default applies") { presentation.arrangedVerbosity == .tools }
        #expect(folds(presentation)[opened] == false)
        await wire.close()
    }

    @Test func savingTheMobileDefaultFromThisPhoneAppliesAtOnceAndItsEchoChangesNothing() async throws {
        let (wire, hub, scope, opened) = try await followingTheMobileDefault()
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let display = hub.transcriptDisplay
        display.edit(.mobile, .intent)
        #expect(presentation.arrangedVerbosity == .tools)
        display.save(.mobile)
        let patch = try #require(await wire.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        try await settled("the saved default applies before the hub answers") {
            presentation.arrangedVerbosity == .intent
        }
        #expect(folds(presentation)[opened] == TranscriptVerbosity.intent.stepDetailsOpenByDefault)
        presentation.toggle(opened)
        let toggled = folds(presentation)

        // The hub's echo and its answer bring the same default back.
        wire.notify(.evenerSettingsTranscriptDisplayChanged, .init(layout: .mobile, revision: 2, config: .intent))
        wire.reply(patch, TranscriptDisplayPatchResponse(layout: .mobile, revision: 2, config: .intent))
        try await settled("the hub confirms the default") { display.draft(.mobile) == nil && display.saving.isEmpty }
        try await arrangeAnotherTurn(scope)
        #expect(presentation.arrangedVerbosity == .intent)
        #expect(folds(presentation).filter { toggled[$0.key] != nil } == toggled)
        await wire.close()
    }

    /// The hub refuses a mobile default this phone saved, outright or because
    /// another device's came first: what the phone shows falls back to the
    /// hub's default at once, which no phone action brought, so it resets
    /// nothing the person opened.
    @Test(arguments: [false, true])
    func aRefusedSaveShowsTheHubsDefaultAndResetsNothing(_ conflict: Bool) async throws {
        let storage = InMemoryPersistence()
        let (wire, hub, scope) = try await readConversation(
            on: storage, turn: stretchesThenReminders, level: nil, hubDefaults: true, mobileDefault: .tools)
        defer { hub.shutDown() }
        let presentation = scope.presentation
        let display = hub.transcriptDisplay
        display.edit(.mobile, .intent)
        display.save(.mobile)
        let patch = try #require(await wire.next(WireMethod.evenerSettingsTranscriptDisplayPatch.name))
        try await settled("the saved default applies at once") { presentation.arrangedVerbosity == .intent }
        let opened = try WhatWasOpened(in: presentation)

        let hubs: TranscriptVerbosity = conflict ? .full : .tools
        if conflict {
            wire.fail(patch, data: TranscriptDisplayConflictData(
                evenerErrorInfo: .conflict, layout: .mobile, current: .init(revision: 3, config: .full)))
        } else {
            wire.fail(patch)
        }
        try await settled("the refusal lands") { display.failed.contains(.mobile) && display.effective == hubs }
        try await settled("the hub's default shows in the open conversation") {
            presentation.arrangedVerbosity == hubs
        }
        // Falling back to the hub's default is no change made on the phone.
        #expect(opened.isStill(in: presentation))
        await wire.close()
    }
}
