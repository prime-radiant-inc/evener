import EvenerMarkdown
import SwiftUI

/// What an agent wrote, set for reading: prose in New York, headings,
/// lists with hanging markers, quotes, tables, code, and diffs.
///
/// The view is as wide as it is offered and brings no margins of its own.
/// While `content` is streaming, only the last row is laid out again as the
/// reply grows, and the streaming caret trails its text.
///
/// It is one view holding every row of the reply. A transcript of many
/// replies gets more from `MarkdownRowView`.
public struct MarkdownView: View {
    private let content: MarkdownContent
    private let compactHeadings: Bool
    private let maximumRows: Int?
    private let quiet: Bool
    private let lazily: Bool

    /// - Parameter quiet: Sets the Markdown as an agent's thought, quieter
    ///   than its reply: its text and list markers a size under prose and
    ///   every heading at that size, in secondary ink. Code, tables and
    ///   diffs keep the faces and surfaces they have in a reply.
    /// - Parameter lazily: Builds each row as it scrolls into view, for a
    ///   view that is a scrolling page's whole document. Never inside a lazy
    ///   list, whose guesses at row heights a second lazy stack worsens.
    public init(
        _ content: MarkdownContent, compactHeadings: Bool = false, maximumRows: Int? = nil, quiet: Bool = false,
        lazily: Bool = false
    ) {
        self.content = content
        self.compactHeadings = compactHeadings
        self.maximumRows = maximumRows
        self.quiet = quiet
        self.lazily = lazily
    }

    public var body: some View {
        Group {
            if lazily {
                LazyVStack(alignment: .leading, spacing: 0) { rows }
            } else {
                VStack(alignment: .leading, spacing: 0) { rows }
            }
        }
        .environment(\.compactMarkdownHeadings, compactHeadings)
        .environment(\.quietMarkdown, quiet)
        .transformEnvironment(\.markdownInk) { if quiet { $0 = Theme.inkSecondary } }
    }

    private var rows: MarkdownRows {
        MarkdownRows(content, maximumRows: maximumRows)
    }
}

private extension EnvironmentValues {
    @Entry var compactMarkdownHeadings = false
}

extension EnvironmentValues {
    /// Whether Markdown is set as a thought. See `MarkdownView.init`.
    @Entry var quietMarkdown = false
}

/// The rows of one reply with no stack around them, each a child of
/// whatever stack they are put in.
///
/// Only for a stack that holds this and nothing else that repeats. Inside
/// another `ForEach` in a lazy stack, a reply's rows change in number under
/// the stack, which then leaves holes where rows should be: a transcript
/// keeps one flat list of rows and shows each with `MarkdownRowView`.
struct MarkdownRows: View {
    private let content: MarkdownContent
    private let maximumRows: Int?

    init(_ content: MarkdownContent, maximumRows: Int? = nil) {
        self.content = content
        self.maximumRows = maximumRows
    }

    var body: some View {
        let rows = content.rows.isEmpty ? unparsedRows : content.rows
        let last = content.isStreaming ? rows.last?.id : nil
        ForEach(rows.prefix(maximumRows ?? rows.count)) { row in
            MarkdownRowView(row, trailsCaret: row.id == last)
                .equatable()
        }
    }

    /// Until the first parse lands, the start of the source stands in as
    /// one paragraph, so the reply has height from its first frame.
    private var unparsedRows: [MarkdownRow] {
        guard !content.source.isEmpty else { return [] }
        let text = AttributedString(String(content.source.prefix(2_000)))
        return [MarkdownRow(id: MarkdownNodeID(path: [0], kind: .paragraph), content: .paragraph(text), gap: .none)]
    }
}

/// One row of a reply and the gap above it.
///
/// A transcript is smoothest as one flat list: a row for each message a
/// person sent and a row for each `MarkdownRow` of each reply, in a single
/// `ForEach` in a lazy stack with leading alignment and no spacing. Then a
/// long reply builds only the rows on screen, and the stack always knows
/// how many rows it has. Give the last row of a reply that is still
/// streaming `trailsCaret`.
///
/// A row is always exactly one view, whatever it holds. It is Equatable,
/// so with `equatable()` a row whose value did not change is not laid out
/// again when the rows around it do.
public struct MarkdownRowView: View, Equatable {
    private let row: MarkdownRow
    private let trailsCaret: Bool

    // Gaps are set in points at the default text size and grow with the text.
    @Environment(\.comfortableSpacing) private var comfortableSpacing
    @Environment(\.quietMarkdown) private var quiet
    @Environment(\.drawsMermaidDiagrams) private var drawsMermaidDiagrams
    @ScaledMetric(relativeTo: .body) private var unit: CGFloat = 1

    /// - Parameter trailsCaret: Whether this is the last row of a reply
    ///   that is still streaming, whose text the streaming caret trails.
    public init(_ row: MarkdownRow, trailsCaret: Bool = false) {
        self.row = row
        self.trailsCaret = trailsCaret
    }

    nonisolated public static func == (lhs: MarkdownRowView, rhs: MarkdownRowView) -> Bool {
        lhs.trailsCaret == rhs.trailsCaret && lhs.row == rhs.row
    }

    public var body: some View {
        // One container whatever the row holds, so a lazy stack can count
        // rows without building them.
        VStack(alignment: .leading, spacing: 0) {
            switch row.content {
            case .paragraph(let text):
                InlineText(text: text, style: quiet ? .aside : .prose, trailsCaret: trailsCaret)
            case .heading(let level, let text):
                HeadingView(level: level, text: text, trailsCaret: trailsCaret)
            case .codeBlock(let code):
                if let diff = code.diff {
                    DiffView(diff)
                } else if drawsMermaidDiagrams, MermaidDiagram.isDiagram(language: code.language) {
                    MermaidBlockView(block: code, endsStreamingReply: trailsCaret)
                } else {
                    CodeBlockView(code: code.code, language: code.language, isStreaming: trailsCaret)
                }
            case .blockQuote(let blocks):
                BlockQuoteView(blocks: blocks, trailsCaret: trailsCaret)
            case .table(let table):
                MarkdownTableView(table: table)
            case .thematicBreak:
                ThematicBreakView()
            case .listItem(let item, let marker):
                MarkdownListItemView(item: item, marker: marker, trailsCaret: trailsCaret)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.top, row.gap.points * unit * (comfortableSpacing ? 1 : 0.65))
    }
}

extension MarkdownRow.Gap {
    /// The gap in points at the default text size. Prose is set on a line
    /// of about 25 points, so a paragraph gap is a little over half a line.
    fileprivate var points: CGFloat {
        switch self {
        case .none: 0
        case .heading: 8
        case .item: 6
        case .lead: 10
        case .paragraph: 14
        case .block: 18
        case .section: 28
        }
    }
}

/// The rows of a quote's or a list item's blocks, stacked.
struct NestedRows: View {
    let blocks: [MarkdownBlock]
    let depth: Int
    let trailsCaret: Bool

    var body: some View {
        let rows = MarkdownRow.rows(of: blocks, depth: depth)
        let last = trailsCaret ? rows.last?.id : nil
        VStack(alignment: .leading, spacing: 0) {
            ForEach(rows) { row in
                MarkdownRowView(row, trailsCaret: row.id == last)
            }
        }
    }
}

/// The ink of a heading of `level`: secondary when the Markdown is quiet or
/// the heading is below the third level, else the headings' own ink.
func markdownHeadingInk(level: Int, quiet: Bool, headings: Color) -> Color {
    quiet || level > 3 ? Theme.inkSecondary : headings
}

private struct HeadingView: View {
    let level: Int
    let text: AttributedString
    let trailsCaret: Bool
    @Environment(\.compactMarkdownHeadings) private var compactHeadings
    @Environment(\.quietMarkdown) private var quiet
    @Environment(\.markdownHeadingInk) private var headingInk

    var body: some View {
        InlineText(text: text, style: style, trailsCaret: trailsCaret)
            .environment(\.markdownInk, markdownHeadingInk(level: level, quiet: quiet, headings: headingInk))
            .accessibilityAddTraits(.isHeader)
            .accessibilityHeading(accessibilityLevel)
    }

    private var style: TextStyle {
        if quiet { return .asideHeading }
        return switch compactHeadings ? max(level, 3) : level {
        case ...1: .heading1
        case 2: .heading2
        case 3: .heading3
        default: .heading4
        }
    }

    private var accessibilityLevel: AccessibilityHeadingLevel {
        switch level {
        case ...1: .h1
        case 2: .h2
        case 3: .h3
        case 4: .h4
        case 5: .h5
        default: .h6
        }
    }
}

private struct BlockQuoteView: View {
    let blocks: [MarkdownBlock]
    let trailsCaret: Bool

    // Not scaled with the text: at the largest sizes a line holds a few
    // words, and an inset that grew would take one of them.
    private static let inset: CGFloat = 16
    private static let ruleWidth: CGFloat = 3

    var body: some View {
        NestedRows(blocks: blocks, depth: 0, trailsCaret: trailsCaret)
            .environment(\.markdownInk, Theme.inkSecondary)
            .padding(.leading, Self.inset)
            .overlay(alignment: .leading) {
                Capsule()
                    .fill(Theme.edge)
                    .frame(width: Self.ruleWidth)
                    .accessibilityHidden(true)
            }
            .accessibilityElement(children: .contain)
            .accessibilityLabel(Text("Quote", comment: "VoiceOver: a block of quoted text in an agent's reply."))
    }
}

/// A short rule marks a break between parts of a reply.
private struct ThematicBreakView: View {
    @ScaledMetric(relativeTo: .body) private var width: CGFloat = 72
    @Environment(\.pixelLength) private var pixelLength

    var body: some View {
        Theme.edge
            .frame(width: width, height: max(1, pixelLength))
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityHidden(true)
    }
}
