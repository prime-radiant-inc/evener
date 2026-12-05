import AppWireTypes
import Foundation

/// One stay of a conversation in front, marking it seen as the person
/// watches. Port of `useMarkSeenInFront` in
/// `mobile-native/src/board/sessionSeen.ts`.
///
/// A turn end is marked at most once per stay, whichever source sees it
/// first: the conversation's own loaded turn end, or the Board's row for
/// the session, which the hub rereads when a turn ends. Output that moves
/// while the person watches is seen too: the newest motion after the hub's
/// mark is remembered and marked once, when the stay ends, since a mark on
/// every activity read would rebuild the hub's navigation every ten seconds.
@MainActor
public final class SessionSeenVisit {
    public let ref: String
    private weak var board: BoardStore?
    /// Keeps the Board's activity poll running for the stay, since the
    /// motion it marks comes from that poll.
    private let observation: BoardObservation
    /// The turn ends (ms) and row versions marked in this stay.
    private var marked: Set<String> = []
    private var newestMotion: Int64?
    private var left = false

    init(ref: String, board: BoardStore, observation: BoardObservation) {
        self.ref = ref
        self.board = board
        self.observation = observation
    }

    /// The conversation loaded, or reread, and its last turn ended at
    /// `lastTurnEndedAt`.
    public func conversationLoaded(lastTurnEndedAt: Date?) {
        guard !left, let board, let ended = lastTurnEndedAt.map(Self.milliseconds) else { return }
        guard marked.insert(Self.turnKey(ended)).inserted else { return }
        board.markSeen(ref: ref, through: ended)
    }

    /// The stay ended: mark the newest motion seen while it lasted.
    public func leave() {
        guard !left else { return }
        left = true
        if let through = newestMotion { board?.markSeen(ref: ref, through: through) }
        newestMotion = nil
        board?.endVisit(self)
        observation.end()
    }

    /// The Board published: check the session's row and its motion.
    func boardChanged() {
        guard !left, let board else { return }
        let row = board.fleetRow(ref)
        if let row {
            // A row without a readable turn end is keyed by its update, so a
            // new one is noticed; such a row reads as seen, so nothing goes
            // out for it.
            let key = HubTimestamp.milliseconds(row.turnEndedAt).map(Self.turnKey) ?? "updated \(row.updatedAt ?? "")"
            if marked.insert(key).inserted, !board.isSeen(row) { board.markRead(row) }
        }
        // A hub that sends a last motion tracks seen-through marks, so a
        // session opened from outside the loaded rows is marked too; without
        // its row, every motion counts as new.
        let seenMark = HubTimestamp.milliseconds(row?.seenThrough) ?? 0
        if let moved = board.lastMovedAt(ref), moved > (newestMotion ?? seenMark) {
            newestMotion = moved
        }
    }

    private static func turnKey(_ milliseconds: Int64) -> String {
        "turn \(milliseconds)"
    }

    private static func milliseconds(_ date: Date) -> Int64 {
        Int64((date.timeIntervalSince1970 * 1000).rounded())
    }
}
