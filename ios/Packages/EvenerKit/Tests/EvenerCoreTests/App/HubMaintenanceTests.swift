import AppWireTypes
@testable import EvenerCore
import Foundation
import Testing

@MainActor
struct HubMaintenanceTests {
    @Test func installAndRestartEstablishTheNewProcessEvenAtTheSameVersion() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let updates = hub.updates
        await updates.refresh(channel: "snapshot")
        let initial = try #require(updates.check)
        #expect(initial.installAvailable)
        #expect(updates.nextAction == .installAndRestart)
        await updates.install(restart: false)
        let installed = try #require(updates.check)
        #expect(installed.currentVersion == initial.currentVersion)
        #expect(installed.restartPending)
        #expect(updates.nextAction == .restart)
        #expect(!updates.canInstall)
        await updates.restart()
        let running = try #require(updates.check)
        #expect(running.startedAt != initial.startedAt)
        #expect(running.currentCommit == initial.latestCommit)
        #expect(!running.restartPending)
        #expect(updates.nextAction == .check)
        await updates.restart()
        #expect(updates.check?.currentCommit == running.currentCommit)
        #expect(updates.check?.startedAt != running.startedAt)
        #expect(updates.phase == .ready)
    }

    @Test func aPendingBuildTakesPriorityOverADifferentOfferUntilTheProcessChanges() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let offer = #"{"channel":"release","applicable":true,"restartSupported":true,"restartPending":true,"installAvailable":true,"onDiskCommit":"abc1234","latestCommit":"def5678","startedAt":"first"}"#
        let read = Task { await updates.refresh() }
        try await server.answer("evener/update/check", offer)
        await read.value
        #expect(updates.nextAction == .restart)
        #expect(updates.canInstall)
        let restart = Task { await updates.restart() }
        try await server.answer("evener/hub/restart", #"{"restarting":true,"incarnation":"first"}"#)
        try await settled("waiting for the next health check") { server.clock.hasSleeper(until: .seconds(1)) }
        server.clock.advance(by: .seconds(31))
        await restart.value
        #expect(updates.phase == .restartUnconfirmed)
        #expect(updates.nextAction == .check)
        #expect(!updates.canRestart && !updates.canInstall)

        let uncertain = Task { await updates.refresh() }
        try await server.answer("evener/update/check", #"{"channel":"release","restartSupported":true,"restartPending":true}"#)
        await uncertain.value
        #expect(updates.phase == .restartUnconfirmed)
        #expect(updates.nextAction == .check)

        let same = Task { await updates.refresh() }
        try await server.answer("evener/update/check", offer)
        await same.value
        #expect(updates.phase == .restartUnconfirmed)
        #expect(updates.nextAction == .restart)
        #expect(updates.canRestart)
        let new = Task { await updates.refresh() }
        try await server.answer("evener/update/check", #"{"channel":"release","applicable":true,"restartSupported":false,"installAvailable":true,"startedAt":"second"}"#)
        await new.value
        #expect(updates.nextAction == .install)
        #expect(server.sentCount("evener/upgrade") == 0)
        #expect(server.sentCount("evener/hub/restart") == 1)
        await server.shutDown()
    }

    @Test(arguments: [OperationState.running, .complete])
    func selectingAHostShowsRunningWorkOrReviewsJustThatHost(_ state: OperationState) async throws {
        let name = state == .running ? "birch" : "elm"
        let host = HostRow(name: name, generation: 2, incarnationId: "one")
        let record = OperationRecord(id: "existing", host: name, generation: 2, incarnationId: "one", kind: "deploy", state: state)
        let page = HostOperationsResponse(operations: [record], generation: 2, incarnationId: "one")
        let server = try LaunchHub(auto: [
            "evener/host/operations": String(decoding: try JSONEncoder().encode(page), as: UTF8.self),
            "evener/host/plan": #"{"outcome":"planned","plan":{"host":"\#(name)","generation":2},"token":"review"}"#,
            "evener/host/deploy": #"{"id":"unexpected","state":"pending"}"#
        ])
        await server.connect()
        let review = HostUpdateReview(session: server.session)
        review.operations = try await server.session.hostOperations(for: host, tracking: nil)
        try await review.select(host)
        let frames = try #require(server.newestSocket).sentFrames.compactMap(SentFrame.init)
        let planned = try frames.filter { $0.method == "evener/host/plan" }.map { try $0.params(as: HostPlanParams.self).name }
        if state == .running {
            #expect(review.activeOperation == record)
            #expect(review.plan == nil)
            #expect(planned.isEmpty)
        } else {
            #expect(review.activeOperation == nil)
            #expect(review.plan?.host == name)
            #expect(planned == [name])
        }
        #expect(!frames.contains { $0.method == "evener/host/deploy" })
        await server.shutDown()
    }

    @Test func onlyTheSelectedHostCanConsumeItsReviewedPlan() async throws {
        let server = try LaunchHub(auto: [
            "evener/host/list": #"{"hosts":[{"name":"birch","generation":2,"incarnationId":"one"},{"name":"elm","generation":2,"incarnationId":"two"}]}"#,
            "evener/host/operations": #"{"generation":2,"incarnationId":"one","operations":[{"id":"receipt","host":"birch","generation":2,"incarnationId":"one","kind":"deploy","state":"complete"}]}"#
        ])
        await server.connect()
        let inventory = HostInventoryState()
        try await inventory.load(from: server.session)
        let review = HostUpdateReview(session: server.session)
        let host = try #require(inventory.rows.first { $0.name == "birch" })
        let other = try #require(inventory.rows.first { $0.name == "elm" })
        #expect(server.sentCount("evener/host/plan") == 0)
        let start = Task { try await review.select(other) }
        let first = try await server.request("evener/host/plan")
        #expect(try first.params(as: HostPlanParams.self).name == other.name)
        server.reply(first, #"{"outcome":"planned","plan":{"host":"elm","generation":2},"token":"first"}"#)
        try await start.value
        review.cancel()
        #expect(review.plan == nil)
        await #expect(throws: HostSettingsError.self) { try await review.deploy(to: other, inventory: inventory) }

        let next = Task { try await review.select(host) }
        let second = try await server.request("evener/host/plan")
        #expect(try second.params(as: HostPlanParams.self).name == host.name)
        server.reply(second, #"{"outcome":"planned","plan":{"host":"birch","generation":2,"restartFollows":true},"token":"second"}"#)
        try await next.value
        #expect(review.plan?.restartFollows == true)
        var replacement = host
        replacement.incarnationId = "two"
        await #expect(throws: HostSettingsError.self) { try await review.deploy(to: replacement, inventory: inventory) }
        #expect(server.sentCount("evener/host/deploy") == 0)
        let deploy = Task { try await review.deploy(to: host, inventory: inventory) }
        let request = try await server.request("evener/host/deploy")
        let sent = try request.params(as: HostDeployParams.self)
        #expect(sent.name == host.name && sent.token == "second" && !sent.operationId.isEmpty)
        server.reply(request, #"{"id":"receipt","clientOperationId":"\#(sent.operationId)","state":"pending"}"#)
        #expect(try await deploy.value == "receipt")
        #expect(review.plan == nil)
        let pending = try #require(inventory.receipt(for: host))
        #expect(pending.id == "receipt" && pending.clientOperationId == sent.operationId && pending.state == .pending)
        #expect(inventory.receipt(for: other) == nil)
        #expect(inventory.receipt(for: replacement) == nil)

        try await inventory.load(from: server.session)
        let completed = try #require(inventory.receipt(for: host))
        #expect(completed.id == pending.id && completed.state == .complete)
        try await inventory.load(from: server.session)
        let frames = try #require(server.newestSocket).sentFrames.compactMap(SentFrame.init)
        let reads = try frames.filter { $0.method == "evener/host/operations" }.map { try $0.params(as: HostOperationsParams.self) }
        #expect(reads.map(\.name) == [host.name, host.name])
        #expect(reads.map(\.latest) == [false, true])
        #expect(server.sentCount("evener/host/deploy") == 1)
        await server.shutDown()
    }

    @Test func anExpiredReviewRequiresANewSelection() async throws {
        let server = try LaunchHub()
        await server.connect()
        let review = HostUpdateReview(session: server.session)
        let host = HostRow(name: "elm", generation: 1, incarnationId: "one")
        let select = Task { try await review.select(host) }
        try await server.answer("evener/host/plan", #"{"outcome":"planned","plan":{"host":"elm","generation":1},"token":"one"}"#)
        try await select.value
        let inventory = HostInventoryState()
        let deploy = Task { try await review.deploy(to: host, inventory: inventory) }
        server.fail(try await server.request("evener/host/deploy"), code: -32013, data: #"{"evenerErrorInfo":"token-expired"}"#)
        await #expect(throws: (any Error).self) { try await deploy.value }
        #expect(inventory.receipt(for: host) == nil)
        #expect(review.plan == nil)
        #expect(server.sentCount("evener/host/plan") == 1)
        #expect(server.sentCount("evener/host/deploy") == 1)
        await server.shutDown()
    }

    @Test func onlyLiveOperationsHoldUpANewHostReview() {
        #expect(OperationRecord(state: .pending).inProgress)
        #expect(OperationRecord(state: .running).inProgress)
        #expect(!OperationRecord(state: .orphanUnverified).inProgress)
        #expect(!OperationRecord(state: .interrupted).inProgress)
        #expect(!OperationRecord(state: .failed).inProgress)
        #expect(!OperationRecord(state: .complete).inProgress)
    }

    @Test func aRefusalOrRepairCannotLeaveADeployablePlan() async throws {
        let server = try LaunchHub()
        await server.connect()
        let review = HostUpdateReview(session: server.session)
        var host = HostRow(name: "elm", generation: 1, incarnationId: "one")
        let select = Task { try await review.select(host) }
        try await server.answer("evener/host/plan", #"{"outcome":"no-token","diagnostic":{"summary":"blocked"}}"#)
        await #expect(throws: (any Error).self) { try await select.value }
        #expect(review.plan == nil)
        host.openRemnantId = "repair"
        await #expect(throws: HostSettingsError.self) { try await review.select(host) }
        #expect(server.sentCount("evener/host/plan") == 1)
        #expect(server.sentCount("evener/host/deploy") == 0)
        await server.shutDown()
    }

    @Test func lostInstallationReceiptRechecksTheChannelWithoutSendingAnotherMutation() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "release") }
        try await server.answer("evener/update/check", #"{"channel":"release","applicable":true,"restartSupported":true,"installAvailable":true,"latestTag":"v1.0.0","latestCommit":"abc1234"}"#)
        await read.value
        #expect(updates.check?.latestCommit == "abc1234")
        let install = Task { await updates.install(restart: true) }
        let sent = try await server.request("evener/upgrade").params(as: UpgradeParams.self)
        #expect(sent.requested == "release")
        try await server.reconnect()
        try await server.answer("evener/update/check", #"{"channel":"release","restartSupported":true,"restartPending":true,"latestTag":"v1.0.1","onDiskCommit":"def5678"}"#)
        await install.value
        try await settled("installed build is reconciled") { updates.check?.restartPending == true }
        #expect(updates.check?.onDiskCommit == "def5678")
        #expect(server.sentCount("evener/upgrade") == 1)
        #expect(server.sentCount("evener/hub/restart") == 0)
        await server.shutDown()
    }

    @Test func aFailedChannelReadRetainsLocalRestartAndRejectsInstallation() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "snapshot") }
        try await server.answer("evener/update/check", #"{"channel":"snapshot","checkError":"unreachable","restartSupported":true,"onDiskCommit":"abc1234","applicable":true}"#)
        await read.value
        #expect(updates.canRestart)
        #expect(!updates.canInstall)
        #expect(updates.nextAction == .check)
        await updates.install(restart: true)
        #expect(server.sentCount("evener/upgrade") == 0)
        await server.shutDown()
    }

    @Test func onlyTheFloorHubUsesTheDocumentedCombinedUpdateAction() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "snapshot") }
        try await server.answer("evener/update/check", #"{"channel":"snapshot","applicable":true,"updateAvailable":true}"#)
        await read.value
        try #require(updates.canInstall)
        #expect(!updates.canRestart)
        #expect(updates.nextAction == .installAndRestart)
        await updates.install(restart: false)
        let update = Task { await updates.install(restart: true) }
        let request = try await server.request("evener/update/apply")
        #expect(try request.params(as: UpdateApplyParams.self).channel == "snapshot")
        server.reply(request, #"{"restarting":false}"#)
        try await server.answer("evener/update/check", #"{"channel":"snapshot","applicable":true,"updateAvailable":true,"restartSupported":false}"#)
        await update.value
        #expect(!updates.canInstall)
        #expect(server.sentCount("evener/upgrade") == 0)
        #expect(server.sentCount("evener/hub/restart") == 0)
        await server.shutDown()
    }

    @Test func retirementUsesTheListedIncarnationAndShowsARefusedClaimsBlockers() async throws {
        let (_, hub) = try await AppHarness.exploring(.busy)
        let residents = ResidentDaemons(hub: hub)
        await residents.refresh()
        let rows = try #require(residents.inventory).daemons
        let active = try #require(rows.first { !($0.lifecycle?.blockers.isEmpty ?? true) && $0.canRetire })
        await residents.retire(active.identity)
        #expect(residents.receipt(for: active.identity)?.accepted == false)
        #expect(residents.receipt(for: active.identity)?.lifecycle.blockers.isEmpty == false)
        let idle = try #require(rows.first { $0.lifecycle?.blockers.isEmpty == true && $0.canRetire })
        var stale = idle.identity
        stale.generation += "-previous"
        await residents.retire(stale)
        #expect(residents.row(idle.identity) != nil)
        await #expect(throws: (any Error).self) {
            try await hub.session.call(.evenerThreadForceStop, ThreadForceStopParams(ref: idle.identity.ref, expectedDaemon: stale))
        }
        await residents.refresh()
        #expect(residents.row(idle.identity) != nil)
        await residents.retire(idle.identity)
        #expect(residents.row(idle.identity) == nil)
        #expect(residents.row(active.identity) != nil)
        await residents.forceStop(active.identity)
        #expect(residents.row(active.identity) == nil)
    }
}
