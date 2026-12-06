import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The harness identity and the harness's pending permission choices, as
/// reads and the permissions-changed frame carry them into the model
/// (appwire-client's threadFields and the reducer's
/// evener/acp/permissions/changed case).
struct AcpProjectionTests {
    typealias K = Kit

    private func permission(
        _ requestId: String, options: [ACPPermissionOption] = []
    ) -> ACPPermission {
        ACPPermission(requestId: requestId, title: "Approve \(requestId)", options: options)
    }

    private func read(
        harness: String = "codex", resumeRequired: Bool = false, permissions: [ACPPermission] = []
    ) -> ThreadHistoryReadResponse {
        var response = K.read([])
        response.thread.evener.harness = harness
        response.thread.evener.resumeRequired = resumeRequired
        response.thread.evener.pendingAcpPermissions = permissions
        return response
    }

    @Test func aReadProjectsTheHarnessIdentityAndItsPendingPermissions() {
        let card = permission(
            "req-1",
            options: [ACPPermissionOption(optionId: "allow_once", name: "Allow once", kind: "allow_once")])
        let model = K.hydrate(read(permissions: [card])).model
        #expect(model.harness == "codex")
        #expect(model.hasForeignHarness)
        #expect(model.pendingAcpPermissions == [card])
    }

    @Test func onlyAForeignHarnessNeedsAReconnect() {
        #expect(K.hydrate(read(harness: "codex", resumeRequired: true)).model.needsHarnessReconnect)
        #expect(!K.hydrate(read(harness: "codex")).model.needsHarnessReconnect)
        // "evener" is the native runtime's own value; an omitted harness is a
        // native session.
        #expect(!K.hydrate(read(harness: "evener", resumeRequired: true)).model.needsHarnessReconnect)
        #expect(!K.hydrate(read(harness: "", resumeRequired: true)).model.needsHarnessReconnect)
        #expect(!K.hydrate(read(harness: "evener")).model.hasForeignHarness)
        #expect(!K.hydrate(read(harness: "")).model.hasForeignHarness)
    }

    @Test func permissionsChangedReplacesTheWholeSetAndStampsLiveness() {
        let model = K.hydrate(read(permissions: [permission("req-1")]))
        let frame = ThreadNotification.acpPermissionsChanged(
            ACPPermissionsChangedParams(ref: K.ref, threadId: K.threadId, permissions: [permission("req-2")]))
        let updated = model.applying(frame, now: K.instant(2000))
        #expect(updated.model.pendingAcpPermissions.map(\.requestId) == ["req-2"])
        #expect(updated.model.lastFrameAt == K.instant(2000))
        let cleared = updated.applying(
            .acpPermissionsChanged(ACPPermissionsChangedParams(ref: K.ref, threadId: K.threadId)), now: K.instant(3000))
        #expect(cleared.model.pendingAcpPermissions.isEmpty)
        #expect(cleared.model.lastFrameAt == K.instant(3000))
    }

    @Test func permissionsChangedForAnotherThreadChangesNothing() {
        let model = K.hydrate(read(permissions: [permission("req-1")]))
        let elsewhere = ThreadNotification.acpPermissionsChanged(
            ACPPermissionsChangedParams(ref: "ref_other", threadId: "thr_other", permissions: [permission("req-2")]))
        #expect(model.applying(elsewhere).model.pendingAcpPermissions.map(\.requestId) == ["req-1"])
        let byThread = ThreadNotification.acpPermissionsChanged(
            ACPPermissionsChangedParams(threadId: "thr_other", permissions: [permission("req-2")]))
        #expect(model.applying(byThread).model.pendingAcpPermissions.map(\.requestId) == ["req-1"])
    }

    @Test func permissionsChangedDoesNotTouchTheTranscript() {
        let frame = ThreadNotification.acpPermissionsChanged(
            ACPPermissionsChangedParams(ref: K.ref, threadId: K.threadId, permissions: [permission("req-1")]))
        #expect(!frame.touchesTranscript)
    }
}
