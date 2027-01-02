import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// What the app shows for the state it is in: first run with no hub, the
/// Board and a conversation with one, or the one screen that says why the
/// app cannot talk to its hub. The sheets are attached here, once, so they
/// show over any of them, and so is what marks an alert's arrival.
struct AppShell: View {
    let app: AppModel
    @State private var sharedItems = SharedItems()
    @Environment(\.scenePhase) private var scenePhase

    var body: some View {
        @Bindable var router = app.router
        content
            .alertArrival(app: app)
            .unreachableAnnouncement(app: app)
            // A pairing left unfinished in a sheet does not wait behind it.
            .sheet(item: $router.sheet, onDismiss: {
                app.pairing.cancel()
                if scenePhase == .active { sharedItems.offerPending(in: app) }
            }) { sheet in
                SheetContent(app: app, sheet: sheet)
                    .environment(app)
                    .environment(sharedItems)
            }
            .environment(sharedItems)
            .task(id: scenePhase) {
                if scenePhase == .active { sharedItems.offer(in: app) }
            }
            .onChange(of: app.hub?.hub.id) { _, _ in
                if scenePhase == .active { sharedItems.offer(in: app) }
            }
            .modifier(ShortcutEditingFocus())
    }

    @ViewBuilder private var content: some View {
        if let hub = app.hub {
            switch hub.reach {
            case .credentialRefused, .appNeedsUpdate, .hubNeedsUpdate:
                HubTakeover(app: app, reach: hub.reach)
            case .connecting, .connected, .unreachable, .paused:
                MainSplit(app: app, hub: hub)
                    // A new hub is a new Board and a new conversation.
                    .id(ObjectIdentifier(hub))
            }
        } else {
            switch app.hubs.phase {
            case .ready:
                PairingView(flow: app.pairing, exploreWithoutHub: { app.exploreDemo() })
            case .loading:
                // The root's paper, for the moment the saved hubs take to
                // read.
                Color.clear
            case .unavailable:
                KeychainWaiting()
            }
        }
    }
}

/// The Board beside the conversation. In a narrow window the two collapse
/// into one stack, and the selected session decides which is on top.
private struct MainSplit: View {
    let app: AppModel
    let hub: HubScope

    @Environment(\.horizontalSizeClass) private var horizontalSizeClass
    @Environment(\.layoutDirection) private var layoutDirection
    /// Which columns a window that is not collapsed shows: both where there
    /// is room for two, unless the person collapsed the Board themselves.
    @State private var choice = SplitColumnsChoice()
    private enum KeyboardSheet: String, Identifiable {
        case palette, shortcuts
        var id: Self { self }
    }
    @State private var keyboardSheet: KeyboardSheet?
    @State private var afterKeyboardSheet: (() -> Void)?
    /// What the split view shows. It is the split view's to write as well
    /// as ours: one it changed while the window took a new shape is told
    /// the chosen columns again, and only a change of this value tells it.
    @State private var shown = NavigationSplitViewVisibility.automatic
    /// The window's width, once measured.
    @State private var width: CGFloat?

    var body: some View {
        GeometryReader { proxy in
            let file = app.router.sideDocument
            let width = proxy.size.width
            let fold = proxy.reservedRegions(kind: .division).map(\.frame).first {
                $0.height > $0.width && $0.minX > 0 && $0.maxX < width
            }
            let gap = fold?.width ?? 1
            let first = fold.map { layoutDirection == .leftToRight ? $0.minX : width - $0.maxX } ?? max(0, (width - gap) / 2)
            HStack(spacing: 0) {
                split.frame(width: file == nil ? width : first)
                if let file {
                    Rectangle().fill(fold == nil ? Theme.edge : Theme.paper).frame(width: gap).accessibilityHidden(true)
                    documentPane(file)
                }
            }
        }
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { measured in
            width = measured
            measure()
        }
        .onChange(of: horizontalSizeClass) { measure() }
        .onChange(of: app.router.selectedSession, initial: true) {
            choice.selectionChanged()
            showChosenColumns()
        }
        .shortcutCommands(shellShortcuts)
        .environment(\.shortcutPresentationActive, app.router.sheet == nil && keyboardSheet == nil)
        .sheet(item: $keyboardSheet, onDismiss: {
            let action = afterKeyboardSheet
            afterKeyboardSheet = nil
            if app.hub === hub, app.router.sheet == nil { action?() }
        }) { sheet in
            switch sheet {
            case .shortcuts: KeyboardShortcutSheet()
            case .palette:
                if let ref = app.router.visibleConversation {
                    SessionScopeReader(hub: hub, ref: ref) { scope in palette(scope) }
                } else { palette(nil) }
            }
        }
    }

    private func palette(_ scope: SessionScope?) -> some View {
        CommandPalette(app: app, hub: hub, scope: scope, showShortcuts: { keyboardSheet = .shortcuts },
            nextNeedsYou: openNextWaiting) { action in
                afterKeyboardSheet = action
                keyboardSheet = nil
            }
    }

    private var shellShortcuts: [ShortcutAction: () -> Void] {
        var actions: [ShortcutAction: () -> Void] = [
            .settings: { app.router.present(.settings) },
            .shortcuts: { keyboardSheet = .shortcuts },
            .palette: {
                // Commit the underlying editor's focus change before the
                // presented palette requests the same physical keyboard.
                UIApplication.shared.sendAction(#selector(UIResponder.resignFirstResponder), to: nil, from: nil, for: nil)
                keyboardSheet = .palette
            },
            .attention: openNextWaiting,
            .nextLive: { switchSession(in: orderedLiveRefs, by: 1) },
            .previousLive: { switchSession(in: orderedLiveRefs, by: -1) }
        ]
        if choice.roomy == true && app.router.selectedSession != nil && app.router.sideDocument == nil {
            actions[.sidebar] = {
                choice.splitViewShows(shown == .detailOnly ? .boardAndConversation : .conversationOnly, hasSelection: true)
                showChosenColumns()
            }
        }
        return actions
    }

    private var orderedLiveRefs: [String] {
        let bands = hub.board.bands
        return (bands.needsYou + bands.working + bands.waiting + bands.idle).map(\.ref)
    }

    private func openNextWaiting() {
        if let target = hub.deck.next(from: app.visibleSessionScope) {
            app.router.openOrPop(to: target)
        }
    }

    private func switchSession(in refs: [String], by step: Int) {
        guard !refs.isEmpty else { return }
        let current = app.router.selectedSession.flatMap { refs.firstIndex(of: $0) } ?? (step > 0 ? -1 : 0)
        let target = refs[(current + step + refs.count) % refs.count]
        if target != app.router.selectedSession { app.router.open(target) }
    }

    private func documentPane(_ file: WorkingFile) -> some View {
        NavigationStack {
            PushedView(hub: hub, push: .document(file))
                .id(file)
                .toolbar {
                    ToolbarItem(placement: .topBarLeading) {
                        Button("Close file", systemImage: "xmark") {
                            if app.router.sideDocument == file { app.router.path.removeLast() }
                        }
                        .accessibilityIdentifier("file.closeBeside")
                    }
                }
        }
        .frame(maxWidth: .infinity)
    }

    private var split: some View {
        let hasSelection = app.router.selectedSession != nil
        let columns = Binding<NavigationSplitViewVisibility>(
            get: { app.router.sideDocument == nil ? shown : .detailOnly },
            set: { shown in
                guard app.router.sideDocument == nil else { return }
                self.shown = shown
                switch shown {
                case .detailOnly: choice.splitViewShows(.conversationOnly, hasSelection: hasSelection)
                case .all, .doubleColumn: choice.splitViewShows(.boardAndConversation, hasSelection: hasSelection)
                default: break
                }
            })
        // A collapsed split view shows one column. Which one follows from the
        // selection, and the system going back to the Board clears it, so
        // there is no navigation state outside the router.
        let compactColumn = Binding<NavigationSplitViewColumn>(
            get: { app.router.selectedSession == nil ? .sidebar : .detail },
            set: { column in
                // SwiftUI can report the sidebar before it pops a pushed page.
                // Only Back from the conversation root returns to the Board.
                if column == .sidebar, horizontalSizeClass == .compact, app.router.conversationStack.isEmpty {
                    app.router.closeConversation()
                }
            })
        let collapsed = horizontalSizeClass == .compact
        return NavigationSplitView(columnVisibility: columns, preferredCompactColumn: compactColumn) {
            BoardView(hub: hub)
                // Side by side, the conversation's column carries the alert;
                // collapsed, whichever column is on top does.
                .safeAreaBar(edge: .top, spacing: 0) {
                    if collapsed { AlertBannerBar(app: app) }
                }
        } detail: {
            ConversationColumn(app: app, hub: hub, collapsed: collapsed,
                               showsConnection: collapsed || columns.wrappedValue == .detailOnly)
        }
        .navigationSplitViewStyle(.balanced)
    }

    /// Tells the split view the columns the choice holds.
    private func showChosenColumns() {
        let chosen: NavigationSplitViewVisibility =
            switch choice.columns(hasSelection: app.router.selectedSession != nil) {
            case .boardAndConversation: .all
            case .conversationOnly: .detailOnly
            case nil: .automatic
            }
        if shown != chosen { shown = chosen }
    }

    /// Takes the window's shape. A new shape gives the split view this
    /// update to report the columns it passes through on its way there,
    /// which are not the person's choice.
    private func measure() {
        guard let width else { return }
        choice.measured(regularWidth: horizontalSizeClass == .regular, width: width)
        app.router.allowsSideDocument = choice.roomy == true
        showChosenColumns()
        guard choice.settling else { return }
        Task { @MainActor in
            await Task.yield()
            choice.settled()
            // What the split view showed on its way into the new shape is
            // put back to the chosen columns.
            showChosenColumns()
        }
    }
}

/// The detail column: the selected conversation at the root of its own
/// stack, and whatever is pushed inside it.
private struct ConversationColumn: View {
    let app: AppModel
    let hub: HubScope
    /// Whether the split view shows one column at a time, so this column is
    /// either the whole window or off screen.
    let collapsed: Bool
    let showsConnection: Bool

    /// This column's own share of the conversation it shows. Going back to
    /// the Board clears the selection first and slides the conversation away
    /// after, and this share keeps it whole until it is off screen.
    @State private var shown: SessionScopeHandle?

    var body: some View {
        @Bindable var router = app.router
        NavigationStack(path: $router.conversationStack) {
            ZStack {
                if let scope = hub.conversation ?? leaving {
                    ConversationView(scope: scope)
                        .id(scope.ref)
                        .onDisappear {
                            if hub.conversation == nil { shown = nil }
                        }
                } else {
                    SessionLanding(router: app.router)
                }
            }
            .safeAreaBar(edge: .top, spacing: 0) { topBar }
            .navigationDestination(for: ConversationPush.self) { push in
                PushedView(hub: hub, push: push)
                    .safeAreaBar(edge: .top, spacing: 0) { topBar }
            }
        }
        .onChange(of: hub.conversation?.ref, initial: true) { _, ref in
            if let ref {
                // Dropping the old handle releases its share.
                shown = hub.open(ref)
            } else if !collapsed {
                shown = nil
            }
        }
        .onChange(of: collapsed) { wasCollapsed, isCollapsed in
            if wasCollapsed, !isCollapsed, app.router.selectedSession == nil,
               let ref = hub.recentConversations.first?.ref {
                app.router.open(ref)
            }
            if !collapsed, hub.conversation == nil { shown = nil }
        }
    }

    /// The conversation on its way off screen: the one this column still
    /// holds after the selection cleared. Side by side nothing slides away,
    /// so the column is empty at once.
    private var leaving: SessionScope? {
        collapsed ? shown?.scope : nil
    }

    /// What floats under this column's navigation bar: an alert when one
    /// arrives, and the line that says the hub is out of reach when the Board
    /// is not on screen to say it.
    private var topBar: some View {
        VStack(spacing: 0) {
            if showsConnection { ConnectionLine(app: app, hub: hub) }
            AlertBannerBar(app: app)
        }
    }
}

/// A view pushed inside the conversation's stack.
struct PushedView: View {
    let hub: HubScope
    let push: ConversationPush

    var body: some View {
        switch push {
        case .session(let ref), .delegate(let ref):
            SessionScopeReader(hub: hub, ref: ref) { scope in
                let isChild = push == .delegate(ref: ref) || scope.isDelegateConversation
                if !isChild || scope.canDriveDelegate {
                    ConversationView(scope: scope)
                        .id(scope.thread.model?.imageSessionId)
                } else {
                    ReadOnlyTranscript(scope: scope)
                }
            }
        case .jobLog(let ownerRef, let jobId):
            SessionScopeReader(hub: hub, ref: ownerRef) { scope in
                JobLogView(scope: scope, ownerRef: ownerRef, jobId: jobId)
            }
        case .evidence(let ref, let rowKey):
            SessionScopeReader(hub: hub, ref: ref) { scope in
                EvidenceView(scope: scope, rowKey: rowKey)
            }
        case let .files(workspace, directory):
            SessionScopeReader(hub: hub, ref: workspace.ref) { scope in
                WorkspaceFilesView(scope: scope, workspace: workspace, directory: directory)
            }
        case .document(let file):
            SessionScopeReader(hub: hub, ref: file.ref) { scope in
                WorkingFileView(scope: scope, file: file)
            }
        case .identifiers(_, let fields):
            IdentifiersPage(fields: fields)
        }
    }
}

/// An agent's transcript with no composer: its words can be selected, and
/// there is no draft to quote them into.
private struct ReadOnlyTranscript: View {
    let scope: SessionScope
    @State private var selecting: MessageSelection?
    @State private var duoRail = false

    var body: some View {
        TranscriptView(scope: scope)
            // With no dock here, the transcript draws what waits.
            .onAppear { scope.transcript.dockShowsWaiting = false }
            .sessionMarkdownLinks(scope: scope)
            .environment(\.messageQuotes, MessageQuoteActions(
                scope: scope, quoteFocus: nil, selecting: $selecting, quoteFailed: nil))
            .onGeometryChange(for: Bool.self) { ConversationRail.sitsBeside($0.safeAreaInsets) } action: { rail in
                duoRail = rail
            }
            .conversationTitle(scope: scope)
            .toolbarTitleDisplayMode(.inline)
            .toolbar { TranscriptToolbar(scope: scope, rail: duoRail) }
            .sheet(item: $selecting) { QuoteSelectionSheet(source: $0.source, quote: nil) }
    }
}

/// The content of a sheet the router presents.
private struct SheetContent: View {
    let app: AppModel
    let sheet: AppSheet

    var body: some View {
        switch sheet {
        case .sharedItems:
            SharedItemsSheet()
        case .newSession:
            if let hub = app.hub { NewSessionSheet(hub: hub) }
        case let .overview(ref, _, boardRow):
            if let hub = app.hub {
                SessionScopeReader(hub: hub, ref: ref) { scope in
                    OverviewSheet(scope: scope, hub: hub, boardRow: boardRow)
                }
            }
        case .settings:
            SettingsSheet()
        case .addHub:
            PairingSheet(flow: app.pairing) { app.router.dismissSheet() }
        }
    }
}
