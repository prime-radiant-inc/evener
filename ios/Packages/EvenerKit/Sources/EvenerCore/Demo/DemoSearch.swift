import AppWireTypes
import Foundation

extension DemoWorld {
    // MARK: evener/search

    /// cmd/evener-hub/app_search.go:30-166: the top-level sessions whose id,
    /// title or project folder holds the query, whatever its case: live
    /// sessions as Live and ended ones as Past, each newest first. An empty
    /// query matches every session.
    ///
    /// The demo keeps no message index, so it never answers the In sessions
    /// group, and its subagents are not searched.
    func search(_ params: SearchParams) throws -> SearchResponse {
        let scope = params.scope.isEmpty ? DemoSearchScope.all : params.scope
        guard [DemoSearchScope.all, DemoSearchScope.live, DemoSearchScope.archived].contains(scope) else {
            throw DemoWireError.invalidParams("scope must be \"all\", \"live\" or \"archived\"")
        }
        let query = params.query.trimmingCharacters(in: .whitespaces).lowercased()
        func matches(_ session: DemoSession) -> Bool {
            query.isEmpty || session.id.lowercased().contains(query) || session.title.lowercased().contains(query)
                || (project(session.projectKey)?.workingDir.lowercased().contains(query) ?? false)
        }
        // app_search.go:179-188.
        func admits(archived: Bool, live: Bool) -> Bool {
            switch scope {
            case DemoSearchScope.live: live && !archived
            case DemoSearchScope.archived: archived
            default: true
            }
        }
        let live = topLevelSessions.filter(\.isLive).sorted { a, b in
            if a.updatedAt != b.updatedAt { return a.updatedAt > b.updatedAt }
            return a.id < b.id
        }
        let past = topLevelSessions.filter { !$0.isLive }.sorted { a, b in
            if a.updatedAt != b.updatedAt { return a.updatedAt > b.updatedAt }
            return a.id < b.id
        }
        return SearchResponse(
            live: live.filter { matches($0) && admits(archived: isArchived($0), live: true) }.map { session in
                // app_search.go:190-222: a live session's age is always "now".
                SearchResult(
                    id: session.id, title: session.title, project: project(session.projectKey)?.name ?? "",
                    state: session.status.rowState, age: "now", ref: session.ref, askPending: session.askPending,
                    approvalPending: session.approvalPending, archived: isArchived(session))
            },
            past: past.filter { matches($0) && admits(archived: isArchived($0), live: false) }.map { session in
                // app_search.go:267-277.
                SearchResult(
                    id: session.id, title: session.title, project: project(session.projectKey)?.name ?? "",
                    state: DemoSearchScope.ended, age: age(since: session.updatedAt), ref: session.ref,
                    archived: isArchived(session))
            },
            scope: scope)
    }

    /// hubcore.AgeString (cmd/evener-hub/internal/hubcore/tree.go:455-470).
    private func age(since ms: Int) -> String {
        let minutes = max(0, nowMs - ms) / 60_000
        switch minutes {
        case ..<1: return "now"
        case ..<60: return "\(minutes)m"
        case ..<(24 * 60): return "\(minutes / 60)h"
        default: return "\(minutes / (24 * 60))d"
        }
    }
}

/// Search wire names the Go code spells as literals
/// (appwire/types_session.go:433-443, cmd/evener-hub/app_search.go:271).
private enum DemoSearchScope {
    static let all = "all"
    static let live = "live"
    static let archived = "archived"
    /// The state of a Past result.
    static let ended = "ended"
}
