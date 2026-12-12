import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The partial-delete demo: its tree has one ended child to remove and one
/// live child to keep, so the confirmation can show what was skipped.
@Suite(.timeLimit(.minutes(1)))
struct DemoPartialDeleteTests {
    private func location(_ ref: String, in h: DemoHarness) async throws -> NavigationSessionLocation? {
        let key = NavigationResourceKey.location(ref: ref)
        let response = try await h.client.call(.evenerNavigationRead, key.readParams())
        guard case .snapshot(_, let graph) = try NavigationCodec.decode(key, response) else { return nil }
        return NavigationCodec.location(graph)
    }

    @Test func theTreeDeleteRemovesTheEndedChildAndKeepsTheSkippedTargets() async throws {
        let h = try await DemoHarness(.partialDelete)
        let result = try await h.client.call(
            .evenerSessionDelete, SessionDeleteParams(ref: "local:partial-parent", includeChildren: true))

        #expect(result.deleted == ["partial-ended-child"])
        #expect(result.skipped.count == 2)
        #expect(result.skipped.first?.id == "partial-live-child")
        #expect(result.skipped.first?.reason == "resumed live")
        #expect(result.skipped.first?.kind == "live")
        #expect(result.skipped.last?.id == "partial-parent")
        #expect(result.skipped.last?.reason == "a child target was not removed")

        let parentLocation = try await location("local:partial-parent", in: h)
        let parent = try #require(parentLocation?.session)
        #expect(!parent.live)
        #expect(parent.deletesChildren)
    }

    @Test func theParentsRowSaysItsDeleteRemovesItsChildren() async throws {
        let h = try await DemoHarness(.partialDelete)
        let parentLocation = try await location("local:partial-parent", in: h)
        let row = try #require(parentLocation?.session)

        #expect(row.deletesChildren)
        #expect(!row.live)
    }
}
