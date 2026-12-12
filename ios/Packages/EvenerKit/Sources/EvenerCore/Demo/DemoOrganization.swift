import AppWireTypes
import Foundation

extension DemoWorld {
    private func receipt() -> NavigationMutation {
        NavigationMutation(generationId: navigation.generationID, targets: publish())
    }

    var pinDescriptors: [NavigationPinSectionDescriptor] {
        pinNames.sorted { $0.key < $1.key }.map { id, name in
            NavigationPinSectionDescriptor(id: id, name: name, count: sessionPins.values.filter { $0 == id }.count)
        }
    }

    func pinnedSessions(_ id: String) -> [DemoSession] {
        topLevelSessions.filter { sessionPins[$0.ref] == id }.sorted { $0.ref < $1.ref }
    }

    func assignPin(_ params: SessionPinAssignParams) throws -> SessionPinAssignResponse {
        let ref = try session(ref: params.sessionRef).ref
        let id: String
        if let existing = params.sectionId, pinNames[existing] != nil {
            id = existing
        } else if let name = params.sectionName?.trimmingCharacters(in: .whitespacesAndNewlines), !name.isEmpty {
            id = pinNames.first { $0.value == name }?.key ?? UUID().uuidString.lowercased()
            pinNames[id] = name
        } else { throw DemoWireError.invalidNavigationParams }
        let old = sessionPins.updateValue(id, forKey: ref)
        return SessionPinAssignResponse(ok: true, changed: old != id, assignment: SessionPinAssignment(
            sessionRef: ref, section: PinSection(id: id, name: pinNames[id]!, memberCount: pinnedSessions(id).count)),
            navigation: receipt())
    }

    func unpin(_ params: SessionPinUnpinParams) -> SessionPinUnpinResponse {
        let changed = sessionPins.removeValue(forKey: params.sessionRef) != nil
        return SessionPinUnpinResponse(ok: true, changed: changed, assignment: SessionPinUnpinAssignment(
            sessionRef: params.sessionRef), navigation: receipt())
    }

    func renamePin(_ params: PinSectionRenameParams) throws -> PinSectionRenameResponse {
        guard let before = pinNames[params.sectionId], !params.name.isEmpty else { throw DemoWireError.invalidNavigationParams }
        pinNames[params.sectionId] = params.name
        return PinSectionRenameResponse(ok: true, changed: before != params.name, section: PinSection(
            id: params.sectionId, name: params.name, memberCount: pinnedSessions(params.sectionId).count), navigation: receipt())
    }

    func deletePin(_ params: PinSectionDeleteParams) throws -> PinSectionDeleteResponse {
        guard pinNames.removeValue(forKey: params.sectionId) != nil else { throw DemoWireError.invalidNavigationParams }
        let count = pinnedSessions(params.sectionId).count
        sessionPins = sessionPins.filter { $0.value != params.sectionId }
        return PinSectionDeleteResponse(ok: true, changed: true, memberCount: count, navigation: receipt())
    }

    func setFavorite(_ params: FavoriteSetParams) throws -> FavoriteSetResponse {
        guard project(params.id) != nil else { throw DemoWireError.invalidNavigationParams }
        if params.favorited { favoriteProjects.insert(params.id) } else { favoriteProjects.remove(params.id) }
        return FavoriteSetResponse(ok: true, navigation: receipt())
    }

    func endSession(_ ref: String) throws -> EmptyResponse {
        let session = try session(ref: ref)
        session.status = .ended
        cycleDue[session.id] = nil
        session.playback = nil
        let ended = session.activeTurnID ?? ""
        session.activeTurnID = nil
        sendStatus(session, endedTurnID: ended)
        return EmptyResponse()
    }

    func deleteSession(_ params: SessionDeleteParams) throws -> SessionDeleteResponse {
        let item = try session(ref: params.ref)
        let children = params.includeChildren ? children(of: item) : []
        guard !children.isEmpty else {
            guard !item.isLive else {
                return SessionDeleteResponse(skipped: [DeletionSkip(id: item.id, reason: "live")], navigation: receipt())
            }
            remove(item)
            return SessionDeleteResponse(deleted: [item.id], navigation: receipt())
        }
        var deleted: [String] = []
        var skipped: [DeletionSkip] = []
        for child in children {
            guard !child.isLive else {
                skipped.append(DeletionSkip(id: child.id, reason: "live", kind: "live"))
                continue
            }
            remove(child)
            deleted.append(child.id)
        }
        guard !item.isLive else {
            skipped.append(DeletionSkip(id: item.id, reason: "live", kind: "live"))
            return SessionDeleteResponse(deleted: deleted, skipped: skipped, navigation: receipt())
        }
        remove(item)
        deleted.append(item.id)
        return SessionDeleteResponse(deleted: deleted, skipped: skipped, navigation: receipt())
    }

    private func remove(_ item: DemoSession) {
        sessions[item.id] = nil
        sessionPins[item.ref] = nil
    }

    func deleteProject(_ params: ProjectDeleteParams) throws -> ProjectDeleteResponse {
        guard project(params.key)?.workingDir == params.workingDir else { throw DemoWireError.invalidNavigationParams }
        let members = sessions.values.filter { $0.projectKey == params.key }
        guard !members.contains(where: \.isLive) else { throw DemoWireError.invalidParams("Project has live sessions") }
        for item in members {
            remove(item)
        }
        projects.removeAll { $0.key == params.key }
        return ProjectDeleteResponse(deleted: members.map(\.id), navigation: receipt())
    }

    func archivedList(_ params: ArchivedListParams) throws -> ArchivedListResponse {
        guard project(params.projectKey) != nil else { throw DemoWireError.invalidNavigationParams }
        let rows = projectTier(params.projectKey, DemoNavigationName.archived, sortKey: params.sortKey).map(navigationRow)
        let revision = String(navigation.revision(.project(params.projectKey)))
        if params.cursor.isEmpty, params.revision == revision {
            return ArchivedListResponse(total: rows.count, catalog: params.catalog, sortKey: params.sortKey,
                revision: revision, unchanged: true)
        }
        let offset = Int(params.cursor) ?? 0
        guard offset >= 0, offset <= rows.count else { throw DemoWireError.invalidNavigationParams }
        let page = Array(rows.dropFirst(offset).prefix(params.limit == 0 ? 50 : params.limit))
        let next = offset + page.count
        return ArchivedListResponse(sessions: try JSONValue(encoding: page),
            nextCursor: next < rows.count ? String(next) : "", total: rows.count, catalog: params.catalog, sortKey: params.sortKey,
            revision: revision)
    }
}
