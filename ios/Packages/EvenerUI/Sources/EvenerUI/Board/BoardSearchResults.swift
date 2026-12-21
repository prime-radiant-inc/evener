import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI

/// What the hub's search found for the words in the search field: sessions,
/// live ones first, each matching subagent under its own session, and the
/// loaded projects whose name or folder holds the words.
struct BoardSearchResults: View {
    let hub: HubScope
    let stopEditingSearch: () -> Void

    var body: some View {
        let search = hub.board.search
        let sessions = search.sessionResults(knownRoots: hub.board.knownSearchRoots)
        let projects = search.projectResults(in: hub.board.projects.rows)
        let projectsFirst = projects.first.map(search.isExactMatch) == true
        let groups = Dictionary(hub.board.projectGroups.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        let bands = hub.board.bands
        let boardRows = Dictionary(
            (bands.needsYou + bands.working + bands.waiting + bands.idle).map { ($0.ref, $0) },
            uniquingKeysWith: { first, _ in first })
        LazyVStack(alignment: .leading, spacing: 0) {
            Toggle("Include subagents", isOn: Binding(get: { search.includesSubagents }, set: search.setIncludesSubagents))
                .toggleStyle(.switch)
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Rectangle())
                .textStyle(.supporting)
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.bottom, 12)
                .accessibilityIdentifier("board.search.includeSubagents")
            if projectsFirst { projectSection(projects, groups: groups, followsSessions: false) }
            if !sessions.isEmpty {
                SectionHeader("Sessions", count: sessions.count)
                    .padding(.top, projectsFirst ? BoardMetrics.sectionGap : 0)
                    .padding(.bottom, 4)
                ForEach(sessions, id: \.result.ref) { found in
                    BoardSearchRow(
                        found: found,
                        query: search.query,
                        age: BoardSearchAge(
                            result: found.result, boardRow: boardRows[found.result.ref], isLive: found.live),
                        isLast: found.result.ref == sessions.last?.result.ref,
                        stopEditingSearch: stopEditingSearch)
                }
            }
            if !projectsFirst && !projects.isEmpty {
                projectSection(projects, groups: groups, followsSessions: !sessions.isEmpty)
            }
            BoardSearchNote(search: search, connected: hub.session.isConnectionReady, catalog: hub.board.servesNavigation == false ? nil : hub.board.projects,
                            foundSomething: !(sessions.isEmpty && projects.isEmpty))
            if !search.includesSubagents, search.hasUnconfirmedRootScope(knownRoots: hub.board.knownSearchRoots) {
                Text("Some older hub results lack session ancestry.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
        .padding(.top, 8)
        .padding(.bottom, 32)
        // Project matches come from the catalog, so searching reads it.
        .onAppear { hub.board.showProjects() }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("board.search.results")
    }

    @ViewBuilder private func projectSection(_ projects: [NavigationProjectSummary], groups: [String: BoardProjectGroup],
                                             followsSessions: Bool) -> some View {
        SectionHeader("Projects", count: projects.count)
            .padding(.top, followsSessions ? BoardMetrics.sectionGap : 0)
            .padding(.bottom, 4)
        ForEach(projects, id: \.key) { project in
            BoardProjectRows(hub: hub, project: project, group: groups[project.key], isLast: project.key == projects.last?.key)
        }
    }
}

/// The one line results need said about them: the hub could not be asked
/// for sessions, the query is in flight, or nothing matched.
private struct BoardSearchNote: View {
    let search: BoardSearch
    let connected: Bool
    let catalog: NavigationPageState<NavigationProjectSummary>?
    /// Something is listed above this line.
    let foundSomething: Bool

    var body: some View {
        let searchedProjects = catalog.map { $0.loaded && !$0.stale && $0.remaining == 0 } ?? true
        if search.failed || catalog?.failed == true || (search.results != nil && searchedProjects && !foundSomething) {
            Group {
                if search.failed {
                    Text(
                        "Couldn't search this hub's sessions. Trying again.",
                        comment: "Shown while a search of the hub's sessions fails and is retried.")
                } else if catalog?.failed == true {
                    Text("Couldn't search this hub's projects. Trying again.")
                } else {
                    Text("Nothing matches “\(search.query)”.", comment: "Shown when a search finds nothing. The placeholder is what was searched for.")
                }
            }
            .textStyle(.supporting)
            .foregroundStyle(Theme.inkSecondary)
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.top, 12)
            .accessibilityIdentifier("board.search.note")
        } else if !foundSomething && search.results == nil && !search.query.isEmpty {
            Group {
                if connected {
                    ProgressView("Searching conversations…")
                } else {
                    Text("Waiting for hub connection").textStyle(.supporting).foregroundStyle(Theme.inkSecondary)
                }
            }
                .frame(maxWidth: .infinity)
                .padding(.vertical, 16)
                .accessibilityIdentifier("board.search.pending")
        }
    }
}

/// How old a found session is, said the way the Board says it. The hub
/// gives every live result the age "now", which is not how long ago it
/// last moved, so a live session's age comes from its Board row, and one
/// the Board has not loaded shows none. A past result's age is the hub's.
/// An archived session says so in place of its age, since the hub's "now"
/// for an archived live one says nothing.
private enum BoardSearchAge {
    /// When the session settled, from its Board row.
    case since(Date)
    /// The hub's own words for a past result.
    case hub(String)
    /// The hub files the session as archived.
    case archived
    case none

    init(result: SearchResult, boardRow: BoardRow?, isLive: Bool) {
        if result.archived {
            self = .archived
        } else if let boardRow {
            // A working session shows no age on the Board either.
            if boardRow.state != .working, let settledAt = boardRow.settledAt {
                self = .since(settledAt)
            } else {
                self = .none
            }
        } else if !isLive, !result.age.isEmpty {
            self = .hub(result.age)
        } else {
            self = .none
        }
    }
}

/// One session the search found.
private struct BoardSearchRow: View {
    let found: SearchResultRow
    let query: String
    let age: BoardSearchAge
    let isLast: Bool
    let stopEditingSearch: () -> Void

    @Environment(AppModel.self) private var app

    var body: some View {
        let result = found.result
        let state = BoardSearch.state(of: result)
        Button {
            stopEditingSearch()
            app.openSearchResult(ref: result.ref, hit: found.firstHit, query: query)
        } label: {
            MarkedRow {
                if let signal = state.signal { StatusMark(signal) }
            } content: {
                BoardAdaptiveRow(alignment: .firstTextBaseline, spacing: 12) {
                    VStack(alignment: .leading, spacing: 3) {
                        Text(verbatim: result.title)
                            .textStyle(.rowTitle)
                            .fontWeight(state.signal != nil ? .semibold : .regular)
                            // A session shown only to hold its subagents'
                            // matches did not match itself.
                            .foregroundStyle(found.indirect ? Theme.inkSecondary : Theme.ink)
                        if !result.project.isEmpty {
                            Text(verbatim: result.project)
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                        }
                        if let preview = found.hitPreview {
                            Text(preview.paintingSearchMatches())
                                .textStyle(.supporting)
                                .foregroundStyle(Theme.inkSecondary)
                                .lineLimit(2)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    switch age {
                    case .since(let settledAt):
                        // An age is only true for a minute.
                        TimelineView(.everyMinute) { timeline in
                            BoardWords.age(of: settledAt, now: timeline.date)
                                .accessibilityLabel(BoardWords.age(of: settledAt, now: timeline.date, spoken: true))
                        }
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                    case .hub(let words):
                        Text(verbatim: words)
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkTertiary)
                    case .archived:
                        Label {
                            Text("Archived", comment: "Search: in place of a found session's age, it is archived.")
                        } icon: {
                            Image(systemName: "archivebox")
                        }
                        .labelStyle(.titleAndIcon)
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkTertiary)
                    case .none:
                        EmptyView()
                    }
                }
            }
            .padding(.leading, found.nested ? BoardMetrics.nestedIndent : 0)
            .padding(.vertical, 12)
            .frame(minHeight: Metrics.minimumTarget)
            .contentShape(Rectangle())
        }
        .buttonStyle(BoardRowButtonStyle(isSelected: result.ref == app.router.selectedSession))
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("board.search.row.\(result.ref)")
        .overlay(alignment: .bottom) {
            if !isLast { RowSeparator() }
        }
    }
}

extension AttributedString {
    /// The runs the kit tagged as a match, in primary ink on the selection
    /// ground: the supporting line's secondary ink is under 4.5:1 there.
    func paintingSearchMatches() -> AttributedString {
        var painted = self
        for (isMatch, range) in runs[SearchMatchAttribute.self] where isMatch ?? false {
            painted[range].swiftUI.backgroundColor = Theme.selection
            painted[range].swiftUI.foregroundColor = Theme.ink
        }
        return painted
    }
}
