import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Port of the snapshot half of `state/navigation/codec.test.ts`. The codec
/// refuses a malformed graph outright; a refusal names a category, never the
/// response's content.
@Suite struct NavigationCodecTests {
    let live = NavigationResourceKey.section(.live, offset: 0, limit: 50)

    func decode(_ key: NavigationResourceKey, _ response: NavigationReadResponse) throws(NavigationCodecError)
        -> DecodedNavigationRead
    {
        try NavigationCodec.decode(key, response)
    }

    func liveSnapshot(_ edit: (inout NavigationSnapshot) -> Void = { _ in }) -> NavigationReadResponse {
        var snapshot = NavigationFixtureSnapshot.live(live)
        edit(&snapshot)
        return NavFixture.response(data: NavFixture.json(snapshot))
    }

    func rejects(_ key: NavigationResourceKey, _ response: NavigationReadResponse, sourceLocation: SourceLocation = #_sourceLocation) {
        do {
            _ = try decode(key, response)
            Issue.record("accepted a malformed response", sourceLocation: sourceLocation)
        } catch {
            guard case .invalid(let category) = error else {
                Issue.record("refused as \(error)", sourceLocation: sourceLocation)
                return
            }
            // The refusal names a category, never a value from the response.
            #expect(!category.contains("private"), sourceLocation: sourceLocation)
        }
    }

    @Test func decodesASnapshotIntoTheRowsInOrder() throws {
        let rows = ["local:a", "local:b", "local:c"].map { NavFixture.session($0) }
        let decoded = try decode(live, NavFixture.response(live, sessions: rows, remaining: 4, revision: 3))
        guard case .snapshot(let version, let graph) = decoded else {
            Issue.record("not a snapshot")
            return
        }
        #expect(version.revision == 3)
        #expect(version.generationId == NavFixture.generation)
        let page = NavigationCodec.sessions(graph)
        #expect(page.rows.map(\.ref) == ["local:a", "local:b", "local:c"])
        #expect(page.remaining == 4)
    }

    @Test func goneIsAnEmptyLoadedPage() throws {
        #expect(try decode(live, NavFixture.gone(revision: 2)) == .gone(NavigationReadBase(generationId: NavFixture.generation, revision: 2, etag: "gone")))
    }

    // The Board never sends a base, so a delta or a not-modified answer can
    // never apply; the reader recovers with one plain reread.
    @Test func aDeltaOrNotModifiedWithoutABaseIsABaseError() {
        var delta = NavFixture.response(live, sessions: [NavFixture.session("local:a")])
        delta.representation = .delta
        #expect(throws: NavigationCodecError.baseInvalid) { try decode(live, delta) }
        var notModified = NavFixture.gone()
        notModified.status = "not_modified"
        #expect(throws: NavigationCodecError.baseInvalid) { try decode(live, notModified) }
    }

    @Test func refusesABrokenEnvelope() {
        var response = NavFixture.response(live, sessions: [])
        response.generationId = ""
        rejects(live, response)
        response = NavFixture.response(live, sessions: [])
        response.etag = ""
        rejects(live, response)
        response = NavFixture.response(live, sessions: [])
        response.status = "maybe"
        rejects(live, response)
        response = NavFixture.response(live, sessions: [])
        response.representation = NavigationRepresentation(rawValue: "graph")
        rejects(live, response)
    }

    @Test func refusesWrongMetadataValueSchemaSlotsScopeAndOrphans() {
        #expect(throws: Never.self) { try decode(live, liveSnapshot()) }
        let cases: [(inout NavigationSnapshot) -> Void] = [
            { $0.metadata = NavFixture.json(NavigationSectionMetadata(generationId: "private-generation", revision: 1, limit: 50)) },
            { $0.metadata = NavFixture.json(NavigationSectionMetadata(generationId: NavFixture.generation, revision: 1, offset: 9, limit: 50)) },
            { $0.metadata = NavFixture.json(NavigationSectionMetadata(generationId: NavFixture.generation, revision: 2, limit: 50)) },
            { $0.metadata = NavFixture.json(NavigationSectionMetadata(generationId: NavFixture.generation, revision: 1, limit: 20)) },
            { $0.entities[0].kind = "unknown" },
            { $0.entities[0].value = NavFixture.json(NavFixture.session("local:a") { $0.hostId = "" }) },
            {
                $0.entities[0].value = NavFixture.json(
                    NavFixture.session("local:a") { $0.children = [NavFixture.session("private-child")] })
            },
            { snapshot in
                snapshot.containers[0].key = live.rootContainerKey(slot: "projects")
                snapshot.containers[0].owner.slot = "projects"
            },
            { snapshot in
                let owner = snapshot.containers[1].owner.entityKey
                snapshot.containers[1].owner.slot = "recent"
                snapshot.containers[1].key = NavigationResourceKey.ownedContainerKey(entityKey: owner, slot: "recent")
            },
            { snapshot in
                let missing = NavFixture.entityKey(live, 99)
                snapshot.containers[1].owner.entityKey = missing
                snapshot.containers[1].key = NavigationResourceKey.ownedContainerKey(entityKey: missing, slot: "children")
            },
            { $0.containers[0].children = [] },
            { snapshot in
                // A second entity for the same session.
                let duplicate = NavFixture.entityKey(live, 9)
                var copy = snapshot.entities[0]
                copy.key = duplicate
                snapshot.entities.append(copy)
                snapshot.containers[0].children.append(duplicate)
                snapshot.containers.append(
                    NavigationOrderContainer(
                        key: NavigationResourceKey.ownedContainerKey(entityKey: duplicate, slot: "children"),
                        owner: NavigationContainerOwner(kind: "entity", slot: "children", entityKey: duplicate)))
            },
            { snapshot in
                // An entity keyed under another page's scope.
                let wrong = NavFixture.entityKey(live.at(offset: 1), 1)
                let original = snapshot.entities[0].key
                snapshot.entities[0].key = wrong
                snapshot.containers[0].children = [wrong]
                snapshot.containers[1].owner.entityKey = wrong
                snapshot.containers[1].key = NavigationResourceKey.ownedContainerKey(entityKey: wrong, slot: "children")
                #expect(original != wrong)
            },
            { $0.containers.remove(at: 1) },
            { $0.containers[1].children = [$0.entities[0].key] },
            { $0.containers[0].children = Array(repeating: $0.entities[0].key, count: 2) },
        ]
        for edit in cases { rejects(live, liveSnapshot(edit)) }

        var manifest = NavFixture.manifestResponse()
        guard case .object(var data) = manifest.data, case .array(var containers)? = data["containers"] else {
            Issue.record("manifest fixture")
            return
        }
        containers.append(
            NavFixture.json(
                NavigationOrderContainer(
                    key: NavigationResourceKey.manifest.rootContainerKey(slot: "sessions"),
                    owner: NavigationContainerOwner(kind: "resource_root", slot: "sessions"))))
        data["containers"] = .array(containers)
        manifest.data = .object(data)
        rejects(.manifest, manifest)
    }

    @Test func aRevisionOfZeroIsRefused() {
        rejects(live, NavFixture.response(live, sessions: [NavFixture.session("local:a")], revision: 0))
    }

    @Test func zeroRowsMayNotFillAPageBeyondItsLimit() {
        let small = NavigationResourceKey.section(.live, offset: 0, limit: 2)
        let rows = ["a", "b", "c"].map { NavFixture.session("local:\($0)") }
        rejects(small, NavFixture.response(small, sessions: rows))
    }

    // A key the structure does not know changes how the rest reads, so it
    // ships under a new representation; a value record takes new keys.
    @Test func structureIsExactAndValueRecordsTakeNewKeys() throws {
        let base = NavFixture.json(NavigationFixtureSnapshot.live(live))
        func withMember(_ path: (inout [String: JSONValue]) -> Void) -> NavigationReadResponse {
            guard case .object(var data) = base else { return NavFixture.response(data: base) }
            path(&data)
            return NavFixture.response(data: .object(data))
        }
        rejects(live, withMember { $0["future"] = true })
        rejects(live, withMember { data in
            guard case .array(var entities)? = data["entities"], case .object(var first) = entities[0] else { return }
            first["future"] = true
            entities[0] = .object(first)
            data["entities"] = .array(entities)
        })
        rejects(live, withMember { data in
            guard case .object(var metadata)? = data["metadata"] else { return }
            metadata["future"] = true
            data["metadata"] = .object(metadata)
        })
        let accepted = withMember { data in
            guard case .array(var entities)? = data["entities"], case .object(var first) = entities[0],
                case .object(var value)? = first["value"]
            else { return }
            value["future_session_key"] = ["private": true]
            first["value"] = .object(value)
            entities[0] = .object(first)
            data["entities"] = .array(entities)
        }
        guard case .snapshot(_, let graph) = try decode(live, accepted) else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.sessions(graph).rows == [NavFixture.session("local:a")])
    }

    // The hub's value-record fixture carries every field a row may hold; the
    // codec keeps every one of them.
    @Test func keepsEveryFieldTheHubsValueRecordsCarry() throws {
        let records = try JSONDecoder().decode(
            JSONValue.self, from: RepositoryFiles.data("cmd/evener-hub/testdata/navigation/value-records.json"))
        let session = try decodeWire(try #require(records["session"]), as: NavigationSessionSummary.self)
        let project = try decodeWire(try #require(records["project"]), as: NavigationProjectSummary.self)
        let pin = try decodeWire(try #require(records["pin_section"]), as: NavigationPinSectionDescriptor.self)
        // The fixture really does carry the optional detail.
        #expect(session.question?.options.count == 2)
        #expect(session.failure?.resumesAt != nil)
        #expect(session.tasks?.currentId == 4)
        #expect(project.sources.count == 2)
        #expect(project.members.count == 2)

        guard case .snapshot(_, let sessions) = try decode(live, NavFixture.response(live, sessions: [session])) else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.sessions(sessions).rows == [session])

        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: 100)
        guard case .snapshot(_, let projects) = try decode(catalog, NavFixture.response(catalog, projects: [project]))
        else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.projects(projects).rows == [project])

        let pins = NavigationResourceKey.pinCatalog(offset: 0, limit: 100)
        guard case .snapshot(_, let pinGraph) = try decode(pins, NavFixture.response(pins, pinSections: [pin])) else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.pinSections(pinGraph).rows == [pin])

        var manifest = try decodeWire(try #require(records["manifest"]), as: NavigationManifest.self)
        manifest.generationId = NavFixture.generation
        let response = NavFixture.manifestResponse(revision: manifest.revision)
        var data = response.data
        if case .object(var members) = data {
            members["metadata"] = NavFixture.json(manifest)
            data = .object(members)
        }
        guard case .snapshot(_, let manifestGraph) = try decode(.manifest, NavFixture.response(data: data, revision: manifest.revision))
        else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.manifest(manifestGraph) == manifest)
    }

    @Test func refusesAValueRecordPastTheHubsBounds() {
        let edits: [(inout NavigationSessionSummary) -> Void] = [
        { (row: inout NavigationSessionSummary) in row.question = NavigationQuestion(text: "", count: 1) },
        { (row: inout NavigationSessionSummary) in row.question = NavigationQuestion(text: "q", count: 0) },
        { (row: inout NavigationSessionSummary) in
            row.question = NavigationQuestion(text: "q", options: ["1", "2", "3", "4", "5", "6"], count: 1)
        },
        { (row: inout NavigationSessionSummary) in row.question = NavigationQuestion(text: String(repeating: "q", count: 201), count: 1) },
        { (row: inout NavigationSessionSummary) in row.failure = NavigationFailure(status: 401) },
        { (row: inout NavigationSessionSummary) in row.failure = NavigationFailure(title: "t", resumesAt: "tomorrow") },
        { (row: inout NavigationSessionSummary) in row.watchCount = 1; row.armedWatchCount = 2 },
        { (row: inout NavigationSessionSummary) in row.tasks = NavigationTaskProgress(total: 2, done: 2, cancelled: 1) },
        { (row: inout NavigationSessionSummary) in
            row.tasks = NavigationTaskProgress(total: .max, done: .max, cancelled: .max)
        },
        { (row: inout NavigationSessionSummary) in row.watchCount = 9_007_199_254_740_992 },
        { (row: inout NavigationSessionSummary) in row.turnEndedAt = "2024-02-30T00:00:00Z" },
        { (row: inout NavigationSessionSummary) in row.lastMessage = String(repeating: "m", count: 201) },
        { (row: inout NavigationSessionSummary) in
            row.runningJobIntent = String(repeating: "i", count: SessionActivityRules.maxIntentCodePoints + 1)
        },
        { (row: inout NavigationSessionSummary) in row.approvalTool = String(repeating: "t", count: 1025) },
        { (row: inout NavigationSessionSummary) in row.title = String(repeating: "t", count: 201) },
        ]
        for edit in edits {
            rejects(live, NavFixture.response(live, sessions: [NavFixture.session("local:a", edit)]))
        }
    }

    @Test func refusesProjectMembersPastTheHubsBounds() {
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: 100)
        func project(members: [NavigationProjectMember]) -> NavigationProjectSummary {
            NavigationProjectSummary(key: "evener", name: "evener", workingDir: "/src", members: members)
        }
        let cases: [[NavigationProjectMember]] = [
            [
                NavigationProjectMember(key: "evener-local", source: "local", workingDir: "/src"),
                NavigationProjectMember(key: "evener-local", source: "local", workingDir: "/other"),
            ],
            (0..<(NavigationCodec.maxProjectMembers + 1)).map {
                NavigationProjectMember(key: "evener-\($0)", source: "local", workingDir: "/src/\($0)")
            },
        ]
        for members in cases {
            rejects(catalog, NavFixture.response(catalog, projects: [project(members: members)]))
        }
    }

    // A project's repository is an identity the hub carries whole or omits:
    // when present it is non-empty and at most 1024 UTF-8 bytes. The generated
    // type cannot tell an absent one from an empty one, so only the bound is
    // checked here, in bytes rather than code points.
    @Test func holdsAProjectRepositoryToTheIdentityBound() throws {
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: 100)
        func project(repository: String) -> NavigationProjectSummary {
            var row = NavigationProjectSummary(key: "evener", name: "evener", workingDir: "/src")
            row.repository = repository
            return row
        }
        for repository in [String(repeating: "r", count: 1025), String(repeating: "😀", count: 257)] {
            rejects(catalog, NavFixture.response(catalog, projects: [project(repository: repository)]))
        }
        let bounded = project(repository: String(repeating: "r", count: 1024))
        guard case .snapshot(_, let graph) = try decode(catalog, NavFixture.response(catalog, projects: [bounded])) else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.projects(graph).rows == [bounded])
    }

    @Test func keepsValuesAtTheirBounds() throws {
        let row = NavFixture.session("local:a") { row in
            row.title = String(repeating: "😀", count: 200)
            row.approvalTool = String(repeating: "t", count: 1024)
            row.approvalTarget = String(repeating: "😀", count: 512)
            row.runningJobIntent = String(repeating: "😀", count: SessionActivityRules.maxIntentCodePoints)
            row.question = NavigationQuestion(text: "q", options: ["1", "2", "3", "4", "5"], count: 3)
            row.tasks = NavigationTaskProgress(total: 9_007_199_254_740_991, done: 9_007_199_254_740_990, cancelled: 1)
            row.watchCount = 9_007_199_254_740_991
        }
        guard case .snapshot(_, let graph) = try decode(live, NavFixture.response(live, sessions: [row])) else {
            Issue.record("not a snapshot")
            return
        }
        #expect(NavigationCodec.sessions(graph).rows == [row])
    }
}

/// A one-session Live snapshot: the root container, the session, and its
/// empty children container.
enum NavigationFixtureSnapshot {
    static func live(_ key: NavigationResourceKey) -> NavigationSnapshot {
        NavFixture.typedSnapshot(key, sessions: [NavFixture.session("local:a")])
    }
}
