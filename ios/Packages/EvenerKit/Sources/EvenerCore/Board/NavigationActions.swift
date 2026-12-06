import AppWireTypes
import Foundation

/// How an archive or unarchive went.
public enum BoardArchiveOutcome: Hashable, Sendable {
    /// The hub took it and its navigation shows it.
    case confirmed
    /// It went to the hub and its outcome is unknown. The Board checks the
    /// hub's navigation for it, and until that settles the row stays dimmed
    /// and no other change goes out.
    case unconfirmed
    /// Nothing was sent: the row cannot be archived from here, the Board is
    /// not on screen and connected, or an earlier change is still being
    /// checked.
    case notTaken
}

/// Sends organization changes through the journal and confirms each
/// against the hub's navigation. Port of `NavigationActions` in
/// `mobile-native/src/navigationActions.ts` with the Board's check from
/// `mobile-native/src/board/useBoardOrganization.ts`, for archive and
/// unarchive.
///
/// A change goes out only while the journal is free: nothing pending,
/// nothing unresolved, and the journal readable. Anything short of the hub
/// confirming it leaves the change unresolved, and `reconcile()` settles it
/// by reading where the hub has the session.
@MainActor
final class NavigationActions {
    struct State: Equatable {
        var pending = false
        var uncertain = false
        var storageUnavailable = false
        var recovery: NavigationActionCheckpoint?
    }

    private struct Refused: Error {}

    private(set) var state = State()
    private let journal: NavigationActionJournal
    private let request: @MainActor (ArchiveParams) async throws -> ArchiveResponse
    /// Reads where the hub has the change's session: true when it shows the
    /// change, false when it shows otherwise. `confirmReceipt` holds the
    /// read to the receipt's hub generation.
    private let check: @MainActor (NavigationActionCheckpoint, _ confirmReceipt: Bool) async throws -> Bool
    private let onChange: @MainActor () -> Void

    init(
        journal: NavigationActionJournal,
        request: @escaping @MainActor (ArchiveParams) async throws -> ArchiveResponse,
        check: @escaping @MainActor (NavigationActionCheckpoint, _ confirmReceipt: Bool) async throws -> Bool,
        onChange: @escaping @MainActor () -> Void
    ) {
        self.journal = journal
        self.request = request
        self.check = check
        self.onChange = onChange
        // Read without telling the owner, which is still creating this.
        do {
            state.recovery = try journal.load()
            state.uncertain = state.recovery != nil
        } catch {
            state.storageUnavailable = true
            state.uncertain = true
        }
    }

    /// The journal can take a change now.
    var free: Bool { !state.pending && !state.uncertain && !state.storageUnavailable }

    /// The session id an unresolved archive change is about.
    var archivingSessionID: String? {
        guard state.pending || state.uncertain, let operation = state.recovery?.operation,
            operation.kind == .session
        else { return nil }
        return operation.id
    }

    private func publish(_ change: (inout State) -> Void) {
        var next = state
        change(&next)
        guard next != state else { return }
        state = next
        onChange()
    }

    /// Reads the journal again: another store of this hub may have written
    /// it since.
    @discardableResult
    private func restore() -> Bool {
        do {
            let recovery = try journal.load()
            publish {
                $0.recovery = recovery
                $0.storageUnavailable = false
                $0.uncertain = recovery != nil
            }
            return true
        } catch {
            publish {
                $0.storageUnavailable = true
                $0.uncertain = true
            }
            return false
        }
    }

    /// Sends `params` while `current()` holds. Returns whether the journal
    /// took the change; `state` then says how it went.
    func archive(_ params: ArchiveParams, current: @escaping @MainActor () -> Bool) async -> Bool {
        guard current(), free else { return false }
        guard restore(), !state.uncertain else { return false }
        var checkpoint: NavigationActionCheckpoint
        do {
            checkpoint = try journal.begin(params)
        } catch {
            restore()
            publish {
                $0.pending = false
                $0.storageUnavailable = true
            }
            return false
        }
        publish {
            $0.pending = true
            $0.uncertain = false
            $0.recovery = checkpoint
        }
        var savingRecovery = false
        do {
            let response = try await request(params)
            guard response.ok else { throw Refused() }
            // A known result is kept even when the Board has moved on; the
            // exact match keeps a late answer off another change.
            savingRecovery = true
            checkpoint = try journal.acknowledge(checkpoint, receipt: response.navigation)
            savingRecovery = false
            publish { $0.recovery = checkpoint }
            guard current() else { throw Refused() }
            guard try await check(checkpoint, true) else { throw Refused() }
            guard current() else { throw Refused() }
            savingRecovery = true
            guard try journal.finish(checkpoint) else { throw Refused() }
            savingRecovery = false
            publish {
                $0.pending = false
                $0.uncertain = false
                $0.storageUnavailable = false
                $0.recovery = nil
            }
        } catch {
            publish {
                $0.pending = false
                $0.uncertain = true
                $0.storageUnavailable = savingRecovery
            }
        }
        return true
    }

    /// Settles whatever the journal holds while `current()` holds: a read
    /// that succeeds settles it, and the Board then shows wherever the hub
    /// has the row.
    func reconcile(current: @escaping @MainActor () -> Bool) async {
        guard current(), !state.pending else { return }
        guard restore() else { return }
        let checkpoint = state.recovery
        publish { $0.pending = true }
        do {
            if let checkpoint { _ = try await check(checkpoint, false) }
            guard current() else { throw Refused() }
            if let checkpoint {
                guard try journal.finish(checkpoint) else { throw Refused() }
            } else if try journal.load() != nil {
                throw Refused()
            }
            publish {
                $0.pending = false
                $0.uncertain = false
                $0.storageUnavailable = false
                $0.recovery = nil
            }
        } catch {
            // The change the failure is about: the one held, or one that
            // appeared in the journal while the read was out.
            let recovery = state.recovery ?? (try? journal.load()) ?? nil
            publish {
                $0.pending = false
                $0.uncertain = true
                $0.recovery = recovery
            }
        }
    }
}

/// Reads the hub's navigation to confirm an organization change. Port of
/// `navigationReadback` in `mobile-native/src/navigationReadback.ts`.
///
/// Every read must come from one hub generation. When the change's receipt
/// belongs to that generation, each resource it names is read first and
/// must have reached the revision the receipt announced, so what is read
/// next includes the change.
@MainActor
struct NavigationReadback {
    struct Failed: Error {}

    private let read: NavigationRead
    private let receipt: NavigationMutation?
    private let current: @MainActor () -> Bool
    private(set) var generationId = ""

    private init(read: @escaping NavigationRead, receipt: NavigationMutation?, current: @escaping @MainActor () -> Bool) {
        self.read = read
        self.receipt = receipt
        self.current = current
    }

    static func begin(
        read: @escaping NavigationRead,
        receipt: NavigationMutation?,
        current: @escaping @MainActor () -> Bool,
        confirmReceipt: Bool
    ) async throws -> NavigationReadback {
        var readback = NavigationReadback(read: read, receipt: receipt, current: current)
        let manifest = try await readback.decoded(.manifest)
        guard case .snapshot = manifest else { throw Failed() }
        readback.generationId = manifest.version.generationId
        if confirmReceipt, let receipt, receipt.generationId != readback.generationId { throw Failed() }
        if let receipt, receipt.generationId == readback.generationId {
            for target in receipt.targets { try await readback.reach(target) }
        }
        return readback
    }

    /// Where the hub has the session `ref`; nil when it no longer has it.
    func location(_ ref: String) async throws -> NavigationSessionLocation? {
        guard case .snapshot(_, let graph) = try await decoded(.location(ref: ref)) else { return nil }
        return NavigationCodec.location(graph)
    }

    /// Reads the manifest once more, so the reads between were not cut
    /// short by a hub restart.
    func finish() async throws {
        guard case .snapshot = try await decoded(.manifest) else { throw Failed() }
    }

    private func decoded(_ key: NavigationResourceKey) async throws -> DecodedNavigationRead {
        let response = try await fenced(key.readParams())
        let decoded = try NavigationCodec.decode(key, response)
        try hold(decoded.version, floor: receipt.map { NavigationInvalidation.requiredRevision(key, $0.targets) } ?? 0)
        return decoded
    }

    /// Reads the resource `target` names and holds it to the receipt's
    /// revision for it. The wildcard names no one resource and is skipped.
    private func reach(_ target: NavigationInvalidationTarget) async throws {
        var params = NavigationReadParams(
            representationVersion: UInt(HubSession.navigationRepresentationVersion), resource: target.kind.rawValue)
        switch target.kind {
        case .allLoadedProjects:
            return
        case .manifest, .pinCatalog:
            break
        case .section:
            params.section = target.section
        case .pinSection:
            params.sectionId = target.sectionId
        case .catalog:
            params.catalog = target.catalog
        case .project:
            params.projectKey = target.projectKey
        default:
            throw Failed()
        }
        let response = try await fenced(params)
        // Only the answer's version matters here: what the change did is
        // read from the session's location afterwards.
        guard response.status == "gone" || (response.status == "ok" && response.representation == .snapshot) else {
            throw Failed()
        }
        let floor = (receipt?.targets ?? [])
            .filter { Self.sameResource($0, target) && NavigationInvalidation.announcesRevision($0) }
            .map(\.revision).max() ?? 0
        try hold(NavigationReadBase(generationId: response.generationId, revision: response.revision), floor: floor)
    }

    private func fenced(_ params: NavigationReadParams) async throws -> NavigationReadResponse {
        guard current() else { throw Failed() }
        let response = try await read(params)
        guard current() else { throw Failed() }
        return response
    }

    /// Refuses an answer from another hub generation than the first read's,
    /// or one older than the receipt says the hub has reached.
    private func hold(_ version: NavigationReadBase, floor: UInt) throws {
        if !generationId.isEmpty, version.generationId != generationId { throw Failed() }
        if receipt?.generationId == version.generationId, version.revision < floor { throw Failed() }
    }

    private static func sameResource(_ a: NavigationInvalidationTarget, _ b: NavigationInvalidationTarget) -> Bool {
        a.kind == b.kind && a.section == b.section && a.sectionId == b.sectionId && a.catalog == b.catalog
            && a.projectKey == b.projectKey
    }
}

/// Which session a Board row's archive change names, and how the hub's
/// navigation is read to confirm it. Ports of `archiveTarget` in
/// `mobile-native/src/board/rowActions.ts` and the session half of
/// `readOrganizationNavigation` in `mobile-native/src/organizationNavigation.ts`.
enum BoardArchive {
    /// The tier a location names for an archived session. AppWireTypes has
    /// no constant for location tiers; the hub spells this one in
    /// `NavigationSessionLocation.tier`.
    static let archivedTier = "archived"

    /// The id an archive of `row` sends, or nil for a row whose change the
    /// journal could not confirm: a subagent, fork or cluster, or a row of
    /// this hub whose ref does not name its own session. This hub's session
    /// goes by its bare id, another host's by its ref.
    static func target(_ row: NavigationSessionSummary) -> String? {
        guard row.kind == NavigationCodec.sessionKind else { return nil }
        if row.hostId != LaunchHost.local { return row.ref }
        return localSessionID(row.ref) == row.sessionId ? row.sessionId : nil
    }

    /// The session id of a ref of this hub's own session.
    static func localSessionID(_ ref: String) -> String? {
        let prefix = "\(LaunchHost.local):"
        guard ref.hasPrefix(prefix) else { return nil }
        let id = ref.dropFirst(prefix.count)
        guard id.count == 22, id.allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber) }) else { return nil }
        return String(id)
    }

    /// The ref a session archive's location is read under, or nil for an id
    /// that names no session (a ref's two parts follow `appwire/refs.go`).
    static func locationRef(_ id: String) -> String? {
        let local = "\(LaunchHost.local):\(id)"
        if localSessionID(local) != nil { return local }
        let parts = id.split(separator: ":", omittingEmptySubsequences: false)
        let refCharacter = { (c: Character) in c.isASCII && (c.isLetter || c.isNumber || "._~-".contains(c)) }
        guard parts.count == 2, parts[0] != Substring(LaunchHost.local), parts.allSatisfy({ !$0.isEmpty && $0.allSatisfy(refCharacter) })
        else { return nil }
        return id
    }

    /// Reads where the hub has the session `checkpoint` archives: true when
    /// it shows the change and the hub acknowledged it, false when it shows
    /// otherwise. Throws when it cannot say.
    @MainActor
    static func check(
        _ checkpoint: NavigationActionCheckpoint,
        read: @escaping NavigationRead,
        current: @escaping @MainActor () -> Bool,
        confirmReceipt: Bool
    ) async throws -> Bool {
        let operation = checkpoint.operation
        guard operation.kind == .session, let ref = locationRef(operation.id) else {
            throw NavigationReadback.Failed()
        }
        let readback = try await NavigationReadback.begin(
            read: read, receipt: checkpoint.receipt, current: current, confirmReceipt: confirmReceipt)
        let local = ref.hasPrefix("\(LaunchHost.local):")
        guard let location = try await readback.location(ref), location.ref == ref, let session = location.session,
            session.ref == ref,
            local ? session.sessionId == operation.id && session.hostId == LaunchHost.local : session.hostId != LaunchHost.local,
            location.topLevel,
            [NavigationProjectTier.current.rawValue, NavigationProjectTier.recent.rawValue, archivedTier]
                .contains(location.tier)
        else { throw NavigationReadback.Failed() }
        try await readback.finish()
        // Archive placement can also come from age or project rules, so the
        // tier alone cannot prove a decision whose reply was lost persisted.
        return (location.tier == archivedTier) == operation.archived && checkpoint.receipt != nil
    }
}
