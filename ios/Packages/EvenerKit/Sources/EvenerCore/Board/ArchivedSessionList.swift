import Foundation
import Observation

public enum ArchiveRecency: Hashable, Sendable {
    case today, yesterday, thisWeek, thisMonth, lastMonth, older, undated

    public init(date: Date?, now: Date, calendar: Calendar = .autoupdatingCurrent) {
        guard let date else { self = .undated; return }
        let day = calendar.startOfDay(for: date)
        let today = calendar.startOfDay(for: now)
        if day >= today {
            self = .today
            return
        }
        if let previousDay = calendar.date(byAdding: .day, value: -1, to: today) {
            let yesterday = calendar.startOfDay(for: previousDay)
            if day >= yesterday {
                self = .yesterday
                return
            }
        }
        if let weekStart = calendar.dateInterval(of: .weekOfYear, for: now)?.start, day >= weekStart {
            self = .thisWeek
            return
        }
        if let monthStart = calendar.dateInterval(of: .month, for: now)?.start {
            if day >= monthStart {
                self = .thisMonth
                return
            }
            if let previousMonth = calendar.date(byAdding: .month, value: -1, to: monthStart) {
                let previousMonthStart = calendar.startOfDay(for: previousMonth)
                if day >= previousMonthStart {
                    self = .lastMonth
                    return
                }
            }
        }
        self = .older
    }

    public static func ordered(_ buckets: some Collection<Self>) -> [Self] {
        [.today, .yesterday, .thisWeek, .thisMonth, .lastMonth, .older, .undated]
    }
}

/// Merges a whole archived project's current/recent rows with its archived-list
/// rows for one date-folded list, filtering by host and keeping each session
/// once. When the hub confirms last-activity archive ordering, the merged rows
/// are ordered by last activity (creation time when no activity stamp exists)
/// without reordering ties.
public enum ArchivedSessionRows {
    public static func combined(
        projectRows: [BoardRow], archivedRows: [BoardRow], host: String?, orderedByActivity: Bool = false
    ) -> [BoardRow] {
        let all = (projectRows + archivedRows).filter { host == nil || $0.hostId == host }
        var seen: Set<String> = []
        let rows = all.filter { seen.insert($0.ref).inserted }
        guard orderedByActivity else { return rows }
        return rows.enumerated().sorted { left, right in
            let leftStamp = left.element.updatedAt ?? left.element.createdAt ?? .distantPast
            let rightStamp = right.element.updatedAt ?? right.element.createdAt ?? .distantPast
            if leftStamp != rightStamp { return leftStamp > rightStamp }
            return left.offset < right.offset
        }.map(\.element)
    }
}

@MainActor
@Observable
public final class ArchivedSessionList {
    private let organization: BoardOrganization
    private let project: String
    private let catalog: NavigationCatalog

    public init(organization: BoardOrganization, project: String, catalog: NavigationCatalog) {
        self.organization = organization
        self.project = project
        self.catalog = catalog
    }

    public private(set) var rows: [BoardRow] = []
    public private(set) var cursor = ""
    public private(set) var revision = ""
    public private(set) var pages = 0
    public private(set) var orderedByActivity = false
    private var request = 0
    public private(set) var busy = false
    public private(set) var error: String?

    /// Each demand reads one page. If the revision changes, restart at the
    /// first page so a cursor never mixes rows from different revisions.
    public func read(more: Bool) async {
        if more && (busy || cursor.isEmpty) { return }
        request += 1
        let ticket = request
        busy = true
        defer { if ticket == request { busy = false } }
        do {
            var page = try await organization.archivedSessions(project: project, catalog: catalog,
                cursor: more ? cursor : "", revision: more ? "" : revision)
            guard ticket == request, !Task.isCancelled else { return }
            error = nil
            if page.unchanged { return }
            if more && page.revision == revision && page.orderedByActivity == orderedByActivity {
                var refs = Set(rows.map(\.ref))
                rows.append(contentsOf: page.rows.filter { refs.insert($0.ref).inserted })
                pages += 1
            } else {
                if more { page = try await organization.archivedSessions(project: project, catalog: catalog) }
                guard ticket == request, !Task.isCancelled else { return }
                rows = page.rows
                pages = 1
            }
            cursor = page.nextCursor
            revision = page.revision
            orderedByActivity = page.orderedByActivity
        } catch {
            if ticket == request, !Task.isCancelled { self.error = error.localizedDescription }
        }
    }
}
