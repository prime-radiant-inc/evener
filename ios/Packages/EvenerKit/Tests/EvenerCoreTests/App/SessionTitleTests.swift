import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct SessionTitleTests {
    private nonisolated static let standIn = "session a1B2c3"

    @Test func aStandInGivesWayToATitleOfAnyOtherSource() {
        #expect(SessionTitle.best("given", "board") == "given")
        #expect(SessionTitle.best(nil, "", "board") == "board")
        #expect(SessionTitle.best(Self.standIn, "board") == "board")
        #expect(SessionTitle.best(Self.standIn, nil, "", "saved") == "saved")
        #expect(SessionTitle.best("", Self.standIn) == Self.standIn)
        #expect(SessionTitle.best(nil, "").isEmpty)
    }

    /// The thread is read before the session has a name, and the Board learns
    /// the title: the conversation goes by the Board's, until it is named.
    @Test(arguments: [("board title", "board title"), (Self.standIn, Self.standIn)])
    func aThreadReadBeforeItsSessionHadANameGoesByTheBoardsTitle(boardTitle: String, shown: String) async throws {
        let ref = "local:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.name = Self.standIn
        let wire = try BoardHarness(results: [
            WireMethod.evenerThreadHistoryRead.name: String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        await hub.start()
        try await wire.takeConnection()
        await wire.answerBoot(live: [NavFixture.session(ref) { $0.live = true; $0.title = boardTitle }])
        let handle = hub.open(ref)
        defer { handle.release(); hub.shutDown() }
        let scope = handle.scope
        try await settled("the thread and the Board's row are both read") {
            scope.thread.model != nil && scope.boardRow != nil
        }
        #expect(scope.title == shown)

        wire.notify(.evenerThreadNameChanged, ThreadNameChangedParams(threadId: history.thread.id, ref: ref, name: "given"))
        try await settled("the session goes by its own name once it has one") { scope.title == "given" }
        await wire.close()
    }
}
