import Foundation

/// What a change in a session is worth telling the person about.
public enum SessionEventKind: String, CaseIterable, Codable, Sendable {
    /// The session newly waits on the person: a question, an approval, an
    /// awaited reply, a blocking warning or a restart.
    case needsYou
    /// The session's turn newly failed.
    case failed
    /// A session that was working rests with a reply the person has not seen,
    /// and needs nothing.
    case stopped
}

/// One event's identity: the hub, the session, and the cause. The same
/// cause always makes the same identity, so it is raised once and can be
/// withdrawn by it.
public struct SessionEventID: Hashable, Sendable {
    public let hub: UUID
    public let ref: String
    /// The cause: the session's state and what marks this instance of it
    /// (the turn it ended, the request it holds).
    public let cause: String

    /// The identity as one string, the hub first: `<hub>/<ref>/<cause>`.
    public var string: String { "\(hub.uuidString.lowercased())/\(ref)/\(cause)" }

    /// The notifications of one session group under this.
    public var thread: String { "\(hub.uuidString.lowercased())/\(ref)" }

    public init(hub: UUID, ref: String, cause: String) {
        self.hub = hub
        self.ref = ref
        self.cause = cause
    }

    /// Reads back `string`. A cause never holds a slash, so the last slash
    /// ends the ref even when the ref holds one.
    public init?(_ string: String) {
        guard let first = string.firstIndex(of: "/"), let last = string.lastIndex(of: "/"), first < last,
              let hub = UUID(uuidString: String(string[..<first]))
        else { return nil }
        self.init(
            hub: hub, ref: String(string[string.index(after: first)..<last]),
            cause: String(string[string.index(after: last)...]))
    }
}

/// Where opening an event leads: the session's conversation on its hub, at
/// the pending decision when the cause is an approval.
public struct SessionEventTarget: Hashable, Sendable {
    public let hub: UUID
    public let ref: String
    public let approval: Bool

    public init(hub: UUID, ref: String, approval: Bool) {
        self.hub = hub
        self.ref = ref
        self.approval = approval
    }

    private enum Key {
        static let hub = "evener.hub"
        static let ref = "evener.ref"
        static let approval = "evener.approval"
    }

    /// The target as a notification's user info, which only holds property
    /// list values.
    public var userInfo: [String: String] {
        [Key.hub: hub.uuidString, Key.ref: ref, Key.approval: approval ? "1" : "0"]
    }

    /// Reads back `userInfo`; nil for a notification that is not Evener's.
    public init?(userInfo: [AnyHashable: Any]) {
        guard let hub = (userInfo[Key.hub] as? String).flatMap(UUID.init(uuidString:)),
              let ref = userInfo[Key.ref] as? String, !ref.isEmpty
        else { return nil }
        self.init(hub: hub, ref: ref, approval: userInfo[Key.approval] as? String == "1")
    }
}

/// A change in a session worth telling the person about, with the facts a
/// notification shows.
public struct SessionEvent: Identifiable, Hashable, Sendable {
    public let identity: SessionEventID
    public let kind: SessionEventKind
    /// The session's state when the event was raised: which kind of
    /// needing-you it is, for the words.
    public let state: BoardState
    public let title: String
    /// What the event is about, as the Board's row has it: the question,
    /// the approval's target, the failure's title, or the opening of the
    /// agent's last message. Nil when the row has none.
    public let detail: String?
    /// The Board's row the event was raised from, for the in-app banner.
    let row: BoardRow?

    public var id: String { identity.string }
    public var ref: String { identity.ref }
    public var target: SessionEventTarget {
        SessionEventTarget(hub: identity.hub, ref: identity.ref, approval: state == .approval)
    }
}

/// What one settled Board changed: the events it raised and the identities
/// of the events whose cause ended.
public struct SessionEventChanges: Sendable {
    public var raised: [SessionEvent] = []
    public var ended: [String] = []
}

/// Turns one hub's successive settled Boards into session events.
///
/// It records, per session, the cause it last accounted for and whether
/// that cause raised an event that has not ended. The record is what makes
/// a cause notify once: after a reconnect, a relaunch or a gap in the
/// background, the next Board is compared with it, so only differences
/// raise events. A hub with no record yet seeds one silently: what was
/// already true when the app first learned the Board notifies nothing.
///
/// A cause ends when the session leaves it: it is answered, approved,
/// retried, resumed, archived, shut down, or, for a stop, read. A session
/// that works again starts a new episode, so its next cause is new even if
/// it looks like the last one; a session that rests without a cause (read,
/// shut down) keeps its last cause, so marking it unread raises nothing
/// again. A session whose host is offline is left as it was: its event
/// stands until the host is back and says otherwise.
struct SessionEventTracker: Equatable {
    struct Cause: Codable, Equatable {
        var kind: SessionEventKind
        var key: String
        /// It raised an event that has not ended.
        var active: Bool
        /// The host the session runs on.
        var host: String
    }

    let hub: UUID
    /// Each session's last cause; nil until the hub's first settled Board.
    private(set) var causes: [String: Cause]?

    init(hub: UUID, persistence: any Persistence) {
        self.hub = hub
        causes = try? persistence.load([String: Cause].self, forKey: Self.key(for: hub))
    }

    static func key(for hub: UUID) -> String { "notifications.\(hub.uuidString.lowercased())" }

    func save(to persistence: any Persistence) {
        guard let causes else { return }
        // A record that cannot be saved still holds for this launch.
        try? persistence.save(causes, forKey: Self.key(for: hub))
    }

    /// The identities of the events that have not ended.
    var active: Set<String> {
        Set((causes ?? [:]).compactMap { ref, cause in
            cause.active ? SessionEventID(hub: hub, ref: ref, cause: cause.key).string : nil
        })
    }

    /// The session still owes the person the reply it asked for, though its
    /// row shows a background turn working.
    func holdsAwaitedReply(_ ref: String) -> Bool {
        causes?[ref].map { $0.key.hasPrefix(Self.stateName(.awaitingAnswer) + "@") } ?? false
    }

    /// Takes in a settled Board. `complete` says Live has no page left to
    /// read, so a session missing from it has left the Board, unless its
    /// host is among `offlineHosts`, whose sessions the hub leaves out.
    /// `readsSettled` says no Board read is out: until then the manifest
    /// may not yet say which hosts are offline.
    mutating func update(
        _ bands: BoardBands, complete: Bool, offlineHosts: Set<String> = [], readsSettled: Bool = true
    ) -> SessionEventChanges {
        let rows = bands.needsYou + bands.working + bands.waiting + bands.idle
        guard let before = causes else {
            causes = Dictionary(rows.compactMap { row in
                Self.cause(of: row).map { (row.ref, Cause(kind: $0.kind, key: $0.key, active: false, host: row.hostId)) }
            }, uniquingKeysWith: { first, _ in first })
            return SessionEventChanges()
        }
        var next = before
        var changes = SessionEventChanges()
        func end(_ ref: String) {
            guard let cause = next[ref], cause.active else { return }
            changes.ended.append(SessionEventID(hub: hub, ref: ref, cause: cause.key).string)
            next[ref]?.active = false
        }
        var present: Set<String> = []
        for row in rows where present.insert(row.ref).inserted {
            // An offline host's sessions say nothing about now: what they
            // last asked for stands until the host is back.
            if row.summary.offline { continue }
            // A background turn can briefly interrupt an unanswered request:
            // the request stands while its row shows the turn working.
            if row.state == .working, row.summary.awaitingAnswer, holdsAwaitedReply(row.ref) { continue }
            if let cause = Self.cause(of: row) {
                if before[row.ref]?.key == cause.key {
                    if !cause.live { end(row.ref) }
                    continue
                }
                end(row.ref)
                // A stop already read is recorded without raising, so
                // marking it unread later raises nothing.
                next[row.ref] = Cause(kind: cause.kind, key: cause.key, active: cause.live, host: row.hostId)
                guard cause.live else { continue }
                changes.raised.append(SessionEvent(
                    identity: SessionEventID(hub: hub, ref: row.ref, cause: cause.key), kind: cause.kind,
                    state: row.state, title: row.title, detail: Self.detail(of: row), row: row))
            } else {
                end(row.ref)
                if row.state == .working || row.state == .waiting { next[row.ref] = nil }
            }
        }
        // Needs you is read whole, so a session that needed the person and
        // is missing has left the Board. Any other may sit on a Live page
        // not read yet. An offline host's sessions are left out, not gone.
        for (ref, cause) in before where readsSettled && !present.contains(ref) && !offlineHosts.contains(cause.host)
            && (complete || cause.kind != .stopped)
        {
            end(ref)
            next[ref] = nil
        }
        causes = next
        return changes
    }

    /// The cause a row stands for, if any. `live` is false for a stop the
    /// person has read: its cause is known, and over.
    private static func cause(of row: BoardRow) -> (kind: SessionEventKind, key: String, live: Bool)? {
        let stamp = row.summary.turnEndedAt ?? ""
        let name = stateName(row.state)
        switch row.state {
        case .failed:
            return (.failed, "\(name)@\(stamp)", true)
        case .approval:
            return (.needsYou, "\(name)@\(stamp)@\(row.summary.approvalTool)@\(row.summary.approvalTarget)"
                .replacingOccurrences(of: "/", with: "|"), true)
        case .awaitingAnswer:
            // A background turn restamps the turn end while the same reply
            // is still awaited, so the stamp would make it look new.
            return (.needsYou, "\(name)@", true)
        case .question, .warning, .restartNeeded:
            return (.needsYou, "\(name)@\(stamp)", true)
        case .idle:
            guard row.summary.turnEndedAt != nil else { return nil }
            return (.stopped, "\(name)@\(stamp)", row.unseen)
        case .working, .waiting, .shutDown:
            return nil
        }
    }

    private static func stateName(_ state: BoardState) -> String {
        switch state {
        case .failed: "failed"
        case .question: "question"
        case .approval: "approval"
        case .awaitingAnswer: "awaitingAnswer"
        case .warning: "warning"
        case .restartNeeded: "restartNeeded"
        case .working: "working"
        case .waiting: "waiting"
        case .idle: "idle"
        case .shutDown: "shutDown"
        }
    }

    private static func detail(of row: BoardRow) -> String? {
        let detail: String? = switch row.state {
        case .question: row.question?.text
        case .approval: row.approval?.target
        case .failed: row.failure?.title
        case .awaitingAnswer, .idle: row.lastMessage
        case .warning, .restartNeeded, .working, .waiting, .shutDown: nil
        }
        return detail?.isEmpty == false ? detail : nil
    }
}
