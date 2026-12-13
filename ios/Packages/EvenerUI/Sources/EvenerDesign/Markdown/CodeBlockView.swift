import EvenerMarkdown
import SwiftUI

/// A block of code: SF Mono on the inset surface, under a quiet header
/// that names the language and copies the code.
///
/// A block of more than a couple of dozen lines shows its first lines and
/// offers the rest.
public struct CodeBlockView: View {
    private let code: String
    private let language: String?
    private let isStreaming: Bool
    private let surface: BlockSurfaceStyle

    @State private var isExpanded = false
    @Environment(\.blocksShowEveryLine) private var showsEveryLine

    /// - Parameters:
    ///   - language: The language the code is in, as its fence named it.
    ///   - isStreaming: Whether the code is still being written. The
    ///     streaming caret then trails its last line.
    public init(code: String, language: String? = nil, isStreaming: Bool = false, surface: BlockSurfaceStyle = .inset) {
        self.code = code
        self.language = language
        self.isStreaming = isStreaming
        self.surface = surface
    }

    public var body: some View {
        let window = LineWindow(
            of: code,
            limit: isExpanded || showsEveryLine ? .max : BlockMetrics.lineLimit,
            preview: BlockMetrics.previewLines
        )
        BlockSurface(
            copies: code,
            copyLabel: LocalizedStringResource("Copy code", comment: "Button on a code block: copies the code."),
            hasLabel: language != nil,
            hiddenLineCount: window.hiddenLineCount,
            lineCount: window.lineCount,
            style: surface,
            isExpanded: $isExpanded
        ) {
            BlockLabel(text: language ?? "")
        } content: {
            MonospacedLines(
                text: Text(verbatim: String(window.shown)),
                // The caret marks where writing continues, which a block cut short does not show.
                trailsCaret: isStreaming && window.hiddenLineCount == 0,
                clearsCopyControl: language == nil
            )
        }
        .accessibilityElement(children: .contain)
    }
}

/// Source and terminal text keep their line breaks when wrapped for reading.
struct MonospacedLines: View {
    let text: Text
    var trailsCaret = false
    /// Whether the copy control sits over the lines' top corner, so the
    /// end of a long line must be able to scroll out from under it.
    var clearsCopyControl = false
    var inset = true

    @ScaledMetric(relativeTo: .footnote) private var caretRoom: CGFloat = 10
    @Environment(\.wrapsToolContent) private var wraps

    var body: some View {
        if wraps {
            lines
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityIdentifier("evidence.wrappedLines")
        } else {
            SidewaysScroll(ground: Theme.inset) { lines.fixedSize().accessibilityIdentifier("markdown.codeLines") }
        }
    }

    private var lines: some View {
        text.textStyle(.code)
            .foregroundStyle(Theme.ink)
            .textSelection(.enabled)
            .streamingCaret(trailsCaret)
            .padding(padding)
    }

    private var padding: EdgeInsets {
        guard inset else { return EdgeInsets() }
        let trailing = clearsCopyControl ? Metrics.minimumTarget : BlockMetrics.inset + caretRoom
        return EdgeInsets(top: 0, leading: BlockMetrics.inset, bottom: BlockMetrics.inset, trailing: trailing)
    }
}
