import AppWire
import AppWireTypes

/// A notification's params, decodable as the type a notification names.
protocol NotificationParams {
    /// The params as `notification`'s type; nil when this is another
    /// notification.
    func params<P>(as notification: WireNotification<P>) throws -> P?
}

extension HubNotification: NotificationParams {}

/// One hub notification a thread folds, decoded.
public enum ThreadNotification: Hashable, Sendable {
    case historyUpdated(HistoryUpdatedParams)
    case resync(ThreadResyncParams)
    case overlayUpserted(OverlayUpsertedParams)
    case overlayDelta(OverlayDeltaParams)
    case overlayReset(OverlayResetParams)
    case overlayEnd(OverlayEndParams)
    case queueChanged(ThreadQueueChangedParams)
    case provenanceChanged(ConversationProvenanceChangedParams)
    case pendingMutationsChanged(PendingMutationsChangedParams)
    case statusChanged(ThreadStatusChangedParams)
    case modelChanged(ThreadModelChangedParams)
    case reasoningEffortChanged(ThreadReasoningEffortChangedParams)
    case goalUpdated(GoalUpdatedParams)
    case notesUpdated(NotesUpdatedParams)
    case urlsUpdated(UrlsUpdatedParams)
    case visionModelChanged(ThreadVisionModelChangedParams)
    case taskUpdated(TaskUpdatedParams)
    case nameChanged(ThreadNameChangedParams)
    case escalationRequested(SandboxEscalationRequested)
    case escalationResolved(SandboxEscalationResolved)
    case acpPermissionsChanged(ACPPermissionsChangedParams)
    case jobStarted(EvenerJobParams)
    case jobFinished(EvenerJobParams)
    case delegateUpdated(EvenerDelegateParams)
    case jobsTreeUpdated(JobsTreeUpdatedParams)
    case warning(WarningParams)
    case modelRetry(ThreadModelRetryParams)
    /// A notification that names a thread but has no fold here: a method
    /// this build does not fold, or a known one whose params did not decode.
    /// `routing` carries only its ref and thread id.
    case other(method: String, routing: ThreadUnsubscribeParams)

    /// Decodes a hub notification, or nil when it names no thread.
    public init?(_ notification: HubNotification) {
        self.init(method: notification.method, params: notification)
    }

    /// Decodes notification `method`'s params from `params`, or nil when it
    /// names no thread.
    init?(method: String, params source: some NotificationParams) {
        func decode<P>(_ kind: WireNotification<P>, _ wrap: (P) -> ThreadNotification) -> ThreadNotification? {
            guard let params = try? source.params(as: kind) else { return nil }
            return wrap(params)
        }
        let decoded: ThreadNotification? =
            switch method {
            case WireNotification.historyUpdated.name: decode(.historyUpdated, Self.historyUpdated)
            case WireNotification.evenerThreadResync.name: decode(.evenerThreadResync, Self.resync)
            case WireNotification.overlayUpserted.name: decode(.overlayUpserted, Self.overlayUpserted)
            case WireNotification.overlayDelta.name: decode(.overlayDelta, Self.overlayDelta)
            case WireNotification.overlayReset.name: decode(.overlayReset, Self.overlayReset)
            case WireNotification.overlayEnd.name: decode(.overlayEnd, Self.overlayEnd)
            case WireNotification.threadQueueChanged.name: decode(.threadQueueChanged, Self.queueChanged)
            case WireNotification.threadConversationProvenanceChanged.name:
                decode(.threadConversationProvenanceChanged, Self.provenanceChanged)
            case WireNotification.threadPendingMutationsChanged.name:
                decode(.threadPendingMutationsChanged, Self.pendingMutationsChanged)
            case WireNotification.threadStatusChanged.name: decode(.threadStatusChanged, Self.statusChanged)
            case WireNotification.threadModelChanged.name: decode(.threadModelChanged, Self.modelChanged)
            case WireNotification.threadReasoningEffortChanged.name:
                decode(.threadReasoningEffortChanged, Self.reasoningEffortChanged)
            case WireNotification.evenerGoalUpdated.name: decode(.evenerGoalUpdated, Self.goalUpdated)
            case WireNotification.evenerNotesUpdated.name: decode(.evenerNotesUpdated, Self.notesUpdated)
            case WireNotification.evenerUrlsUpdated.name: decode(.evenerUrlsUpdated, Self.urlsUpdated)
            case WireNotification.threadVisionModelChanged.name:
                decode(.threadVisionModelChanged, Self.visionModelChanged)
            case WireNotification.evenerTaskUpdated.name: decode(.evenerTaskUpdated, Self.taskUpdated)
            case WireNotification.evenerThreadNameChanged.name: decode(.evenerThreadNameChanged, Self.nameChanged)
            case WireNotification.evenerSandboxEscalationRequested.name:
                decode(.evenerSandboxEscalationRequested, Self.escalationRequested)
            case WireNotification.evenerSandboxEscalationResolved.name:
                decode(.evenerSandboxEscalationResolved, Self.escalationResolved)
            case WireNotification.evenerAcpPermissionsChanged.name:
                decode(.evenerAcpPermissionsChanged, Self.acpPermissionsChanged)
            case WireNotification.evenerJobStarted.name: decode(.evenerJobStarted, Self.jobStarted)
            case WireNotification.evenerJobFinished.name: decode(.evenerJobFinished, Self.jobFinished)
            case WireNotification.evenerDelegateUpdated.name: decode(.evenerDelegateUpdated, Self.delegateUpdated)
            case WireNotification.evenerJobsTreeUpdated.name: decode(.evenerJobsTreeUpdated, Self.jobsTreeUpdated)
            case WireNotification.warning.name: decode(.warning, Self.warning)
            case WireNotification.evenerThreadModelRetry.name: decode(.evenerThreadModelRetry, Self.modelRetry)
            default: nil
            }
        if let decoded {
            self = decoded
            return
        }
        // Every thread notification carries the ref and thread id that
        // ThreadUnsubscribeParams holds; decoding as it reads just those two
        // without naming either field here.
        let routing = WireNotification<ThreadUnsubscribeParams>(method)
        guard let params = try? source.params(as: routing), !params.ref.isEmpty || !params.threadId.isEmpty
        else { return nil }
        self = .other(method: method, routing: params)
    }

    /// The ref and thread id the notification names.
    public var routing: (ref: String, threadId: String) {
        switch self {
        case .historyUpdated(let p): (p.ref, p.threadId)
        case .resync(let p): (p.ref, p.threadId)
        case .overlayUpserted(let p): (p.ref, p.threadId)
        case .overlayDelta(let p): (p.ref, p.threadId)
        case .overlayReset(let p): (p.ref, p.threadId)
        case .overlayEnd(let p): (p.ref, p.threadId)
        case .queueChanged(let p): (p.ref, p.threadId)
        case .provenanceChanged(let p): (p.ref, p.threadId)
        case .pendingMutationsChanged(let p): (p.ref, p.threadId)
        case .statusChanged(let p): (p.ref, p.threadId)
        case .modelChanged(let p): (p.ref, p.threadId)
        case .reasoningEffortChanged(let p): (p.ref, p.threadId)
        case .goalUpdated(let p): (p.ref, p.threadId)
        case .notesUpdated(let p): (p.ref, p.threadId)
        case .urlsUpdated(let p): (p.ref, p.threadId)
        case .visionModelChanged(let p): (p.ref, p.threadId)
        case .taskUpdated(let p): (p.ref, p.threadId)
        case .nameChanged(let p): (p.ref, p.threadId)
        case .escalationRequested(let p): (p.ref, p.threadId)
        case .escalationResolved(let p): (p.ref, p.threadId)
        case .acpPermissionsChanged(let p): (p.ref, p.threadId)
        case .jobStarted(let p): (p.ref, p.threadId)
        case .jobFinished(let p): (p.ref, p.threadId)
        case .delegateUpdated(let p): (p.ref, p.threadId)
        case .jobsTreeUpdated(let p): (p.ref, p.threadId)
        case .warning(let p): (p.ref, p.threadId)
        case .modelRetry(let p): (p.ref, p.threadId)
        case .other(_, let routing): (routing.ref, routing.threadId)
        }
    }

    /// Whether this notification is about the thread `ref`/`threadId` names:
    /// by ref when it carries one, else by thread id.
    func targets(ref: String, threadId: String) -> Bool {
        let key = routing
        if !key.ref.isEmpty { return key.ref == ref }
        return !key.threadId.isEmpty && key.threadId == threadId
    }

    /// Whether the frame may change the thread's turns. A denylist on purpose
    /// (notificationTouchesTranscript): a frame nobody classified counts as
    /// transcript-shaped, so a store that sees it leave turns untouched errs
    /// toward rereading.
    var touchesTranscript: Bool {
        switch self {
        case .queueChanged, .provenanceChanged, .pendingMutationsChanged, .statusChanged, .modelChanged,
            .reasoningEffortChanged, .goalUpdated, .notesUpdated, .urlsUpdated, .visionModelChanged, .taskUpdated, .nameChanged,
            .escalationRequested, .escalationResolved, .jobStarted, .jobFinished, .delegateUpdated,
            .acpPermissionsChanged, .jobsTreeUpdated, .modelRetry:
            false
        case .historyUpdated, .resync, .overlayUpserted, .overlayDelta, .overlayReset, .overlayEnd, .warning:
            true
        case .other(let method, _):
            !Self.scalarOnlyMethods.contains(method)
        }
    }

    /// The scalar-only methods by wire name, for a frame whose params did not
    /// decode.
    private static let scalarOnlyMethods: Set<String> = [
        WireNotification.threadQueueChanged.name,
        WireNotification.threadConversationProvenanceChanged.name,
        WireNotification.threadPendingMutationsChanged.name,
        WireNotification.threadStatusChanged.name,
        WireNotification.threadModelChanged.name,
        WireNotification.threadReasoningEffortChanged.name,
        WireNotification.evenerGoalUpdated.name,
        WireNotification.evenerNotesUpdated.name,
        WireNotification.evenerUrlsUpdated.name,
        WireNotification.threadVisionModelChanged.name,
        WireNotification.evenerTaskUpdated.name,
        WireNotification.evenerThreadNameChanged.name,
        WireNotification.evenerSandboxEscalationRequested.name,
        WireNotification.evenerSandboxEscalationResolved.name,
        WireNotification.evenerAcpPermissionsChanged.name,
        WireNotification.evenerJobStarted.name,
        WireNotification.evenerJobFinished.name,
        WireNotification.evenerDelegateUpdated.name,
        WireNotification.evenerJobsTreeUpdated.name,
        WireNotification.evenerThreadModelRetry.name,
    ]
}
