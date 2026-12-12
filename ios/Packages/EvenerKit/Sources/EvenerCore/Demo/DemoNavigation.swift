import AppWireTypes
import CryptoKit
import Foundation

/// A semantic navigation resource: the thing a revision counts changes of.
/// Every page of a section, and every page of a project, shares one
/// (cmd/evener-hub/navigation_service.go:1680-1694).
enum DemoNavigationResource: Hashable {
    case manifest
    case section(String)
    case pinCatalog
    case pinSection(String)
    case catalog(String)
    case project(String)

    /// The `evener/navigation/invalidated` target naming this resource
    /// (appwire/types_models_nav.go:621-680).
    func target(revision: UInt) -> NavigationInvalidationTarget {
        switch self {
        case .manifest: NavigationInvalidationTarget(kind: .manifest, revision: revision)
        case .section(let section): NavigationInvalidationTarget(kind: .section, section: section, revision: revision)
        case .pinCatalog: NavigationInvalidationTarget(kind: .pinCatalog, revision: revision)
        case .pinSection(let id): NavigationInvalidationTarget(kind: .pinSection, sectionId: id, revision: revision)
        case .catalog(let catalog): NavigationInvalidationTarget(kind: .catalog, catalog: catalog, revision: revision)
        case .project(let key): NavigationInvalidationTarget(kind: .project, projectKey: key, revision: revision)
        }
    }
}

struct DemoNavigationState {
    /// One per hub process: 16 random bytes in lowercase hex
    /// (cmd/evener-hub/navigation_service.go:290-296).
    let generationID: String
    /// Counts publications that carried at least one target
    /// (navigation_service.go:1483-1500).
    var sequence: UInt = 0
    var revisions: [DemoNavigationResource: (revision: UInt, fingerprint: Data)] = [:]

    func revision(_ resource: DemoNavigationResource) -> UInt {
        revisions[resource]?.revision ?? 1
    }
}

// Navigation wire names the Go code spells as literals.
enum DemoNavigationName {
    // `resource` values (cmd/evener-hub/app_navigation.go:55-157).
    static let manifest = "manifest"
    static let section = "section"
    static let pinCatalog = "pin_catalog"
    static let pinSection = "pin_section"
    static let catalog = "catalog"
    static let project = "project"
    static let projectPage = "project_page"
    static let location = "location"
    // Sections and catalogs.
    static let live = "live"
    static let needsYou = "needs_you"
    static let projects = "projects"
    static let archivedProjects = "archived_projects"
    static let testRuns = "test_runs"
    // Project tiers.
    static let current = "current"
    static let recent = "recent"
    static let archived = "archived"
    /// `status` of a full answer (navigation_service.go:634).
    static let ok = "ok"
    /// Entity kinds and container owner kinds (cmd/evener-hub/navigation_normalize.go).
    static let sessionKind = "session"
    static let projectKind = "project"
    static let resourceRoot = "resource_root"
    static let entityOwner = "entity"
    // Container slots (navigation_normalize.go).
    static let sessionsSlot = "sessions"
    static let sessionSlot = "session"
    static let childrenSlot = "children"
    static let projectsSlot = "projects"
    static let pinSectionsSlot = "pin_sections"
    static let manifestSlot = "manifest"

    /// Page maxima (cmd/evener-hub/navigation_projection.go:24-26).
    static let sectionRowLimit: UInt = 50
    static let catalogRowLimit: UInt = 100
}

/// A canonical navigation read: the selector identity that names its keys
/// (cmd/evener-hub/navigation_cache.go:20-89).
struct DemoNavigationKey {
    var kind: String
    /// The session ref of a location read; empty for every other resource.
    var id = ""
    var sectionID = ""
    var projectKey = ""
    var tier = ""
    var catalog = ""
    var sortKey = ""
    var offset: UInt = 0
    var limit: UInt = 0

    /// `nav3/<kind>/<b64 id>/<b64 sectionId>/<b64 projectKey>/<b64 tier>/<offset>/<limit>[/catalog/<c>]`,
    /// base64url without padding (navigation_cache.go:70-89).
    var viewScope: String {
        var scope = "nav3/\(kind)/\(Self.base64URL(id))/\(Self.base64URL(sectionID))/\(Self.base64URL(projectKey))/"
            + "\(Self.base64URL(tier))/\(offset)/\(limit)"
        if !catalog.isEmpty { scope += "/catalog/\(catalog)" }
        if !sortKey.isEmpty { scope += "/sort/\(sortKey)" }
        return scope
    }

    /// `<scope>/entity/<hex sha256(kind NUL identity)>` (navigation_cache.go:91-94).
    func entityKey(kind: String, identity: String) -> String {
        let digest = SHA256.hash(data: Data("\(kind)\u{0}\(identity)".utf8))
        return "\(viewScope)/entity/\(digest.map { String(format: "%02x", $0) }.joined())"
    }

    func rootContainerKey(_ slot: String) -> String { "\(viewScope)/root/\(slot)" }

    /// `W/"nav-<generation>-<sha256 of the canonical key>-<revision>"`
    /// (navigation_cache.go:149-151). Clients compare it only for equality.
    func etag(generation: String, revision: UInt) -> String {
        let digest = SHA256.hash(data: Data(viewScope.utf8))
        return "W/\"nav-\(generation)-\(digest.map { String(format: "%02x", $0) }.joined())-\(revision)\""
    }

    static func base64URL(_ text: String) -> String {
        Data(text.utf8).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }
}

extension DemoWorld {
    // MARK: Rows

    /// One session's row (cmd/evener-hub/navigation_projection.go:1610-1668).
    func navigationRow(_ session: DemoSession) -> NavigationSessionSummary {
        let running = session.delegates.filter { $0.row.status == DelegatePhase.running.rawValue }.count
        let failed = session.delegates.filter { $0.row.outcome == DelegateOutcome.failed.rawValue }.count
        let done = session.delegates.count - running - failed
        let runningJob = session.jobs.first(where: \.isRunning)
        let question = session.pendingQuestion.map {
            NavigationQuestion(text: $0.question, options: $0.options, count: $0.count)
        }
        let failure = session.failure.map {
            NavigationFailure(title: $0.title, causeKind: $0.cause?.kind ?? "", provider: $0.cause?.provider ?? "",
                              status: $0.cause?.status ?? 0)
        }
        let escalation = session.escalations.first
        let tasks = session.tasks.flatMap { tasks -> NavigationTaskProgress? in
            guard !tasks.isEmpty else { return nil }
            let current = tasks.first { $0.status == .inProgress }
            return NavigationTaskProgress(
                total: tasks.count, done: tasks.filter { $0.status == .done }.count,
                cancelled: tasks.filter { $0.status == .cancelled }.count, currentId: current?.id ?? 0,
                current: current?.description ?? "")
        }
        return NavigationSessionSummary(
            ref: session.ref, hostId: DemoValue.localSource, sessionId: session.id, title: session.title,
            project: project(session.projectKey)?.name ?? "", state: session.status.rowState,
            kind: DemoValue.rowSession, manager: session.manager, branch: session.branch, rename: session.isLive, live: session.isLive,
            askPending: session.askPending, approvalPending: session.approvalPending,
            approvalTool: escalation?.tool ?? "",
            approvalTarget: escalation.map { $0.deniedPath.isEmpty ? $0.command : $0.deniedPath } ?? "",
            question: question, failure: failure, lastMessage: session.lastMessage,
            modelName: session.model.displayName, archived: isArchived(session),
            deletesChildren: deletesChildTranscripts && !session.delegates.isEmpty,
            updatedAt: DemoTime.rfc3339(session.updatedAt),
            createdAt: DemoTime.rfc3339(session.createdAt),
            subagents: session.delegates.isEmpty ? nil : NavigationSubagentTally(running: running, failed: failed, done: done),
            turnEndedAt: session.turnEndedAt.map(DemoTime.rfc3339), unseen: session.unseen,
            seenThrough: session.isLive ? session.seenThrough.map(DemoTime.rfc3339) : nil,
            runningJobCount: session.jobs.filter(\.isRunning).count,
            runningJobCommand: runningJob?.row.command ?? "", runningJobIntent: runningJob?.intent ?? "",
            watchCount: session.watches.count,
            armedWatchCount: session.watches.filter { $0.watch.active }.count, tasks: tasks, children: [])
    }

    /// hubapi.AttentionRank (hubapi/attention.go:74-89).
    private func attentionRank(_ session: DemoSession) -> Int {
        switch session.status {
        case .failed: 5
        case _ where blockedOnPerson(session): 4
        case .working: 3
        case .awaiting, .idle: 1
        case .ended: 0
        }
    }

    /// hubapi.blockedOnPerson (hubapi/attention.go:63-68).
    func blockedOnPerson(_ session: DemoSession) -> Bool {
        (session.status == .awaiting && session.askPending)
            || (session.approvalPending && (session.status == .working || session.status == .awaiting))
    }

    /// The attention level a session reports (appwire/attention.go:12-41).
    func attentionLevel(_ session: DemoSession) -> String {
        if session.status == .failed { return "error" }
        if blockedOnPerson(session) { return "needs_you" }
        if session.status == .working { return "working" }
        return "idle"
    }

    /// Live top-level sessions, most attention-needing first, then newest
    /// update (internal/hubcore/tree.go:1313-1372, session_order.go:25-48).
    var liveRows: [DemoSession] {
        topLevelSessions.filter { $0.isLive && !isArchived($0) }.sorted { a, b in
            let (ra, rb) = (attentionRank(a), attentionRank(b))
            if ra != rb { return ra > rb }
            if a.updatedAt != b.updatedAt { return a.updatedAt > b.updatedAt }
            return Self.projectOrder(a, b)
        }
    }

    /// Failed sessions first, then questions and approvals, oldest first
    /// (tree.go:1467-1477, hubapi/attention.go:145-154).
    var needsYouRows: [DemoSession] {
        func band(_ s: DemoSession) -> Int { s.status == .failed ? 2 : 1 }
        return topLevelSessions.filter { $0.isLive && !isArchived($0) && ($0.status == .failed || blockedOnPerson($0)) }
            .sorted { a, b in
                if band(a) != band(b) { return band(a) > band(b) }
                if a.updatedAt != b.updatedAt { return a.updatedAt < b.updatedAt }
                return Self.projectOrder(a, b)
            }
    }

    /// Newest creation first, then title, then id (session_order.go:36-48).
    static func projectOrder(_ a: DemoSession, _ b: DemoSession) -> Bool {
        if a.createdAt != b.createdAt { return a.createdAt > b.createdAt }
        let (ta, tb) = (a.title.lowercased(), b.title.lowercased())
        if ta != tb { return ta < tb }
        return a.id < b.id
    }

    /// A project's sessions in one tier: current is active within a day,
    /// recent within two weeks, and an archived session sits in the archived
    /// tier whatever its age (internal/hubcore/tree.go:179-192).
    func projectTier(_ key: String, _ tier: String, sortKey: String = "") -> [DemoSession] {
        let day = 24 * 3_600_000
        return topLevelSessions.filter { session in
            guard session.projectKey == key else { return false }
            if isArchived(session) { return tier == DemoNavigationName.archived }
            let age = nowMs - session.updatedAt
            switch tier {
            case DemoNavigationName.current: return age <= day
            case DemoNavigationName.recent: return age > day && age <= 14 * day
            default: return false
            }
        }.sorted { lhs, rhs in
            if sortKey == ProjectSessionOrder.lastActivity.wireValue && lhs.updatedAt != rhs.updatedAt {
                return lhs.updatedAt > rhs.updatedAt
            }
            return Self.projectOrder(lhs, rhs)
        }
    }

    /// The projects of one catalog: `projects` holds the ones not archived,
    /// `archived_projects` the archived ones
    /// (cmd/evener-hub/navigation_projection.go:176-183).
    func projectSummaries(in catalog: String) -> [NavigationProjectSummary] {
        projectSummaries.filter { catalogOfProject($0.key) == catalog }
    }

    private func catalogOfProject(_ key: String) -> String {
        if archivedProjects.contains(key) { return DemoNavigationName.archivedProjects }
        return key == DemoProjects.smokeTest.key ? DemoNavigationName.testRuns : DemoNavigationName.projects
    }

    func isArchived(_ session: DemoSession) -> Bool {
        session.archived || archivedProjects.contains(session.projectKey)
    }

    /// Projects that hold sessions, by name (tree.go:1447-1452), each with
    /// its rollup (tree.go:1147-1190).
    private var projectSummaries: [NavigationProjectSummary] {
        projects.compactMap { project -> NavigationProjectSummary? in
            let members = topLevelSessions.filter { $0.projectKey == project.key }
            guard !members.isEmpty else { return nil }
            var bestRank = 0
            var rollup = ""
            var live = 0
            var attention = 0
            for session in members where session.isLive && !session.archived {
                let working = session.status == .working || session.jobs.contains(where: \.isRunning)
                    || session.delegates.contains { $0.row.status == DelegatePhase.running.rawValue }
                let rank: Int
                let word: String
                switch session.status {
                case .failed: (rank, word) = (5, DemoValue.rowErrored)
                case _ where blockedOnPerson(session): (rank, word) = (4, DemoValue.awaiting)
                case _ where working: (rank, word) = (2, DemoValue.active)
                default: (rank, word) = (1, DemoValue.idle)
                }
                if rank > bestRank { (bestRank, rollup) = (rank, word) }
                let level = attentionLevel(session)
                if level == "needs_you" || level == "error" { attention += 1 } else if working { live += 1 }
            }
            return NavigationProjectSummary(
                key: project.key, name: project.name, workingDir: project.workingDir, rollupState: rollup,
                rollupLive: live, rollupAttn: attention, moreArchived: projectTier(project.key, DemoNavigationName.archived).count,
                isArchived: archivedProjects.contains(project.key), favorite: favoriteProjects.contains(project.key),
                sessionCount: members.count)
        }.sorted { ($0.name.lowercased(), $0.key) < ($1.name.lowercased(), $1.key) }
    }

    /// The sessions attention is reported for: live and not archived.
    private var attendedSessions: [DemoSession] {
        topLevelSessions.filter { $0.isLive && !isArchived($0) }
    }

    var attentionSummary: AttentionSummary {
        let levels = attendedSessions.map(attentionLevel)
        return AttentionSummary(
            needsYou: levels.filter { $0 == "needs_you" }.count, error: levels.filter { $0 == "error" }.count,
            working: levels.filter { $0 == "working" }.count)
    }

    /// The manifest (cmd/evener-hub/navigation_projection.go:200-215). Its
    /// local source row is web_api_tree.go:1079-1111's.
    func manifest(revision: UInt) -> NavigationManifest {
        NavigationManifest(
            generationId: navigation.generationID, revision: revision,
            sources: [Source(id: DemoValue.localSource, label: "this host", kind: DemoValue.localSource, online: true,
                             threadStartIdempotency: true)],
            attentionSummary: attentionSummary,
            sections: NavigationSections(
                live: NavigationResourceDescriptor(count: liveRows.count),
                needsYou: NavigationResourceDescriptor(count: needsYouRows.count),
                pinSections: NavigationResourceDescriptor(count: pinNames.count)),
            catalogs: NavigationCatalogs(
                projects: NavigationResourceDescriptor(
                    count: projectSummaries(in: DemoNavigationName.projects).count),
                archivedProjects: NavigationResourceDescriptor(
                    count: projectSummaries(in: DemoNavigationName.archivedProjects).count),
                testRuns: NavigationResourceDescriptor(count: projectSummaries(in: DemoNavigationName.testRuns).count)))
    }

    // MARK: Revisions and invalidation

    /// The content of every semantic resource, encoded, so a change bumps
    /// its revision (navigation_service.go:1099-1127).
    private func fingerprints() -> [DemoNavigationResource: Data] {
        var prints: [DemoNavigationResource: Data] = [
            .manifest: DemoWire.fingerprint(manifest(revision: 0)),
            .section(DemoNavigationName.live): DemoWire.fingerprint(liveRows.map(navigationRow)),
            .section(DemoNavigationName.needsYou): DemoWire.fingerprint(needsYouRows.map(navigationRow)),
            .pinCatalog: DemoWire.fingerprint(pinDescriptors),
            .catalog(DemoNavigationName.projects): DemoWire.fingerprint(
                projectSummaries(in: DemoNavigationName.projects)),
            .catalog(DemoNavigationName.archivedProjects): DemoWire.fingerprint(
                projectSummaries(in: DemoNavigationName.archivedProjects)),
            .catalog(DemoNavigationName.testRuns): DemoWire.fingerprint(projectSummaries(in: DemoNavigationName.testRuns)),
        ]
        for id in pinNames.keys { prints[.pinSection(id)] = DemoWire.fingerprint(pinnedSessions(id).map(navigationRow)) }
        for project in projects {
            let tiers = [DemoNavigationName.current, DemoNavigationName.recent, DemoNavigationName.archived].map {
                projectTier(project.key, $0).map(navigationRow)
            }
            prints[.project(project.key)] = DemoWire.fingerprint(tiers)
        }
        return prints
    }

    /// Records the current content as revision 1 of every resource.
    func seedNavigation() {
        for (resource, print) in fingerprints() {
            navigation.revisions[resource] = (1, print)
        }
        for session in attendedSessions {
            attentionLevels[session.id] = attentionLevel(session)
        }
    }

    /// Bumps the revision of every resource whose content changed and
    /// announces them, then announces attention transitions. Returns the
    /// targets published.
    @discardableResult
    func publish() -> [NavigationInvalidationTarget] {
        var targets: [NavigationInvalidationTarget] = []
        for (resource, print) in fingerprints() {
            guard let held = navigation.revisions[resource] else {
                navigation.revisions[resource] = (1, print)
                targets.append(resource.target(revision: 1))
                continue
            }
            guard held.fingerprint != print else { continue }
            navigation.revisions[resource] = (held.revision + 1, print)
            targets.append(resource.target(revision: held.revision + 1))
        }
        // Sorted by kind, section, section id, catalog, project key
        // (navigation_service.go:1486-1495).
        targets.sort {
            [$0.kind.rawValue, $0.section, $0.sectionId, $0.catalog, $0.projectKey].joined(separator: "\u{0}")
                < [$1.kind.rawValue, $1.section, $1.sectionId, $1.catalog, $1.projectKey].joined(separator: "\u{0}")
        }
        if !targets.isEmpty {
            navigation.sequence += 1
            broadcast(.evenerNavigationInvalidated, NavigationInvalidatedPayload(
                generationId: navigation.generationID, sequence: navigation.sequence, targets: targets))
        }
        publishAttention()
        return targets
    }

    /// Announces sessions whose attention level moved, with the whole
    /// summary (internal/hubcore/attention.go:177-204). A session that left
    /// is announced at idle.
    private func publishAttention() {
        var changed: [AttentionChanged] = []
        var levels: [String: String] = [:]
        for session in attendedSessions {
            let level = attentionLevel(session)
            levels[session.id] = level
            let previous = attentionLevels[session.id] ?? "idle"
            guard previous != level else { continue }
            changed.append(AttentionChanged(
                ref: session.ref, threadId: session.id, title: session.title,
                project: project(session.projectKey)?.name ?? "", level: level, askPending: session.askPending,
                approvalPending: session.approvalPending, pendingQuestion: session.pendingQuestion,
                publishedAt: nowMs, prevLevel: previous))
        }
        for (id, previous) in attentionLevels where levels[id] == nil && previous != "idle" {
            let session = sessions[id]
            changed.append(AttentionChanged(
                threadId: id, title: session?.title ?? "", project: session.flatMap { project($0.projectKey)?.name } ?? "",
                level: "idle", prevLevel: previous))
        }
        attentionLevels = levels
        guard !changed.isEmpty else { return }
        broadcast(.evenerAttentionChanged, AttentionChangedPayload(changed: changed, summary: attentionSummary))
    }

    // MARK: evener/navigation/read

    /// cmd/evener-hub/app_navigation.go and navigation_service.go: a full
    /// snapshot of one resource page. `base` is never answered with
    /// not_modified or a delta; a full snapshot is always correct.
    func navigationRead(_ params: NavigationReadParams) throws -> NavigationReadResponse {
        guard params.representationVersion == 3 else { throw DemoWireError.invalidNavigationParams }
        let offset = params.offset ?? 0
        func limit(_ maximum: UInt) throws -> UInt {
            guard let limit = params.limit else { return maximum }
            guard limit > 0, limit <= maximum else { throw DemoWireError.invalidNavigationParams }
            return limit
        }

        let key: DemoNavigationKey
        let resource: DemoNavigationResource
        var builder: DemoNavigationSnapshot
        switch params.resource {
        case DemoNavigationName.manifest:
            key = DemoNavigationKey(kind: DemoNavigationName.manifest)
            resource = .manifest
            builder = DemoNavigationSnapshot(key: key)
            builder.metadata = try JSONValue(encoding: manifest(revision: navigation.revision(resource)))
            builder.container(key.rootContainerKey(DemoNavigationName.manifestSlot),
                              NavigationContainerOwner(kind: DemoNavigationName.resourceRoot,
                                                       slot: DemoNavigationName.manifestSlot), [])
        case DemoNavigationName.section:
            guard [DemoNavigationName.live, DemoNavigationName.needsYou].contains(params.section) else {
                throw DemoWireError.invalidNavigationParams
            }
            key = DemoNavigationKey(kind: params.section, offset: offset,
                                    limit: try limit(DemoNavigationName.sectionRowLimit))
            resource = .section(params.section)
            let rows = params.section == DemoNavigationName.live ? liveRows : needsYouRows
            builder = DemoNavigationSnapshot(key: key)
            let page = Self.page(rows, offset: key.offset, limit: key.limit)
            // navigation_normalize.go:22.
            builder.metadata = try JSONValue(encoding: NavigationSectionMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource), offset: key.offset,
                limit: key.limit, remaining: page.remaining, truncated: false))
            builder.addSessions(page.rows.map(navigationRow), slot: DemoNavigationName.sessionsSlot)
        case DemoNavigationName.pinCatalog:
            key = DemoNavigationKey(kind: DemoNavigationName.pinCatalog, offset: offset,
                                    limit: try limit(DemoNavigationName.catalogRowLimit))
            resource = .pinCatalog
            builder = DemoNavigationSnapshot(key: key)
            let page = Self.page(pinDescriptors, offset: key.offset, limit: key.limit)
            // navigation_normalize.go:29.
            builder.metadata = try JSONValue(encoding: NavigationPinSectionCatalogMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource), offset: key.offset,
                limit: key.limit, remaining: page.remaining))
            var children: [String] = []
            for section in page.rows {
                let entity = key.entityKey(kind: NavigationCodec.pinSectionKind, identity: section.id)
                children.append(entity)
                builder.entities.append(NavigationEntityRecord(key: entity, kind: NavigationCodec.pinSectionKind,
                    value: try JSONValue(encoding: section)))
            }
            builder.container(key.rootContainerKey(DemoNavigationName.pinSectionsSlot),
                              NavigationContainerOwner(kind: DemoNavigationName.resourceRoot,
                                                       slot: DemoNavigationName.pinSectionsSlot), children)
        case DemoNavigationName.pinSection:
            guard pinNames[params.sectionId] != nil else { throw DemoWireError.navigationUnavailable }
            key = DemoNavigationKey(kind: DemoNavigationName.pinSection, sectionID: params.sectionId, offset: offset,
                                    limit: try limit(DemoNavigationName.sectionRowLimit))
            resource = .pinSection(params.sectionId)
            builder = DemoNavigationSnapshot(key: key)
            let page = Self.page(pinnedSessions(params.sectionId), offset: key.offset, limit: key.limit)
            builder.metadata = try JSONValue(encoding: NavigationSectionMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource), offset: key.offset,
                limit: key.limit, remaining: page.remaining))
            builder.addSessions(page.rows.map(navigationRow), slot: DemoNavigationName.sessionsSlot)
        case DemoNavigationName.catalog:
            guard [DemoNavigationName.projects, DemoNavigationName.archivedProjects, DemoNavigationName.testRuns]
                .contains(params.catalog)
            else { throw DemoWireError.invalidNavigationParams }
            key = DemoNavigationKey(kind: params.catalog, offset: offset,
                                    limit: try limit(DemoNavigationName.catalogRowLimit))
            resource = .catalog(params.catalog)
            let page = Self.page(projectSummaries(in: params.catalog), offset: key.offset, limit: key.limit)
            builder = DemoNavigationSnapshot(key: key)
            // navigation_normalize.go:42.
            builder.metadata = try JSONValue(encoding: NavigationProjectCatalogMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource), offset: key.offset,
                limit: key.limit, remaining: page.remaining))
            var children: [String] = []
            for project in page.rows {
                let entityKey = key.entityKey(kind: DemoNavigationName.projectKind, identity: project.key)
                builder.entities.append(NavigationEntityRecord(
                    key: entityKey, kind: DemoNavigationName.projectKind, value: try JSONValue(encoding: project)))
                children.append(entityKey)
            }
            builder.container(key.rootContainerKey(DemoNavigationName.projectsSlot),
                              NavigationContainerOwner(kind: DemoNavigationName.resourceRoot,
                                                       slot: DemoNavigationName.projectsSlot), children)
        case DemoNavigationName.project:
            guard project(params.projectKey) != nil else { throw DemoWireError.navigationUnavailable }
            key = DemoNavigationKey(kind: DemoNavigationName.project, projectKey: params.projectKey,
                                    catalog: params.catalog)
            resource = .project(params.projectKey)
            builder = DemoNavigationSnapshot(key: key)
            let current = projectTier(params.projectKey, DemoNavigationName.current)
            let recent = projectTier(params.projectKey, DemoNavigationName.recent)
            let archived = projectTier(params.projectKey, DemoNavigationName.archived)
            // navigation_normalize.go:55.
            builder.metadata = try JSONValue(encoding: NavigationProjectMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource),
                key: params.projectKey, currentRemaining: 0, recentRemaining: 0, archivedRemaining: 0,
                truncated: false))
            // The anchor entity holds only the project's key
            // (navigationProjectAnchor, navigation_normalize.go:75-77).
            let anchor = key.entityKey(kind: DemoNavigationName.projectKind, identity: params.projectKey)
            builder.entities.append(NavigationEntityRecord(
                key: anchor, kind: DemoNavigationName.projectKind, value: ["key": .string(params.projectKey)]))
            builder.addSessions(current.map(navigationRow), slot: DemoNavigationName.current, owner: anchor)
            builder.addSessions(recent.map(navigationRow), slot: DemoNavigationName.recent, owner: anchor)
            builder.addSessions(archived.map(navigationRow), slot: DemoNavigationName.archived, owner: anchor)
        case DemoNavigationName.projectPage:
            guard [DemoNavigationName.current, DemoNavigationName.recent, DemoNavigationName.archived]
                .contains(params.tier)
            else { throw DemoWireError.invalidNavigationParams }
            guard project(params.projectKey) != nil else { throw DemoWireError.navigationUnavailable }
            key = DemoNavigationKey(kind: DemoNavigationName.projectPage, projectKey: params.projectKey,
                                    tier: params.tier, catalog: params.catalog, sortKey: params.sortKey, offset: offset,
                                    limit: try limit(DemoNavigationName.sectionRowLimit))
            resource = .project(params.projectKey)
            let page = Self.page(projectTier(params.projectKey, params.tier, sortKey: params.sortKey), offset: key.offset, limit: key.limit)
            builder = DemoNavigationSnapshot(key: key)
            // navigation_normalize.go:68.
            builder.metadata = try JSONValue(encoding: NavigationProjectPageMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource),
                key: params.projectKey, tier: params.tier, offset: key.offset, limit: key.limit,
                remaining: page.remaining, truncated: false))
            builder.addSessions(page.rows.map(navigationRow), slot: DemoNavigationName.sessionsSlot)
        case DemoNavigationName.location:
            // Where one session sits: its project, its tier there, and the
            // top-level session it belongs to (app_navigation.go:145-153,
            // navigation_normalize.go:73-84). A client reads it to confirm
            // an archive.
            guard let session = try? session(ref: params.ref) else { throw DemoWireError.navigationUnavailable }
            var root = session
            while let parent = root.parentID.flatMap({ sessions[$0] }) { root = parent }
            key = DemoNavigationKey(kind: DemoNavigationName.location, id: session.ref)
            resource = .project(session.projectKey)
            builder = DemoNavigationSnapshot(key: key)
            let tier = [DemoNavigationName.current, DemoNavigationName.recent, DemoNavigationName.archived]
                .first { tier in projectTier(session.projectKey, tier).contains { $0.id == root.id } } ?? ""
            builder.metadata = try JSONValue(encoding: NavigationSessionLocationMetadata(
                generationId: navigation.generationID, revision: navigation.revision(resource), ref: session.ref,
                topLevelRef: root.ref,
                catalog: catalogOfProject(session.projectKey),
                projectKey: session.projectKey, topLevel: session.isTopLevel, tier: tier,
                pinSectionId: sessionPins[session.ref] ?? ""))
            builder.addSessions([navigationRow(session)], slot: DemoNavigationName.sessionSlot)
        default:
            throw DemoWireError.invalidNavigationParams
        }

        let revision = navigation.revision(resource)
        return NavigationReadResponse(
            status: DemoNavigationName.ok, representation: .snapshot, generationId: navigation.generationID,
            revision: revision, etag: key.etag(generation: navigation.generationID, revision: revision),
            data: try JSONValue(encoding: builder.snapshot()))
    }

    private static func page<Row>(_ rows: [Row], offset: UInt, limit: UInt) -> (rows: [Row], remaining: Int) {
        let start = min(Int(offset), rows.count)
        let end = min(start + Int(limit), rows.count)
        return (Array(rows[start..<end]), rows.count - end)
    }

    // MARK: evener/session/seen/set

    /// cmd/evener-hub/app_session_seen.go: marks sessions seen through a
    /// time, or unread, and returns the committed navigation receipt.
    func seenSet(_ params: SessionSeenSetParams) throws -> SessionSeenSetResponse {
        guard !params.sessions.isEmpty, params.sessions.count <= 500 else {
            throw DemoWireError.invalidParams("sessions must hold 1 to 500 entries")
        }
        var changed = false
        for mark in params.sessions {
            guard (mark.seenThrough > 0) != mark.unread else {
                throw DemoWireError.invalidParams("each entry sets exactly one of seenThrough or unread")
            }
            guard let session = try? session(ref: mark.ref), session.isTopLevel else { continue }
            if mark.unread {
                if !session.unseen, session.turnEndedAt != nil {
                    session.seenThrough = nil
                    changed = true
                }
            } else if mark.seenThrough > (session.seenThrough ?? 0) {
                session.seenThrough = mark.seenThrough
                changed = true
            }
        }
        let targets = changed ? publish() : []
        return SessionSeenSetResponse(
            ok: true, changed: changed,
            navigation: NavigationMutation(generationId: navigation.generationID, targets: targets))
    }
}

/// A normalized navigation graph under construction
/// (cmd/evener-hub/navigation_normalize.go:113-157).
struct DemoNavigationSnapshot {
    let key: DemoNavigationKey
    var metadata: JSONValue = .object([:])
    var entities: [NavigationEntityRecord] = []
    var containers: [NavigationOrderContainer] = []

    init(key: DemoNavigationKey) {
        self.key = key
    }

    mutating func container(_ key: String, _ owner: NavigationContainerOwner, _ children: [String]) {
        containers.append(NavigationOrderContainer(key: key, owner: owner, children: children))
    }

    /// Adds sessions as entities, each with its own empty children container,
    /// under the resource root or under `owner`'s slot.
    mutating func addSessions(_ rows: [NavigationSessionSummary], slot: String, owner: String? = nil) {
        var children: [String] = []
        for row in rows {
            let entityKey = key.entityKey(kind: DemoNavigationName.sessionKind, identity: row.ref)
            // Value encoding of a generated type cannot fail.
            entities.append(NavigationEntityRecord(
                key: entityKey, kind: DemoNavigationName.sessionKind, value: try! JSONValue(encoding: row)))
            children.append(entityKey)
            container("\(entityKey)/\(DemoNavigationName.childrenSlot)",
                      NavigationContainerOwner(kind: DemoNavigationName.entityOwner, slot: DemoNavigationName.childrenSlot,
                                               entityKey: entityKey), [])
        }
        if let owner {
            container("\(owner)/\(slot)",
                      NavigationContainerOwner(kind: DemoNavigationName.entityOwner, slot: slot, entityKey: owner),
                      children)
        } else {
            container(key.rootContainerKey(slot),
                      NavigationContainerOwner(kind: DemoNavigationName.resourceRoot, slot: slot), children)
        }
    }

    /// Entities by kind then key, containers by key
    /// (hubapi/navigation_delta.go:273-281).
    func snapshot() -> NavigationSnapshot {
        NavigationSnapshot(
            metadata: metadata,
            entities: entities.sorted { ($0.kind, $0.key) < ($1.kind, $1.key) },
            containers: containers.sorted { $0.key < $1.key })
    }
}

enum DemoTime {
    /// Go's RFC3339Nano for a Unix-millisecond time, in UTC.
    /// The milliseconds are written from the integer, so a client that parses
    /// the time back gets exactly `ms`, as seen marks need.
    static func rfc3339(_ ms: Int) -> String {
        String(rfc3339Seconds(ms).dropLast()) + String(format: ".%03dZ", ms % 1000)
    }

    /// Go's RFC3339 (whole seconds), which job rows use.
    static func rfc3339Seconds(_ ms: Int) -> String {
        wholeSeconds.format(Date(timeIntervalSince1970: Double(ms / 1000)))
    }

    private static let wholeSeconds = Date.ISO8601FormatStyle()
}
