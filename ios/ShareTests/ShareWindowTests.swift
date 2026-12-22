import SwiftUI
import Testing
import UIKit
@testable import EvenerUI

@MainActor
struct ShareWindowTests {
    @Test func textStopsGrowingAtTheAppsLargestSize() throws {
        let largestInTheApp = UITraitCollection(
            preferredContentSizeCategory: UIContentSizeCategory(ReadingPreferences.largestSize))
        let body = UIFont.preferredFont(forTextStyle: .body, compatibleWith: largestInTheApp)

        #expect(try statusPointSize(at: .large) < body.pointSize)
        #expect(try statusPointSize(at: .accessibilityExtraExtraExtraLarge) == body.pointSize)
    }

    /// The size of the status text on a device set to `category`.
    private func statusPointSize(at category: UIContentSizeCategory) throws -> CGFloat {
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 390, height: 844))
        window.traitOverrides.preferredContentSizeCategory = category
        let controller = ShareViewController()
        window.rootViewController = controller
        window.isHidden = false
        defer { window.isHidden = true }
        window.layoutIfNeeded()
        let labels = controller.view.subviews.flatMap(\.subviews).compactMap { $0 as? UILabel }
        let status = try #require(labels.first { $0.accessibilityIdentifier == "share.status" })
        status.updateTraitsIfNeeded()
        return status.font.pointSize
    }
}
