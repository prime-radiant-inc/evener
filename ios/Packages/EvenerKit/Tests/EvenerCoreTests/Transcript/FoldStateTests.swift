import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

/// Two stretches of one turn, each a call and the agent's words after it.
private let twoStretches = Kit.turn("turn-1", 5, [
    Kit.item("turn-1", 0) { $0.type = "userMessage"; $0.text = "Read both notes" },
    Kit.item("turn-1", 1) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-1" },
    Kit.item("turn-1", 2) { $0.text = "The first note is read." },
    Kit.item("turn-1", 3) { $0.type = "commandExecution"; $0.toolName = "read_file"; $0.callId = "call-3" },
    Kit.item("turn-1", 4) { $0.text = "Both notes are read." },
])

/// A conversation read over a scripted hub whose app keeps what it saves in
/// `storage`, at Tools. A second call on the same storage and hub is the
/// app after a relaunch.
@MainActor
private func readConversation(
    on storage: InMemoryPersistence, hub saved: SavedHub? = nil
) async throws -> (BoardHarness, HubScope, SessionScope) {
    let wire = try BoardHarness(saved: saved)
    let hub = HubScope(
        hub: wire.session.hub, isDemo: false, session: wire.session, persistence: storage,
        settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
    hub.transcriptDisplay.setLocal(.tools)
    try await wire.connect()
    hub.show(Kit.ref)
    let scope = try #require(hub.conversation)
    let frame = try #require(await wire.next(WireMethod.evenerThreadHistoryRead.name))
    let params = try frame.params(as: ThreadReadParams.self)
    wire.reply(frame, Kit.read([twoStretches], requestGeneration: params.requestGeneration))
    try await settled("the conversation is arranged") {
        scope.presentation.isReady && scope.presentation.blocks.filter(isActionGroup).count == 2
    }
    return (wire, hub, scope)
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
}
