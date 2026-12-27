import AppWireTypes
import EvenerCore
import Foundation
import Testing
@testable import EvenerUI

@MainActor
struct PersonBubbleTests {
    @Test func voiceOverCreditsTheAgentThatAssignedTheOpeningTask() {
        let sender = SessionActor(kind: "agent", agentRef: "local:assigner", agentSessionId: "assigner")
        var item = ItemModel(id: "opening", turnId: "turn", type: "userMessage", text: "Check <literal> & **formatting**")
        item.actor = sender
        let rows = TranscriptRows.timeline(turns: [TurnModel(id: item.turnId, status: "completed", items: [item])])
        guard case .user(let message) = rows.first?.content else {
            Issue.record("Expected a user message for the opening task")
            return
        }

        let label = String(localized: PersonBubble(message: message).voiceOverLabel)
        #expect(label.contains(sender.agentRef))
        #expect(label.contains(item.text))
    }
}
