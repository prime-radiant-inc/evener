import AppWireTypes
import Foundation

/// The recorded window the phone can show and the identity a hub can
/// revalidate. Pending input, live overlays, capabilities and credentials
/// belong to their own stores and are never restored from this record.
public struct ConversationCheckpoint: Codable, Equatable, Sendable {
    var ref: String
    var threadID: String
    var instanceID: String
    var title: String
    var cwd: String
    var bootGeneration: String
    var epoch: UInt
    var snapshot: SnapshotIdentity?
    var olderCursor: String?
    var turns: [TurnModel]
    var imageSessionID: String? = nil
    var delegateRefs: [String: Set<String>]?
    var observedPages: [ObservedHistoryPage]?
    var omittedOlder = false
}
