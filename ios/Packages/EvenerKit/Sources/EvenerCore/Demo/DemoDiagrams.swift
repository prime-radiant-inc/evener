import Foundation

extension DemoWorld {
    /// harbor: two finished conversations whose replies hold a mermaid
    /// diagram, one that draws and one that mermaid rejects.
    func addDiagramConversations() {
        let diagrams: [(DemoSessionAlias, Int, String, String)] = [
            (.diagram, 210, "Draw how a webhook delivery is retried.", """
             Here is the retry path as one flowchart:

             ```mermaid
             flowchart TD
                 A[Delivery fails] --> B{Retry budget left?}
                 B -- yes --> C[Send again]
                 C --> D[Mark delivered]
                 B -- no --> E[Move to dead letters]
             ```

             A delivery leaves the loop only by succeeding or by running out of budget.
             """),
            (.brokenDiagram, 230, "Draw the signing handshake.", """
             This sketch of the signing handshake has a typo in its arrow:

             ```mermaid
             sequenceDiagram
                 Sender->>Receiver: POST /hooks (signed)
                 Receiver-->Sender 200 OK
                 Sender=>>Receiver: this arrow does not exist
             ```

             The diagram above does not draw, so you see its source.
             """),
        ]
        for (alias, minutesAgo, ask, answer) in diagrams {
            let session = addSession(alias, minutesAgo: minutesAgo)
            addHistory(session, [exchange(ask, [], answer: answer)])
            markSeen(session)
        }
    }
}
