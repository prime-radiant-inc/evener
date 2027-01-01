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

    var body: some View {
        let name = app.hubName ?? hub.hub.name
        ScrollView {
            BoardScrollContent(hub: hub, name: name, isSearching: isSearching) {
                searchFocused = false
            }
            .environment(masthead)
            .id(ObjectIdentifier(hub))
        }
        .swipeActionsContainer()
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
        .onChange(of: searchText) { hub.board.search.setQuery(searchText) }
        .onChange(of: isSearching) {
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
                BoardBarTitleSlot(name: name, masthead: masthead, hub: hub)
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

/// Only the bar title and the status line observe this scroll threshold.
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
    let hub: HubScope

    var body: some View {
        if masthead.hasScrolledAway, hub.reach == .unreachable {
            Label("Reconnecting", systemImage: "wifi.slash")
                .labelStyle(.iconOnly)
                .accessibilityIdentifier("connection.line")
        } else {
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
        let needed: Bool
        let revision: Int
    }

    let hub: HubScope
    let name: String
    @Binding var filter: BoardBand?
    @Environment(AppModel.self) private var app
    @AppStorage("board.groupProjectsByHost") private var hostFirst = false
    @State private var saved: [SavedConversation] = []

    var body: some View {
        let board = hub.board
        let bands = board.bands
        let hosts = Set(board.projects.rows.flatMap(\.boardHosts))
        let multipleHosts = hosts.count > 1 || (board.manifest?.sources.count ?? 0) > 1
        let recent = board.recentConversations(in: saved, deck: hub.deck, groupedByHost: hostFirst && multipleHosts)
        let hasLive = bands != BoardBands()
        let catalogs = board.manifest?.catalogs
        let projectCount = max((catalogs?.projects.count ?? 0) + (catalogs?.testRuns.count ?? 0)
            + (catalogs?.archivedProjects.count ?? 0), board.projects.rows.count)
        VStack(alignment: .leading, spacing: 0) {
            VStack(alignment: .leading, spacing: Space.xxs) {
                BoardMasthead(hub: hub, name: name)
                BoardUpdateLine(hub: hub)
            }
            .padding(.bottom, 8)
            if board.showsPinsAndProjects || !recent.isEmpty {
                BoardIndex(
                    needsYou: hub.deck.cards.count, bands: bands, recent: recent.count,
                    hasMoreLiveSessions: !board.liveComplete, hasMoreNeedsYou: !hub.deck.complete,
                    selection: $filter)
                if filter == nil || filter == .needsYou {
                    if !hub.deck.cards.isEmpty, app.offersNotifications {
                        BoardNotificationOffer(app: app)
                            .padding(.horizontal, Metrics.pageMargin)
                            .padding(.top, Space.m)
                    }
                    BoardDeck(hub: hub, saysWhenEmpty: hasLive || filter == .needsYou)
                }
                if filter == nil, board.loaded, !hasLive, recent.isEmpty {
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
                        } else if board.liveComplete {
                            Text("No sessions match this filter.")
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                                .padding(.horizontal, Metrics.pageMargin)
                                .padding(.top, Space.m)
                                .accessibilityIdentifier("board.filter.empty")
                        }
                    }
                }
                if filter == nil, board.showsPinsAndProjects {
                    BoardPinnedSections(hub: hub)
                    if projectCount > 0 {
                        BoardProjectsSection(hub: hub, hosts: hosts, multipleHosts: multipleHosts, hostFirst: $hostFirst)
                            .padding(.top, BoardMetrics.sectionGap)
                    }
                }
                if filter == nil, !recent.isEmpty {
                    BoardRecentSection(conversations: recent)
                        .padding(.top, BoardMetrics.sectionGap)
                }
            } else {
                BoardFirstLoadNote(board: board)
            }
        }
        // The masthead alone is narrower than the column, and the Board
        // starts at the leading edge whatever it holds.
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.bottom, 32)
        .task(id: SavedListRead(needed: board.needsSavedConversations, revision: hub.downloadedHistoryRevision)) {
            let conversations = board.needsSavedConversations ? await hub.savedConversations() : []
            if !Task.isCancelled { saved = conversations }
        }
    }
}

/// The date belongs to the displayed Board, not to the latest connection
/// attempt. At narrow widths the connection state takes precedence.
struct BoardUpdateLine: View {
    let hub: HubScope
    @Environment(BoardMastheadPosition.self) private var masthead

    var body: some View {
        let offline = hub.reach == .unreachable
        if offline || hub.board.updatedAt != nil {
            HStack(spacing: Space.s) {
                if offline {
                    Label("Reconnecting", systemImage: "wifi.slash")
                        .layoutPriority(1)
                }
                if let updated = hub.board.updatedAt {
                    let format: Date.FormatStyle = Calendar.autoupdatingCurrent.isDateInToday(updated)
                        ? .dateTime.hour().minute()
                        : .dateTime.month(.twoDigits).day(.twoDigits).hour().minute()
                    ViewThatFits(in: .horizontal) {
                        Text("Updated \(updated, format: format)").fixedSize()
                        Text(updated, format: format).fixedSize()
                        Color.clear.frame(width: 0, height: 0)
                    }
                }
            }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
            .padding(.horizontal, Metrics.pageMargin)
            .opacity(masthead.hasScrolledAway ? 0 : 1)
            .accessibilityElement(children: .combine)
            .accessibilityHidden(masthead.hasScrolledAway)
            .accessibilityIdentifier(offline ? "connection.line" : "board.updated")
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
