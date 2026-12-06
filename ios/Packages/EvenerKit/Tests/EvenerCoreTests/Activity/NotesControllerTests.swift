import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from mobile-native/src/session/sessionNotes.test.ts (the
// controller; the bar preview and status line are copy, left to the views).

@MainActor
final class NotesHarness {
    let hub = FakeActivityHub()
    let persistence = InMemoryPersistence()
    let clock = ManualClock()
    var saved = ""
    var writable = true
    var working = false
    var instanceId: String? = "instance-1"
    var projectionState: MutationProjectionState = .pending
    var failure: (any Error)?
    /// Runs inside each request, numbered from 1, before it answers.
    var beforeRequest: (Int) -> Void = { _ in }
    private var requestCount = 0

    init() {
        hub.on(.notesHumanSet) { [unowned self] params in
            requestCount += 1
            beforeRequest(requestCount)
            if let failure { throw failure }
            return NotesHumanSetResponse(
                note: params.note,
                receipt: MutationReceipt(clientMutationId: params.clientMutationId, projectionState: projectionState)
            )
        }
    }

    func make() -> NotesController {
        NotesController(
            hub: hub, persistence: persistence, clock: clock, hubId: "hub-1", ref: "local:s1",
            instanceId: { [unowned self] in instanceId }, savedNote: { [unowned self] in saved },
            working: { [unowned self] in working }, writable: { [unowned self] in writable }
        )
    }

    var drafts: [String: String]? {
        try? persistence.load([String: String].self, forKey: "note-drafts/hub-1")
    }
}

private func outcome(_ saved: Bool, _ woke: Bool) -> NotesController.SaveOutcome {
    NotesController.SaveOutcome(saved: saved, woke: woke)
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct NotesControllerTests {
    let harness = NotesHarness()

    @Test func savesAtOnceOnFlushAndSaysWhetherItWokeTheAgent() async {
        let notes = harness.make()
        notes.edit("Wake up")
        #expect(await notes.flush() == outcome(true, true))
        let sent = harness.hub.sent(.notesHumanSet)
        #expect(sent.map(\.ref) == ["local:s1"])
        #expect(sent.map(\.expectedInstanceId) == ["instance-1"])
        #expect(sent.map(\.note) == ["Wake up"])
        #expect(sent.first?.clientMutationId.isEmpty == false)

        let busy = NotesHarness()
        busy.working = true
        let second = busy.make()
        second.edit("Mid-turn")
        #expect(await second.flush() == outcome(true, false))

        let same = NotesHarness()
        same.projectionState = MutationProjectionState(rawValue: "removed")
        let third = same.make()
        third.edit("Unchanged")
        #expect(await third.flush() == outcome(true, false))
    }

    @Test func doesNothingOnFlushWhenNothingIsUnsaved() async {
        #expect(await harness.make().flush() == outcome(false, false))
        #expect(harness.hub.calls.isEmpty)
    }

    @Test func doesNotResendANoteItJustSavedBeforeTheEchoArrives() async {
        let notes = harness.make()
        notes.edit("Wake up")
        #expect(await notes.flush() == outcome(true, true))
        #expect(await notes.flush() == outcome(false, false))
        #expect(harness.hub.calls.count == 1)
    }

    @Test func goesCleanOnceItAdoptsADifferentNoteFromTheHub() async {
        let notes = harness.make()
        notes.edit("Wake up")
        _ = await notes.flush()
        #expect(notes.phase == .saved)
        harness.saved = "Someone else's later note"
        notes.sync()
        #expect(notes.text == "Someone else's later note")
        #expect(notes.phase == .clean)
    }

    @Test func adoptsAThirdWritersNoteThatLandedDuringItsSave() async {
        harness.saved = "first"
        let notes = harness.make()
        notes.edit("mine")
        harness.beforeRequest = { [harness] _ in harness.saved = "third" }
        #expect(await notes.flush() == outcome(true, true))
        #expect(notes.text == "third")
        #expect(notes.phase == .clean)
    }

    @Test func chainsASaveForTextTypedDuringTheFirstAndIgnoresItsOwnEcho() async {
        var calls: [Int] = []
        let notes = harness.make()
        harness.beforeRequest = { [harness] call in
            calls.append(call)
            if call == 1 { notes.edit("First and more") }
            if call == 2 { harness.saved = "First" }
        }
        notes.edit("First")
        #expect(await notes.flush() == outcome(true, true))
        #expect(calls == [1, 2])
        #expect(notes.text == "First and more")
        #expect(notes.phase == .saved)
        #expect(harness.drafts == nil)
    }

    @Test func doesNotAdoptALateEchoOfAnEarlierSaveDuringABurst() async {
        let notes = harness.make()
        harness.beforeRequest = { [harness] call in
            if call == 1 { notes.edit("B") } else if call == 2 { notes.edit("C") } else if call == 3 { harness.saved = "A" }
        }
        notes.edit("A")
        #expect(await notes.flush() == outcome(true, true))
        #expect(notes.text == "C")
        #expect(notes.phase == .saved)
    }

    @Test func adoptsARemoteWriteThatRestoresAValueAnEarlierChainSent() async {
        let notes = harness.make()
        notes.edit("ok")
        _ = await notes.flush()
        notes.edit("new text")
        harness.beforeRequest = { [harness] _ in harness.saved = "ok" }
        #expect(await notes.flush() == outcome(true, true))
        #expect(notes.text == "ok")
        #expect(notes.phase == .clean)
    }

    @Test func stopsChainingOnceASaveFails() async {
        let notes = harness.make()
        harness.beforeRequest = { [harness] call in
            if call == 1 { notes.edit("newer") }
            if call == 2 { harness.failure = TransientError() }
        }
        notes.edit("first")
        #expect(await notes.flush() == outcome(false, false))
        #expect(harness.hub.calls.count == 2)
        #expect(notes.phase == .failed)
        #expect(harness.drafts == ["local:s1": "newer"])
    }

    @Test func keepsANoteItCouldNotSaveAndSendsItFromTheNextOpen() async {
        harness.failure = TransientError()
        let notes = harness.make()
        notes.edit("Measure on magic-kingdom")
        #expect(await notes.flush() == outcome(false, false))
        #expect(notes.phase == .failed)
        #expect(harness.drafts == ["local:s1": "Measure on magic-kingdom"])
        harness.failure = nil
        let reopened = harness.make()
        #expect(reopened.text == "Measure on magic-kingdom")
        #expect(reopened.phase == .failed)
        #expect(await reopened.flush() == outcome(true, true))
        #expect(harness.drafts == nil)
    }

    @Test func reconnectRetriesOnlyTheFailedNoteOnItsWritableSession() async throws {
        let notes = harness.make()
        notes.sync()
        notes.edit("Retained note")
        harness.hub.isConnected = false
        notes.sync()
        harness.failure = HubConnectionError.timedOut
        #expect(await notes.flush() == outcome(false, false))
        let original = try #require(harness.hub.sent(.notesHumanSet).first)
        harness.failure = nil
        harness.writable = false
        harness.hub.generation += 1
        harness.hub.isConnected = true
        notes.sync()
        await settle()
        #expect(harness.hub.count(.notesHumanSet) == 1)
        harness.writable = true
        harness.instanceId = "other-instance"
        notes.sync()
        await settle()
        #expect(harness.hub.count(.notesHumanSet) == 1)
        harness.instanceId = original.expectedInstanceId
        notes.sync()
        notes.sync()
        try await settled("the retained note reached its original session", within: .seconds(2)) { notes.phase == .saved }
        #expect(harness.hub.sent(.notesHumanSet) == [original, original])
        #expect(harness.drafts == nil)

        notes.edit("Still typing")
        harness.hub.isConnected = false
        notes.sync()
        harness.hub.isConnected = true
        notes.sync()
        await settle()
        #expect(notes.phase == .editing)
        #expect(harness.hub.count(.notesHumanSet) == 2)
    }

    @Test func anOpenSessionResendsItsUnacknowledgedNoteAfterTheNextHandshake() async throws {
        let ref = "local:note"
        var history = Kit.read([], authoritative: true)
        history.thread.evener.ref = ref
        history.thread.evener.instanceId = "note-instance"
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ])
        let storage = InMemoryPersistence()
        let hub = HubScope(hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
                           settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        try await settled("the session can save notes") { handle.scope.thread.model?.capabilities.sharedNotes == true }
        let notes = handle.scope.notes
        notes.edit("Keep this note")
        let saving = Task { await notes.flush() }
        let method = WireMethod.notesHumanSet.name
        let first = try #require(await wire.next(method)?.params(as: NotesHumanSetParams.self))
        await wire.drop()
        #expect(await saving.value.saved == false)
        #expect(notes.phase == .failed)
        try await wire.connect()
        try await settled("the open note retried on the new connection", within: .seconds(3)) {
            wire.socket?.sentFrames.contains { SentFrame($0)?.method == method } == true
        }
        let retry = await wire.next(method)
        #expect(try retry?.params(as: NotesHumanSetParams.self) == first)
        wire.reply(retry, NotesHumanSetResponse(note: first.note, receipt: MutationReceipt(clientMutationId: first.clientMutationId)))
        try await settled("the retained note was saved") { notes.phase == .saved }
        #expect(wire.socket?.sentFrames.filter { SentFrame($0)?.method == method }.count == 1)
    }

    @Test func keepsANoteTypedWithNoInstance() async {
        harness.instanceId = nil
        let notes = harness.make()
        notes.edit("Offline thought")
        #expect(await notes.flush() == outcome(false, false))
        #expect(harness.hub.calls.isEmpty)
        #expect(notes.phase == .failed)
        #expect(harness.drafts == ["local:s1": "Offline thought"])
    }

    @Test func sendsNothingWhileTheSessionTakesNoNotes() async {
        harness.writable = false
        let notes = harness.make()
        notes.edit("kept")
        notes.blur()
        #expect(notes.phase == .scheduled)
        #expect(await notes.flush() == outcome(false, false))
        #expect(notes.phase == .editing)
        #expect(harness.hub.calls.isEmpty)
        #expect(harness.drafts == ["local:s1": "kept"])
    }

    @Test func savesTenSecondsAfterLeavingTheFieldAndFocusingCancelsIt() async {
        let notes = harness.make()
        notes.edit("later")
        notes.blur()
        #expect(notes.phase == .scheduled)
        notes.focus()
        #expect(notes.phase == .editing)
        await settle()
        harness.clock.advance(by: .seconds(10))
        await settle()
        #expect(harness.hub.calls.isEmpty)
        notes.blur()
        await harness.clock.waitForSleeper()
        harness.clock.advance(by: .seconds(10))
        await eventually { notes.phase == .saved }
        #expect(harness.hub.calls.count == 1)
    }

    @Test func clipsToTheHubsLimitByWholeScalars() {
        let notes = harness.make()
        notes.edit(String(repeating: "a", count: 1001))
        #expect(notes.text.unicodeScalars.count == 1000)
        notes.edit(String(repeating: "😀", count: 1001))
        #expect(notes.text.unicodeScalars.count == 1000)
        #expect(notes.text == String(repeating: "😀", count: 1000))
    }

    @Test func typingInsideAFullNoteKeepsItsEnd() {
        let notes = harness.make()
        let full = String(repeating: "a", count: 995) + "tail."
        notes.edit(full)
        // A keystroke in the middle of a full note is refused; the end of
        // the note stays.
        notes.edit(String(repeating: "a", count: 500) + "X" + String(repeating: "a", count: 495) + "tail.")
        #expect(notes.text == full)
        // A paste near the limit goes in as far as it fits, ahead of the
        // text after it.
        let nearly = String(repeating: "a", count: 990) + "tail."
        notes.edit(nearly)
        notes.edit(String(repeating: "a", count: 500) + "0123456789" + String(repeating: "a", count: 490) + "tail.")
        #expect(notes.text == String(repeating: "a", count: 500) + "01234" + String(repeating: "a", count: 490) + "tail.")
    }

    @Test func followsTheHubsNoteUnlessTextIsUnsaved() {
        let notes = harness.make()
        harness.saved = "from hub"
        notes.sync()
        #expect(notes.text == "from hub")
        notes.edit("mine")
        harness.saved = "newer from hub"
        notes.sync()
        #expect(notes.text == "mine")
        #expect(notes.phase == .editing)
        harness.saved = "mine"
        notes.sync()
        #expect(notes.phase == .clean)
        #expect(harness.drafts == nil)
    }

    @Test func typingBackToTheHubsTextGoesCleanAndKeepsNoDraft() async {
        harness.saved = "same"
        let notes = harness.make()
        notes.edit("different")
        notes.blur()
        #expect(harness.drafts == ["local:s1": "different"])
        notes.edit("same")
        #expect(notes.phase == .clean)
        #expect(harness.drafts == nil)
    }

    @Test func writesTheDraftOnceTypingPausesAndAtOnceOnBlur() async {
        let notes = harness.make()
        notes.edit("a")
        notes.edit("ab")
        #expect(harness.drafts == nil)
        await harness.clock.waitForSleeper()
        harness.clock.advance(by: .milliseconds(500))
        await settle()
        #expect(harness.drafts == ["local:s1": "ab"])
        notes.edit("abc")
        notes.dispose()
        #expect(harness.drafts == ["local:s1": "abc"])
    }

    @Test func keepsBothSessionsDraftsUnderOneHub() {
        let first = harness.make()
        let second = NotesController(
            hub: harness.hub, persistence: harness.persistence, clock: harness.clock, hubId: "hub-1", ref: "local:s2",
            instanceId: { nil }, savedNote: { "" }, working: { false }, writable: { true }
        )
        first.edit("one")
        second.edit("two")
        first.blur()
        second.blur()
        #expect(harness.drafts == ["local:s1": "one", "local:s2": "two"])
    }

    @Test func removesALinkWithAFreshMutationId() async {
        harness.hub.on(.urlsRemove) { _ in UrlsRemoveResponse() }
        let notes = harness.make()
        #expect(await notes.removeLink("url-1") == .removed)
        let sent = harness.hub.sent(.urlsRemove)
        #expect(sent.map(\.id) == ["url-1"])
        #expect(sent.map(\.ref) == ["local:s1"])
        #expect(sent.map(\.expectedInstanceId) == ["instance-1"])
        #expect(sent.first?.clientMutationId.isEmpty == false)
        let refusal = wireError(.invalidParams)
        harness.hub.on(.urlsRemove) { _ in throw refusal }
        #expect(await notes.removeLink("url-2") == .failed(.hub(refusal)))
        harness.instanceId = nil
        #expect(await notes.removeLink("url-3") == .noInstance)
        #expect(harness.hub.count(.urlsRemove) == 2)
    }

    @Test func setsAndClearsTheGoal() async throws {
        harness.hub.on(.goalSet) { params in GoalSetResponse(started: !params.objective.isEmpty) }
        let notes = harness.make()
        #expect(try await notes.setGoal("Ship it"))
        #expect(try await !notes.setGoal(""))
        #expect(harness.hub.sent(.goalSet).map(\.objective) == ["Ship it", ""])
        #expect(harness.hub.sent(.goalSet).map(\.ref) == ["local:s1", "local:s1"])
    }
}
