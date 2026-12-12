import AppWire
import AppWireTypes
import EvenerCore
import Testing

/// The partial-delete demo: its tree has one ended child to remove and one
/// live child to keep, so the confirmation can show what was skipped.
@Suite(.timeLimit(.minutes(1)))
struct DemoPartialDeleteTests {
    @Test func theTreeDeleteRemovesTheEndedChildBeforeTheParentAndSkipsTheLiveChild() async throws {
        let h = try await DemoHarness(.partialDelete)
        let result = try await h.client.call(
            .evenerSessionDelete, SessionDeleteParams(ref: "local:partial-parent", includeChildren: true))

        #expect(result.deleted == ["partial-ended-child", "partial-parent"])
        #expect(result.skipped.count == 1)
        #expect(result.skipped.first?.id == "partial-live-child")
        #expect(result.skipped.first?.reason == "live")
        #expect(result.skipped.first?.kind == "live")
    }

    @Test func theParentsRowSaysItsDeleteRemovesItsChildren() async throws {
        let h = try await DemoHarness(.partialDelete)
        let (_, location) = try await h.client.navigation(NavigationReadParams(
            representationVersion: 3, resource: "location", ref: "local:partial-parent", offset: 0, limit: 1))
        let row = try #require(location.entities.first).value.decode(NavigationSessionSummary.self)

        #expect(row.deletesChildren)
        #expect(!row.live)
    }
}
