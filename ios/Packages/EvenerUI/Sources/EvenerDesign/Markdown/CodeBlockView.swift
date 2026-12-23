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
    @Environment(\.codePassage) private var passage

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
        let shown = String(window.shown)
        let found = passage.flatMap { Range<String.Index>(NSRange($0), in: shown) }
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
                text: found.map { Self.marking($0, in: shown) } ?? Text(verbatim: shown),
                // The caret marks where writing continues, which a block cut short does not show.
                trailsCaret: isStreaming && window.hiddenLineCount == 0,
                clearsCopyControl: language == nil,
                throughPassage: found.map { shown[..<$0.upperBound] }
            )
        }
        .accessibilityElement(children: .contain)
    }

    private static func marking(_ found: Range<String.Index>, in shown: String) -> Text {
        var mark = AttributedString(shown[found])
        mark.swiftUI.backgroundColor = Theme.accent
        mark.swiftUI.foregroundColor = Theme.onAccent
        return Text(AttributedString(shown[..<found.lowerBound]) + mark + AttributedString(shown[found.upperBound...]))
    }
}

extension EnvironmentValues {
    /// The passage a reader was brought to in a code block, in UTF-16 units
    /// of its code. The block marks it on the accent fill and reports its
    /// `PassageLine`. It does neither for a passage past the lines it shows.
    @Entry public var codePassage: Range<Int>?
}

/// Source and terminal text keep their line breaks when wrapped for reading.
struct MonospacedLines: View {
    let text: Text
    var trailsCaret = false
    /// Whether the copy control sits over the lines' top corner, so the
    /// end of a long line must be able to scroll out from under it.
    var clearsCopyControl = false
    /// The text through the end of the passage marked in it, if one is.
    var throughPassage: Substring?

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
        text.background(alignment: .topLeading) { passageEnd }.textStyle(.code)
            .foregroundStyle(Theme.ink)
            .textSelection(.enabled)
            .streamingCaret(trailsCaret)
            .padding(padding)
    }

    /// The passage's line up to the passage's end, set again unseen under as
    /// many empty lines as stand above it, so its bounds are a `PassageLine`.
    @ViewBuilder private var passageEnd: some View {
        if let throughPassage, !wraps {
            let line = throughPassage.lastIndex(where: \.isNewline).map(throughPassage.index(after:)) ?? throughPassage.startIndex
            let above = throughPassage[..<line].count(where: \.isNewline)
            Text(verbatim: String(repeating: "\n", count: above) + throughPassage[line...])
                .fixedSize()
                .hidden()
                // The streaming caret trails the last layout it is told of.
                .transformPreference(Text.LayoutKey.self) { $0 = [] }
                .padding(.leading, BlockMetrics.inset)
                .anchorPreference(key: PassageLine.self, value: .bounds) { $0 }
        }
    }

    private var padding: EdgeInsets {
        let trailing = clearsCopyControl ? Metrics.minimumTarget : BlockMetrics.inset + caretRoom
        return EdgeInsets(top: 0, leading: BlockMetrics.inset, bottom: BlockMetrics.inset, trailing: trailing)
    }
}
