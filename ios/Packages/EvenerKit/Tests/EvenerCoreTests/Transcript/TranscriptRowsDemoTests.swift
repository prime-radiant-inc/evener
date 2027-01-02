import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Keep the harness alive while reading the arranged conversation.
@MainActor
private func transcriptRows(
    at level: TranscriptVerbosity, ref: String = DemoHub.transcriptRowsRef
) async throws -> (AppHarness, TranscriptPresentation) {
    let (harness, hub) = try await AppHarness.exploring(.transcriptRows)
    harness.app.router.open(ref)
    let scope = try #require(hub.conversation)
    let presentation = scope.presentation
    try await settled("the transcript is arranged") { presentation.isReady }
    hub.transcriptDisplay.setLocal(level)
    try await settled("the transcript uses the requested level") { presentation.arrangedVerbosity == level }
    return (harness, presentation)
}

/// The action groups of the demo's transcript-rows conversation, the
/// reference conversation of the transcript's row design.
@MainActor
@Suite struct ActionStretchDemoTests {
    @Test(arguments: [TranscriptVerbosity.chat, .intent, .tools, .activity, .full])
    func aFailedHookIsACountedFailureInsideItsStretch(_ level: TranscriptVerbosity) async throws {
        let (harness, presentation) = try await transcriptRows(at: level)
        defer { withExtendedLifetime(harness) {} }

        let groups = presentation.blocks.filter { $0.actionTally != nil }
        // Reading the notes ends at the hook that failed after them; editing
        // them gathers two hooks' context, the notes handed over and a thought.
        // Chat keeps the failed hook but shows no hook context or notes.
        #expect(groups.compactMap(\.actionTally) == [
            ActionTally(count: 5, failed: 2, isRunning: false),
            ActionTally(count: level == .chat ? 1 : 4, failed: 0, isRunning: false),
        ])
        let first = try #require(groups.first)
        // Chat arrives with its groups closed; open the first to see inside.
        if level == .chat {
            presentation.toggle(first.id)
        }
        let failedHook = try #require(presentation.blocks.first { block in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return false }
            return notice.failedHook
        })
        #expect(failedHook.memberOf == first.id)
        #expect(failedHook.isLastMember)
    }

    @Test func atChatAFailedHookIsAMemberAndACountedFailure() async throws {
        let (harness, presentation) = try await transcriptRows(at: .chat)
        defer { withExtendedLifetime(harness) {} }
        let groups = presentation.blocks.filter { $0.actionTally != nil }
        // Chat hides the second stretch's hook context and handed-over notes,
        // so only its edit is counted; a failure is never hidden.
        #expect(groups.compactMap(\.actionTally) == [
            ActionTally(count: 5, failed: 2, isRunning: false),
            ActionTally(count: 1, failed: 0, isRunning: false),
        ])
        let first = try #require(groups.first)
        openEveryGroup(presentation)
        let failedHook = try #require(presentation.blocks.first { notice(in: $0)?.failedHook == true })
        #expect(failedHook.memberOf == first.id)
    }

    /// The conversation whose count line is too long for one line at the
    /// largest text size, by the ref the UI tests launch it with.
    @Test(arguments: [TranscriptVerbosity.chat, .intent])
    func theConversationOfManyFailuresHasOneStretchWithTwoDigitCounts(_ level: TranscriptVerbosity) async throws {
        let (harness, presentation) = try await transcriptRows(at: level, ref: "local:c3cb333efb11588bdc2fd9")
        defer { withExtendedLifetime(harness) {} }
        #expect(presentation.blocks.compactMap(\.actionTally) == [ActionTally(count: 24, failed: 20, isRunning: false)])
    }

    @Test func atChatHookContextAndHandedOverNotesAreNeitherListedNorCounted() async throws {
        let (harness, presentation) = try await transcriptRows(at: .chat)
        defer { withExtendedLifetime(harness) {} }
        openEveryGroup(presentation)
        let hidden: Set<SteeringKind> = [.hookContext, .noteHandoff]
        #expect(!presentation.blocks.contains { block in
            notice(in: block)?.labelledSteeringKind.map(hidden.contains) == true
        })
    }

    @Test func aQuietJobsReminderFoldsOnItsOwnBesideAJobsEnding() async throws {
        // The launch-time conversation, by the ref the UI tests launch it with.
        let (harness, presentation) = try await transcriptRows(at: .intent, ref: "local:56cebc86a2563f2e8ba968")
        defer { withExtendedLifetime(harness) {} }
        let steer = try #require(presentation.blocks.first { block in
            guard let notifications = notice(in: block)?.notifications else { return false }
            return notifications.count == 2
        })
        let notifications = try #require(notice(in: steer)?.notifications).compactMap { fragment in
            if case .notification(let notification) = fragment { return notification }
            return nil
        }
        // A job's ending goes to the job's log; the reminder, which lists the
        // quiet jobs and goes nowhere, folds.
        try #require(notifications.count == 2)
        let ending = try #require(notifications.firstIndex { $0.source == .job })
        let reminder = try #require(notifications.firstIndex { NotificationRowFacts($0).isNotice })
        #expect(notifications[ending].jobId?.isEmpty == false)
        #expect(!NotificationRowFacts(notifications[ending]).isNotice)
        presentation.toggle(steer.notificationFoldID(reminder))
        #expect(presentation.blocks.first { $0.id == steer.id }?.openNotifications == [reminder])
        presentation.toggle(steer.notificationFoldID(reminder))
        #expect(presentation.blocks.first { $0.id == steer.id }?.openNotifications.isEmpty == true)

        // Find opens the reminder when it holds the words, and ending Find
        // puts back what the person set.
        presentation.beginFind()
        presentation.setFindQuery("xcrun simctl launch", near: nil)
        #expect(presentation.blocks.first { $0.id == steer.id }?.openNotifications == [reminder])
        // Words of the ending match its row, which has nothing to open.
        presentation.setFindQuery("Launch_Tidewater", near: nil)
        try await settled("the ending words match the steer row") {
            presentation.find?.results.contains { $0.id.block == steer.id } == true
        }
        #expect(presentation.find?.results.contains { $0.id.block == steer.id } == true)
        #expect(presentation.blocks.first { $0.id == steer.id }?.openNotifications.isEmpty == true)
        presentation.endFind()
        #expect(presentation.blocks.first { $0.id == steer.id }?.openNotifications.isEmpty == true)
    }

    /// The job whose ending the launch-time conversation's steer delivers
    /// is one of the conversation's jobs, started no earlier than the
    /// conversation and ended no later than the steer arrived.
    @Test func theLaunchTimeSteersEndedJobRanWithinTheConversationBeforeTheSteer() throws {
        let world = DemoWorld(clock: SteppedClock(), wallOrigin: 1_800_000_000_000)
        DemoScenario.idle.build(in: world)
        let session = try #require(world.sessions[
            DemoWorld.sessionID(title: "Profile launch time on older devices", in: DemoProjects.tidewater)])
        let steer = try #require(session.turns.flatMap(\.items).first {
            $0.steeringKind == SteeringKind.notification.rawValue
        })
        let arrived = try #require(steer.startedAt)
        let endingJobID = try #require(parseSteeringNotifications(steer.text).lazy.compactMap { fragment in
            if case .notification(let notification) = fragment, notification.source == .job { return notification.jobId }
            return nil
        }.first)
        let ended = try #require(session.jobs.first { $0.row.jobId == endingJobID })
        let ms = { (time: String?) throws -> Int in
            let date = try Date.ISO8601FormatStyle().parse(try #require(time))
            return Int(date.timeIntervalSince1970 * 1000)
        }
        #expect(try ms(ended.row.startedAt) >= session.createdAt)
        #expect(try ms(ended.row.endedAt) <= arrived)
    }

    /// The docs-move conversation holds the long calls the UI tests open. A
    /// message or a report shows its first 8,000 characters before Show more
    /// and the next 8,000 after it, and each of these fits in one Show more.
    @Test func theDocsMoveConversationHoldsARefusedMessageAndAReportThatOneShowMoreShowsWhole() async throws {
        // By the ref the UI tests launch it with.
        let (harness, presentation) = try await transcriptRows(at: .intent, ref: "local:03d57ca6c08a971992a95c")
        defer { withExtendedLifetime(harness) {} }
        func call(_ tool: String) throws -> Activity {
            try #require(presentation.blocks.lazy.compactMap { block -> Activity? in
                guard let row = row(in: block), case .activity(let activity) = row.content, activity.toolName == tool
                else { return nil }
                return activity
            }.first)
        }
        func isLong(_ part: ToolPayload.Part) -> Bool {
            if case .text(let text) = part { (8_001...16_000).contains(text.count) } else { false }
        }

        let send = try call("delegate_send")
        #expect(send.state == .failed)
        #expect(ToolPayload(send.item).outgoingMessage.contains(where: isLong))

        let check = try call("docs__check_all_links")
        #expect(check.state == .failed)
        // The report's words and the link to its file: not all words.
        let report = ToolPayload(check.item).result
        #expect(report.contains(where: isLong))
        #expect(report.contains { if case .attachment = $0 { true } else { false } })
    }

    /// Custom settings that change which rows a stretch opens to.
    nonisolated static let customSettings: [TranscriptVerbosity] = {
        func custom(intent: Bool, calls: Bool, hookExits: TranscriptHookExitDetail = .noneValue) -> TranscriptVerbosity {
            var level = TranscriptVerbosity.intent
            level.content = .init(kind: .custom, custom: .init(toolIntent: intent, toolCalls: calls))
            level.advanced.hookExits = hookExits
            return level
        }
        return [
            custom(intent: true, calls: true, hookExits: .all),
            custom(intent: true, calls: true, hookExits: .successful),
            custom(intent: true, calls: false),
            custom(intent: false, calls: true),
            custom(intent: false, calls: false),
        ]
    }()

    @Test(arguments: TranscriptVerbosity.allCases + customSettings)
    func aCountIsTheActionsItsStretchOpensTo(_ level: TranscriptVerbosity) async throws {
        let (harness, presentation) = try await transcriptRows(at: level)
        defer { withExtendedLifetime(harness) {} }
        openEveryGroup(presentation)
        let groups = presentation.blocks.filter { $0.actionTally != nil }
        #expect(!groups.isEmpty)
        for group in groups {
            let members = presentation.blocks.filter { $0.memberOf == group.id }
            // In this conversation every notice a stretch lists is a hook's
            // result or handed-over notes, so every call and notice counts.
            let counted = members.filter { block in
                if notice(in: block) != nil { return true }
                guard let row = row(in: block), case .activity(let activity) = row.content else { return false }
                return activity.family != .reasoning
            }
            let failed = counted.filter { block in
                if let notice = notice(in: block) { return notice.failedHook }
                guard let row = row(in: block), case .activity(let activity) = row.content else { return false }
                return activity.state == .failed
            }
            #expect(group.actionTally?.count == counted.count, "at \(level.rawValue)")
            #expect(group.actionTally?.failed == failed.count, "at \(level.rawValue)")
        }
    }

    private func openEveryGroup(_ presentation: TranscriptPresentation) {
        for block in presentation.blocks {
            if case .actionGroup(_, let open) = block.content, !open { presentation.toggle(block.id) }
        }
    }

    private func row(in block: TranscriptBlock) -> TranscriptRow? {
        switch block.content {
        case .step(let row, _), .row(let row, _): row
        default: nil
        }
    }

    private func notice(in block: TranscriptBlock) -> Notice? {
        guard let row = row(in: block), case .notice(let notice) = row.content else { return nil }
        return notice
    }

    @Test(arguments: [TranscriptVerbosity.chat, .intent])
    func findRevealsWhatTheLevelHidesWithoutChangingACount(_ level: TranscriptVerbosity) async throws {
        let (harness, presentation) = try await transcriptRows(at: level)
        defer { withExtendedLifetime(harness) {} }
        let scope = try #require(harness.app.hub?.conversation)
        func counts() -> [String: Int] {
            Dictionary(uniqueKeysWithValues: presentation.blocks.compactMap { block in
                block.actionTally.map { (block.id, $0.count) }
            })
        }
        let before = counts()
        try #require(!before.isEmpty)

        func everyRow(_ rows: [TranscriptRow]) -> [TranscriptRow] {
            rows.flatMap { row -> [TranscriptRow] in
                if case .run(let run) = row.content { return run.steps }
                return [row]
            }
        }
        presentation.beginFind()
        // Any words make Find read every row, the hidden ones included.
        presentation.setFindQuery("e", near: nil)
        let shown = Set(everyRow(scope.transcript.rows).map(\.key))
        let hidden = everyRow(scope.transcript.searchRows ?? []).filter { !shown.contains($0.key) }
        try #require(!hidden.isEmpty)
        for row in hidden {
            // The row's own first words find it.
            guard let words = row.searchText(isOpen: true).split(separator: "\n").first.map({ String($0.prefix(40)) }),
                  !words.trimmingCharacters(in: .whitespaces).isEmpty
            else { continue }
            presentation.setFindQuery(words, near: nil)
            let during = counts()
            #expect(during.filter { before[$0.key] != nil } == before, "revealing \(row.key)")
            #expect(Set(during.keys).isSuperset(of: before.keys), "revealing \(row.key) renames no group")
            // Inside a stretch that is open it is a member; a closed stretch
            // stays closed and the row stands on its own.
            if row.joinsActionStretch, let revealed = presentation.blocks.first(where: { $0.rowKey == row.key }),
               revealed.actionTally == nil
            {
                #expect((revealed.memberOf != nil) == level.actionGroupOpensByDefault, "revealing \(row.key) lists it in its stretch")
            }
        }
        presentation.endFind()
        #expect(counts() == before)
    }
}

/// The notices of the demo's transcript-rows conversation, the reference
/// conversation of the transcript's row design.
@MainActor
@Suite(.timeLimit(.minutes(2)))
struct TranscriptRowsDemoTests {
    @Test func itHoldsAQuietNoteNoticesOfBothLengthsAWarningAndAnError() async throws {
        let (harness, presentation) = try await transcriptRows(at: .intent)
        defer { withExtendedLifetime(harness) {} }

        let notices = presentation.blocks.compactMap { block -> Notice? in
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content else { return nil }
            return notice
        }
        let quiet = try #require(notices.first { $0.isQuietNote })
        #expect(quiet.foldedText != nil, "the quiet note has no commentary")
        let system = notices.filter {
            guard case .other = $0.event, !$0.needsAttention, !$0.failedHook else { return false }
            return true
        }
        // One opens to more than its line; the other has nothing to open.
        #expect(system.map { $0.foldedText != nil } == [true, false])

        // A warning the hub recorded in a turn: a concern with what to do
        // about it. And an error from a turn that did not fail: a failure.
        let warning = try #require(notices.first { $0.needsAttention && !$0.reportsFailure })
        #expect(warning.hint != nil, "the warning says nothing about what to do")
        #expect(notices.contains { $0.reportsFailure && !$0.failedHook })
        // Nothing arrives that has no place in a turn: the hub sends no such
        // warning to a conversation it is reading.
        #expect(!presentation.blocks.contains { if case .warning = $0.content { true } else { false } })
    }
}
