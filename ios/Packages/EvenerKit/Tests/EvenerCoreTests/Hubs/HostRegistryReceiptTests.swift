import AppWireTypes
import AppWire
import Foundation
import Testing
@testable import EvenerCore

struct HostRegistryReceiptTests {
    @MainActor @Test func operationHistoryReadsTheSelectedRegistrationWithItsFullIdentity() async throws {
        let host = HostRow(name: "builder", generation: 41, incarnationId: "current")
        let keep = OperationRecord(id: "current-op", host: host.name, generation: host.generation, incarnationId: host.incarnationId)
        var stale = keep
        stale.id = "stale-op"
        stale.generation -= 1
        let page = HostOperationsResponse(operations: [keep, stale], generation: host.generation, incarnationId: host.incarnationId)
        let method = WireMethod.evenerHostOperations
        let hub = scriptedHub(results: [method.name: String(decoding: try JSONEncoder().encode(page), as: UTF8.self)])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test"), dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        #expect(try await session.hostOperations(for: host, tracking: nil).map(\.id) == [keep.id])
        let socket = try #require(hub.acceptedConnections.first)
        let queries = try socket.sentFrames.compactMap(SentFrame.init).filter { $0.method == method.name }
            .map { try $0.params(as: HostOperationsParams.self) }
        #expect(queries.count == 2 && queries.contains { $0.latest })
        #expect(queries.allSatisfy { $0.name == host.name && $0.generation == host.generation && $0.incarnationId == host.incarnationId })
        await session.close()
    }

    @MainActor @Test func credentialSyncRefusesAReplacedRegistrationAndReportsIndividualProviderResults() async throws {
        let host = HostRow(name: "builder", generation: 12, incarnationId: "new", attached: true)
        let statuses = [HostCredentialPushResult(instance: "a", action: "updated"),
                        HostCredentialPushResult(instance: "b", action: "failed", reason: "revision")]
        let report = HostPushCredentialsResponse(host: host.name, results: statuses)
        let hub = scriptedHub(results: [
            WireMethod.evenerHostStatus.name: String(decoding: try JSONEncoder().encode(HostStatusResponse(host: host)), as: UTF8.self),
            WireMethod.evenerHostPushCredentials.name: String(decoding: try JSONEncoder().encode(report), as: UTF8.self)
        ])
        let session = try HubSession(hub: savedHub(), client: ClientInfo(name: "test"), dial: hub.dialer, http: RecordingHTTPClient())
        await session.start()
        await eventually { session.generation > 0 }
        var replaced = host
        replaced.incarnationId = "old"
        await #expect(throws: HostSettingsError.changed) { try await session.pushCredentials(to: replaced) }
        let accepted = try await session.pushCredentials(to: host)
        #expect(accepted.results == statuses)
        let socket = try #require(hub.acceptedConnections.first)
        let pushes = try socket.sentFrames.compactMap(SentFrame.init)
            .filter { $0.method == WireMethod.evenerHostPushCredentials.name }.map { try $0.params(as: HostPushCredentialsParams.self) }
        #expect(pushes == [HostPushCredentialsParams(host: host.name)])
        await session.close()
    }

    @Test func anAmbiguousAddKeepsTheObservedRowForHumanReview() {
        let observed = HostRow(name: "builder", generation: 17, incarnationId: "new")
        let answer = EvenerHostAddResult.hostMutationAmbiguous(.init(observedRow: observed))
        #expect(HostRegistryReceipt(answer) == .ambiguous(observed))
        let collision = EvenerHostUpdateResult.hostMutationCollisionDropped(.init(host: observed))
        #expect(HostRegistryReceipt(collision) == .collision(observed))
    }

    @Test func failedTeardownStaysInRepairForBothLiveAndRemovedHosts() {
        let failed = EvenerHostRemoveResult.hostMutationTeardownFailureRemoved(.init(
            seam: "detach", remnantId: "r1", host: RemovedRow(escalationAgeSec: 120)))
        #expect(HostRegistryReceipt(failed) == .repair(id: "r1", seam: "detach", escalated: true))
        let retry = EvenerHostTeardownRetryResult.hostTeardownRetryFailedLive(.init(
            remnantId: "r1", seam: "disconnect"))
        #expect(HostRegistryReceipt(retry) == .repair(id: "r1", seam: "disconnect", escalated: false))
        #expect(HostRegistryReceipt(EvenerHostTeardownRetryResult.hostTeardownRetryCompleteLive(.init())) == .complete)
        #expect(HostRegistryReceipt(EvenerHostTeardownRetryResult.unknown(.null)) == .unknown)
    }

    @Test func recoveryOnlyCompletesForTheNamedRemnantAndHost() {
        let answer = HostTeardownRecoverResult(outcome: "recovered-cleared", remnantId: "r1", clearedName: "builder")
        #expect(HostRegistryReceipt(answer, host: "builder", remnant: "r1") == .complete)
        #expect(HostRegistryReceipt(answer, host: "builder", remnant: "r2") == .unknown)
        #expect(HostRegistryReceipt(answer, host: "dev", remnant: "r1") == .unknown)
    }
}
