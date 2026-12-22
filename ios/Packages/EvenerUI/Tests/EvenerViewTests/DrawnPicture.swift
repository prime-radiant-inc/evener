import SwiftUI
import Testing
import UIKit

/// `view` drawn at one pixel a point into a bitmap the test owns, its top
/// edge on the bitmap's first row.
///
/// `ImageRenderer.uiImage` and `cgImage` hand out pictures whose pixels are
/// made when they are first read, and that read gives up when the renderer
/// takes too long, leaving a picture with no pixels. This one has its pixels
/// when it is returned, so reading them cannot fail or find them blank for
/// that reason. Any test that reads a picture's pixels draws it here.
@MainActor
func drawnPicture(of view: some View) throws -> UIImage {
    var picture: CGImage?
    ImageRenderer(content: view).render(rasterizationScale: 1) { size, draw in
        let width = Int(size.width.rounded(.up))
        let height = Int(size.height.rounded(.up))
        guard let context = CGContext(
            data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
            space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
        else { return }
        // A bitmap's origin is its bottom edge, so a height that is not whole
        // pixels leaves its spare part there and not above the view.
        context.translateBy(x: 0, y: CGFloat(height) - size.height)
        draw(context)
        picture = context.makeImage()
    }
    return UIImage(cgImage: try #require(picture))
}
