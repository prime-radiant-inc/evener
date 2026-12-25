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

    @Test func aFailedHarnessGenerationNamesItselfInARead() {
        var failed = read(harness: "codex")
        failed.thread.status = ThreadStatus(type: ThreadStatusValue.systemError)
        failed.thread.evener.failure = ThreadFailure(title: "This harness could not restore its session.")
        let model = K.hydrate(failed).model
        #expect(model.failureTitle == "This harness could not restore its session.")
        // The notice beside the disabled composer shows only while the
        // thread rests on the system error that failed the generation.
        #expect(model.harnessFailedTitle == "This harness could not restore its session.")

        var resting = read(harness: "codex")
        resting.thread.evener.failure = ThreadFailure(title: "waited out")
        let held = K.hydrate(resting).model
        #expect(held.failureTitle == "waited out")
        #expect(held.harnessFailedTitle == nil)
    }

    /// A native session resting on an ordinary failed turn carries the same
    /// envelope title. Its transcript shows that failure, and no harness has
    /// failed.
    @Test(arguments: ["", "evener"])
    func aNativeSessionsFailedTurnIsNotAHarnessFailure(harness: String) {
        var failed = read(harness: harness)
        failed.thread.status = ThreadStatus(type: ThreadStatusValue.systemError)
        failed.thread.evener.failure = ThreadFailure(title: "FAILURE-TITLE-MARKER")
        let model = K.hydrate(failed).model
        #expect(model.failureTitle == "FAILURE-TITLE-MARKER")
        #expect(model.harnessFailedTitle == nil)
    }

    @Test func aFreshReadWithoutAFailureClearsTheHeldTitle() {
        var failed = read(harness: "codex")
        failed.thread.status = ThreadStatus(type: ThreadStatusValue.systemError)
        failed.thread.evener.failure = ThreadFailure(title: "This harness could not restore its session.")
        var state = K.hydrate(failed)
        #expect(state.model.harnessFailedTitle != nil)
        // A read without the title means the serving owner no longer
        // reports a failed generation: fresh-authoritative with the
        // harness identity, never carried over by the merge.
        state = state.reading(read(harness: "codex"))
        #expect(state.model.failureTitle.isEmpty)
        #expect(state.model.harnessFailedTitle == nil)
    }

    @Test func aReadCarriesTheHarnessFailureAndALaterReadClearsIt() {
        var failed = read(harness: "codex")
        let diagnostic = HarnessDiagnostic(id: "diag-thread", headline: "HEADLINE-MARKER", nextStep: "NEXT-MARKER")
        failed.thread.evener.harnessFailure = diagnostic
        failed.thread.evener.harnessFailureText = "TEXT-MARKER"
        var state = K.hydrate(failed)
        #expect(state.model.harnessFailure == diagnostic)
        #expect(state.model.harnessFailureText == "TEXT-MARKER")
        // Snapshot-only: no notification carries the diagnostic, so a read
        // without it clears both, never carried over by the merge.
        state = state.reading(read(harness: "codex"))
        #expect(state.model.harnessFailure == nil)
        #expect(state.model.harnessFailureText.isEmpty)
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

    @Test func savedSharedNotesStayReadOnlyUntilResumed() {
        var archived = read(harness: "codex", resumeRequired: true)
        archived.thread.evener.capabilities.sharedNotes = true
        let archivedModel = K.hydrate(archived).model
        #expect(archivedModel.capabilities.sharedNotes)
        #expect(!archivedModel.canEditSharedNotes)

        var live = read(harness: "codex", resumeRequired: false)
        live.thread.evener.capabilities.sharedNotes = true
        #expect(K.hydrate(live).model.canEditSharedNotes)

        var historyOnly = read(harness: "codex", resumeRequired: false)
        historyOnly.thread.status = ThreadStatus(type: ThreadStatusValue.systemError)
        historyOnly.thread.evener.capabilities.sharedNotes = true
        #expect(K.hydrate(historyOnly).model.canEditSharedNotes)

        var plain = read(harness: "codex", resumeRequired: false)
        plain.thread.evener.capabilities.sharedNotes = false
        #expect(!K.hydrate(plain).model.canEditSharedNotes)
    }
}
