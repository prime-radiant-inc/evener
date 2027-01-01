import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// A titled section of the Board. Its rows move, never jump, when the order
/// behind them changes.
struct BoardSection<Rows: View>: View {
    /// The section's name in its accessibility identifier.
    let name: String
    let title: LocalizedStringResource
    var count: Int?
    var headerMenu: AnyView?
    /// A section that can run long makes its rows as they scroll into view.
    /// One that holds a handful makes them all, so each is there to be
    /// found before it is scrolled to.
    var isLong = true
    /// The identities of the rows in the order shown. A change to it is the
    /// only thing that animates.
    let order: [String]
    @ViewBuilder let rows: Rows

    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        Group {
            if isLong {
                LazyVStack(alignment: .leading, spacing: 0) { headed }
            } else {
                VStack(alignment: .leading, spacing: 0) { headed }
            }
        }
        .animation(reduceMotion ? nil : .snappy(duration: 0.35), value: order)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.section.\(name)")
    }

    @ViewBuilder private var headed: some View {
        HStack(spacing: 0) {
            SectionHeader(title, count: count)
                .accessibilityIdentifier("board.section.\(name).header")
            if let headerMenu { headerMenu.padding(.trailing, Metrics.pageMargin) }
        }
        .padding(.bottom, 4)
        rows
    }
}

/// Session rows in the order given, each marked when its conversation is the
/// one open beside the Board.
struct BoardRowList: View {
    let hub: HubScope
    let rows: [BoardRow]
    var isNested = false
    var band: BoardBand?

    @Environment(AppModel.self) private var app

    var body: some View {
        let selected = app.router.selectedSession
        let last = rows.last?.id
        ForEach(rows) { row in
            BoardSessionRow(
                hub: hub, row: row, isSelected: row.ref == selected, isNested: isNested,
                isLast: row.id == last, band: band)
        }
    }
}

/// One live band in the hub's order. The filter strip carries the count.
struct BoardBandSection: View {
    let hub: HubScope
    let band: BoardBand
    let rows: [BoardRow]
    @Environment(\.dynamicTypeSize) private var typeSize

    // Tall rows can shift on Back when the lazy stack revises its height.
    // Measure a complete page, but keep multi-page lists lazy from the start.
    private var needsLazyRows: Bool {
        guard band == .idle else { return false }
        let live = hub.board.live
        return !typeSize.isAccessibilitySize || live.rows.count + live.remaining > NavigationResourceKey.sectionLimit
    }

    var body: some View {
        if !rows.isEmpty {
            BoardSection(
                name: band == .idle ? "recent" : band.filterName, title: band.title,
                isLong: needsLazyRows, order: rows.map(\.id)
            ) {
                BoardRowList(hub: hub, rows: rows, band: band)
            }
            .padding(.top, BoardMetrics.sectionGap)
        }
    }
}

/// The end of a list the hub has more of. It takes no room; coming into view
/// is what reads the next page, and again after each page that lands.
struct BoardPageEnd: View {
    /// Changes after each page, even when every new project belongs in the other view.
    let progress: Int
    let more: () async -> Void
    @State private var isVisible = false

    var body: some View {
        Color.clear
            .frame(height: 1)
            .accessibilityHidden(true)
            .onScrollVisibilityChange { isVisible = $0 }
            .onChange(of: isVisible ? progress : nil) { _, visibleEnd in
                // Once requested, a page belongs to the Board. Scrolling
                // away while it is in flight must not turn it into a failed read.
                if visibleEnd != nil { Task { await more() } }
            }
    }
}

/// Conversations outside the known Board can be opened without a live status
/// or a project. Only the hub's rows offer actions that change a session.
struct BoardRecentSection: View {
    let conversations: [SavedConversation]
    @Environment(AppModel.self) private var app
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        BoardSection(name: "conversations", title: "Recent", order: conversations.map(\.ref)) {
            ForEach(conversations) { conversation in
                let ref = conversation.ref
                Button {
                    app.router.open(ref)
                } label: {
                    MarkedRow {} content: {
                        VStack(alignment: .leading, spacing: Space.xxs) {
                            Text(verbatim: conversation.title.isEmpty ? ref : conversation.title)
                                .textStyle(.rowTitle).fontWeight(.medium).foregroundStyle(Theme.ink)
                                .lineLimit(typeSize.isAccessibilitySize ? 2 : 1)
                            let host = String(ref.prefix { $0 != ":" })
                            if host != ref, !LaunchHost.isLocal(host) {
                                Text(verbatim: host)
                                    .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .padding(.vertical, 8)
                    .frame(minHeight: Metrics.minimumTarget)
                    .contentShape(Rectangle())
                }
                .buttonStyle(BoardRowButtonStyle(isSelected: app.router.selectedSession == ref))
                .accessibilityIdentifier("board.row.\(ref)")
                .overlay(alignment: .bottom) {
                    if ref != conversations.last?.ref { RowSeparator() }
                }
            }
        }
    }
}

/// The sections the person pinned on the hub, each with its sessions.
struct BoardPinnedSections: View {
    let hub: HubScope
    @State private var managing: BoardManagementTarget?

    var body: some View {
        ForEach(hub.board.pinSections) { section in
            let rows = section.page.rows
            BoardSection(
                    name: "pin.\(section.id)", title: "\(section.descriptor.name)", count: rows.count,
                    headerMenu: AnyView(Button {
                        managing = .pins(section.descriptor)
                    } label: {
                        Label("Manage pinned section", systemImage: "ellipsis").labelStyle(.iconOnly)
                            .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                    }),
                    order: rows.map(\.id)
                ) {
                    BoardRowList(hub: hub, rows: rows)
                }
                .padding(.top, BoardMetrics.sectionGap)
        }
        .sheet(item: $managing) { BoardManagementSheet(hub: hub, target: $0) }
    }
}

/// Projects: every project on the hub, collapsed. One that is opened reads
/// its sessions then, and keeps them.
struct BoardProjectsSection: View {
    let hub: HubScope
    @AppStorage("board.groupProjectsByHost") private var hostFirst = false

    var body: some View {
        let board = hub.board
        let catalog = board.projects
        let groups = Dictionary(board.projectGroups.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let hosts = Set(catalog.rows.flatMap { $0.sources.isEmpty ? [LaunchHost.local] : $0.sources }).sorted()
        let multipleHosts = hosts.count > 1 || (board.manifest?.sources.count ?? 0) > 1
        BoardSection(
            name: "projects", title: board.catalog.title, headerMenu: AnyView(Menu {
                Picker("Show", selection: Binding(get: { board.catalog }, set: board.selectCatalog)) {
                    ForEach([NavigationCatalog.projects, .archivedProjects], id: \.self) {
                        Text($0.title).tag($0)
                    }
                }
                Picker(selection: Binding(get: { board.projectOrder }, set: board.selectProjectOrder)) {
                    Text("Recently created").tag(ProjectSessionOrder.created)
                    Text("Recent activity").tag(ProjectSessionOrder.lastActivity)
                } label: {
                    if board.supportsProjectOrder { Text("Order sessions") } else { Text("Order loaded sessions") }
                }
                if multipleHosts {
                    Picker("Group by", selection: $hostFirst) {
                        Text("Project, then host").tag(false)
                        Text("Host, then project").tag(true)
                    }
                }
            } label: {
                Label("Project browser options", systemImage: "line.3.horizontal.decrease")
                    .labelStyle(.iconOnly).frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
            }.accessibilityIdentifier("board.projects.options")),
            // A project's sessions unfold, land and fold in place.
            order: catalog.rows.map(\.key)
                + board.projectGroups.filter(\.expanded).flatMap { [$0.id] + $0.sessions.map(\.id) }
        ) {
            if hostFirst && multipleHosts {
                ForEach(hosts, id: \.self) { host in
                    BoardHostLabel(id: host, hub: hub)
                    let projects = catalog.rows.filter { ($0.sources.isEmpty ? [LaunchHost.local] : $0.sources).contains(host) }
                    ForEach(projects, id: \.key) { project in
                        BoardProjectRows(hub: hub, project: project, group: groups[project.key],
                            isLast: project.key == projects.last?.key, host: host)
                    }
                }
            } else {
                ForEach(catalog.rows, id: \.key) { project in
                    BoardProjectRows(hub: hub, project: project, group: groups[project.key],
                        isLast: project.key == catalog.rows.last?.key, showHosts: multipleHosts)
                }
            }
            if catalog.loaded, catalog.rows.isEmpty, !catalog.loading, !catalog.failed, catalog.remaining == 0 {
                Text("No projects in this view.").textStyle(.supporting)
                    .accessibilityIdentifier("board.projects.empty")
                    .foregroundStyle(Theme.inkSecondary).padding(.horizontal, Metrics.pageMargin)
            } else if catalog.failed {
                Button("Retry loading projects") { board.retryProjectReads() }.padding(.horizontal, Metrics.pageMargin)
            }
            if catalog.loaded, catalog.remaining > 0 {
                BoardPageEnd(progress: catalog.remaining) { await board.loadMoreProjects() }
            }
        }
        // The catalog is read once the section is on the Board.
        .onAppear { board.showProjects() }
    }
}

private extension NavigationCatalog {
    var title: LocalizedStringResource {
        switch self {
        case .projects, .testRuns: "Projects"
        case .archivedProjects: "Archived"
        }
    }
}

struct BoardHostLabel: View {
    let id: String
    let hub: HubScope

    var body: some View {
        Label(hub.board.manifest?.sources.first { $0.id == id }?.label ?? id, systemImage: "desktopcomputer")
            .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
            .padding(.horizontal, Metrics.pageMargin).padding(.top, 8)
            .accessibilityAddTraits(.isHeader)
    }
}

/// One project's row and, while it is open, its sessions under it.
struct BoardProjectRows: View {
    let hub: HubScope
    let project: NavigationProjectSummary
    /// What has been read of the project's sessions; nil until it was first
    /// opened.
    let group: BoardProjectGroup?
    let isLast: Bool
    var host: String?
    var showHosts = false
    @Environment(AppModel.self) private var app
    @State private var managing = false
    @State private var showingArchive = false

    var body: some View {
        let board = hub.board
        let isOpen = group?.expanded == true
        HStack(spacing: 0) {
            Button {
                if isOpen { board.collapse(projectKey: project.key) } else { board.expand(projectKey: project.key) }
            } label: {
                BoardProjectLabel(project: project, isOpen: isOpen)
            }
            .buttonStyle(BoardRowButtonStyle(isSelected: false))
            .accessibilityIdentifier("board.project.\(project.key)")
            .contextMenu {
                if board.wireProjectKey(project.key) != "no-project" {
                    Button("Manage project", systemImage: "folder") { managing = true }
                }
            }
            if board.launchHost(for: project, on: host) != nil {
                Button {
                    if let source = board.launchHost(for: project, on: host),
                        let directory = board.launchWorkingDir(for: project, on: source),
                        hub.launch.selectProject(directory, on: source) {
                        app.router.present(.newSession)
                    }
                } label: {
                    Image(systemName: "plus")
                        .frame(minWidth: Metrics.minimumTarget, minHeight: Metrics.minimumTarget)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .foregroundStyle(Theme.inkSecondary)
                .accessibilityLabel("New session in \(project.name)")
                .accessibilityIdentifier("board.projectLaunch.\(project.key)")
                .padding(.trailing, Metrics.pageMargin - 8)
            }
        }
        .sheet(isPresented: $managing) { BoardManagementSheet(hub: hub, target: .project(project)) }
        .overlay(alignment: .bottom) {
            if !isLast || isOpen { RowSeparator() }
        }

        if isOpen, let group {
            let sessions = group.sessions.filter { host == nil || $0.hostId == host }
            let catalog = board.sourceCatalog(for: project)
            if project.isArchived {
                BoardArchivedSessions(
                    hub: hub, project: project, catalog: catalog, host: host, projectRows: sessions,
                    showHosts: showHosts
                )
                .id(catalog)
            } else {
                if showHosts {
                    let byHost = Dictionary(grouping: sessions, by: \.hostId)
                    ForEach(byHost.keys.sorted(), id: \.self) { id in
                        BoardHostLabel(id: id, hub: hub)
                        BoardRowList(hub: hub, rows: byHost[id] ?? [], isNested: true)
                    }
                } else { BoardRowList(hub: hub, rows: sessions, isNested: true) }
                if project.moreArchived > 0 {
                    Button {
                        showingArchive.toggle()
                    } label: {
                        FoldLine(words: Text("Archived sessions"), style: .supporting, isOpen: showingArchive)
                            .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                            .padding(.leading, Metrics.rowTextInset + BoardMetrics.nestedIndent)
                            .padding(.trailing, Metrics.pageMargin)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(BoardRowButtonStyle(isSelected: false))
                    // The chevron in the words is drawing; the value says it.
                    .accessibilityLabel(Text("Archived sessions"))
                    .accessibilityValue(showingArchive ? Text("Expanded") : Text("Collapsed"))
                    .accessibilityIdentifier("board.project.archive")
                    if showingArchive {
                        BoardArchivedSessions(hub: hub, project: project, catalog: catalog, host: host)
                            .id(catalog)
                    }
                } else if sessions.isEmpty {
                    BoardProjectNote(group: group)
                }
            }
            if group.current.loaded, group.current.remaining > 0 {
                BoardPageEnd(progress: group.current.rows.count) {
                    await board.loadMoreSessions(projectKey: project.key, tier: .current)
                }
            } else if group.recent.loaded, group.recent.remaining > 0 {
                BoardPageEnd(progress: group.recent.rows.count) {
                    await board.loadMoreSessions(projectKey: project.key, tier: .recent)
                }
            }
            if !isLast, !sessions.isEmpty { Hairline().padding(.leading, Metrics.rowTextInset) }
        }
    }
}

private struct BoardProjectLabel: View {
    let project: NavigationProjectSummary
    let isOpen: Bool

    var body: some View {
        MarkedRow {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                FoldLine.text(
                    Text(verbatim: project.name).fontWeight(.regular).foregroundStyle(Theme.ink),
                    style: .rowTitle, isOpen: isOpen)
                    .frame(maxWidth: .infinity, alignment: .leading)
                if project.favorite { Image(systemName: "star.fill").font(.caption).foregroundStyle(Theme.inkSecondary) }
                Text(project.sessionCount, format: .number)
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
            }
        }
        .padding(.vertical, Space.m)
        .frame(minHeight: Metrics.minimumTarget)
        .contentShape(Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(
            Text(
                "\(project.name), \(project.sessionCount) sessions",
                comment: "Spoken label of a project on the Board. The placeholders are its name and how many sessions it has."))
        .accessibilityValue(
            isOpen
                ? Text("Open", comment: "Spoken state of a project whose sessions are showing.")
                : Text("Closed", comment: "Spoken state of a project whose sessions are hidden."))
    }
}

/// The one line an open project shows in place of sessions it has none of,
/// or could not read. While a first read is out it shows nothing.
private struct BoardProjectNote: View {
    let group: BoardProjectGroup

    var body: some View {
        let failed = group.current.failed || group.recent.failed
        let settled = group.current.loaded && group.recent.loaded
        if failed || settled {
            Group {
                if failed {
                    Text("Couldn't load this project's sessions.", comment: "Shown under an open project whose sessions could not be read.")
                } else {
                    Text("Nothing here outside the archive.", comment: "Shown under an open project whose sessions are all archived, or that has none.")
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .padding(.leading, Metrics.rowTextInset + BoardMetrics.nestedIndent)
            .padding(.trailing, Metrics.pageMargin)
            .padding(.vertical, 12)
        }
    }
}
