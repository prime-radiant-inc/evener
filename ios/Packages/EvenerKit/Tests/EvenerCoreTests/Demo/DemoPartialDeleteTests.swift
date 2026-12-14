import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The partial-delete demo: its tree has two ended children whose cleanup
/// differs, one scripted to fail, so the confirmation can show what was
/// skipped.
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
        #expect(result.skipped.map(\.id) == ["partial-cleanup-child", "partial-parent"])
        #expect(result.skipped.map(\.reason) == ["simulated cleanup failure", "a child target was not removed"])
        #expect(result.skipped.allSatisfy { $0.kind.isEmpty })

        let parentLocation = try await location("local:partial-parent", in: h)
        let parent = try #require(parentLocation?.session)
        #expect(!parent.live)
        #expect(parent.deletesChildren)

        let cleanupLocation = try await location("local:partial-cleanup-child", in: h)
        let cleanup = try #require(cleanupLocation?.session)
        #expect(!cleanup.live)
    }

    @Test func theParentsRowSaysItsDeleteRemovesItsChildren() async throws {
        let h = try await DemoHarness(.partialDelete)
        let parentLocation = try await location("local:partial-parent", in: h)
        let row = try #require(parentLocation?.session)

        #expect(row.deletesChildren)
        #expect(!row.live)
    }
}
