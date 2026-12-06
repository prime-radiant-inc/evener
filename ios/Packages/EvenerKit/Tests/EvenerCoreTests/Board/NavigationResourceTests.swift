import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@Suite struct NavigationResourceTests {
    // The Go parity vectors cmd/evener-hub/navigation_normalize_test.go and
    // appwire-client's selectors.test.ts pin, for the resources the Board
    // reads. A wrong scope makes every page empty.
    @Test(arguments: [
        (
            NavigationResourceKey.projectPage(projectKey: "项目/a|b", tier: .recent, offset: 2, limit: 7),
            "nav3/project_page///6aG555uuL2F8Yg/cmVjZW50/2/7"
        ),
        (.pinSection(id: "pins/研发|?", offset: 3, limit: 11), "nav3/pin_section//cGlucy_noJTlj5F8Pw///3/11"),
        (.section(.live, offset: 4, limit: 0), "nav3/live/////4/50"),
        (.projectPage(projectKey: "project", tier: .current, offset: 5, limit: 51), "nav3/project_page///cHJvamVjdA/Y3VycmVudA/5/50"),
        (.projectPage(projectKey: "project", tier: .current, offset: 5, limit: 51, catalog: .testRuns, order: .lastActivity),
         "nav3/project_page///cHJvamVjdA/Y3VycmVudA/5/50/catalog/test_runs/sort/lastActivity"),
        (.pinCatalog(offset: 6, limit: 0), "nav3/pin_catalog/////6/100"),
        (.catalog(.projects, offset: 7, limit: 101), "nav3/projects/////7/100"),
    ])
    func viewScopeMatchesTheHub(key: NavigationResourceKey, expected: String) {
        #expect(key.viewScope == expected)
    }

    @Test func containerKeysHangOffTheScope() {
        let key = NavigationResourceKey.section(.needsYou, offset: 0, limit: 50)
        #expect(key.rootContainerKey(slot: "sessions") == "nav3/needs_you/////0/50/root/sessions")
        #expect(NavigationResourceKey.ownedContainerKey(entityKey: "e", slot: "children") == "e/children")
    }

    // An omitted limit is served as the family's maximum, and the scope
    // depends on it, so every read names its page explicitly.
    @MainActor
    @Test func everyPagedReadNamesItsPage() {
        let keys: [NavigationResourceKey] = [
            .section(.live, offset: 50, limit: 50),
            .pinCatalog(offset: 0, limit: 100),
            .pinSection(id: "s", offset: 0, limit: 50),
            .catalog(.projects, offset: 100, limit: 50),
            .projectPage(projectKey: "p", tier: .current, offset: 20, limit: 20),
        ]
        for key in keys {
            let params = key.readParams()
            #expect(params.representationVersion == UInt(HubSession.navigationRepresentationVersion))
            #expect(params.offset == UInt(key.offset))
            #expect(params.limit != nil)
        }
        let manifest = NavigationResourceKey.manifest.readParams()
        #expect(manifest.offset == nil && manifest.limit == nil)
    }

    @Test func aPageKeepsItsResourceAtAnotherOffset() {
        let key = NavigationResourceKey.projectPage(projectKey: "p", tier: .recent, offset: 0, limit: 20)
        #expect(key.at(offset: 40) == .projectPage(projectKey: "p", tier: .recent, offset: 40, limit: 20))
        #expect(NavigationResourceKey.manifest.at(offset: 9) == .manifest)
    }
}

@Suite struct NavigationInvalidationTests {
    // invalidation.test.ts, for the resource kinds the Board reads.
    let live = NavigationResourceKey.section(.live, offset: 0, limit: 50)
    let needsYou = NavigationResourceKey.section(.needsYou, offset: 50, limit: 50)
    let projects = NavigationResourceKey.catalog(.projects, offset: 0, limit: 50)
    let archived = NavigationResourceKey.catalog(.archivedProjects, offset: 0, limit: 50)
    let pinCatalog = NavigationResourceKey.pinCatalog(offset: 0, limit: 50)
    let pinSection = NavigationResourceKey.pinSection(id: "s1", offset: 0, limit: 50)
    let page = NavigationResourceKey.projectPage(projectKey: "p", tier: .current, offset: 100, limit: 50)
    let otherPage = NavigationResourceKey.projectPage(projectKey: "q", tier: .recent, offset: 0, limit: 50)

    var everyKey: [NavigationResourceKey] {
        [.manifest, live, needsYou, projects, archived, pinCatalog, pinSection, page, otherPage]
    }

    func matched(_ target: NavigationInvalidationTarget) -> [NavigationResourceKey] {
        everyKey.filter { NavigationInvalidation.matches($0, target) }
    }

    @Test func aScopedTargetNamesItsKindAndScopeWhateverPageIsLoaded() {
        #expect(matched(NavigationInvalidationTarget(kind: .manifest)) == [.manifest])
        #expect(matched(NavigationInvalidationTarget(kind: .section, section: "live")) == [live])
        #expect(matched(NavigationInvalidationTarget(kind: .section, section: "needs_you")) == [needsYou])
        #expect(matched(NavigationInvalidationTarget(kind: .catalog, catalog: "projects")) == [projects])
        #expect(matched(NavigationInvalidationTarget(kind: .catalog, catalog: "archived_projects")) == [archived])
        #expect(matched(NavigationInvalidationTarget(kind: .pinCatalog)) == [pinCatalog])
        #expect(matched(NavigationInvalidationTarget(kind: .pinSection, sectionId: "s1")) == [pinSection])
        #expect(matched(NavigationInvalidationTarget(kind: .pinSection, sectionId: "s2")).isEmpty)
    }

    @Test func aProjectTargetNamesEveryPageOfThatProject() {
        #expect(matched(NavigationInvalidationTarget(kind: .project, projectKey: "p")) == [page])
        #expect(matched(NavigationInvalidationTarget(kind: .project, projectKey: "q")) == [otherPage])
        #expect(matched(NavigationInvalidationTarget(kind: .project, projectKey: "zzz")).isEmpty)
    }

    @Test func theWildcardNamesEveryProjectPageAndNothingElse() {
        #expect(matched(NavigationInvalidationTarget(kind: .allLoadedProjects)) == [page, otherPage])
    }

    @Test func aTargetOutsideTheVocabularyNamesNothing() {
        #expect(matched(NavigationInvalidationTarget(kind: .section, section: "recent")).isEmpty)
        #expect(matched(NavigationInvalidationTarget(kind: .catalog, catalog: "everything")).isEmpty)
        #expect(matched(NavigationInvalidationTarget(kind: .pinSection)).isEmpty)
        #expect(matched(NavigationInvalidationTarget(kind: .project)).isEmpty)
        #expect(matched(NavigationInvalidationTarget(kind: NavigationTargetKind(rawValue: "unknown"))).isEmpty)
    }

    @Test func matchingTargetsKeepsTheOrderAndDropsOtherResources() {
        let targets = [
            NavigationInvalidationTarget(kind: .manifest, revision: 9),
            NavigationInvalidationTarget(kind: .allLoadedProjects),
            NavigationInvalidationTarget(kind: .catalog, catalog: "projects", revision: 3),
            NavigationInvalidationTarget(kind: .project, projectKey: "p", revision: 4),
        ]
        #expect(NavigationInvalidation.matchingTargets(page, targets) == [targets[1], targets[3]])
        #expect(NavigationInvalidation.matchingTargets(projects, targets) == [targets[2]])
        #expect(NavigationInvalidation.matchingTargets(live, targets).isEmpty)
    }

    @Test func requiredRevisionIsTheHighestAMatchingTargetAnnounces() {
        let targets = [
            NavigationInvalidationTarget(kind: .manifest, revision: 90),
            NavigationInvalidationTarget(kind: .catalog, catalog: "projects", revision: 2),
            NavigationInvalidationTarget(kind: .catalog, catalog: "projects", revision: 5),
            NavigationInvalidationTarget(kind: .pinCatalog, revision: 40),
        ]
        #expect(NavigationInvalidation.requiredRevision(projects, targets) == 5)
        #expect(NavigationInvalidation.requiredRevision(pinCatalog, targets) == 40)
        #expect(NavigationInvalidation.requiredRevision(live, targets) == 0)
        // The wildcard announces no revision: it obliges a reread without
        // raising the revision to reach.
        #expect(NavigationInvalidation.requiredRevision(page, [NavigationInvalidationTarget(kind: .allLoadedProjects)]) == 0)
        #expect(
            NavigationInvalidation.requiredRevision(
                page,
                [
                    NavigationInvalidationTarget(kind: .allLoadedProjects),
                    NavigationInvalidationTarget(kind: .project, projectKey: "p", revision: 7),
                ]) == 7)
    }

    @Test func aGapIsASkippedNumberNotARepeatOrAReordering() {
        #expect(!NavigationInvalidation.isSequenceGap(last: 1, 2))
        #expect(NavigationInvalidation.isSequenceGap(last: 1, 3))
        #expect(!NavigationInvalidation.isSequenceGap(last: 2, 2))
        #expect(!NavigationInvalidation.isSequenceGap(last: 3, 1))
    }
}

@Suite struct HubTimestampTests {
    struct Case: Decodable {
        let value: String
        let valid: Bool
    }

    // The hub's own validator vectors.
    @Test func acceptsExactlyWhatTheHubAccepts() throws {
        let cases = try JSONDecoder().decode(
            [Case].self, from: RepositoryFiles.data("cmd/evener-hub/testdata/navigation/timestamps.json"))
        #expect(cases.count > 5)
        for item in cases {
            #expect(HubTimestamp.isValid(item.value) == item.valid, "\(item.value)")
        }
    }

    @Test func readsTheInstantToTheMillisecond() {
        #expect(HubTimestamp.milliseconds("1970-01-01T00:00:00Z") == 0)
        #expect(HubTimestamp.milliseconds("2024-01-01T00:00:00.123456789Z") == 1_704_067_200_123)
        #expect(HubTimestamp.milliseconds("2024-01-01T05:30:00.5+05:30") == 1_704_067_200_500)
        #expect(HubTimestamp.milliseconds("2024-02-29T23:59:59Z") == 1_709_251_199_000)
        #expect(HubTimestamp.milliseconds("not a time") == nil)
        #expect(HubTimestamp.milliseconds(nil) == nil)
    }
}
