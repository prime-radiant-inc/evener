import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@MainActor
struct DelegateConversationIdentityTests {
    @Test(arguments: ["fork", "subagent"])
    func aThreadParentAloneDoesNotMakeAForkADelegate(kind: String) async throws {
        let ref = "local:child"
        let parent = "local:parent"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.parentRef = parent
        history.thread.evener.kind = kind
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self)
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        try await settled("the thread read lands") { handle.scope.thread.model?.kind == kind }
        #expect(handle.scope.delegateIdentity?.parentRef == (kind == "subagent" ? parent : nil))
        await wire.close()
    }

    @Test(arguments: [false, true])
    func aDirectReadUsesTheOwningParentEvenWhenAChildIsNested(nested: Bool) async throws {
        let root = SessionActivityAncestor(ref: "local:root", sessionId: "root", title: "fixture-root-title")
        let branch = SessionActivityAncestor(ref: "local:branch", sessionId: "branch", delegateId: "branch-id",
                                             delegateName: "branch-alias", title: "fixture-branch-title")
        let parent = nested ? branch : root
        let ref = "local:child"
        var history = Kit.read([])
        history.thread.evener.ref = ref
        history.thread.evener.parentRef = parent.ref
        history.thread.name = "fixture-conversation-title"
        let activity = SessionActivitySummary(context: SessionActivityContext(
            ref: ref, sessionId: imageSessionId(of: history.thread), rootRef: root.ref, parentRef: parent.ref,
            delegateId: "child-id", delegateName: "child-alias", ancestors: nested ? [root, branch] : [root],
            ancestryKnown: true, epoch: "fixture-epoch", availability: "live"), scope: .session)
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
            WireMethod.evenerThreadActivityRead.name: String(decoding: try JSONEncoder().encode(activity), as: UTF8.self),
        ])
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        try await wire.connect()
        let handle = hub.open(ref)
        defer { handle.release() }
        let scope = handle.scope
        try await settled("identity and thread are both available") { scope.delegateIdentity?.alias != nil }
        #expect(scope.delegateIdentity?.alias == activity.context.delegateName)
        #expect(scope.delegateIdentity?.parentRef == parent.ref)
        #expect(scope.delegateIdentity?.parentName == parent.title)
        #expect(scope.title == history.thread.name)
        await wire.close()
    }
}
