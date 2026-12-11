import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Archive and unarchive from the Board: the journal, the hub's receipt and
/// its floor, and the read of where the hub has the session. Port of the
/// archive cases of `mobile-native/src/navigationActions.test.ts`,
/// `board/rowActions.test.ts` and `organizationNavigation.test.ts`, over a
/// real hub session and a scripted socket.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct BoardArchiveTests {
    let sessionID = "abcdefghijklmnopqrstuv"
    var ref: String { "local:\(sessionID)" }
    let liveKey = NavigationResourceKey.section(.live, offset: 0, limit: 50)

    func summary(_ edit: (inout NavigationSessionSummary) -> Void = { _ in }) -> NavigationSessionSummary {
        NavFixture.session(ref) { row in
            row.sessionId = sessionID
            row.live = true
            edit(&row)
        }
    }

    /// A bound, observed Board with one idle row.
    func board(persistence: any Persistence = InMemoryPersistence()) async throws
        -> (BoardHarness, BoardStore, BoardObservation, BoardRow)
    {
        let harness = try BoardHarness()
        let store = BoardStore(session: harness.session, persistence: persistence)
        store.start()
        try await harness.connect()
        let observation = store.observe()
        await harness.answerBoot(live: [summary()])
        await until { store.loaded && !store.reading }
        let row = try #require(store.bands.idle.first)
        return (harness, store, observation, row)
    }

    func archiveCall(_ harness: BoardHarness) async throws -> (SentFrame, ArchiveParams) {
        let frame = try #require(await harness.next(WireMethod.evenerArchiveSet.name))
        return (frame, try frame.params(as: ArchiveParams.self))
    }

    func receipt(revision: UInt) -> NavigationMutation {
        NavigationMutation(generationId: NavFixture.generation, targets: [NavFixture.liveTarget(revision: revision)])
    }

    /// The read of the resource a receipt target names: no page, as
    /// mobile-native's readback sends it.
    func targetRead(_ harness: BoardHarness) async -> SentFrame? {
        await harness.next(WireMethod.evenerNavigationRead.name) {
            $0.navigationRead?.resource == NavFixture.liveTarget(revision: 0).kind.rawValue && $0.navigationRead?.offset == nil
        }
    }

    /// Answers a readback: the manifest, the receipt's live section at
    /// `liveRevision` when there is one, the session's location in `tier`,
    /// and the closing manifest.
    func answerReadback(_ harness: BoardHarness, liveRevision: UInt?, tier: String, revision: UInt = 2) async {
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse(revision: revision))
        if let liveRevision {
            harness.reply(await targetRead(harness), NavFixture.response(liveKey, revision: liveRevision))
        }
        harness.reply(
            await harness.read(.location(ref: ref)), NavFixture.locationResponse(summary(), tier: tier, revision: revision))
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse(revision: revision))
    }

    @Test func archivesARowAndConfirmsItAgainstTheHubsNavigation() async throws {
        let (harness, store, observation, row) = try await board()
        #expect(store.canArchive(row))
        let archiving = Task { await store.archive(row) }
        let (call, params) = try await archiveCall(harness)
        #expect(params == ArchiveParams(kind: .session, id: sessionID, archived: true))
        await until { store.isArchiving(row) }
        harness.reply(call, ArchiveResponse(ok: true, navigation: receipt(revision: 2)))
        await answerReadback(harness, liveRevision: 2, tier: BoardArchive.archivedTier)
        #expect(await archiving.value == .confirmed)
        #expect(!store.isArchiving(row))

        // Undo is the same change the other way.
        let undoing = Task { await store.unarchive(row) }
        let (undo, undoParams) = try await archiveCall(harness)
        #expect(undoParams.archived == false)
        harness.reply(undo, ArchiveResponse(ok: true, navigation: receipt(revision: 3)))
        await answerReadback(harness, liveRevision: 3, tier: NavigationProjectTier.recent.rawValue, revision: 3)
        #expect(await undoing.value == .confirmed)
        observation.end()
        store.stop()
        await harness.close()
    }

    // The hub served navigation older than the change it acknowledged: the
    // change cannot be confirmed from that read.
    @Test func aReadOlderThanTheReceiptLeavesTheChangeUnconfirmed() async throws {
        let (harness, store, observation, row) = try await board()
        let archiving = Task { await store.archive(row) }
        let (call, _) = try await archiveCall(harness)
        harness.reply(call, ArchiveResponse(ok: true, navigation: receipt(revision: 5)))
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse(revision: 5))
        harness.reply(await targetRead(harness), NavFixture.response(liveKey, revision: 4))
        #expect(await archiving.value == .unconfirmed)
        #expect(store.isArchiving(row))
        observation.end()
        store.stop()
        await harness.close()
    }

    // A lost answer leaves the change unresolved: the row stays dimmed, no
    // other change goes out, and reading where the hub has the session
    // settles it.
    @Test func aLostAnswerIsSettledByReadingWhereTheHubHasTheSession() async throws {
        let (harness, store, observation, row) = try await board()
        let archiving = Task { await store.archive(row) }
        let (call, _) = try await archiveCall(harness)
        harness.fail(call)
        #expect(await archiving.value == .unconfirmed)
        #expect(store.isArchiving(row))
        #expect(await store.archive(row) == .notTaken)

        await answerReadback(harness, liveRevision: nil, tier: BoardArchive.archivedTier)
        await until { !store.isArchiving(row) }
        let again = Task { await store.unarchive(row) }
        let (undo, _) = try await archiveCall(harness)
        harness.reply(undo, ArchiveResponse(ok: true, navigation: receipt(revision: 3)))
        await answerReadback(harness, liveRevision: 3, tier: NavigationProjectTier.current.rawValue, revision: 3)
        #expect(await again.value == .confirmed)
        observation.end()
        store.stop()
        await harness.close()
    }

    // The journal is the device's: a change whose outcome was never learned
    // is still held after a relaunch, and checked once the Board is back.
    @Test func anUnresolvedChangeIsCheckedAfterARelaunch() async throws {
        let persistence = InMemoryPersistence()
        let (harness, store, observation, row) = try await board(persistence: persistence)
        let archiving = Task { await store.archive(row) }
        let (call, _) = try await archiveCall(harness)
        harness.fail(call)
        #expect(await archiving.value == .unconfirmed)
        harness.fail(await harness.read(.manifest))
        await until { store.isArchiving(row) }
        observation.end()
        store.stop()
        await harness.close()

        let next = try BoardHarness(saved: harness.session.hub)
        let relaunched = BoardStore(session: next.session, persistence: persistence)
        #expect(relaunched.isArchiving(row))
        relaunched.start()
        try await next.connect()
        let shown = relaunched.observe()
        await next.answerBoot(live: [summary()])
        await answerReadback(next, liveRevision: nil, tier: BoardArchive.archivedTier)
        await until { !relaunched.isArchiving(row) }
        shown.end()
        relaunched.stop()
        await next.close()
    }

    // A change the device cannot record is never sent, since nothing could
    // check it afterwards.
    @Test func aJournalThatCannotSaveSendsNothing() async throws {
        let persistence = FlakyPersistence()
        let (harness, store, observation, row) = try await board(persistence: persistence)
        persistence.failSaves(true)
        #expect(await store.archive(row) == .notTaken)
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.method != WireMethod.evenerArchiveSet.name })
        #expect(!store.isArchiving(row))
        observation.end()
        store.stop()
        await harness.close()
    }

    @Test func nothingGoesOutWhileTheBoardIsOffScreen() async throws {
        let (harness, store, observation, row) = try await board()
        observation.end()
        #expect(await store.archive(row) == .notTaken)
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.method != WireMethod.evenerArchiveSet.name })
        store.stop()
        await harness.close()
    }

    @Test func archivesOnlyASessionsOwnRow() {
        let own = summary()
        #expect(BoardArchive.target(own) == sessionID)
        var subagent = own
        subagent.kind = "subagent"
        #expect(BoardArchive.target(subagent) == nil)
        var misnamed = own
        misnamed.sessionId = "another"
        #expect(BoardArchive.target(misnamed) == nil)
        let remote = NavFixture.session("paradise-park:t1") { $0.hostId = "paradise-park" }
        #expect(BoardArchive.target(remote) == "paradise-park:t1")
        #expect(BoardArchive.locationRef(sessionID) == ref)
        #expect(BoardArchive.locationRef("paradise-park:t1") == "paradise-park:t1")
        #expect(BoardArchive.locationRef("local:short") == nil)
        #expect(BoardArchive.locationRef("not a ref") == nil)
    }

    @Test func decodesALocationAndRefusesOneWithTwoSessions() throws {
        let key = NavigationResourceKey.location(ref: ref)
        let decoded = try NavigationCodec.decode(key, NavFixture.locationResponse(summary(), tier: "archived"))
        guard case .snapshot(_, let graph) = decoded else {
            Issue.record("not a snapshot")
            return
        }
        let location = try #require(NavigationCodec.location(graph))
        #expect(location.ref == ref)
        #expect(location.tier == "archived")
        #expect(location.session?.sessionId == sessionID)

        let two = NavFixture.typedSnapshot(key, sessions: [summary(), NavFixture.session("local:other")])
        #expect(throws: NavigationCodecError.self) {
            try NavigationCodec.decode(key, NavFixture.response(data: NavFixture.json(two)))
        }
    }
}
