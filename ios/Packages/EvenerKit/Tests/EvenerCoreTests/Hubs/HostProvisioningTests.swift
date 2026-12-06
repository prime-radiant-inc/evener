import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
struct HostProvisioningTests {
    let host = HostRow(name: "builder", generation: 12, incarnationId: "current", attached: true)
    let provider = ProvisionPlanItem(id: "provider:lab", category: .providers, action: .conflict, defaultSelected: true,
                                     canSelect: true, canOverwrite: true)
    let key = ProvisionPlanItem(id: "credential:lab", category: .credentials, kind: "credential-json", action: .add,
                                defaultSelected: true, canSelect: true, dependsOn: ["provider:lab"])
    let login = ProvisionPlanItem(id: "auth:lab", category: .credentials, action: .actionNeeded,
                                  dependsOn: ["provider:lab"], instanceName: "lab")

    @Test func overwritesAndCredentialTransfersRequireExplicitIndependentChoices() {
        var choice = ProvisionChoices(items: [provider, key, login])
        #expect(choice.selections.isEmpty)
        #expect(!choice.canToggle(key))
        choice.set(key, selected: true)
        #expect(choice.selections.isEmpty)
        choice.set(provider, selected: true)
        #expect(choice.selections == [ProvisionSelection(id: provider.id, overwrite: true), ProvisionSelection(id: login.id)])
        choice.set(key, selected: true)
        #expect(choice.selections.map(\.id) == [provider.id, key.id, login.id])
        choice.set(provider, selected: false)
        #expect(choice.selections.isEmpty)
        choice.set(provider, selected: true)
        #expect(!choice.contains(key))
    }

    @Test func aLostResponseResolvesOnlyFromTheIntendedControllersDurableRecordAfterReopening() async throws {
        let harness = try BoardHarness(features: #"{"hostProvisionV1":true}"#)
        try await harness.connect()
        await eventually { harness.session.isConnectionReady }
        let disk = InMemoryPersistence()
        let setup = HostProvisioning(session: harness.session, host: host, persistence: disk)
        let plan = HostProvisionPlanResponse(host: host.name, generation: host.generation, incarnationId: host.incarnationId,
            attached: true, remoteSupportsBundle: true, items: [provider, login])
        let inspecting = Task { try await setup.inspect() }
        let inspect = await harness.next(WireMethod.evenerHostProvisionPlan.name)
        #expect(try inspect?.params(as: HostProvisionPlanParams.self).name == host.name)
        harness.reply(inspect, plan)
        try await inspecting.value
        setup.choices.set(provider, selected: true)
        let running = Task { try await setup.apply() }
        let frame = try #require(await harness.next(WireMethod.evenerHostProvisionRun.name))
        let run = try frame.params(as: HostProvisionRunParams.self)
        #expect(run.name == host.name && run.generation == host.generation && run.incarnationId == host.incarnationId)
        #expect(run.selections == setup.choices.selections && !run.operationId.isEmpty)
        await harness.drop()
        await #expect(throws: (any Error).self) { try await running.value }
        try await harness.connect()
        await eventually { harness.session.isConnectionReady }
        let reopened = HostProvisioning(session: harness.session, host: host, persistence: disk)
        #expect(reopened.pending == run)
        let querying = Task { try await reopened.readReport() }
        let query = await harness.next(WireMethod.evenerHostOperations.name)
        #expect(try query?.params(as: HostOperationsParams.self).operationId == run.operationId)
        let report = ProvisionReport(updated: 1, actionNeeded: 1)
        let record = OperationRecord(id: "server-op", clientOperationId: run.operationId, host: host.name,
            generation: host.generation, incarnationId: host.incarnationId, kind: "provision", state: .complete, provision: report)
        var alien = record
        alien.incarnationId = "replaced"
        harness.reply(query, HostOperationsResponse(operations: [alien, record], generation: host.generation, incarnationId: host.incarnationId))
        try await querying.value
        #expect(reopened.record == record)
        #expect(reopened.canInspectAgain)
        await harness.close()
    }

    @Test func provisioningRequiresBothControllerAndRemoteCapabilitiesAndTheReviewedHost() async throws {
        let old = try BoardHarness()
        try await old.connect()
        await eventually { old.session.isConnectionReady }
        let unsupported = HostProvisioning(session: old.session, host: host, persistence: InMemoryPersistence())
        await #expect(throws: HostSettingsError.changed) { try await unsupported.inspect() }
        #expect(await old.sentBeforeProbe().allSatisfy { $0.method != WireMethod.evenerHostProvisionPlan.name })
        await old.close()

        let harness = try BoardHarness(features: #"{"hostProvisionV1":true}"#)
        try await harness.connect()
        await eventually { harness.session.isConnectionReady }
        let setup = HostProvisioning(session: harness.session, host: host, persistence: InMemoryPersistence())
        let plan = HostProvisionPlanResponse(host: host.name, generation: host.generation, incarnationId: host.incarnationId,
            attached: true, remoteSupportsBundle: false, items: [provider])
        let inspect = Task { try await setup.inspect() }
        harness.reply(await harness.next(WireMethod.evenerHostProvisionPlan.name), plan)
        try await inspect.value
        setup.choices.set(provider, selected: true)
        await #expect(throws: HostSettingsError.changed) { try await setup.apply() }
        let reinspect = Task { try await setup.inspect() }
        var replaced = plan
        replaced.remoteSupportsBundle = true
        replaced.incarnationId = "replacement"
        harness.reply(await harness.next(WireMethod.evenerHostProvisionPlan.name), replaced)
        await #expect(throws: HostSettingsError.changed) { try await reinspect.value }
        #expect(!setup.canApply)
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.method != WireMethod.evenerHostProvisionRun.name })
        await harness.close()
    }
}
