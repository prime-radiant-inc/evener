import EvenerMarkdown
import SwiftUI
import UIKit

extension EnvironmentValues {
    /// Whether a fenced `mermaid` block is drawn as a diagram. Markdown set
    /// anywhere else shows it as source.
    @Entry var drawsMermaidDiagrams = false
}

extension View {
    /// Draws the `mermaid` blocks of the Markdown in this view as diagrams.
    /// A diagram is drawn when it comes near the screen of the scroll view
    /// around it, wherever it sits in the Markdown, or at once without one.
    public func drawsMermaidDiagrams() -> some View {
        environment(\.drawsMermaidDiagrams, true)
    }
}

/// A fenced `mermaid` block: the diagram as a picture once it is drawn,
/// and the source, as any code block shows it, until then and whenever it
/// cannot be drawn.
///
/// The block asks for its picture only while it is near the screen, however
/// early it is built. Once it is well out of sight it lets the bitmap go and
/// keeps its room, so the renderer's memory budget bounds what a long page
/// holds and no drawn diagram moves. A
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
    /// The source and size of the last picture drawn: the room it takes while
    /// its bitmap is let go or being drawn again.
    @State private var drawn: (source: String, size: CGSize)?
    /// Whether the block is on screen or close to it; nil until its position
    /// is known.
    @State private var isNear: Bool?
    @State private var showsSource = false
    @State private var showsFullScreen = false

    /// The picture is drawn to fit the block's width less its inset.
    private var key: MermaidDiagram.CacheKey? {
        guard blockWidth > 0, MermaidDiagram.isReady(block, endsStreamingReply: endsStreamingReply) else { return nil }
        return MermaidDiagram.CacheKey(
            source: block.code, isDark: colorScheme == .dark, width: blockWidth - 2 * BlockMetrics.inset
        )
    }

    /// What the picture is asked for, and again when the block comes back.
    private struct Request: Equatable {
        var key: MermaidDiagram.CacheKey?
        var isNear: Bool?
    }

    var body: some View {
        // A picture already drawn shows before the position is known.
        let shown = isNear != false || showsFullScreen ? key.flatMap(shownPicture) : nil
        Group {
            if let size = shown?.size ?? room {
                DiagramSurface(
                    code: block.code, picture: shown, size: size,
                    showsSource: $showsSource, showsFullScreen: $showsFullScreen
                )
            } else {
                CodeBlockView(code: block.code, language: block.language, isStreaming: endsStreamingReply)
            }
        }
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { blockWidth = $0 }
        .onGeometryChange(for: Bool.self) { proxy in
            // Half a screen to spare, so a picture is back before it shows.
            guard let viewport = proxy.bounds(of: .scrollView) else { return true }
            return viewport.insetBy(dx: 0, dy: -viewport.height / 2)
                .intersects(CGRect(origin: .zero, size: proxy.size))
        } action: { near in
            isNear = near
            if !near && !showsFullScreen { picture = nil }
        }
        .task(id: Request(key: key, isNear: isNear)) {
            guard let key, isNear == true else { return }
            let outcome = await renderer.outcome(for: key)
            guard !Task.isCancelled else { return }
            if case .picture(let result) = outcome {
                (picture, drawn, failed) = (isNear == true ? result : nil, (key.source, result.size), false)
            } else {
                (picture, drawn, failed) = (nil, nil, true)
            }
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

    /// The last picture's size, while it is still a picture of this source.
    private var room: CGSize? {
        guard !failed, let drawn, drawn.source == block.code else { return nil }
        return drawn.size
    }

    /// The picture for `key`: one this renderer has already drawn, or else
    /// the last one this view drew of the same source, which holds the place
    /// of a picture being drawn for a new width or appearance.
    private func shownPicture(for key: MermaidDiagram.CacheKey) -> MermaidRenderer.Picture? {
        if case .picture(let known)? = renderer.remembered(key) { return known }
        return drawn?.source == key.source ? picture : nil
    }
}

/// The diagram under a header with what it is, a control that flips it to
/// its source and back, and the control that copies the source.
private struct DiagramSurface: View {
    let code: String
    /// Nil while the bitmap is let go or being drawn: its room stays empty.
    let picture: MermaidRenderer.Picture?
    let size: CGSize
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
            } else if let picture {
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
            } else {
                // Laid out as the picture is.
                Color.clear
                    .aspectRatio(size.width / size.height, contentMode: .fit)
                    .frame(maxWidth: size.width, alignment: .leading)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(BlockMetrics.inset)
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
            ZoomableImage(
                picture: picture.image,
                name: String(localized: "Diagram", comment: "VoiceOver: a diagram drawn from mermaid source in an agent's reply.")
            )
                .background { Theme.inset.ignoresSafeArea(edges: .all) }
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
