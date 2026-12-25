import AppWireTypes
import Foundation

// Ported from appwire-client/typescript/model.ts (ThreadModel, HistoryState,
// ModelRetryState, QuotaRetryOutputBaseline, CapabilitySource,
// ThreadDiagnostics, OlderFrontier) and historyServing.ts
// (HistoryServingFacts). Left out on purpose: the outline view's fields and
// the transcript cache's records, which this app does not use, and
// HistoryState.replacementScopes, which only page-range observation reads.

/// One session as the thread reducer holds it. Views and the projector read
/// this; only the reducer writes it.
public struct ThreadModel: Hashable, Sendable {
    public var ref: String
    public var threadId: String
    /// How the read that built this was served, when the hub said.
    public var servingFacts: HistoryServingFacts?
    public var parentRef: String?
    /// The wire's EvenerThread.kind.
    public var kind: String?
    /// The wire's EvenerThread.harness: the foreign runtime (an ACP
    /// harness) that owns this thread. Native sessions omit it.
    public var harness: String
    /// The envelope failure's title (EvenerThread.Failure.Title). On a
    /// foreign thread it explains a failed harness generation (a restore
    /// failure or a mid-flight vendor exit), which no transcript row carries.
    /// On a native session it is the headline of the failed turn the session
    /// rests on, or of the usage limit a working one waits out.
    /// `harnessFailedTitle` tells them apart. Fresh-authoritative with the
    /// harness identity: a read without the title clears a held one.
    public var failureTitle: String
    /// The envelope's harness failure (EvenerThread.HarnessFailure): the
    /// Detail-tier diagnostic of the harness exit or failed restore this ACP
    /// thread rests on. Only reads carry it, so it is fresh-authoritative
    /// like `failureTitle`: a read without it clears a held one.
    public var harnessFailure: HarnessDiagnostic?
    /// The hub's plain-text rendering of `harnessFailure`
    /// (EvenerThread.HarnessFailureText), set and cleared with it.
    public var harnessFailureText: String
    /// The session that serves this thread's image bytes: the wire
    /// Thread.sessionId trimmed, else the thread id trimmed. Never the ref.
    public var imageSessionId: String
    /// The daemon instance behind the ref now: the precondition mutations
    /// send so they cannot land on a newer instance.
    public var instanceId: String?
    public var name: String
    public var status: ThreadStatus
    /// Recovery stopped this session; every action waits for thread/resume.
    public var resumeRequired: Bool
    public var mutationStateAuthoritative = false
    var retainedByParent: Bool {
        !mutationStateAuthoritative && status.type != ThreadStatusValue.notLoaded && parentRef?.isEmpty == false
    }
    /// A turn/start now would be admitted and would fold in the resume.
    public var resumeOnlyFoldable: Bool
    public var manager: Bool
    /// The provider instance the snapshot named for its model.
    public var modelProfile: String?
    public var modelProvider: String
    public var model: String
    public var reasoningEffort: String?
    /// The tier the model runs at while `reasoningEffort` is unset.
    public var defaultReasoningEffort: String?
    public var visionModel: String
    public var askPending: Bool
    public var awaitingAnswer = false
    /// A background turn may run while the same reply is still outstanding.
    var waitingForReply: Bool { awaitingAnswer && status.type == ThreadStatusType.awaiting && !askPending }
    /// Blocked sandbox approvals; always a list, empty when none.
    public var pendingEscalations: [SandboxEscalationRequested]
    /// The harness's offered permission choices this thread waits on;
    /// always a list, empty when none.
    public var pendingAcpPermissions: [ACPPermission]

    /// What every consumer reads: recorded history with the live overlay laid
    /// over it.
    public var turns: [TurnModel]
    public var activeTurnId: String?
    /// The recorded history behind `turns`.
    public var history: HistoryState?
    /// The live overlay (streams, previews, running tools, notices) by
    /// OverlayItem.key.
    public var overlay: [String: OverlayItem]?
    /// The running turn. An in-progress turn shows as running only while it
    /// is this one.
    public var runningTurnId: String?

    public var queue: QueueState?
    public var pendingMutations: [PendingMutation]
    /// The starts among `pendingMutations` whose arrival showed that no queued
    /// message is parked ahead of them. Only the frames tell: neither the set
    /// nor the queue says which of a start and a queued message came first.
    var startsDue: Set<String> = []
    /// The read behind this model could not tell which input still waits.
    var waitingInputUnknown = false
    /// The daemon's conversation provenance; `retiredInputs` names inputs that
    /// will never reach history.
    public var conversationProvenance: ConversationProvenanceState?
    /// Nil when the daemon could not read tasks; a present empty aggregate is
    /// an empty list.
    public var tasks: TaskAggregate?
    public var diagnostics: ThreadDiagnostics?
    public var delegates: [EvenerDelegateInfo]
    /// Direct child destinations proved for this history, including delegates omitted from an outline.
    var delegateRefs: [String: Set<String>] = [:]
    public var skills: [EvenerSkillInfo]
    public var turnSlots: EvenerTurnSlots?
    /// When a job started or finished on this thread, by the reducer's clock.
    public var jobsUpdatedAt: Date?
    /// The root activity tree's lifecycle revision, once a push named one.
    public var jobsTreeRevision: UInt?
    public var olderCursor: String?
    public var olderFrontier: OlderFrontier
    /// When the last frame for this thread arrived, by the reducer's clock.
    public var lastFrameAt: Date

    /// The model call waiting to be retried, when there is one.
    public var modelRetry: ModelRetryState?
    /// When a call waiting out a usage limit resumes by itself.
    public var quotaResumesAt: Date?
    /// The daemon's stamp for the wait `quotaResumesAt` names; waits are
    /// ordered by this stamp, never by turn or clock.
    public var quotaWaitStartedAt: UInt?
    /// The stamp of the newest wait this client saw end.
    public var quotaWaitEndedStamp: UInt?
    public var quotaRetryOutputBaseline: QuotaRetryOutputBaseline?

    /// Send, steer, queue, stop and the rest, as the newest read or status
    /// frame gave them.
    public var capabilities: ThreadCapabilities
    public var capabilitySource: CapabilitySource
    public var goal: GoalState?
    public var humanNote: String
    public var agentNote: String
    public var sessionUrls: [SessionURL]
    public var contextUsed: Int
    public var contextWindow: Int
    public var contextPressure: Double
    /// `contextWindow` is the daemon's assumption, not a known size.
    public var contextAssumed: Bool
    public var compactionThreshold: Int
    /// Nil when the daemon has no token data.
    public var usage: EvenerUsage?
    /// The hub's estimated session cost; nil when unknown.
    public var cost: String?
    /// Failed tool calls over the whole session; nil when nobody counted.
    public var failedToolCalls: Int?
    public var access: ThreadAccess?
    public var workMillis: Int
    public var activeTurnStartedAt: Date?
    public var lastTurnEndedAt: Date?
    public var reasoningEffortLevels: [String]
    public var supportsReasoning: Bool
    public var cwd: String
    public var artifactsDir: String?
    public var scratchDir: String?
    public var gitBranch: String?
    var gitOrigin: String?
    public var projectPath: String?
    public var createdAt: Date?
    public var updatedAt: Date?

    /// An empty model for `ref`; the reducer fills it from a read.
    public init(ref: String, threadId: String, lastFrameAt: Date) {
        self.ref = ref
        self.threadId = threadId
        self.imageSessionId = threadId
        self.name = ""
        self.status = ThreadStatus()
        self.harness = ""
        self.failureTitle = ""
        self.harnessFailureText = ""
        self.resumeRequired = false
        self.resumeOnlyFoldable = false
        self.manager = false
        self.modelProvider = ""
        self.model = ""
        self.visionModel = ""
        self.askPending = false
        self.pendingEscalations = []
        self.pendingAcpPermissions = []
        self.turns = []
        self.pendingMutations = []
        self.delegates = []
        self.skills = []
        self.olderFrontier = .unknown
        self.lastFrameAt = lastFrameAt
        self.capabilities = ThreadCapabilities()
        self.capabilitySource = .none
        self.humanNote = ""
        self.agentNote = ""
        self.sessionUrls = []
        self.contextUsed = 0
        self.contextWindow = 0
        self.contextPressure = 0
        self.contextAssumed = false
        self.compactionThreshold = 0
        self.workMillis = 0
        self.reasoningEffortLevels = []
        self.supportsReasoning = false
        self.cwd = ""
    }

    /// The escaped route this thread's sha-addressed images are served
    /// under, or nil when its session id names none.
    public var imageSessionRoute: String? {
        ItemImage.sessionRoute(forSessionId: imageSessionId)
    }

    /// A foreign runtime (an ACP harness) owns this thread; "evener" and an
    /// omitted harness are native sessions.
    public var hasForeignHarness: Bool { isForeignHarness(harness) }

    /// A saved foreign thread must reconnect before either client may submit
    /// a prompt: resume is the person's own action, never Send's.
    public var needsHarnessReconnect: Bool { hasForeignHarness && resumeRequired }

    /// Whether shared notes and saved links can be edited right now: the owner
    /// advertised SharedNotes and is serving the thread (including after a
    /// history-only resume), rather than waiting for an explicit archive resume.
    public var canEditSharedNotes: Bool { capabilities.sharedNotes && !resumeRequired }

    /// A failed harness generation's explanation, for the notice beside the
    /// composer this thread can no longer feed: the failure title, shown
    /// only while the thread rests on the system error that failed the
    /// generation. A native session resting on a failed turn carries a title
    /// too, but its transcript already shows that failure.
    public var harnessFailedTitle: String? {
        guard hasForeignHarness, status.type == ThreadStatusType.systemError, !failureTitle.isEmpty
        else { return nil }
        return failureTitle
    }
}

/// Whether a wire `harness` value names a foreign runtime rather than a
/// native session (appwire-client's hasForeignHarness).
public func isForeignHarness(_ harness: String) -> Bool {
    !harness.isEmpty && harness != "evener"
}

/// The session id image bytes belong to: the wire Thread.sessionId trimmed,
/// else the thread id trimmed, as the hub's stampThreadImageURLs chooses.
/// Trimming takes line breaks too, as Go's strings.TrimSpace does.
public func imageSessionId(of thread: WireThread) -> String {
    let session = thread.sessionId.trimmingCharacters(in: .whitespacesAndNewlines)
    return session.isEmpty ? thread.id.trimmingCharacters(in: .whitespacesAndNewlines) : session
}

/// The recorded history a thread holds and the read identity it was taken
/// under. The reducer owns every field; stores read
/// `invalidatedAtGeneration` and `failed` to decide when to read and what to
/// show.
public struct HistoryState: Hashable, Sendable {
    /// The boot generation token the history was read under; "" before any
    /// read.
    public var bootGeneration: String
    /// The resync epoch the history was read under.
    public var epoch: UInt
    /// The snapshot's index incarnation, compared by equality only.
    public var incarnation: String?
    /// The recorded length held without a gap, as the latest read or live
    /// history notification proved it. The next read names it.
    public var length: UInt
    /// Set from a resync until a read issued after it has applied.
    var unansweredResync: UnansweredResync?
    /// The latest-window read cut while notifications advance the live length.
    public var readLength: UInt?
    /// The highest request generation whose latest-window answer applied.
    public var appliedGeneration: UInt
    /// The newest request generation issued for this thread. Never reset,
    /// not even when a read replaces the whole history.
    public var issuedGeneration: UInt
    /// While the history is invalid: the newest request generation issued
    /// when it was last invalidated. Nothing merges until a later
    /// latest-window answer replaces it all; a store reads again whenever this
    /// changes.
    public var invalidatedAtGeneration: UInt?
    /// While invalid: the newest boot generation and epoch that invalidated
    /// it. The replacing read must be no older.
    public var awaited: AwaitedIdentity?
    /// An incarnation an update announced while invalidating; its pages wait
    /// in `deferredPages` until its latest window applied.
    public var pendingIncarnation: String?
    public var deferredPages: [ThreadHistoryTurnsListResponse]
    /// Page ranges observed at a later snapshot than the latest-window read.
    var observedPages: [ObservedHistoryPage] = []
    /// Set while the history failed to read: held unchanged and merged into
    /// by nothing until a latest-window read succeeds.
    public var failed: HistoryFailure?
    /// The recorded turns in display order, items ordered by position.
    public var turns: [TurnModel]

    /// Rows recorded before the resync may be missing between the held
    /// history and the next update, so updates show their rows without moving
    /// `length`.
    struct UnansweredResync: Hashable, Sendable {
        /// The newest request generation issued when the resync arrived.
        var generation: UInt
        /// The longest snapshot an update named meanwhile.
        var updatedLength: UInt = 0
    }

    public struct AwaitedIdentity: Hashable, Sendable {
        public var bootGeneration: String
        public var epoch: UInt

        public init(bootGeneration: String, epoch: UInt) {
            self.bootGeneration = bootGeneration
            self.epoch = epoch
        }
    }

    public init(
        bootGeneration: String = "",
        epoch: UInt = 0,
        length: UInt = 0,
        appliedGeneration: UInt = 0,
        issuedGeneration: UInt = 0,
        turns: [TurnModel] = []
    ) {
        self.bootGeneration = bootGeneration
        self.epoch = epoch
        self.length = length
        self.appliedGeneration = appliedGeneration
        self.issuedGeneration = issuedGeneration
        self.deferredPages = []
        self.turns = turns
    }
}

/// Why a thread's history read failed. The reference keeps one diagnostic
/// string; this keeps the hub's error discriminator so views choose words.
public struct HistoryFailure: Hashable, Sendable {
    /// The hub error's `evenerErrorInfo`, when it sent one.
    public var errorInfo: String?

    public init(errorInfo: String?) {
        self.errorInfo = errorInfo
    }
}

/// How the hub served a history read (the serving-fact members of
/// ThreadHistoryReadResponse). Empty strings are absent, as on the wire.
public struct HistoryServingFacts: Hashable, Sendable {
    /// "live-daemon" or "saved-index".
    public var servedFrom: String
    /// Set only on a saved-index fallback: "live-read-failed" or
    /// "live-read-empty".
    public var fallbackReason: String
    public var asOf: String
    public var instanceId: String
    public var servingFactsUnavailableReason: String
    public var latestExecutionTurnId: String

    public init(
        servedFrom: String = "",
        fallbackReason: String = "",
        asOf: String = "",
        instanceId: String = "",
        servingFactsUnavailableReason: String = "",
        latestExecutionTurnId: String = ""
    ) {
        self.servedFrom = servedFrom
        self.fallbackReason = fallbackReason
        self.asOf = asOf
        self.instanceId = instanceId
        self.servingFactsUnavailableReason = servingFactsUnavailableReason
        self.latestExecutionTurnId = latestExecutionTurnId
    }

    /// The facts a history read carried, or nil when it carried neither a
    /// serving source nor a reason for lacking one.
    public init?(_ response: ThreadHistoryReadResponse) {
        guard !response.servedFrom.isEmpty || !response.servingFactsUnavailableReason.isEmpty else { return nil }
        self.init(
            servedFrom: response.servedFrom,
            fallbackReason: response.fallbackReason,
            asOf: response.asOf,
            instanceId: response.instanceId,
            servingFactsUnavailableReason: response.servingFactsUnavailableReason,
            latestExecutionTurnId: response.latestExecutionTurnId
        )
    }
}

/// Where older history begins. A cursor is opaque; `unknown` and `none` are
/// never cursors.
public enum OlderFrontier: Hashable, Sendable {
    /// No accepted read has named one yet.
    case unknown
    /// A read or page named no older history.
    case none
    /// The opaque cursor the hub returned.
    case cursor(String)
}

/// Which frame last wrote `ThreadModel.capabilities`. Diagnostic only.
public enum CapabilitySource: Hashable, Sendable {
    /// A thread read.
    case read
    /// A thread/status/changed that carried a set.
    case statusFrame
    /// Nothing has written them yet.
    case none
}

/// The owning session's loaded command inventory and plugin names, from a
/// read. A nil list means the daemon could not say; an empty list is
/// authoritative.
public struct ThreadDiagnostics: Hashable, Sendable {
    public var commands: [CommandDescriptor]?
    public var plugins: [String]?

    public init(commands: [CommandDescriptor]? = nil, plugins: [String]? = nil) {
        self.commands = commands
        self.plugins = plugins
    }
}

/// A model call that failed with a retryable error and waits to be tried
/// again.
public struct ModelRetryState: Hashable, Sendable {
    /// Counts retries; the first retry is 1.
    public var attempt: Int
    /// The whole budget, including the first try.
    public var maxAttempts: Int
    public var delayMs: Int
    public var errorClass: String?
    public var statusCode: Int?
    public var turnId: String?
    /// The retrying call's model.
    public var model: String?
    /// Milliseconds since the retry group's first attempt, as the daemon
    /// reported with this attempt.
    public var groupElapsedMs: Int
    /// The bound that will actually apply; show this rather than
    /// `maxAttempts` once they differ.
    public var attemptCap: Int
    /// When this client processed the notification, by the reducer's clock.
    public var receivedAt: Date

    public init(
        attempt: Int,
        maxAttempts: Int,
        delayMs: Int,
        groupElapsedMs: Int,
        attemptCap: Int,
        receivedAt: Date
    ) {
        self.attempt = attempt
        self.maxAttempts = maxAttempts
        self.delayMs = delayMs
        self.groupElapsedMs = groupElapsedMs
        self.attemptCap = attemptCap
        self.receivedAt = receivedAt
    }
}

/// The retrying call's recorded output as the last live observation left
/// it, keyed by the wait whose zero-delay chip it protects.
public struct QuotaRetryOutputBaseline: Hashable, Sendable {
    /// The ended stamp of the wait whose wake left the chip.
    public var waitStamp: UInt
    public var turnId: String
    /// Item identity and version pairs; a nil version reads as the lowest.
    public var versions: [ItemVersion]

    public struct ItemVersion: Hashable, Sendable {
        public var identity: String
        public var version: UInt?

        public init(identity: String, version: UInt?) {
            self.identity = identity
            self.version = version
        }
    }

    public init(waitStamp: UInt, turnId: String, versions: [ItemVersion]) {
        self.waitStamp = waitStamp
        self.turnId = turnId
        self.versions = versions
    }
}

/// Orders positions by entry, then item, then sub. A nil position sorts after
/// every real one.
public func comparePositions(_ left: ThreadItemPosition?, _ right: ThreadItemPosition?) -> ComparisonResult {
    guard let left, let right else {
        if left != nil { return .orderedAscending }
        return right != nil ? .orderedDescending : .orderedSame
    }
    for (a, b) in [(left.entry, right.entry), (left.item, right.item), (left.sub, right.sub)] where a != b {
        return a < b ? .orderedAscending : .orderedDescending
    }
    return .orderedSame
}
