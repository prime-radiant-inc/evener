import AppWireTypes

// Ported from appwire-client/typescript/sendQueueAvailability.ts,
// sendQueueGate.ts and submitRouting.ts. Every decision is a value with its
// reason; the views turn those into words.

/// Whether the composer's Send and Queue are available
/// (deriveSendQueueAvailability). Reads the status alone, never the active
/// turn id: the two arrive in separate frames, and the projector closes one
/// turn before it opens the next while the status stays active.
public struct SendQueueAvailability: Hashable, Sendable {
    public var canSend: Bool
    public var canQueue: Bool

    static let neither = SendQueueAvailability(canSend: false, canQueue: false)
    static let queueMode = SendQueueAvailability(canSend: false, canQueue: true)
    static let plainSend = SendQueueAvailability(canSend: true, canQueue: false)

    /// The statuses a live daemon answers under, whose capability set is its
    /// own rather than a hub stub's.
    static let liveSnapshotStatuses: Set<String> = [
        ThreadStatusValue.idle, ThreadStatusValue.awaiting, ThreadStatusValue.warning, ThreadStatusValue.systemError,
    ]

    /// `hasPendingSend` must come from this phone's own outbox and accepted
    /// copies, never the session-wide pending projection.
    public init(statusType: String, capabilities: ThreadCapabilities, hasPendingSend: Bool) {
        if statusType == ThreadStatusValue.restartRequired {
            self = .neither
        } else if statusType == ThreadStatusValue.ended || statusType == ThreadStatusValue.closed {
            // A finished session resumes on the first message, so a send of
            // this phone's may already be waking it.
            self = hasPendingSend ? .queueMode : .neither
        } else if statusType == ThreadStatusValue.active {
            self = capabilities.queue ? .queueMode : .neither
        } else if hasPendingSend {
            // A send of this phone's counts as a running turn before the
            // status says so; a live snapshot's queue bit is the harness's own
            // answer about whether it can queue at all.
            self = Self.liveSnapshotStatuses.contains(statusType) && !capabilities.queue ? .neither : .queueMode
        } else {
            self = .plainSend
        }
    }

    init(canSend: Bool, canQueue: Bool) {
        self.canSend = canSend
        self.canQueue = canQueue
    }
}

/// What the composer's one Send does.
public enum SendQueueAction: Hashable, Sendable {
    case send
    case queue
    /// Resume the session first, then send (the native policy's explicit
    /// resume).
    case resume
    case none
}

/// Why the gate chose its action.
public enum SendQueueReason: Codable, Hashable, Sendable {
    case plainSend
    case shutDownSend
    case resumeFolded
    case recoverySend
    case queue
    case resume
    case restartRequired
    case recoveryFenced
    case pendingSendInFlight
    case sendUnavailable
    case queueUnavailable
    case offlineNoQueue
    case noAction
    /// The session has not been read on this connection: Send records the
    /// message, and the mutation runtime's read decides it by this gate.
    /// The native composer's own reason; the gate never returns it.
    case awaitingRead
}

public struct SendQueueDecision: Hashable, Sendable {
    public var action: SendQueueAction
    public var reason: SendQueueReason

    public init(_ action: SendQueueAction, _ reason: SendQueueReason) {
        self.action = action
        self.reason = reason
    }
}

/// The recovery face a client computed from its own fence signals.
public enum SendQueueRecovery: Hashable, Sendable {
    case none
    /// The hub admits a turn/start that folds the resume in.
    case foldedResume
    /// Send drives this client's own resume.
    case sendResumes
    /// The session must be resumed explicitly before it takes a message.
    case explicitResume
    /// The client's fence refuses both actions.
    case blocked
}

/// The honest client behavior differences.
public struct SendQueuePolicy: Hashable, Sendable {
    /// Whether a plain send needs the hub's send capability.
    public var sendRequiresCapability: Bool
    /// What a shut-down session's first message is.
    public var shutDownAction: SendQueueAction
    /// Whether a Send behind this client's own resume-and-send queues, as an
    /// explicit resume's does, rather than being a second turn/start the
    /// daemon refuses while the first turn runs.
    public var queuesBehindOwnResume: Bool

    public static let browser = SendQueuePolicy(
        sendRequiresCapability: false, shutDownAction: .send, queuesBehindOwnResume: false)
    public static let native = SendQueuePolicy(
        sendRequiresCapability: true, shutDownAction: .resume, queuesBehindOwnResume: true)
}

/// The statuses of a session whose runtime is gone; a first message resumes
/// it.
let shutDownStatuses: Set<String> = [ThreadStatusValue.ended, ThreadStatusValue.closed, ThreadStatusValue.notLoaded]

/// The one Send/Queue decision (sendQueueGate). The first matching rule
/// wins, and the order is the contract: restart, the recovery face, then
/// connectivity, then the table.
public func sendQueueGate(
    statusType: String,
    capabilities: ThreadCapabilities,
    hasPendingSend: Bool,
    connected: Bool,
    recovery: SendQueueRecovery,
    policy: SendQueuePolicy
) -> SendQueueDecision {
    if statusType == ThreadStatusValue.restartRequired { return SendQueueDecision(.none, .restartRequired) }
    switch recovery {
    case .blocked:
        return SendQueueDecision(.none, .recoveryFenced)
    case .sendResumes:
        guard hasPendingSend, policy.queuesBehindOwnResume else { return SendQueueDecision(.send, .recoverySend) }
        let availability = SendQueueAvailability(statusType: statusType, capabilities: capabilities, hasPendingSend: true)
        return availability.canQueue ? SendQueueDecision(.queue, .queue) : SendQueueDecision(.none, .queueUnavailable)
    case .foldedResume:
        return hasPendingSend ? SendQueueDecision(.none, .pendingSendInFlight) : SendQueueDecision(.send, .resumeFolded)
    case .explicitResume:
        if !hasPendingSend { return SendQueueDecision(.resume, .resume) }
        let availability = SendQueueAvailability(statusType: statusType, capabilities: capabilities, hasPendingSend: true)
        return availability.canQueue ? SendQueueDecision(.queue, .queue) : SendQueueDecision(.none, .queueUnavailable)
    case .none:
        break
    }
    if !connected {
        // Offline, the message waits on the phone; by the time it goes out a
        // turn may be running, so the table is asked as if a send of this
        // phone's were already pending.
        if shutDownStatuses.contains(statusType), !hasPendingSend {
            return capabilities.send ? SendQueueDecision(.resume, .resume) : SendQueueDecision(.none, .sendUnavailable)
        }
        let availability = SendQueueAvailability(statusType: statusType, capabilities: capabilities, hasPendingSend: true)
        return availability.canQueue ? SendQueueDecision(.queue, .queue) : SendQueueDecision(.none, .offlineNoQueue)
    }
    let availability = SendQueueAvailability(statusType: statusType, capabilities: capabilities, hasPendingSend: hasPendingSend)
    if availability.canQueue { return SendQueueDecision(.queue, .queue) }
    if shutDownStatuses.contains(statusType), capabilities.send {
        return policy.shutDownAction == .resume ? SendQueueDecision(.resume, .resume) : SendQueueDecision(.send, .shutDownSend)
    }
    if availability.canSend {
        return !policy.sendRequiresCapability || capabilities.send
            ? SendQueueDecision(.send, .plainSend) : SendQueueDecision(.none, .sendUnavailable)
    }
    return SendQueueDecision(.none, .noAction)
}

// MARK: Session controls

/// Why a session control is unavailable: the harness cannot do it at all, or
/// the status rules it out now.
public enum SessionControlReason: Hashable, Sendable {
    case noActiveTurn
    case turnRunning
    case steerUnavailable
    case stopUnavailable
    case queueUnavailable
    case sendUnavailable
    case queueEmpty
}

/// What the session may be asked to do now (sessionControls). Capabilities
/// are harness support alone; the status applies here, once.
public struct SessionControls: Hashable, Sendable {
    public var stop: Bool
    public var steer: Bool
    /// The composer's drain: what is typed, appended to the queue, steered in.
    public var drain: Bool
    /// Draining the queue with nothing typed.
    public var drainQueue: Bool
    public var queue: Bool
    public var send: Bool
    /// For each control that is false, why.
    public var reasons: [Control: SessionControlReason]

    public enum Control: Hashable, Sendable {
        case stop, steer, drain, drainQueue, queue, send
    }

    public init(statusType: String, capabilities: ThreadCapabilities, queueDepth: Int) {
        let active = statusType == ThreadStatusValue.active
        let parked = Self.isQueueParked(statusType: statusType, queueDepth: queueDepth)
        let canDrain = capabilities.steer && (active || parked)
        stop = active && capabilities.interrupt
        steer = active && capabilities.steer
        drain = canDrain
        drainQueue = canDrain && queueDepth > 0
        queue = active && capabilities.queue
        send = !active && capabilities.send
        reasons = [:]
        if !stop { reasons[.stop] = capabilities.interrupt ? .noActiveTurn : .stopUnavailable }
        if !steer { reasons[.steer] = capabilities.steer ? .noActiveTurn : .steerUnavailable }
        if !drain { reasons[.drain] = capabilities.steer && !active && !parked ? .noActiveTurn : .steerUnavailable }
        if !drainQueue { reasons[.drainQueue] = reasons[.drain] ?? .queueEmpty }
        if !queue { reasons[.queue] = capabilities.queue ? .noActiveTurn : .queueUnavailable }
        if !send { reasons[.send] = capabilities.send ? .turnRunning : .sendUnavailable }
    }

    /// A session resting between turns: idle, or resting on a failed turn.
    public static func isResting(statusType: String) -> Bool {
        statusType == ThreadStatusValue.idle || statusType == ThreadStatusValue.systemError
    }

    /// The session rests with messages still queued: a Stop parked them, or the
    /// session cannot record its transcript and runs them by itself once it
    /// can. Nothing here tells the two apart.
    public static func isQueueParked(statusType: String, queueDepth: Int) -> Bool {
        isResting(statusType: statusType) && queueDepth > 0
    }
}

/// Where Steer goes: a non-empty queue or any attachment always drains;
/// otherwise text or a skill steers; otherwise nothing.
public enum SteerRoute: Hashable, Sendable {
    case steer
    case drain
    case none

    public init(hasText: Bool, hasAttachments: Bool, hasSkills: Bool, queueDepth: Int) {
        if queueDepth > 0 || hasAttachments {
            self = .drain
        } else if hasText || hasSkills {
            self = .steer
        } else {
            self = .none
        }
    }
}

// MARK: The composer's actions

/// What the composer offers now, as values: the primary button, Send/Queue,
/// Steer and Stop, each with why it is unavailable.
public struct ComposerActions: Hashable, Sendable {
    public enum Primary: Hashable, Sendable {
        /// Send, queue, or resume-and-send, per `sendDecision`.
        case send
        /// Stop the running turn: nothing is typed and the turn can be stopped.
        case stop
    }

    public enum Availability<Reason: Hashable & Sendable>: Hashable, Sendable {
        case available
        case unavailable(Reason)

        public var isAvailable: Bool { self == .available }
    }

    public enum UnsupportedInput: Codable, Hashable, Sendable {
        case file, skill, command
        /// Staged attachments of any kind on an installed harness, which
        /// takes text only.
        case attachments
    }

    /// Why Steer is unavailable.
    public enum SteerBlock: Hashable, Sendable {
        case nothingToSteer
        case unsupported(UnsupportedInput)
        case control(SessionControlReason)
    }

    /// Why the Send button is unavailable.
    public enum SendBlock: Hashable, Sendable {
        case nothingToSend
        case unsupported(UnsupportedInput)
        case gate(SendQueueReason)
    }

    public var primary: Primary
    public var sendDecision: SendQueueDecision
    public var send: Availability<SendBlock>
    public var steerRoute: SteerRoute
    public var steer: Availability<SteerBlock>
    public var stop: Availability<SessionControlReason>

    public init(
        statusType: String,
        capabilities: ThreadCapabilities,
        queueDepth: Int,
        hasPendingSend: Bool,
        connected: Bool,
        recovery: SendQueueRecovery,
        policy: SendQueuePolicy,
        hasText: Bool,
        hasAttachments: Bool,
        hasSkills: Bool
    ) {
        let controls = SessionControls(statusType: statusType, capabilities: capabilities, queueDepth: queueDepth)
        sendDecision = sendQueueGate(
            statusType: statusType,
            capabilities: capabilities,
            hasPendingSend: hasPendingSend,
            connected: connected,
            recovery: recovery,
            policy: policy
        )
        let hasContent = hasText || hasAttachments || hasSkills
        if !hasContent {
            send = .unavailable(.nothingToSend)
        } else if sendDecision.action == .none {
            send = .unavailable(.gate(sendDecision.reason))
        } else {
            send = .available
        }
        steerRoute = SteerRoute(hasText: hasText, hasAttachments: hasAttachments, hasSkills: hasSkills, queueDepth: queueDepth)
        switch steerRoute {
        case .steer:
            steer = controls.steer ? .available : .unavailable(.control(controls.reasons[.steer] ?? .steerUnavailable))
        case .drain:
            steer = controls.drain ? .available : .unavailable(.control(controls.reasons[.drain] ?? .steerUnavailable))
        case .none:
            steer = .unavailable(.nothingToSteer)
        }
        stop = controls.stop ? .available : .unavailable(controls.reasons[.stop] ?? .stopUnavailable)
        primary = !hasContent && controls.stop ? .stop : .send
    }
}

// MARK: The native composer's decision

// The composer decides a Send from the thread it holds; the mutation runtime
// decides a message pressed before that thread was read from its own settle
// read. Both ask these, so the two can never disagree.

extension ThreadModel {
    /// The native recovery face of this thread, as the send gate takes it.
    var sendRecovery: SendQueueRecovery {
        guard resumeRequired else { return .none }
        // A saved foreign harness waits for the person's own Resume; Send
        // never resumes it (the phone's needsHarnessReconnect fence).
        if needsHarnessReconnect { return .blocked }
        return retainedByParent ? .blocked : .sendResumes
    }

    /// The native composer's Send decision on this thread.
    func sendDecision(hasPendingSend: Bool, connected: Bool) -> SendQueueDecision {
        sendQueueGate(
            statusType: status.type,
            capabilities: capabilities,
            hasPendingSend: hasPendingSend,
            connected: connected,
            recovery: sendRecovery,
            policy: .native
        )
    }

    /// What of a message's attachments and catalog selections this thread
    /// cannot take, if anything.
    func unsupportedInput(
        attachments: [AttachmentKind], selections: [CatalogSelection]
    ) -> ComposerActions.UnsupportedInput? {
        // An installed harness takes text only, whatever its descriptor
        // offers: the rule keys on the harness identity (the phone's
        // acceptsAttachments), never a capability flag.
        if hasForeignHarness, !attachments.isEmpty { return .attachments }
        if !capabilities.fileInput && attachments.contains(.file) { return .file }
        guard let selection = selections.first(where: { !$0.supported(by: capabilities) }) else { return nil }
        switch selection {
        case .skill: return .skill
        case .command: return .command
        }
    }
}

extension ComposerVerb {
    /// The verb a Send decision submits on a session with that recovery face;
    /// nil when the decision offers none.
    init?(_ decision: SendQueueDecision, recovery: SendQueueRecovery) {
        switch decision.action {
        case .send: self = recovery == .sendResumes ? .resumeAndSend : .send
        case .queue: self = recovery == .sendResumes ? .resumeAndQueue : .queue
        case .resume: self = .send
        case .none: return nil
        }
    }
}
