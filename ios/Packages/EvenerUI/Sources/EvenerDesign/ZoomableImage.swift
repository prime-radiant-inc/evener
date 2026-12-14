import SwiftUI
import UIKit

/// A picture that fits the screen and can be looked at closer: pinch or
/// double tap to zoom, drag to pan, and a VoiceOver zoom action.
public struct ZoomableImage: View {
    let picture: UIImage
    let name: String

    /// How far in the person is; 1 fits the screen.
    @State private var zoom: CGFloat = 1
    /// The zoom when the pinch in progress began.
    @State private var pinchStart: CGFloat?

    private static let closest: CGFloat = 5
    private static let doubleTap: CGFloat = 2.5

    public init(picture: UIImage, name: String) {
        self.picture = picture
        self.name = name
    }

    public var body: some View {
        GeometryReader { proxy in
            let fitted = fittedSize(in: proxy.size)
            ScrollView([.horizontal, .vertical]) {
                Image(uiImage: picture)
                    .resizable()
                    .frame(width: fitted.width * zoom, height: fitted.height * zoom)
                    .frame(
                        minWidth: proxy.size.width, minHeight: proxy.size.height)
                    .accessibilityLabel(Text(verbatim: name))
                    .accessibilityAddTraits(.isImage)
                    .accessibilityZoomAction { action in
                        switch action.direction {
                        case .zoomIn: zoom = min(Self.closest, zoom * 1.5)
                        case .zoomOut: zoom = max(1, zoom / 1.5)
                        @unknown default: break
                        }
                    }
                    .onTapGesture(count: 2) {
                        zoom = zoom > 1 ? 1 : Self.doubleTap
                    }
                    .gesture(
                        MagnifyGesture()
                            .onChanged { value in
                                let start = pinchStart ?? zoom
                                pinchStart = start
                                zoom = min(Self.closest, max(1, start * value.magnification))
                            }
                            .onEnded { _ in pinchStart = nil }
                    )
            }
            .scrollBounceBehavior(.basedOnSize, axes: [.horizontal, .vertical])
            .scrollIndicators(.hidden)
        }
    }

    private func fittedSize(in container: CGSize) -> CGSize {
        let size = picture.size
        guard size.width > 0, size.height > 0, container.width > 0, container.height > 0 else { return .zero }
        let scale = min(container.width / size.width, container.height / size.height)
        return CGSize(width: size.width * scale, height: size.height * scale)
    }
}
