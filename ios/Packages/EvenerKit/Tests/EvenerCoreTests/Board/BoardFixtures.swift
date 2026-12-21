import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Navigation responses built the way the hub normalizes them, port of
/// `wireSnapshot` in `appwire-client/typescript/testing/navigation.ts`. Every
/// record is a generated type encoded to JSON, so no wire name is spelled
/// here.
enum NavFixture {
    static let generation = "hub-generation"

    /// A session row with the fields the codec requires.
    static func session(
        _ ref: String,
        state: String = "idle",
        _ edit: (inout NavigationSessionSummary) -> Void = { _ in }
    ) -> NavigationSessionSummary {
        var row = NavigationSessionSummary(
            ref: ref, hostId: "local", sessionId: ref, title: ref, project: "", state: state, kind: "session")
        edit(&row)
        return row
    }

    static func project(_ key: String) -> NavigationProjectSummary {
        NavigationProjectSummary(key: key, name: key)
    }

    static func pinSection(_ id: String, count: Int = 0) -> NavigationPinSectionDescriptor {
        NavigationPinSectionDescriptor(id: id, name: id, count: count)
    }

    static func entityKey(_ key: NavigationResourceKey, _ index: Int) -> String {
        let digits = String(index)
        return "\(key.viewScope)/entity/\(String(repeating: "0", count: 64 - digits.count))\(digits)"
    }

    /// A snapshot of `rows` for `key`, as `NavigationReadResponse`.
    static func response(
        _ key: NavigationResourceKey,
        sessions: [NavigationSessionSummary] = [],
        projects: [NavigationProjectSummary] = [],
        pinSections: [NavigationPinSectionDescriptor] = [],
        remaining: Int = 0,
        revision: UInt = 1,
        generation: String = generation
    ) -> NavigationReadResponse {
        NavigationReadResponse(
            status: "ok",
            representation: .snapshot,
            generationId: generation,
            revision: revision,
            etag: "etag-\(key.offset)-\(revision)",
            data: snapshot(
                key, sessions: sessions, projects: projects, pinSections: pinSections, remaining: remaining,
                revision: revision, generation: generation)
        )
    }

    static func snapshot(
        _ key: NavigationResourceKey,
        sessions: [NavigationSessionSummary] = [],
        projects: [NavigationProjectSummary] = [],
        pinSections: [NavigationPinSectionDescriptor] = [],
        remaining: Int = 0,
        revision: UInt = 1,
        generation: String = generation
    ) -> JSONValue {
        json(
            typedSnapshot(
                key, sessions: sessions, projects: projects, pinSections: pinSections, remaining: remaining,
                revision: revision, generation: generation))
    }

    /// A snapshot response carrying `data` as it stands.
    static func response(data: JSONValue, revision: UInt = 1, generation: String = generation) -> NavigationReadResponse {
        NavigationReadResponse(
            status: "ok", representation: .snapshot, generationId: generation, revision: revision, etag: "etag",
            data: data)
    }

    static func typedSnapshot(
        _ key: NavigationResourceKey,
        sessions: [NavigationSessionSummary] = [],
        projects: [NavigationProjectSummary] = [],
        pinSections: [NavigationPinSectionDescriptor] = [],
        remaining: Int = 0,
        revision: UInt = 1,
        generation: String = generation
    ) -> NavigationSnapshot {
        var entities: [NavigationEntityRecord] = []
        var containers: [NavigationOrderContainer] = []
        var root: [String] = []
        for row in sessions {
            let entity = entityKey(key, entities.count + 1)
            entities.append(NavigationEntityRecord(key: entity, kind: NavigationCodec.sessionKind, value: json(row)))
            containers.append(
                NavigationOrderContainer(
                    key: NavigationResourceKey.ownedContainerKey(entityKey: entity, slot: NavigationCodec.childrenSlot),
                    owner: NavigationContainerOwner(
                        kind: NavigationCodec.ownerEntity, slot: NavigationCodec.childrenSlot, entityKey: entity),
                    children: []))
            root.append(entity)
        }
        for row in projects {
            let entity = entityKey(key, entities.count + 1)
            entities.append(NavigationEntityRecord(key: entity, kind: NavigationCodec.projectKind, value: json(row)))
            root.append(entity)
        }
        for row in pinSections {
            let entity = entityKey(key, entities.count + 1)
            entities.append(NavigationEntityRecord(key: entity, kind: NavigationCodec.pinSectionKind, value: json(row)))
            root.append(entity)
        }
        containers.insert(
            NavigationOrderContainer(
                key: key.rootContainerKey(slot: key.rootSlot),
                owner: NavigationContainerOwner(kind: NavigationCodec.ownerResourceRoot, slot: key.rootSlot),
                children: root),
            at: 0)
        return NavigationSnapshot(
            metadata: metadata(key, remaining: remaining, revision: revision, generation: generation),
            entities: entities, containers: containers)
    }

    static func metadata(_ key: NavigationResourceKey, remaining: Int, revision: UInt, generation: String) -> JSONValue {
        let offset = UInt(key.offset)
        let limit = UInt(key.effectiveLimit)
        switch key {
        case .manifest:
            return json(NavigationManifest(generationId: generation, revision: revision))
        case .section, .pinSection:
            return json(
                NavigationSectionMetadata(
                    generationId: generation, revision: revision, offset: offset, limit: limit, remaining: remaining))
        case .pinCatalog:
            return json(
                NavigationPinSectionCatalogMetadata(
                    generationId: generation, revision: revision, offset: offset, limit: limit, remaining: remaining))
        case .catalog:
            return json(
                NavigationProjectCatalogMetadata(
                    generationId: generation, revision: revision, offset: offset, limit: limit, remaining: remaining))
        case .projectPage(let projectKey, let tier, _, _, _, _):
            return json(
                NavigationProjectPageMetadata(
                    generationId: generation, revision: revision, key: projectKey, tier: tier.rawValue, offset: offset,
                    limit: limit, remaining: remaining))
        case .location:
            return json(
                NavigationSessionLocationMetadata(
                    generationId: generation, revision: revision, ref: key.canonicalLocationRef,
                    topLevelRef: key.canonicalLocationRef, topLevel: true, tier: NavigationProjectTier.current.rawValue))
        }
    }

    /// The location of `session` in `tier`, as the hub answers a location
    /// read of its ref.
    static func locationResponse(
        _ session: NavigationSessionSummary,
        tier: String,
        topLevel: Bool = true,
        revision: UInt = 1,
        generation: String = generation
    ) -> NavigationReadResponse {
        let key = NavigationResourceKey.location(ref: session.ref)
        var snapshot = typedSnapshot(key, sessions: [session], revision: revision, generation: generation)
        snapshot.metadata = json(
            NavigationSessionLocationMetadata(
                generationId: generation, revision: revision, ref: session.ref, topLevelRef: session.ref,
                topLevel: topLevel, tier: tier))
        return NavigationReadResponse(
            status: "ok", representation: .snapshot, generationId: generation, revision: revision,
            etag: "location-\(revision)", data: json(snapshot))
    }

    static func manifestResponse(
        revision: UInt = 1, generation: String = generation, live: Int = 0, sources: [Source] = [], testRuns: Int = 0
    ) -> NavigationReadResponse
    {
        var manifest = NavigationManifest(generationId: generation, revision: revision)
        manifest.sources = sources
        manifest.sections.live.count = live
        manifest.catalogs.testRuns.count = testRuns
        let slot = NavigationResourceKey.manifest.rootSlot
        let root = NavigationOrderContainer(
            key: NavigationResourceKey.manifest.rootContainerKey(slot: slot),
            owner: NavigationContainerOwner(kind: NavigationCodec.ownerResourceRoot, slot: slot))
        return NavigationReadResponse(
            status: "ok", representation: .snapshot, generationId: generation, revision: revision,
            etag: "manifest-\(revision)",
            data: json(NavigationSnapshot(metadata: json(manifest), entities: [], containers: [root])))
    }

    static func gone(revision: UInt = 1, generation: String = generation) -> NavigationReadResponse {
        NavigationReadResponse(status: "gone", generationId: generation, revision: revision, etag: "gone")
    }

    static func json<T: Encodable>(_ value: T) -> JSONValue {
        try! JSONDecoder().decode(JSONValue.self, from: JSONEncoder().encode(value))
    }

    static func invalidated(
        sequence: UInt,
        generation: String = generation,
        _ targets: NavigationInvalidationTarget...
    ) -> NavigationInvalidatedPayload {
        NavigationInvalidatedPayload(generationId: generation, sequence: sequence, targets: targets)
    }

    static func liveTarget(revision: UInt) -> NavigationInvalidationTarget {
        NavigationInvalidationTarget(kind: .section, section: NavigationSection.live.rawValue, revision: revision)
    }
}

/// Calls a component makes, each answered by the test when it chooses.
@MainActor
final class PendingCalls<Params: Sendable, Result: Sendable> {
    struct Call {
        let params: Params
        fileprivate let continuation: CheckedContinuation<Result, any Error>
    }

    private(set) var calls: [Call] = []
    private var answered: Set<Int> = []

    var handler: @MainActor (Params) async throws -> Result {
        { [self] params in
            try await withCheckedThrowingContinuation { continuation in
                calls.append(Call(params: params, continuation: continuation))
            }
        }
    }

    var count: Int { calls.count }

    func resolve(_ index: Int, _ result: Result, sourceLocation: SourceLocation = #_sourceLocation) {
        guard exists(index, sourceLocation), answered.insert(index).inserted else { return }
        calls[index].continuation.resume(returning: result)
    }

    func reject(
        _ index: Int,
        _ error: any Error = HubConnectionErrorForTests.failed,
        sourceLocation: SourceLocation = #_sourceLocation
    ) {
        guard exists(index, sourceLocation), answered.insert(index).inserted else { return }
        calls[index].continuation.resume(throwing: error)
    }

    /// The params of call `index`, or nil (and a failed test) when there is
    /// no such call.
    func params(_ index: Int, sourceLocation: SourceLocation = #_sourceLocation) -> Params? {
        exists(index, sourceLocation) ? calls[index].params : nil
    }

    private func exists(_ index: Int, _ sourceLocation: SourceLocation) -> Bool {
        guard calls.indices.contains(index) else {
            Issue.record("no call \(index); \(calls.count) made", sourceLocation: sourceLocation)
            return false
        }
        return true
    }

    /// Fails every call still waiting, so no task is left suspended.
    func drain() {
        for index in calls.indices { reject(index) }
    }
}

enum HubConnectionErrorForTests: Error {
    case failed
}

/// Lets main-actor tasks run until `condition` holds. A condition that reads
/// state no observation can see (a harness's call list) is polled: first
/// by yielding, which is enough for work that stays on the main actor, then
/// by sleeping a moment between looks so work on other threads can finish.
///
/// A wait can never hang a run. When its task is cancelled, which is how a
/// test's time limit ends it, or `backstop` passes first, this records an
/// issue at the caller's line and returns. The backstop never decides whether
/// slow work passes, and only this helper's own tests pass one.
@MainActor
func until(
    _ condition: @MainActor () -> Bool,
    backstop limit: Duration? = waitBackstop(),
    sourceLocation: SourceLocation = #_sourceLocation
) async {
    let deadline = limit.map { ContinuousClock.now + $0 }
    var yields = 0
    while !condition() {
        if Task.isCancelled {
            Issue.record("condition never held before the wait was cancelled", sourceLocation: sourceLocation)
            return
        }
        if let deadline, ContinuousClock.now >= deadline {
            Issue.record("condition never held before the backstop of \(limit!)", sourceLocation: sourceLocation)
            return
        }
        if yields < 200 {
            yields += 1
            await Task.yield()
        } else {
            try? await Task.sleep(for: .milliseconds(1))
        }
    }
}

/// Lets every main-actor task that is ready run.
@MainActor
func settle() async {
    for _ in 0..<200 { await Task.yield() }
}
