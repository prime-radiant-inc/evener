import AppWireTypes
import Foundation

// The demo hub's world: projects, sessions and what each session holds. Every
// value here is held by the DemoHub actor and never leaves it except as a
// generated wire type.

/// Wire values the Go side spells as untyped string constants, so
/// AppWireTypes carries them as `String`.
enum DemoValue {
    // Thread status types (appwire/types_protocol.go:371-377).
    static let idle = "idle"
    static let active = "active"
    static let awaiting = "awaiting"
    static let systemError = "systemError"

    // Turn and item statuses (appwire/types_protocol.go:381-384).
    static let inProgress = "inProgress"
    static let completed = "completed"
    static let failed = "failed"
    static let interrupted = "interrupted"

    // Item types (appwire/paging.go:156; internal/apptranscript/apptranscript.go).
    static let userMessage = "userMessage"
    static let agentMessage = "agentMessage"
    static let reasoning = "reasoning"
    static let steering = "steering"
    static let commandExecution = "commandExecution"
    static let systemMessage = "systemMessage"

    /// A steering item the person wrote (agent/events/payloads.go, the
    /// `source` the TS client's isUserAuthoredSteer reads).
    static let userSource = "user"

    /// Navigation row states (cmd/evener-hub/internal/hubcore/tree.go:566-591)
    /// and kind (tree.go:369-420).
    static let rowErrored = "errored"
    static let rowSession = "session"

    /// The local source: refs are "local:<threadId>" (appwire/refs.go:30-35)
    /// and its manifest row is kind "local" (cmd/evener-hub/web_api_tree.go:1079-1111).
    static let localSource = "local"

    /// The `servedFrom` of a read a live daemon answered
    /// (appwire/types_history_serving.go:76-92).
    static let liveDaemon = "live-daemon"

    /// Input item types a client sends and a recorded user message keeps
    /// (appwire/types_turn.go InputItem; cmd/evener-hub/output_images.go:314-342).
    static let textInput = "text"
    static let imageInput = "input_image"
}

/// One project directory on the demo's computer.
struct DemoProject {
    let key: String
    let name: String
    let workingDir: String
    let branch: String
}

/// What a session is doing, as its thread status reports it.
enum DemoSessionStatus: Equatable {
    case idle
    case working
    /// Its last turn ended on a question for the person.
    case awaiting
    case failed
    /// The session ended; it has no daemon and is not live.
    case ended

    var threadStatus: String {
        switch self {
        case .idle: DemoValue.idle
        case .working: DemoValue.active
        case .awaiting: DemoValue.awaiting
        case .failed: DemoValue.systemError
        case .ended: "closed"
        }
    }

    /// hubcore.NormalizeState of the thread status
    /// (cmd/evener-hub/internal/hubcore/tree.go:566-591).
    var rowState: String {
        switch self {
        case .idle: DemoValue.idle
        case .working: DemoValue.active
        case .awaiting: DemoValue.awaiting
        case .failed: DemoValue.rowErrored
        case .ended: "ended"
        }
    }
}

/// A queued message waiting for the running turn to end.
struct DemoQueueEntry {
    let id: String
    let clientMutationId: String
    let text: String
    let input: [InputItem]
}

/// A mutation the session accepted, kept so a resend of the same id is
/// answered with the same result (agent/session_client_mutation_queue.go:1492-1499).
struct DemoStoredMutation {
    let method: String
    let fingerprint: Data
    let result: JSONValue
    let receipt: MutationReceipt
}

/// A shell job a session started.
final class DemoJob {
    var row: JobActivityJob
    var intent: String
    var output: String = ""
    /// Lines still to be written while the job runs, and when the next is due.
    var pendingLines: [String]
    var nextLineDue: Duration
    let lineInterval: Duration
    let finalExitCode: Int

    init(row: JobActivityJob, intent: String, lines: [String], startsAt: Duration, lineInterval: Duration,
         exitCode: Int) {
        self.row = row
        self.intent = intent
        self.pendingLines = lines
        self.nextLineDue = startsAt
        self.lineInterval = lineInterval
        self.finalExitCode = exitCode
    }

    var isRunning: Bool { row.status == JobStatus.running.rawValue }
}

/// One session, top-level or a delegate's.
final class DemoSession {
    let id: String
    var title: String
    let projectKey: String
    let cwd: String
    let branch: String
    var model: DemoModelChoice
    /// The effort the person chose for this session; nil runs the model at
    /// its own default.
    var reasoningEffort: String?
    /// The root's id when this session is a delegate's child.
    let parentID: String?
    var forkedFromID: String?
    var threadKind: String {
        if parentID != nil { return "subagent" }
        return forkedFromID == nil ? "session" : "fork"
    }
    var incarnation: String
    var clearCount = 0
    var instanceID: String { clearCount == 0 ? id : id + "-clear-" + String(clearCount) }
    var manager = false
    var enabledPlugins: [String]?

    var status: DemoSessionStatus
    var createdAt: Int
    var updatedAt: Int
    var turnEndedAt: Int?
    var seenThrough: Int?

    var turns: [Turn] = []
    /// Transcript entries recorded so far; an entry's number is its ordinal + 1.
    var entryCount = 0
    var snapshotLength = 0
    var nextTurnNumber = 1
    var activeTurnID: String?
    var lastMessage = ""
    var latestIntent = ""
    var workMillis = 0

    var queue: [DemoQueueEntry] = []
    var queueRevision: UInt = 0
    var nextQueueNumber = 1

    var pendingQuestion: PendingQuestion?
    var pendingAskCalls: [PendingAskCall] = []
    /// The questions the pending calls posted, in order.
    var postedQuestions: [DemoQuestion] = []
    var askRevision: UInt = 0
    var escalations: [SandboxEscalationRequested] = []
    var failure: ThreadFailure?
    /// A warning about a condition that outlives any turn, which the session
    /// raises to each connection that subscribes to it. It has no item in
    /// the history, so it has no place in a turn.
    var standingWarning: WarningParams?

    /// Overlay items in flight, by key, in the order they appeared.
    var overlay: [OverlayItem] = []
    var playback: DemoPlayback?
    /// Turns this session starts by itself after it goes idle, so a working
    /// session keeps working.
    var cycle: DemoCycle?
    /// What the agent does after the person answers its question.
    var afterAnswer: DemoTurnScript?
    /// What the agent does when the person retries its failed turn.
    var afterRetry: DemoTurnScript?
    /// The person archived the session: it leaves Live and its project's
    /// current and recent tiers for the archived one.
    var archived = false

    var delegates: [DemoDelegate] = []
    var jobs: [DemoJob] = []
    var watches: [SessionWatch] = []
    var tasks: [WireTask]?
    var goal: GoalState?
    var humanNote = ""
    var agentNote = ""
    var urls: [SessionURL] = []
    var contextUsed = 0

    var mutations: [String: DemoStoredMutation] = [:]
    /// Wall times (ms) of recent activity, for the pulse.
    var activity: [Int] = []

    init(id: String, title: String, project: DemoProject, model: DemoModelChoice, parentID: String? = nil,
         status: DemoSessionStatus, createdAt: Int) {
        self.id = id
        self.title = title
        self.projectKey = project.key
        self.cwd = project.workingDir
        self.branch = project.branch
        self.model = model
        self.parentID = parentID
        self.incarnation = DemoIDs.hex(of: "incarnation:\(id)", count: 16)
        self.status = status
        self.createdAt = createdAt
        self.updatedAt = createdAt
    }

    var ref: String { "\(DemoValue.localSource):\(id)" }
    var isTopLevel: Bool { parentID == nil }
    var isLive: Bool { status != .ended }
    var askPending: Bool { pendingQuestion != nil }
    var approvalPending: Bool { !escalations.isEmpty }

    /// appwire's boot generation: a root's counter, or "<n>@<root>" for a
    /// descendant (appwire/boot_generation.go:22,49).
    var bootGeneration: String { parentID.map { "1@\($0)" } ?? "1" }

    var unseen: Bool {
        guard let ended = turnEndedAt else { return false }
        return ended > (seenThrough ?? 0)
    }
}

/// A delegate a session started, and the child session it runs in.
struct DemoDelegate {
    var row: SessionDelegate
    let childID: String
}

/// A model the demo offers, by its wire identity (provider + model).
struct DemoModelChoice: Hashable {
    let provider: String
    let model: String
    let displayName: String
    let effortLevels: [String]
    let defaultEffort: String

    /// The qualified model used for launch configuration and delegate activity.
    var modelRef: String { "\(provider)/\(model)" }
}

/// Self-starting turns a working session cycles through.
struct DemoCycle {
    var scripts: [DemoTurnScript]
    var next = 0
    let idleGap: Duration
}

enum DemoIDs {
    /// A stable hex string derived from `seed`, so ids are the same in every
    /// run and every scenario.
    static func hex(of seed: String, count: Int) -> String {
        var hasher = DemoFNV()
        hasher.add(seed)
        var out = ""
        var value = hasher.value
        while out.count < count {
            out += String(format: "%016llx", value)
            hasher.add(out)
            value = hasher.value
        }
        return String(out.prefix(count))
    }
}

/// FNV-1a, used only to derive stable demo identifiers.
struct DemoFNV {
    private(set) var value: UInt64 = 0xcbf2_9ce4_8422_2325

    mutating func add(_ text: String) {
        for byte in text.utf8 {
            value ^= UInt64(byte)
            value = value &* 0x0000_0100_0000_01b3
        }
    }
}
