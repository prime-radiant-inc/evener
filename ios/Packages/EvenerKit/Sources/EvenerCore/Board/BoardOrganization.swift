import AppWireTypes
import Foundation

/// Organization decisions use the hub's canonical row or project identity.
/// The navigation stream owns the visible result.
@MainActor
public struct BoardOrganization {
    let session: HubSession

    public struct ArchivePage {
        public let rows: [BoardRow]
        public let nextCursor: String
        public let revision: String
        public let unchanged: Bool
        public let orderedByActivity: Bool
    }

    public func archivedSessions(
        project: String, catalog: NavigationCatalog, cursor: String = "", revision: String = ""
    ) async throws -> ArchivePage {
        let result = try await session.call(.evenerArchivedList, ArchivedListParams(
            catalog: catalog.rawValue, projectKey: project, cursor: cursor, limit: 50,
            sortKey: ProjectSessionOrder.lastActivity.wireValue, revision: revision))
        let summaries = result.unchanged || result.total == 0 ? [] : try result.sessions.decode([NavigationSessionSummary].self)
        return ArchivePage(rows: summaries.map(BoardClassifier().row), nextCursor: result.nextCursor,
            revision: result.revision, unchanged: result.unchanged,
            orderedByActivity: result.sortKey == ProjectSessionOrder.lastActivity.wireValue)
    }

    public func location(_ ref: String) async throws -> NavigationSessionLocation {
        let key = NavigationResourceKey.location(ref: ref)
        let answer = try await session.call(.evenerNavigationRead, key.readParams())
        guard case .snapshot(_, let graph) = try NavigationCodec.decode(key, answer),
              let location = NavigationCodec.location(graph), location.ref == ref else { throw Failure.unavailable }
        return location
    }

    public func rename(_ ref: String, name: String) async throws {
        _ = try await session.call(.evenerThreadNameSet, ThreadNameSetParams(ref: ref, name: name))
    }

    @discardableResult
    public func setPin(ref: String, section: String) async throws -> PinSection {
        try await assign(SessionPinAssignParams(sessionRef: ref, sectionId: section))
    }

    @discardableResult
    public func setPin(ref: String, newSection: String) async throws -> PinSection {
        try await assign(SessionPinAssignParams(sessionRef: ref, sectionName: newSection))
    }

    private func assign(_ params: SessionPinAssignParams) async throws -> PinSection {
        let result = try await session.call(.evenerSessionPinAssign, params)
        guard result.ok else { throw Failure.unavailable }
        return result.assignment.section
    }

    public func unpin(_ ref: String) async throws {
        guard try await session.call(.evenerSessionPinUnpin, SessionPinUnpinParams(sessionRef: ref)).ok
        else { throw Failure.unavailable }
    }

    public func renamePinSection(_ id: String, name: String) async throws {
        guard try await session.call(.evenerPinSectionRename, PinSectionRenameParams(sectionId: id, name: name)).ok
        else { throw Failure.unavailable }
    }

    public func deletePinSection(_ id: String) async throws {
        guard try await session.call(.evenerPinSectionDelete, PinSectionDeleteParams(sectionId: id)).ok
        else { throw Failure.unavailable }
    }

    /// A tree delete can remove some transcripts and skip others, and an
    /// already-deleted target is an idempotent empty success. The completed
    /// outcome travels whole; wire failures still throw.
    public func deleteSession(_ ref: String, includeChildren: Bool = false) async throws -> SessionDeleteResponse {
        try await session.call(
            .evenerSessionDelete, SessionDeleteParams(ref: ref, includeChildren: includeChildren))
    }

    /// A merged project can have more than one owning host. Each owns its own
    /// decision. An unavailable owner must not prevent the others from settling.
    public func setProject(_ project: NavigationProjectSummary, favorite: Bool) async throws {
        try await updateOwners(of: project) { owner in
            try await session.call(.evenerFavoriteSet, FavoriteSetParams(
                kind: "project", id: owner.key, favorited: favorite, source: owner.source)).ok
        }
    }

    public func setProject(_ project: NavigationProjectSummary, archived: Bool) async throws {
        try await updateOwners(of: project) { owner in
            try await session.call(.evenerArchiveSet, ArchiveParams(
                kind: .project, id: owner.key, workingDir: owner.source.isEmpty ? owner.workingDir : "",
                archived: archived, source: owner.source)).ok
        }
    }

    private struct ProjectOwner {
        let source: String
        let key: String
        let workingDir: String
    }

    private func updateOwners(
        of project: NavigationProjectSummary, _ apply: (ProjectOwner) async throws -> Bool
    ) async throws {
        var failed: [String] = []
        var failedNames: Set<String> = []
        for owner in owners(of: project) {
            do {
                if try await apply(owner) { continue }
            } catch is CancellationError { throw CancellationError() }
            catch {}
            let name = owner.source.isEmpty ? LaunchHost.local : owner.source
            if failedNames.insert(name).inserted { failed.append(name) }
        }
        if !failed.isEmpty { throw Failure.owners(failed) }
    }

    private func owners(of project: NavigationProjectSummary) -> [ProjectOwner] {
        if !project.members.isEmpty {
            return project.members.map { member in
                ProjectOwner(
                    source: Self.wireSource(member.source), key: member.key,
                    workingDir: member.workingDir.isEmpty ? project.workingDir : member.workingDir)
            }
        }
        let sources = Set(project.sources.map(Self.wireSource))
        return (sources.isEmpty ? [""] : sources.sorted()).map { source in
            ProjectOwner(source: source, key: project.key, workingDir: project.workingDir)
        }
    }

    private static func wireSource(_ source: String) -> String {
        source == LaunchHost.local ? "" : source
    }

    public func deleteProject(_ project: NavigationProjectSummary) async throws -> ProjectDeleteResponse {
        guard Self.canDelete(project) else { throw Failure.unavailable }
        return try await session.call(.evenerProjectDelete, ProjectDeleteParams(
            key: project.key, workingDir: project.workingDir))
    }

    public static func canDelete(_ project: NavigationProjectSummary) -> Bool {
        guard project.key != "no-project", !project.workingDir.isEmpty,
            project.sources.allSatisfy({ $0.isEmpty || $0 == LaunchHost.local }),
            project.members.allSatisfy({ $0.source.isEmpty || $0.source == LaunchHost.local })
        else { return false }
        let memberOwners = Set(project.members.map { "\($0.source)\u{0}\($0.key)" })
        return memberOwners.count <= 1
    }

    public static func canDelete(_ row: NavigationSessionSummary) -> Bool {
        row.hostId == LaunchHost.local && row.kind == NavigationCodec.sessionKind
            && (["closed", "ended", "notLoaded"].contains(row.state)
                || (row.state == "errored" && row.failure?.causeKind == "crashed"))
    }

    public static func canForceShutdown(_ row: NavigationSessionSummary) -> Bool {
        row.hostId == LaunchHost.local && row.ref.hasPrefix("\(LaunchHost.local):")
            && row.kind == NavigationCodec.sessionKind && !["closed", "notLoaded"].contains(row.state)
    }

    enum Failure: LocalizedError {
        case unavailable, owners([String])

        var errorDescription: String? {
            switch self {
            case .unavailable: "The hub couldn't apply this change."
            case .owners(let names): "Couldn't update: \(names.joined(separator: ", "))."
            }
        }
    }
}
