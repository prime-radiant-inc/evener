import AppWireTypes

// The wire values the mutation code compares against and sends. Each takes
// its value from AppWireTypes where Go declares a constant. The rest are
// spelled here because Go only ever writes them inline; each cites the Go
// source it mirrors.

/// `ThreadStatus.type` values.
enum ThreadStatusValue {
    static let idle = ThreadStatusType.idle
    static let active = ThreadStatusType.active
    static let awaiting = ThreadStatusType.awaiting
    static let warning = ThreadStatusType.warning
    static let closed = ThreadStatusType.closed
    static let notLoaded = ThreadStatusType.notLoaded
    static let systemError = ThreadStatusType.systemError
    static let restartRequired = ThreadStatusType.restartRequired
    /// Never sent as a thread status; the reference treats it as terminal
    /// alongside `closed` (sendQueueAvailability.ts, submitRouting.ts
    /// SHUT_DOWN_STATUSES), and the hub's navigation state uses it inline
    /// (cmd/evener-hub/internal/hubcore/tree.go:582-583).
    static let ended = "ended"
}

/// `ThreadItem.type` values. Go writes these inline:
/// appwire/history_content.go:182-191, appwire/paging.go:156.
enum ThreadItemTypeValue {
    static let userMessage = "userMessage"
    static let steering = "steering"
    static let commandExecution = "commandExecution"
}

/// `InputItem.type` values and the attachment metadata key. Go writes these
/// inline: appwire/input.go:95-118 (types) and :157 (the key).
enum InputItemTypeValue {
    static let text = "text"
    static let image = "image"
    static let file = "file"
    static let skill = "skill"
    static let command = "command"
    static let markerMetadataKey = "marker"
}

/// JSON-RPC error codes.
enum JSONRPCCode {
    static let invalidRequest = JSONRPCErrorCode.invalidRequest
    static let methodNotFound = JSONRPCErrorCode.methodNotFound
    static let invalidParams = JSONRPCErrorCode.invalidParams
    static let unavailable = JSONRPCErrorCode.unavailable
}

/// The ask_user tool's name, its item's settled status, and the source of a
/// person's own steer.
enum AskUserValue {
    static let toolName = AgentToolName.askUser
    static let completedStatus = TurnStatus.completed
    /// `ThreadItem.source` on a person's own steer.
    static let userSource = SteeringSource.user
}
