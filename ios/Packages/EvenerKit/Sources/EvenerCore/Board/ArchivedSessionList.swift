import Foundation
import Observation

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
    private var request = 0
    public private(set) var busy = false
    public private(set) var error: String?

    /// Re-read the depth already visible when the revision moves. A cursor
    /// belongs to its list revision, so rows from different revisions never mix.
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
            if more && page.revision == revision {
                rows.append(contentsOf: page.rows.filter { row in !rows.contains { $0.ref == row.ref } })
                pages += 1
            } else {
                let desired = max(1, pages + (more ? 1 : 0))
                if more { page = try await organization.archivedSessions(project: project, catalog: catalog) }
                var fresh = page.rows
                var depth = 1
                while depth < desired && !page.nextCursor.isEmpty {
                    let next = try await organization.archivedSessions(project: project, catalog: catalog, cursor: page.nextCursor)
                    guard ticket == request, !Task.isCancelled else { return }
                    // Keep the last coherent page. The next tap can continue
                    // against the current revision if the hub changed mid-walk.
                    guard next.revision == page.revision else { break }
                    fresh.append(contentsOf: next.rows)
                    page = next
                    depth += 1
                }
                guard ticket == request, !Task.isCancelled else { return }
                rows = fresh
                pages = depth
            }
            cursor = page.nextCursor
            revision = page.revision
        } catch {
            if ticket == request, !Task.isCancelled { self.error = error.localizedDescription }
        }
    }
}
