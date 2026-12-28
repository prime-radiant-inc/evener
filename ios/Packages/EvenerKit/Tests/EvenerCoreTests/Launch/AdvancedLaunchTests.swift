import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct AdvancedLaunchTests {
    private let rounds = LaunchOption(wireField: "maxRounds", kind: "integer", perLaunch: true)
    private let sessionSpawning = LaunchOption(
        wireField: "sessionSpawning", kind: "boolean", defaultableLayers: ["global"], perLaunch: true,
        driverSupport: ["evener": true], builtinDefaultBool: false
    )

    @Test func aOneRunValueSurvivesRelaunchFeedsPreviewAndStartAndIsClearedAfterTheStart() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = makeStore(hub, persistence: storage)
        await store.setCwd("/one", refresh: false)
        store.setPrompt("work")
        store.selectPlugins([])
        try await store.setAdvancedOption(rounds, from: nil, to: .int(14), in: store.advancedScope)
        let reopened = makeStore(hub, persistence: storage)
        #expect(reopened.advancedValues == ["maxRounds": .int(14)])
        let preview = Task { try await reopened.previewLaunchOptions() }
        var request = try await hub.request("evener/launch/resolve")
        while try request.params(as: LaunchConfigResolveParams.self).launchOverrides == nil {
            hub.reply(request, "{}")
            request = try await hub.request("evener/launch/resolve")
        }
        #expect(try request.params(as: LaunchConfigResolveParams.self).launchOverrides?.enabledPlugins == [])
        hub.reply(request, #"{"effective":{"maxRounds":14}}"#)
        #expect(try await preview.value.effective.maxRounds == 14)
        let starting = Task { await reopened.start() }
        let start = try await hub.request("thread/start")
        let fields = try startParams(start)
        #expect(fields.launchOverrides?.maxRounds == 14 && fields.launchOverrides?.enabledPlugins == [])
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        #expect(makeStore(hub, persistence: storage).advancedValues.isEmpty)
        #expect(!hub.sent.contains { $0.method == "evener/launch/setLayer" })
        await hub.shutDown()
    }

    @Test func onlyEvenerPerLaunchOptionsOutsideThePrimaryControlsCanBeChanged() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let all = [rounds,
                   LaunchOption(wireField: "model", kind: "modelPicker", perLaunch: true),
                   LaunchOption(wireField: "sandbox", kind: "radio", perLaunch: true),
                   LaunchOption(wireField: "reasoningEffort", kind: "select", perLaunch: true),
                   LaunchOption(wireField: "enabledPlugins", kind: "pluginSelection", perLaunch: true),
                   LaunchOption(wireField: "appReplaySize", kind: "integer", defaultableLayers: ["global"]),
                   LaunchOption(wireField: "verbose", kind: "boolean", perLaunch: true, driverSupport: ["evener": false])]
        let loading = Task { try await store.loadAdvancedOptions() }
        let request = try await hub.request("evener/launch/schema")
        hub.reply(request, String(decoding: try JSONEncoder().encode(LaunchOptionSchemaResponse(options: all)), as: UTF8.self))
        #expect(try await loading.value == [rounds])
        for excluded in all.dropFirst() {
            await #expect(throws: LaunchOptionError.unavailable) {
                try await store.setAdvancedOption(excluded, from: nil, to: .int(1), in: store.advancedScope)
            }
        }
        try await store.setAdvancedOption(rounds, from: nil, to: .int(9), in: store.advancedScope)
        try await store.setAdvancedOption(rounds, from: .int(9), to: nil, in: store.advancedScope)
        #expect(store.advancedValues.isEmpty)
        await hub.shutDown()
    }

    @Test func deletingADraftDiscardsItsInFlightPathValidationEvenAtTheSameLocation() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let store = makeStore(hub)
        let path = LaunchOption(wireField: "traceFile", kind: "path", pathKind: "outputFile", perLaunch: true)
        let saving = Task { try await store.setAdvancedOption(path, from: nil, to: .string("/logs/t"), in: store.advancedScope) }
        let check = try await hub.request("evener/path/validate")
        store.discard()
        hub.reply(check, #"{"valid":true,"path":"/logs/t"}"#)
        await #expect(throws: LaunchOptionError.changed) { try await saving.value }
        #expect(store.advancedValues.isEmpty)
        await hub.shutDown()
    }

    @Test func hostAndHarnessChoicesRestoreTheirOwnOverridesAndAValidationCannotLandOnAnotherHost() async throws {
        let hub = try LaunchHub(auto: ["model/list": "{}"])
        await hub.connect()
        let store = makeStore(hub)
        try await store.setAdvancedOption(rounds, from: nil, to: .int(5), in: store.advancedScope)
        let harnesses = Task { try await store.loadHarnesses() }
        try await hub.answer("evener/harnesses/list", #"{"data":[{"id":"work","kind":"evener"},{"id":"other","kind":"external"}]}"#)
        try await harnesses.value
        await store.selectHarness("work")
        #expect(store.advancedValues.isEmpty)
        try await store.setAdvancedOption(rounds, from: nil, to: .int(8), in: store.advancedScope)
        await store.selectHarness("other")
        #expect(store.advancedValues.isEmpty)
        #expect(try await store.loadAdvancedOptions().isEmpty)
        await store.selectHarness("")
        #expect(store.advancedValues["maxRounds"] == .int(5))
        let path = LaunchOption(wireField: "traceFile", kind: "path", pathKind: "outputFile", perLaunch: true)
        let validation = Task { try await store.setAdvancedOption(path, from: nil, to: .string("/logs/t"), in: store.advancedScope) }
        let check = try await hub.request("evener/path/validate")
        #expect(try check.params(as: PathValidateParams.self) == PathValidateParams(path: "/logs/t", kind: "output-file"))
        let moving = Task { await store.changeHost("builder") }
        let projects = try await hub.request("evener/host/request", forwarded: "evener/projects/recent")
        hub.reply(check, #"{"valid":true,"path":"/logs/t"}"#)
        await #expect(throws: LaunchOptionError.changed) { try await validation.value }
        hub.reply(projects, #"{"data":[]}"#)
        try await hub.answer("evener/host/request", forwarded: "model/list", "{}")
        await moving.value
        #expect(store.advancedValues.isEmpty)
        let remote = Task { try await store.setAdvancedOption(path, from: nil, to: .string("/logs/u"), in: store.advancedScope) }
        let remotePath = try await hub.request("evener/host/request", forwarded: "evener/path/validate")
        #expect(remotePath.host == "builder")
        hub.reply(remotePath, #"{"valid":false}"#)
        await #expect(throws: LaunchOptionError.self) { try await remote.value }
        #expect(store.advancedValues.isEmpty)
        let disconnected = Task { try await store.setAdvancedOption(path, from: nil, to: .string("/logs/u"), in: store.advancedScope) }
        hub.fail(try await hub.request("evener/host/request", forwarded: "evener/path/validate"))
        try await disconnected.value
        #expect(store.advancedValues["traceFile"] == .string("/logs/u"))
        let returning = Task { await store.changeHost(LaunchHost.local) }
        try await hub.answer("evener/projects/recent", #"{"data":[]}"#)
        await returning.value
        #expect(store.advancedValues == ["maxRounds": .int(5)])
        store.discard()
        #expect(!store.hasAdvancedOptions)
        await hub.shutDown()
    }

    @Test func anExplicitlyOffBooleanOverrideSurvivesRelaunchPreviewAndStart() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = makeStore(hub, persistence: storage)
        await store.setCwd("/one", refresh: false)
        store.setPrompt("work")
        hub.reply(try await hub.request("evener/launch/resolve"), "{}")
        let loading = Task { try await store.loadAdvancedOptions() }
        let schema = String(decoding: try JSONEncoder().encode(LaunchOptionSchemaResponse(options: [sessionSpawning])), as: UTF8.self)
        try await hub.answer("evener/launch/schema", schema)
        #expect(try await loading.value == [sessionSpawning])
        try await store.setAdvancedOption(sessionSpawning, from: nil, to: .bool(false), in: store.advancedScope)
        #expect(store.advancedValues == ["sessionSpawning": .bool(false)])
        let reopened = makeStore(hub, persistence: storage)
        #expect(reopened.advancedValues == ["sessionSpawning": .bool(false)])

        let preview = Task { try await reopened.previewLaunchOptions() }
        let resolve = try await hub.request("evener/launch/resolve")
        #expect(try resolve.params(as: LaunchConfigResolveParams.self).launchOverrides?.optionValues["sessionSpawning"] == .bool(false))
        #expect(resolve.handlerParams["launchOverrides"]?["sessionSpawning"] == .bool(false))
        hub.reply(resolve, #"{"effective":{"sessionSpawning":false}}"#)
        #expect(try await preview.value.effective.optionValues["sessionSpawning"] == .bool(false))

        let starting = Task { await reopened.start() }
        let start = try await hub.request("thread/start")
        #expect(try startParams(start).launchOverrides?.optionValues["sessionSpawning"] == .bool(false))
        #expect(start.handlerParams["launchOverrides"]?["sessionSpawning"] == .bool(false))
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        #expect(makeStore(hub, persistence: storage).advancedValues.isEmpty)
        await hub.shutDown()
    }

    @Test func clearingAnExplicitlyOffBooleanOverrideOmitsItFromPreviewAndStart() async throws {
        let hub = try LaunchHub()
        await hub.connect()
        let storage = InMemoryPersistence()
        let store = makeStore(hub, persistence: storage)
        await store.setCwd("/one", refresh: false)
        store.setPrompt("work")
        hub.reply(try await hub.request("evener/launch/resolve"), "{}")
        try await store.setAdvancedOption(sessionSpawning, from: nil, to: .bool(false), in: store.advancedScope)
        try await store.setAdvancedOption(sessionSpawning, from: .bool(false), to: nil, in: store.advancedScope)
        #expect(store.advancedValues.isEmpty)
        let reopened = makeStore(hub, persistence: storage)
        #expect(reopened.advancedValues.isEmpty)

        let preview = Task { try await reopened.previewLaunchOptions() }
        let resolve = try await hub.request("evener/launch/resolve")
        #expect(try resolve.params(as: LaunchConfigResolveParams.self).launchOverrides == nil)
        #expect(resolve.handlerParams["launchOverrides"] == nil)
        hub.reply(resolve, "{}")
        _ = try await preview.value

        let starting = Task { await reopened.start() }
        let start = try await hub.request("thread/start")
        #expect(start.handlerParams["launchOverrides"] == nil)
        hub.reply(start, startedThread())
        #expect(createdRef(await starting.value) != nil)
        await hub.shutDown()
    }
}
