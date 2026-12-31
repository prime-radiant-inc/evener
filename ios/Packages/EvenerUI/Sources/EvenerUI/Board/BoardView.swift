import EvenerCore
import EvenerDesign
import SwiftUI

/// The Board: every session on the hub, ordered by who needs the person.
/// It is the sidebar of the app's split view, inside that column's
/// navigation stack.
///
/// Top to bottom it is an inbox: the hub's name, the Needs-you deck, the
/// sessions at work, the ones at rest, what the person pinned, and the
/// projects. Every fact on it is the Board store's or the deck's; this
/// directory turns those into rows and words.
///
/// The view holds a `board.observe()` while it is on screen: the activity
/// pulse, rereads of project reads that never landed, and archive all need
/// one.
///
/// The search field's text belongs to the person. This view hosts the
/// field, so its body reads nothing that changes while they type besides
/// the text itself: the query, the results and the scroll position are read
/// by the views under it. Every update of this body hands the field its
/// binding again, and one that lands between a keystroke and the binding
/// catching up puts the older text back.
struct BoardView: View {
    @Environment(SharedItems.self) private var sharedItems
    let hub: HubScope

    @Environment(AppModel.self) private var app
    @State private var observation: BoardObservation?
    /// What the search field holds, as typed. The store keeps the query.
    @State private var searchText = ""
    @State private var isSearching = false
    @FocusState private var searchFocused: Bool
    @State private var masthead = BoardMastheadPosition()
    @State private var position = ScrollPosition()
    @State private var atEnd = false

    var body: some View {
        let name = app.hubName ?? hub.hub.name
        ScrollView {
            BoardScrollContent(hub: hub, name: name, isSearching: isSearching) {
                searchFocused = false
            }
            .id(ObjectIdentifier(hub))
        }
        .swipeActionsContainer()
        .scrollPosition($position)
        // Navigation changes the viewport before disappearance. Remember
        // the end at rest, while the Board still has its own insets.
        .onScrollPhaseChange { _, phase, context in
            guard phase == .idle else { return }
            let geometry = context.geometry
            atEnd = geometry.contentOffset.y > 0 && geometry.visibleRect.maxY >= geometry.contentSize.height
        }
        .onAppear {
            if atEnd { position.scrollTo(edge: .bottom) }
        }
        .scrollEdgeEffectStyle(.soft, for: .top)
        .onScrollGeometryChange(for: Bool.self) { geometry in
            geometry.contentOffset.y + geometry.contentInsets.top > 40
        } action: { [masthead] _, hasScrolledAway in
            masthead.hasScrolledAway = hasScrolledAway
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .searchable(
            text: $searchText, isPresented: $isSearching,
            prompt: Text("Search sessions and messages", comment: "Prompt of the Board's search field."))
        .searchFocused($searchFocused)
        .searchToolbarBehavior(.minimize)
        .onChange(of: ObjectIdentifier(hub)) { atEnd = false }
        .onChange(of: searchText) { hub.board.search.setQuery(searchText) }
        .onChange(of: isSearching) {
            atEnd = false
            if !isSearching {
                searchText = ""
                hub.board.search.setQuery("")
                hub.board.search.setIncludesSubagents(false)
            }
        }
        .onAppear {
            hub.board.search.setQuery(searchText)
            if observation == nil { observation = hub.board.observe() }
        }
        .onDisappear {
            observation?.end()
            observation = nil
        }
        // The hub's name heads the content, so the bar carries it only once
        // the masthead has scrolled away; the title still names this column
        // to VoiceOver and to Back.
        .navigationTitle(Text(verbatim: name))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .title) {
                BoardBarTitleSlot(name: name, masthead: masthead)
            }
            ToolbarItem(placement: .topBarLeading) {
                Button {
                    app.router.present(.settings)
                } label: {
                    Label {
                        Text("Settings", comment: "Toolbar button that opens Settings.")
                    } icon: {
                        Image(systemName: "gearshape")
                    }
                }
                .accessibilityIdentifier("board.settings")
            }
            DefaultToolbarItem(kind: .search, placement: .topBarTrailing)
            if !sharedItems.pending.isEmpty || sharedItems.problem != nil {
                ToolbarItem(placement: .secondaryAction) {
                    Button { app.router.present(.sharedItems) } label: {
                        Label("Shared items", systemImage: "tray.and.arrow.down")
                    }
                    .accessibilityIdentifier("board.sharedItems")
                }
            }
            ToolbarItem(placement: .primaryAction) {
                Button {
                    app.router.present(.newSession)
                } label: {
                    Label {
                        Text("New session", comment: "Toolbar button that opens the New session sheet.")
                    } icon: {
                        Image(systemName: "square.and.pencil")
                    }
                }
                .buttonStyle(.glassProminent)
                .accessibilityIdentifier("board.newSession")
            }
        }
        .accessibilityIdentifier("board")
    }
}

/// Whether the masthead has scrolled out from under the bar. A view state
/// of its own, read only by the bar's title, so scrolling updates the title
/// alone.
@MainActor
@Observable
private final class BoardMastheadPosition {
    var hasScrolledAway = false
}

/// What the Board's scroll view holds: the results while there are words
/// to search for, the Board otherwise.
private struct BoardScrollContent: View {
    let hub: HubScope
    let name: String
    let isSearching: Bool
    let stopEditingSearch: () -> Void
    @State private var filter: BoardBand?

    var body: some View {
        if isSearching, !hub.board.search.query.isEmpty {
            BoardSearchResults(hub: hub, stopEditingSearch: stopEditingSearch)
        } else {
            BoardContent(hub: hub, name: name, filter: $filter)
        }
    }
}

/// The bar's title slot. Beside a conversation the bar is narrow: the name
/// shows whole or not at all, never as its first two letters. The slot
/// stays occupied either way: the bar fades the content scrolling under it
/// only while it has a title.
private struct BoardBarTitleSlot: View {
    let name: String
    let masthead: BoardMastheadPosition

    var body: some View {
        ViewThatFits(in: .horizontal) {
            BoardBarTitle(name: name)
                .fixedSize()
            BoardBarTitle(name: name)
                .hidden()
        }
        .opacity(masthead.hasScrolledAway ? 1 : 0)
        .animation(.easeOut(duration: 0.18), value: masthead.hasScrolledAway)
        .accessibilityHidden(!masthead.hasScrolledAway)
    }
}

/// The hub's name as the bar sets it once the masthead has scrolled away.
private struct BoardBarTitle: View {
    let name: String

    var body: some View {
        Text(verbatim: name)
            .font(.system(.headline, design: .default, weight: .bold))
            .foregroundStyle(Theme.ink)
            .lineLimit(1)
    }
}

/// The Board itself, under its masthead.
private struct BoardContent: View {
    private struct SavedListRead: Equatable {
        let reach: HubReach
        let revision: Int
    }

    let hub: HubScope
    let name: String
    @Binding var filter: BoardBand?
    @Environment(AppModel.self) private var app
    @State private var saved: [SavedConversation] = []

    var body: some View {
        let board = hub.board
        let bands = board.bands
        let hasLive = !(bands.needsYou.isEmpty && bands.working.isEmpty && bands.waiting.isEmpty
            && bands.idle.isEmpty)
        let catalogs = board.manifest?.catalogs
        let projectCount = max((catalogs?.projects.count ?? 0) + (catalogs?.testRuns.count ?? 0)
            + (catalogs?.archivedProjects.count ?? 0), board.projects.rows.count)
        VStack(alignment: .leading, spacing: 0) {
            BoardMasthead(hub: hub, name: name)
                .padding(.bottom, 8)
            if filter == nil, hub.reach == .unreachable, !saved.isEmpty {
                DisclosureGroup {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        ForEach(saved) { conversation in
                            Button {
                                app.router.open(conversation.ref)
                            } label: {
                                Text(verbatim: conversation.title.isEmpty ? conversation.ref : conversation.title)
                                    .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                                    .contentShape(Rectangle())
                            }
                            .buttonStyle(.plain)
                        }
                    }
                } label: {
                    LabeledContent("On this iPhone") { Text(saved.count, format: .number) }
                }
                .padding(.horizontal, Metrics.pageMargin)
                .accessibilityIdentifier("board.savedConversations")
            }
            // Rows kept from an earlier connection show before this one's
            // first read lands; a first load shows the name and no more.
            if board.loaded || hasLive {
                BoardIndex(
                    needsYou: hub.deck.cards.count, bands: bands,
                    hasMoreLiveSessions: board.live.remaining > 0, hasMoreNeedsYou: !hub.deck.complete,
                    selection: $filter)
                if filter == nil || filter == .needsYou {
                    if !hub.deck.cards.isEmpty, app.offersNotifications {
                        BoardNotificationOffer(app: app)
                            .padding(.horizontal, Metrics.pageMargin)
                            .padding(.top, Space.m)
                    }
                    BoardDeck(hub: hub, saysWhenEmpty: hasLive || filter == .needsYou)
                }
                if filter == nil, !hasLive {
                    BoardInvitation(hasEarlierSessions: projectCount > 0)
                }
                if filter != .needsYou {
                    ForEach([BoardBand.working, .waiting, .idle], id: \.self) { band in
                        if filter == nil || filter == band {
                            BoardBandSection(hub: hub, band: band, rows: bands[band])
                        }
                    }
                    // The first match can be on a later page. Keep the end
                    // visible even when no section has anything to show yet.
                    if board.live.remaining > 0 {
                        BoardPageEnd(progress: board.live.rows.count) { await board.loadMoreLive() }
                    }
                    if let filter, bands[filter].isEmpty {
                        if board.live.failed {
                            BoardFirstLoadNote(board: board)
                        } else if board.live.remaining == 0, board.live.loaded {
                            Text("No sessions match this filter.")
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                                .padding(.horizontal, Metrics.pageMargin)
                                .padding(.top, Space.m)
                                .accessibilityIdentifier("board.filter.empty")
                        }
                    }
                }
                if filter == nil {
                    BoardPinnedSections(hub: hub)
                    if projectCount > 0 {
                        BoardProjectsSection(hub: hub)
                            .padding(.top, BoardMetrics.sectionGap)
                    }
                }
            } else {
                BoardFirstLoadNote(board: board)
            }
        }
        // The masthead alone is narrower than the column, and the Board
        // starts at the leading edge whatever it holds.
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.bottom, 32)
        .task(id: SavedListRead(reach: hub.reach, revision: hub.downloadedHistoryRevision)) {
            if hub.reach == .unreachable {
                let conversations = await hub.savedConversations()
                if !Task.isCancelled { saved = conversations }
            }
        }
    }
}

/// What a hub with nothing live shows: one true line, and the way to start
/// a session.
private struct BoardInvitation: View {
    /// The hub has projects, so sessions have run on it before.
    let hasEarlierSessions: Bool

    @Environment(AppModel.self) private var app

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            VStack(alignment: .leading, spacing: 6) {
                Group {
                    if hasEarlierSessions {
                        Text("Nothing is running", comment: "Heading of the Board when the hub has no live session.")
                    } else {
                        Text("No sessions yet", comment: "Heading of the Board when the hub has never run a session.")
                    }
                }
                .textStyle(.sectionTitle)
                .foregroundStyle(Theme.ink)
                .accessibilityAddTraits(.isHeader)
                Text(
                    "Start one, and an agent gets to work on your computer while you do something else.",
                    comment: "Invitation on the Board when the hub has no live session.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
            }
            Button {
                app.router.present(.newSession)
            } label: {
                Label {
                    Text("New session", comment: "Button that opens the New session sheet.")
                } icon: {
                    Image(systemName: "square.and.pencil")
                }
            }
            .buttonStyle(.ink)
            .accessibilityIdentifier("board.invitation.newSession")
        }
        .padding(.horizontal, Metrics.pageMargin)
        .padding(.top, 6)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.invitation")
    }
}

/// Before the Board's first read lands there is nothing to show, and nothing
/// is shown, unless the read cannot land: then one line says why.
private struct BoardFirstLoadNote: View {
    let board: BoardStore

    var body: some View {
        if board.servesNavigation == false || board.failed {
            Group {
                if board.servesNavigation == false {
                    Text(
                        "This hub lists its sessions in a form this version of the app can't read.",
                        comment: "Shown when the hub's navigation is a version the app does not read.")
                } else {
                    Text(
                        "Couldn't load this hub's sessions. Trying again.",
                        comment: "Shown when the Board's first read failed and is being retried.")
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .padding(.horizontal, Metrics.pageMargin)
            .accessibilityIdentifier("board.note")
        }
    }
}
