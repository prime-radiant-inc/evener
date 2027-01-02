import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
struct SessionRepositoryTests {
    @Test func recognizedForgesOpenHTTPSRepositoryPagesWithoutCloneCredentials() throws {
        let cases = [
            ("https://user:credential@GitHub.com/teams/tool.git?key=sensitive#secret", "https://github.com/teams/tool"),
            ("git@gitlab.com:group/sub/project.git", "https://gitlab.com/group/sub/project"),
            ("ssh://git@bitbucket.org:2222/team/project.git", "https://bitbucket.org/team/project"),
            ("https://gitlab.com:8443/group/project.git", "https://gitlab.com/group/project"),
        ]
        for (origin, destination) in cases {
            #expect(try #require(RepositoryIdentity(origin)).webURL?.absoluteString == destination)
        }
        let privateRepo = try #require(RepositoryIdentity("git@forge.internal:group/private.git"))
        #expect(privateRepo.name == "group/private" && privateRepo.webURL == nil)
        for origin in ["/scratch/repo", "https:some-key@github.com/owner/repo", "file://github.com/a/b",
                       "git@github.com:group/../settings", "https://github.com/solo", "https://github.com/group/%2F%2Fhost"] {
            #expect(RepositoryIdentity(origin) == nil)
        }
    }

    @Test func aLocalCheckoutComplementsTheRecordedRepositoryWithoutRelabelingAReusedDirectory() throws {
        var history = Kit.read([])
        history.thread.gitInfo = GitInfo(branch: "topic", originUrl: "git@github.com:team/record.git")
        let model = ThreadModel(readFields: history, ref: Kit.ref, now: .now)
        let current = model.gitLocation(checkout: GitHeadResponse(head: "other", originUrl: "https://github.com/team/record.git"))
        #expect(current.branch == "other" && current.repository?.name == "team/record")
        let replaced = model.gitLocation(checkout: GitHeadResponse(head: "elsewhere", originUrl: "https://gitlab.com/team/other"))
        #expect(replaced.branch == "topic" && replaced.repository?.webURL?.host() == "github.com")
        let separateClonePort = model.gitLocation(checkout: GitHeadResponse(head: "elsewhere", originUrl: "https://github.com:8443/team/record.git"))
        #expect(separateClonePort.branch == "topic")
        history.thread.gitInfo = GitInfo(branch: "topic")
        let branchOnly = ThreadModel(readFields: history, ref: Kit.ref, now: .now)
        #expect(branchOnly.gitLocation(checkout: GitHeadResponse(head: "elsewhere", originUrl: "https://github.com/team/other")).repository == nil)
        #expect(branchOnly.gitLocation(checkout: GitHeadResponse(head: "topic", originUrl: "https://github.com/team/record")).repository?.name == "team/record")
    }

    @Test func aThreadReadKeepsTheManagersScope() {
        func model(manager: Bool, projectManager: Bool) -> ThreadModel {
            var history = Kit.read([])
            history.thread.evener.manager = manager
            history.thread.evener.projectManager = projectManager
            return ThreadModel(readFields: history, ref: Kit.ref, now: .now)
        }

        let ordinary = model(manager: false, projectManager: false)
        let global = model(manager: true, projectManager: false)
        let project = model(manager: true, projectManager: true)
        #expect(!ordinary.manager && !ordinary.projectManager)
        #expect(global.manager && !global.projectManager)
        #expect(project.manager && project.projectManager)
    }

    @Test func theRemoteSessionsRecordedRepositoryNeverTriggersALocalCheckoutProbe() async throws {
        let ref = "builder:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.gitInfo = GitInfo(branch: "main", originUrl: "git@forge.internal:tools/private.git")
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        try await settled("the remote snapshot is available") { handle.scope.thread.model != nil }
        #expect(handle.scope.repositoryRequest == nil)
        #expect(handle.scope.thread.model?.gitLocation().repository?.name == "tools/private")
        #expect(try #require(wire.socket).sentFrames.compactMap(SentFrame.init).allSatisfy { $0.method != "evener/git/head" })
        await wire.close()
    }

    @Test func aLocalSessionAsksItsOwningHubForTheCheckoutOriginAndKeepsRecordedFactsWhenGitIsUnavailable() async throws {
        let ref = "local:session"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.gitInfo = GitInfo(branch: "topic", originUrl: "https://github.com/teams/tool.git")
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("the session checkout can be read") { scope.repositoryRequest != nil }
        let request = try #require(scope.repositoryRequest)
        let result = Task { await scope.readRepository(request) }
        let call = try #require(await wire.next("evener/git/head"))
        #expect(try call.params(as: GitHeadParams.self) == GitHeadParams(cwd: history.thread.cwd, includeOrigin: true))
        wire.fail(call)
        #expect(await result.value == nil)
        let location = try #require(scope.thread.model?.gitLocation())
        #expect(location.branch == "topic" && location.repository?.webURL?.absoluteString == "https://github.com/teams/tool")
        await wire.close()
    }
}
