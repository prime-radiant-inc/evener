import AppWire
import AppWireTypes
import EvenerMarkdown
import Foundation
import Observation

/// What Find holds while it is open: the words, the blocks that show them in
/// reading order, and the one the person is on.
public struct TranscriptFind: Hashable, Sendable {
    public var query: String
    /// The ids of the blocks whose text holds the query.
    public var results: [TranscriptMatch]
    public var matches: [String] { results.map(\.id.block) }
    /// The match the person is on, as an index into `matches`.
    public var current: Int?
    /// These calls follow the reader's choice instead of this query's automatic reveal.
    fileprivate var manuallyToggledCalls: Set<String> = []

    /// The block the person is on.
    public var currentBlockID: String? {
        selected?.id.block
    }
    public var selected: TranscriptMatch? { current.map { results[$0] } }
}

/// Scans prepared transcript blocks for Find away from the main actor, one
/// search at a time so a superseded scan leaves before the next begins.
private actor FindSearcher {
    func matches(of query: String, in blocks: [TranscriptSearchBlock]) -> [TranscriptMatch]? {
        var matches: [TranscriptMatch] = []
        for block in blocks {
            if Task.isCancelled { return nil }
            matches += TranscriptMatch.occurrences(of: query, in: block)
        }
        return matches
    }
}

/// One session's transcript arranged for a screen: its blocks, what the
/// person opened and searched for, and where they are reading.
///
/// It follows the session's transcript and arranges it whenever that
/// changes, so a view's body does no work. A reply's Markdown is parsed away
/// from the main actor as it arrives, and an arrangement is published only
/// once every settled reply in it is parsed, so a block never appears at one
/// height and settles at another.
///
/// Text streaming into a reply changes no block. `blocks` changes when a
/// block comes, goes or folds, and a view of a reply's row reads the row
/// from the reply itself, so a streaming reply draws its own last row again
/// and nothing else.
@MainActor
@Observable
public final class TranscriptPresentation {
    /// The transcript, top to bottom. Empty until `isReady`.
    public private(set) var blocks: [TranscriptBlock] = []
    /// The thread has been read and its first arrangement is in `blocks`.
    public private(set) var isReady = false
    /// Find, while it is open.
    public private(set) var find: TranscriptFind?
    /// How many times the presentation opened Find with its own words (an
    /// unavailable board hit hands its query to Find). Words the person
    /// types do not count.
    public private(set) var findsOpenedWithOwnWords = 0
    public private(set) var resultReveals = 0
    public private(set) var boardHitAnchor: String?
    public private(set) var readingPassage: TranscriptMatch?
    public var boardHitScrollID: String? { readingPassage?.anchor ?? boardHitAnchor }
    public private(set) var boardHitReveals = 0
    public private(set) var boardHitUnavailable = false
    public var isSeekingBoardHit: Bool { boardHit != nil }
    public private(set) var boardHitDiagnostic = ""
    public var showingLocatedHistory: Bool { locatedHistory != nil }
    public var locatedHistoryHasEarlier: Bool { locatedHistory?.olderCursor.isEmpty == false }
    public var locatedHistoryHasLater: Bool {
        guard let locatedHistory else { return false }
        guard let latest = thread.model?.history?.turns.last?.items.last?.position else { return true }
        return comparePositions(locatedHistory.tail.position, latest) == .orderedAscending
    }
    public private(set) var loadingLocatedHistory = false
    public private(set) var locatedHistoryFailed = false
    private var locatedHistory: IndexedTranscriptWindow?
    @ObservationIgnored private var locatedHistoryLoad: Task<Void, Never>?
    @ObservationIgnored private var liveReadingPlace: (block: String?, following: Bool)?
    private var boardHit: SearchHit?
    @ObservationIgnored private var boardHitQuery = ""
    @ObservationIgnored private var boardHitLoad: Task<Void, Never>?
    @ObservationIgnored private var boardHitRequest = 0
    @ObservationIgnored private var boardHitIncarnation: String?
    @ObservationIgnored private var boardHitReader: (name: String, release: @MainActor () -> Void)?
    @ObservationIgnored private var boardHitCursors: Set<String> = []
    @ObservationIgnored private var boardHitCursor: String?
    @ObservationIgnored private var locatedHistoryAttempt: ThreadStore.IndexedHistoryIdentity?
    public private(set) var searchingEarlier = false
    /// A Find scan is running or waiting to publish.
    var findSearching: Bool { findSearch != nil }
    /// Find is waiting for results and has no current matches to show.
    public private(set) var findPending = false
    private var hasUndownloadedHistory: Bool { thread.model?.olderCursor != nil || !unreadBodyPositions.isEmpty }
    public var canSearchEarlier: Bool { !showingLocatedHistory && thread.isConnectionReady && hasUndownloadedHistory }
    public var earlierSearchIncomplete: Bool {
        showingLocatedHistory || searchFailed || thread.model == nil || thread.model?.olderFrontier == .unknown
            || (!thread.isConnectionReady && hasUndownloadedHistory)
    }
    private var searchFailed = false
    @ObservationIgnored private var releaseSearch: (@MainActor () -> Void)?
    @ObservationIgnored private var searchedCursor: String?
    @ObservationIgnored private var searchBoundary: TranscriptMatch.ID?
    @ObservationIgnored private var bodySearch: Task<Void, Never>?
    @ObservationIgnored private let findSearcher = FindSearcher()
    private var findSearch: Task<Void, Never>?
    @ObservationIgnored private var findSearchGeneration = 0
    @ObservationIgnored private var findPublishedVersion = -1
    @ObservationIgnored private var pendingFindSelection: FindSelection?
    @ObservationIgnored private var pendingFindNavigation: [FindNavigation] = []
    @ObservationIgnored private var findNavigationDeferred = false
    @ObservationIgnored private var seekingAll = false
    @ObservationIgnored private var searchDirection = -1
    @ObservationIgnored private var wrappingForward = false
    /// The person is at the live end, which the view then keeps in sight.
    public private(set) var isFollowing: Bool
    /// Something arrived at the end since the person left it.
    public private(set) var hasNewBelow = false
    /// Rises each time the person sends a message from this phone. A view
    /// away from the live end goes there when it does.
    public private(set) var sends = 0
    /// Called when the person opens or folds something in the transcript, or
    /// taps Show more, before the rows change. What Find opens by itself and
    /// a level change do not call it.
    @ObservationIgnored public var rowsWillChange: () -> Void = {}

    @ObservationIgnored private let transcript: SessionTranscript
    @ObservationIgnored private let thread: ThreadStore
    @ObservationIgnored private var replies: [String: Reply] = [:]
    /// Whether the person opened (true) or closed (false) each disclosure
    /// they set. Any other stands at the level's default.
    @ObservationIgnored private var opened: [String: Bool] = [:]
    /// How many times the person tapped each Show more of an opened call's
    /// preview: by `TranscriptBlock.id`, then by the control's place in the
    /// preview. It is kept and reset as folds are.
    public private(set) var previewGrowth: [String: [String: Int]] = [:]
    /// The code blocks of replies the person opened in full, by
    /// `TranscriptBlock.id`. Held in memory only: it is not a fold, so it is
    /// not saved, is no row change and does not leave the live end.
    public private(set) var openCodeBlocks: Set<String> = []
    /// The phone's count of its own level changes that `opened` and
    /// `previewGrowth` were last checked against.
    @ObservationIgnored private var foldsChecked: Int?
    public private(set) var arrangedVerbosity: TranscriptVerbosity?
    /// The block the person settled on, while this session stays open: finer
    /// than the row the transcript saves.
    @ObservationIgnored private var place: String?
    /// The last block when the person left the end.
    @ObservationIgnored private var endWhenLeft: String?
    /// This phone's own messages that waited in the last arrangement.
    @ObservationIgnored private var ownWaiting: Set<String> = []
    @ObservationIgnored private var closed = false
    @ObservationIgnored private var arrangedInstance: SessionTranscript.DisplayIdentity?
    @ObservationIgnored private var blocksVersion = 0

    private enum FindSelection: Sendable {
        case near(blockID: String?, selectsMatch: Bool)
        case refresh
    }

    private struct FindNavigation: Sendable {
        let direction: Int
        let all: Bool
    }

    /// One reply's Markdown and how far its parsing has come.
    @MainActor
    private final class Reply {
        let content = MarkdownContent()
        var source: String?
        var streaming = false
        /// Parses of a settled source that have not landed yet.
        var parsing = 0
        /// A streamed update whose parsed rows have not been reported to Find yet.
        var pendingRowsParse: Task<Void, Never>?
        var rowsWait: Task<Void, Never>?
    }

    init(transcript: SessionTranscript, thread: ThreadStore) {
        self.transcript = transcript
        self.thread = thread
        // A place saved up the transcript is where the person still is.
        isFollowing = transcript.readingAnchor == nil
        if let folds = transcript.folds {
            opened = folds.opened
            previewGrowth = folds.grown
            foldsChecked = folds.phoneLevelChanges
        }
        arrange()
        follow()
    }

    // MARK: Folds

    /// Reading a collapsed tool only needs its outline. Expanded evidence,
    /// a thought, whose line shows words from it, a row that goes to an
    /// agent, and visible conversation prose need bodies.
    public struct BodyDemand: Hashable, Sendable {
        let position: ThreadItemPosition
        let version: UInt?
    }
    private var viewportBodies: [String: BodyDemand] = [:]
    public func visibleDemand(for blockIDs: [String]) -> [BodyDemand] {
        // Typing in Find can reveal an outline match. It searches downloaded text only.
        guard !showingLocatedHistory, find == nil, thread.canReadBodies else { return [] }
        return blockIDs.compactMap { viewportBodies[$0] }
    }

    public func hydrateVisible(_ demand: [BodyDemand]) async {
        try? await thread.hydrateBodies(at: demand.map(\.position))
    }

    /// Opens what the block folds, or folds it again: an action group, a
    /// thought, a notice that holds text.
    public func toggle(_ blockID: String) {
        rowsWillChange()
        let block = blocks.first { $0.id == blockID }
        if find != nil, block?.isCall == true {
            find?.manuallyToggledCalls.insert(blockID)
        }
        switch block?.content {
        case .actionGroup(_, let open):
            for id in block?.actionFoldIDs ?? [] { opened[id] = !open }
        case .row(_, let open), .step(_, let open), .warning(_, let open):
            opened[blockID] = !open
        default:
            opened[blockID] = !(notificationIsOpen(blockID) ?? opened[blockID] ?? false)
        }
        saveFolds()
        arrange()
        // Opening this disclosure requests its evidence. An automatic Find match does not.
        if find != nil, !showingLocatedHistory, thread.canReadBodies, let body = viewportBodies[blockID] {
            Task { await hydrateVisible([body]) }
        }
    }

    private func notificationIsOpen(_ id: String) -> Bool? {
        for block in blocks {
            guard case .row(let row, _) = block.content, case .notice(let notice) = row.content,
                  let fragments = notice.notifications,
                  let index = fragments.indices.first(where: { block.notificationFoldID($0) == id }) else { continue }
            return block.openNotifications.contains(index)
        }
        return nil
    }

    /// How many times the Show more at `place` in the opened call's preview
    /// was tapped.
    public func previewGrowth(of blockID: String, at place: String) -> Int {
        previewGrowth[blockID]?[place] ?? 0
    }

    /// The person tapped the Show more at `place` in the opened call's
    /// preview. They are reading that row, so it leaves the live end.
    public func growPreview(_ blockID: String, at place: String) {
        rowsWillChange()
        leftEnd()
        previewGrowth[blockID, default: [:]][place, default: 0] += 1
        saveFolds()
    }

    /// The person opened the code block `blockID` in full, or cut it to its
    /// first lines again.
    public func showCodeBlock(_ blockID: String, inFull: Bool) {
        if inFull {
            openCodeBlocks.insert(blockID)
        } else {
            openCodeBlocks.remove(blockID)
        }
    }

    // MARK: Where the person is reading

    /// The block a view that has just appeared opens at; nil is the live
    /// end. It is the block the person settled on, else the block the
    /// transcript saved, else the first block of the row it saved, else the first reply they have not seen
    /// when the transcript says to open there.
    public var startBlockID: String? {
        if let passage = find?.selected ?? readingPassage, place == passage.id.block,
           blocks.contains(where: { $0.id == passage.id.block }) {
            return passage.anchor
        }
        if let place, blocks.contains(where: { $0.id == place }) { return place }
        if let key = transcript.readingAnchor {
            let saved = transcript.readingBlock
            if let saved, blocks.contains(where: { $0.id == saved && $0.rowKey == key }) { return saved }
            if let block = blocks.first(where: { $0.rowKey == key }) { return block.id }
            if let folded = blockHolding(key, in: blocks) { return folded }
        }
        if let turn = transcript.opening?.turnId, let block = blocks.first(where: { $0.turnId == turn }) {
            return block.id
        }
        return nil
    }

    private var dividerTurnId: String? { showingLocatedHistory ? nil : transcript.opening?.boundary.dividerTurnId }
    private var warnings: [UnplacedWarning] { showingLocatedHistory ? [] : thread.unplacedWarnings }

    private func blockHolding(_ key: String, in blocks: [TranscriptBlock]) -> String? {
        // A saved place can name the turn's time marker rather than a message.
        let turn = key.hasPrefix("time:") ? String(key.dropFirst("time:".count)) : nil
        func matches(_ row: TranscriptRow) -> Bool { row.key == key || (turn != nil && row.turnId == turn) }
        for item in arrangedRows(rowsForDisplay(), dividerTurnId: dividerTurnId, warnings: warnings) {
            if case .group(let ids, let members) = item, members.contains(where: matches) {
                // A shared count can hide the start of a turn whose reply is visible.
                let id = ids[0]
                guard let turn else { return id }
                return blocks.first { $0.turnId == turn && ($0.id == id || $0.memberOf == id) }?.id ?? id
            }
            if matches(item.firstRow), let visible = blocks.first(where: { $0.rowKey == item.firstRow.key }) {
                return visible.id
            }
        }
        return nil
    }

    /// The person reached the live end.
    public func reachedEnd() {
        guard !showingLocatedHistory else { return }
        place = nil
        readingPassage = nil
        transcript.readingAnchor = nil
        endWhenLeft = nil
        if !isFollowing { isFollowing = true }
        if hasNewBelow { hasNewBelow = false }
    }

    /// A folded group keeps its scroll identity as new calls arrive.
    private var endKey: String? {
        // What waits is not news: it comes and goes here with the dock's room.
        let waits: (TranscriptBlock) -> Bool = {
            switch $0.content {
            case .pending, .moreQueued: true
            default: false
            }
        }
        guard let block = blocks.last(where: { !waits($0) }) else { return nil }
        return block.lastActionKey ?? block.id
    }

    /// The person scrolled away from the live end.
    public func leftEnd() {
        guard isFollowing else { return }
        isFollowing = false
        endWhenLeft = endKey
    }

    /// The person stopped scrolling with this block at the top, away from
    /// the live end. The place is saved, so it outlives the session's scope.
    public func settled(on blockID: String) {
        if let selected = find?.selected ?? readingPassage, selected.containsAnchor(blockID) {
            settled(on: selected.id.block)
            return
        }
        guard let index = blocks.firstIndex(where: { $0.id == blockID }) else { return }
        place = blockID
        if readingPassage?.id.block != blockID { readingPassage = nil }
        guard !showingLocatedHistory else { return }
        // A block no row stands behind is saved as the row above it.
        if let above = blocks[...index].last(where: { $0.rowKey != nil }) {
            transcript.setReadingPlace(row: above.rowKey, block: above.id)
        }
    }

    // MARK: Find

    /// Opens Find with no words yet.
    public func beginFind() {
        cancelBoardHit()
        boardHitAnchor = nil
        readingPassage = nil
        if find == nil {
            resetFindWork()
            find = TranscriptFind(query: "", results: [], current: nil)
        }
    }

    /// Publishes a jump only for the indexed item, regardless of its depth.
    public func revealBoardHit(_ hit: SearchHit, query: String) {
        cancelBoardHit()
        leaveLocatedHistory()
        locatedHistoryAttempt = nil
        boardHitDiagnostic = ""
        boardHitAnchor = nil
        readingPassage = nil
        boardHit = hit
        boardHitQuery = query
        if find != nil { endFind(keepingPassage: false) }
        arrange()
    }

    public func cancelBoardHit() {
        guard boardHit != nil || boardHitLoad != nil || boardHitUnavailable else { return }
        boardHitRequest += 1
        stopBoardHitPaging()
        boardHitLoad?.cancel()
        boardHitLoad = nil
        boardHit = nil
        boardHitQuery = ""
        boardHitCursors.removeAll()
        boardHitCursor = nil
        boardHitIncarnation = nil
        boardHitUnavailable = false
    }

    private func continueBoardHit() {
        guard let hit = boardHit, isReady else { return }
        // Cached rows can render while the latest read verifies their
        // identity. Wait for it before using them or spending a position probe.
        if !showingLocatedHistory, thread.isReading {
            noteBoardHit("waiting-for-read")
            return
        }
        if let history = thread.model?.history, history.isLive, let incarnation = history.incarnation {
            if let previous = boardHitIncarnation, previous != incarnation {
                noteBoardHit("incarnation-changed")
                unavailableBoardHit()
                return
            }
            boardHitIncarnation = incarnation
        }
        let items = readingTurns?.lazy.flatMap(\.items)
        let terms = [boardHitQuery] + hit.snippet.filter(\.match).map(\.text)
        let source = items?.first { $0.transcriptKey == hit.transcriptKey }
        if let source, source.bodyOmitted == true, let position = source.position {
            stopBoardHitPaging()
            hydrateBoardHit(at: position)
            return
        }
        let candidates = blocks.filter {
            $0.rowKey == hit.transcriptKey || (source?.position != nil && $0.position == source?.position)
        }
        let match = terms.lazy.filter { !$0.isEmpty }.compactMap { term in
            candidates.lazy.compactMap { TranscriptMatch.occurrences(of: term, in: $0).first }.first
        }.first
        if let blockID = match?.id.block ?? candidates.first?.id {
            cancelBoardHit()
            leftEnd()
            settled(on: blockID)
            boardHitAnchor = blockID
            readingPassage = match
            boardHitReveals += 1
            return
        }
        guard thread.isConnectionReady else { return }
        if showingLocatedHistory {
            noteBoardHit("item-not-projected")
            unavailableBoardHit()
            return
        }
        if source == nil, boardHitLoad == nil, thread.model?.capabilities.pageBefore == true,
           !hit.transcriptKey.isEmpty, let identity = thread.indexedHistoryIdentity,
           locatedHistoryAttempt != identity {
            locateBoardHit(hit, identity: identity)
            return
        }
        guard boardHitLoad == nil else { return }
        if locatedHistoryAttempt == nil {
            noteBoardHit(thread.model?.capabilities.pageBefore != true ? "position-unsupported" :
                (thread.indexedHistoryIdentity == nil ? "identity-unavailable" : "position-unavailable"))
        }
        let pages = thread.olderPages
        let passedPosition = hit.position != ThreadItemPosition() && items?.compactMap(\.position).first.map {
            comparePositions($0, hit.position) != .orderedDescending
        } == true
        guard source == nil, !passedPosition, !pages.state.permanent,
              let cursor = thread.model?.olderCursor else {
            unavailableBoardHit()
            return
        }
        if cursor == boardHitCursor {
            // HistoryPaging can retry a failed read. A successful read that
            // returns its own cursor does not provide any older evidence.
            if !pages.state.loading, pages.state.pending, pages.state.failure == nil {
                unavailableBoardHit()
            }
            return
        }
        guard !pages.state.loading else { return }
        guard boardHitCursors.insert(cursor).inserted else {
            unavailableBoardHit()
            return
        }
        let reader = "board-search-hit-\(boardHitRequest)"
        if boardHitReader == nil { boardHitReader = (reader, pages.activate(reader)) }
        boardHitCursor = cursor
        pages.request(reader)
    }

    private var readingTurns: [TurnModel]? { locatedHistory?.turns ?? thread.model?.history?.turns }

    private func noteBoardHit(_ state: String) {
        #if DEBUG
        if CommandLine.arguments.contains("-board-hit-diagnostics"), boardHitDiagnostic != state {
            boardHitDiagnostic = state
        }
        #endif
    }

    private func locateBoardHit(_ hit: SearchHit, identity: ThreadStore.IndexedHistoryIdentity) {
        locatedHistoryAttempt = identity
        let request = boardHitRequest
        boardHitLoad = Task { [weak self] in
            guard let self else { return }
            var found: IndexedTranscriptWindow?
            do {
                noteBoardHit("requesting-position")
                let page = try await thread.indexedHistoryPage(before: hit.position)
                guard !Task.isCancelled, boardHitRequest == request, boardHit == hit else { return }
                guard !thread.isReading, thread.indexedHistoryIdentity == identity else {
                    boardHitLoad = nil
                    continueBoardHit()
                    return
                }
                if let snapshot = page.snapshot, let boundary = try await indexedBoundary(for: hit, snapshot: snapshot) {
                    found = IndexedTranscriptWindow(page: page, boundary: boundary, imageSessionRoute: thread.model?.imageSessionRoute)
                    noteBoardHit(found == nil ? "position-item-mismatch" : "position-verified")
                } else {
                    noteBoardHit("position-item-mismatch")
                }
            } catch {
                noteBoardHit(error is CancellationError ? "position-identity-mismatch" : "position-request-rejected")
            }
            guard !Task.isCancelled, boardHitRequest == request, boardHit == hit else { return }
            boardHitLoad = nil
            guard !thread.isReading, thread.indexedHistoryIdentity == identity else { continueBoardHit(); return }
            if let found {
                liveReadingPlace = (place, isFollowing)
                isFollowing = false
                locatedHistory = found
                arrange()
            } else {
                continueBoardHit()
            }
        }
    }

    private func indexedBoundary(for hit: SearchHit, snapshot: SnapshotIdentity) async throws -> Turn? {
        func matches(_ item: ThreadItem) -> Bool {
            item.transcriptKey == hit.transcriptKey && item.position == hit.position && !item.bodyOmitted && !item.truncated
        }
        do {
            guard let fetched = try await thread.indexedHistoryItem(at: hit.position, snapshot: snapshot),
                  matches(fetched), !fetched.turnId.isEmpty else { return nil }
            return Turn(id: fetched.turnId, items: [fetched], version: fetched.version, hasEarlierItems: true, hasLaterItems: true)
        } catch where isMethodNotFound(error)
            || (error as? WireCallError)?.evenerErrorInfo == ErrorInfo.outlineUnsupported.rawValue {
            // This wire key includes the owning turn. Older peers can still
            // return a full turn, which must independently verify the hit.
            let parts = hit.transcriptKey.split(separator: ":", omittingEmptySubsequences: false)
            guard canReadLocatedTurns, hit.position.entry != 0, parts.count >= 4,
                  parts[0] == "apptranscript-item-v1" || parts[0] == "apptranscript-item-v2" else { return nil }
            let turnId = parts.dropFirst().dropLast(2).joined(separator: ":")
            guard !turnId.isEmpty else { return nil }
            let response = try await thread.indexedHistoryTurns(ThreadTurnWindow(turn: turnId))
            guard response.snapshot == snapshot else { return nil }
            for turn in response.thread.turns {
                if let item = turn.items.first(where: matches) { return boundaryItem(item, in: turn) }
            }
            return nil
        }
    }

    private func boundaryItem(_ item: ThreadItem, in turn: Turn) -> Turn {
        var result = turn
        result.items = [item]
        result.elision = nil
        result.hasEarlierItems = turn.hasEarlierItems || turn.items.first?.position != item.position
        result.hasLaterItems = turn.hasLaterItems || turn.items.last?.position != item.position
        return result
    }

    /// Leaving this window restores the live reader's position. The window's
    /// rows never write canonical reading anchors, even when explicitly focused.
    public func leaveLocatedHistory() {
        guard showingLocatedHistory else { return }
        cancelLocatedHistoryPaging()
        locatedHistoryFailed = false
        locatedHistory = nil
        boardHitAnchor = nil
        readingPassage = nil
        if let liveReadingPlace {
            place = liveReadingPlace.block
            isFollowing = liveReadingPlace.following
        }
        liveReadingPlace = nil
        arrange()
    }

    public func cancelLocatedHistoryPaging() {
        locatedHistoryLoad?.cancel()
        locatedHistoryLoad = nil
        loadingLocatedHistory = false
    }

    public func pageLocatedHistory(earlier: Bool) {
        guard let current = locatedHistory, locatedHistoryLoad == nil,
              earlier ? locatedHistoryHasEarlier : locatedHistoryHasLater else { return }
        loadingLocatedHistory = true
        locatedHistoryFailed = false
        locatedHistoryLoad = Task { [weak self] in
            guard let self else { return }
            var next = current
            do {
                guard let held = thread.model?.history, held.incarnation == next.incarnation,
                      held.bootGeneration == next.boot, held.epoch == next.epoch
                else { throw LocatedHistoryError.unavailable }
                if earlier {
                    let page = try await thread.indexedHistoryPage(cursor: next.olderCursor)
                    guard page.nextCursor != next.olderCursor else { throw LocatedHistoryError.unavailable }
                    next.prepend(page, imageSessionRoute: thread.model?.imageSessionRoute)
                } else {
                    try await loadLaterLocatedHistory(&next)
                }
                guard !Task.isCancelled, locatedHistory?.id == current.id else { return }
                locatedHistory = next
                arrange()
            } catch {
                guard !Task.isCancelled, locatedHistory?.id == current.id else { return }
                locatedHistoryFailed = true
            }
            locatedHistoryLoad = nil
            loadingLocatedHistory = false
        }
    }

    private enum LocatedHistoryError: Error { case unavailable }

    private var canReadLocatedTurns: Bool {
        guard let model = thread.model else { return false }
        // A saved-index response comes from the hub, which serves turn
        // windows even when it has no daemon capability to report.
        return model.capabilities.windowRead
            || (model.servingFacts?.servedFrom == ThreadWireValues.ServedFrom.savedIndex
                && model.history?.bootGeneration == BootGeneration.daemonless)
    }

    public func locatedHistoryRow(forKey key: String) -> TranscriptRow? {
        guard let locatedHistory else { return nil }
        return TranscriptRows.unrolled(transcript.rows(inLocatedHistory: locatedHistory.turns))
            .first { $0.key == key }
    }

    private func loadLaterLocatedHistory(_ next: inout IndexedTranscriptWindow) async throws {
        guard let tail = next.tail.position else { throw LocatedHistoryError.unavailable }
        let route = thread.model?.imageSessionRoute
        if canReadLocatedTurns {
            let since = ThreadTurnWindow(since: next.tail.turnId, limit: 2)
            let selectors = next.tailTurnIsComplete ? [since] : [ThreadTurnWindow(turn: next.tail.turnId), since]
            for selector in selectors {
                try Task.checkCancellation()
                guard let hints = try? await thread.indexedHistoryTurns(selector), let snapshot = hints.snapshot else { continue }
                let candidates = hints.thread.turns.flatMap { turn in
                    turn.items.compactMap { item -> (ThreadItemPosition, Turn)? in
                        guard let position = item.position, comparePositions(position, tail) == .orderedDescending
                        else { return nil }
                        return (position, boundaryItem(item, in: turn))
                    }
                }.sorted { comparePositions($0.0, $1.0) == .orderedAscending }
                for (boundary, var turn) in candidates.prefix(3).reversed() {
                    try Task.checkCancellation()
                    guard let page = try? await thread.indexedHistoryPage(before: boundary), page.snapshot == snapshot,
                          let candidate = turn.items.first else { continue }
                    if candidate.truncated || candidate.bodyOmitted {
                        guard let body = try? await thread.indexedHistoryItem(at: boundary, snapshot: snapshot),
                              body.position == candidate.position, body.transcriptKey == candidate.transcriptKey,
                              body.version == candidate.version, !body.bodyOmitted, !body.truncated else { continue }
                        turn.items = [body]
                    }
                    if next.append(page.data + [turn], imageSessionRoute: route) { return }
                }
            }
        }
        throw LocatedHistoryError.unavailable
    }

    private func hydrateBoardHit(at position: ThreadItemPosition) {
        guard boardHitLoad == nil, thread.isConnectionReady else { return }
        let request = boardHitRequest
        boardHitLoad = Task { [weak self] in
            guard let self else { return }
            do {
                try await thread.hydrateBodies(at: [position])
            } catch {
                guard !Task.isCancelled, boardHitRequest == request else { return }
                boardHitLoad = nil
                if thread.isConnectionReady { unavailableBoardHit() }
                return
            }
            guard !Task.isCancelled, boardHitRequest == request else { return }
            boardHitLoad = nil
            transcript.project()
            arrange()
        }
    }

    private func stopBoardHitPaging() {
        guard let reader = boardHitReader else { return }
        thread.olderPages.cancel(reader.name)
        reader.release()
        boardHitReader = nil
    }

    private func unavailableBoardHit() {
        let query = boardHitQuery.isEmpty ? (boardHit?.snippet.first(where: \.match)?.text ?? "") : boardHitQuery
        cancelBoardHit()
        leaveLocatedHistory()
        // Find holds the hit's words before the count rises, so a bar the
        // count rebuilds, or one built while the search runs, starts from
        // them.
        find = TranscriptFind(query: query, results: [], current: nil)
        findsOpenedWithOwnWords += 1
        setFindQuery(query, near: startBlockID, selectsMatch: false)
        boardHitUnavailable = true
    }

    /// Searches the arranged transcript for `query`, ignoring case and
    /// accents. The current match is the first at or after `blockID`, where
    /// the person is reading, else the last one before it. With no
    /// `blockID`, or a match's, it starts from the place the person settled
    /// on.
    public func setFindQuery(_ query: String, near blockID: String?, selectsMatch: Bool = true) {
        guard find != nil else { return }
        let selected = find?.selected
        func block(_ id: String?) -> String? {
            guard let id else { return nil }
            if let selected, selected.containsAnchor(id) { return selected.id.block }
            return blocks.contains { $0.id == id } ? id : nil
        }
        // With no row named, or only the match Find last closed on, the
        // search starts from the reading place. Any other row that is no
        // block, a card or the live end, is below them all.
        let atReadingPlace = !isFollowing && (blockID.map(TranscriptMatch.isAnchor) ?? true)
        let near = block(blockID) ?? (atReadingPlace ? block(startBlockID) : nil)
        boardHitUnavailable = false
        stopSearchingEarlier()
        searchFailed = false
        resetFindWork()
        let words = findWords(query)
        find = TranscriptFind(query: query, results: [], current: nil)
        transcript.enableFullSearch(!words.isEmpty)
        let selection = FindSelection.near(blockID: near, selectsMatch: selectsMatch)
        pendingFindSelection = words.isEmpty ? nil : selection
        findPending = !words.isEmpty
        arrange()
        if findSearch == nil, !words.isEmpty {
            scheduleFindSearch(query: query, words: words, selection: selection)
        }
    }

    /// The words Find searches for; a blank query leaves nothing to find.
    private func findWords(_ query: String) -> String {
        query.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// Stops the scan in flight, if any. A scan that finishes after this
    /// cannot publish.
    private func cancelFindSearch() {
        guard findSearch != nil else { return }
        findSearchGeneration += 1
        findSearch?.cancel()
        findSearch = nil
    }

    /// Drops pending Find work so a new query, closure or rebuild starts clean.
    private func resetFindWork() {
        cancelFindSearch()
        pendingFindSelection = nil
        pendingFindNavigation = []
        findNavigationDeferred = false
        findPending = false
        findPublishedVersion = -1
    }

    /// Scans a snapshot of the blocks off the main actor. A search for
    /// changed blocks while this one runs queues behind it instead of
    /// cancelling it, so streaming rows cannot starve Find.
    private func scheduleFindSearch(query: String, words: String, selection: FindSelection) {
        cancelFindSearch()
        guard !words.isEmpty, let find else {
            pendingFindSelection = nil
            return
        }
        if find.results.isEmpty { findPending = true }
        let blocks = blocks.map(TranscriptMatch.searchBlock)
        let version = blocksVersion
        let identity = transcript.displayInstance
        let generation = findSearchGeneration
        let searcher = findSearcher
        findSearch = Task { [weak self] in
            let matches = await searcher.matches(of: words, in: blocks)
            guard !Task.isCancelled, let self else { return }
            self.publishFindSearch(
                matches, generation: generation, identity: identity, version: version,
                selection: selection, query: query)
        }
    }

    private func publishFindSearch(
        _ matches: [TranscriptMatch]?, generation: Int, identity: SessionTranscript.DisplayIdentity?,
        version: Int, selection: FindSelection, query: String
    ) {
        guard generation == findSearchGeneration else { return }
        findSearch = nil
        guard !closed, transcript.displayInstance == identity, transcript.loaded,
              let matches, let find, find.query == query else { return }
        findPending = false
        findPublishedVersion = version
        switch selection {
        case .near(let blockID, let selectsMatch):
            var current: Int?
            if selectsMatch, !matches.isEmpty {
                current = matches.count - 1
                if let blockID, let from = blocks.firstIndex(where: { $0.id == blockID }) {
                    let later = Set(blocks[from...].map(\.id))
                    current = matches.firstIndex(where: { later.contains($0.id.block) }) ?? current
                }
            }
            pendingFindSelection = nil
            if find.results != matches || find.current != current {
                var updated = find
                updated.results = matches
                updated.current = current
                self.find = updated
            }
        case .refresh:
            if matches != find.results {
                var updated = find
                let was = find.selected?.id
                updated.results = matches
                updated.current = was.flatMap { id in matches.firstIndex { $0.id == id } }
                    ?? (matches.isEmpty || boardHitUnavailable ? nil : matches.count - 1)
                self.find = updated
            }
        }
        guard let updated = self.find else { return }
        let words = findWords(updated.query)
        guard !words.isEmpty else { return }
        let stale = version != blocksVersion
        let trailing: FindSelection
        if case .near = selection, updated.current == nil {
            trailing = selection
        } else {
            trailing = .refresh
        }
        if stale, !searchingEarlier, !pendingFindNavigation.isEmpty, !findNavigationDeferred {
            findNavigationDeferred = true
            scheduleFindSearch(query: updated.query, words: words, selection: trailing)
            return
        }
        findNavigationDeferred = false
        if searchingEarlier {
            continueSearchingEarlier()
            if stale {
                scheduleFindSearch(query: updated.query, words: words, selection: trailing)
            }
            return
        }
        while !searchingEarlier, !pendingFindNavigation.isEmpty {
            let action = pendingFindNavigation.removeFirst()
            startSearch(direction: action.direction, all: action.all)
        }
        if stale {
            scheduleFindSearch(query: updated.query, words: words, selection: trailing)
        }
    }

    public func selectMatch(_ id: TranscriptMatch.ID) {
        guard let index = find?.results.firstIndex(where: { $0.id == id }) else { return }
        pendingFindNavigation = []
        findNavigationDeferred = false
        revealMatch(at: index)
    }

    private func revealMatch(at index: Int) {
        boardHitUnavailable = false
        find?.current = index
        resultReveals += 1
    }

    public func searchEntireConversation() { startSearch(direction: -1, all: true) }

    /// Moves to the next match, and from the last one round to the first.
    public func findNext() {
        startSearch(direction: 1)
    }

    /// Moves to the match before, and from the first one round to the last.
    public func findPrevious() {
        startSearch(direction: -1)
    }

    /// Closes Find.
    public func endFind(keepingPassage: Bool = true) {
        if keepingPassage, let selected = find?.selected, place == selected.id.block,
           let block = blocks.first(where: { $0.id == selected.id.block }) {
            switch block.content {
            case .prose:
                readingPassage = selected
            case .row(let row, _):
                if case .user = row.content { readingPassage = selected }
            default:
                break
            }
        }
        stopSearchingEarlier()
        resetFindWork()
        boardHitUnavailable = false
        find = nil
        transcript.enableFullSearch(false)
        arrange()
    }

    private func startSearch(direction: Int, all: Bool = false) {
        guard let find, !findWords(find.query).isEmpty, !searchingEarlier else { return }
        if findPending || findSearching {
            pendingFindNavigation.append(FindNavigation(direction: direction, all: all))
            return
        }
        if showingLocatedHistory {
            guard !find.results.isEmpty else { return }
            let current = find.current ?? (direction < 0 ? 0 : -1)
            let next = (current + direction + find.results.count) % find.results.count
            revealMatch(at: next)
            return
        }
        searchBoundary = find.selected?.id
        searchDirection = direction
        seekingAll = all
        searchFailed = false
        if thread.isConnectionReady { releaseSearch = thread.olderPages.activate("find") }
        searchingEarlier = true
        continueSearchingEarlier()
    }

    /// Applies Find navigation queued while an earlier page was being searched.
    private func resumePendingFindNavigation() {
        guard !findPending, !findSearching else { return }
        while !searchingEarlier, !pendingFindNavigation.isEmpty {
            let action = pendingFindNavigation.removeFirst()
            startSearch(direction: action.direction, all: action.all)
        }
    }

    public func stopSearchingEarlier() {
        guard searchingEarlier else { return }
        thread.olderPages.cancel("find")
        releaseSearch?()
        releaseSearch = nil
        searchedCursor = nil
        searchBoundary = nil
        bodySearch?.cancel()
        bodySearch = nil
        seekingAll = false
        wrappingForward = false
        searchingEarlier = false
    }

    private func continueSearchingEarlier() {
        guard searchingEarlier, var find else { return }
        let boundary = searchBoundary.flatMap { id in find.results.firstIndex { $0.id == id } }
        let next = boundary.map { $0 + searchDirection } ?? (searchDirection < 0 ? find.results.count - 1 : 0)
        let candidate = find.results.indices.contains(next) ? find.results[next] : nil
        if !thread.isConnectionReady {
            if (!seekingAll || wrappingForward), !find.results.isEmpty {
                find.current = candidate != nil ? next : (searchDirection > 0 ? 0 : find.results.count - 1)
                self.find = find
            }
            stopSearchingEarlier()
            resumePendingFindNavigation()
            return
        }
        if bodySearch != nil { return }
        func position(_ block: String?) -> ThreadItemPosition? {
            guard let block else { return nil }
            return blocks.first { $0.id == block }?.position
        }
        let start = position(searchBoundary?.block)
        let finish = position(candidate?.id.block)
        let outside = searchDirection < 0 ? ComparisonResult.orderedDescending : .orderedAscending
        let unread = seekingAll ? unreadBodyPositions : unreadBodyPositions.filter {
            if let start, comparePositions($0, start) == outside { return false }
            if let finish, comparePositions(finish, $0) == outside { return false }
            return true
        }
        if !unread.isEmpty {
            let batch = searchDirection < 0 ? Array(unread.suffix(24).reversed()) : Array(unread.prefix(24))
            bodySearch = Task { [weak self] in
                guard let self else { return }
                do { try await thread.hydrateBodies(at: batch) }
                catch {
                    guard !Task.isCancelled else { return }
                    if !thread.isConnectionReady { continueSearchingEarlier(); return }
                    searchFailed = true
                    stopSearchingEarlier()
                    return
                }
                guard !Task.isCancelled else { return }
                bodySearch = nil
                transcript.project()
                arrange()
            }
        } else if candidate != nil, !seekingAll {
            find.current = next
            self.find = find
            stopSearchingEarlier()
            resumePendingFindNavigation()
        } else if !seekingAll, searchDirection > 0, thread.model?.olderCursor != nil {
            // The next hit after the newest is the oldest hit in the whole
            // conversation, which may still be several outline pages away.
            wrappingForward = true
            seekingAll = true
            continueSearchingEarlier()
        } else if thread.model?.olderCursor == nil || thread.olderPages.state.permanent {
            searchFailed = thread.olderPages.state.permanent
            if (!seekingAll || wrappingForward), !find.results.isEmpty {
                find.current = searchDirection > 0 ? 0 : find.results.count - 1
                self.find = find
            }
            stopSearchingEarlier()
            resumePendingFindNavigation()
        } else if let cursor = thread.model?.olderCursor, cursor != searchedCursor {
            searchedCursor = cursor
            thread.olderPages.request("find")
        }
    }

    private var unreadBodyPositions: [ThreadItemPosition] = []

    private func updateBodyDemand(rows: [TranscriptRow], blocks: [TranscriptBlock]) {
        let omitted = Dictionary((thread.model?.history?.turns ?? []).lazy.flatMap(\.items).compactMap {
            item -> (ThreadItemPosition, BodyDemand)? in
            guard item.bodyOmitted == true, let position = item.position else { return nil }
            return (position, BodyDemand(position: position, version: item.version))
        }, uniquingKeysWith: { _, latest in latest })
        var unread: [ThreadItemPosition] = []
        var viewport: [String: BodyDemand] = [:]
        if !omitted.isEmpty {
            for row in rows {
                if case .run(let run) = row.content {
                    unread += run.steps.compactMap { $0.position }.filter { omitted[$0] != nil }
                } else if let position = row.position, omitted[position] != nil {
                    unread.append(position)
                }
            }
            for block in blocks {
                guard let position = block.position, let body = omitted[position] else { continue }
                switch block.content {
                case .prose: viewport[block.id] = body
                case .row(let row, let open):
                    switch row.content {
                    // A folded thought's line shows words which, without the
                    // hub's preview, only its body has; a folded call shows nothing of its,
                    // unless it is a row that goes to an agent.
                    case .activity(let activity) where !open && activity.family != .reasoning:
                        if goesToAnAgent(row) { viewport[block.id] = body }
                    case .activity, .user, .notice, .note, .failure: viewport[block.id] = body
                    default: break
                    }
                case .step(let row, let open):
                    if open || goesToAnAgent(row), case .activity = row.content { viewport[block.id] = body }
                default: break
                }
            }
        }
        if unreadBodyPositions != unread { unreadBodyPositions = unread }
        if viewportBodies != viewport { viewportBodies = viewport }
    }

    /// Whether the row is drawn as a link to its agent (`AgentLink`), which
    /// never opens, so its own line needs what the call's body says.
    private func goesToAnAgent(_ row: TranscriptRow) -> Bool {
        guard !row.heldByFind, case .activity(let activity) = row.content,
              AgentLink.covers(activity.toolName ?? ""), let model = thread.model else { return false }
        return AgentLink(activity, agents: model.agentResolver.inlineAgents(for: activity.item)) != nil
    }

    /// Finds again after the blocks changed, staying on the match the person
    /// was on while it still matches.
    private func refreshFind() {
        guard let find else {
            resetFindWork()
            return
        }
        let words = findWords(find.query)
        guard !words.isEmpty else {
            resetFindWork()
            if !find.results.isEmpty || find.current != nil {
                var empty = find
                empty.results = []
                empty.current = nil
                self.find = empty
            }
            return
        }
        // A scan already running publishes its snapshot, then scans any
        // blocks that changed while it ran.
        if findSearch != nil { return }
        if findPublishedVersion == blocksVersion, pendingFindSelection == nil { return }
        scheduleFindSearch(query: find.query, words: words, selection: pendingFindSelection ?? .refresh)
    }

    /// A reply's parsed words changed without changing its blocks, so Find's
    /// snapshot is stale even though the block list is equal.
    private func findTextChanged() {
        guard !closed, find != nil else { return }
        blocksVersion += 1
        refreshFind()
    }

    // MARK: Following the transcript

    /// The scope closed: nothing is arranged from now on.
    func close() {
        stopSearchingEarlier()
        resetFindWork()
        cancelBoardHit()
        locatedHistoryLoad?.cancel()
        closed = true
    }

    /// Runs `arrange()` after every change to what an arrangement reads.
    private func follow() {
        withObservationTracking {
            _ = transcript.rows
            _ = transcript.searchRows
            _ = transcript.verbosity
            _ = transcript.phoneLevelChanges
            _ = transcript.opening
            _ = transcript.loaded
            _ = transcript.displayInstance
            _ = transcript.pending
            _ = transcript.dockShowsWaiting
            _ = thread.unplacedWarnings
            _ = thread.isConnectionReady
            _ = thread.isReading
            _ = thread.model?.olderCursor
            _ = thread.olderPages.state
            // A streaming reply gains and loses rows as it is parsed.
            for reply in replies.values where reply.streaming { _ = reply.content.rows }
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, !self.closed else { return }
                if self.searchingEarlier {
                    if !self.thread.isConnectionReady { self.continueSearchingEarlier() }
                    self.transcript.project()
                }
                self.arrange()
                self.follow()
            }
        }
    }

    private func arrange() {
        let indexed = boardHit.flatMap { hit in
            readingTurns?.lazy.flatMap(\.items).first { $0.transcriptKey == hit.transcriptKey }
        }
        // The wire model may publish a page before SessionTranscript's own
        // observation projects it. Resolve against the new rows, never a
        // previous arrangement that cannot contain the just-arrived item.
        if let indexed, indexed.bodyOmitted != true, !showingLocatedHistory { transcript.project() }
        let displayChanged = arrangedInstance != transcript.displayInstance
        if displayChanged || (isReady && !transcript.loaded) {
            resetFindWork()
            if displayChanged, var find = self.find {
                if !find.results.isEmpty || find.current != nil {
                    find.results = []
                    find.current = nil
                    self.find = find
                }
            }
            if let find = self.find {
                findPending = !findWords(find.query).isEmpty
            }
            arrangedInstance = transcript.displayInstance
            blocks = []
            blocksVersion += 1
            replies = [:]
            isReady = false
        }
        guard transcript.loaded else { return }
        // An outline page far from the target need not rebuild the transcript
        // and parse every intermediate reply just to ask for the next page.
        if isReady, boardHit != nil, indexed == nil || indexed?.bodyOmitted == true {
            continueBoardHit()
            return
        }
        let rows = rowsForDisplay()
        let changesDetail = arrangedVerbosity != transcript.verbosity
        let levelChanges = transcript.phoneLevelChanges
        if foldsChecked != levelChanges {
            // A level change made on this phone sets every fold and preview
            // back to the level's defaults: one made since these were saved,
            // or one that changes the level this arrangement shows. A level
            // from the hub resets nothing.
            //
            // The count is taken once, here. The transcript projects it with
            // the level it came with, so the arrangement that first sees it
            // also sees that level.
            if foldsChecked != nil, arrangedVerbosity == nil || changesDetail {
                opened.removeAll()
                if !previewGrowth.isEmpty { previewGrowth.removeAll() }
            }
            foldsChecked = levelChanges
            saveFolds()
        }
        parseReplies(of: rows)
        // A settled reply still being parsed has no rows to show yet. The
        // arrangement on screen stands until it has; its parse arranges again.
        guard replies.values.allSatisfy({ $0.streaming || $0.parsing == 0 }) else { return }

        let found = disclosuresForFind(in: rows)
        let arranged = TranscriptBlock.arrange(
            rows: rows,
            opened: opened,
            findDisclosures: found.disclosures,
            heldByFind: found.held,
            verbosity: transcript.verbosity,
            dividerTurnId: dividerTurnId,
            pending: showingLocatedHistory
                ? nil : transcript.pending.inTranscript(dockShowsWaiting: transcript.dockShowsWaiting),
            warnings: warnings,
            // The live tail's failure, wherever it shows: a located window
            // that reaches the end holds the same turn.
            retryableFailureTurnId: retryableFailureTurnId,
            reply: { [replies] in replies[$0]?.content })
        // Either side can be open by default. Remember that choice before the
        // divider moves, using saved folds rather than Find's temporary reveals.
        if transcript.verbosity.actionGroupOpensByDefault, dividerTurnId != nil, !opened.isEmpty,
            let divider = arranged.firstIndex(where: { if case .seenDivider = $0.content { true } else { false } }),
            let above = arranged[..<divider].last(where: { $0.memberOf == nil }), !above.actionFoldIDs.isEmpty,
            let below = arranged[(divider + 1)...].first, !below.actionFoldIDs.isEmpty {
            let before = above.actionFoldIDs.compactMap { opened[$0] }
            let after = below.actionFoldIDs.compactMap { opened[$0] }
            if before.isEmpty != after.isEmpty, !before.contains(true), !after.contains(true) {
                opened[before.isEmpty ? above.id : below.id] = true
                saveFolds()
            }
        }
        // If the preset hides the passage itself, keep the nearest surviving
        // passage. This work is only needed when the person changes presets.
        var nextPlace: String?
        if changesDetail, !isFollowing, let anchor = startBlockID, !arranged.contains(where: { $0.id == anchor }),
           let old = blocks.firstIndex(where: { $0.id == anchor }) {
            let remaining = Set(arranged.map(\.id))
            nextPlace = blocks[old].rowKey.flatMap { blockHolding($0, in: arranged) }
                ?? blocks[old...].first(where: { remaining.contains($0.id) })?.id
                ?? blocks[..<old].last(where: { remaining.contains($0.id) })?.id
        }
        if arranged != blocks {
            blocks = arranged
            blocksVersion += 1
        }
        updateBodyDemand(rows: transcript.searchRows ?? rows, blocks: arranged)
        if let nextPlace { settled(on: nextPlace) }
        if changesDetail { arrangedVerbosity = transcript.verbosity }
        noticeSends(showingLocatedHistory ? [] : transcript.pending.shown, firstArrangement: !isReady)
        if !isReady {
            isReady = true
            // A person who comes back to a saved place left the end here.
            if !isFollowing { endWhenLeft = endKey }
        }
        let news = !isFollowing && endWhenLeft != nil && endKey != endWhenLeft
        if news != hasNewBelow { hasNewBelow = news }
        refreshFind()
        if !findSearching { continueSearchingEarlier() }
        continueBoardHit()
    }

    /// Saves what the person opened, except the warnings the thread could
    /// not place in a turn: those stay in `opened` while this thread store
    /// lives, and a later store's warnings reuse their ids.
    private func saveFolds() {
        guard let foldsChecked else { return }
        let kept = opened.filter { !UnplacedWarning.isBlockID($0.key) }
        transcript.folds = kept.isEmpty && previewGrowth.isEmpty
            ? nil : SessionTranscript.Folds(phoneLevelChanges: foldsChecked, opened: kept, grown: previewGrowth)
    }

    /// The turn whose failure Retry can act on: the latest turn, while it is
    /// the conversation's live tail and failed.
    private var retryableFailureTurnId: String? {
        guard let model = thread.model, let turn = model.turns.last, turn.error != nil,
              isLatestRetryTurn(model, failedTurnId: turn.id) else { return nil }
        return turn.id
    }

    /// Keep the reading preset's normal rows. Find can temporarily reveal a
    /// matching thought, notice or tool that the preset otherwise leaves out.
    private func rowsForDisplay() -> [TranscriptRow] {
        if let locatedHistory {
            return transcript.rows(inLocatedHistory: locatedHistory.turns)
        }
        guard let all = transcript.searchRows, let query = find?.query.trimmingCharacters(in: .whitespacesAndNewlines),
              !query.isEmpty else { return transcript.rows }
        var shown = Set<String>()
        for row in transcript.rows {
            shown.insert(row.key)
            if case .run(let run) = row.content { shown.formUnion(run.steps.map(\.key)) }
        }
        func visible(_ row: TranscriptRow) -> TranscriptRow? {
            if shown.contains(row.key) { return row }
            guard TranscriptMatch.exists(for: query, in: row) else { return nil }
            var revealed = row
            revealed.revealedByFind = true
            return revealed
        }
        return all.compactMap { row in
            guard case .run(var run) = row.content else { return visible(row) }
            run.steps = run.steps.compactMap(visible)
            guard !run.steps.isEmpty else { return nil }
            var row = row
            row.content = .run(run)
            return row
        }
    }

    /// Find reveals downloaded matches until the person toggles the call for
    /// this query. `held` is every row whose words match, toggled or not:
    /// Find holds it for as long as it matches.
    private func disclosuresForFind(in rows: [TranscriptRow]) -> (disclosures: [String: Bool], held: Set<String>) {
        guard let find else { return ([:], []) }
        let query = find.query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !query.isEmpty else { return ([:], []) }
        var result: [String: Bool] = [:]
        var held: Set<String> = []
        func reveal(_ row: TranscriptRow, group: String? = nil) {
            guard TranscriptMatch.exists(for: query, in: row) else { return }
            held.insert(row.key)
            // A row only Find reveals opens no stretch.
            if let group, !row.revealedByFind { result[group] = true }
            guard !find.manuallyToggledCalls.contains(row.key) else { return }
            if case .notice(let notice) = row.content, let fragments = notice.notifications {
                // A notification that folds opens apart from the others the
                // steer delivers; one that goes somewhere has nothing to open.
                for (index, fragment) in fragments.enumerated() {
                    guard case .notification(let notification) = fragment else { continue }
                    let facts = NotificationRowFacts(notification)
                    guard facts.isNotice, TranscriptMatch.exists(for: query, in: facts.searchText) else { continue }
                    result[TranscriptBlock.notificationFoldID(steer: row.key, index)] = true
                }
            } else if case .activity(let activity) = row.content, activity.family != .reasoning, activity.item.bodyOmitted == true {
                // An untouched outline stays folded even at a preset that opens calls by default.
                if opened[row.key] == nil { result[row.key] = false }
            } else {
                result[row.key] = true
            }
        }
        for arranged in arrangedRows(rows, dividerTurnId: dividerTurnId, warnings: warnings) {
            switch arranged {
            case .row(let row):
                switch row.content {
                case .run(let run):
                    for step in run.steps { reveal(step) }
                case .activity, .failure, .notice:
                    reveal(row)
                default: break
                }
            case .step(let step):
                reveal(step)
            case .group(let ids, let members):
                for member in members { reveal(member, group: ids[0]) }
            }
        }
        // A warning with no place in a turn folds what it says under its
        // line, and Find opens it as it opens a notice.
        for warning in warnings
        where warning.facts?.opens == true && TranscriptMatch.exists(for: query, in: warning.searchText) {
            result[warning.blockID] = true
        }
        return (result, held)
    }

    /// Counts a message of this phone's own that just began to wait: the
    /// person sent it, and wants to see it go.
    private func noticeSends(_ rows: [PendingRow], firstArrangement: Bool) {
        var waiting = Set<String>()
        for row in rows where row.sentHere { waiting.insert(row.id) }
        if !firstArrangement, !waiting.isSubset(of: ownWaiting) { sends += 1 }
        ownWaiting = waiting
    }

    /// Gives each reply's newest source to its parser, and forgets the
    /// replies the transcript no longer holds.
    private func parseReplies(of rows: [TranscriptRow]) {
        var held = Set<String>()
        for row in rows {
            guard case .assistant(let message) = row.content else { continue }
            let key = row.key
            held.insert(key)
            let reply: Reply
            if let known = replies[key] {
                reply = known
            } else {
                reply = Reply()
                replies[key] = reply
            }
            guard reply.source != message.markdown || reply.streaming != message.streaming else { continue }
            reply.source = message.markdown
            reply.streaming = message.streaming
            let parse = reply.content.update(message.markdown, isStreaming: message.streaming)
            if message.streaming {
                reply.pendingRowsParse = parse
                if reply.rowsWait == nil {
                    reply.rowsWait = Task { [weak self, weak reply] in
                        defer { reply?.rowsWait = nil }
                        while let parse = reply?.pendingRowsParse {
                            reply?.pendingRowsParse = nil
                            await parse.value
                            guard let self, !self.closed else { return }
                            self.findTextChanged()
                        }
                    }
                }
                continue
            }
            reply.parsing += 1
            Task { [weak self] in
                await parse.value
                reply.parsing -= 1
                guard let self, !self.closed, reply.parsing == 0 else { return }
                self.findTextChanged()
                self.arrange()
            }
        }
        // Keep the live blocks parsed while the historical window is on
        // screen so returning can restore the saved block on the first layout.
        if !showingLocatedHistory, held.count != replies.count {
            replies = replies.filter { held.contains($0.key) }
        }
    }
}
