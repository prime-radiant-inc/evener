import AppWireTypes
import EvenerDesign
import Foundation
import HubPairing
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

@MainActor
struct CompletionStripTests {
    /// The list holds what it shows while the next query is out, so it never
    /// empties between one keystroke and the next.
    @Test func theFileListDoesNotEmptyBetweenOneQueryAndTheNext() async throws {
        let app = AppModel(dependencies: AppDependencies(
            credentials: InMemoryHubCredentialStore(), keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(), http: URLSessionHubHTTPClient(),
            client: ClientInfo(name: "evener-ios-tests", version: "1")))
        app.exploreDemo(.idle)
        defer { app.leaveDemo() }
        let session = try #require(app.hub).open(DemoHub.ref(of: .working))
        defer { session.release() }
        let scope = session.scope

        // The demo answers once it has loaded.
        for _ in 0..<500 where (try? await scope.fileMatches("")) == nil {
            try await Task.sleep(for: .milliseconds(10))
        }
        let all = try await scope.fileMatches("").count
        let narrowed = try await scope.fileMatches("retry-flow").count
        try #require(narrowed > 0 && narrowed < min(all, 5))

        var heights: [CGFloat] = []
        try scope.composer.setText("@")
        let strip = CompletionStrip(
            target: .session(scope), selection: .constant(nil), focused: true, problem: .constant(nil))
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { heights.append($0) }
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 600))
        window.rootViewController = UIHostingController(rootView: strip)
        window.makeKeyAndVisible()
        defer { window.isHidden = true }

        func settled(_ isThere: (CGFloat) -> Bool) async throws -> CGFloat {
            for _ in 0..<500 where !(heights.last.map(isThere) ?? false) {
                try await Task.sleep(for: .milliseconds(10))
            }
            return try #require(heights.last.flatMap { isThere($0) ? $0 : nil })
        }
        let full = try await settled { $0 > 0 }
        heights = []

        try scope.composer.setText("@retry-flow")
        _ = try await settled { $0 > 0 && $0 < full }
        #expect(!heights.contains(0))
    }
}
