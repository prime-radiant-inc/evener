import EvenerCore
import SwiftUI

/// A call that started an agent or sent one a message: one row that goes to
/// the agent, with the call's glyph in the mark column and, for a message,
/// what was said under its words. Its menu goes to the call's own page, which
/// holds what the row leaves out.
struct AgentLinkRow: View {
    let link: AgentLink
    let symbol: String
    let open: (InlineAgent) -> Void
    let openEvidence: () -> Void

    var body: some View {
        DestinationRow(
            kind: .agent, event: event, name: link.name, symbol: symbol, inFlight: link.isRunning,
            standsAlone: true,
            identifier: DestinationKind.agent.identifier("transcript", link.agent.id),
            go: { open(link.agent) }
        ) {
            if let message = link.message {
                NotificationEvidence(evidence: .report(message), complete: false)
            }
        }
        .contextMenu { fullDetails }
        .accessibilityActions { fullDetails }
    }

    private var fullDetails: some View {
        Button(action: openEvidence) {
            Label { FullDetailsRow.title } icon: { Image(systemName: "info.circle") }
        }
        .accessibilityIdentifier("transcript.menu.details")
    }

    private var event: Text {
        switch (link.kind, named: link.name != nil) {
        case (.started, named: true):
            Text("Started agent", comment: "A transcript row that opens an agent the agent started, before the agent's name.")
        case (.started, named: false):
            Text("Started an agent", comment: "A transcript row that opens an agent the agent started, when the agent has no name.")
        case (.message, named: true):
            Text("Message to", comment: "A transcript row that opens the agent a message went to, before the agent's name.")
        case (.message, named: false) where link.agent.isSession:
            Text("Message to another session", comment: "A transcript row that opens the session a message went to, when the session has no name.")
        case (.message, named: false):
            Text("Message to an agent", comment: "A transcript row that opens the agent a message went to, when the agent has no name.")
        }
    }
}
