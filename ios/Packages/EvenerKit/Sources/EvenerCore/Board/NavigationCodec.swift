import AppWireTypes
import Foundation

/// A navigation read the codec refused.
enum NavigationCodecError: Error, Equatable {
    /// The response's envelope, graph, metadata, or a value record is not
    /// what the resource's representation allows. Names a category, never
    /// the response's content.
    case invalid(String)
    /// A delta or not-modified answer to a read that sent no base: this
    /// client never sends one, so the answer cannot be applied.
    case baseInvalid
}

/// One decoded navigation read.
enum DecodedNavigationRead: Equatable {
    /// The resource no longer exists: an empty, loaded page.
    case gone(NavigationReadBase)
    case snapshot(NavigationReadBase, NavigationGraph)

    var version: NavigationReadBase {
        switch self {
        case .gone(let version), .snapshot(let version, _): version
        }
    }
}

/// A validated snapshot: the typed metadata and entities, and the order
/// containers that place them.
struct NavigationGraph: Equatable {
    enum Metadata: Equatable {
        case manifest(NavigationManifest)
        case section(NavigationSectionMetadata)
        case pinCatalog(NavigationPinSectionCatalogMetadata)
        case catalog(NavigationProjectCatalogMetadata)
        case projectPage(NavigationProjectPageMetadata)
        case location(NavigationSessionLocationMetadata)
    }

    enum Entity: Equatable {
        case session(NavigationSessionSummary)
        case project(NavigationProjectSummary)
        case pinSection(NavigationPinSectionDescriptor)
    }

    let metadata: Metadata
    let entities: [String: Entity]
    let containers: [String: NavigationOrderContainer]
}

/// Validates a hub navigation response against the resource that asked for
/// it, and materializes the rows it carries. Port of the decode and
/// materialize half of `appwire-client/typescript/state/navigation/codec.ts`,
/// for the snapshot reads the Board makes (no base, no deltas).
///
/// The structure is strict: the snapshot, entity, container, and owner
/// records and the paging metadata may carry no key this client does not
/// know, and every key and edge must fit the resource's view scope. Value
/// records are lenient about keys (a newer hub adds optional ones) and
/// strict about the values they carry, within the hub's own bounds.
enum NavigationCodec {
    static func decode(_ key: NavigationResourceKey, _ response: NavigationReadResponse) throws(NavigationCodecError)
        -> DecodedNavigationRead
    {
        guard safeString(response.generationId, max: 256), safeString(response.etag, max: 1024) else {
            throw .invalid("response envelope")
        }
        let version = NavigationReadBase(
            generationId: response.generationId, revision: response.revision, etag: response.etag)
        switch response.status {
        case "not_modified":
            throw .baseInvalid
        case "gone":
            return .gone(version)
        case "ok":
            break
        default:
            throw .invalid("v3 response")
        }
        switch response.representation {
        case .snapshot:
            return .snapshot(version, try graph(key, version, response.data))
        case .delta:
            throw .baseInvalid
        default:
            throw .invalid("v3 response")
        }
    }

    // MARK: Materialized rows

    /// A paged resource's rows in the hub's order, and how many follow.
    struct Page<Row> {
        var rows: [Row]
        var remaining: Int
    }

    static func sessions(_ graph: NavigationGraph) -> Page<NavigationSessionSummary> {
        page(graph) { if case .session(let row) = $0 { row } else { nil } }
    }

    static func pinSections(_ graph: NavigationGraph) -> Page<NavigationPinSectionDescriptor> {
        page(graph) { if case .pinSection(let row) = $0 { row } else { nil } }
    }

    static func projects(_ graph: NavigationGraph) -> Page<NavigationProjectSummary> {
        page(graph) { if case .project(let row) = $0 { row } else { nil } }
    }

    static func manifest(_ graph: NavigationGraph) -> NavigationManifest? {
        if case .manifest(let manifest) = graph.metadata { return manifest }
        return nil
    }

    /// A location's metadata with the session its root holds.
    static func location(_ graph: NavigationGraph) -> NavigationSessionLocation? {
        guard case .location(let metadata) = graph.metadata else { return nil }
        return NavigationSessionLocation(
            generationId: metadata.generationId,
            revision: metadata.revision,
            ref: metadata.ref,
            topLevelRef: metadata.topLevelRef,
            catalog: metadata.catalog,
            projectKey: metadata.projectKey,
            topLevel: metadata.topLevel,
            tier: metadata.tier,
            pinSectionId: metadata.pinSectionId,
            session: sessions(graph).rows.first
        )
    }

    private static func page<Row>(_ graph: NavigationGraph, _ row: (NavigationGraph.Entity) -> Row?) -> Page<Row> {
        let root = graph.containers.values.first { $0.owner.kind == ownerResourceRoot }
        let rows = (root?.children ?? []).compactMap { graph.entities[$0].flatMap(row) }
        let remaining: Int =
            switch graph.metadata {
            case .manifest, .location: 0
            case .section(let metadata): metadata.remaining
            case .pinCatalog(let metadata): metadata.remaining
            case .catalog(let metadata): metadata.remaining
            case .projectPage(let metadata): metadata.remaining
            }
        return Page(rows: rows, remaining: remaining)
    }

    // MARK: Graph

    // The graph vocabulary of representation 3, which the wire carries as
    // plain strings (see NavigationResourceKey). Go writes these inline:
    // cmd/evener-hub/navigation_normalize.go:35-120 and
    // hubapi/navigation_delta.go:219-239.
    static let ownerResourceRoot = "resource_root"
    static let ownerEntity = "entity"
    static let childrenSlot = "children"
    static let sessionKind = "session"
    static let projectKind = "project"
    static let pinSectionKind = "pin_section"

    static let maxSessionEntities = 2000
    static let maxGraphEntities = maxSessionEntities + 1
    static let maxGraphContainers = maxSessionEntities + 3
    static let maxProjectSources = 65
    static let maxProjectMembers = 256

    private static func graph(_ key: NavigationResourceKey, _ version: NavigationReadBase, _ data: JSONValue)
        throws(NavigationCodecError) -> NavigationGraph
    {
        guard exactKeys(data, WireKeys.snapshot), case .array(let rawEntities)? = data[WireKeys.entitiesMember],
            case .array(let rawContainers)? = data[WireKeys.containersMember],
            let metadataValue = data[WireKeys.metadataMember]
        else { throw .invalid("snapshot") }

        let metadata = try resourceMetadata(key, version, metadataValue)
        guard rawEntities.count <= maxGraphEntities, rawContainers.count <= maxGraphContainers else {
            throw .invalid("resource graph")
        }

        var entities: [String: NavigationGraph.Entity] = [:]
        var logical: Set<String> = []
        var sessionEntities = 0
        for raw in rawEntities {
            guard exactKeys(raw, WireKeys.entity), let record = typed(raw, as: NavigationEntityRecord.self),
                entityKeyValid(key, record.key), safeString(record.kind, max: 128), case .object = record.value,
                entities[record.key] == nil
            else { throw .invalid("entity schema") }
            let (entity, identity) = try entityValue(key, record)
            if case .session = entity {
                sessionEntities += 1
                if sessionEntities > maxSessionEntities { throw .invalid("resource graph") }
            }
            guard logical.insert(identity).inserted else { throw .invalid("logical identity") }
            entities[record.key] = entity
        }
        if key == .manifest, !entities.isEmpty { throw .invalid("entity schema") }
        if case .location = key, entities.count > 1 { throw .invalid("resource graph") }

        var containers: [String: NavigationOrderContainer] = [:]
        var roots = 0
        var parents: [String: String] = [:]
        var slots: [String: Set<String>] = [:]
        for raw in rawContainers {
            guard exactKeys(raw, WireKeys.container), let ownerValue = raw[WireKeys.ownerMember],
                let container = typed(raw, as: NavigationOrderContainer.self), containers[container.key] == nil,
                safeString(container.key, max: 2048), containerKeyValid(key, container.key),
                ownerValid(ownerValue, container.owner),
                container.children.allSatisfy({ entityKeyValid(key, $0) })
            else { throw .invalid("container schema") }
            if container.owner.kind == ownerResourceRoot {
                roots += 1
                guard container.owner.slot == key.rootSlot, container.key == key.rootContainerKey(slot: key.rootSlot)
                else { throw .invalid("resource graph") }
                // A location's root holds its one session.
                let maximum = if case .location = key { 1 } else { key.effectiveLimit }
                if maximum == 0 ? !container.children.isEmpty : container.children.count > maximum {
                    throw .invalid("resource graph")
                }
            } else {
                // Only a session owns a container on the resources the Board
                // reads (a project resource's anchor is the other owner), and
                // representation 3 places every session flat in the root, so
                // a session's children container is always empty.
                let ownerKey = container.owner.entityKey
                guard let owner = entities[ownerKey],
                    container.key
                        == NavigationResourceKey.ownedContainerKey(entityKey: ownerKey, slot: container.owner.slot),
                    case .session = owner, container.owner.slot == childrenSlot, container.children.isEmpty
                else { throw .invalid("resource graph") }
                slots[ownerKey, default: []].insert(container.owner.slot)
            }
            for child in container.children {
                guard entities[child] != nil, parents[child] == nil else { throw .invalid("resource graph") }
                parents[child] = container.key
            }
            containers[container.key] = container
        }
        guard roots == 1 else { throw .invalid("resource graph") }
        for (entityKey, entity) in entities {
            guard parents[entityKey] != nil else { throw .invalid("resource graph") }
            let owned = slots[entityKey] ?? []
            if case .session = entity {
                guard owned == [childrenSlot] else { throw .invalid("resource graph") }
            } else if !owned.isEmpty {
                throw .invalid("resource graph")
            }
        }
        // With every edge in the root and owned containers always empty, the
        // graph is one level deep, so the depth and cycle checks the codec
        // runs for project anchors cannot fail here.
        return NavigationGraph(metadata: metadata, entities: entities, containers: containers)
    }

    private static func ownerValid(_ raw: JSONValue, _ owner: NavigationContainerOwner) -> Bool {
        switch owner.kind {
        case ownerResourceRoot:
            exactKeys(raw, WireKeys.rootOwner) && safeString(owner.slot, max: 128)
        case ownerEntity:
            exactKeys(raw, WireKeys.entityOwner) && safeString(owner.entityKey, max: 2048)
                && safeString(owner.slot, max: 128)
        default:
            false
        }
    }

    private static func entityKeyValid(_ key: NavigationResourceKey, _ value: String) -> Bool {
        let prefix = "\(key.viewScope)/entity/"
        guard value.hasPrefix(prefix) else { return false }
        let digest = value.utf8.dropFirst(prefix.utf8.count)
        return digest.count == 64 && digest.allSatisfy { (0x30...0x39).contains($0) || (0x61...0x66).contains($0) }
    }

    private static func containerKeyValid(_ key: NavigationResourceKey, _ value: String) -> Bool {
        let root = "\(key.viewScope)/root/"
        if value.hasPrefix(root) { return value.count > root.count }
        // <entity key>/<slot>, where the slot holds no slash.
        guard let slash = value.lastIndex(of: "/") else { return false }
        let slot = value[value.index(after: slash)...]
        return !slot.isEmpty && entityKeyValid(key, String(value[..<slash]))
    }

    private static func entityValue(_ key: NavigationResourceKey, _ record: NavigationEntityRecord)
        throws(NavigationCodecError) -> (NavigationGraph.Entity, String)
    {
        switch key {
        case .manifest:
            throw .invalid("entity schema")
        case .pinCatalog:
            guard record.kind == pinSectionKind, let row = typed(record.value, as: NavigationPinSectionDescriptor.self),
                pinSectionValid(row)
            else { throw .invalid("entity schema") }
            return (.pinSection(row), "pin_section\u{0}\(row.id)")
        case .catalog:
            guard record.kind == projectKind, let row = typed(record.value, as: NavigationProjectSummary.self),
                projectValid(row)
            else { throw .invalid("entity schema") }
            return (.project(row), "project\u{0}\(row.key)")
        case .section, .pinSection, .projectPage, .location:
            guard record.kind == sessionKind, let row = typed(record.value, as: NavigationSessionSummary.self),
                sessionValid(row), row.children.isEmpty
            else { throw .invalid("entity schema") }
            return (.session(row), "session\u{0}\(row.ref)")
        }
    }

    // MARK: Metadata

    private static func resourceMetadata(
        _ key: NavigationResourceKey,
        _ version: NavigationReadBase,
        _ raw: JSONValue
    ) throws(NavigationCodecError) -> NavigationGraph.Metadata {
        guard identity(version.generationId), version.revision > 0 else { throw .invalid("resource metadata") }
        func paged<M: Decodable>(_ type: M.Type, _ keys: Set<String>) throws(NavigationCodecError) -> M {
            guard exactKeys(raw, keys), let metadata = typed(raw, as: M.self) else {
                throw .invalid("resource metadata")
            }
            return metadata
        }
        func check(_ generationId: String, _ revision: UInt, _ valid: Bool) throws(NavigationCodecError) {
            guard generationId == version.generationId, revision == version.revision, valid else {
                throw .invalid("resource metadata")
            }
        }
        let offset = UInt(key.offset)
        let limit = UInt(key.effectiveLimit)
        switch key {
        case .manifest:
            guard containsKeys(raw, WireKeys.manifest), let manifest = typed(raw, as: NavigationManifest.self) else {
                throw .invalid("resource metadata")
            }
            try check(manifest.generationId, manifest.revision, manifestValid(manifest))
            return .manifest(manifest)
        case .section, .pinSection:
            let metadata = try paged(NavigationSectionMetadata.self, WireKeys.sectionMetadata)
            try check(
                metadata.generationId, metadata.revision,
                metadata.offset == offset && metadata.limit == limit && wireCount(metadata.remaining))
            return .section(metadata)
        case .pinCatalog:
            let metadata = try paged(NavigationPinSectionCatalogMetadata.self, WireKeys.pinCatalogMetadata)
            try check(
                metadata.generationId, metadata.revision,
                metadata.offset == offset && metadata.limit == limit && wireCount(metadata.remaining))
            return .pinCatalog(metadata)
        case .catalog:
            let metadata = try paged(NavigationProjectCatalogMetadata.self, WireKeys.catalogMetadata)
            try check(
                metadata.generationId, metadata.revision,
                metadata.offset == offset && metadata.limit == limit && wireCount(metadata.remaining))
            return .catalog(metadata)
        case .projectPage(let projectKey, let tier, _, _, _, _):
            let metadata = try paged(NavigationProjectPageMetadata.self, WireKeys.projectPageMetadata)
            try check(
                metadata.generationId, metadata.revision,
                metadata.key == projectKey && metadata.tier == tier.rawValue && metadata.offset == offset
                    && metadata.limit == limit && wireCount(metadata.remaining))
            return .projectPage(metadata)
        case .location:
            // A location's metadata is lenient about keys, as a manifest's.
            guard containsKeys(raw, WireKeys.locationMetadata),
                let metadata = typed(raw, as: NavigationSessionLocationMetadata.self)
            else { throw .invalid("resource metadata") }
            try check(
                metadata.generationId, metadata.revision,
                metadata.ref == key.canonicalLocationRef && identity(metadata.topLevelRef)
                    && [metadata.catalog, metadata.projectKey, metadata.tier, metadata.pinSectionId]
                        .allSatisfy { identity($0, allowEmpty: true) })
            return .location(metadata)
        }
    }

    private static func manifestValid(_ manifest: NavigationManifest) -> Bool {
        let summary = manifest.attentionSummary
        let counts = [
            summary.needsYou, summary.error, summary.working,
            manifest.sections.live.count, manifest.sections.needsYou.count, manifest.sections.pinSections.count,
            manifest.catalogs.projects.count, manifest.catalogs.archivedProjects.count, manifest.catalogs.testRuns.count,
        ]
        return manifest.sources.count <= 64
            && manifest.sources.allSatisfy { identity($0.id) && bounded($0.label, 512) && identity($0.kind) }
            && counts.allSatisfy(wireCount)
    }

    // MARK: Value records

    // Mirrors the hub's navigation*Valid rules. The generated types cannot
    // tell an absent optional string from an empty one, so a rule that
    // refuses a present-but-empty value accepts an empty one here.
    static func sessionValid(_ row: NavigationSessionSummary) -> Bool {
        identity(row.ref) && identity(row.hostId) && identity(row.sessionId) && bounded(row.title, 200)
            && identity(row.project, allowEmpty: true) && identity(row.state) && identity(row.kind)
            && bounded(row.branch, 512)
            && (row.approvalTool.isEmpty || identity(row.approvalTool))
            && bounded(row.approvalTarget, 512)
            && (row.question.map(questionValid) ?? true)
            && (row.failure.map(failureValid) ?? true)
            && bounded(row.lastMessage, 200) && bounded(row.modelName, 512)
            && [row.updatedAt, row.createdAt, row.turnEndedAt, row.seenThrough].allSatisfy(timestampValid)
            && wireCount(row.moreSubagents) && wireCount(row.omittedDescendants)
            && (row.subagents.map { [$0.running, $0.failed, $0.done].allSatisfy(wireCount) } ?? true)
            && wireCount(row.runningJobCount) && bounded(row.runningJobCommand, 512)
            && SessionActivityRules.intentWithinBound(row.runningJobIntent)
            && wireCount(row.watchCount) && wireCount(row.armedWatchCount) && row.armedWatchCount <= row.watchCount
            && (row.tasks.map(tasksValid) ?? true)
    }

    private static func questionValid(_ question: NavigationQuestion) -> Bool {
        !question.text.isEmpty && bounded(question.text, 200) && wireCount(question.count) && question.count >= 1
            && question.options.count <= 5
            && question.options.allSatisfy { !$0.isEmpty && bounded($0, 80) }
    }

    private static func failureValid(_ failure: NavigationFailure) -> Bool {
        (!failure.title.isEmpty || !failure.causeKind.isEmpty) && bounded(failure.title, 80)
            && identity(failure.causeKind, allowEmpty: true) && identity(failure.provider, allowEmpty: true)
            && wireCount(failure.status) && timestampValid(failure.resumesAt)
    }

    private static func tasksValid(_ tasks: NavigationTaskProgress) -> Bool {
        [tasks.total, tasks.done, tasks.cancelled, tasks.currentId].allSatisfy(wireCount)
            && bounded(tasks.current, 512) && tasks.done + tasks.cancelled <= tasks.total
    }

    static func projectValid(_ row: NavigationProjectSummary) -> Bool {
        identity(row.key) && bounded(row.name, 512) && wireCount(row.sessionCount) && row.workingDir.utf8.count <= 4096
            && (row.repository.isEmpty || identity(row.repository))
            && bounded(row.rollupState, 512)
            && [row.rollupLive, row.rollupAttn, row.moreCurrent, row.moreRecent, row.moreArchived, row.worktrees]
                .allSatisfy(wireCount)
            && row.sources.count <= maxProjectSources && row.sources.allSatisfy { identity($0) }
            && row.members.count <= maxProjectMembers
            && row.members.allSatisfy { member in
                identity(member.key) && identity(member.source) && member.workingDir.utf8.count <= 4096
            }
            && Set(row.members.map { "\($0.source)\u{0}\($0.key)" }).count == row.members.count
    }

    private static func pinSectionValid(_ row: NavigationPinSectionDescriptor) -> Bool {
        identity(row.id) && bounded(row.name, 512) && wireCount(row.count)
    }

    // MARK: Primitives

    /// The hub's count bound: a non-negative JavaScript safe integer. Sums
    /// of a few such counts cannot overflow.
    private static func wireCount(_ value: Int) -> Bool {
        (0...maxWireCount).contains(value)
    }

    private static func timestampValid(_ value: String?) -> Bool {
        value.map(HubTimestamp.isValid) ?? true
    }

    /// At most `max` Unicode code points.
    private static func bounded(_ value: String, _ max: Int) -> Bool {
        value.unicodeScalars.count <= max
    }

    /// A non-empty string of at most `max` UTF-16 units, as the codec's
    /// safeString measures.
    private static func safeString(_ value: String, max: Int) -> Bool {
        !value.isEmpty && value.utf16.count <= max
    }

    /// The hub's identity bound: at most 1024 UTF-8 bytes, and not empty
    /// unless allowed.
    private static func identity(_ value: String, allowEmpty: Bool = false) -> Bool {
        (allowEmpty || !value.isEmpty) && value.utf8.count <= 1024
    }

    private static func exactKeys(_ value: JSONValue, _ keys: Set<String>) -> Bool {
        guard case .object(let members) = value else { return false }
        return Set(members.keys) == keys
    }

    private static func containsKeys(_ value: JSONValue, _ keys: Set<String>) -> Bool {
        guard case .object(let members) = value else { return false }
        return keys.isSubset(of: members.keys)
    }

    /// Decodes a JSON value as a generated type, or nil when a member has the
    /// wrong type.
    private static func typed<T: Decodable>(_ value: JSONValue, as type: T.Type) -> T? {
        guard let data = try? JSONEncoder().encode(value) else { return nil }
        return try? JSONDecoder().decode(T.self, from: data)
    }
}

/// The member names of the navigation records the codec checks exactly,
/// read from the generated types' own encodings so no wire name is spelled
/// here: each sample sets every member, so every member is written, and a
/// member's name is found by the distinct value a sample gives it.
private enum WireKeys {
    private static let probeEntities = [NavigationEntityRecord(key: "probe-entity")]
    private static let probeContainers = [NavigationOrderContainer(key: "probe-container")]
    private static let probeOwner = NavigationContainerOwner(kind: "probe-owner")
    private static let snapshotSample = NavigationSnapshot(
        metadata: .string("probe-metadata"), entities: probeEntities, containers: probeContainers)
    private static let containerSample = NavigationOrderContainer(key: "k", owner: probeOwner, children: ["k"])

    static let snapshot = keys(snapshotSample)
    static let entity = keys(NavigationEntityRecord(key: "k", kind: "k", value: .object([:])))
    static let container = keys(containerSample)
    static let rootOwner = keys(NavigationContainerOwner(kind: "k", slot: "s"))
    static let entityOwner = keys(NavigationContainerOwner(kind: "k", slot: "s", entityKey: "e"))
    static let manifest = keys(NavigationManifest(sources: [Source()]))
    static let sectionMetadata = keys(NavigationSectionMetadata(truncated: true))
    static let pinCatalogMetadata = keys(NavigationPinSectionCatalogMetadata())
    static let catalogMetadata = keys(NavigationProjectCatalogMetadata())
    static let projectPageMetadata = keys(NavigationProjectPageMetadata(key: "k", tier: "t", truncated: true))
    /// A location's required metadata: its optional members are omitted
    /// when empty, so an empty sample writes exactly the required ones.
    static let locationMetadata = keys(NavigationSessionLocationMetadata())

    static let metadataMember = name(in: snapshotSample, of: JSONValue.string("probe-metadata"))
    static let entitiesMember = name(in: snapshotSample, of: probeEntities)
    static let containersMember = name(in: snapshotSample, of: probeContainers)
    static let ownerMember = name(in: containerSample, of: probeOwner)

    private static func object<T: Encodable>(_ sample: T) -> [String: JSONValue] {
        guard let data = try? JSONEncoder().encode(sample),
            case .object(let members)? = try? JSONDecoder().decode(JSONValue.self, from: data)
        else { return [:] }
        return members
    }

    private static func value<T: Encodable>(_ sample: T) -> JSONValue? {
        guard let data = try? JSONEncoder().encode(sample) else { return nil }
        return try? JSONDecoder().decode(JSONValue.self, from: data)
    }

    private static func keys<T: Encodable>(_ sample: T) -> Set<String> {
        Set(object(sample).keys)
    }

    private static func name<T: Encodable, V: Encodable>(in sample: T, of member: V) -> String {
        let wanted = value(member)
        return object(sample).first { $0.value == wanted }?.key ?? ""
    }
}
