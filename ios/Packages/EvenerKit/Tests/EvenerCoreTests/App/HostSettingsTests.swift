import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HostSettingsTests {
    @Test func updatingOneLaunchDefaultPreservesOtherFieldsFromTheLatestRead() async throws {
        let hub = scriptedHub(results: [
            "evener/launch/getLayer": #"{"model":"before","futureField":{"enabled":true}}"#,
            "evener/launch/setLayer": "{}"
        ])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        let settings = HostSettings(session: session, host: LaunchHost.local)
        try await settings.saveLaunchField("model", from: .string("before"), to: .string("after"))
        let socket = try #require(hub.acceptedConnections.first)
        let set = try #require(socket.sentFrames.compactMap(SentFrame.init).first { $0.method == "evener/launch/setLayer" })
        let params = try set.params(as: [String: JSONValue].self)
        #expect(params["config"] == .object(["model": .string("after"), "futureField": .object(["enabled": .bool(true)])]))
        await #expect(throws: HostSettingsError.changed) {
            try await settings.saveLaunchField("model", from: .string("stale"), to: nil)
        }
        #expect(socket.sentFrames.compactMap(SentFrame.init).filter { $0.method == set.method }.count == 1)
        await session.close()
    }

    @Test func remoteInstructionsAreComparedAndWrittenOnTheSelectedHost() async throws {
        let hub = scriptedHub(results: ["evener/host/request": #"{"exists":true,"content":"original"}"#])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        let settings = HostSettings(session: session, host: "builder")
        _ = try await settings.saveInstructions("edited", original: "original")
        let socket = try #require(hub.acceptedConnections.first)
        let forwarded = try socket.sentFrames.compactMap(SentFrame.init)
            .filter { $0.method == "evener/host/request" }.map { try $0.params(as: HostRequestParams.self) }
        #expect(forwarded.map(\.host) == ["builder", "builder"])
        #expect(forwarded.map(\.method) == ["evener/settings/agentsDoc/get", "evener/settings/agentsDoc/set"])
        #expect(try forwarded.last?.params.decode(AgentsDocSetParams.self).content == "edited")
        await session.close()
    }

    @Test func projectDefaultsOverrideTheHostOnlyForTheChosenDirectory() async throws {
        let demo = DemoHub()
        let session = try HubSession(hub: demo.savedHub, client: ClientInfo(name: "test", version: "1"),
                                     dial: demo.dialer, http: demo.http)
        await session.start()
        let settings = HostSettings(session: session, host: LaunchHost.local)
        try await settings.saveLaunchField("model", from: nil, to: .string("host-model"))
        try await settings.saveLaunchField("model", from: nil, to: .string("project-model"), project: "/repo")
        #expect(try await settings.launchLayer()["model"] == .string("host-model"))
        #expect(try await settings.launchLayer(project: "/other")["model"] == nil)
        #expect(try await settings.call(.evenerLaunchResolve, LaunchConfigResolveParams(cwd: "/repo")).effective.model == "project-model")
        await session.close()
    }

    @Test func globalSessionSpawningKeepsExplicitFalseDistinctFromOmission() async throws {
        let cases: [(getLayer: String, from: JSONValue?, to: JSONValue?, expectedConfig: JSONValue)] = [
            ("{}", nil, .bool(false), .object(["sessionSpawning": .bool(false)])),
            (#"{"sessionSpawning":false}"#, .bool(false), nil, .object([:]))
        ]
        for (getLayer, from, to, expectedConfig) in cases {
            let hub = scriptedHub(results: [
                "evener/launch/getLayer": getLayer,
                "evener/launch/setLayer": "{}"
            ])
            let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                         dial: hub.dialer, http: RecordingHTTPClient())
            await session.start()
            let settings = HostSettings(session: session, host: LaunchHost.local)
            #expect(try await settings.launchLayer()["sessionSpawning"] == from)
            try await settings.saveLaunchField("sessionSpawning", from: from, to: to)
            let socket = try #require(hub.acceptedConnections.first)
            let set = try #require(socket.sentFrames.compactMap(SentFrame.init)
                .last { $0.method == "evener/launch/setLayer" })
            let params = try set.params(as: [String: JSONValue].self)
            #expect(params["cwd"] == .string("/"))
            #expect(params["layer"] == .string("global"))
            #expect(params["config"] == expectedConfig)
            await session.close()
        }
    }

    @Test func clearingTheStoredKeyPreservesTheSeparateOAuthAccount() async throws {
        let hub = scriptedHub(results: ["evener/auth/apiKey/clear": #"{"provider":"my-instance","hasStoredOAuth":true}"#])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        let settings = HostSettings(session: session, host: LaunchHost.local)
        let entry = InstanceEntry(name: "my-instance", endpointFingerprint: "reviewed-endpoint")
        let status = try await settings.remove(.storedFile, from: entry)
        #expect(status.hasStoredOAuth && !status.hasStoredFile)
        let socket = try #require(hub.acceptedConnections.first)
        let calls = socket.sentFrames.compactMap(SentFrame.init).filter { $0.method?.hasPrefix("evener/auth/") == true }
        #expect(calls.map(\.method) == ["evener/auth/apiKey/clear"])
        #expect(try calls.first?.params(as: AuthApiKeyClearParams.self).expectedEndpointFingerprint == entry.endpointFingerprint)
        await session.close()
    }

    @Test func hostScopedSettingsRefreshOnConnectionAndTheirOwnHostNotices() async throws {
        let hub = scriptedHub()
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test", version: "1"),
                                     dial: hub.dialer, http: RecordingHTTPClient())
        let settings = HostSettings(session: session, host: "builder")
        var reads = 0
        let (updates, reader) = AsyncStream<Int>.makeStream()
        var seen = updates.makeAsyncIterator()
        let observer = Task {
            await settings.followChanges([WireNotification<EvenerAuthUpdatedParams>.evenerAuthUpdated.name]) {
                reads += 1
                reader.yield(reads)
            }
            reader.finish()
        }
        await session.start()
        #expect(await seen.next() == 1)
        let socket = try await hub.nextConnection()
        socket.deliver(#"{"method":"evener/auth/updated","params":{}}"#)
        socket.deliver(#"{"method":"evener/host/notification","params":{"host":"other","method":"evener/auth/updated"}}"#)
        socket.deliver(#"{"method":"evener/host/notification","params":{"host":"builder","method":"evener/auth/updated"}}"#)
        #expect(await seen.next() == 2)
        await session.close()
        await observer.value
        #expect(reads == 2)
    }
}
