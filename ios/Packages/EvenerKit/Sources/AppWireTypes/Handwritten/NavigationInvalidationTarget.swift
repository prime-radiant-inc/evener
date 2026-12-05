/// One loaded navigation resource a client must revalidate.
///
/// Written by hand because Go's `NavigationInvalidationTarget.MarshalJSON`
/// writes a different shape per kind: the wildcard
/// (`all_loaded_projects`) is only its kind, and every other kind writes its
/// selector and its revision, including revision zero. The conformance
/// corpus holds Go's encoding of every kind, and the round-trip test proves
/// this type writes the same.
public struct NavigationInvalidationTarget: Codable, Hashable, Sendable {
    public var kind: NavigationTargetKind
    public var section: String
    public var sectionId: String
    public var catalog: String
    public var projectKey: String
    public var revision: UInt

    public init(
        kind: NavigationTargetKind = NavigationTargetKind(rawValue: ""),
        section: String = "",
        sectionId: String = "",
        catalog: String = "",
        projectKey: String = "",
        revision: UInt = 0
    ) {
        self.kind = kind
        self.section = section
        self.sectionId = sectionId
        self.catalog = catalog
        self.projectKey = projectKey
        self.revision = revision
    }

    private enum CodingKeys: String, CodingKey {
        case kind
        case section
        case sectionId
        case catalog
        case projectKey
        case revision
    }

    public init(from decoder: any Decoder) throws {
        if try decoder.singleValueContainer().decodeNil() {
            self = NavigationInvalidationTarget()
            return
        }
        let container: KeyedDecodingContainer<CodingKeys> = try decoder.container(keyedBy: CodingKeys.self)
        self.kind = try container.decodeIfPresent(NavigationTargetKind.self, forKey: .kind) ?? NavigationTargetKind(rawValue: "")
        self.section = try container.decodeIfPresent(String.self, forKey: .section) ?? ""
        self.sectionId = try container.decodeIfPresent(String.self, forKey: .sectionId) ?? ""
        self.catalog = try container.decodeIfPresent(String.self, forKey: .catalog) ?? ""
        self.projectKey = try container.decodeIfPresent(String.self, forKey: .projectKey) ?? ""
        self.revision = try container.decodeIfPresent(UInt.self, forKey: .revision) ?? 0
    }

    public func encode(to encoder: any Encoder) throws {
        var container: KeyedEncodingContainer<CodingKeys> = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(self.kind, forKey: .kind)
        if self.kind == .allLoadedProjects {
            return
        }
        if !self.section.isEmpty {
            try container.encode(self.section, forKey: .section)
        }
        if !self.sectionId.isEmpty {
            try container.encode(self.sectionId, forKey: .sectionId)
        }
        if !self.catalog.isEmpty {
            try container.encode(self.catalog, forKey: .catalog)
        }
        if !self.projectKey.isEmpty {
            try container.encode(self.projectKey, forKey: .projectKey)
        }
        try container.encode(self.revision, forKey: .revision)
    }
}
