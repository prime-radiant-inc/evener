import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// The harness permission choices a session waits on, answered through
// evener/acp/permission/resolve: the same one-decision-at-a-time and
// reread-after contract the native sandbox approvals follow
// (mobile-native/src/session/ACPPermissionDock.tsx's decide and the web's
// ACPPermissionCard).

private let pendingPermission = ACPPermission(
    requestId: "req-1",
    title: "Run the build?",
    options: [
        ACPPermissionOption(optionId: "allow_once", name: "Allow once", kind: "allow_once"),
        ACPPermissionOption(optionId: "allow_always", name: "Always allow", kind: "allow_always"),
    ]
)

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct AcpPermissionStoreTests {
    let connection = FakeHubConnection()
    let source = FakeThreadSource()

    init() {
        var model = threadModel(status: ThreadStatusValue.active)
        model.pendingAcpPermissions = [pendingPermission]
        source.thread = model
    }

    private func store() -> AcpPermissionStore {
        AcpPermissionStore(ref: testTarget.ref, source: source, transport: connection)
    }

    @Test func sendsTheChosenOptionOnceThenRereads() async throws {
        let reply = Gate()
        connection.on(.evenerAcpPermissionResolve) { _ in
            await reply.wait()
            return EmptyResponse()
        }
        let permissions = store()
        let first = Task { await permissions.resolve(pendingPermission, optionId: "allow_once") }
        #expect(await settled { reply.arrivals == 1 })
        #expect(permissions.inFlight == "req-1")
        await permissions.resolve(pendingPermission, optionId: "allow_always")
        await permissions.refresh()
        #expect(source.rereads == 0)
        reply.open()
        await first.value
        #expect(source.rereads == 1)
        #expect(permissions.inFlight == nil)
        #expect(!permissions.unconfirmed)
        #expect(
            try connection.params(of: .evenerAcpPermissionResolve)
                == [ACPPermissionResolveParams(ref: testTarget.ref, requestId: "req-1", optionId: "allow_once")])
    }

    @Test func anAcknowledgedCardHidesUntilAReadAfterTheDecisionStillListsIt() async throws {
        connection.on(.evenerAcpPermissionResolve) { _ in EmptyResponse() }
        let reread = Gate()
        source.onReread = { await reread.wait() }
        let permissions = store()
        let decision = Task { await permissions.resolve(pendingPermission, optionId: "allow_once") }
        #expect(await settled { reread.arrivals == 1 })
        // Acknowledged: hidden while the read that can confirm it runs.
        #expect(permissions.pending.isEmpty)
        reread.open()
        await decision.value
        // The read after the decision still lists it: the hub is the truth.
        #expect(permissions.pending == [pendingPermission])
    }

    @Test func anAcknowledgedCardTheRereadDropsStaysGone() async throws {
        connection.on(.evenerAcpPermissionResolve) { _ in EmptyResponse() }
        source.onReread = { [source] in source.thread?.pendingAcpPermissions = [] }
        let permissions = store()
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        #expect(permissions.pending.isEmpty)
        #expect(!permissions.unconfirmed)
    }

    @Test func refusesAChangedStaleOrDisposedCardBeforeSending() async {
        connection.on(.evenerAcpPermissionResolve) { _ in EmptyResponse() }
        let permissions = store()
        var changed = pendingPermission
        changed.title = "Run the tests?"
        source.thread?.pendingAcpPermissions = [changed]
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        source.thread?.pendingAcpPermissions = []
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        source.thread?.pendingAcpPermissions = [pendingPermission]
        source.thread?.ref = "local:other"
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        source.thread?.ref = testTarget.ref
        permissions.dispose()
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        #expect(connection.calls.isEmpty)
    }

    @Test func aFailureIsUnconfirmedAndANewPressTriesAgain() async {
        connection.handlers["evener/acp/permission/resolve"] = { _ in throw HubConnectionError.connectionLost }
        let permissions = store()
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        #expect(permissions.unconfirmed)
        #expect(permissions.inFlight == nil)
        #expect(source.rereads == 0)
        await permissions.resolve(pendingPermission, optionId: "allow_always")
        #expect(connection.calls.count == 2)
    }

    @Test func aFailedRereadStaysUnconfirmedUntilARereadSucceeds() async {
        connection.on(.evenerAcpPermissionResolve) { _ in EmptyResponse() }
        source.failure = HubConnectionError.timedOut
        let permissions = store()
        await permissions.resolve(pendingPermission, optionId: "allow_once")
        #expect(permissions.unconfirmed)
        #expect(!permissions.refreshing)
        await permissions.refresh()
        #expect(permissions.unconfirmed)
        source.failure = nil
        await permissions.refresh()
        #expect(!permissions.unconfirmed)
    }

    @Test(arguments: [true, false])
    func aDecisionAnsweredAfterDisposalChangesNothing(succeeds: Bool) async {
        let reply = Gate()
        connection.on(.evenerAcpPermissionResolve) { _ in
            await reply.wait()
            if !succeeds { throw HubConnectionError.connectionLost }
            return EmptyResponse()
        }
        let permissions = store()
        let decision = Task { await permissions.resolve(pendingPermission, optionId: "allow_once") }
        #expect(await settled { reply.arrivals == 1 })
        permissions.dispose()
        reply.open()
        await decision.value
        await permissions.refresh()
        #expect(source.rereads == 0)
        #expect(permissions.inFlight == "req-1")
        #expect(!permissions.unconfirmed)
    }

    @Test(arguments: [true, false])
    func aRereadAnsweredAfterDisposalChangesNothing(succeeds: Bool) async {
        connection.on(.evenerAcpPermissionResolve) { _ in EmptyResponse() }
        let reread = Gate()
        source.onReread = { await reread.wait() }
        source.failure = succeeds ? nil : HubConnectionError.timedOut
        let permissions = store()
        let decision = Task { await permissions.resolve(pendingPermission, optionId: "allow_once") }
        #expect(await settled { reread.arrivals == 1 })
        permissions.dispose()
        reread.open()
        await decision.value
        #expect(permissions.refreshing)
        #expect(!permissions.unconfirmed)
        #expect(permissions.pending.isEmpty)
    }
}
