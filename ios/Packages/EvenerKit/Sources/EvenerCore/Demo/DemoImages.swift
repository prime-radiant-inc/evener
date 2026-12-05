import CoreGraphics
import CoreText
import Foundation
import HubPairing
import ImageIO
import UniformTypeIdentifiers

// The demo hub's image route. A real hub serves the bytes of a session's
// images at /s/<session>/images/<sha> (cmd/evener-hub/web_workspace.go:9-34,
// output_images.go:314-342) behind its bearer token
// (cmd/evener-hub/internal/hubedge/auth_token.go:200-210). The demo answers
// the same route from memory: images its stories refer to are drawn when
// first asked for, and images the person sends are kept as sent.

/// An image the demo's stories refer to, drawn on request.
enum DemoImageRecipe {
    /// A screenshot of a terminal showing these lines.
    case terminal(lines: [String])
}

extension DemoWorld {
    /// Registers a story's image under the path its transcript names.
    func addImage(_ recipe: DemoImageRecipe, at path: String) {
        imageRecipes[path] = recipe
    }

    /// The bytes served at `path`, or nil when the demo has no such image.
    func image(at path: String) -> Data? {
        if let bytes = images[path] { return bytes }
        guard let recipe = imageRecipes[path] else { return nil }
        let bytes: Data?
        switch recipe {
        case .terminal(let lines): bytes = DemoImages.terminal(lines: lines)
        }
        images[path] = bytes
        return bytes
    }
}

/// The demo hub as the HTTP client of a `HubSession`: requests never leave
/// the app.
struct DemoHTTPClient: HubHTTPClient {
    let hub: DemoHub

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        try await hub.answer(request, responseLimit: responseLimit)
    }
}

enum DemoImages {
    /// A PNG of a dark terminal window showing `lines` in a monospaced face.
    /// Nil only if the system cannot make a bitmap, which leaves the image
    /// unavailable, as a missing image is on a real hub.
    static func terminal(lines: [String]) -> Data? {
        let scale: CGFloat = 2
        let fontSize: CGFloat = 13 * scale
        let lineHeight = fontSize * 1.5
        let margin: CGFloat = 20 * scale
        let width = 640 * Int(scale)
        let height = Int(margin * 2 + lineHeight * CGFloat(max(lines.count, 1)))
        guard
            let context = CGContext(
                data: nil, width: width, height: height, bitsPerComponent: 8, bytesPerRow: 0,
                space: CGColorSpace(name: CGColorSpace.sRGB) ?? CGColorSpaceCreateDeviceRGB(),
                bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
        else { return nil }
        context.setFillColor(CGColor(red: 0.07, green: 0.075, blue: 0.085, alpha: 1))
        context.fill(CGRect(x: 0, y: 0, width: width, height: height))

        let font = CTFontCreateWithName("Menlo" as CFString, fontSize, nil)
        let ink = CGColor(red: 0.86, green: 0.87, blue: 0.85, alpha: 1)
        for (index, text) in lines.enumerated() {
            let attributes = [kCTFontAttributeName: font, kCTForegroundColorAttributeName: ink] as CFDictionary
            guard let string = CFAttributedStringCreate(nil, text as CFString, attributes) else { continue }
            let line = CTLineCreateWithAttributedString(string)
            // Core Graphics counts up from the bottom; lines read down.
            let baseline = CGFloat(height) - margin - lineHeight * CGFloat(index) - fontSize
            context.textPosition = CGPoint(x: margin, y: baseline)
            CTLineDraw(line, context)
        }

        guard let image = context.makeImage() else { return nil }
        let data = NSMutableData()
        guard
            let destination = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil)
        else { return nil }
        CGImageDestinationAddImage(destination, image, nil)
        guard CGImageDestinationFinalize(destination) else { return nil }
        return data as Data
    }
}
