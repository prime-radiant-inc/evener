import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// The row a launch or a message is drawn as: while its call is in flight
/// the working mark stands in its glyph's place.
@MainActor
struct AgentLinkRowTests {
    @Test func onlyACallInFlightShowsTheWorkingMark() throws {
        let running = try link(status: "inProgress")
        let finished = try link(status: "completed")
        try #require(running.isRunning && !finished.isRunning)
        // A finished call shows its glyph, and draws the same every time. The
        // two rows say the same, so only the mark column can differ.
        #expect(try pixels(finished) == pixels(finished))
        #expect(try pixels(finished) != pixels(finished, symbol: "terminal"))
        #expect(try pixels(running) != pixels(finished))
    }

    private func link(status: String) throws -> AgentLink {
        var item = ItemModel(id: "send", turnId: "turn", type: "commandExecution", text: "")
        item.toolName = "delegate_send"
        item.callId = "call_send"
        item.status = status
        item.argumentsJSON = #"{"content":"Is drain ordering safe now?","to":"dlg_02wMz5TxvSettleRace001"}"#
        let row = try #require(TranscriptRows.timeline(turns: [
            TurnModel(id: "turn", status: status, items: [item]),
        ]).first)
        guard case .activity(let activity) = row.content else { throw CocoaError(.coderInvalidValue) }
        let agent = InlineAgent(target: .transcript("local:child"), name: "settle-race")
        return try #require(AgentLink(activity, agents: [agent]))
    }

    private func pixels(_ link: AgentLink, symbol: String = "paperplane") throws -> Data {
        let row = AgentLinkRow(link: link, symbol: symbol, open: { _ in }, openEvidence: {})
            .frame(width: 320)
            .background(Color.white)
        let image = try #require(ImageRenderer(content: row).uiImage?.cgImage)
        return try #require(image.dataProvider?.data as Data?)
    }
}
