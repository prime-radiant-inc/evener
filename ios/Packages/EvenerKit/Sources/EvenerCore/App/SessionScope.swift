import AppWire
import AppWireTypes
import Foundation
import Observation

public struct DelegateConversationIdentity: Equatable, Sendable {
    public let alias: String?
    public let parentRef: String
    public let parentName: String?
}

// The thread store is what the mutation layer reads the session through and
// settles by: its `model` is the thread, and its `reread()` is the
// authoritative latest-window read.
extension ThreadStore: MutationThreadSource {
    public var thread: ThreadModel? {
        guard readFailure?.permanent != true, model?.history?.isLive != false, model?.history?.failed == nil else { return nil }
        return model
    }

    public var provisionalTarget: MutationTarget? {
        // No read settles a message while the hub fails the history, or ever
        // for one it never serves.
        guard readFailure?.permanent != true, model?.history?.failed == nil,
              !historyUnreadable else { return nil }
        return model.map(MutationTarget.init) ?? restoredTarget ?? MutationTarget(ref: ref, threadId: "", instanceId: nil)
    }

    public func reread() async throws -> ThreadHistoryReadResponse {
        try await readLatestWindow()
    }

    public func observeReadFailures(_ observer: (@MainActor (any Error) -> Void)?) {
        readFailureObserver = observer
    }

    public func observeReads(_ observer: (@MainActor (ThreadHistoryReadResponse, Date) -> Void)?) {
        readObserver = observer
    }
}

/// What a session's live thread says is waiting for the person.
public enum SessionAttention: Hashable, Sendable {
    /// Its last turn failed and nothing is running.
    case failed
    /// A question waits for an answer.
    case question
    /// A sandbox approval waits for a decision.
    case approval
    /// The agent ended its turn requesting an ordinary reply.
    case awaitingAnswer
    /// Nothing waits.
    case nothing
}

/// Everything about one open session, shared by whatever shows it: a
/// conversation, a Needs-you card, an Overview sheet. A hub scope makes one
/// per ref on first use and closes it when its last holder lets go.
///
/// This is where a session's stores meet. The thread store is the source the
/// composer, the question dock and the approval controls read and settle
/// through; the composer's not-yet-recorded input becomes the transcript's
/// pending rows; the questions are reconciled on every thread change; and the
/// activity stores share the thread's subscription.
@MainActor
@Observable
public final class SessionScope {
    public let ref: String
    /// The session's history, status, queue and capabilities.
    public let thread: ThreadStore
    /// The projected rows, the pending rows and the reading position.
    public let transcript: SessionTranscript
    /// The draft and the verbs: send, queue, steer, stop.
    public let composer: ComposerStore
    public internal(set) var runningComposerCommand = false
    public private(set) var preparingAttachments = 0
    @ObservationIgnored private var preparation: Task<Void, any Error>?
    @ObservationIgnored var modelCatalogNeedsRefresh = false
    /// The last successful model catalog read for this session, so views can
    /// name the session's model without another read.
    public internal(set) var knownModelCatalog: ModelListResponse?
    /// The questions the session waits on and the answers in progress.
    public let questions: QuestionStore
    /// Allow and Deny for the session's pending approvals.
    public let approvals: ApprovalStore
    /// The harness permission choices the session waits on, answered with
    /// the options the harness offered.
    public let acpPermissions: AcpPermissionStore
    /// The agent's plan. Nil until the thread has been read, and replaced
    /// when the session comes back under another thread. Call `start()` on
    /// it while the list is on screen.
    public private(set) var tasks: TasksStore?
    /// What the live thread says waits for the person; nil until it is read.
    public private(set) var attention: SessionAttention?

    @ObservationIgnored let context: SessionScopeContext
    @ObservationIgnored private let threadHandle: ThreadStoreHandle
    @ObservationIgnored private var jobOutputs: [String: JobOutputStore] = [:]
    @ObservationIgnored private var visit: SessionSeenVisit?
    @ObservationIgnored private var madeActivity = false
    @ObservationIgnored private var madeDelegates = false
    @ObservationIgnored private var madeNotes = false
    @ObservationIgnored private var madePresentation = false
    @ObservationIgnored private(set) var closed = false
    @ObservationIgnored private(set) var openedForReading = false
    @ObservationIgnored private var deleted = false
    @ObservationIgnored private var checkpointRead: Task<Void, Never>?
    @ObservationIgnored private var questionBodyRead: Task<Void, Never>?
    @ObservationIgnored private var checkpointWrite: Task<Void, Never>?
    @ObservationIgnored private var lastCheckpoint: ConversationCheckpoint?
    @ObservationIgnored private var savingStopped = false

    private var sessionDeleted: Bool { deleted || thread.readFailure?.targetDeleted == true }

    var questionDraft: QuestionStore.Draft? { sessionDeleted ? nil : questions.draft }

    init(ref: String, context: SessionScopeContext, questionDraft: QuestionStore.Draft? = nil) {
        self.ref = ref
        self.context = context
        let cache = context.cache
        let access = context.cacheAccess
        let cached = cache.load(ref, for: access)
        threadHandle = context.threads.open(ref, checkpoint: cached)
        let thread = threadHandle.store
        self.thread = thread
        let hubID = context.session.hub.id.uuidString.lowercased()
        let composer = ComposerStore(
            ref: ref, runtime: context.mutations, source: thread, persistence: context.persistence,
            draftKey: "draft.\(hubID).\(ref)")
        self.composer = composer
        let questions = QuestionStore(source: thread) { [composer] text in
            try composer.sendText(text).clientMutationId
        }
        questions.savedDraft = questionDraft
        self.questions = questions
        composer.onTakenBack = { [weak questions] id in questions?.takeBack(id) }
        approvals = ApprovalStore(ref: ref, source: thread, transport: context.mutations.transport)
        acpPermissions = AcpPermissionStore(ref: ref, source: thread, transport: context.mutations.transport)
        transcript = SessionTranscript(
            thread: thread, pendingInputs: { [composer] in composer.pendingInputs },
            hubReach: context.reach,
            persistence: context.persistence, readingKey: "reading.\(hubID).\(ref)")
        // The read that settles this session's mutations is the one the
        // conversation folds.
        context.mutations.attach(thread, to: ref) { [weak questions] id in questions?.takeBack(id) }
        checkpointRead = Task { [weak self] in
            guard let saved = await cached.value, !Task.isCancelled, let self,
                  !closed, thread.model == nil, thread.readFailure?.targetDeleted != true else { return }
            transcript.restore(saved)
            // A message written against this window is fenced on its instance.
            thread.restoredTarget = MutationTarget(ref: ref, threadId: saved.threadID, instanceId: saved.instanceID.nonEmpty)
        }
        threadChanged()
        follow()
    }

    public var queueReadIssue: SavedWorkReadIssue? { context.mutations.store.readIssue }

    /// A pick holds the draft through navigation. A returning editor sees the
    /// same pending picks and waits for them before offering Send.
    public func prepareAttachment(
        insertingAt selection: (@MainActor (String) -> Range<String.Index>)? = nil,
        didStage: (@MainActor (ComposerAttachment) -> Void)? = nil,
        _ read: @escaping @Sendable () async throws -> ComposerAttachment
    ) -> Task<Void, any Error> {
        guard !closed, !sessionDeleted, let handle = context.open(ref) else { return Task { throw CancellationError() } }
        let previous = preparation
        preparingAttachments += 1
        let task = Task {
            defer {
                preparingAttachments -= 1
                if preparingAttachments == 0 { preparation = nil }
                // Releasing the last share closes the scope and drains its writer.
                composer.afterDraftSave { handle.release() }
            }
            _ = await previous?.result
            guard !closed, !sessionDeleted else { throw CancellationError() }
            let pick = try await read()
            guard !closed, !sessionDeleted else { throw CancellationError() }
            let item = try composer.addAttachment(kind: pick.kind, mediaType: pick.mediaType,
                                                   data: pick.data, name: pick.name, insertingAt: selection?(composer.draft.text))
            didStage?(item)
        }
        preparation = task
        return task
    }

    /// Whether the hub connection is ready now.
    public var hubConnected: Bool { context.session.isConnectionReady }

    /// This conversation's own question or approval waits on the person.
    /// Its card replaces the composer. A harness permission choice sits in
    /// the dock alongside the composer instead.
    public var awaitsQuestionOrApproval: Bool {
        !approvals.pending.isEmpty || questions.hasPending
            || (attention == nil && boardRow?.state == .question)
    }

    /// A decision offers its own way on to the next waiting session.
    public var awaitsDecision: Bool { awaitsQuestionOrApproval || !acpPermissions.pending.isEmpty }

    /// Whether the composer is on screen: the person is at the live
    /// transcript, with Find closed and no located history showing, and no
    /// question or approval of this conversation's own waits on them.
    public var showsComposer: Bool {
        presentation.find == nil && !presentation.showingLocatedHistory && !awaitsQuestionOrApproval
    }

    /// Whether the failed turn's card offers Retry. At Chat, Retry comes and
    /// goes with the composer; at every other level the card keeps it.
    public var failedTurnOffersRetry: Bool {
        presentation.arrangedVerbosity?.chatOnly != true || showsComposer
    }

    /// A pending approval stands in for Stop while the hub can take its
    /// Deny: Deny is the way out of the decision, and Stop returns with the
    /// composer once it is answered. A Deny pressed while the app connects
    /// again waits for the connection, so that brief state changes nothing.
    /// Out of the hub's reach, or while the hub reports the session's own
    /// host away, Deny cannot reach the session, while a Stop waits until it
    /// can, so Stop stays.
    public var approvalTakesStopsPlace: Bool {
        guard !approvals.pending.isEmpty, unavailableModelHost == nil else { return false }
        switch context.reach() {
        case .connected, .connecting, .paused: return true
        case .unreachable, .credentialRefused, .appNeedsUpdate, .hubNeedsUpdate: return false
        }
    }

    public func retrySavedWork() {
        composer.retryRead()
        context.mutations.store.retryRead()
    }

    // MARK: Facts for a header

    /// The Board's row for this session, when the Board has loaded one. It
    /// is there before the thread is read, so a title and a state can show
    /// at once.
    public var boardRow: BoardRow? { context.boardRow(ref) }

    /// An inspected child's own thread supplies its verbs. A retained history copy
    /// or a different session behind the same ref cannot inherit the parent's dock.
    public var canDriveDelegate: Bool {
        guard let model = thread.model, model.ref == ref else { return false }
        let identity = activity.context
        if let identity, identity.ref != ref || identity.sessionId != model.imageSessionId { return false }
        guard isDelegateConversation else { return false }
        let offers = model.capabilities
        return offers.send || offers.queue || offers.steer || offers.interrupt
            || (model.mutationStateAuthoritative && model.resumeRequired)
    }

    private func verify(_ file: WorkingFile) throws {
        guard file.ref == ref, file.sessionID == thread.model?.imageSessionId else { throw WorkingFileError.sessionChanged }
    }

    public func preview(_ file: WorkingFile) async throws -> WorkingFilePreview {
        try verify(file)
        let content = try await context.session.preview(file)
        try verify(file)
        return content
    }

    /// Writes the whole file to a destination owned by the document view.
    public func export(_ file: WorkingFile, to destination: URL) async throws {
        try verify(file)
        let response = try await context.session.download(file, to: destination)
        if response.status == 501 {
            let hub = context.hubName()
            if LaunchHost.isLocal(host) { throw WorkingFileError.exportNeedsHostUpdate(hub) }
            // The document route distinguishes its own refusal from the owner's missing chunk method.
            switch String(decoding: response.body, as: UTF8.self).trimmingCharacters(in: .newlines) {
            case "remote session not supported": throw WorkingFileError.exportNeedsHostUpdate(hub)
            case "remote document unavailable": throw WorkingFileError.exportNeedsHostUpdate(host)
            default: throw WorkingFileError.exportUpdateTargetUnknown(hub: hub, host: host)
            }
        }
        guard response.status == 200 else { throw WorkingFileError.refused(response.status) }
        try verify(file)
    }

    /// The session's name: the thread's once it has one, the Board row's before.
    public var title: String {
        let name = thread.model?.name
        if let name, !name.isEmpty, !SessionTitle.isStandIn(name) { return name }
        guard let saved = transcript.savedCheckpoint else { return SessionTitle.best(name, boardRow?.title) }
        return SessionTitle.best(boardRow?.title(of: saved.sessionID), saved.title)
    }

    /// A fork can also have a parent ref. It does not belong to the
    /// parent's delegate roster.
    public var isDelegateConversation: Bool {
        guard let model = thread.model, model.ref == ref else { return false }
        return model.kind == "subagent" || delegateContext(for: model) != nil
    }

    public var delegateIdentity: DelegateConversationIdentity? {
        guard let model = thread.model, model.ref == ref else { return nil }
        let identity = delegateContext(for: model)
        guard model.kind == "subagent" || identity != nil else { return nil }
        guard let parentRef = identity?.parentRef.nonEmpty ?? model.parentRef?.nonEmpty, parentRef != ref else { return nil }
        let parent = identity?.ancestors.first { $0.ref == parentRef }
        return DelegateConversationIdentity(
            alias: identity?.delegateName.nonEmpty, parentRef: parentRef,
            parentName: parent?.title.nonEmpty ?? parent?.delegateName.nonEmpty ?? context.boardRow(parentRef)?.title.nonEmpty
        )
    }

    private func delegateContext(for model: ThreadModel) -> SessionActivityContext? {
        // Activity and thread reads settle independently when the session behind a ref changes.
        guard let identity = activity.context, identity.ref == ref,
              identity.sessionId == model.imageSessionId, !identity.delegateId.isEmpty else { return nil }
        return identity
    }

    // MARK: The transcript on a screen

    /// The transcript arranged for a screen: its blocks, what the person
    /// opened and searched for, and where they are reading. It outlives any
    /// view of it, so a fold or a rotation changes none of that.
    @ObservationIgnored public private(set) lazy var presentation: TranscriptPresentation = {
        madePresentation = true
        return TranscriptPresentation(transcript: transcript, thread: thread)
    }()

    // MARK: Activity

    /// This session's own jobs and watches, and its summary counts, which
    /// are read from the first use on.
    @ObservationIgnored public private(set) lazy var activity: SessionActivityStore = {
        madeActivity = true
        let store = SessionActivityStore(
            hub: context.session, subscriptions: context.threads.subscriptions, ref: ref, scope: .session,
            clock: context.session.clock)
        store.start()
        return store
    }()

    /// The delegate tree under this session.
    @ObservationIgnored public private(set) lazy var delegates: SessionActivityStore = {
        madeDelegates = true
        return SessionActivityStore(
            hub: context.session, subscriptions: context.threads.subscriptions, ref: ref, scope: .subtree,
            clock: context.session.clock)
    }()

    /// The person's note on the session, and the goal and link writes.
    @ObservationIgnored public private(set) lazy var notes: NotesController = {
        madeNotes = true
        let thread = thread
        return NotesController(
            hub: context.session, persistence: context.persistence, clock: context.session.clock,
            hubId: context.session.hub.id.uuidString.lowercased(), ref: ref,
            instanceId: { thread.model?.instanceId },
            savedNote: { thread.model?.humanNote ?? "" },
            working: { thread.model?.runningTurnId != nil },
            writable: { thread.model?.canEditSharedNotes == true })
    }()

    /// The output of one of this session's jobs, or of a job a delegate
    /// under it owns. One store per job while the scope lives. Give it the
    /// job's row with `update(_:inFront:)` whenever the row changes.
    public func jobOutput(ownerRef: String, jobId: String) -> JobOutputStore {
        let key = "\(ownerRef)\u{0}\(jobId)"
        if let store = jobOutputs[key] { return store }
        let store = JobOutputStore(
            hub: context.session, clock: context.session.clock, ownerRef: ownerRef, jobId: jobId)
        jobOutputs[key] = store
        return store
    }

    // MARK: Images

    /// The bytes of a transcript image. An image on the hub is read with the
    /// hub's token; one elsewhere is read without it.
    public func imageData(for image: ItemImage) async throws -> Data {
        try await context.imageData(image.src)
    }

    // MARK: Retrying a failed turn

    /// Whether Retry may act on the session's failed last turn, and if not
    /// why; nil when the last turn did not fail.
    public var retryEligibility: RetryEligibility? {
        guard let model = thread.model, let turn = model.turns.last, turn.error != nil else { return nil }
        return RetryEligibility(
            failedTurnId: turn.id, thread: model, turnFailed: true, pending: composer.pendingInputs,
            serviceReady: context.mutations.isConnected)
    }

    /// Asks the agent to continue after its failed turn. Returns whether the
    /// request was written to be sent.
    @discardableResult
    public func retry() -> Bool {
        guard retryEligibility == .allowed else { return false }
        return (try? composer.sendText(turnContinuationText)) != nil
    }

    // MARK: Following the thread

    /// Runs `threadChanged()` after every change to what it reads.
    private func follow() {
        withObservationTracking {
            _ = context.session.isConnectionReady
            _ = context.session.generation
            if unavailableModelHost != nil { modelCatalogNeedsRefresh = true }
            _ = thread.model
            _ = context.display.effective
            _ = thread.readFailure
            _ = questions.batches
            _ = approvals.inFlight
            _ = approvals.refreshing
            _ = acpPermissions.inFlight
            _ = acpPermissions.refreshing
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, !self.closed else { return }
                self.threadChanged()
                self.follow()
            }
        }
    }

    private func threadChanged() {
        let previous = questions.missingBodies
        questions.reconcile()
        if previous != questions.missingBodies { hydrateQuestionBodies(questions.missingBodies) }
        transcript.project(verbosity: context.display.effective, phoneLevelChanges: context.display.phoneLevelChanges)
        saveConversation()
        guard let model = thread.model else { return }
        if tasks?.threadId != model.threadId {
            tasks?.dispose()
            tasks = TasksStore(
                hub: context.session, ref: ref, threadId: model.threadId, clock: context.session.clock)
        }
        if madeNotes { notes.sync() }
        visit?.conversationLoaded(lastTurnEndedAt: model.lastTurnEndedAt)
        let next = Self.attention(
            model, questions: questions, approvals: approvals, acpPermissions: acpPermissions)
        if next != attention { attention = next }
    }

    /// A pending question must be answerable even when its row is far from the viewport.
    private func hydrateQuestionBodies(_ positions: [ThreadItemPosition]) {
        questionBodyRead?.cancel()
        questionBodyRead = nil
        guard !positions.isEmpty else { return }
        questionBodyRead = Task { [thread, clock = context.session.clock] in
            var failures = 0
            while !Task.isCancelled {
                do {
                    try await thread.hydrateBodies(at: positions)
                    return
                } catch {
                    failures += 1
                    do { try await clock.sleep(for: RetryBackoff.delay(afterFailures: failures)) } catch { return }
                }
            }
        }
    }

    private static func attention(
        _ model: ThreadModel, questions: QuestionStore, approvals: ApprovalStore, acpPermissions: AcpPermissionStore
    ) -> SessionAttention {
        if model.runningTurnId == nil, model.turns.last?.error != nil { return .failed }
        if questions.hasPending { return .question }
        if !approvals.pending.isEmpty || !acpPermissions.pending.isEmpty { return .approval }
        if model.waitingForReply { return .awaitingAnswer }
        return .nothing
    }

    // MARK: Driven by the hub scope

    /// This session's conversation came to the front.
    func cameToFront(visit: SessionSeenVisit, openAtUnread: Bool) {
        self.visit?.leave()
        self.visit = visit
        beganReading()
        transcript.cameToFront(openAtUnread: openAtUnread)
        if let model = thread.model { visit.conversationLoaded(lastTurnEndedAt: model.lastTurnEndedAt) }
    }

    /// This session's conversation left the front.
    func leftFront() {
        visit?.leave()
        visit = nil
        transcript.leftFront()
    }

    /// The person opened the transcript, including a delegate opened from
    /// Session details. Merely observing a Needs-you card never saves a chat.
    public func beganReading() {
        openedForReading = true
        let cache = context.cache, access = context.cacheAccess
        Task { [ref] in await cache.visit(ref, for: access) }
        saveConversation()
    }

    private func saveConversation(forcing: Bool = false) {
        guard openedForReading, !deleted else { return }
        // A suspended hub has already flushed its copies: a later thread
        // change must not start a write behind a cold reader.
        if savingStopped, !forcing { return }
        let cache = context.cache, access = context.cacheAccess
        if thread.readFailure?.targetDeleted == true {
            checkpointWrite?.cancel()
            lastCheckpoint = nil
            checkpointWrite = Task { [ref] in await cache.forget(ref, for: access) }
            return
        }
        guard var record = thread.conversationCheckpoint else { return }
        record.takeTitle(from: boardRow)
        guard record != lastCheckpoint else { return }
        lastCheckpoint = record
        checkpointWrite?.cancel()
        let write = cache.schedule(record, for: access)
        checkpointWrite = Task { [weak self] in
            let saved = await write.value
            if !saved, !Task.isCancelled, self?.lastCheckpoint == record { self?.lastCheckpoint = nil }
        }
    }

    /// The hub suspended and flushed this scope's copy; automatic saves wait
    /// until the hub resumes, while an explicit flush still saves.
    func suspendSaving() {
        savingStopped = true
    }

    func resumeSaving() {
        savingStopped = false
    }

    func finishSavingConversation() async {
        saveConversation(forcing: true)
        // Another read can supersede a save while the app is going to the
        // background. A cold reader needs the last accepted write to be durable.
        while let write = checkpointWrite {
            await write.value
            if write == checkpointWrite { return }
        }
    }

    func deletedFromHub() {
        deleted = true
        checkpointRead?.cancel()
        questionBodyRead?.cancel()
        checkpointWrite?.cancel()
        lastCheckpoint = nil
    }

    /// The last holder let go: every store stops, and the thread's
    /// subscription is released.
    func close() {
        guard !closed else { return }
        composer.flushDraft()
        saveConversation(forcing: true)
        closed = true
        checkpointRead?.cancel()
        questionBodyRead?.cancel()
        leftFront()
        context.mutations.detach(ref)
        approvals.dispose()
        acpPermissions.dispose()
        tasks?.dispose()
        for store in jobOutputs.values { store.close() }
        jobOutputs.removeAll()
        if madeActivity { activity.dispose() }
        if madeDelegates { delegates.dispose() }
        if madeNotes { notes.dispose() }
        if madePresentation { presentation.close() }
        threadHandle.release()
    }
}

/// What a session scope takes from its hub scope.
@MainActor
struct SessionScopeContext {
    /// What the hub in use is called now.
    let hubName: @MainActor () -> String
    let session: HubSession
    let display: TranscriptDisplayStore
    let threads: ThreadStores
    let mutations: MutationRuntime
    let forks: UnansweredForks
    let persistence: any Persistence
    let cache: ConversationCache
    let cacheAccess: ConversationCache.Access
    let open: @MainActor (String) -> SessionScopeHandle?
    let reach: @MainActor () -> HubReach
    let boardRow: @MainActor (String) -> BoardRow?
    let hostSource: @MainActor (String) -> Source?
    /// The source IDs the hub's navigation manifest lists.
    let listedHosts: @MainActor () -> [String]
    let imageData: @MainActor (String) async throws -> Data
}

/// One holder's share of a session scope. The share is given up by
/// `release()`, or when the handle itself is dropped, so a view that keeps
/// its handle in `@State` needs no cleanup of its own.
@MainActor
public final class SessionScopeHandle {
    public let scope: SessionScope
    private var onRelease: (@MainActor () -> Void)?

    init(scope: SessionScope, onRelease: @escaping @MainActor () -> Void) {
        self.scope = scope
        self.onRelease = onRelease
    }

    /// Gives up this holder's share. Later calls do nothing.
    public func release() {
        let release = onRelease
        onRelease = nil
        release?()
    }

    isolated deinit {
        onRelease?()
    }
}
