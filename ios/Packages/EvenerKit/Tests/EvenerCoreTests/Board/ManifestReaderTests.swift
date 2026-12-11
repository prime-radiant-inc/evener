import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of the manifest cases of `mobile-native/src/board/boardData.test.ts`.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ManifestReaderTests {
    let calls = PendingCalls<NavigationReadParams, NavigationReadResponse>()

    func makeReader() -> ManifestReader {
        ManifestReader(read: calls.handler, onChange: {})
    }

    func target(_ kind: NavigationTargetKind, revision: UInt) -> NavigationInvalidationTarget {
        NavigationInvalidationTarget(kind: kind, revision: revision)
    }

    /// A reader whose first read has landed.
    func loaded() async -> ManifestReader {
        let reader = makeReader()
        reader.start()
        await until { calls.count == 1 }
        calls.resolve(0, NavFixture.manifestResponse())
        await until { reader.state.loaded }
        return reader
    }

    @Test func readsOnStartAndRereadsWhenTheHubInvalidatesIt() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.manifest, revision: 2)))
        await until { calls.count == 2 }
        reader.invalidate(NavFixture.invalidated(sequence: 2, target(.manifest, revision: 2)))
        calls.resolve(1, NavFixture.manifestResponse(revision: 2, live: 7))
        await until { reader.state.manifest?.sections.live.count == 7 }
        await settle()
        #expect(calls.count == 2)
    }

    @Test func rereadsWhenAnInvalidationNamesANewerRevisionThanTheReadReturned() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.manifest, revision: 2)))
        await until { calls.count == 2 }
        reader.invalidate(NavFixture.invalidated(sequence: 2, target(.manifest, revision: 3)))
        calls.resolve(1, NavFixture.manifestResponse(revision: 2))
        await until { calls.count == 3 }
        calls.drain()
    }

    @Test func aRevisionlessInvalidationDuringAReadEarnsAFollowUp() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.manifest, revision: 2)))
        await until { calls.count == 2 }
        // The wildcard is the one target without a revision; it never names
        // the manifest, so a missed sequence stands in for one here.
        reader.invalidate(NavFixture.invalidated(sequence: 3))
        calls.resolve(1, NavFixture.manifestResponse(revision: 2))
        await until { calls.count == 3 }
        reader.invalidate(NavFixture.invalidated(sequence: 4, target(.manifest, revision: 3)))
        calls.resolve(2, NavFixture.manifestResponse(revision: 3))
        await settle()
        #expect(calls.count == 3)
    }

    @Test func ignoresInvalidationsThatDoNotNameIt() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.pinCatalog, revision: 2)))
        await settle()
        #expect(calls.count == 1)
        #expect(!reader.state.loading)
    }

    @Test func rereadsAfterAMissedInvalidationAndDropsRepeats() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.pinCatalog, revision: 2)))
        reader.invalidate(NavFixture.invalidated(sequence: 3, target(.pinCatalog, revision: 3)))
        await until { calls.count == 2 }
        calls.resolve(1, NavFixture.manifestResponse())
        await until { !reader.state.loading }
        reader.invalidate(NavFixture.invalidated(sequence: 3, target(.manifest, revision: 2)))
        await settle()
        #expect(calls.count == 2)
    }

    @Test func numbersSequencesAfreshWhenTheHubsGenerationChanges() async {
        let reader = await loaded()
        reader.invalidate(NavFixture.invalidated(sequence: 1, target(.pinCatalog, revision: 2)))
        reader.invalidate(NavFixture.invalidated(sequence: 2, target(.pinCatalog, revision: 3)))
        await settle()
        #expect(calls.count == 1)
        reader.invalidate(NavFixture.invalidated(sequence: 1, generation: "restarted", target(.manifest, revision: 1)))
        await until { calls.count == 2 }
        calls.drain()
    }

    @Test func aReadThatNeverAnswersDoesNotStrandItAfterPauseAndResume() async {
        let reader = makeReader()
        reader.start()
        await until { calls.count == 1 }
        reader.pause()
        reader.resume()
        await until { calls.count == 2 }
        calls.resolve(1, NavFixture.manifestResponse(live: 3))
        await until { reader.state.loaded }
        calls.resolve(0, NavFixture.manifestResponse(live: 9))
        await settle()
        #expect(reader.state.manifest?.sections.live.count == 3)
    }

    @Test func aFailedReadIsReadAgainOnResume() async {
        let reader = makeReader()
        reader.start()
        await until { calls.count == 1 }
        calls.reject(0)
        await until { reader.state.failed }
        await settle()
        #expect(calls.count == 1)
        reader.pause()
        reader.resume()
        await until { calls.count == 2 }
        calls.resolve(1, NavFixture.manifestResponse())
        await until { reader.state.loaded && !reader.state.failed }
    }
}
