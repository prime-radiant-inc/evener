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
    /// The Board row's facts as they stood before the read this record holds
    /// was sent. Nil when the record came from a live view, whose row may be
    /// ahead of the frames it folded.
    var boardMark: ConversationMark? = nil

    /// The session behind the ref when the copy was saved.
    var sessionID: String { imageSessionID ?? threadID }

    /// Goes by the Board's title while the session's own is only a stand-in.
    mutating func takeTitle(from row: BoardRow?) {
        title = SessionTitle.best(title, row?.title(of: sessionID))
    }
}

/// What a Board row says about how far its session has moved: the hub
/// advances `updatedAt` whenever the session's metadata is written (each
/// completed tool round, each turn's end, an accepted input, a rename), and
/// the state and attention flags change when it starts or stops needing the
/// person. A record whose mark equals the row's holds the conversation as of
/// that row.
struct ConversationMark: Codable, Hashable, Sendable {
    var updatedAt: String?
    var turnEndedAt: String?
    var state: String
    var askPending: Bool
    var awaitingAnswer: Bool
    var approvalPending: Bool

    init(_ row: NavigationSessionSummary) {
        updatedAt = row.updatedAt
        turnEndedAt = row.turnEndedAt
        state = row.state
        askPending = row.askPending
        awaitingAnswer = row.awaitingAnswer
        approvalPending = row.approvalPending
    }
}
