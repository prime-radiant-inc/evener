import AppWireTypes

/// Which loaded navigation resources a hub invalidation target names, and
/// what it obliges them to reach. Port of
/// `appwire-client/typescript/state/navigation/invalidation.ts`.
enum NavigationInvalidation {
    /// True when `target` names `key`: same kind and scope whatever page is
    /// loaded, a project target also naming that project's pages, and the
    /// `all_loaded_projects` wildcard naming every project resource. A target
    /// outside the vocabulary names nothing.
    static func matches(_ key: NavigationResourceKey, _ target: NavigationInvalidationTarget) -> Bool {
        switch target.kind {
        case .allLoadedProjects:
            if case .projectPage = key { return true }
            return false
        case .manifest:
            return key == .manifest
        case .pinCatalog:
            if case .pinCatalog = key { return true }
            return false
        case .section:
            if case .section(let section, _, _) = key { return section.rawValue == target.section }
            return false
        case .catalog:
            if case .catalog(let catalog, _, _) = key { return catalog.rawValue == target.catalog }
            return false
        case .pinSection:
            if case .pinSection(let id, _, _) = key { return !target.sectionId.isEmpty && id == target.sectionId }
            return false
        case .project:
            if case .projectPage(let projectKey, _, _, _, _, _) = key {
                return !target.projectKey.isEmpty && projectKey == target.projectKey
            }
            return false
        default:
            return false
        }
    }

    /// The targets among `targets` that name `key`, in their original order.
    static func matchingTargets(_ key: NavigationResourceKey, _ targets: [NavigationInvalidationTarget])
        -> [NavigationInvalidationTarget]
    {
        targets.filter { matches(key, $0) }
    }

    /// The revision `key` must reach to reflect `targets`: the highest
    /// revision a matching target announces, or zero.
    static func requiredRevision(_ key: NavigationResourceKey, _ targets: [NavigationInvalidationTarget]) -> UInt {
        matchingTargets(key, targets).filter(announcesRevision).map(\.revision).max() ?? 0
    }

    /// Whether a target says which revision it announces. Go writes a
    /// revision for every kind but the wildcard, zero included, and the
    /// generated type cannot tell an absent revision from zero, so the
    /// wildcard is the one target without one.
    static func announcesRevision(_ target: NavigationInvalidationTarget) -> Bool {
        target.kind != .allLoadedProjects
    }

    /// True when `sequence` skips past the last one accepted: an invalidation
    /// was missed. A repeat or a reordering is not a gap.
    static func isSequenceGap(last: UInt, _ sequence: UInt) -> Bool {
        sequence > last + 1
    }
}
