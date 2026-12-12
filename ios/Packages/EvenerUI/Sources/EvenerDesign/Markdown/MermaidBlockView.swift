import EvenerMarkdown
import SwiftUI
import UIKit

extension EnvironmentValues {
    /// Whether a fenced `mermaid` block is drawn as a diagram. Markdown set
    /// anywhere else, such as a file preview that builds every block at once,
    /// shows it as source.
    @Entry var drawsMermaidDiagrams = false
}

extension View {
    /// Draws the `mermaid` blocks of the Markdown in this view as diagrams.
    /// For a lazy list of an agent's replies, whose blocks are built only
    /// when they come on screen.
    public func drawsMermaidDiagrams() -> some View {
        environment(\.drawsMermaidDiagrams, true)
    }
}

/// A fenced `mermaid` block: the diagram as a picture once it is drawn,
/// and the source, as any code block shows it, until then and whenever it
/// cannot be drawn.
///
/// The block asks for its picture when it comes on screen, not before. A
/// block that ends a reply still streaming, one whose diagram mermaid
/// rejects, and one that takes longer than the time limit stay source.
struct MermaidBlockView: View {
    let block: MarkdownCodeBlock
    let endsStreamingReply: Bool

    @Environment(\.mermaidRenderer) private var renderer
    @Environment(\.colorScheme) private var colorScheme
    @State private var blockWidth: CGFloat = 0
    @State private var failed = false
    @State private var picture: MermaidRenderer.Picture?
    @State private var showsSource = false
    @State private var showsFullScreen = false

    /// The picture is drawn to fit the block's width less its inset.
    private var key: MermaidDiagram.CacheKey? {
        guard blockWidth > 0, MermaidDiagram.isReady(block, endsStreamingReply: endsStreamingReply) else { return nil }
        return MermaidDiagram.CacheKey(
            source: block.code, isDark: colorScheme == .dark, width: blockWidth - 2 * BlockMetrics.inset
        )
    }

    var body: some View {
        let shown = key.flatMap(shownPicture)
        Group {
            if let shown {
                DiagramSurface(
                    code: block.code, picture: shown, showsSource: $showsSource, showsFullScreen: $showsFullScreen
                )
            } else {
                CodeBlockView(code: block.code, language: block.language, isStreaming: endsStreamingReply)
            }
        }
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { blockWidth = $0 }
        .task(id: key) {
            guard let key else { return }
            let outcome = await renderer.outcome(for: key)
            guard !Task.isCancelled else { return }
            if case .picture(let result) = outcome { (picture, failed) = (result, false) } else { (picture, failed) = (nil, true) }
        }
        .overlay {
            // Says that drawing was tried and the block stays source.
            if failed, shown == nil {
                Color.clear.frame(width: 1, height: 1)
                    .accessibilityElement()
                    .accessibilityLabel(Text("Diagram could not be drawn", comment: "VoiceOver: a mermaid block whose diagram could not be drawn, so its source is shown."))
                    .accessibilityIdentifier("markdown.diagram.failed")
            }
        }
        .fullScreenCover(isPresented: $showsFullScreen) {
            if let held = shown ?? picture {
                DiagramFullScreen(source: block.code, isDark: colorScheme == .dark, picture: held)
            }
        }
    }

    /// The picture for `key`: one this renderer has already drawn, or else
    /// the last one this view drew, which holds the place of a picture
    /// being drawn for a new width or appearance.
    private func shownPicture(for key: MermaidDiagram.CacheKey) -> MermaidRenderer.Picture? {
        if case .picture(let known)? = renderer.remembered(key) { return known }
        return picture
    }
}

/// The diagram under a header with what it is, a control that flips it to
/// its source and back, and the control that copies the source.
private struct DiagramSurface: View {
    let code: String
    let picture: MermaidRenderer.Picture
    @Binding var showsSource: Bool
    @Binding var showsFullScreen: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(alignment: .center, spacing: 0) {
                BlockLabel(text: "mermaid")
                    .frame(maxWidth: .infinity, alignment: .leading)
                SourceToggle(showsSource: $showsSource)
                CopyButton(LocalizedStringResource("Copy code", comment: "Button on a code block: copies the code."), copies: code)
            }
            .padding(.leading, BlockMetrics.inset)
            if showsSource {
                MonospacedLines(text: Text(verbatim: code), clearsCopyControl: false)
            } else {
                Button {
                    showsFullScreen = true
                } label: {
                    Image(uiImage: picture.image)
                        .resizable()
                        .scaledToFit()
                        .frame(maxWidth: picture.size.width, alignment: .leading)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(BlockMetrics.inset)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(Text("Diagram", comment: "VoiceOver: a diagram drawn from mermaid source in an agent's reply."))
                .accessibilityHint(Text("Opens the diagram full screen", comment: "VoiceOver hint on a diagram: a tap opens it to pinch and pan."))
                .accessibilityAction(named: Text("Show source", comment: "VoiceOver action on a diagram: shows the mermaid source instead.")) {
                    showsSource = true
                }
                .accessibilityIdentifier("markdown.diagram.picture")
            }
        }
        .background { Theme.inset }
        .clipShape(RoundedRectangle(cornerRadius: BlockSurface<EmptyView, EmptyView>.corner, style: .continuous))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("markdown.diagram")
    }
}

/// Flips a diagram between its picture and its source.
private struct SourceToggle: View {
    @Binding var showsSource: Bool

    var body: some View {
        Button {
            showsSource.toggle()
        } label: {
            Label {
                if showsSource {
                    Text("Show diagram", comment: "Button on a diagram's header: shows the drawn diagram instead of its source.")
                } else {
                    Text("Show source", comment: "Button on a diagram's header: shows the mermaid source instead of the drawn diagram.")
                }
            } icon: {
                Image(systemName: showsSource ? "point.3.connected.trianglepath.dotted" : "curlybraces")
            }
            .labelStyle(.iconOnly)
            .font(.system(.footnote, design: .default, weight: .medium))
            .foregroundStyle(Theme.inkTertiary)
            .frame(width: Metrics.minimumTarget, height: BlockMetrics.headerHeight)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .dynamicTypeSize(...DynamicTypeSize.accessibility1)
        .accessibilityIdentifier("markdown.diagram.toggle")
    }
}

// MARK: - Full screen

/// A diagram on the whole screen, where it can be pinched and panned. It is
/// drawn again wide, so a diagram wider than the reading column is drawn at
/// its own size and stays sharp when zoomed.
private struct DiagramFullScreen: View {
    let source: String
    let isDark: Bool
    @State var picture: MermaidRenderer.Picture

    @Environment(\.mermaidRenderer) private var renderer
    @Environment(\.dismiss) private var dismiss

    private static let drawingWidth: CGFloat = 1_600

    var body: some View {
        NavigationStack {
            ZoomablePicture(image: picture.image)
                .background { Theme.inset.ignoresSafeArea(edges: .all) }
                .accessibilityLabel(Text("Diagram", comment: "VoiceOver: a diagram drawn from mermaid source in an agent's reply."))
                .accessibilityIdentifier("markdown.diagram.fullScreen")
                .toolbar {
                    ToolbarItem(placement: .topBarTrailing) {
                        Button {
                            dismiss()
                        } label: {
                            Label {
                                Text("Close", comment: "Button on the full-screen diagram: closes it.")
                            } icon: {
                                Image(systemName: "xmark")
                            }
                        }
                        .accessibilityIdentifier("markdown.diagram.close")
                    }
                }
                .navigationBarTitleDisplayMode(.inline)
        }
        .task {
            let key = MermaidDiagram.CacheKey(source: source, isDark: isDark, width: Self.drawingWidth)
            if case .picture(let wide) = await renderer.outcome(for: key) { picture = wide }
        }
    }
}

/// An image in a scroll view that zooms by pinch and by double tap.
private struct ZoomablePicture: UIViewRepresentable {
    let image: UIImage

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> ZoomingScrollView {
        let scrollView = ZoomingScrollView()
        scrollView.delegate = context.coordinator
        scrollView.minimumZoomScale = 1
        scrollView.maximumZoomScale = 8
        scrollView.showsHorizontalScrollIndicator = false
        scrollView.showsVerticalScrollIndicator = false
        scrollView.contentInsetAdjustmentBehavior = .never
        scrollView.addSubview(scrollView.imageView)
        let doubleTap = UITapGestureRecognizer(target: context.coordinator, action: #selector(Coordinator.zoomOnDoubleTap(_:)))
        doubleTap.numberOfTapsRequired = 2
        scrollView.addGestureRecognizer(doubleTap)
        context.coordinator.imageView = scrollView.imageView
        return scrollView
    }

    func updateUIView(_ scrollView: ZoomingScrollView, context: Context) {
        scrollView.imageView.image = image
    }

    final class Coordinator: NSObject, UIScrollViewDelegate {
        weak var imageView: UIImageView?

        func viewForZooming(in scrollView: UIScrollView) -> UIView? { imageView }

        @objc func zoomOnDoubleTap(_ gesture: UITapGestureRecognizer) {
            guard let scrollView = gesture.view as? UIScrollView else { return }
            if scrollView.zoomScale > scrollView.minimumZoomScale {
                scrollView.setZoomScale(scrollView.minimumZoomScale, animated: true)
            } else {
                let point = gesture.location(in: imageView)
                let size = CGSize(width: scrollView.bounds.width / 3, height: scrollView.bounds.height / 3)
                scrollView.zoom(to: CGRect(origin: CGPoint(x: point.x - size.width / 2, y: point.y - size.height / 2), size: size), animated: true)
            }
        }
    }
}

/// Keeps the picture fitted to the scroll view until it is zoomed.
private final class ZoomingScrollView: UIScrollView {
    let imageView = UIImageView()

    override init(frame: CGRect) {
        super.init(frame: frame)
        imageView.contentMode = .scaleAspectFit
    }

    required init?(coder: NSCoder) { fatalError("not used") }

    override func layoutSubviews() {
        super.layoutSubviews()
        if zoomScale == minimumZoomScale, imageView.frame.size != bounds.size {
            imageView.frame = bounds
            contentSize = bounds.size
        }
    }
}
