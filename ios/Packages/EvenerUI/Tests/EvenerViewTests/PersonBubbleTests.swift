import AppWireTypes
import EvenerCore
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerUI

@MainActor
struct PersonBubbleTests {
    private let app = AppModel(dependencies: AppDependencies(
        credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
        persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
        client: ClientInfo(name: "evener-ios-tests", version: "1")))
    private let sender = SessionActor(kind: "agent", agentRef: "local:assigner", agentSessionId: "assigner")

    @Test func openingTaskCreditsTheAssigningAgentOnScreenAndInVoiceOver() throws {
        var item = ItemModel(id: "opening", turnId: "turn", type: "userMessage", text: "Check <literal> & **formatting**")
        item.actor = sender
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: item.turnId, status: "completed", items: [item])])
        guard case .user(let message) = rows.first?.content else {
            Issue.record("Expected a user message for the opening task")
            return
        }

        let label = String(localized: PersonBubble(message: message).voiceOverLabel)
        #expect(label.ranges(of: sender.agentRef).count == 1)
        #expect(label.contains(item.text))

        try expectVisibleAssignment { actor in
            var copy = message
            copy.actor = actor
            return try drawnPicture(of: PersonBubble(message: copy).frame(width: 360).environment(app))
        }
    }

    @Test func pendingOpeningTaskCreditsTheAssigningAgentBeforeHistoryArrives() throws {
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }

        let task = "Check <literal> & **formatting**"
        try expectVisibleAssignment { actor in
            let start = PendingMutation(
                actor: actor ?? SessionActor(), clientMutationId: "m1", method: "turn/start",
                input: [InputItem(type: "text", text: task)], executionState: "accepted", turnId: "turn_m1")
            let rows = PendingRows(queue: nil, statusType: "active", pending: [], projected: [start])
                .inTranscript(dockShowsWaiting: true)
            let row = try #require(rows.shown.first)
            #expect(row.actor == actor)
            #expect(row.text == task)
            #expect(row.state == .sending)
            let bubble = PendingBubble(pending: row, model: session.scope.thread.model, composer: session.scope.composer)
            return try drawnPicture(of: bubble.frame(width: 360).environment(app))
        }
    }

    private func expectVisibleAssignment(_ picture: (SessionActor?) throws -> UIImage) throws {
        let assigned = try picture(sender)
        var remote = sender
        remote.agentRef = "remote:assigner"
        #expect(try assigned.pngData() != picture(remote).pngData())

        let human = try picture(SessionActor(kind: "human"))
        #expect(assigned.size.height > human.size.height)
        #expect(try human.pngData() == picture(nil).pngData())
    }
}
