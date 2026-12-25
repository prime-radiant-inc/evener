import AppWireTypes
import Foundation
import Observation

/// Where a conversation opens, decided once each time it comes to the front.
public struct TranscriptOpening: Hashable, Sendable {
    /// The line between what this phone has shown of the session and what
    /// arrived since.
    public var boundary: SeenBoundary
    /// The turn to open at instead of the live end: a finished reply the
    /// person has not seen, when they want that and nothing waits for them at
    /// the live end. Nil opens at the reading anchor, else at the live end.
    public var turnId: String?
}

/// What the daemon puts before a client mutation id to name it as an input of
/// the conversation.
private let clientInputPrefix = "client:"

/// One session's transcript as a screen shows it: the projected rows, what
/// the person sent that the thread has not recorded yet, and where they were
/// reading.
///
/// The rows are projected when the thread changes, never when a view reads
/// them, so a view's body does no work. A message is shown exactly once: as a
/// pending row until the projection that first holds its recorded item, and
/// as that item from then on.
@MainActor
@Observable
public final class SessionTranscript {
    /// The thread has been read at least once.
    public private(set) var loaded = false
    public var showingSavedHistory: Bool { savedCheckpoint != nil }
    /// The saved copy is on screen and the hub cannot confirm it: it has not
    /// been reachable, or the check that would replace the copy failed. A
    /// check still under way with the hub connecting or answering is not
    /// news, so the notice waits for one of those facts.
    public var showsSavedHistoryNotice: Bool {
        guard savedCheckpoint != nil else { return false }
        if thread.readFailure != nil { return true }
        switch hubReach() {
        case .unreachable, .credentialRefused, .appNeedsUpdate, .hubNeedsUpdate: return true
        case .connecting, .connected, .paused: return false
        }
    }
    public var savedHistoryHasEarlierTurns: Bool {
        savedCheckpoint?.olderCursor != nil || savedCheckpoint?.omittedOlder == true
    }
    private(set) var savedCheckpoint: ConversationCheckpoint?
    struct DisplayIdentity: Equatable {
        let thread: String
        let instance: String?
        let session: String?
        let history: String?
    }
    private(set) var displayInstance: DisplayIdentity?
    /// Every row of the loaded turns before the screen's folding: running
    /// steps, live thoughts and open questions included. The liveness line
    /// and a tool call's evidence read from here.
    public private(set) var timeline: [TranscriptRow] = []
    /// The rows the conversation shows, keyed by `TranscriptRow.key`.
    public private(set) var rows: [TranscriptRow] = []
    private(set) var searchRows: [TranscriptRow]?
    public private(set) var verbosity: TranscriptVerbosity = .tools
    /// `TranscriptDisplayStore.phoneLevelChanges` as of `verbosity`. The two
    /// are projected together, so an arrangement never sees a new count
    /// beside the level it replaces.
    private(set) var phoneLevelChanges = 0
    /// Nil until the conversation is in front and its thread has loaded.
    public private(set) var opening: TranscriptOpening?

    @ObservationIgnored private let thread: ThreadStore
    @ObservationIgnored private let pendingInputs: @MainActor () -> [PendingInput]
    @ObservationIgnored private let offeredCalls: @MainActor () -> Set<PendingAskCall>
    @ObservationIgnored private let hubReach: @MainActor () -> HubReach
    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let readingKey: String
    @ObservationIgnored private let calendar: Calendar
    /// Each turn's rows from the last projection, so a frame rebuilds only
    /// the turns it changed.
    @ObservationIgnored private let timelineCache = TranscriptTimelineCache()
    @ObservationIgnored private var displayCache: TranscriptTimelineCache?
    @ObservationIgnored private var searchCache: TranscriptTimelineCache?
    /// The client mutation ids of the items `rows` was projected from, and of
    /// the messages those items brought. A pending input or queue entry named
    /// here is already on screen as its recorded row.
    private var recorded: Set<String> = []
    private var reading: ReadingRecord
    @ObservationIgnored private var projectedTurns: [TurnModel]?
    @ObservationIgnored private var projectedAsks: Set<PendingAskCall> = []
    @ObservationIgnored private var projectedOlder = false
    @ObservationIgnored private var inFront = false
    /// The person's setting when the conversation last came to the front.
    @ObservationIgnored private var openAtUnread = true

    private struct ReadingRecord: Codable, Equatable {
        /// The latest turn the person had seen to its end when they left.
        var seenTurnId: String?
        var anchor: String?
        /// The block of the anchor's row the person settled on, finer than
        /// the row for a long reply.
        var anchorBlock: String?
        var folds: Folds?
    }

    /// What the person opened or closed, and the previews they grew, as of
    /// a count of the phone's own level changes.
    struct Folds: Codable, Equatable {
        /// `TranscriptDisplayStore.phoneLevelChanges` when these were set.
        /// Once it has moved, the phone changed the level since.
        var phoneLevelChanges: Int
        /// Whether the person opened (true) or closed (false) each
        /// disclosure they set, by `TranscriptBlock.id`. Any other stands at
        /// the level's default.
        var opened: [String: Bool] = [:]
        /// How far the person grew each Show more of an opened call's
        /// preview, by `TranscriptBlock.id`, then by its place there.
        var grown: [String: [String: Int]] = [:]
    }

    /// `offeredCalls` names the ask_user calls the question card shows; the
    /// transcript shows every other one.
    init(
        thread: ThreadStore,
        pendingInputs: @escaping @MainActor () -> [PendingInput],
        offeredCalls: @escaping @MainActor () -> Set<PendingAskCall> = { [] },
        hubReach: @escaping @MainActor () -> HubReach,
        persistence: any Persistence,
        readingKey: String,
        calendar: Calendar = .autoupdatingCurrent
    ) {
        self.thread = thread
        self.pendingInputs = pendingInputs
        self.offeredCalls = offeredCalls
        self.hubReach = hubReach
        self.persistence = persistence
        self.readingKey = readingKey
        self.calendar = calendar
        reading = (try? persistence.load(ReadingRecord.self, forKey: readingKey)) ?? ReadingRecord()
    }

    // MARK: What waits to reach the agent

    /// The session's queue, then this phone's own messages the thread has
    /// not recorded yet, for the end of the transcript and the dock.
    public var pending: PendingRows {
        let model = thread.model
        let inputs = pendingInputs().filter { !recorded.contains($0.id) }
        // A retired input reaches no turn, so it waits for none.
        let retired = model?.conversationProvenance?.retiredInputs ?? []
        let projected = (model?.pendingMutations ?? []).filter {
            !recorded.contains($0.clientMutationId) && !retired.contains(clientInputPrefix + $0.clientMutationId)
        }
        return PendingRows(queue: model?.queue, statusType: model?.status.type ?? "", pending: inputs,
                           projected: projected, startsBehindParked: model?.startsBehindParked ?? [], recorded: recorded)
    }

    /// Whether the dock under this transcript has its cards for waiting
    /// messages on screen. While it has not, for want of room or of a dock,
    /// the transcript draws those messages itself.
    public var dockShowsWaiting = false

    // MARK: Where the person was reading

    /// The row the person last settled on, by `TranscriptRow.key`; nil is
    /// the live end. Saved as it is set, so a fold, a relaunch or another
    /// session in between loses nothing.
    public var readingAnchor: String? {
        get { reading.anchor }
        set {
            guard newValue != reading.anchor else { return }
            reading.anchor = newValue
            reading.anchorBlock = nil
            saveReading()
        }
    }

    /// The block of `readingAnchor`'s row the person settled on, by
    /// `TranscriptBlock.id`; nil when only the row is known.
    public var readingBlock: String? {
        reading.anchorBlock
    }

    /// Saves where the person settled: the row, and the block of it.
    public func setReadingPlace(row: String?, block: String?) {
        guard row != reading.anchor || block != reading.anchorBlock else { return }
        reading.anchor = row
        reading.anchorBlock = row == nil ? nil : block
        saveReading()
    }

    /// What the person opened or closed in this conversation, saved as it
    /// is set with the place they read, so leaving, a relaunch or another
    /// session in between loses nothing.
    var folds: Folds? {
        get { reading.folds }
        set {
            guard newValue != reading.folds else { return }
            reading.folds = newValue
            saveReading()
        }
    }

    /// The row for a tool call's evidence, by its `TranscriptRow.key`:
    /// searched among the steps a run folded and the members of a cluster as
    /// well as the rows on their own.
    public func row(forKey key: String) -> TranscriptRow? {
        TranscriptRows.unrolled(timeline).first { $0.key == key }
    }

    // MARK: Driven by the session scope

    func restore(_ saved: ConversationCheckpoint) {
        guard thread.model == nil, thread.readFailure?.targetDeleted != true else { return }
        savedCheckpoint = saved
        project()
    }

    /// Projects the thread as it is now. Does nothing when the turns, the
    /// open questions and the older frontier are what was last projected.
    func enableFullSearch(_ enabled: Bool) {
        guard enabled != (searchCache != nil) else { return }
        searchCache = enabled ? TranscriptTimelineCache() : nil
        if enabled {
            projectedTurns = nil
            project()
        } else {
            searchRows = nil
        }
    }

    func project(verbosity selected: TranscriptVerbosity? = nil, phoneLevelChanges count: Int? = nil) {
        let changed = selected != nil && selected != verbosity
        if let selected, changed { verbosity = selected }
        if let count, count != phoneLevelChanges { phoneLevelChanges = count }
        let deleted = thread.readFailure?.targetDeleted == true
        let model = deleted ? nil : thread.model
        let wasSaved = savedCheckpoint != nil
        if model != nil || deleted { savedCheckpoint = nil }
        guard let turns = model?.turns ?? savedCheckpoint?.turns else {
            if loaded {
                loaded = false
                timeline = []
                rows = []
                searchRows = nil
                displayInstance = nil
                projectedTurns = nil
            }
            return
        }
        let instance = model.map {
            DisplayIdentity(thread: $0.threadId, instance: $0.instanceId?.nonEmpty,
                            session: $0.imageSessionId, history: $0.history?.incarnation)
        } ?? savedCheckpoint.map {
            DisplayIdentity(thread: $0.threadID, instance: $0.instanceID.nonEmpty,
                            session: $0.imageSessionID, history: $0.snapshot?.incarnation)
        }
        let asks = model == nil ? [] : offeredCalls()
        let older = model.map { $0.olderFrontier != .none } ?? false
        if loaded, !changed, wasSaved == showingSavedHistory, displayInstance == instance,
           projectedTurns == turns, projectedAsks == asks, projectedOlder == older { return }
        displayInstance = instance
        projectedTurns = turns
        projectedAsks = asks
        projectedOlder = older

        let cwd = model?.cwd.nonEmpty ?? savedCheckpoint?.cwd.nonEmpty
        let timeline = timelineCache.timeline(turns: turns, openAskCalls: asks, cwd: cwd)
        // The dock and evidence always read the tools timeline, including
        // the active step when Chat hides a thought or a daemon steer.
        let visible: [TranscriptRow]
        if verbosity == .tools || verbosity == .activity {
            displayCache = nil
            visible = timeline
        } else {
            let cache = displayCache ?? TranscriptTimelineCache()
            displayCache = cache
            visible = cache.timeline(turns: turns, openAskCalls: asks, cwd: cwd, verbosity: verbosity)
        }
        let rows = TranscriptRows.session(visible, turns: turns, olderToLoad: older, calendar: calendar, verbosity: verbosity)
        if let searchCache {
            // Find can reveal a hidden diagnostic as well as a hidden tool.
            // Keep accounting at the reader's visibility, since it is not a
            // source item and has no independently searchable text.
            var detail = verbosity
            detail.content = TranscriptVerbosity.full.content
            detail.advanced.systemEvents = true
            detail.advanced.promptEvents = true
            detail.advanced.hookExits = .all
            detail.advanced.roundTimings = true
            let timeline = searchCache.timeline(turns: turns, openAskCalls: asks, cwd: cwd, verbosity: detail)
            let candidates = TranscriptRows.session(timeline, turns: turns, olderToLoad: older, calendar: calendar, verbosity: detail)
            if searchRows != candidates { searchRows = candidates }
        }
        var recorded: Set<String> = []
        for turn in turns {
            for item in turn.items {
                if let id = item.clientMutationId { recorded.insert(id) }
                // A steer that took queued messages stands for each of them.
                guard item.type == "userMessage" || (item.type == "steering" && item.source == "user") else { continue }
                for input in item.conversationInputIds ?? [] where input.hasPrefix(clientInputPrefix) {
                    recorded.insert(String(input.dropFirst(clientInputPrefix.count)))
                }
            }
        }
        // One step, so no view ever sees a message both pending and recorded.
        self.timeline = timeline
        if rows != self.rows { self.rows = rows }
        if recorded != self.recorded { self.recorded = recorded }
        loaded = true
        if inFront, let model { decideOpening(model) }
    }

    func rows(inLocatedHistory turns: [TurnModel], hasEarlier: Bool) -> [TranscriptRow] {
        let turns = thread.model?.settlingCutOffCalls(turns) ?? turns
        let timeline = TranscriptTimelineCache().timeline(turns: turns, openAskCalls: [], cwd: thread.model?.cwd, verbosity: verbosity)
        return TranscriptRows.session(timeline, turns: turns, olderToLoad: hasEarlier, calendar: calendar, verbosity: verbosity)
    }

    /// The conversation came to the front: where it opens is decided afresh,
    /// now if the thread is loaded and otherwise when it loads.
    /// `openAtUnread` is the person's setting as it stands now.
    func cameToFront(openAtUnread: Bool) {
        inFront = true
        opening = nil
        self.openAtUnread = openAtUnread
        if let model = thread.model { decideOpening(model) }
    }

    /// The conversation left the front: what the person saw to its end is
    /// remembered for the next time it opens.
    func leftFront() {
        guard inFront else { return }
        inFront = false
        guard let model = thread.model, !isDormantTranscript(model.turns) else { return }
        let seen = latestSettledTurnId(model.turns, runningTurnId: model.runningTurnId)
        guard seen != reading.seenTurnId else { return }
        reading.seenTurnId = seen
        saveReading()
    }

    private func decideOpening(_ model: ThreadModel) {
        guard opening == nil, !isDormantTranscript(model.turns) else { return }
        let boundary = SeenBoundary(
            watermark: reading.seenTurnId, turns: model.turns, runningTurnId: model.runningTurnId)
        opening = TranscriptOpening(
            boundary: boundary,
            turnId: boundary.openingTurnId(
                openAtUnread: openAtUnread,
                somethingPending: model.askPending || !model.pendingEscalations.isEmpty || model.waitingForReply,
                retainedAwayFromEnd: reading.anchor != nil))
    }

    private func saveReading() {
        // A reading position that cannot be saved still holds while the
        // session stays open.
        if reading == ReadingRecord() {
            try? persistence.remove(forKey: readingKey)
        } else {
            try? persistence.save(reading, forKey: readingKey)
        }
    }
}
