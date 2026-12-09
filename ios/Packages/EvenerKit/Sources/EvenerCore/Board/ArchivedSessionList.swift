import Foundation
import Observation

public enum ArchiveRecency: Hashable, Sendable {
    case today, yesterday, pastWeek, pastMonth, month(Date), undated

    public init(date: Date?, now: Date, calendar: Calendar = .autoupdatingCurrent) {
        guard let date else { self = .undated; return }
        let today = calendar.startOfDay(for: now)
        let age = calendar.dateComponents([.day], from: calendar.startOfDay(for: date), to: today).day ?? 0
        switch age {
        case ...0: self = .today
        case 1: self = .yesterday
        case 2...7: self = .pastWeek
        case 8...30: self = .pastMonth
        default: self = calendar.dateInterval(of: .month, for: date).map { .month($0.start) } ?? .undated
        }
    }

    public static func ordered(_ buckets: some Collection<Self>) -> [Self] {
        let months = buckets.compactMap { bucket -> Date? in
            if case .month(let date) = bucket { date } else { nil }
        }.sorted(by: >)
        return [.today, .yesterday, .pastWeek, .pastMonth] + months.map(Self.month) + [.undated]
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
