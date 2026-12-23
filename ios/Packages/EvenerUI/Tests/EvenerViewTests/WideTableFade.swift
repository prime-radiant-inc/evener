import EvenerDesign
import SwiftUI
import Testing
import UIKit

/// Whether the wide table in `view`, hosted in dark at `width`, fades at its
/// trailing edge into the color around it.
@MainActor
func wideTableFades(in view: some View, width: CGFloat) async throws -> Bool {
    let controller = UIHostingController(rootView: view
        .frame(width: width)
        .environment(\.colorScheme, .dark)
        .environment(\.dynamicTypeSize, .large))
    controller.overrideUserInterfaceStyle = .dark
    let window = UIWindow(frame: CGRect(x: 0, y: 0, width: width, height: 200))
    window.rootViewController = controller
    window.makeKeyAndVisible()
    defer { window.isHidden = true }
    func wideTable() -> UIScrollView? {
        scrollers(in: controller.view).first { $0.contentSize.width > $0.bounds.width + 1 }
    }
    /// Whether the table's last column of pixels is the surrounding color from
    /// top to bottom. The rule under the header runs to the edge, so it breaks
    /// the column where no fade covers it, as a fade into another color does.
    /// The fade is not quite whole a pixel from its end, which leaves a trace
    /// of a letter there.
    func endsInTheGround(_ table: UIScrollView) throws -> Bool {
        let frame = table.convert(table.bounds, to: controller.view)
        let end = try colors(downFrom: CGPoint(x: frame.maxX - 1, y: frame.minY), height: frame.height, in: controller.view)
        let ground = try colors(downFrom: CGPoint(x: frame.maxX + Space.m / 2, y: frame.midY), height: 1, in: controller.view)
        return end.indices.allSatisfy { abs(Int(end[$0]) - Int(ground[$0 % ground.count])) <= 6 }
    }
    // The table is parsed off the main actor and its fade follows its first
    // layout, and neither says when it is done.
    let deadline = Date().addingTimeInterval(5)
    var fades = false
    while !fades, Date() < deadline {
        try await Task.sleep(for: .milliseconds(10))
        if let table = wideTable() { fades = try endsInTheGround(table) }
    }
    return fades
}

/// Every scroll view in `view`'s tree.
@MainActor
func scrollers(in view: UIView) -> [UIScrollView] {
    ((view as? UIScrollView).map { [$0] } ?? []) + view.subviews.flatMap { scrollers(in: $0) }
}

/// The bytes of the pixels `view` draws in one column, `height` tall, down
/// from `point`.
@MainActor
private func colors(downFrom point: CGPoint, height: CGFloat, in view: UIView) throws -> [UInt8] {
    let rows = Int(height.rounded(.down))
    var bytes = [UInt8](repeating: 0, count: rows * 4)
    try bytes.withUnsafeMutableBytes { buffer in
        let context = try #require(CGContext(
            data: buffer.baseAddress, width: 1, height: rows, bitsPerComponent: 8, bytesPerRow: 4,
            space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        // UIKit's layers draw from the top down, a bitmap from the bottom up.
        context.translateBy(x: -point.x.rounded(.down), y: CGFloat(rows) + point.y.rounded(.up))
        context.scaleBy(x: 1, y: -1)
        // By its layers: `drawHierarchy` draws nothing for a window that is
        // in no scene.
        view.layer.render(in: context)
    }
    try #require(bytes.contains { $0 != 0 }, "nothing was drawn")
    return bytes
}
