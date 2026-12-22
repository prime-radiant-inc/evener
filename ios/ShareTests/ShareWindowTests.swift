import Testing
import UIKit

@MainActor
struct ShareWindowTests {
    @Test func textStopsGrowingAtTheAppsLargestSize() throws {
        let ordinary = try statusPointSize(at: .large)
        let capped = try statusPointSize(at: .accessibilityExtraLarge)
        let largest = try statusPointSize(at: .accessibilityExtraExtraExtraLarge)

        #expect(capped > ordinary)
        #expect(largest <= capped)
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
