import AppWireTypes
import Testing
@testable import EvenerCore

/// Translated from appwire-client/typescript/reducer.history.test.ts: the
/// reducer's versioned history, live overlay and the read state machine, one
/// test per client rule on minimal wire fixtures.
struct ThreadHistoryTests {
    typealias K = Kit

    @Test func aNewerPageOmissionSurvivesSavedFallbackAndDelayedHistory() {
        let ends = [K.item("older", 10), K.item("older", 20)]
        let omitted = K.item("older", 15)
        let full = K.turn("older", 21, [ends[0], omitted, ends[1]])
        var oldPage = K.page([full], length: 110)
        oldPage.servedFrom = ThreadWireValues.ServedFrom.liveDaemon
        var current = K.page([K.turn("older", 21, ends)], length: 120)
        current.servedFrom = ThreadWireValues.ServedFrom.liveDaemon
        let model = K.hydrate(K.read([K.turn("latest", 91, [K.item("latest", 90)])]))
            .paging(oldPage).paging(current)
        #expect(model.text(of: omitted.id) == nil)
        let (issued, generation) = model.issued()
        let outside = K.item("earlier", 3)
        var saved = K.read([K.turn("earlier", 4, [outside]), full], length: 110, requestGeneration: generation)
        saved.servedFrom = ThreadWireValues.ServedFrom.savedIndex
        saved.fallbackReason = "live-read-failed"
        let fallback = issued.reading(saved)
        #expect(fallback.text(of: omitted.id) == nil)
        #expect(fallback.text(of: outside.id) == outside.text)
        #expect(fallback.paging(oldPage).text(of: omitted.id) == nil)
        #expect(fallback.applying(K.updated([omitted], length: 110)).text(of: omitted.id) == nil)
        #expect(fallback.applying(K.updated([omitted], length: 130)).text(of: omitted.id) == omitted.text)
        let (replacing, nextGeneration) = fallback.issued()
        let replacement = K.read([full], incarnation: "other", length: 105, requestGeneration: nextGeneration)
        #expect(replacing.reading(replacement).text(of: omitted.id) == omitted.text)
    }

    // MARK: Merging history by version

    @Test func aLowerVersionIsIgnoredAndAnEqualOneIsANoOp() {
        let model = K.hydrate([K.turn("t1", 3, [K.item("t1", 2) { $0.text = "current" }])])
        let lower = model.applying(K.updated([K.item("t1", 2) { $0.text = "stale"; $0.version = 2 }]))
        #expect(lower.text(of: K.itemKey("t1", 2)) == "current")
        let equal = model.applying(K.updated([K.item("t1", 2) { $0.text = "same version" }]))
        #expect(equal.model.turns == model.model.turns)
        let higher = model.applying(K.updated([K.item("t1", 2) { $0.text = "newer"; $0.version = 9 }]))
        #expect(higher.text(of: K.itemKey("t1", 2)) == "newer")
    }

    @Test func anUpdateNeverRemovesAnItem() {
        let model = K.hydrate([K.turn("t1", 2, [K.item("t1", 0), K.item("t1", 1)])])
        let next = model.applying(K.updated([K.item("t1", 5)], [K.turn("t1", 6)]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1), K.itemKey("t1", 5)])])
    }

    @Test func turnsMergeByVersionToo() {
        let model = K.hydrate([K.turn("t1", 4, [K.item("t1", 0)], status: "inProgress")])
        let older = model.applying(K.updated([], [K.turn("t1", 3, status: "failed")]))
        #expect(older.model.turns.first?.status == "inProgress")
        let newer = model.applying(K.updated([], [K.turn("t1", 5, status: "completed")]))
        #expect(newer.model.turns.first?.status == "completed")
        #expect(newer.model.turns.first?.version == 5)
    }

    @Test func itemsDisplayByPositionAndTurnsByTheirFirstItemsPosition() {
        let model = K.hydrate([K.turn("t2", 11, [K.item("t2", 10)])])
        let next = model.applying(
            K.updated([K.item("t2", 12), K.item("t1", 3), K.item("t2", 11, part: 1)], [K.turn("t1", 4)]))
        #expect(next.shown == [
            Shown("t1", [K.itemKey("t1", 3)]),
            Shown("t2", [K.itemKey("t2", 10), K.itemKey("t2", 11, 1), K.itemKey("t2", 12)]),
        ])
    }

    @Test func anOlderPageMergesByVersionAndNeverReplacesNewerHeldItems() {
        let model = K.hydrate([K.turn("t2", 11, [K.item("t2", 10) { $0.text = "live" }])])
        let next = model.paging(
            K.page([
                K.turn("t1", 4, [K.item("t1", 3)]),
                K.turn("t2", 11, [K.item("t2", 10) { $0.text = "old"; $0.version = 10 }]),
            ]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 3)]), Shown("t2", [K.itemKey("t2", 10)])])
        #expect(next.text(of: K.itemKey("t2", 10)) == "live")
    }

    @Test func anOmittedTextOrPayloadKeepsTheHeldValueThroughAHigherVersion() {
        let tool = K.item("t1", 0) {
            $0.type = "commandExecution"
            $0.output = "held output"
            $0.toolName = "shell"
        }
        let model = K.hydrate([K.turn("t1", 1, [tool])])
        let next = model.applying(
            K.updated([
                K.item("t1", 0) {
                    $0.type = "commandExecution"
                    $0.text = ""
                    $0.status = "completed"
                    $0.version = 4
                }
            ]))
        let item = next.model.turns[0].items[0]
        #expect(item.version == 4)
        #expect(item.status == "completed")
        #expect(item.output == "held output")
        #expect(item.toolName == "shell")
        #expect(item.text == "entry 0")
    }

    // MARK: The generation state machine

    @Test func anOlderEpochUpdateIsDiscarded() {
        let model = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)])], epoch: 3))
        let next = model.applying(K.updated([K.item("t1", 4)], epoch: 2))
        #expect(next.shown == model.shown)
        #expect(next.model.history?.invalidatedAtGeneration == nil)
    }

    @Test func anUpdateFromALowerBootGenerationIsIgnored() {
        let model = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)])], bootGeneration: "4"))
        let next = model.applying(K.updated([K.item("t1", 4)], bootGeneration: "3"))
        #expect(next.shown == model.shown)
        #expect(next.model.history?.invalidatedAtGeneration == nil)
    }

    @Test func aHigherBootGenerationInvalidatesDropsUpdatesAndTheNextLatestWindowReplaces() {
        let model = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)])], bootGeneration: "1"))
        let invalid = model.applying(K.updated([K.item("t1", 4)], bootGeneration: "2"))
        #expect(invalid.model.history?.invalidatedAtGeneration == 1)
        #expect(invalid.shown == model.shown)
        let dropped = invalid.applying(K.updated([K.item("t1", 5)], bootGeneration: "2"))
        #expect(dropped.shown == model.shown)
        let overlayDropped = dropped.applying(K.upserted(K.streamOverlay("t1", "r9", 0, "hi")))
        #expect(overlayDropped.model.overlay == [:])

        let (issued, generation) = overlayDropped.issued()
        let replaced = issued.reading(
            K.read([K.turn("t9", 3, [K.item("t9", 2)])], bootGeneration: "2", requestGeneration: generation))
        #expect(replaced.shown == [Shown("t9", [K.itemKey("t9", 2)])])
        #expect(replaced.model.history?.invalidatedAtGeneration == nil)
        #expect(replaced.model.history?.bootGeneration == "2")
    }

    @Test func aLatestWindowFromAnotherGenerationTokenReplacesWholeHistory() {
        let model = K.hydrate(
            K.read(
                [K.turn("t1", 1, [K.item("t1", 0)]), K.turn("t2", 3, [K.item("t2", 2)])],
                bootGeneration: BootGeneration.daemonless))
        let (issued, generation) = model.issued()
        let next = issued.reading(
            K.read([K.turn("t2", 3, [K.item("t2", 2)])], bootGeneration: "7", requestGeneration: generation))
        #expect(next.shown == [Shown("t2", [K.itemKey("t2", 2)])])
    }

    @Test func aResyncPushInvalidatesTheRecoveringReadIsDroppedAndTheNextOneReplaces() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let (reading, recovering) = model.issued()
        let invalid = reading.applying(K.resync(bootGeneration: "1", epoch: 1))
        #expect(invalid.model.history?.invalidatedAtGeneration == recovering)
        // The read's cut was taken before the resync: it carries the older
        // epoch.
        let stale = invalid.reading(
            K.read([K.turn("t1", 5, [K.item("t1", 0), K.item("t1", 4)])], epoch: 0, requestGeneration: recovering))
        #expect(stale == invalid)
        let (reissued, fresh) = stale.issued()
        let replaced = reissued.reading(K.read([K.turn("t1", 2, [K.item("t1", 1)])], epoch: 1, requestGeneration: fresh))
        #expect(replaced.shown == [Shown("t1", [K.itemKey("t1", 1)])])
        #expect(replaced.model.history?.epoch == 1)
    }

    // A peer that stamps no boot generation leaves two boots of one daemon
    // indistinguishable, and epochs count again from zero in each.

    private var clearedWithoutABoot: ThreadSyncState {
        K.hydrate(K.read([K.turn("t1", 2, [K.item("t1", 1)])], bootGeneration: "", epoch: 1, incarnation: "inc_cleared"))
    }

    private func savedWithoutABoot(_ generation: UInt, incarnation: String = "inc_saved") -> ThreadHistoryReadResponse {
        K.read(
            [K.turn("t1", 1, [K.item("t1", 0)])], bootGeneration: "", epoch: 0, incarnation: incarnation,
            requestGeneration: generation)
    }

    @Test func aLowerEpochWithoutABootReplacesAnotherIncarnation() {
        let (issued, generation) = clearedWithoutABoot.issued()
        let next = issued.reading(savedWithoutABoot(generation))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        #expect(next.model.history?.epoch == 0)
        #expect(next.model.history?.incarnation == "inc_saved")
    }

    @Test func aLowerEpochWithoutABootReplacesInvalidHistoryOnlyWhenAskedForAfterwards() {
        let (reading, before) = clearedWithoutABoot.issued()
        let invalid = reading.applying(K.resync(epoch: 2))
        #expect(invalid.model.history?.invalidatedAtGeneration == before)
        #expect(invalid.reading(savedWithoutABoot(before)) == invalid)
        let (issued, after) = invalid.issued()
        let next = issued.reading(savedWithoutABoot(after))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        #expect(next.model.history?.isLive == true)
    }

    @Test func aLowerEpochWithoutABootNeverWinsFromAnOlderSource() {
        let (first, superseded) = clearedWithoutABoot.issued()
        let (issued, newest) = first.issued()
        #expect(issued.reading(savedWithoutABoot(superseded)) == issued)
        var nameless = savedWithoutABoot(newest)
        nameless.snapshot = nil
        #expect(issued.reading(nameless) == issued)
        let updated = issued.applying(
            K.updated([K.item("t1", 4)], bootGeneration: "", epoch: 0, incarnation: "inc_before"))
        #expect(updated.shown == issued.shown)
        #expect(updated.model.history?.isLive == true)
    }

    /// The record of a resumed daemon can have grown, or have lost the end a
    /// crash left unsynced.
    @Test(arguments: [200, 5]) func aResumedDaemonWithoutABootReplacesTheSameIncarnation(length: Int) {
        // The hub announces the resumed daemon without an epoch, and the
        // daemon's first update can come before the read it asks for.
        let waiting = clearedWithoutABoot.applying(K.resync()).applying(
            K.updated([K.item("t1", 3)], bootGeneration: "", epoch: 0, incarnation: "inc_cleared", length: length))
        let (issued, generation) = waiting.issued()
        var read = savedWithoutABoot(generation, incarnation: "inc_cleared")
        read.snapshot = SnapshotIdentity(incarnation: "inc_cleared", length: length)
        let next = issued.reading(read)
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        #expect(next.model.history?.epoch == 0)
        #expect(next.model.history?.length == UInt(length))
        let updated = next.applying(
            K.updated([K.item("t1", 4)], bootGeneration: "", epoch: 0, incarnation: "inc_cleared", length: length + 5))
        #expect(updated.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 4)])])
    }

    @Test func aNamedBootStillOrdersEpochsAcrossIncarnations() {
        let (issued, generation) = K.hydrate(K.read([K.turn("t1", 2, [K.item("t1", 1)])], epoch: 1)).issued()
        let late = K.read([K.turn("t1", 1, [K.item("t1", 0)])], incarnation: "inc_b", requestGeneration: generation)
        #expect(issued.reading(late) == issued)
    }

    @Test func anEpochlessResyncOnlyAsksForARead() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let next = model.applying(K.resync())
        #expect(next.model.history?.isLive == true)
        #expect(next.model.history?.length == model.model.history?.length)
        #expect(next.model.history?.turns == model.model.history?.turns)
        #expect(next.model.lastFrameAt == K.now)
    }

    @Test func aReadWithANewerEpochReplacesInsteadOfMerging() {
        let model = K.hydrate([K.turn("t1", 2, [K.item("t1", 0), K.item("t1", 1)])])
        let (issued, generation) = model.issued()
        let next = issued.reading(K.read([K.turn("t1", 3, [K.item("t1", 2)])], epoch: 1, requestGeneration: generation))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 2)])])
    }

    @Test func anUpdateFromAnotherIncarnationInvalidatesTheThread() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let next = model.applying(K.updated([K.item("t1", 4)], incarnation: "inc_b"))
        #expect(next.model.history?.invalidatedAtGeneration == 1)
        #expect(next.shown == model.shown)
    }

    // MARK: Request generations and incarnations

    @Test func requestGenerationsNeverResetEvenWhenAReadReplacesHistory() {
        let model = K.hydrate(K.read([], requestGeneration: 1))
        let (first, one) = model.issued()
        let replaced = first.reading(K.read([], bootGeneration: "2", requestGeneration: one))
        let (_, two) = replaced.issued()
        #expect([one, two] == [2, 3])
    }

    @Test func aStaleGenerationResponseIsDiscardedAfterANewerOneApplied() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let (abandoned, older) = model.issued()
        let (issued, newer) = abandoned.issued()
        let applied = issued.reading(
            K.read([K.turn("t5", 6, [K.item("t5", 5)])], incarnation: "inc_b", requestGeneration: newer))
        #expect(applied.model.history?.appliedGeneration == newer)
        let late = applied.reading(
            K.read([K.turn("t1", 1, [K.item("t1", 0)])], incarnation: "inc_a", requestGeneration: older))
        #expect(late == applied)
        #expect(late.shown == [Shown("t5", [K.itemKey("t5", 5)])])
    }

    @Test func aLatestWindowFromANewIncarnationReplacesWholeHistory() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)]), K.turn("t2", 3, [K.item("t2", 2)])])
        let (issued, generation) = model.issued()
        let next = issued.reading(
            K.read(
                [K.turn("t2", 3, [K.item("t2", 2) { $0.text = "rebuilt" }])], incarnation: "inc_b",
                requestGeneration: generation))
        #expect(next.shown == [Shown("t2", [K.itemKey("t2", 2)])])
        #expect(next.text(of: K.itemKey("t2", 2)) == "rebuilt")
        #expect(next.model.history?.incarnation == "inc_b")
    }

    @Test func aSameIncarnationResponseWithAShorterLengthIsDiscarded() {
        let model = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)])], length: 500))
        let (issued, generation) = model.issued()
        let next = issued.reading(
            K.read([K.turn("t1", 3, [K.item("t1", 0), K.item("t1", 2)])], length: 400, requestGeneration: generation))
        #expect(next == issued)
    }

    @Test func aLiveLatestWindowMergesByVersionAndKeepsOlderPages() {
        let model = K.hydrate(K.read([K.turn("t2", 3, [K.item("t2", 2) { $0.text = "held" }])], olderCursor: "c1"))
            .paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])]))
        let (issued, generation) = model.issued()
        let next = issued.reading(
            K.read(
                [K.turn("t2", 4, [K.item("t2", 2) { $0.text = "held"; $0.version = 2 }, K.item("t2", 3)])],
                length: 150, requestGeneration: generation))
        #expect(next.shown == [
            Shown("t1", [K.itemKey("t1", 0)]),
            Shown("t2", [K.itemKey("t2", 2), K.itemKey("t2", 3)]),
        ])
        #expect(next.model.history?.length == 150)
    }

    @Test func backfillPagesAccumulateInAnyOrderAndDropWhenTheirSnapshotIsOlder() {
        let model = K.hydrate(K.read([K.turn("t3", 5, [K.item("t3", 4)])], length: 500))
        let newerPage = model.paging(K.page([K.turn("t2", 3, [K.item("t2", 2)])], length: 600))
        let olderPage = newerPage.paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])], length: 500))
        #expect(olderPage.shown.map(\.turn) == ["t1", "t2", "t3"])
        let shorter = olderPage.paging(K.page([K.turn("t0", 1, [K.item("t0", 0)])], length: 400))
        #expect(shorter.model.turns == olderPage.model.turns)
    }

    @Test func aLiveCutAdvancesWithoutLosingThePageAlreadyInFlight() {
        let latest = K.turn("new", 4, [K.item("new", 3)])
        let held = K.hydrate(K.read([latest], length: 5))
        let updated = held.applying(K.updated([], length: 7))
        #expect(updated.model.history?.length == 7)
        let page = K.page([K.turn("old", 1, [K.item("old", 0)])], length: 5)
        let expanded = updated.paging(page)
        #expect(expanded.shown.map(\.turn) == ["old", "new"])
        #expect(expanded.model.history?.length == 7)
        let (issued, generation) = updated.issued()
        let refreshed = issued.reading(K.read([latest], length: 7, requestGeneration: generation))
        #expect(refreshed.paging(page).shown == refreshed.shown)
    }

    @Test func theHeldLengthNeverAdvancesFromABackfillPageEvenALongerOne() {
        let model = K.hydrate(K.read([K.turn("t3", 5, [K.item("t3", 4)])], length: 500))
        let grown = model.paging(K.page([K.turn("t2", 3, [K.item("t2", 2)])], length: 600))
        #expect(grown.model.history?.length == 500)
        let another = grown.paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])], length: 550))
        #expect(another.shown.map(\.turn) == ["t1", "t2", "t3"])
        #expect(another.model.history?.length == 500)
    }

    @Test func pagesOfANewlySeenIncarnationWaitForItsLatestWindowOthersAreDiscarded() {
        let model = K.hydrate([K.turn("t3", 5, [K.item("t3", 4)])])
        let invalid = model.applying(K.updated([K.item("t3", 6)], incarnation: "inc_b"))
        let first = invalid.paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])], incarnation: "inc_b"))
        let deferred = first.paging(K.page([K.turn("t2", 3, [K.item("t2", 2)])], incarnation: "inc_b"))
        let discarded = deferred.paging(K.page([K.turn("t0", 1, [K.item("t0", 0)])], incarnation: "inc_c"))
        #expect(discarded.shown == model.shown)
        let (issued, generation) = discarded.issued()
        let replaced = issued.reading(
            K.read(
                [K.turn("t3", 7, [K.item("t3", 4), K.item("t3", 6)])], incarnation: "inc_b",
                requestGeneration: generation))
        #expect(replaced.shown == [
            Shown("t1", [K.itemKey("t1", 0)]),
            Shown("t2", [K.itemKey("t2", 2)]),
            Shown("t3", [K.itemKey("t3", 4), K.itemKey("t3", 6)]),
        ])
    }

    // MARK: Authoritative (daemonless) reads

    @Test func anAuthoritativeLatestWindowDropsHeldItemsPastItAndKeepsOlderPages() {
        let model = K.hydrate(
            K.read(
                [K.turn("t2", 4, [K.item("t2", 2), K.item("t2", 3)]), K.turn("t3", 5, [K.item("t3", 4)])],
                bootGeneration: BootGeneration.daemonless, authoritative: true)
        ).paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])], bootGeneration: BootGeneration.daemonless, authoritative: true))
        let (issued, generation) = model.issued()
        // The file was rewritten past entry 2 within the same snapshot lineage.
        let next = issued.reading(
            K.read(
                [K.turn("t2", 3, [K.item("t2", 2) { $0.text = "authoritative" }])],
                bootGeneration: BootGeneration.daemonless, length: 120, requestGeneration: generation,
                authoritative: true))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)]), Shown("t2", [K.itemKey("t2", 2)])])
        #expect(next.text(of: K.itemKey("t2", 2)) == "authoritative")
    }

    @Test func anAuthoritativePageReplacesTheItemsInItsOwnPositionRange() {
        let model = K.hydrate(
            K.read(
                [K.turn("t1", 3, [K.item("t1", 0), K.item("t1", 1), K.item("t1", 2)])],
                bootGeneration: BootGeneration.daemonless, authoritative: true))
        let next = model.paging(
            K.page(
                [K.turn("t1", 3, [K.item("t1", 0) { $0.text = "page" }, K.item("t1", 2) { $0.text = "page" }])],
                bootGeneration: BootGeneration.daemonless, authoritative: true))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 2)])])
        #expect(next.text(of: K.itemKey("t1", 0)) == "page")
    }

    @Test func changesRefreshAHeldToolItemOutsideTheWindow() {
        let tool = K.item("t1", 0) {
            $0.type = "commandExecution"
            $0.callId = "call_1"
            $0.status = "inProgress"
            $0.text = ""
        }
        let model = K.hydrate(
            K.read([K.turn("t2", 6, [K.item("t2", 5)])], bootGeneration: BootGeneration.daemonless, authoritative: true)
        ).paging(K.page([K.turn("t1", 1, [tool])], bootGeneration: BootGeneration.daemonless, authoritative: true))
        let (issued, generation) = model.issued()
        var refreshedTool = tool
        refreshedTool.status = "completed"
        refreshedTool.output = "done"
        refreshedTool.version = 4
        refreshedTool.completedAtEntry = 4
        let next = issued.reading(
            K.read(
                [K.turn("t2", 6, [K.item("t2", 5)])], bootGeneration: BootGeneration.daemonless,
                requestGeneration: generation, authoritative: true,
                changes: HistoryChanges(items: [refreshedTool, K.item("unloaded", 2)])))
        let refreshed = next.model.turns.first { $0.id == "t1" }?.items.first
        #expect(refreshed?.status == "completed")
        #expect(refreshed?.output == "done")
        // Changes refresh held rows only; they never add a turn.
        #expect(!next.model.turns.contains { $0.id == "unloaded" })
    }

    // MARK: The live overlay

    @Test func aStreamTakesDeltasAResetDropsItsAttemptAndTheNextAttemptStreamsAnew() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let first = K.streamOverlay("t1", "r1", 0, "Hel")
        var next = model.applying(K.upserted(first)).applying(K.delta(first.key, "lo"))
        #expect(next.text(of: first.key) == "Hello")
        next = next.applying(.overlayReset(OverlayResetParams(threadId: K.threadId, ref: K.ref, streamId: "r1/0")))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        let second = K.streamOverlay("t1", "r1", 1, "Hi")
        next = next.applying(K.upserted(second)).applying(K.delta(first.key, " stale"))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), second.key])])
        #expect(next.text(of: second.key) == "Hi")
    }

    @Test func aStreamsDisplayedItemCarriesPendingText() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("t1", "r1", 0, "Hel")
        let next = model.applying(K.upserted(stream)).applying(K.delta(stream.key, "lo"))
        #expect(next.model.turns[0].items[1].pendingText == ["Hello"])
    }

    @Test func aStreamingReplyReadsAsItsTextOnce() {
        let model = K.hydrate([K.turn("t1", 1, [], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("t1", "r1", 0, "Hel")
        let next = model.applying(K.upserted(stream)).applying(K.delta(stream.key, "lo"))
        let replies = TranscriptRows.timeline(turns: next.model.turns).compactMap { row -> String? in
            if case .assistant(let message) = row.content { return message.markdown }
            return nil
        }
        #expect(replies == ["Hello"])
    }

    @Test func aStopReadsAsOneInterruption() {
        // A Stop while a reply streams leaves two facts: the round it cut
        // short collapses into a live notice (appoverlay's endRound), and the
        // session records its interrupt marker as a steer in the same turn
        // (agent/session_lifecycle.go), which makes the turn interrupted.
        let asked = K.item("t1", 0) {
            $0.type = "userMessage"
            $0.text = "Count to forty in words"
        }
        let model = K.hydrate([K.turn("t1", 1, [asked], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("t1", "r1", 0, "1 one 2 two 3 three")
        var notice = K.noticeOverlay(0, anchorEntry: 1, turnId: "t1")
        notice.item.eventKind = .interrupted
        notice.item.description = "Interrupted"
        notice.item.text = "The model round ended before its output was recorded."
        let marker = K.item("t1", 1) {
            $0.type = "steering"
            $0.steeringKind = "interrupted"
            $0.text =
                "<system-reminder>\nThe user interrupted the previous turn before it completed. Any partial tool output above is incomplete. Wait for the user's next message before continuing.\n</system-reminder>"
        }
        let stopped = model.applying(K.upserted(stream))
            .applying(K.upserted(notice))
            .applying(K.overlayEnd("r1"))
            .applying(K.updated([marker], [K.turn("t1", 2, status: "interrupted")]))
            .applying(K.status("idle"))
        let interruptions = TranscriptRows.timeline(turns: stopped.model.turns).filter { row in
            guard case .notice(let notice) = row.content else { return false }
            return notice.eventKind == .interrupted || notice.labelledSteeringKind == .interrupted
        }
        #expect(interruptions.count == 1)
    }

    @Test func aStreamIsCoveredOnceHistoryHoldsItsRoundAndLaterDeltasAreIgnored() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("t1", "r1", 0, "Hello")
        let next = model.applying(K.upserted(stream))
            .applying(K.updated([K.item("t1", 1) { $0.text = "Hello there"; $0.roundId = "r1" }]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1)])])
        #expect(next.model.overlay == [:])
        let late = next.applying(K.delta(stream.key, " late"))
        #expect(late.shown == next.shown)
        let reupserted = next.applying(K.upserted(stream))
        #expect(reupserted.model.overlay == [:])
    }

    @Test func aPreviewSurvivesTheAssistantItemAndGoesWithTheCommunicateItem() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let preview = OverlayItem(
            key: "preview:call_c", kind: .preview, turnId: "t1", roundId: "r1", streamId: "r1/0", callId: "call_c",
            item: ThreadItem(type: "agentMessage", id: "preview:call_c", turnId: "t1", text: "Dear user", callId: "call_c"))
        var next = model.applying(K.upserted(preview))
            .applying(K.updated([K.item("t1", 1) { $0.type = "reasoning"; $0.roundId = "r1" }]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1), preview.key])])
        next = next.applying(K.updated([K.item("t1", 2) { $0.callId = "call_c"; $0.text = "Dear user, done" }]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1), K.itemKey("t1", 2)])])
    }

    @Test func aQuietYieldCoversOnlyItsOwnPreview() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        func preview(_ callId: String) -> OverlayItem {
            OverlayItem(
                key: "preview:\(callId)", kind: .preview, turnId: "t1", roundId: "r1", streamId: "r1/0", callId: callId,
                item: ThreadItem(
                    type: "agentMessage", id: "preview:\(callId)", turnId: "t1", text: "Preview \(callId)", callId: callId))
        }
        let next = model.applying(K.upserted(preview("call_q")))
            .applying(K.upserted(preview("call_other")))
            .applying(
                K.updated([
                    K.item("t1", 1) {
                        $0.type = "systemMessage"
                        $0.eventKind = .quietYield
                        $0.callId = "call_q"
                        $0.text = "Ended turn quietly"
                    }
                ]))
        #expect(next.overlay?.keys == ["preview:call_other"])
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1), "preview:call_other"])])
    }

    @Test func settledWriteEvidenceShowsTheRecoveredLiteralSource() throws {
        let original = #"{"file_path":"lib.swift","content":"original"}"#
        let repaired = #"{"file_path":"lib.swift","content":"literal source\n"}"#
        let opener = K.item("t1", 0) {
            $0.type = "commandExecution"
            $0.toolName = "write_file"
            $0.argumentsJson = original
            $0.status = "inProgress"
        }
        let state = K.hydrate([K.turn("t1", 1, [opener], status: "inProgress")], activeTurnId: "t1")
        var overlay = K.toolOverlay("t1", "r1", historyKey: opener.transcriptKey, output: "")
        overlay.item.toolName = "write_file"
        overlay.item.argumentsJson = repaired
        #expect(state.applying(K.upserted(overlay)).model.turns[0].items[0].argumentsJSON == original)
        overlay.item.status = "completed"
        let completed = state.applying(K.upserted(overlay)).model
        #expect(ToolEvidence(completed.turns[0].items[0]) == .written(path: "lib.swift", content: "literal source\n"))
        #expect(completed.history?.turns[0].items[0].argumentsJSON == original)
        overlay.item.argumentsJson = #"{"file_path":"lib.swift"}"#
        #expect(state.applying(K.upserted(overlay)).model.turns[0].items[0].argumentsJSON == original)
    }

    @Test func aToolOverlayIsLaidOverItsInProgressHistoryItemAndDroppedOnceItCompletes() {
        let historyKey = K.itemKey("t1", 1)
        let tool = K.item("t1", 1) {
            $0.type = "commandExecution"
            $0.callId = "call_1"
            $0.status = "inProgress"
            $0.text = ""
        }
        let model = K.hydrate([K.turn("t1", 2, [K.item("t1", 0), tool], status: "inProgress")], activeTurnId: "t1")
        let overlayItem = K.toolOverlay("t1", "r1", historyKey: historyKey, output: "line 1\n")
        var next = model.applying(K.upserted(overlayItem)).applying(K.delta(overlayItem.key, "line 2\n", field: .output))
        let laid = next.model.turns[0].items[1]
        #expect(laid.id == historyKey)
        #expect(laid.version == 2)
        #expect(laid.output == "line 1\nline 2\n")
        #expect(laid.status == "inProgress")

        var completed = tool
        completed.status = "completed"
        completed.output = "recorded"
        completed.version = 4
        completed.completedAtEntry = 4
        next = next.applying(K.updated([completed]))
        #expect(next.model.overlay == [:])
        #expect(next.model.turns[0].items[1].output == "recorded")
        #expect(next.model.turns[0].items[1].overlayKey == nil)
    }

    @Test func overlayEndDropsTheRoundsStreamsPreviewsAndToolsButKeepsNotices() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let next = model.applying(K.upserted(K.streamOverlay("t1", "r1", 0, "partial")))
            .applying(K.upserted(K.toolOverlay("t1", "r1", historyKey: "tool-without-history", output: "")))
            .applying(K.upserted(K.noticeOverlay(0, anchorEntry: 1, turnId: "t1")))
            .applying(K.overlayEnd("r1"))
        #expect(next.overlay?.keys == ["notice:0"])
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), "notice:0"])])
    }

    @Test(arguments: ["history-first", "overlay-first", "read"])
    func aRecordedNoticeIdentityWinsAcrossTurns(delivery: String) {
        var notice = K.noticeOverlay(11, anchorEntry: 1, turnId: "t1")
        notice.item.id = "live-notice-id"
        notice.item.transcriptKey = "notice-identity"
        let recorded = K.item("t2", 1) {
            $0.type = "systemMessage"
            $0.id = "recorded-notice-id"
            $0.transcriptKey = "notice-identity"
        }
        let firstTurn = K.turn("t1", 1, [K.item("t1", 0)])
        var next = K.hydrate([firstTurn])
        switch delivery {
        case "history-first": next = next.applying(K.updated([recorded])).applying(K.upserted(notice))
        case "overlay-first": next = next.applying(K.upserted(notice)).applying(K.updated([recorded]))
        default: next = K.hydrate([firstTurn, K.turn("t2", 2, [recorded])], overlay: [notice])
        }
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)]), Shown("t2", [recorded.id])])
        #expect(next.model.overlay == [:])
        #expect(next.model.turns == next.model.history?.turns)
    }

    @Test func distinctRecordedSteeringAndMemoryItemsDoNotCoverALiveNotice() {
        let notice = K.noticeOverlay(11, anchorEntry: 1, turnId: "t1")
        let steering = K.item("t1", 1) {
            $0.type = "steering"
            $0.steeringKind = "interrupted"
            $0.text = notice.item.text
        }
        let memory = K.item("t1", 2) {
            $0.type = "systemMessage"
            $0.eventKind = ThreadItemEventKind(rawValue: "memory-context")
            $0.text = notice.item.text
        }
        let next = K.hydrate([K.turn("t1", 3, [K.item("t1", 0), steering, memory])], overlay: [notice])
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), notice.key, steering.id, memory.id])])
        #expect(next.model.overlay?[notice.key] == notice)
    }

    @Test func overlayEndDropsUncoveredSlots() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let text = K.streamOverlay("t1", "r1", 0, "pending text")
        var reasoning = K.streamOverlay("t1", "r1", 1, "pending reasoning")
        reasoning.key = "stream:r1/1:reasoning"
        reasoning.item = ThreadItem(
            type: "reasoning", id: "reasoning-live", turnId: "t1", text: "pending reasoning", roundId: "r1")
        let preview = OverlayItem(
            key: "preview:call_c", kind: .preview, turnId: "t1", roundId: "r1", streamId: "r1/1", callId: "call_c",
            item: ThreadItem(type: "agentMessage", id: "preview:call_c", turnId: "t1", text: "preview", callId: "call_c"))
        let tool = K.toolOverlay("t1", "r1", historyKey: K.itemKey("t1", 4), output: "running output")
        var next = [text, reasoning, preview, tool].reduce(model) { $0.applying(K.upserted($1)) }
        next = next.applying(K.overlayEnd("r1"))
        #expect(next.model.overlay == [:])
        next = next.applying(
            K.updated([
                K.item("t1", 1) { $0.roundId = "r1"; $0.text = "recorded text" },
                K.item("t1", 2) { $0.type = "reasoning"; $0.roundId = "r1"; $0.text = "recorded reasoning" },
                K.item("t1", 3) { $0.callId = "call_c"; $0.text = "recorded preview" },
                K.item("t1", 4) {
                    $0.type = "commandExecution"
                    $0.callId = "call_1"
                    $0.text = ""
                    $0.output = "recorded output"
                    $0.status = "completed"
                    $0.completedAtEntry = 5
                },
            ]))
        #expect(next.model.overlay == [:])
        #expect(next.shown == [
            Shown(
                "t1",
                [K.itemKey("t1", 0), K.itemKey("t1", 1), K.itemKey("t1", 2), K.itemKey("t1", 3), K.itemKey("t1", 4)])
        ])
    }

    @Test func historyBeforeEndRetiresACoveredStreamOnce() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("t1", "r1", 0, "text")
        let next = model.applying(K.upserted(stream))
            .applying(K.updated([K.item("t1", 1) { $0.roundId = "r1"; $0.text = "recorded" }]))
        #expect(next.model.overlay == [:])
        let ended = next.applying(K.overlayEnd("r1"))
        #expect(ended.model.overlay == [:])
        #expect(ended.shown == next.shown)
    }

    @Test func aReadReplacesTheOverlayWithItsOwn() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
            .applying(K.upserted(K.streamOverlay("t1", "r1", 0, "old")))
        let (issued, generation) = model.issued()
        let fresh = K.streamOverlay("t1", "r2", 0, "new")
        let next = issued.reading(
            K.read(
                [K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], requestGeneration: generation,
                overlay: [fresh], activeTurnId: "t1"))
        #expect(next.overlay?.keys == [fresh.key])
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0), fresh.key])])
    }

    @Test func aStreamForATurnHistoryDoesNotHoldYetGetsAPlaceholderTurn() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        #expect(model.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        let stream = K.streamOverlay("t2", "r1", 0, "thinking")
        let next = model.applying(K.upserted(stream))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)]), Shown("t2", [stream.key])])
    }

    @Test func overlayItemsTrailTheirTurnInArrivalOrder() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let keys = (0..<6).map { "stream:r\($0)/0:agentMessage" }
        var next = model
        for round in 0..<6 { next = next.applying(K.upserted(K.streamOverlay("t1", "r\(round)", 0, "x"))) }
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)] + keys)])
        // Re-upserting keeps an item's place.
        next = next.applying(K.upserted(K.streamOverlay("t1", "r2", 0, "y")))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)] + keys)])
    }

    @Test func noticesDisplayAtTheirAnchorsOrderedAmongTheItemsOfTwoTurnsBySub() {
        var next = K.hydrate([
            K.turn("t1", 2, [K.item("t1", 0), K.item("t1", 1)]),
            K.turn("t2", 4, [K.item("t2", 2), K.item("t2", 3)], status: "inProgress"),
        ])
        for notice in [
            K.noticeOverlay(2, anchorEntry: 3, turnId: "t2"), K.noticeOverlay(1, anchorEntry: 2, turnId: "t1"),
            K.noticeOverlay(0, anchorEntry: 2, turnId: "t1"),
        ] {
            next = next.applying(K.upserted(notice))
        }
        #expect(next.shown == [
            Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 1), "notice:0", "notice:1"]),
            Shown("t2", [K.itemKey("t2", 2), "notice:2", K.itemKey("t2", 3)]),
        ])
    }

    @Test func aNoticeAnchoredBeforeTheLoadedWindowWaitsForItsPageThenShowsOnceAtItsTurn() {
        let notice = K.noticeOverlay(0, anchorEntry: 5, turnId: "t_old")
        let model = K.hydrate([K.turn("t_new", 51, [K.item("t_new", 50)])], overlay: [notice])
        #expect(model.shown == [Shown("t_new", [K.itemKey("t_new", 50)])])
        #expect(model.model.overlay?[notice.key] == notice)

        let placed = model.paging(K.page([K.turn("t_old", 5, [K.item("t_old", 0), K.item("t_old", 4)])]))
        #expect(placed.model.turns.flatMap(\.items).filter { $0.id == notice.key }.count == 1)
        #expect(placed.shown == [
            Shown("t_old", [K.itemKey("t_old", 0), K.itemKey("t_old", 4), notice.key]),
            Shown("t_new", [K.itemKey("t_new", 50)]),
        ])
        let later = placed.applying(K.updated([K.item("t_new", 51) { $0.text = "success" }]))
        #expect(later.shown.first == placed.shown.first)
        #expect(later.model.turns.flatMap(\.items).filter { $0.id == notice.key }.count == 1)
    }

    @Test func aNoticeBeforeAnyRecordedEntryWaitsWhileThePreludeIsOutsideTheWindow() {
        let notice = K.noticeOverlay(0, anchorEntry: 0, turnId: "")
        let tail = K.hydrate([K.turn("t_new", 51, [K.item("t_new", 50)])], overlay: [notice])
        #expect(tail.shown == [Shown("t_new", [K.itemKey("t_new", 50)])])
        let prelude = K.item("turn_system", 0) {
            $0.type = "systemMessage"
            $0.eventKind = .systemPrompt
            $0.position = ThreadItemPosition(entry: 0, item: 0)
        }
        let placed = tail.paging(K.page([K.turn("turn_system", 1, [prelude])]))
        #expect(placed.shown == [
            Shown("turn_system", [prelude.id, notice.key]),
            Shown("t_new", [K.itemKey("t_new", 50)]),
        ])
    }

    @Test func aNoticeBeforeAnyRecordedEntryShowsAtTheStartOfTheLoadedTranscript() {
        let notice = K.noticeOverlay(0, anchorEntry: 0, turnId: "")
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])], overlay: [notice])
        #expect(model.shown == [Shown("t1", [notice.key, K.itemKey("t1", 0)])])
    }

    @Test func aStartupNoticeWaitsWhenATruncatedWindowOmitsThePreludeBehindIt() {
        let notice = K.noticeOverlay(0, anchorEntry: 0, turnId: "")
        let tail = K.hydrate(
            K.read([K.turn("t1", 1, [K.item("t1", 0)])], overlay: [notice], olderCursor: "cursor_before_prelude"))
        #expect(tail.shown == [Shown("t1", [K.itemKey("t1", 0)])])
        #expect(tail.model.overlay?[notice.key] == notice)
        let prelude = K.item("turn_system", 0) {
            $0.type = "systemMessage"
            $0.eventKind = .systemPrompt
            $0.position = ThreadItemPosition(entry: 0, item: 0)
        }
        let placed = tail.paging(K.page([K.turn("turn_system", 1, [prelude])]))
        #expect(placed.shown == [Shown("turn_system", [prelude.id, notice.key]), Shown("t1", [K.itemKey("t1", 0)])])
    }

    @Test func aRunningTurnsWarningWithNoRecordedPredecessorStaysOnTheRunningTurn() {
        let notice = K.noticeOverlay(0, anchorEntry: 5, turnId: "t_running")
        let model = K.hydrate([K.turn("t_old", 51, [K.item("t_old", 50)])], activeTurnId: "t_running", overlay: [notice])
        #expect(model.shown == [Shown("t_old", [K.itemKey("t_old", 50)]), Shown("t_running", [notice.key])])
    }

    @Test func aTurnlessHistoricalNoticeIsNotAdoptedByAnUnrelatedRunningTurn() {
        let notice = K.noticeOverlay(0, anchorEntry: 5, turnId: "")
        let model = K.hydrate([K.turn("t_new", 51, [K.item("t_new", 50)])], activeTurnId: "t_running", overlay: [notice])
        #expect(model.shown == [Shown("t_new", [K.itemKey("t_new", 50)])])
        #expect(model.model.overlay?[notice.key] == notice)
        let placed = model.paging(K.page([K.turn("t_old", 5, [K.item("t_old", 0), K.item("t_old", 4)])]))
        #expect(placed.shown == [
            Shown("t_old", [K.itemKey("t_old", 0), K.itemKey("t_old", 4), notice.key]),
            Shown("t_new", [K.itemKey("t_new", 50)]),
        ])
    }

    @Test func aTurnlessPreludeNoticeWithAnUnrelatedRunningTurnStaysAtTheTranscriptStart() {
        let notice = K.noticeOverlay(0, anchorEntry: 0, turnId: "")
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])], activeTurnId: "t_running", overlay: [notice])
        #expect(model.shown == [Shown("t1", [notice.key, K.itemKey("t1", 0)])])
    }

    @Test func aTurnlessPreludeNoticeWithNoLoadedTurnsStaysAtTheStart() {
        let notice = K.noticeOverlay(0, anchorEntry: 0, turnId: "")
        let model = K.hydrate([], activeTurnId: "t_running", overlay: [notice])
        #expect(model.shown == [Shown(systemPreludeTurnID, [notice.key])])
    }

    @Test func aNoticeNamingItsOwnPartiallyLoadedTurnStaysInThatTurn() {
        let notice = K.noticeOverlay(0, anchorEntry: 5, turnId: "t_old")
        let model = K.hydrate(
            [K.turn("t_old", 51, [K.item("t_old", 50)]), K.turn("t_new", 60, [K.item("t_new", 59)])],
            activeTurnId: "t_running", overlay: [notice])
        #expect(model.shown == [
            Shown("t_old", [notice.key, K.itemKey("t_old", 50)]),
            Shown("t_new", [K.itemKey("t_new", 59)]),
        ])
    }

    @Test func anOverlayDeltaLeavesEveryOtherTurnUntouched() {
        let model = K.hydrate(
            [K.turn("t1", 1, [K.item("t1", 0)]), K.turn("t2", 3, [K.item("t2", 2)], status: "inProgress")],
            activeTurnId: "t2")
        let stream = K.streamOverlay("t2", "r1", 0, "a")
        let streaming = model.applying(K.upserted(stream))
        let next = streaming.applying(K.delta(stream.key, "b"))
        #expect(next.model.turns[0] == model.model.turns[0])
        #expect(next.model.turns[1] != streaming.model.turns[1])
        #expect(next.text(of: stream.key) == "ab")
        // The quick path matches the full derivation.
        var derived = next
        derived.withDisplay(history: next.heldHistory, overlay: next.overlayOrEmpty)
        #expect(derived.model.turns == next.model.turns)
    }

    // MARK: Calls cut off with their daemon

    /// A read of a turn with one finished call and one that was running.
    private func callsRead(
        status: String, requestGeneration: UInt = 1, fallbackReason: String = ""
    ) -> ThreadHistoryReadResponse {
        let call = { (ordinal: UInt, status: String) in
            K.item("t1", ordinal) {
                $0.type = ThreadWireValues.ItemType.commandExecution
                $0.toolName = "shell"
                $0.text = ""
                $0.status = status
            }
        }
        var read = K.read(
            [K.turn("t1", 2, [call(0, "completed"), call(1, "inProgress")], status: "inProgress")],
            requestGeneration: requestGeneration)
        read.thread.status = ThreadStatus(type: status)
        if status != ThreadStatusValue.active { read.servedFrom = ThreadWireValues.ServedFrom.savedIndex }
        read.fallbackReason = fallbackReason
        return read
    }

    private func statuses(_ turns: [TurnModel]?) -> [String?] { turns?.flatMap(\.items).map(\.status) ?? [] }

    /// The display settles the call no daemon can finish; history keeps what
    /// was recorded, so a daemon that comes back shows its own records.
    @Test(arguments: [ThreadStatusValue.notLoaded, ThreadStatusValue.ended, ThreadStatusValue.closed])
    func aCallCutOffWithItsDaemonShowsAsInterrupted(shutDown: String) {
        let recorded = ["completed", "inProgress"]
        let settled = ["completed", "interrupted"]
        #expect(statuses(K.hydrate(callsRead(status: shutDown)).model.turns) == settled)

        let running = K.hydrate(callsRead(status: ThreadStatusValue.active))
        #expect(statuses(running.model.turns) == recorded)
        let (issued, generation) = running.issued()
        let cold = issued.reading(callsRead(status: shutDown, requestGeneration: generation))
        #expect(statuses(cold.model.turns) == settled)
        #expect(statuses(cold.model.history?.turns) == recorded)

        let (again, next) = cold.issued()
        let live = again.reading(callsRead(status: ThreadStatusValue.active, requestGeneration: next))
        #expect(statuses(live.model.turns) == recorded)
    }

    @Test func aSavedReadThatStandsInForAnUnansweredDaemonLeavesItsRunningCallOpen() {
        let model = K.hydrate(callsRead(status: ThreadStatusValue.notLoaded, fallbackReason: "live-read-failed"))
        #expect(statuses(model.model.turns) == ["completed", "inProgress"])
    }

    // MARK: Failed history

    @Test func aFailedReadKeepsHistoryStopsMergesKeepsTheOverlayLiveAndALaterReadRecovers() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let (reading, generation) = model.issued()
        let failure = HistoryFailure(errorInfo: ErrorInfo.transcriptHistoryFailed.rawValue)
        var failed = reading
        failed.applyHistoryReadFailure(failure, requestGeneration: generation)
        #expect(failed.model.history?.failed == failure)
        #expect(failed.shown == model.shown)
        let unmerged = failed.applying(K.updated([K.item("t1", 3)]))
        #expect(unmerged.shown == model.shown)
        let stream = K.streamOverlay("t1", "r1", 0, "still live")
        let live = unmerged.applying(K.upserted(stream))
        #expect(live.shown == [Shown("t1", [K.itemKey("t1", 0), stream.key])])

        let (issued, next) = live.issued()
        let recovered = issued.reading(
            K.read([K.turn("t1", 4, [K.item("t1", 0), K.item("t1", 3)])], epoch: 1, requestGeneration: next))
        #expect(recovered.model.history?.failed == nil)
        #expect(recovered.shown == [Shown("t1", [K.itemKey("t1", 0), K.itemKey("t1", 3)])])
    }

    @Test func aFailureOfAReadALaterResyncSupersededLeavesTheThreadInvalid() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])]).applying(K.resync(bootGeneration: "1", epoch: 1))
        let (reading, generation) = model.issued()
        let rearmed = reading.applying(K.resync(bootGeneration: "1", epoch: 2))
        var failed = rearmed
        failed.applyHistoryReadFailure(HistoryFailure(errorInfo: nil), requestGeneration: generation)
        #expect(failed == rearmed)
        #expect(failed.model.history?.invalidatedAtGeneration == generation)
        #expect(failed.model.history?.failed == nil)
    }

    @Test func aFailureOlderThanTheNewestIssuedReadIsIgnored() {
        let (abandoned, older) = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])]).issued()
        let (issued, _) = abandoned.issued()
        var failed = issued
        failed.applyHistoryReadFailure(HistoryFailure(errorInfo: nil), requestGeneration: older)
        #expect(failed == issued)
    }

    @Test func aFailureThatAppliesEndsTheInvalidStateAndWhatItAwaited() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])]).applying(K.resync(bootGeneration: "1", epoch: 1))
        let (reading, generation) = model.issued()
        var failed = reading
        failed.applyHistoryReadFailure(HistoryFailure(errorInfo: nil), requestGeneration: generation)
        #expect(failed.model.history?.failed != nil)
        #expect(failed.model.history?.invalidatedAtGeneration == nil)
        #expect(failed.model.history?.awaited == nil)
    }

    // MARK: Running state

    @Test func theRunningTurnIsTheReadsAndThenTheStatusFramesTurn() {
        let model = K.hydrate(
            [K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress"), K.turn("t2", 3, [K.item("t2", 2)], status: "inProgress")],
            activeTurnId: "t2")
        #expect(model.model.runningTurnId == "t2")
        let idle = model.applying(K.status("idle"))
        #expect(idle.model.runningTurnId == nil)
        let running = idle.applying(K.status("active", activeTurnId: "t1"))
        #expect(running.model.runningTurnId == "t1")
    }

    @Test func steeringItemsComeFromHistoryWithTheirServerIdentity() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let steer = K.item("t1", 1) {
            $0.type = "steering"
            $0.source = "user"
            $0.text = "also check the tests"
            $0.clientMutationId = "m1"
        }
        let next = model.applying(K.updated([steer]))
        let shownSteer = next.model.turns[0].items[1]
        #expect(shownSteer.id == K.itemKey("t1", 1))
        #expect(shownSteer.clientMutationId == "m1")
    }

    @Test func aRecordedModelOutputClearsAPendingModelRetry() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
            .applying(
                .modelRetry(
                    ThreadModelRetryParams(
                        threadId: K.threadId, ref: K.ref, attempt: 1, maxAttempts: 3, delayMs: 1000, groupElapsedMs: 10,
                        attemptCap: 3)))
        #expect(model.model.modelRetry != nil)
        let next = model.applying(K.updated([K.item("t1", 1) { $0.roundId = "r1" }]))
        #expect(next.model.modelRetry == nil)
        // An update from an older epoch merges nothing, so the retry stands.
        let older = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], epoch: 2, activeTurnId: "t1"))
            .applying(
                .modelRetry(
                    ThreadModelRetryParams(
                        threadId: K.threadId, ref: K.ref, attempt: 1, maxAttempts: 3, delayMs: 1000, groupElapsedMs: 10,
                        attemptCap: 3)))
        let ignored = older.applying(K.updated([K.item("t1", 1) { $0.roundId = "r1" }], epoch: 1))
        #expect(ignored.model.modelRetry != nil)
    }

    @Test func aVersionedModelMintsNoWarningItem() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let next = model.applying(.warning(WarningParams(threadId: K.threadId, ref: K.ref, message: "rate limit approaching")))
        #expect(next.model.turns == model.model.turns)
    }

    // MARK: Re-invalidation and reconnect

    @Test func aSecondResyncAroundAnInFlightReadReArmsTheReplacementThreshold() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let first = model.applying(K.resync(bootGeneration: "1", epoch: 1))
        let (reading, generation) = first.issued()
        let second = reading.applying(K.resync(bootGeneration: "1", epoch: 2))
        #expect(second.model.history?.invalidatedAtGeneration == generation)
        let stale = second.reading(K.read([K.turn("t1", 2, [K.item("t1", 1)])], epoch: 1, requestGeneration: generation))
        #expect(stale == second)
        let (reissued, next) = stale.issued()
        let replaced = reissued.reading(K.read([K.turn("t1", 3, [K.item("t1", 2)])], epoch: 2, requestGeneration: next))
        #expect(replaced.model.history?.epoch == 2)
        #expect(replaced.model.history?.invalidatedAtGeneration == nil)
    }

    @Test func aHigherBootGenerationOnAnUpdateReArmsAnInvalidThread() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let invalid = model.applying(K.updated([K.item("t1", 4)], bootGeneration: "2"))
        let (reading, generation) = invalid.issued()
        let rearmed = reading.applying(K.updated([K.item("t1", 5)], bootGeneration: "3"))
        #expect(rearmed.model.history?.invalidatedAtGeneration == generation)
    }

    @Test func updatesAtTheGenerationAnInvalidThreadAwaitsDoNotReArmIt() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let invalid = model.applying(K.updated([K.item("t1", 4)], bootGeneration: "2"))
        let (reading, generation) = invalid.issued()
        let same = reading.applying(K.updated([K.item("t1", 5)], bootGeneration: "2"))
        let staleResync = same.applying(K.resync(bootGeneration: "1", epoch: 0))
        #expect(staleResync.model.history?.invalidatedAtGeneration == invalid.model.history?.invalidatedAtGeneration)
        let replaced = staleResync.reading(
            K.read([K.turn("t1", 6, [K.item("t1", 5)])], bootGeneration: "2", requestGeneration: generation))
        #expect(replaced.shown == [Shown("t1", [K.itemKey("t1", 5)])])
    }

    @Test func anInvalidThreadIgnoresALatestWindowFromALowerBootGeneration() {
        var invalid = K.hydrate(K.read([K.turn("t1", 1, [K.item("t1", 0)])], bootGeneration: "3"))
        invalid.invalidateHistory()
        let (issued, generation) = invalid.issued()
        let next = issued.reading(K.read([], bootGeneration: "2", requestGeneration: generation))
        #expect(next == issued)
    }

    @Test func invalidatingMakesTheNextLatestWindowReplaceKeepingDeferredPages() {
        let base = K.hydrate([K.turn("t2", 3, [K.item("t2", 2)])])
            .applying(K.updated([K.item("t2", 4)], incarnation: "inc_b"))
            .paging(K.page([K.turn("t1", 1, [K.item("t1", 0)])], incarnation: "inc_b"))
        var invalid = base
        invalid.invalidateHistory()
        #expect(invalid.model.history?.deferredPages.count == 1)
        let (issued, generation) = invalid.issued()
        #expect(invalid.model.history?.invalidatedAtGeneration == generation - 1)
        let replaced = issued.reading(
            K.read([K.turn("t5", 6, [K.item("t5", 5)])], incarnation: "inc_b", requestGeneration: generation))
        #expect(replaced.shown == [Shown("t1", [K.itemKey("t1", 0)]), Shown("t5", [K.itemKey("t5", 5)])])
    }

    @Test func aReconnectReplacesASameSnapshotHistoryInsteadOfMergingIt() {
        var model = K.hydrate([K.turn("t1", 2, [K.item("t1", 0), K.item("t1", 1)])])
        model.invalidateHistory()
        let (issued, generation) = model.issued()
        let next = issued.reading(K.read([K.turn("t1", 9, [K.item("t1", 8)])], requestGeneration: generation))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 8)])])
    }

    // MARK: Display edges

    @Test func aMergeKeepsTheHeldOlderCursorWhenTheEarliestHeldItemIsOlderThanTheWindow() {
        let model = K.hydrate(K.read([K.turn("t0", 1), K.turn("t2", 3, [K.item("t2", 2)])], olderCursor: "window"))
            .paging(K.page([K.turn("t1", 2, [K.item("t1", 1)])], nextCursor: "older"))
        #expect(model.model.olderCursor == "older")
        let (issued, generation) = model.issued()
        let merged = issued.reading(
            K.read(
                [K.turn("t2", 4, [K.item("t2", 2), K.item("t2", 3)])], requestGeneration: generation,
                olderCursor: "window"))
        #expect(merged.model.olderCursor == "older")
        let (again, next) = merged.issued()
        let empty = again.reading(K.read([], requestGeneration: next))
        #expect(empty.model.olderCursor == "older")
    }

    @Test func anOverlayItemWithoutATurnGoesToTheRunningTurnNeverToATurnWithNoId() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)], status: "inProgress")], activeTurnId: "t1")
        let stream = K.streamOverlay("", "r1", 0, "hi")
        #expect(model.applying(K.upserted(stream)).shown == [Shown("t1", [K.itemKey("t1", 0), stream.key])])
        let idle = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        #expect(idle.applying(K.upserted(stream)).shown == [Shown("t1", [K.itemKey("t1", 0)])])
    }

    @Test func aRecordedItemWithoutATurnIdIsNotMergedIntoATurnWithNoId() {
        let model = K.hydrate([K.turn("t1", 1, [K.item("t1", 0)])])
        let next = model.applying(K.updated([K.item("", 4)]))
        #expect(next.shown == [Shown("t1", [K.itemKey("t1", 0)])])
    }

    // MARK: Read fields

    @Test func aReadKeepsFieldsItOmitsButClearsAWithdrawnServedRoot() {
        var withRoots = K.read([K.turn("t1", 1, [K.item("t1", 0)])])
        withRoots.thread.evener.artifactsDir = "/tmp/artifacts"
        withRoots.thread.evener.instanceId = "inst-1"
        let model = K.hydrate(withRoots)
        #expect(model.model.artifactsDir == "/tmp/artifacts")
        let (issued, generation) = model.issued()
        let next = issued.reading(K.read([K.turn("t1", 1, [K.item("t1", 0)])], requestGeneration: generation))
        #expect(next.model.artifactsDir == nil)
        // The instance a read omits is still the one behind the ref.
        #expect(next.model.instanceId == "inst-1")
    }
}
