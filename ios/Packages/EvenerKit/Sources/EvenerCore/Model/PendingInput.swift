import AppWireTypes

/// Something the person sent that the thread has not recorded yet. The
/// mutation stream produces these from its outbox; the transcript shows each
/// as a pending row until the recorded message arrives or the input retires.
public struct PendingInput: Hashable, Sendable, Identifiable {
    public enum Delivery: Hashable, Sendable {
        /// On its way to the hub, or waiting for a connection to go out on.
        case sending
        /// The hub accepted it into the session's queue.
        case queued
        /// It went out and no answer came back, so whether the hub has it is
        /// unknown until the thread is read again.
        case uncertain
    }

    /// The composer verb that carries it.
    public enum Kind: Hashable, Sendable {
        /// A turn/start.
        case send
        /// A turn/queue.
        case queue
        /// A turn/steer into the running turn.
        case steer
        /// A steer that drains the queue first.
        case drain
        /// A queued entry steered in now.
        case promote

        /// Starts or waits for a turn of its own (the reference's send and
        /// queue entries), rather than changing the turn underway.
        public var startsTurn: Bool { self == .send || self == .queue }
    }

    /// The input's client mutation id, which the recorded item will carry.
    public let id: String
    public var text: String
    public var attachmentCount: Int
    public var attachmentItems: [InputItem] = []
    var promotedEntryId: String?
    public var delivery: Delivery
    public var kind: Kind

    public init(id: String, text: String, attachmentCount: Int, delivery: Delivery, kind: Kind = .send) {
        self.id = id
        self.text = text
        self.attachmentCount = attachmentCount
        self.delivery = delivery
        self.kind = kind
    }
}
