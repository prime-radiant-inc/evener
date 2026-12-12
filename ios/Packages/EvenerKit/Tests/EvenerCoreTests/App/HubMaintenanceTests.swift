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
        await updates.install(restart: false)
        let installed = try #require(updates.check)
        #expect(installed.currentVersion == initial.currentVersion)
        #expect(installed.restartPending)
        #expect(!updates.canInstall)
        await updates.restart()
        let running = try #require(updates.check)
        #expect(running.startedAt != initial.startedAt)
        #expect(running.currentCommit == initial.latestCommit)
        #expect(!running.restartPending)
        await updates.restart()
        #expect(updates.check?.currentCommit == running.currentCommit)
        #expect(updates.check?.startedAt != running.startedAt)
        #expect(updates.phase == .ready)
    }

    @Test func lostInstallationReceiptRechecksTheChannelWithoutSendingAnotherMutation() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "release") }
        await server.answer("evener/update/check", #"{"channel":"release","applicable":true,"restartSupported":true,"installAvailable":true}"#)
        await read.value
        let install = Task { await updates.install(restart: true) }
        let sent = try await server.request("evener/upgrade").params(as: UpgradeParams.self)
        #expect(sent.requested == "release")
        try await server.reconnect()
        await server.answer("evener/update/check", #"{"channel":"release","restartSupported":true,"restartPending":true}"#)
        await install.value
        try await settled("installed build is reconciled") { updates.check?.restartPending == true }
        #expect(server.sentCount("evener/upgrade") == 1)
        #expect(server.sentCount("evener/hub/restart") == 0)
        await server.shutDown()
    }

    @Test func aFailedChannelReadRetainsLocalRestartAndRejectsInstallation() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "snapshot") }
        await server.answer("evener/update/check", #"{"channel":"snapshot","checkError":"unreachable","restartSupported":true,"onDiskCommit":"abc1234","applicable":true}"#)
        await read.value
        #expect(updates.canRestart)
        #expect(!updates.canInstall)
        await updates.install(restart: true)
        #expect(server.sentCount("evener/upgrade") == 0)
        await server.shutDown()
    }

    @Test func onlyTheFloorHubUsesTheDocumentedCombinedUpdateAction() async throws {
        let server = try LaunchHub()
        await server.connect()
        let updates = HubUpdates(session: server.session)
        let read = Task { await updates.refresh(channel: "snapshot") }
        await server.answer("evener/update/check", #"{"channel":"snapshot","applicable":true,"updateAvailable":true}"#)
        await read.value
        try #require(updates.canInstall)
        #expect(!updates.canRestart)
        await updates.install(restart: false)
        let update = Task { await updates.install(restart: true) }
        let request = await server.request("evener/update/apply")
        #expect(try request.params(as: UpdateApplyParams.self).channel == "snapshot")
        server.reply(request, #"{"restarting":false}"#)
        await server.answer("evener/update/check", #"{"channel":"snapshot","applicable":true,"updateAvailable":true,"restartSupported":false}"#)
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
