import AppWireTypes
import Foundation

extension DemoWorld {
    // MARK: evener/search

    /// cmd/evener-hub/app_search.go:30-166: the top-level sessions whose id,
    /// title or project folder holds the query, whatever its case: live
    /// sessions as Live and ended ones as Past, each newest first. An empty
    /// query matches every session.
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
        let candidates = params.sessionKind == "all" ? Array(sessions.values) : topLevelSessions
        let ordered = candidates.sorted { a, b in
            if a.isLive != b.isLive { return a.isLive }
            if a.updatedAt != b.updatedAt { return a.updatedAt > b.updatedAt }
            return a.id < b.id
        }.filter {
            admits(archived: isArchived($0), live: $0.isLive)
        }
        func result(_ session: DemoSession) -> SearchResult {
            let root = session.parentID.flatMap { sessions[$0] }
            return SearchResult(
                id: session.id, title: session.title, project: project(session.projectKey)?.name ?? "",
                state: session.isLive ? session.status.rowState : "ended",
                age: session.isLive ? "now" : age(since: session.updatedAt),
                ref: session.ref, askPending: session.askPending, approvalPending: session.approvalPending,
                archived: isArchived(session), isSubagent: session.parentID != nil,
                topLevel: root.map { SearchTopLevel(id: $0.id, ref: $0.ref, title: $0.title, state: $0.status.rowState) })
        }
        let titles = ordered.filter(matches)
        let messageRows: [SearchResult] = query.isEmpty ? [] : ordered.compactMap { session in
            let hits = session.turns.reversed().flatMap { $0.items.reversed() }.compactMap { item -> SearchHit? in
                guard [DemoValue.userMessage, DemoValue.agentMessage].contains(item.type), let position = item.position,
                      let range = item.text.range(of: query, options: .caseInsensitive) else { return nil }
                return SearchHit(transcriptKey: item.transcriptKey, position: position, snippet: [
                    SearchSnippetPart(text: String(item.text[..<range.lowerBound].suffix(60))),
                    SearchSnippetPart(text: String(item.text[range]), match: true),
                    SearchSnippetPart(text: String(item.text[range.upperBound...].prefix(80))),
                ])
            }
            guard !hits.isEmpty else { return nil }
            var row = result(session)
            row.hits = Array(hits.prefix(3))
            row.hitCount = hits.count
            return row
        }
        return SearchResponse(
            live: titles.filter { $0.isLive && $0.parentID == nil }.map(result),
            past: titles.filter { !$0.isLive || $0.parentID != nil }.prefix(20).map(result),
            inSessions: Array(messageRows.prefix(20)), scope: scope, sessionKind: params.sessionKind)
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
}
