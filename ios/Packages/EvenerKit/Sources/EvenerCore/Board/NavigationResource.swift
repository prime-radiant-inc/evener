import AppWireTypes
import Foundation

/// One navigation resource the Board reads, as `evener/navigation/read` names
/// it: the key the codec validates a response against and invalidation
/// targets match. A paged kind carries its page; offsets never matter to
/// matching, but they are part of the view scope every entity and container
/// key in the response is built from.
///
/// The resource, section, catalog, and tier vocabulary is the one
/// `appwire-client/typescript/state/navigation/types.ts` uses. The wire
/// carries these as plain strings (`NavigationReadParams.resource` and its
/// siblings), so AppWireTypes has no enum for them; this is the one place
/// they are spelled.
public enum NavigationResourceKey: Hashable, Sendable {
    case manifest
    case section(NavigationSection, offset: Int, limit: Int)
    case pinCatalog(offset: Int, limit: Int)
    case pinSection(id: String, offset: Int, limit: Int)
    case catalog(NavigationCatalog, offset: Int, limit: Int)
    case projectPage(projectKey: String, tier: NavigationProjectTier, offset: Int, limit: Int, catalog: NavigationCatalog? = nil, order: ProjectSessionOrder = .created)
    /// Where one session sits: its tier, project, and pinned section, with
    /// its row. The Board reads it to confirm an archive change.
    case location(ref: String)

    /// The hub's page maximum for a section, pin section, or project page
    /// (`maxNavigationSectionRows`).
    public static let sectionLimit = 50
    /// The hub's page maximum for a catalog or the pin catalog
    /// (`maxNavigationCatalogRows`).
    public static let catalogLimit = 100

    /// The same resource at another page.
    func at(offset: Int) -> NavigationResourceKey {
        switch self {
        case .manifest: .manifest
        case .section(let section, _, let limit): .section(section, offset: offset, limit: limit)
        case .pinCatalog(_, let limit): .pinCatalog(offset: offset, limit: limit)
        case .pinSection(let id, _, let limit): .pinSection(id: id, offset: offset, limit: limit)
        case .catalog(let catalog, _, let limit): .catalog(catalog, offset: offset, limit: limit)
        case .projectPage(let key, let tier, _, let limit, let catalog, let order):
            .projectPage(projectKey: key, tier: tier, offset: offset, limit: limit, catalog: catalog, order: order)
        case .location: self
        }
    }

    var offset: Int {
        switch self {
        case .manifest, .location: 0
        case .section(_, let offset, _), .pinCatalog(let offset, _), .pinSection(_, let offset, _),
            .catalog(_, let offset, _), .projectPage(_, _, let offset, _, _, _):
            offset
        }
    }

    /// The page size the hub serves for this key: an explicit limit, or the
    /// family's maximum for zero or anything larger. Zero for the manifest
    /// and a location, which are not paged.
    var effectiveLimit: Int {
        switch self {
        case .manifest, .location: 0
        case .section(_, _, let limit), .pinSection(_, _, let limit), .projectPage(_, _, _, let limit, _, _):
            Self.canonical(limit, maximum: Self.sectionLimit)
        case .pinCatalog(_, let limit), .catalog(_, _, let limit):
            Self.canonical(limit, maximum: Self.catalogLimit)
        }
    }

    private static func canonical(_ limit: Int, maximum: Int) -> Int {
        limit == 0 || limit > maximum ? maximum : limit
    }

    /// The parameters that read this resource. The limit is always explicit,
    /// since the view scope, and so every key in the answer, depends on it.
    @MainActor
    func readParams() -> NavigationReadParams {
        var params = NavigationReadParams(representationVersion: UInt(HubSession.navigationRepresentationVersion))
        switch self {
        case .manifest:
            params.resource = "manifest"
            return params
        case .section(let section, _, _):
            params.resource = "section"
            params.section = section.rawValue
        case .pinCatalog:
            params.resource = "pin_catalog"
        case .pinSection(let id, _, _):
            params.resource = "pin_section"
            params.sectionId = id
        case .catalog(let catalog, _, _):
            params.resource = "catalog"
            params.catalog = catalog.rawValue
        case .projectPage(let key, let tier, _, _, let catalog, let order):
            params.resource = "project_page"
            params.sortKey = order.wireValue
            params.projectKey = key
            params.tier = tier.rawValue
            params.catalog = catalog?.rawValue ?? ""
        case .location(let ref):
            params.resource = "location"
            params.ref = ref
            return params
        }
        params.offset = UInt(offset)
        params.limit = UInt(rawLimit)
        return params
    }

    private var rawLimit: Int {
        switch self {
        case .manifest, .location: 0
        case .section(_, _, let limit), .pinCatalog(_, let limit), .pinSection(_, _, let limit),
            .catalog(_, _, let limit), .projectPage(_, _, _, let limit, _, _):
            limit
        }
    }

    /// The prefix of every entity and container key in this resource's
    /// answer, as the hub's `navigationViewScope` builds it.
    public var viewScope: String {
        var kind = ""
        var locationRef = ""
        var sectionID = ""
        var projectKey = ""
        var tier = ""
        var catalogScope = ""
        switch self {
        case .manifest: kind = "manifest"
        case .section(let section, _, _): kind = section.rawValue
        case .pinCatalog: kind = "pin_catalog"
        case .pinSection(let id, _, _):
            kind = "pin_section"
            sectionID = id
        case .catalog(let catalog, _, _): kind = catalog.rawValue
        case .projectPage(let key, let page, _, _, let catalog, let order):
            kind = "project_page"
            projectKey = key
            tier = page.rawValue
            if let catalog { catalogScope = "/catalog/\(catalog.rawValue)" }
            if order == .lastActivity { catalogScope += "/sort/\(order.wireValue)" }
        case .location:
            kind = "location"
            locationRef = canonicalLocationRef
        }
        let encoded = [locationRef, sectionID, projectKey, tier].map(Self.rawBase64URL)
        return "nav3/\(kind)/\(encoded.joined(separator: "/"))/\(offset)/\(effectiveLimit)\(catalogScope)"
    }

    /// The key of the container that holds this resource's top-level rows.
    public func rootContainerKey(slot: String) -> String {
        "\(viewScope)/root/\(slot)"
    }

    /// The slot of this resource's root container.
    var rootSlot: String {
        switch self {
        case .manifest: "manifest"
        case .section, .pinSection, .projectPage: "sessions"
        case .pinCatalog: "pin_sections"
        case .catalog: "projects"
        case .location: "session"
        }
    }

    /// A location's ref as the hub keys it: a bare session id is this hub's
    /// own (`canonicalResourceKey` in the TypeScript types). Empty for any
    /// other resource.
    var canonicalLocationRef: String {
        guard case .location(let ref) = self else { return "" }
        return ref.contains(":") ? ref : "\(LaunchHost.local):\(ref)"
    }

    /// The key of the container an entity owns in `slot`.
    public static func ownedContainerKey(entityKey: String, slot: String) -> String {
        "\(entityKey)/\(slot)"
    }

    private static func rawBase64URL(_ text: String) -> String {
        Data(text.utf8).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }
}

/// Live and Needs you, the two sections the hub ranks.
public enum NavigationSection: String, Hashable, Sendable {
    case live
    case needsYou = "needs_you"
}

public enum ProjectSessionOrder: String, Codable, Sendable {
    case created, lastActivity

    var wireValue: String { self == .lastActivity ? rawValue : "" }
}

/// The hub's project catalogs.
public enum NavigationCatalog: String, Hashable, Sendable {
    case projects
    case archivedProjects = "archived_projects"
    case testRuns = "test_runs"
}

/// A project's session tiers that navigation serves: the last day, and
/// before it. Archived sessions come from `evener/archived/list` instead.
public enum NavigationProjectTier: String, Hashable, Sendable, CaseIterable {
    case current
    case recent
}
