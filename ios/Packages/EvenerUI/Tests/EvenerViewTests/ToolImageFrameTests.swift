import EvenerDesign
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// An image a call returned, as its opened call shows it: the frame takes
/// the image's own shape, no taller than a single image's height, and holds
/// a fixed, smaller place while the image loads.
@MainActor
struct ToolImageFrameTests {
    /// The width the call's block gives the image.
    private static let column: CGFloat = 300
    /// A single image's height at the default text size.
    private static let cap: CGFloat = 200

    @Test func aWideImagesFrameIsAsShortAsTheImage() async {
        let height = await stripHeight(png(width: 400, height: 100))
        #expect(abs(height - Self.column / 4) < 1)
    }

    @Test func aVeryWideImageKeepsAWholeTarget() async {
        // Drawn about 10 points tall; its target is still a whole one.
        let height = await stripHeight(png(width: 3000, height: 100))
        #expect(abs(height - Metrics.minimumTarget) < 1)
    }

    @Test func aTallImagesFrameIsNoTallerThanBefore() async {
        let height = await stripHeight(png(width: 100, height: 400))
        #expect(abs(height - Self.cap) < 1)
    }

    @Test func aLoadingImageHoldsASmallerFixedPlace() async {
        let height = await stripHeight(nil)
        #expect(height > 0)
        #expect(height < Self.cap)
        #expect(height == (await stripHeight(nil)))
    }

    /// The height of a call's strip holding one image, loaded from `data`,
    /// or still loading when there is none.
    private func stripHeight(_ data: Data?) async -> CGFloat {
        let image = AttachmentImage(id: "image", image: ItemImage(src: "/s/test/images/frame", source: "read_file"))
        let shelf = TranscriptImageShelf()
        if let data { await shelf.load(for: image.image).run(reading: { _ in data }) }
        let strip = ImageStrip(
            images: [image], fromSender: false, shelf: shelf,
            read: { _ in
                try await Task.sleep(for: .seconds(3600))
                throw CancellationError()
            },
            open: { _ in })
        let host = UIHostingController(rootView: strip)
        return host.sizeThatFits(in: CGSize(width: Self.column, height: .greatestFiniteMagnitude)).height
    }

    private func png(width: Int, height: Int) -> Data {
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        let size = CGSize(width: width, height: height)
        return UIGraphicsImageRenderer(size: size, format: format).pngData { context in
            UIColor.gray.setFill()
            context.fill(CGRect(origin: .zero, size: size))
        }
    }
}
