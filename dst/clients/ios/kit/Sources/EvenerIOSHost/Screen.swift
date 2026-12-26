import EvenerCore
import Foundation

/// What the app's views do by being on screen, without SwiftUI: the calls
/// `BoardView`, `ConversationColumn`, `ConversationView`, `ConversationDock`,
/// `TranscriptView` and `NewSessionSheet` make when they appear, change and
/// go. An iPhone's compact width is assumed, where one column shows at a
/// time.
///
/// `update()` runs after the app settles, as SwiftUI updates its views after
/// a change, until nothing on screen changes anything.
@MainActor
final class Screen {
    /// How many transcript blocks fit on the screen.
    private static let blocksOnScreen = 12
    /// How long a Stop button takes to arm (`StopButton.armingDelay`).
    private static let stopArming = 500_000

    private let app: AppModel
    private let device: Device

    private var hub: HubScope?
    private var board: BoardObservation?
    var boardIsShown: Bool { board != nil }
    private var showsProjects = false
    private(set) var conversation: SessionScope?
    /// The conversation column's own share of the scope it shows.
    private var shown: SessionScopeHandle?
    private var page: Page?
    private var approvals = Refresh()
    private var permissions = Refresh()
    private var sheet: [Task<Void, Never>] = []
    /// Whether the New session form has been drawn with what it opens on. A
    /// form that is just appearing still changes its host and project.
    private(set) var formDrawn = false
    private var harnesses: (id: [String], task: Task<Void, Never>)?
    private(set) var stopShownAt: Int?
    /// The Stop press the app took, until the button goes.
    var stopPressed = false

    init(app: AppModel, device: Device) {
        self.app = app
        self.device = device
    }

    /// The transcript's page while it shows blocks.
    @MainActor
    private final class Page {
        let presentation: TranscriptPresentation
        /// The first block on screen, or nil at the live end.
        var top: String?
        var nearTop = false
        var first: String?
        var sends: Int
        var demand: [TranscriptPresentation.BodyDemand] = []
        var hydration: Task<Void, Never>?
        let thumbnails = Thumbnails()

        init(_ presentation: TranscriptPresentation) {
            self.presentation = presentation
            top = presentation.startBlockID
            sends = presentation.sends
        }
    }

    /// `.task(id: unconfirmed)`: reads the session again until the hub has
    /// settled a decision it never answered.
    private struct Refresh {
        var unconfirmed = false
        var task: Task<Void, Never>?
    }

    /// Brings the views up to date. Returns whether one of them called into
    /// the app.
    func update() -> Bool {
        var changed = false
        let current: HubScope? = app.hub.flatMap { hub in
            switch hub.reach {
            case .credentialRefused, .appNeedsUpdate, .hubNeedsUpdate: nil
            case .connecting, .connected, .unreachable, .paused: hub
            }
        }
        if current !== hub {
            leaveHub()
            hub = current
            changed = true
        }
        guard let hub else { return changed }

        // The Board is on screen while no conversation covers it.
        let showsBoard = app.router.selectedSession == nil
        if showsBoard, board == nil {
            hub.board.search.setQuery("")
            board = hub.board.observe()
            changed = true
        } else if !showsBoard, let board {
            board.end()
            self.board = nil
            changed = true
        }

        // Projects stands on the Board, scrolled to or not, once the Board has
        // something to show and the hub any project.
        let hasProjects = showsBoard && Self.hasProjects(hub.board)
        if hasProjects != showsProjects {
            showsProjects = hasProjects
            if hasProjects { hub.board.showProjects() }
            changed = true
        }

        if hub.conversation !== conversation {
            leaveConversation()
            if let scope = hub.conversation {
                shown = hub.open(scope.ref)
                conversation = scope
                scope.beganReading()
            }
            changed = true
        }
        if let conversation { changed = update(conversation) || changed }
        changed = updateSheet(hub) || changed
        return changed
    }

    func close() {
        leaveHub()
    }

    private func leaveHub() {
        leaveConversation()
        closeSheet()
        board?.end()
        board = nil
        showsProjects = false
        hub = nil
    }

    private static func hasProjects(_ board: BoardStore) -> Bool {
        let bands = board.bands
        guard board.loaded || !(bands.needsYou + bands.working + bands.waiting + bands.idle).isEmpty else { return false }
        if !board.projects.rows.isEmpty { return true }
        guard let catalogs = board.manifest?.catalogs else { return false }
        return catalogs.projects.count + catalogs.testRuns.count + catalogs.archivedProjects.count > 0
    }

    // MARK: The conversation

    private static let reader = "reader"
    private var stopReading: (@MainActor () -> Void)?

    private func leaveConversation() {
        closePage()
        approvals.task?.cancel()
        permissions.task?.cancel()
        approvals = Refresh()
        permissions = Refresh()
        stopShownAt = nil
        stopPressed = false
        conversation = nil
        let handle = shown
        shown = nil
        handle?.release()
    }

    private func closePage() {
        page?.hydration?.cancel()
        page?.thumbnails.close()
        page = nil
        stopReading?()
        stopReading = nil
    }

    private func update(_ scope: SessionScope) -> Bool {
        var changed = false
        let dock = Dock(scope)
        if dock.isShown, !scope.transcript.dockShowsWaiting {
            scope.transcript.dockShowsWaiting = true
            changed = true
        }
        if dock.showsStop != (stopShownAt != nil) {
            stopShownAt = dock.showsStop ? device.time : nil
            stopPressed = false
        }

        let presentation = scope.presentation
        if presentation.isReady != (page != nil) {
            changed = true
            if presentation.isReady {
                let page = Page(presentation)
                self.page = page
                stopReading = scope.thread.olderPages.activate(Self.reader)
                if page.top == nil { presentation.reachedEnd() } else { presentation.leftEnd() }
            } else {
                closePage()
            }
        }
        if let page { changed = update(page, of: scope) || changed }

        let decisions = scope.approvals, choices = scope.acpPermissions
        changed = refresh(&approvals, decisions.unconfirmed, { decisions.unconfirmed }, { await decisions.refresh() })
            || changed
        // The permission's buttons carry their own task, so it runs only
        // while they show.
        changed = refresh(&permissions, choices.unconfirmed && !choices.pending.isEmpty,
                          { choices.unconfirmed }, { await choices.refresh() }) || changed
        return changed
    }

    private func refresh(
        _ state: inout Refresh, _ unconfirmed: Bool, _ still: @escaping @MainActor () -> Bool,
        _ reread: @escaping @MainActor () async -> Void
    ) -> Bool {
        guard unconfirmed != state.unconfirmed else { return false }
        state.unconfirmed = unconfirmed
        state.task?.cancel()
        state.task = nil
        guard unconfirmed else { return false }
        state.task = Task { [device] in
            var failures = 0
            while still(), !Task.isCancelled {
                await reread()
                guard still() else { return }
                failures += 1
                do { try await device.sleep(for: RetryBackoff.delay(afterFailures: failures)) } catch { return }
            }
        }
        return true
    }

    private func update(_ page: Page, of scope: SessionScope) -> Bool {
        var changed = false
        let presentation = page.presentation
        if presentation.sends != page.sends {
            page.sends = presentation.sends
            scrollToEnd()
            changed = true
        }
        let blocks = presentation.blocks
        var start = max(0, blocks.count - Self.blocksOnScreen)
        if let top = page.top {
            if let index = blocks.firstIndex(where: { $0.id == top }) { start = min(index, start) } else { page.top = nil }
        }
        let onScreen = blocks[start...].prefix(Self.blocksOnScreen)
        changed = page.thumbnails.update(onScreen, of: scope, on: device) || changed
        let first = blocks.first?.id

        let nearTop = start == 0
        if nearTop, !page.nearTop || first != page.first {
            changed = readOlder(scope) || changed
        }
        page.nearTop = nearTop
        page.first = first

        let demand = presentation.visibleDemand(for: onScreen.map(\.id))
        if demand != page.demand {
            page.demand = demand
            page.hydration?.cancel()
            page.hydration = Task { await presentation.hydrateVisible(demand) }
            changed = true
        }
        return changed
    }

    private func readOlder(_ scope: SessionScope) -> Bool {
        let presentation = scope.presentation
        guard !presentation.isSeekingBoardHit, !presentation.showingLocatedHistory,
              let model = scope.thread.model, model.olderFrontier != .none else { return false }
        scope.thread.olderPages.request(Self.reader)
        return true
    }

    /// What the person sees of an image in the transcript.
    func shown(_ image: ItemImage) -> String { page?.thumbnails.shown(image) ?? promised(image.src) }

    /// The person scrolls to the top of what is loaded. Returns false when
    /// there is no transcript to scroll.
    func scrollToTop() -> Bool {
        guard let page, let scope = conversation, let first = page.presentation.blocks.first else { return false }
        if page.presentation.blocks.count > Self.blocksOnScreen {
            page.presentation.leftEnd()
            page.top = first.id
            page.presentation.settled(on: first.id)
        }
        page.nearTop = true
        page.first = first.id
        return readOlder(scope)
    }

    private func scrollToEnd() {
        guard let page else { return }
        page.presentation.leaveLocatedHistory()
        page.presentation.reachedEnd()
        page.top = nil
    }

    /// Whether the Stop button on screen takes a press.
    var stopIsArmed: Bool {
        guard let stopShownAt, !stopPressed else { return false }
        return device.time - stopShownAt >= Self.stopArming
    }

    // MARK: The New session sheet

    private func updateSheet(_ hub: HubScope) -> Bool {
        let launch = hub.launch
        guard app.router.sheet == .newSession else {
            guard !sheet.isEmpty else { return false }
            closeSheet()
            return true
        }
        var changed = false
        if sheet.isEmpty {
            sheet = [Task {
                if launch.storageProblem == .cannotLoad { await launch.retryStorage() }
                await launch.open()
                await launch.run()
            }]
            changed = true
        } else {
            formDrawn = true
        }
        let id = [launch.source, String(launch.isReady)]
        if harnesses?.id != id {
            harnesses?.task.cancel()
            harnesses = (id, Task { try? await launch.loadHarnesses() })
            changed = true
        }
        return changed
    }

    private func closeSheet() {
        for task in sheet { task.cancel() }
        sheet = []
        formDrawn = false
        harnesses?.task.cancel()
        harnesses = nil
    }
}

/// What the conversation's dock holds, by `ConversationView`'s rules.
@MainActor
struct Dock {
    let showsComposer: Bool
    /// A Stop button is on screen, the composer's own or the dock's.
    let showsStop: Bool
    let isShown: Bool

    init(_ scope: SessionScope) {
        let presentation = scope.presentation
        let actions = scope.composer.actions
        let reading = presentation.find != nil || presentation.showingLocatedHistory
        showsComposer = scope.showsComposer
        let alone = !showsComposer && actions.stop.isAvailable && !(!reading && scope.approvalTakesStopsPlace)
        showsStop = alone || (showsComposer && actions.primary == .stop)
        isShown = showsComposer || !scope.acpPermissions.pending.isEmpty || alone
            || !scope.transcript.pending.inDock.isEmpty
            || !scope.composer.heldByStop.isEmpty || !scope.composer.refused.isEmpty
    }
}
