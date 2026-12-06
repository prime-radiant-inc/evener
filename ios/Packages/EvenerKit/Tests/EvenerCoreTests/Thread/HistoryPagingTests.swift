import AppWire
import AppWireTypes
import Observation
import Testing
@testable import EvenerCore

/// A hub error carrying `info` and `outcome` the way the hub's error data
/// does.
func hubError(
    _ info: ErrorInfo = ErrorInfo(rawValue: ""),
    outcome: MutationOutcome = MutationOutcome(rawValue: "")
) throws -> WireCallError {
    WireCallError(
        code: -32000,
        message: "",
        data: try JSONValue(encoding: HistoryReadErrorData(evenerErrorInfo: info, mutationOutcome: outcome))
    )
}

/// Translated from appwire-client/typescript/historyPaging.test.ts, with the
/// fake timers replaced by a manual clock.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HistoryPagingTests {
    /// The pages a test serves: the cursor the next page starts from and what
    /// a load does.
    @MainActor
    @Observable
    final class Pages {
        var key: HistoryPageKey = .cursor("page-1")
        var loads = 0
        @ObservationIgnored var load: @MainActor (Pages) async throws -> Void = { _ in }
    }

    let clock = ManualClock()
    let pages = Pages()
    let paging: HistoryPaging

    init() {
        let pages = pages
        paging = HistoryPaging(
            clock: clock,
            pageKey: { pages.key },
            loadPage: {
                pages.loads += 1
                try await pages.load(pages)
            }
        )
    }

    @Test func coalescesRequestsAndSatisfiesDemandOnlyWhenTheCursorAdvances() async throws {
        pages.load = { $0.key = .cursor("page-2") }
        let leave = paging.activate("reader")
        let one = paging.request()
        let two = paging.request()
        #expect(one == two)
        try await one.value
        #expect(pages.loads == 1)
        #expect(paging.state == HistoryPaging.State())
        leave()
    }

    @Test func anUnmovedCursorKeepsDemandAndRetriesPaced() async throws {
        let leave = paging.activate("reader")
        try await paging.request().value
        #expect(pages.loads == 1)
        #expect(paging.state.pending)
        #expect(paging.state.failure == nil)
        // The next attempt waits a second.
        await clock.waitForSleeper()
        clock.advance(by: .milliseconds(999))
        #expect(pages.loads == 1)
        pages.load = { $0.key = .end }
        clock.advance(by: .milliseconds(1))
        await eventually { self.pages.loads == 2 && !self.paging.state.pending }
        leave()
    }

    @Test func theEndOfHistorySatisfiesDemandWithoutAnotherRead() async throws {
        pages.key = .end
        let leave = paging.activate("reader")
        try await paging.request().value
        #expect(pages.loads == 0)
        #expect(!paging.state.pending)
        leave()
    }

    @Test func aPermanentProtocolRejectionHasNoRetry() async throws {
        let error = try hubError(.upgradeRequired)
        pages.load = { _ in throw error }
        let leave = paging.activate("reader")
        await #expect(throws: WireCallError.self) { try await paging.request().value }
        #expect(paging.state.permanent)
        #expect(!paging.state.pending)
        #expect(paging.state.failure?.errorInfo == ErrorInfo.upgradeRequired.rawValue)
        clock.advance(by: .seconds(600))
        #expect(pages.loads == 1)
        // A permanent stop holds until retried by hand.
        try? await paging.request().value
        #expect(pages.loads == 1)
        pages.load = { $0.key = .end }
        try await paging.retryNow().value
        #expect(pages.loads == 2)
        #expect(!paging.state.permanent)
        leave()
    }

    @Test func aDeletedTargetIsPermanentButAHistoryReadFailureRetries() async throws {
        let unresolved = try hubError(.transcriptHistoryFailed)
        pages.load = { _ in throw unresolved }
        let leave = paging.activate("reader")
        await #expect(throws: WireCallError.self) { try await paging.request().value }
        #expect(paging.state.pending)
        #expect(!paging.state.permanent)
        let deleted = try hubError(outcome: .targetDeleted)
        pages.load = { _ in throw deleted }
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { self.paging.state.permanent }
        #expect(!paging.state.pending)
        #expect(pages.loads == 2)
        leave()
    }

    @Test func failuresBackOffDoublingFromOneSecond() async throws {
        pages.load = { _ in throw FakeWireError.scripted }
        let leave = paging.activate("reader")
        _ = try? await paging.request().value
        for (attempt, wait) in [1, 2, 4, 8].enumerated() {
            await clock.waitForSleeper()
            clock.advance(by: .seconds(wait) - .milliseconds(1))
            #expect(pages.loads == attempt + 1)
            clock.advance(by: .milliseconds(1))
            await eventually { self.pages.loads == attempt + 2 }
        }
        #expect(paging.state.failure != nil)
        paging.cancel()
        #expect(!paging.state.pending)
        #expect(paging.state.failure == nil)
        leave()
    }

    @Test func aFailureSettlingWhileInactivePreservesDemandUntilAnActiveReaderReturns() async throws {
        let gate = PagingGate()
        pages.load = { _ in try await gate.wait() }
        let leave = paging.activate("reader")
        let request = paging.request()
        await eventually { self.pages.loads == 1 }
        leave()
        gate.fail(FakeWireError.scripted)
        await #expect(throws: FakeWireError.scripted) { try await request.value }
        clock.advance(by: .seconds(600))
        #expect(pages.loads == 1)
        #expect(paging.state.pending)
        pages.load = { $0.key = .end }
        let returned = paging.activate("reader")
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { self.pages.loads == 2 && !self.paging.state.pending }
        returned()
    }

    @Test func freshDemandStartsAsSoonAsAnInactiveReaderReturns() async throws {
        pages.load = { $0.key = .end }
        try await paging.request().value
        #expect(pages.loads == 0)
        #expect(paging.state.pending)
        let leave = paging.activate("reader")
        await eventually { self.pages.loads == 1 }
        leave()
    }

    @Test func namedActivationIsRefcountedAndEachReleaseIsIdempotent() async throws {
        pages.load = { _ in throw FakeWireError.scripted }
        let first = paging.activate("path-a")
        let second = paging.activate("path-a")
        _ = try? await paging.request("path-a").value
        first()
        first()
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { self.pages.loads == 2 }
        second()
        clock.advance(by: .seconds(31))
        #expect(pages.loads == 2)
        #expect(paging.state.pending)
        paging.cancel("path-a")
    }

    @Test func cancellingOneConsumerLeavesAnotherConsumersDemand() async throws {
        pages.load = { pages in
            if pages.loads == 1 { throw FakeWireError.scripted }
            pages.key = .end
        }
        let leaveA = paging.activate("path-a")
        let leaveB = paging.activate("path-b")
        _ = try? await paging.request("path-a").value
        try await paging.request("path-b").value
        paging.cancel("path-a")
        await clock.waitForSleeper()
        clock.advance(by: .seconds(1))
        await eventually { self.pages.loads == 2 && !self.paging.state.pending }
        #expect(paging.state.failure == nil)
        leaveA()
        leaveB()
    }
}

/// A suspension a test opens or fails by hand.
@MainActor
final class PagingGate {
    private var waiter: CheckedContinuation<Void, any Error>?
    private var outcome: Result<Void, any Error>?

    func wait() async throws {
        if let outcome { return try outcome.get() }
        try await withCheckedThrowingContinuation { waiter = $0 }
    }

    func open() { settle(.success(())) }
    func fail(_ error: any Error) { settle(.failure(error)) }

    private func settle(_ result: Result<Void, any Error>) {
        outcome = result
        waiter?.resume(with: result)
        waiter = nil
    }
}
