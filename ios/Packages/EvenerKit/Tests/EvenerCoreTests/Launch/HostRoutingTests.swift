import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HostRoutingTests {
    @Test func treatsTheLocalIdAndAnEmptyHostAsLocal() {
        #expect(LaunchHost.isLocal(LaunchHost.local))
        #expect(LaunchHost.isLocal(""))
        #expect(!LaunchHost.isLocal("alpha"))
    }

    @Test func issuesThePlainMethodForTheLocalHost() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let head = Task { try await hub.session.call(.evenerGitHead, onHost: LaunchHost.local, GitHeadParams(cwd: "/srv/app")) }
        let request = try await hub.request("evener/git/head")
        #expect(try request.params(as: GitHeadParams.self) == GitHeadParams(cwd: "/srv/app"))
        #expect(request.frame.object["params"] == ["cwd": "/srv/app"])
        hub.reply(request, #"{"head":"main"}"#)
        #expect(try await head.value.head == "main")
        await hub.shutDown()
    }

    @Test func wrapsARemoteHostsCallInAHostRequest() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let params = PathValidateParams(path: "/srv/app", kind: "dir")
        let validated = Task { try await hub.session.call(.evenerPathValidate, onHost: "alpha", params) }
        let request = try await hub.request("evener/host/request", forwarded: "evener/path/validate")
        #expect(request.frame.object["params"] == [
            "host": "alpha",
            "method": "evener/path/validate",
            "params": ["path": "/srv/app", "kind": "dir"],
        ])
        // The forwarded method's own result comes back verbatim.
        hub.reply(request, #"{"path":"/srv/app","valid":true}"#)
        #expect(try await validated.value == PathValidateResponse(path: "/srv/app", valid: true))
        await hub.shutDown()
    }

    @Test func forwardsEmptyParamsAsAnEmptyObject() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let models = Task { try await hub.session.call(.modelList, onHost: "paradise-park", ModelListParams()) }
        let request = try await hub.request("evener/host/request", forwarded: "model/list")
        #expect(request.frame.object["params"]?["params"] == [:])
        hub.reply(request, try modelList([modelB]))
        #expect(try await models.value.data == [modelB])
        await hub.shutDown()
    }

    @Test func passesTheProxysRefusalOn() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let recent = Task { try await hub.session.call(.evenerProjectsRecent, onHost: "alpha", ProjectsRecentParams()) }
        hub.fail(try await hub.request("evener/host/request", forwarded: "evener/projects/recent"), code: -32601)
        await #expect(throws: WireCallError.self) { try await recent.value }
        await hub.shutDown()
    }

    @Test func refusesAMethodTheHubWillNotForward() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        await #expect(throws: HostRoutingError.notForwardable(method: "thread/unsubscribe")) {
            try await hub.session.call(.threadUnsubscribe, onHost: "alpha", ThreadUnsubscribeParams(ref: "local:t"))
        }
        try await hub.settle()
        #expect(hub.sentCount("evener/host/request") == 0)
        await hub.shutDown()
    }

    @Test func everyMethodTheFormForwardsIsOneTheHubForwards() {
        let methods = [
            WireMethod<ModelListParams, ModelListResponse>.modelList.name,
            WireMethod<ProjectsRecentParams, ProjectsRecentResponse>.evenerProjectsRecent.name,
            WireMethod<PathValidateParams, PathValidateResponse>.evenerPathValidate.name,
            WireMethod<DirsCreateParams, DirsCreateResponse>.evenerDirsCreate.name,
            WireMethod<PathsCompleteParams, PathsCompleteResponse>.evenerPathsComplete.name,
            WireMethod<GitHeadParams, GitHeadResponse>.evenerGitHead.name,
            WireMethod<LaunchConfigResolveParams, LaunchConfigResolved>.evenerLaunchResolve.name,
        ]
        for method in methods {
            #expect(WireProtocol.hostRequestMethods.contains(method))
        }
    }
}
