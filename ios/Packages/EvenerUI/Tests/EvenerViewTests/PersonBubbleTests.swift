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
    @Test func openingTaskCreditsTheAssigningAgentOnScreenAndInVoiceOver() throws {
        let sender = SessionActor(kind: "agent", agentRef: "local:assigner", agentSessionId: "assigner")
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

        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        func picture(_ actor: SessionActor?) throws -> UIImage {
            var copy = message
            copy.actor = actor
            return try drawnPicture(of: PersonBubble(message: copy).frame(width: 360).environment(app))
        }

        let assigned = try picture(message.actor)
        var remote = sender
        remote.agentRef = "remote:assigner"
        #expect(try assigned.pngData() != picture(remote).pngData())

        let human = try picture(SessionActor(kind: "human"))
        #expect(assigned.size.height > human.size.height)
        #expect(try human.pngData() == picture(nil).pngData())
    }
}
