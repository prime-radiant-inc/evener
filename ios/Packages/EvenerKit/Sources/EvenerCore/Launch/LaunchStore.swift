import AppWire
import AppWireTypes
import Foundation
import Observation
import Synchronization

/// What the person put in the New session form, as the device saves it.
public struct LaunchDraft: Codable, Hashable, Sendable {
    public var source: String
    public var cwd: String
    public var prompt: String
    /// The first message's attachments, already encoded as input items.
    public var attachments: [InputItem]
    public var model: LaunchModelChoice?
    public var reasoning: String
    public var accessMode: AccessMode?
    public var harness: String?
    public var manager: Bool?
    public var projectManager: Bool? = nil
    public var enabledPlugins: [String]?
    public var catalog: [CatalogSelection]?
    var promptMentions: [InputMention]? = nil
    var promptAnchors: [ComposerAttachmentAnchor]? = nil
    var nextPromptMarker: Int? = nil
    var advanced: [SavedLaunchOptions]?
}

/// The draft as stored: the form, whether a start of exactly this form may
/// exist, and the idempotency key that start went out with. The stored
/// record carries no attachments; `attachmentsID` names the attachment
/// record saved with it, nil when there was none.
struct SavedLaunchDraft: Codable, Hashable, Sendable {
    var draft: LaunchDraft
    var unconfirmed: Bool
    var clientMutationId: String?
    var attachmentsID: String? = nil
    var receivedShares: Set<UUID>? = nil
    /// A share supplied the first message before the fresh form opened.
    var needsInitialPlacement: Bool? = nil
    // An imported batch and its receipt must commit as one record. The next
    // ordinary edit returns these bytes to the normal attachment record.
    var importedAttachments: [ComposerAttachment]? = nil
}

/// The first message's attachments as stored, apart from the text so that
/// typing never rewrites their bytes. A new `id` marks every change.
struct SavedLaunchAttachments: Codable, Hashable, Sendable {
    var id: String
    var attachments: [ComposerAttachment]
}

/// Why the form's last start, or the draft it reopened with, needs the
/// person's attention. The hub's own message rides along where it sent one,
/// and so does its diagnostic of a harness that failed to launch, with the
/// hub's rendering of it.
public enum LaunchProblem: Hashable, Sendable {
    /// The hub refused the start before any session existed. The input is
    /// kept and Start works again.
    case notStarted(hubMessage: String, diagnostic: HarnessDiagnostic? = nil, diagnosticText: String? = nil)
    /// The start went out and nobody knows whether it ran. When `retrySafe`,
    /// Start sends it again under the same key, which the hub recognizes, so
    /// it cannot make a second session. Otherwise Start holds this draft
    /// until it changes.
    case uncertain(
        hubMessage: String?, retrySafe: Bool, diagnostic: HarnessDiagnostic? = nil, diagnosticText: String? = nil)
    /// The draft reopened with a start from an earlier run that was never
    /// confirmed and cannot be retried safely.
    case earlierUnconfirmed
    /// The session started, but this device could not clear the draft, so
    /// the draft stays, held, rather than be started twice.
    case createdButDraftKept

    /// The same problem without the harness diagnostic, which describes the
    /// host and harness the start used. Other problems carry none.
    var withoutDiagnostic: LaunchProblem {
        switch self {
        case .notStarted(let hubMessage, _, _):
            .notStarted(hubMessage: hubMessage)
        case .uncertain(let hubMessage, let retrySafe, _, _):
            .uncertain(hubMessage: hubMessage, retrySafe: retrySafe)
        case .earlierUnconfirmed, .createdButDraftKept:
            self
        }
    }
}

/// The device's draft storage failed.
public enum LaunchStorageProblem: Hashable, Sendable {
    /// The saved draft could not be read. Nothing is edited or started until
    /// `retryStorage()` reads it.
    case cannotLoad
    /// The form could not be saved. A start waits until it can be.
    case cannotSave
}

/// How a call to `start()` ended.
public enum LaunchOutcome: Hashable, Sendable {
    /// The session exists. Open it at `thread.evener.ref`.
    case created(WireThread)
    /// Nothing was sent: the form cannot start as it stands.
    case blocked
    /// The hub refused or the outcome is unknown; `LaunchStore.problem` says
    /// which.
    case failed
    /// The connection or the store moved on while the start was out; the
    /// store already says what that means for the draft.
    case obsolete
}

/// What a new session may supervise when it starts as a Manager. The three
/// choices are exclusive; Off is every fresh session's start.
public enum ManagerChoice: Hashable, Sendable {
    case off
    case allProjects
    case thisProject
}

/// The New session form for one hub: where a session runs, which agent runs
/// it, the first message, and the start itself.
///
/// One store per hub, outliving the sheet: a start keeps running after the
/// sheet closes and must land somewhere that can clear its draft. Everything
/// the person types is saved before it is sent. A start goes out under an
/// idempotency key when the hub and the chosen host honor one; the key is
/// saved with the draft first, reused only while the draft is exactly what
/// it was sent with, and voided by any edit. Answers for a host or project
/// the form has left are dropped.
///
/// `run()` keeps the store current while the form shows: it follows the
/// connection, the hub's announcements and its host list.
@MainActor
@Observable
public final class LaunchStore {
    /// Encodes the first message's text and the staged attachments' input
    /// items.
    public typealias FirstMessageEncoder = @MainActor (_ text: String, _ attachments: [InputItem]) -> [InputItem]

    @ObservationIgnored private let session: HubSession
    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let draftWrites = DraftWriter()
    @ObservationIgnored private let encodeFirstMessage: @MainActor (ComposerDraft) -> [InputItem]
    @ObservationIgnored private let memory: LaunchMemory
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let draftKey: String
    @ObservationIgnored private let attachmentsKey: String

    // MARK: Form

    /// The host the session starts on: `LaunchHost.local` or a host's name.
    public private(set) var source = LaunchHost.local
    public private(set) var cwd = ""
    public private(set) var prompt = ""
    private var inlineSelections: [InputMention]?
    private var stagedAnchors: [ComposerAttachmentAnchor]?
    private var nextPromptMarker: Int?
    public var promptMentions: [InputMention] { inlineSelections ?? [] }
    public var promptAttachmentAnchors: [ComposerAttachmentAnchor] { stagedAnchors ?? [] }
    public private(set) var harness = ""
    public private(set) var manager = false
    public private(set) var projectManager = false
    /// The Manager control's choice: Off, all projects reachable from this
    /// hub, or only this project.
    public var managerChoice: ManagerChoice {
        guard manager else { return .off }
        return projectManager ? .thisProject : .allProjects
    }
    /// Whether this launch can start a Manager. A known foreign harness
    /// cannot start one, though the remembered Manager choice stays in the
    /// draft for switching back to a native harness.
    public var startsAsManager: Bool { manager && !knownForeignHarness }
    /// Whether this launch will start a Manager scoped to its project.
    public var startsAsProjectManager: Bool { projectManager && startsAsManager }
    public private(set) var enabledPlugins: [String]?
    public private(set) var selections: [CatalogSelection] = []
    private var harnessAnswer: (host: String, descriptors: [HarnessDescriptor])?
    public var harnesses: [HarnessDescriptor] { harnessAnswer?.host == source ? harnessAnswer?.descriptors ?? [] : [] }
    public var usesEvenerHarness: Bool {
        harness.isEmpty || harness == "evener" || harnesses.contains { $0.id == harness && $0.kind == "evener" }
    }
    /// A harness the loaded descriptor list identifies as foreign — an
    /// installed ACP harness. The native-option rules key on this, never on
    /// "not known native": before the list loads, a restored draft's harness
    /// id classifies nothing, so its saved native choices still start (the
    /// hub is the authority on what a foreign start may carry).
    public var knownForeignHarness: Bool {
        harnesses.contains { $0.id == harness && $0.kind != "evener" }
    }
    public var acceptsFiles: Bool {
        session.features.fileInput && harnesses.contains { $0.id == (harness.isEmpty ? "evener" : harness) && $0.fileInput }
    }
    /// Whether a staged attachment cannot ride a start as the form stands: a
    /// file on a harness without file input, or any attachment at all on an
    /// installed harness, which takes text only whatever its descriptor
    /// offers (the rule keys on the harness identity, as the phone's does).
    public var attachmentsUnsupported: Bool {
        (!acceptsFiles && stagedAttachments.contains { $0.kind == .file })
            || (knownForeignHarness && !stagedAttachments.isEmpty)
    }
    /// Whether a retained skill or command selection cannot ride a start as
    /// the form stands, whether selected as a chip or inserted inline: an
    /// installed harness takes text only, so the selection stays visible and
    /// removable while Start waits (the rule keys on the harness identity, as
    /// the attachment rule does).
    public var selectionsUnsupported: Bool {
        knownForeignHarness && !promptDraft.selections.isEmpty
    }
    /// A confinement the draft remembers that the chosen installed harness
    /// cannot honor: a real sandbox choice, not the no-sandbox "off". The
    /// hub refuses any launch override on a foreign harness, so dropping it
    /// would start unrestricted without anyone choosing that; instead Start
    /// holds until the Access choice is cleared.
    public var heldHarnessConfinement: AccessMode? {
        guard knownForeignHarness, let mode = accessMode else { return nil }
        let value = mode.rawValue.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return value.isEmpty || value == "off" ? nil : mode
    }
    /// The first message's attachments as the composer stages them, with
    /// the markers the prompt's anchors name.
    public private(set) var stagedAttachments: [ComposerAttachment] = []
    public private(set) var preparingAttachments = 0
    @ObservationIgnored private var preparation: Task<Void, any Error>?
    @ObservationIgnored private var attachmentDraft = UUID()
    /// The staged attachments as the input items they go out as.
    public var attachments: [InputItem] { ComposerInput.build(text: "", attachments: stagedAttachments) }
    /// The chosen model; nil is the hub's default.
    public private(set) var model: ModelDescriptor?
    /// The chosen effort; empty is the model's own default.
    public private(set) var reasoning = ""
    /// The chosen access mode; nil leaves it to the hub's default.
    public private(set) var accessMode: AccessMode?
    private var advancedDrafts: [SavedLaunchOptions] = []
    private var advancedRevision = 0

    public var advancedScope: LaunchOptionScope {
        LaunchOptionScope(host: source, directory: trimmed(cwd), harness: harness.isEmpty ? "evener" : harness, revision: advancedRevision)
    }
    public var advancedSettings: HostSettings { HostSettings(session: session, host: source) }
    private var advancedLayer: LaunchConfigLayer? {
        if harness != "evener", !harness.isEmpty, harnesses.contains(where: { $0.id == harness && $0.kind != "evener" }) { return nil }
        return advancedDrafts.first { $0.host == source && $0.harness == advancedScope.harness }?.layer
    }
    public var advancedValues: [String: JSONValue] { advancedLayer?.optionValues ?? [:] }
    public var hasAdvancedOptions: Bool { !advancedDrafts.isEmpty }

    func saveAdvancedLayer(_ layer: LaunchConfigLayer?) throws {
        guard editable, !retired else { throw LaunchOptionError.unavailable }
        let owner = advancedScope
        update {
            if advancedLayer == layer { return }
            advancedDrafts.removeAll { $0.host == owner.host && $0.harness == owner.harness }
            if let layer { advancedDrafts.append(SavedLaunchOptions(host: owner.host, harness: owner.harness, layer: layer)) }
        }
        if storageProblem != nil { throw LaunchOptionError.storage }
    }
    /// What moved when the host last changed, until a project is chosen.
    public private(set) var hostMove: HostMoveNote?
    /// A host change is still asking the new host about the project, so the
    /// project may be the old host's.
    public private(set) var movingHost = false

    // MARK: What the hub said

    /// The chosen host's recent projects, newest first.
    public private(set) var projects: [String] = []
    /// The last read of recent projects failed; cleared when one succeeds.
    public private(set) var projectsFailed = false
    /// Models, recents, and provider diagnostics belong to the same host and project.
    public private(set) var modelCatalog = ModelListResponse()
    public var models: [ModelDescriptor] { modelCatalog.data }
    /// The last read of models failed; cleared when one succeeds.
    public private(set) var modelsFailed = false
    public private(set) var loadingModels = false
    /// The hub's hosts other than its own machine, removed ones left out; nil
    /// until the hub has listed them. A failed read keeps the last list.
    public private(set) var hosts: [HostRow]?
    /// The browser's current folder on the chosen host; nil before browsing
    /// and once the form has moved to another host.
    public var folderListing: FolderListing? {
        guard let folderAnswer, folderAnswer.host == source else { return nil }
        return folderAnswer.listing
    }

    // MARK: Start

    public private(set) var submitting = false
    public private(set) var problem: LaunchProblem?
    /// A start of exactly this draft went out and was never confirmed.
    public private(set) var unconfirmedCreation = false
    /// Starts on the chosen host carry an idempotency key.
    public var supportsStartIdempotency: Bool {
        guard !retired, session.features.threadStartIdempotency else { return false }
        if LaunchHost.isLocal(source) { return true }
        return sourcesGeneration == session.generation && sources?.first { $0.id == source }?.threadStartIdempotency == true
    }
    public private(set) var storageLoaded = false
    public private(set) var storageProblem: LaunchStorageProblem?
    /// The hub was removed: nothing this store does lands or starts again.
    public private(set) var retired = false

    // MARK: Internal state

    private struct Place: Hashable {
        var source: String
        var cwd: String
        var harness: String
    }

    private struct PlaceAnswer<Value: Hashable>: Hashable {
        var place: Place
        var value: Value
    }

    /// Bumped by every new connection and by retiring, so answers from the
    /// old one are obsolete.
    private var connection = 0
    private var boundGeneration: Int?
    /// Bumped by every model read and every move, so only the newest read lands.
    private var catalog = 0
    private var refreshingModels = false
    /// The place the models on screen were read for.
    private var loadedContext: Place?
    /// A refreshed model list was announced while a load or a start was out.
    private var refreshAfterSettle = false
    private var creationRequested = false
    /// Bumped whenever the form moves, so a host change whose answers arrive
    /// after the form moved again drops them.
    private var placement = 0
    /// Bumped by every host change and every move, so only the newest host
    /// change says when it has finished placing the project.
    private var hostMoves = 0
    /// The draft as it was when its start became unconfirmed; moved along
    /// only by the host's own fill-ins, never by the person's edits.
    private var unconfirmedContent: LaunchDraft?
    private var sources: [Source]?
    private var sourcesGeneration: Int?
    private var clientMutationId: String?
    private var lastStartBlocked = false
    /// The latest queued or saved snapshot. Explicit handoffs flush before comparing.
    private var lastSnapshot: SavedLaunchDraft?
    private var receivedShares: Set<UUID>?
    private var needsInitialPlacement = false
    /// The attachment record on the device, as this store last read or
    /// wrote it.
    @ObservationIgnored private nonisolated let savedAttachments = Mutex<SavedLaunchAttachments?>(nil)
    /// The form opened empty with nothing remembered: it takes the host's
    /// most recent project when the hub lists one, unless a project is
    /// chosen first.
    private var takesRecentProject = false
    private var defaultsAnswer: PlaceAnswer<LaunchConfigLayer?>?
    private var branchAnswer: PlaceAnswer<String?>?
    private var folderAnswer: (host: String, listing: FolderListing)?
    private var factsPlace: Place?
    private var defaultsRead = 0
    private var branchRead = 0
    private var folderRead = 0

    /// The form for `session`'s hub, with its saved draft read from
    /// `persistence`. The first message goes out as the composer encodes a
    /// later one (`ComposerInput.build`), once, at Start. The host list is
    /// polled on `clock`, the session's own by default.
    public convenience init(session: HubSession, persistence: any Persistence, clock: (any SessionClock)? = nil) {
        self.init(
            session: session,
            persistence: persistence,
            encode: Self.composerInput,
            clock: clock
        )
    }

    /// The form as above, with the first message encoded by
    /// `encodeFirstMessage` from the prompt and the staged attachments'
    /// input items.
    public convenience init(
        session: HubSession,
        persistence: any Persistence,
        encodeFirstMessage: @escaping FirstMessageEncoder,
        clock: (any SessionClock)? = nil
    ) {
        self.init(
            session: session,
            persistence: persistence,
            encode: { draft in
                let encoded = Self.composerInput(draft)
                let text = encoded.first { $0.type == InputItemTypeValue.text }
                let hasInlineContent = !draft.mentions.isEmpty || draft.stagedAnchors != nil
                let prompt = hasInlineContent ? (text?.text ?? "") : draft.text
                var input = encodeFirstMessage(prompt, ComposerInput.build(text: "", attachments: draft.attachments))
                if let text, let index = input.firstIndex(where: { $0.type == InputItemTypeValue.text && $0.text == prompt }) {
                    input[index].mentions = text.mentions
                }
                return input + CatalogSelection.inputs(draft.selections)
            },
            clock: clock
        )
    }

    private init(
        session: HubSession,
        persistence: any Persistence,
        encode: @escaping @MainActor (ComposerDraft) -> [InputItem],
        clock: (any SessionClock)?
    ) {
        self.session = session
        self.persistence = persistence
        encodeFirstMessage = encode
        self.clock = clock ?? session.clock
        draftKey = Self.draftKey(hubID: session.hub.id)
        attachmentsKey = Self.attachmentsKey(hubID: session.hub.id)
        memory = LaunchMemory(hubID: session.hub.id, persistence: persistence)
        restoreDraft()
    }

    static func draftKey(hubID: UUID) -> String {
        "launch.draft.\(hubID.uuidString.lowercased())"
    }

    static func attachmentsKey(hubID: UUID) -> String {
        "launch.draft-attachments.\(hubID.uuidString.lowercased())"
    }

    /// Deletes everything this device keeps about starting sessions on the
    /// hub `hubID`: its draft, the draft's attachments, and the setup the
    /// newest start used. For a hub being removed; retire its store first,
    /// so nothing saves the draft back.
    public static func forget(hubID: UUID, persistence: any Persistence) throws {
        try persistence.remove(forKey: draftKey(hubID: hubID))
        try persistence.remove(forKey: attachmentsKey(hubID: hubID))
        try persistence.remove(forKey: LaunchMemory.key(hubID: hubID))
    }

    // MARK: Derived facts

    public var isReady: Bool {
        if case .ready = session.connectionState { return true }
        return false
    }

    /// Host appears on the form only when the hub has a host besides its own
    /// machine.
    public var offersHostChoice: Bool { !(hosts ?? []).isEmpty }

    public var hostReach: HostReach { HostReach(host: source, rows: hosts) }

    /// The efforts the chosen model offers, in the hub's order.
    public var efforts: [String] { model?.reasoningEffortLevels ?? [] }

    /// The hub's resolved launch settings for the chosen host and project
    /// (their `effective` layer): what model, effort and access fall back to
    /// when the form leaves them alone. Nil before the hub answers for this
    /// place and after it could not.
    public var launchDefaults: LaunchConfigLayer? {
        guard let answer = defaultsAnswer, answer.place == currentPlace else { return nil }
        return answer.value
    }

    /// The project's current branch; nil outside a repository, before the
    /// hub answers for this place, and after it could not.
    public var branch: String? {
        guard let answer = branchAnswer, answer.place == currentPlace else { return nil }
        return answer.value
    }

    /// The access mode the form can name: the chosen one, else the hub's
    /// default once known.
    public var knownAccessMode: AccessMode? {
        AccessMode.known(chosen: accessMode, hubDefaults: launchDefaults)
    }

    /// A start of this very draft may already exist and cannot be retried
    /// safely, so starting it again could make a second session. Changing the
    /// draft makes it a new start.
    public var startMayRepeat: Bool {
        guard unconfirmedCreation, isUnconfirmedDraft() else { return false }
        if clientMutationId != nil, supportsStartIdempotency, !lastStartBlocked { return false }
        return true
    }

    /// Why Start is disabled, or nil when it is enabled.
    public var startBlockReason: StartBlock? {
        startBlock(StartGateInput(
            ready: isReady,
            busy: !storageLoaded || submitting || loadingModels || movingHost || awaitingModelList
                || attachmentsUnsupported || selectionsUnsupported || preparingAttachments > 0,
            cwd: cwd,
            hasFirstMessage: hasFirstMessage,
            reach: hostReach,
            unconfirmedModel: !knownForeignHarness && modelsFailed ? model : nil,
            startMayRepeat: startMayRepeat,
            acpConfinement: heldHarnessConfinement
        ))
    }

    /// A chosen model starts only once the place's model list confirms it
    /// (`start()` refuses before then). Until that list loads, or fails and
    /// says so, Start waits for it.
    private var awaitingModelList: Bool {
        !knownForeignHarness && model != nil && loadedContext != currentPlace && !modelsFailed
    }

    private var hasFirstMessage: Bool { !trimmed(prompt).isEmpty || !stagedAttachments.isEmpty || !selections.isEmpty }

    /// Edits land only on a draft that was read, and never while its start
    /// is out.
    private var editable: Bool { storageLoaded && !submitting }

    private var currentPlace: Place { Place(source: source, cwd: trimmed(cwd), harness: harness) }

    // MARK: Running

    /// Keeps the form current while it shows: binds each new connection and
    /// reads the host's projects and models, follows the hub's model and
    /// launch announcements, and reads the host list every two seconds.
    /// Returns when cancelled. A start in flight is not part of this and
    /// keeps going.
    public func run() async {
        await withDiscardingTaskGroup { group in
            group.addTask { await self.followConnection() }
            group.addTask { await self.followAnnouncements() }
            group.addTask { await self.pollHosts() }
        }
    }

    private func followConnection() async {
        for await generation in session.generations() {
            if generation != boundGeneration {
                boundGeneration = generation
                bind()
            }
            readPlaceFacts(defaults: true, branch: true)
            await withDiscardingTaskGroup { group in
                group.addTask { await self.loadMetadata() }
                group.addTask { await self.loadModels(refresh: true) }
            }
        }
    }

    private func followAnnouncements() async {
        for await event in await session.notifications() {
            switch event {
            case .notification(let notification):
                if notification.method == WireNotification<EvenerAuthUpdatedParams>.evenerAuthUpdated.name {
                    Task { await self.refreshModels() }
                } else if notification.method == WireNotification<EvenerLaunchUpdatedParams>.evenerLaunchUpdated.name {
                    readPlaceFacts(defaults: true, branch: false)
                }
            case .missed:
                Task { await self.refreshModels() }
                readPlaceFacts(defaults: true, branch: false)
            case .connected:
                break
            }
        }
    }

    /// No host lifecycle notification exists, so the list is read on a timer.
    private func pollHosts() async {
        while !Task.isCancelled {
            if let response = try? await session.call(.evenerHostList, NoParams()) {
                hosts = response.hosts.filter { !$0.removed }
            }
            do {
                try await clock.sleep(for: .seconds(2))
            } catch {
                return
            }
        }
    }

    /// A new connection: everything in flight on the old one is obsolete, and
    /// a start that was out is now uncertain.
    private func bind() {
        let uncertainCreation = submitting && creationRequested
        creationRequested = false
        connection += 1
        refreshingModels = false
        loadedContext = nil
        catalog += 1
        hostMoves += 1
        let next: LaunchProblem? = uncertainCreation
            ? .uncertain(hubMessage: nil, retrySafe: clientMutationId != nil && !lastStartBlocked)
            : reconciledRetryProblem()
        update {
            movingHost = false
            projects = []
            modelCatalog = ModelListResponse()
            loadingModels = false
            submitting = false
            if let next { problem = next }
        }
    }

    /// The hub was removed: nothing in flight lands, nothing is saved, and
    /// nothing starts again.
    public func retire() {
        flushDraft()
        retired = true
        invalidateAttachmentPicks()
        bind()
    }

    /// The hub's manifest sources, which say whether each remote host honors
    /// an idempotent start; nil until the manifest is read.
    public func setSources(_ next: [Source]?) {
        guard next != sources || sourcesGeneration != session.generation else { return }
        sources = next
        sourcesGeneration = session.generation
        if let next = reconciledRetryProblem() { problem = next }
    }

    /// The problem an uncertain draft shows once it is known whether its key
    /// can be reused; nil leaves the problem as it is.
    private func reconciledRetryProblem() -> LaunchProblem? {
        guard unconfirmedCreation, isUnconfirmedDraft(), !lastStartBlocked else { return nil }
        if clientMutationId != nil, supportsStartIdempotency {
            // A sources refresh and a reconnect (bind) both keep whatever the start
            // reported. A retry-safe start reports a hub message; a start that
            // reported a diagnostic is blocked and never reaches this branch.
            if case .uncertain(let hubMessage, _, let diagnostic, let diagnosticText) = problem {
                return .uncertain(
                    hubMessage: hubMessage, retrySafe: true, diagnostic: diagnostic, diagnosticText: diagnosticText)
            }
            return .uncertain(hubMessage: nil, retrySafe: true)
        }
        guard LaunchHost.isLocal(source) || sources != nil else { return nil }
        if problem == .uncertain(hubMessage: nil, retrySafe: true) {
            return .earlierUnconfirmed
        }
        // The start reported its own failure, so the problem keeps that detail
        // and only stops promising a safe retry.
        if case .uncertain(let hubMessage, true, let diagnostic, let diagnosticText) = problem {
            return .uncertain(
                hubMessage: hubMessage, retrySafe: false, diagnostic: diagnostic, diagnosticText: diagnosticText)
        }
        return nil
    }

    // MARK: Opening

    /// A fresh form takes this hub's remembered setup or its most recent project.
    /// A share can supply the first message before the form first opens.
    public func open() async {
        guard storageLoaded, !hasLaunchChoices, !hasFirstMessage || needsInitialPlacement else { return }
        if let setup = memory.lastSetup {
            await applySetup(setup)
            return
        }
        if let recent = projects.first {
            await setCwd(recent)
        } else {
            takesRecentProject = true
        }
    }

    private var hasLaunchChoices: Bool {
        source != LaunchHost.local || !trimmed(cwd).isEmpty || model != nil || !reasoning.isEmpty ||
            accessMode != nil || !harness.isEmpty || manager || enabledPlugins != nil || !advancedDrafts.isEmpty
    }

    // MARK: Editing

    private static func composerInput(_ draft: ComposerDraft) -> [InputItem] {
        ComposerInput.build(text: draft.text, attachments: draft.attachments, catalog: draft.selections,
                            mentions: draft.mentions, attachmentAnchors: draft.stagedAnchors)
    }

    private var promptDraft: ComposerDraft {
        let nextMarker = max(nextPromptMarker ?? 1, (stagedAttachments.map(\.marker).max() ?? 0) + 1)
        var draft = ComposerDraft(text: prompt, attachments: stagedAttachments, nextMarker: nextMarker)
        draft.inlineSelections = inlineSelections
        draft.stagedAnchors = stagedAnchors
        draft.catalog = selections
        return draft
    }

    private func adoptPrompt(_ draft: ComposerDraft) {
        prompt = draft.text
        inlineSelections = draft.inlineSelections
        stagedAnchors = draft.stagedAnchors
        nextPromptMarker = draft.nextMarker > 1 ? draft.nextMarker : nil
        stagedAttachments = draft.attachments
    }

    public func setPrompt(_ value: String, replacing edit: NSRange? = nil, typing: Bool = false) {
        guard editable else { return }
        var draft = promptDraft
        draft.replaceText(value, replacing: edit)
        update(background: typing) { adoptPrompt(draft) }
    }

    public func insertSelection(_ selection: CatalogSelection, replacing range: Range<String.Index>, with replacement: String) {
        guard editable else { return }
        var draft = promptDraft
        draft.insertSelection(selection, replacing: range, with: replacement)
        update { adoptPrompt(draft) }
    }

    public func removeAttachment(marker: Int) {
        guard editable, let item = stagedAttachments.first(where: { $0.marker == marker }) else { return }
        var draft = promptDraft
        draft.removeAttachment(item)
        update(background: true) { adoptPrompt(draft) }
    }

    func acceptShare(id: UUID, text: String, attachments incoming: [ComposerAttachment], pending: Set<UUID> = []) throws {
        if receivedShares?.contains(id) == true { return }
        guard editable, !retired, !unconfirmedCreation else { throw ComposerSubmitError.unavailable }
        var message = promptDraft
        try message.appendShare(text: text, attachments: incoming)
        var record = snapshot()
        record.draft = Self.textOnly(record.draft)
        record.draft.prompt = message.text
        record.draft.promptMentions = message.inlineSelections
        record.draft.promptAnchors = message.stagedAnchors
        record.draft.nextPromptMarker = message.nextMarker > 1 ? message.nextMarker : nil
        record.importedAttachments = message.attachments
        record.receivedShares = (receivedShares ?? []).intersection(pending).union([id])
        if !hasLaunchChoices && !hasFirstMessage { record.needsInitialPlacement = true }
        flushDraft()
        try persistence.save(record, forKey: draftKey)
        adoptPrompt(message)
        receivedShares = record.receivedShares
        needsInitialPlacement = record.needsInitialPlacement == true
        lastSnapshot = snapshot()
        storageProblem = nil
    }

    /// Registers the pick in tap order. Reading can outlive the sheet; an
    /// explicitly discarded draft can never receive a late pick.
    public func prepareAttachment(
        insertingAt selection: (@MainActor (String) -> Range<String.Index>)? = nil,
        didStage: (@MainActor (ComposerAttachment) -> Void)? = nil,
        _ read: @escaping @Sendable () async throws -> ComposerAttachment
    ) -> Task<Void, any Error> {
        let generation = attachmentDraft
        let previous = preparation
        preparingAttachments += 1
        let task = Task {
            defer {
                if generation == attachmentDraft {
                    preparingAttachments -= 1
                    if preparingAttachments == 0 { preparation = nil }
                }
            }
            _ = await previous?.result
            guard editable, !retired, attachmentDraft == generation else { throw CancellationError() }
            var attachment = try await read()
            guard editable, !retired, attachmentDraft == generation else { throw CancellationError() }
            var draft = promptDraft
            attachment.marker = draft.nextMarker
            draft.attachments.append(attachment)
            if let rejection = AttachmentLimits.capsRejection(draft.attachments.map { ($0.kind, $0.data.count) }) {
                throw ComposerSubmitError.attachments(rejection)
            }
            draft.nextMarker += 1
            if let selection { draft.insertAttachmentAnchor(attachment, at: selection(draft.text)) }
            update(background: true) { adoptPrompt(draft) }
            didStage?(attachment)
        }
        preparation = task
        return task
    }

    private func invalidateAttachmentPicks() {
        attachmentDraft = UUID()
        preparingAttachments = 0
        preparation = nil
    }

    /// Replaces the first message's attachments with the composer's staged
    /// ones, whose markers the prompt's anchors name.
    public func setStagedAttachments(_ attachments: [ComposerAttachment]) {
        guard editable else { return }
        update { stagedAttachments = attachments }
    }

    /// Replaces the first message's attachments with input items, staged as
    /// the composer stages them: an image item as an image, any other as a
    /// file, each under the marker its metadata names, else its position.
    public func setAttachments(_ items: [InputItem]) {
        setStagedAttachments(items.enumerated().map { index, item in
            ComposerAttachment(
                marker: item.metadata[InputItemTypeValue.markerMetadataKey].flatMap { Int($0) } ?? index + 1,
                kind: item.type == InputItemTypeValue.image ? .image : .file,
                mediaType: item.mediaType,
                data: item.data,
                name: item.name.isEmpty ? nil : item.name
            )
        })
    }

    /// Chooses a project. A different project drops the model list, the
    /// model, the effort and any answer still out for the old one.
    public func setCwd(_ value: String, refresh: Bool = true) async {
        guard editable else { return }
        if trimmed(value) == trimmed(cwd) {
            update {
                cwd = value
                hostMove = nil
            }
            if refresh { await loadModels() }
            return
        }
        _ = selectProject(value, on: source)
        if refresh { await loadModels() }
    }

    /// Places the draft on the project owner before opening the form.
    @discardableResult
    public func selectProject(_ value: String, on host: String) -> Bool {
        selectProject(value, on: host, background: false)
    }

    private func selectProject(_ value: String, on host: String, background: Bool) -> Bool {
        guard editable else { return false }
        if host == source, trimmed(value) == trimmed(cwd) { return true }
        let hostChanged = host != source
        movePlacement()
        loadedContext = nil
        catalog += 1
        refreshingModels = false
        update(background: background) {
            if hostChanged {
                problem = problem?.withoutDiagnostic
                source = host
                harnessAnswer = nil
                harness = ""
                enabledPlugins = nil
                projects = []
                projectsFailed = false
            }
            cwd = value
            hostMove = nil
            modelCatalog = ModelListResponse()
            model = nil
            reasoning = ""
            loadingModels = false
        }
        return true
    }

    /// Chooses a model from `models`, or the hub's default with nil. The
    /// effort stays when the new model offers it.
    public func selectModel(_ choice: ModelDescriptor?) {
        guard editable else { return }
        let picked = choice.flatMap { choice in models.first { LaunchModelChoice(choice).names($0) } }
        let kept = reasoning
        update {
            model = picked
            reasoning = picked?.reasoningEffortLevels.contains(kept) == true ? kept : ""
        }
    }

    /// Chooses an effort the chosen model offers; any other clears it.
    public func setReasoning(_ value: String) {
        guard editable else { return }
        update { reasoning = model?.reasoningEffortLevels.contains(value) == true ? value : "" }
    }

    /// Chooses an access mode, or the hub's default with nil.
    public func setAccessMode(_ mode: AccessMode?) {
        guard editable else { return }
        update { accessMode = mode }
    }

    public func loadHarnesses() async throws {
        let host = source
        let data = try await session.call(.evenerHarnessesList, onHost: host, HarnessListParams()).data
        if !Task.isCancelled, host == source { harnessAnswer = (host, data) }
    }

    public func selectHarness(_ id: String) async {
        guard editable, id != harness, id.isEmpty || harnesses.contains(where: { $0.id == id }) else { return }
        update {
            advancedRevision += 1
            problem = problem?.withoutDiagnostic
            harness = id
            model = nil
            reasoning = ""
            if !usesEvenerHarness { enabledPlugins = nil }
        }
        await loadModels(refresh: true)
    }

    /// Chooses whether the session starts as a Manager and what it may
    /// supervise. Each choice replaces the previous one.
    public func setManagerChoice(_ choice: ManagerChoice) {
        guard editable else { return }
        update {
            manager = choice != .off
            projectManager = choice == .thisProject
        }
    }

    public func selectPlugins(_ names: [String]?) {
        guard editable, usesEvenerHarness else { return }
        update { enabledPlugins = names }
    }

    public func slashCatalog() async throws -> [CatalogSelection] {
        guard usesEvenerHarness, !trimmed(cwd).isEmpty else { return [] }
        let params = SpawnSlashCatalogParams(cwd: trimmed(cwd), harness: harness, launchOverrides: launchOverrides)
        let result = try await session.call(.evenerSpawnSlashCatalog, onHost: source, params)
        return CatalogSelection.offered(skills: result.skills, commands: result.commands)
    }

    public func fileMatches(_ query: String) async throws -> [FileSearchItem] {
        guard !trimmed(cwd).isEmpty else { return [] }
        return try await session.call(.evenerFilesSearch, onHost: source, FilesSearchParams(cwd: trimmed(cwd), query: query, limit: 15))
            .items
    }

    public func toggleSelection(_ selection: CatalogSelection, updatingText text: String? = nil) {
        guard editable else { return }
        update {
            if let index = selections.firstIndex(of: selection) { selections.remove(at: index) }
            else { selections.append(selection) }
            if let text {
                var draft = promptDraft
                draft.replaceText(text)
                adoptPrompt(draft)
            }
        }
    }

    public func previewPlugins() async throws -> PluginPreviewResponse {
        try await session.call(.evenerPluginPreview, onHost: source, PluginPreviewParams(cwd: trimmed(cwd), launchOverrides: launchOverrides))
    }

    var launchOverrides: LaunchConfigLayer? {
        let selected = advancedLayer
        guard selected != nil || accessMode != nil || enabledPlugins != nil else { return nil }
        var layer = selected ?? LaunchConfigLayer()
        layer.sandbox = accessMode?.rawValue ?? ""
        layer.enabledPlugins = enabledPlugins
        return layer
    }

    /// Moves the form to another host. The project stays when the new host
    /// has it (or cannot say), else moves to that host's most recent project
    /// and says so in `hostMove`. Start waits while this is still asking.
    public func changeHost(_ host: String) async {
        guard editable, host != source else { return }
        let previousCwd = trimmed(cwd)
        let mine = movePlacement()
        let move = hostMoves
        loadedContext = nil
        catalog += 1
        refreshingModels = false
        update {
            problem = problem?.withoutDiagnostic
            source = host
            harnessAnswer = nil
            harness = ""
            enabledPlugins = nil
            hostMove = nil
            movingHost = !retired
            projects = []
            modelCatalog = ModelListResponse()
            loadingModels = false
        }
        if retired { return }
        let bound = connection
        async let exists = previousCwd.isEmpty ? nil : directoryExists(host: host, path: previousCwd)
        async let recent = (try? recentProjects(host: host)) ?? []
        let (projectExists, recentOnHost) = await (exists, recent)
        guard connection == bound else { return }
        update {
            if move == hostMoves { movingHost = false }
            if source == host { projects = recentOnHost }
        }
        // The form moved on while this host answered (a project chosen, a
        // setup applied, another host): its choice stands.
        guard mine == placement else { return }
        let moved = HostMove.toHost(cwd: previousCwd, projectExists: projectExists != false, recentOnHost: recentOnHost)
        update {
            cwd = moved.cwd
            hostMove = moved.note
        }
        await loadModels()
    }

    /// Puts a whole setup on the form, as the newest start remembered.
    public func applySetup(_ setup: LaunchSetup) async {
        guard editable else { return }
        let hostChanged = setup.host != source
        movePlacement()
        update {
            // A setup has no harness, so it always resets to the default (native)
            // harness, and a native start never carries a harness diagnostic.
            problem = problem?.withoutDiagnostic
            source = setup.host
            advancedDrafts = []
            harness = ""
            manager = false
            projectManager = false
            enabledPlugins = nil
            if hostChanged { projects = [] }
            cwd = setup.cwd
            hostMove = nil
            model = setup.model.map { ModelDescriptor(provider: $0.provider, model: $0.model) }
            reasoning = setup.effort
            accessMode = setup.accessMode
        }
        let load = beginModelLoad(refresh: true)
        await withDiscardingTaskGroup { group in
            if hostChanged { group.addTask { await self.loadMetadata() } }
            group.addTask { await self.finishModelLoad(load) }
        }
    }

    /// Cancel's delete: the saved draft goes and the form empties.
    public func discard() {
        guard editable else { return }
        do {
            try removeSavedDraft()
            emptyForm(save: false)
            lastSnapshot = snapshot()
        } catch {
            // The empty form saves over the draft instead, or says it couldn't.
            emptyForm(save: true)
        }
    }

    /// Saves the draft again after a failed save, or reads it again after a
    /// failed read.
    public func retryStorage() async {
        if storageLoaded {
            saveDraft()
        } else {
            restoreDraft()
            if storageLoaded { await loadModels(refresh: true) }
        }
    }

    // MARK: Reads

    /// Reads the chosen host's recent projects. Another host's never land.
    public func loadMetadata() async {
        guard !retired else { return }
        let generation = connection
        let host = source
        do {
            let recent = try await recentProjects(host: host)
            guard generation == connection, source == host else { return }
            update {
                projects = recent
                projectsFailed = false
            }
            if takesRecentProject, trimmed(cwd).isEmpty, let first = recent.first {
                takesRecentProject = false
                if selectProject(first, on: source, background: true) { await loadModels() }
            }
        } catch {
            // A read given up on, as when the sheet closes, did not fail.
            guard generation == connection, source == host, !(error is CancellationError) else { return }
            update { projectsFailed = true }
        }
    }

    /// Reads the model list for the chosen host and project, unless it is
    /// already on screen and `refresh` is false. The chosen model stays when
    /// the list still has it, and the effort when that model still offers it.
    public func loadModels(refresh: Bool = false) async {
        guard let load = beginModelLoad(refresh: refresh) else { return }
        await finishModelLoad(load)
    }

    private struct ModelLoad {
        var generation: Int
        var place: Place
        var selection: ModelDescriptor?
        var reasoning: String
    }

    /// The synchronous half of a model read: everything a later move must be
    /// able to supersede at once. Nil when the list on screen already answers.
    private func beginModelLoad(refresh: Bool) -> ModelLoad? {
        let place = currentPlace
        if !retired, loadedContext == place, !refresh { return nil }
        let load = ModelLoad(generation: catalog + 1, place: place, selection: model, reasoning: reasoning)
        loadedContext = nil
        catalog += 1
        refreshingModels = !retired && refresh
        update {
            modelCatalog = ModelListResponse()
            loadingModels = !retired
        }
        return retired ? nil : load
    }

    private func finishModelLoad(_ load: ModelLoad?) async {
        guard let load else { return }
        do {
            let result = try await readModels(at: load.place)
            if load.generation == catalog {
                loadedContext = load.place
                listModels(result, selection: load.selection, reasoning: load.reasoning)
            }
        } catch {
            // A read given up on, as when the sheet closes, did not fail; the
            // list stays unloaded, so the next load reads it.
            if load.generation == catalog, !(error is CancellationError) { update { modelsFailed = true } }
        }
        if load.generation == catalog {
            refreshingModels = false
            update { loadingModels = false }
            refreshIfAnnounced()
        }
    }

    /// Reads the loaded model list again after the hub announced a refreshed
    /// one, in place: the list stays on screen until the new one lands, and a
    /// failed read keeps it. One that arrives while a load or a start is out
    /// is read once that settles.
    public func refreshModels() async {
        if loadingModels || submitting {
            refreshAfterSettle = true
            return
        }
        let place = currentPlace
        guard !retired, loadedContext == place else { return }
        catalog += 1
        let generation = catalog
        guard let result = try? await readModels(at: place), generation == catalog else { return }
        if submitting {
            refreshAfterSettle = true
        } else {
            listModels(result, selection: model, reasoning: reasoning)
        }
    }

    private func refreshIfAnnounced() {
        guard refreshAfterSettle else { return }
        refreshAfterSettle = false
        Task { await self.refreshModels() }
    }

    private func readModels(at place: Place) async throws -> ModelListResponse {
        try await session.call(.modelList, onHost: place.source, ModelListParams(harness: place.harness, cwd: place.cwd))
    }

    /// Puts a model list read for the form's place on the form. The host
    /// filling in or clearing the model and effort is not the person editing:
    /// a draft whose start may exist stays that draft.
    private func listModels(_ result: ModelListResponse, selection: ModelDescriptor?, reasoning kept: String) {
        let listed = selection.flatMap { selection in result.data.first { LaunchModelChoice(selection).names($0) } }
        let apply = {
            self.modelCatalog = result
            self.model = listed
            self.reasoning = listed?.reasoningEffortLevels.contains(kept) == true ? kept : ""
            self.modelsFailed = false
        }
        if isUnconfirmedDraft() {
            apply()
            let after = draftFields()
            if after != unconfirmedContent {
                clientMutationId = nil
                lastStartBlocked = false
            }
            unconfirmedContent = after
            saveDraft()
        } else {
            update(apply)
        }
    }

    private func recentProjects(host: String) async throws -> [String] {
        try await session.call(.evenerProjectsRecent, onHost: host, ProjectsRecentParams()).data
    }

    /// Whether `host` has the directory; nil when it cannot say, which is
    /// not the same as absent.
    private func directoryExists(host: String, path: String) async -> Bool? {
        // Go declares no constant for path kinds; "dir" is the value the
        // hub's path validation checks a directory with, written inline in
        // cmd/evener-hub/internal/fspaths/app_paths.go:199.
        let params = PathValidateParams(path: path, kind: "dir")
        return try? await session.call(.evenerPathValidate, onHost: host, params).valid
    }

    /// Reads the hub's launch defaults and the branch for the form's place.
    /// An answer for a place the form has left never shows.
    private func readPlaceFacts(defaults: Bool, branch: Bool) {
        let place = currentPlace
        factsPlace = place
        guard !retired, isReady, !place.cwd.isEmpty else { return }
        if defaults {
            defaultsRead += 1
            let read = defaultsRead
            Task {
                let params = LaunchConfigResolveParams(cwd: place.cwd)
                let value = try? await self.session.call(.evenerLaunchResolve, onHost: place.source, params).effective
                if read == self.defaultsRead { self.defaultsAnswer = PlaceAnswer(place: place, value: value) }
            }
        }
        if branch {
            branchRead += 1
            let read = branchRead
            Task {
                let head = try? await self.session.call(.evenerGitHead, onHost: place.source, GitHeadParams(cwd: place.cwd)).head
                let value = head.flatMap { $0.isEmpty ? nil : $0 }
                if read == self.branchRead { self.branchAnswer = PlaceAnswer(place: place, value: value) }
            }
        }
    }

    // MARK: Folders

    /// Lists `dir` on the chosen host for the folder browser; empty is the
    /// host's home folder. Only the newest listing lands.
    public func browseFolder(_ dir: String) async {
        folderRead += 1
        let read = folderRead
        let host = source
        folderAnswer = (host, FolderListing(dir: dir))
        let params = PathsCompleteParams(prefix: FolderPaths.childrenPrefix(dir), limit: 100, includeFiles: false)
        do {
            let entries = try await session.call(.evenerPathsComplete, onHost: host, params).data
            guard read == folderRead else { return }
            folderAnswer = (host, FolderListing(dir: dir, folders: entries.map(FolderPaths.trimmingTrailingSlashes)))
        } catch {
            guard read == folderRead else { return }
            folderAnswer = (host, FolderListing(dir: dir, failed: true))
        }
    }

    /// Makes a folder named `name` in the browser's folder on the chosen
    /// host and browses into it, unless the form has moved to another host
    /// meanwhile. Returns the hub's path for it. The hub makes only absolute
    /// paths or ones under `~/`, so a folder made in the home folder goes
    /// under `~/`. A name `FolderPaths.folderNameProblem` refuses throws
    /// that `FolderNameProblem` and asks the hub nothing.
    @discardableResult
    public func createFolder(named name: String) async throws -> String {
        if let problem = FolderPaths.folderNameProblem(name) { throw problem }
        let name = trimmed(name)
        let host = source
        let dir = folderListing?.dir ?? ""
        let parent = dir.isEmpty ? "~/" : FolderPaths.childrenPrefix(dir)
        let made = try await session.call(.evenerDirsCreate, onHost: host, DirsCreateParams(path: parent + name)).path
        if source == host { await browseFolder(made) }
        return made
    }

    // MARK: Starting

    /// Starts a session from the form. Run it in a task of its own: it keeps
    /// going when the sheet closes, and lands here. Nothing goes out while
    /// the connection is away: a start queued then would reach the hub on the
    /// next connection, after that connection had written it off as obsolete.
    public func start() async -> LaunchOutcome {
        let generation = connection
        guard isReady, !retired, !submitting, !startMayRepeat, !movingHost, !refreshingModels,
              !trimmed(cwd).isEmpty, hasFirstMessage, storageLoaded, !attachmentsUnsupported,
              !selectionsUnsupported, preparingAttachments == 0,
              heldHarnessConfinement == nil, model == nil || knownForeignHarness || loadedContext == currentPlace
        else { return .blocked }
        // The hub refuses a foreign harness start that carries any native
        // launch option (prepareLocalSpawn), so an installed harness starts
        // with only the host, harness, project and prompt: a draft that
        // still remembers native choices sends none of them.
        let acpHarness = knownForeignHarness
        let setup = startedSetup()
        let reasoningEffort = model?.reasoningEffortLevels.contains(reasoning) == true ? reasoning : ""
        var params = ThreadStartParams(
            harness: harness,
            source: LaunchHost.isLocal(source) ? "" : source,
            cwd: trimmed(cwd),
            input: encodeFirstMessage(promptDraft),
            modelProvider: acpHarness ? "" : model?.provider ?? "",
            model: acpHarness ? "" : model?.model ?? "",
            reasoningEffort: acpHarness ? "" : reasoningEffort,
            launchOverrides: acpHarness ? nil : launchOverrides,
            manager: startsAsManager,
            projectManager: startsAsProjectManager
        )
        update {
            submitting = true
            problem = nil
        }
        defer {
            if generation == connection {
                update { submitting = false }
                refreshIfAnnounced()
            }
        }
        creationRequested = false

        let currentContent = draftFields()
        var retryID: String?
        if supportsStartIdempotency {
            retryID = clientMutationId != nil && unconfirmedContent == currentContent
                ? clientMutationId
                : ClientMutationID.make()
        }
        let previouslyUnconfirmed = unconfirmedCreation
        let previousContent = unconfirmedContent
        let previousID = clientMutationId
        let previousBlocked = lastStartBlocked
        // A key is kept only while the start it went out with is unconfirmed.
        let retriesUnconfirmed = retryID != nil && retryID == previousID
        // Recorded before the save, which marks the saved draft unconfirmed
        // only while its content is what this start sends.
        unconfirmedContent = currentContent
        clientMutationId = retryID
        lastStartBlocked = false
        unconfirmedCreation = true
        if !saveDraft() {
            unconfirmedContent = previousContent
            clientMutationId = previousID
            lastStartBlocked = previousBlocked
            unconfirmedCreation = previouslyUnconfirmed
            return .blocked
        }
        params.clientMutationId = retryID ?? ""
        creationRequested = true

        let response: ThreadStartResponse
        do {
            response = try await session.call(.threadStart, params, timeout: .seconds(180))
        } catch {
            if generation != connection { return .obsolete }
            let wire = error as? WireCallError
            // The hub says it refused the start before any session existed:
            // the draft is not one that may have started. A hub that could not
            // reach the host speaks only for this press: an earlier unconfirmed
            // one may have started there, so its key stays.
            let leavesEarlierUnconfirmed = retriesUnconfirmed
                && wire?.evenerErrorInfo == ErrorInfo.sessionUnavailable.rawValue
            if let wire, wire.mutationOutcome == .notAccepted, !leavesEarlierUnconfirmed {
                unconfirmedContent = nil
                clientMutationId = nil
                lastStartBlocked = false
                update {
                    unconfirmedCreation = false
                    problem = .notStarted(
                        hubMessage: wire.message, diagnostic: wire.harnessDiagnostic,
                        diagnosticText: wire.harnessDiagnosticText)
                }
                return .failed
            }
            if wire?.retryDisposition == .blocked {
                clientMutationId = nil
                lastStartBlocked = true
            }
            // Any other failure leaves the start uncertain: the hub can refuse
            // one after its session exists, and an older hub never says.
            update {
                problem = .uncertain(
                    hubMessage: wire?.message, retrySafe: clientMutationId != nil && !lastStartBlocked,
                    diagnostic: wire?.harnessDiagnostic, diagnosticText: wire?.harnessDiagnosticText)
            }
            return .failed
        }
        if generation != connection { return .obsolete }
        clearStartedDraft()
        // A start this device could not remember still opened its session.
        try? memory.recordStart(setup)
        return .created(response.thread)
    }

    /// Clears the draft a landed start sent. The store refuses edits while a
    /// start is out, so the stored draft is that one, unless saving the
    /// host's fill-ins failed on the way; then it stays, held, rather than be
    /// cleared unmatched or started twice.
    private func clearStartedDraft() {
        do {
            if let stored = try persistence.load(SavedLaunchDraft.self, forKey: draftKey),
               stored.draft != unconfirmedContent.map(Self.textOnly) {
                lastStartBlocked = true
                problem = .createdButDraftKept
                return
            }
            try removeSavedDraft()
            emptyForm(save: false)
            lastSnapshot = snapshot()
        } catch {
            lastStartBlocked = true
            problem = .createdButDraftKept
        }
    }

    /// The setup a start runs with, for the next New session to open on.
    private func startedSetup() -> LaunchSetup {
        LaunchSetup(
            host: source,
            cwd: trimmed(cwd),
            model: model.map(LaunchModelChoice.init),
            effort: model?.reasoningEffortLevels.contains(reasoning) == true ? reasoning : "",
            accessMode: accessMode
        )
    }

    // MARK: Draft bookkeeping

    /// Applies a change the person or the hub made, then does what every
    /// change does: an edit voids the idempotency key, and the draft saves.
    private func update(background: Bool = false, _ change: () -> Void) {
        change()
        stateChanged(background: background)
    }

    private func stateChanged(background: Bool) {
        let content = draftFields()
        if !isUnconfirmedDraft(content) {
            clientMutationId = nil
            lastStartBlocked = false
        }
        if !trimmed(cwd).isEmpty { takesRecentProject = false }
        if currentPlace != factsPlace { readPlaceFacts(defaults: true, branch: true) }
        guard storageLoaded, !retired else { return }
        let next = snapshot(content)
        guard next != lastSnapshot else { return }
        if background {
            lastSnapshot = next
            draftWrites.enqueue { [self, stagedAttachments] in
                try writeDraft(next, attachments: stagedAttachments)
            } completion: { [weak self] saved in
                if !saved { self?.lastSnapshot = nil }
                self?.storageProblem = saved ? nil : .cannotSave
            }
        } else {
            saveDraft(next)
        }
    }

    /// The form moves: to another host or project, a setup, or an empty form.
    /// Answers for the old place drop, and a host change still answering
    /// stops placing the project.
    @discardableResult
    private func movePlacement() -> Int {
        needsInitialPlacement = false
        advancedRevision += 1
        hostMoves += 1
        movingHost = false
        placement += 1
        return placement
    }

    /// The form empties onto the hub's own machine. Coming from another host,
    /// that host's recent projects go and the hub's own are read, so neither
    /// the project list nor `open()` offers another machine's folders here.
    private func emptyForm(save: Bool) {
        invalidateAttachmentPicks()
        movePlacement()
        unconfirmedContent = nil
        clientMutationId = nil
        lastStartBlocked = false
        let leftHost = source != LaunchHost.local
        if leftHost {
            projects = []
            projectsFailed = false
        }
        defer {
            if leftHost { Task { await self.loadMetadata() } }
        }
        let change = {
            self.source = LaunchHost.local
            self.hostMove = nil
            self.cwd = ""
            self.prompt = ""
            self.inlineSelections = nil
            self.stagedAnchors = nil
            self.nextPromptMarker = nil
            self.harness = ""
            self.manager = false
            self.projectManager = false
            self.enabledPlugins = nil
            self.advancedDrafts = []
            self.selections = []
            self.stagedAttachments = []
            self.model = nil
            self.reasoning = ""
            self.accessMode = nil
            self.unconfirmedCreation = false
            self.storageProblem = nil
            self.problem = nil
        }
        if save { update(change) } else { change() }
    }

    private func draftFields() -> LaunchDraft {
        LaunchDraft(
            source: source,
            cwd: cwd,
            prompt: prompt,
            attachments: attachments,
            model: model.map(LaunchModelChoice.init),
            reasoning: reasoning,
            accessMode: accessMode, harness: harness.isEmpty ? nil : harness, manager: manager ? true : nil,
            projectManager: manager && projectManager ? true : nil,
            enabledPlugins: enabledPlugins, catalog: selections.isEmpty ? nil : selections,
            promptMentions: inlineSelections, promptAnchors: stagedAnchors, nextPromptMarker: nextPromptMarker,
            advanced: advancedDrafts.isEmpty ? nil : advancedDrafts
        )
    }

    /// Whether `content` is still what a start that could not be confirmed
    /// sent. With no such start, it is not.
    private func isUnconfirmedDraft(_ content: LaunchDraft? = nil) -> Bool {
        guard let unconfirmedContent else { return false }
        return (content ?? draftFields()) == unconfirmedContent
    }

    /// The draft as saved. It says a start may exist only while its content
    /// is still what that start sent: once edited it is a new draft, and a
    /// reopened app must not hold it as the one that may have started.
    private func snapshot(_ content: LaunchDraft? = nil) -> SavedLaunchDraft {
        let content = content ?? draftFields()
        let unconfirmed = unconfirmedCreation && isUnconfirmedDraft(content)
        return SavedLaunchDraft(
            draft: content,
            unconfirmed: unconfirmed,
            clientMutationId: unconfirmed ? clientMutationId : nil,
            receivedShares: receivedShares,
            needsInitialPlacement: needsInitialPlacement ? true : nil
        )
    }

    func flushDraft() {
        draftWrites.flush()
    }

    @discardableResult
    private func saveDraft(_ draft: SavedLaunchDraft? = nil) -> Bool {
        // A removed hub's store writes nothing back.
        if retired { return true }
        if !storageLoaded { return false }
        flushDraft()
        let draft = draft ?? snapshot()
        if draft == lastSnapshot, storageProblem == nil { return true }
        do {
            try writeDraft(draft, attachments: stagedAttachments)
            lastSnapshot = draft
            storageProblem = nil
            return true
        } catch {
            storageProblem = .cannotSave
            return false
        }
    }

    private nonisolated func writeDraft(_ draft: SavedLaunchDraft, attachments: [ComposerAttachment]) throws {
        var record = draft
        record.draft = Self.textOnly(draft.draft)
        record.attachmentsID = try savedAttachments.withLock { saved in
            try saveAttachments(attachments, saved: &saved)
        }
        try persistence.save(record, forKey: draftKey)
    }

    /// Brings the attachment record in line with the staged attachments
    /// before the text that names it is saved, and returns its id; nil when
    /// nothing is staged. Writes only when the attachments changed.
    private nonisolated func saveAttachments(_ stagedAttachments: [ComposerAttachment],
                                             saved savedAttachments: inout SavedLaunchAttachments?) throws -> String? {
        if stagedAttachments.isEmpty {
            if savedAttachments != nil {
                try persistence.remove(forKey: attachmentsKey)
                savedAttachments = nil
            }
            return nil
        }
        if let savedAttachments, savedAttachments.attachments == stagedAttachments { return savedAttachments.id }
        let record = SavedLaunchAttachments(id: UUID().uuidString, attachments: stagedAttachments)
        try persistence.save(record, forKey: attachmentsKey)
        savedAttachments = record
        return record.id
    }

    /// Deletes the stored draft: the text first, so a device that stops
    /// between the two deletions holds at most attachments with no draft
    /// that may have started.
    private func removeSavedDraft() throws {
        flushDraft()
        if let receivedShares {
            var cleared = SavedLaunchDraft(draft: LaunchDraft(source: LaunchHost.local, cwd: "", prompt: "", attachments: [],
                                                              reasoning: ""), unconfirmed: false)
            cleared.receivedShares = receivedShares
            cleared.importedAttachments = []
            try persistence.save(cleared, forKey: draftKey)
        } else {
            try persistence.remove(forKey: draftKey)
        }
        try persistence.remove(forKey: attachmentsKey)
        savedAttachments.withLock { $0 = nil }
    }

    private nonisolated static func textOnly(_ draft: LaunchDraft) -> LaunchDraft {
        var text = draft
        text.attachments = []
        return text
    }

    /// Reads the stored draft and its attachments. The attachments are
    /// saved before the text that names them, so a record the text does not
    /// name is newer than the text: it is what the person last staged, and
    /// the draft is no longer one a start may have sent.
    func restoreDraft(recovering previous: LaunchStore? = nil) {
        do {
            let saved = try previous?.snapshot() ?? persistence.load(SavedLaunchDraft.self, forKey: draftKey)
            receivedShares = saved?.receivedShares
            needsInitialPlacement = saved?.needsInitialPlacement == true
            let attachmentRecord = if let previous {
                previous.savedAttachments.withLock { $0 }
            } else {
                try persistence.load(SavedLaunchAttachments.self, forKey: attachmentsKey)
            }
            let consistent = previous != nil || saved?.attachmentsID == attachmentRecord?.id
            savedAttachments.withLock { $0 = attachmentRecord }
            stagedAttachments = previous?.stagedAttachments ?? saved?.importedAttachments ?? attachmentRecord?.attachments ?? []
            if let saved {
                let unconfirmed = saved.unconfirmed && consistent
                clientMutationId = unconfirmed ? saved.clientMutationId : nil
                let draft = saved.draft
                source = draft.source.isEmpty ? LaunchHost.local : draft.source
                cwd = draft.cwd
                prompt = draft.prompt
                inlineSelections = draft.promptMentions
                stagedAnchors = draft.promptAnchors
                nextPromptMarker = draft.nextPromptMarker
                model = draft.model.map { ModelDescriptor(provider: $0.provider, model: $0.model) }
                reasoning = draft.reasoning
                accessMode = draft.accessMode
                harness = draft.harness ?? ""
                manager = draft.manager == true
                projectManager = draft.manager == true && draft.projectManager == true
                enabledPlugins = draft.enabledPlugins
                advancedDrafts = draft.advanced ?? []
                selections = draft.catalog ?? []
                unconfirmedCreation = unconfirmed
                problem = unconfirmed
                    ? (clientMutationId != nil ? .uncertain(hubMessage: nil, retrySafe: true) : .earlierUnconfirmed)
                    : nil
                unconfirmedContent = unconfirmed ? draftFields() : nil
            }
            storageLoaded = true
            storageProblem = previous?.storageProblem
            // Text that predates the attachments is saved again to say what
            // the form now holds.
            lastSnapshot = saved != nil && !consistent && saved?.importedAttachments == nil ? nil : snapshot()
            saveDraft()
        } catch {
            storageLoaded = false
            storageProblem = .cannotLoad
        }
    }

    private func trimmed(_ text: String) -> String {
        text.trimmingCharacters(in: .whitespacesAndNewlines)
    }
}
