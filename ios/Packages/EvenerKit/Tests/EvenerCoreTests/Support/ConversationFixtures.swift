import AppWireTypes
import Foundation
@testable import EvenerCore

/// Saved conversation records the cache tests seed, search, and evict.
enum ConversationFixtures {
    static func checkpoint(_ ref: String, turns count: Int = 1, bytes: Int = 1800) -> ConversationCheckpoint {
        let turns = (0..<count).map { number in
            let id = String(number)
            return TurnModel(id: id, status: "completed", items: [
                ItemModel(
                    id: "item-\(id)", turnId: id, type: "agentMessage",
                    text: String(repeating: "a", count: bytes))
            ])
        }
        return ConversationCheckpoint(
            ref: ref, threadID: ref, instanceID: "instance", title: ref, cwd: "/work",
            bootGeneration: "boot", epoch: 1, snapshot: SnapshotIdentity(incarnation: "line", length: count),
            olderCursor: "older", turns: turns)
    }
}
