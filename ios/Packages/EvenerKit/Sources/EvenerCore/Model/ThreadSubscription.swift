import AppWireTypes

// The contract of appwire-client/typescript/threadSubscription.ts. The thread
// stream implements it; the conversation's thread store and the session
// activity store hold leases through it.

/// One connection's shared thread subscriptions. Every owner that needs a
/// session's live notifications (a conversation's transcript, its activity
/// panels, a Needs-you card) takes a lease here instead of subscribing or
/// unsubscribing on the wire itself, so one owner leaving never cuts off
/// another.
///
/// The wire subscription is reference-counted by ref:
/// - The first holder's first `ensure()` or `read(_:)` sends the subscribing
///   read (`subscribe: true`, `replaceSubscription: false`); concurrent first
///   reads share that one request.
/// - When the last holder releases, `thread/unsubscribe` goes out once any
///   subscribing read still in flight has landed.
/// - A reconnect drops every wire subscription and all metadata; holders keep
///   their leases, and the next `ensure()` or `read(_:)` subscribes again.
/// - `replaceSubscription: true` is never sent: it would wipe other owners'
///   subscriptions.
@MainActor
public protocol ThreadSubscriptions: AnyObject {
    /// Takes a lease on `ref`'s subscription. Taking one sends nothing; the
    /// lease's first `ensure()` or `read(_:)` does.
    func acquire(_ ref: String) -> any ThreadSubscriptionLease
}

/// One holder's share of a session's subscription. Release it exactly once,
/// when the holder no longer needs the session's notifications.
@MainActor
public protocol ThreadSubscriptionLease: AnyObject {
    /// Makes sure the wire subscription exists, subscribing with a read that
    /// skips turns when it does not. Joins a subscribe already in flight.
    /// Throws when the lease is released, the connection is not ready, or the
    /// subscribing read fails.
    func ensure() async throws

    /// Reads the session, subscribing on the way when the subscription does
    /// not exist yet. The read goes out as `evener/thread/history/read`, and
    /// as plain `thread/read` on a hub at the protocol floor, which answers
    /// the history method with method-not-found. A plain answer comes back
    /// in the same shape with no serving facts, so `servedFrom` is empty and
    /// `authoritative` keeps its legacy meaning.
    ///
    /// The lease sets `ref`, `subscribe` and `replaceSubscription`; whatever
    /// `params` holds there is ignored. The answer also refreshes `metadata`,
    /// except where a notification that arrived after the read began is
    /// newer. `metadata` is refreshed in the hub's order against the
    /// session's notifications; the caller resumes later, so it reads
    /// `metadata` then for the current facts instead of taking them from the
    /// answer.
    func read(_ params: ThreadReadParams) async throws -> ThreadHistoryReadResponse

    /// The newest facts every holder shares about the session, or nil when
    /// released, not connected, or not yet read since the last reconnect.
    var metadata: ThreadSubscriptionMetadata? { get }

    /// Gives up this holder's share. Safe to call more than once; later calls
    /// do nothing.
    func release()
}

/// What the shared subscription knows about a session. Status frames,
/// escalation frames and resyncs update it as they arrive, and a read never
/// reverts a fact a frame delivered after that read began.
public struct ThreadSubscriptionMetadata: Hashable, Sendable {
    public var threadId: String
    /// The wire Thread.sessionId, falling back to the thread id.
    public var sessionId: String
    public var status: ThreadStatus
    /// A pending question; actionable even while the status rests.
    public var askPending: Bool
    /// A delivered reply waiting for the person's answer, independent of an ask_user question.
    public var awaitingAnswer: Bool
    /// Whether a sandbox approval is pending. Nil until the subscription has
    /// seen any approval for this session.
    public var approvalPending: Bool?
    /// The pending approvals' escalation ids, sorted, so several approvals
    /// clear one at a time.
    public var pendingEscalationIds: [String]

    public init(
        threadId: String,
        sessionId: String,
        status: ThreadStatus,
        askPending: Bool,
        awaitingAnswer: Bool = false,
        approvalPending: Bool? = nil,
        pendingEscalationIds: [String] = []
    ) {
        self.threadId = threadId
        self.sessionId = sessionId
        self.status = status
        self.askPending = askPending
        self.awaitingAnswer = awaitingAnswer
        self.approvalPending = approvalPending
        self.pendingEscalationIds = pendingEscalationIds
    }
}

/// Status frames may carry either attention flag, both, or neither. Only an
/// explicit value supersedes the last one received for the same thread.
struct ThreadSubscriptionStatus {
    let revision: Int
    let threadId: String
    let status: ThreadStatus
    let askPending: Bool?
    let awaitingAnswer: Bool?

    init(_ frame: ThreadStatusChangedParams, revision: Int, following previous: Self?) {
        let prior = previous?.threadId == frame.threadId ? previous : nil
        self.revision = revision
        threadId = frame.threadId
        status = frame.status
        askPending = frame.askPending ?? prior?.askPending
        awaitingAnswer = frame.awaitingAnswer ?? prior?.awaitingAnswer
    }

    func apply(to metadata: inout ThreadSubscriptionMetadata, includingStatus: Bool = true) {
        if includingStatus { metadata.status = status }
        if let askPending { metadata.askPending = askPending }
        if let awaitingAnswer { metadata.awaitingAnswer = awaitingAnswer }
    }
}
