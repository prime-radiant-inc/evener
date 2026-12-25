import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/state/mutation/records.ts and
// composerMethods.ts, with the payload typed by the generated params instead
// of an untyped record.

/// The wire call one durable mutation makes. Each case carries the generated
/// params it is sent with, `clientMutationId` included, so a resend is the
/// stored value verbatim.
public enum MutationPayload: Codable, Hashable, Sendable {
    case start(TurnStartParams)
    case steer(TurnSteerParams)
    case queue(TurnQueueParams)
    case drain(TurnDrainAsSteerParams)
    case promote(TurnPromoteQueuedAsSteerParams)
    case interrupt(TurnInterruptParams)
    case humanNote(NotesHumanSetParams)
    case clear(ThreadClearParams)

    mutating func retarget(_ target: MutationTarget) {
        func rebound<P: MutationAddress>(_ value: P) -> P {
            var next = value
            next.ref = target.ref
            next.expectedInstanceId = target.expectedInstanceId
            return next
        }
        switch self {
        case .start(var p):
            if !p.threadId.isEmpty { p.threadId = target.threadId }
            self = .start(rebound(p))
        case .steer(var p):
            if !p.threadId.isEmpty { p.threadId = target.threadId }
            self = .steer(rebound(p))
        case .queue(let p): self = .queue(rebound(p))
        case .drain(let p): self = .drain(rebound(p))
        case .promote(let p): self = .promote(rebound(p))
        case .interrupt(var p):
            if !p.threadId.isEmpty { p.threadId = target.threadId }
            self = .interrupt(rebound(p))
        case .humanNote(let p): self = .humanNote(rebound(p))
        case .clear(let p): self = .clear(rebound(p))
        }
    }

    /// The wire method name, from the generated catalog.
    public var methodName: String {
        switch self {
        case .start: WireMethod<TurnStartParams, TurnStartResponse>.turnStart.name
        case .steer: WireMethod<TurnSteerParams, TurnSteerResponse>.turnSteer.name
        case .queue: WireMethod<TurnQueueParams, TurnQueueResponse>.turnQueue.name
        case .drain: WireMethod<TurnDrainAsSteerParams, TurnDrainAsSteerResponse>.turnDrainAsSteer.name
        case .promote:
            WireMethod<TurnPromoteQueuedAsSteerParams, TurnPromoteQueuedAsSteerResponse>.turnPromoteQueuedAsSteer.name
        case .interrupt: WireMethod<TurnInterruptParams, TurnInterruptResponse>.turnInterrupt.name
        case .humanNote: WireMethod<NotesHumanSetParams, NotesHumanSetResponse>.notesHumanSet.name
        case .clear: WireMethod<ThreadClearParams, ThreadClearResponse>.threadClear.name
        }
    }

    /// The id the hub journals this mutation under.
    public var clientMutationId: String {
        get {
            switch self {
            case .start(let params): params.clientMutationId
            case .steer(let params): params.clientMutationId
            case .queue(let params): params.clientMutationId
            case .drain(let params): params.clientMutationId
            case .promote(let params): params.clientMutationId
            case .interrupt(let params): params.clientMutationId
            case .humanNote(let params): params.clientMutationId
            case .clear(let params): params.clientMutationId
            }
        }
        set {
            switch self {
            case .start(var params): params.clientMutationId = newValue; self = .start(params)
            case .steer(var params): params.clientMutationId = newValue; self = .steer(params)
            case .queue(var params): params.clientMutationId = newValue; self = .queue(params)
            case .drain(var params): params.clientMutationId = newValue; self = .drain(params)
            case .promote(var params): params.clientMutationId = newValue; self = .promote(params)
            case .interrupt(var params): params.clientMutationId = newValue; self = .interrupt(params)
            case .humanNote(var params): params.clientMutationId = newValue; self = .humanNote(params)
            case .clear(var params): params.clientMutationId = newValue; self = .clear(params)
            }
        }
    }

    /// Whether this is one of the composer's turn verbs: the family the
    /// daemon's pending projection lists, and so the only family whose absence
    /// from an authoritative projection proves delivery (PENDING_TURN_METHODS).
    public var isPendingTurn: Bool {
        switch self {
        case .start, .steer, .queue, .drain, .promote: true
        case .interrupt, .humanNote, .clear: false
        }
    }

    var isClear: Bool {
        if case .clear = self { return true }
        return false
    }

    var isStop: Bool {
        if case .interrupt = self { return true }
        return false
    }

    /// Whether this carries a message and nothing of the conversation it was
    /// written in. A drain or a promotion points at that conversation's queue.
    var isPlainMessage: Bool {
        switch self {
        case .start, .steer, .queue: true
        case .drain, .promote, .interrupt, .humanNote, .clear: false
        }
    }

    /// Whether a receipt for this mutation may name queue entries the
    /// transition itself consumed. The field means "consumed by this
    /// transition", so any other mutation's copy settles nothing.
    var consumesQueueEntries: Bool {
        switch self {
        case .drain, .promote: true
        case .start, .steer, .queue, .interrupt, .humanNote, .clear: false
        }
    }
}

private protocol MutationAddress {
    var ref: String { get set }
    var expectedInstanceId: String { get set }
}
extension TurnStartParams: MutationAddress {}
extension TurnSteerParams: MutationAddress {}
extension TurnQueueParams: MutationAddress {}
extension TurnDrainAsSteerParams: MutationAddress {}
extension TurnPromoteQueuedAsSteerParams: MutationAddress {}
extension TurnInterruptParams: MutationAddress {}
extension NotesHumanSetParams: MutationAddress {}
extension ThreadClearParams: MutationAddress {}

/// What a composer staged as an attachment, minus its bytes (they ride the
/// payload's input). `marker` pairs it back to its `[image N]` or `[file N]`
/// anchor in `composerText` when a refused message returns to the composer.
public struct MutationAttachmentRef: Codable, Hashable, Sendable {
    public var marker: Int
    public var kind: AttachmentKind
    public var name: String
    public var mediaType: String
    public var size: Int?

    public init(marker: Int, kind: AttachmentKind, name: String, mediaType: String, size: Int? = nil) {
        self.marker = marker
        self.kind = kind
        self.name = name
        self.mediaType = mediaType
        self.size = size
    }
}

/// One submission as the composer made it, before the outbox gives it an id.
public struct MutationIntent: Hashable, Sendable {
    /// This Send was requested while the hub required recovery.
    var resumeForSend = false
    /// Pressed before this connection read the session: see
    /// `MutationRecord.provisional`.
    var provisional = false
    public var targetRef: String
    public var threadId: String?
    /// The instance the target carried when this was made: the same identity
    /// `expectedInstanceId` fences with (instanceId, else the thread id).
    public var instanceId: String?
    public var payload: MutationPayload
    public var attachments: [MutationAttachmentRef]
    /// The input a pending row shows while the message is on its way; nil for
    /// mutations that show nothing (Stop, a note).
    public var displayInput: [InputItem]?
    /// The composer's text as typed, markers intact, for a refused message to
    /// go back into the composer.
    public var composerText: String?
    /// Offsets in the original composer text, before attachment expansion.
    public var composerMentions: [InputMention]?
    public var composerAttachmentAnchors: [ComposerAttachmentAnchor]?

    public init(
        targetRef: String,
        threadId: String? = nil,
        instanceId: String? = nil,
        payload: MutationPayload,
        attachments: [MutationAttachmentRef] = [],
        displayInput: [InputItem]? = nil,
        composerText: String? = nil,
        composerMentions: [InputMention]? = nil,
        composerAttachmentAnchors: [ComposerAttachmentAnchor]? = nil
    ) {
        self.targetRef = targetRef
        self.threadId = threadId
        self.instanceId = instanceId
        self.payload = payload
        self.attachments = attachments
        self.displayInput = displayInput
        self.composerText = composerText
        self.composerMentions = composerMentions
        self.composerAttachmentAnchors = composerAttachmentAnchors
    }
}

/// Where a durable mutation is in its life.
public enum MutationState: String, Codable, Hashable, Sendable {
    /// Waiting to go out, or out with no answer yet.
    case submitting
    /// Went out and nobody can say whether the hub applied it. Never sent
    /// again until an authoritative read settles it, and it holds every later
    /// mutation on its target behind it.
    case blockedUnknown
    /// A Stop cancelled it before it was ever attempted. Only the person's own
    /// "send now" releases it.
    case canceled
    /// Accepted by the hub and not yet visible in an authoritative read.
    case accepted
}

/// Why a mutation left the outbox without being applied.
public enum MutationRecoveryKind: String, Codable, Hashable, Sendable {
    /// The hub refused it.
    case rejected
    /// Its session is gone.
    case orphaned
}

/// One durable mutation: the intent, its identity for life, and how far it
/// got. Which of the outbox, the accepted copies or the recovery rows holds
/// it says what kind of record it is.
public struct MutationRecord: Codable, Hashable, Sendable, Identifiable {
    /// A pending Send that authorizes resuming its session before dispatch.
    public var resumeForSend: Bool?
    /// A Send pressed before an authoritative read on this connection named
    /// the session's identity and status. Its target is the identity the
    /// phone held then (no instance when it held none) and its payload a
    /// turn/start placeholder. It never goes out, and holds every later
    /// message on its target, until a settle read binds both or refuses it
    /// (`MutationOutboxStore.bindProvisional`); nil once bound.
    public var provisional: Bool?
    /// Why a settle read refused a provisional message; nil for any other
    /// record.
    public var settleRefusal: SettleRefusal?
    /// Minted once, when the record is first written, and never changed.
    public let clientMutationId: String
    public var targetRef: String
    public var threadId: String?
    public var instanceId: String?
    public var payload: MutationPayload
    public var attachments: [MutationAttachmentRef]
    public var displayInput: [InputItem]?
    public var composerText: String?
    public var composerMentions: [InputMention]?
    public var composerAttachmentAnchors: [ComposerAttachmentAnchor]?
    /// Gap-free per target, in enqueue order.
    public var intentSequence: Int
    public var createdAt: Date
    public var state: MutationState
    /// Set before the request goes out, so a reload never mistakes a request
    /// that may have reached the hub for one that never left.
    public var attempted: Bool
    /// Attempts in flight or unresolved; `attempted` is whether this is above
    /// zero.
    public var unresolvedAttempts: Int
    /// The target's stop epoch when this was enqueued (or last released).
    public var stopEpochAtEnqueue: Int
    /// The hub queue entries a receipt said this message owns.
    public var queueEntryIds: [String]?
    /// When an accepted copy was accepted; a read that began earlier cannot
    /// retire it by absence.
    public var acceptedAt: Date?
    public var recoveryKind: MutationRecoveryKind?
    /// The hub's own explanation of a refusal, when it gave one.
    public var recoveryReason: String?
    /// For a refused record: the refusal did not settle the wire, so an
    /// earlier attempt of this id may still have been delivered. Only the
    /// session's own journaled rejection is certain (dispatcher.ts's
    /// wireDeliveryUncertain); a resend of the same content must reuse this
    /// id so the hub's journal replays it rather than applying it twice.
    public var deliveryUncertain: Bool

    public var id: String { clientMutationId }

    /// Waits to go out, and no attempt of it is unresolved: the hub does not
    /// have it.
    public var isUnsent: Bool { state == .submitting && !attempted }

    /// Whether the person can drop it from this phone: it has not gone out, a
    /// Stop held it, or its delivery could not be confirmed. One that is out
    /// may still be answered.
    var isDiscardable: Bool { isUnsent || state == .blockedUnknown || state == .canceled }

    /// Is still to be done, or may have been: nothing behind it goes out
    /// before it.
    var holdsItsPlace: Bool { state == .submitting || state == .blockedUnknown }

    public var isQueueOnlySteer: Bool {
        if case .drain(let params) = payload { return params.input.isEmpty }
        return false
    }

    /// A queue-only action has no new message text to preview.
    public var inputPreview: String {
        if isQueueOnlySteer { return String(localized: "Send queued messages now") }
        return (displayInput ?? []).filter { $0.type == InputItemTypeValue.text }.map(\.text).joined(separator: "\n")
    }

    public var canRestoreDraft: Bool {
        guard displayInput != nil, !isQueueOnlySteer else { return false }
        guard case .promote = payload else { return true }
        // A promotion carries only a queue pointer. Its draft text is saved alongside the
        // typed selections only when the complete queue entry can be restored.
        return composerText != nil
    }

    init(intent: MutationIntent, clientMutationId: String, intentSequence: Int, createdAt: Date, state: MutationState, stopEpoch: Int) {
        self.clientMutationId = clientMutationId
        resumeForSend = intent.resumeForSend ? true : nil
        provisional = intent.provisional ? true : nil
        targetRef = intent.targetRef
        threadId = intent.threadId
        instanceId = intent.instanceId
        var payload = intent.payload
        // The hub correlates on the payload's own id; the record's field never
        // reaches it.
        payload.clientMutationId = clientMutationId
        self.payload = payload
        attachments = intent.attachments
        displayInput = intent.displayInput
        composerText = intent.composerText
        composerMentions = intent.composerMentions
        composerAttachmentAnchors = intent.composerAttachmentAnchors
        self.intentSequence = intentSequence
        self.createdAt = createdAt
        self.state = state
        attempted = false
        unresolvedAttempts = 0
        stopEpochAtEnqueue = stopEpoch
        deliveryUncertain = false
    }

    /// The id the hub journals this record under: the payload's, which every
    /// record this outbox mints shares with its own key.
    public var wireId: String {
        let payloadId = payload.clientMutationId
        return payloadId.isEmpty ? clientMutationId : payloadId
    }

    /// Whether this recovery row is a Clear that went out and got no answer,
    /// as opposed to one the hub refused: it left the outbox parked and with
    /// no reason (`MutationOutboxStore.setAsideUnansweredClears`).
    public var isUnansweredClear: Bool {
        payload.isClear && recoveryKind == .rejected && state == .blockedUnknown && recoveryReason == nil
    }

    /// Whether a pending receipt keeps an accepted copy of this record
    /// (retainsAcceptedCopy): input-bearing turn verbs keep one to show until
    /// a read reflects them, a note keeps one so a retry can tell a save is
    /// pending, and a receipt-only control (Stop) keeps none.
    func retainsAcceptedCopy(projectionState: MutationProjectionState) -> Bool {
        guard projectionState == .pending else { return false }
        if displayInput != nil { return true }
        if case .humanNote = payload { return true }
        return false
    }

    /// Whether the person wrote this message after pressing `clear`, for the
    /// conversation that `clear` names. A resend keeps the time of the message
    /// it repeats, and that one may have been delivered before.
    func follows(_ clear: MutationRecord) -> Bool {
        clear.payload.isClear && payload.isPlainMessage && targetRef == clear.targetRef && instanceId == clear.instanceId
            && intentSequence > clear.intentSequence && createdAt >= clear.createdAt
    }

    var isHumanNote: Bool {
        if case .humanNote = payload { return true }
        return false
    }

    /// Addresses the record, wire id unchanged, to `target`.
    mutating func bind(to target: MutationTarget) {
        threadId = target.threadId
        instanceId = target.expectedInstanceId
        payload.retarget(target)
    }
}

/// Why the read that settles a provisional message refused it. The message
/// never left the phone; it waits with the refused messages for the person.
public enum SettleRefusal: Codable, Hashable, Sendable {
    /// The session runs under another instance than the one the phone showed
    /// when the message was written.
    case instanceChanged
    /// The session takes no message now, for the send gate's reason.
    case notAccepted(SendQueueReason)
    /// The session cannot take something the message carries.
    case unsupported(ComposerActions.UnsupportedInput)

    /// The saved form. The gate's vocabulary is free to change, and one row
    /// that no longer reads must not make the whole saved outbox unreadable,
    /// so a refusal this build cannot name reads as not accepted.
    private enum Saved: Codable {
        case instanceChanged
        case notAccepted(SendQueueReason)
        case unsupported(ComposerActions.UnsupportedInput)
    }

    public init(from decoder: any Decoder) throws {
        switch try? decoder.singleValueContainer().decode(Saved.self) {
        case .instanceChanged: self = .instanceChanged
        case .notAccepted(let reason): self = .notAccepted(reason)
        case .unsupported(let input): self = .unsupported(input)
        case nil: self = .notAccepted(.noAction)
        }
    }

    public func encode(to encoder: any Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .instanceChanged: try container.encode(Saved.instanceChanged)
        case .notAccepted(let reason): try container.encode(Saved.notAccepted(reason))
        case .unsupported(let input): try container.encode(Saved.unsupported(input))
        }
    }
}

/// The click-time half of the stop barrier: the target's stop epoch as the
/// person's press observed it. A Stop whose write lands after the press and
/// before the enqueue's own write makes the enqueue commit already
/// cancelled.
public struct MutationStopBarrier: Hashable, Sendable {
    public var stopEpoch: Int

    public init(stopEpoch: Int) {
        self.stopEpoch = stopEpoch
    }
}
