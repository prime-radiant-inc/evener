import EvenerMarkdown
import SwiftUI

/// A diff, one surface for each file it changes.
///
/// It reads a unified diff, a patch, and an edit made into a diff
/// (`UnifiedDiff(path:edits:)`) alike.
public struct DiffView: View {
    private let diff: UnifiedDiff
    private let showsPaths: Bool
    private let source: String?

    @Environment(\.codePassage) private var passage

    /// - Parameters:
    ///   - showsPaths: Whether each file's header names its path.
    ///     A page whose subject is already the one path leaves it out.
    ///   - source: The text `diff` was parsed from, where the diff can be
    ///     brought to a `codePassage` of it.
    public init(_ diff: UnifiedDiff, showsPaths: Bool = true, source: String? = nil) {
        self.diff = diff
        self.showsPaths = showsPaths
        self.source = source
    }

    public var body: some View {
        let files = diff.files
        let found = source.flatMap { source in passage.flatMap { diff.passage($0, in: source) } }
        VStack(alignment: .leading, spacing: 10) {
            // A diff's files have no identity but their order in it.
            ForEach(files.indices, id: \.self) { index in
                DiffFileView(files[index], showsPath: showsPaths, passage: found?.file == index ? found : nil)
            }
        }
        // A kept value is one block's: several files each keep their own.
        .transformEnvironment(\.keptBlockExpansion) { kept in
            if files.count > 1 { kept = nil }
        }
    }
}

/// One file of a diff: its path and how many lines changed, then its lines.
///
/// An added line sits on the added tint behind a plus, a removed line on
/// the removed tint behind a minus, so the two read apart without color.
/// Line numbers show where the diff gives them. The numbers and marks stay
/// put while long lines scroll sideways.
public struct DiffFileView: View {
    private let file: DiffFile
    private let showsPath: Bool
    private let passage: DiffPassage?

    @BlockExpansion private var isExpanded
    @Environment(\.blocksShowEveryLine) private var showsEveryLine

    /// - Parameter showsPath: Whether the header names the file's path.
    public init(_ file: DiffFile, showsPath: Bool = true) {
        self.init(file, showsPath: showsPath, passage: nil)
    }

    fileprivate init(_ file: DiffFile, showsPath: Bool, passage: DiffPassage?) {
        self.file = file
        self.showsPath = showsPath
        self.passage = passage
    }

    public var body: some View {
        // A hunk header that names nothing, first in the file, divides nothing.
        let rows = file.rows.first.map { $0.kind == .hunk && $0.text.isEmpty } == true
            ? Array(file.rows.dropFirst()) : file.rows
        let isLong = rows.count > BlockMetrics.lineLimit && !showsEveryLine
        let shown = isLong && !isExpanded ? Array(rows.prefix(BlockMetrics.previewLines)) : rows
        // The passage among the rows drawn, when its row is one of them.
        let found = passage.flatMap { passage -> DiffPassage? in
            var passage = passage
            passage.row -= file.rows.count - rows.count
            return shown.indices.contains(passage.row) ? passage : nil
        }
        BlockSurface(
            copies: Self.patchText(of: file),
            copyLabel: LocalizedStringResource("Copy diff", comment: "Button in a diff's header: copies the diff as text."),
            hasLabel: true,
            hiddenLineCount: rows.count - shown.count,
            lineCount: rows.count,
            isExpanded: $isExpanded
        ) {
            DiffFileLabel(path: file.path, leadsWithCounts: !showsPath, change: file.change, additions: file.additions, deletions: file.deletions)
        } content: {
            DiffLines(rows: shown, passage: found)
                .readingCodeSize()
        }
    }

    /// The file's lines as patch text: each behind its plus, minus, or space.
    private static func patchText(of file: DiffFile) -> String {
        file.rows.map { row in
            switch row.kind {
            case .added: "+" + row.text
            case .removed: "-" + row.text
            case .context: " " + row.text
            case .hunk: row.text.isEmpty ? "@@" : "@@ " + row.text
            case .note: row.text
            }
        }.joined(separator: "\n")
    }
}

private struct DiffFileLabel: View {
    let path: String?
    /// The caller left the path out, so the counts lead the header. A diff
    /// that merely has no path keeps the header it has with one.
    let leadsWithCounts: Bool
    let change: DiffFile.Change
    let additions: Int
    let deletions: Int

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            if leadsWithCounts {
                countsText
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                changeLabel
                Spacer(minLength: 0)
            } else {
                if let path {
                    BlockLabel(text: path, ink: Theme.inkSecondary)
                        .layoutPriority(-1)
                }
                changeLabel
                Spacer(minLength: 0)
                countsText
                    .font(.system(.caption, design: .monospaced, weight: .regular))
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
        .accessibilityElement(children: .combine)
    }

    private var changeLabel: some View {
        changeWord?
            .textStyle(.caption)
            .foregroundStyle(Theme.inkTertiary)
            .lineLimit(1)
    }

    private var countsText: some View {
        Text(verbatim: counts)
            .lineLimit(1)
            .accessibilityLabel(
                Text("\(additions) added, \(deletions) removed", comment: "VoiceOver: how many lines a diff adds and removes.")
            )
    }

    /// How many lines went in and came out. A side with nothing is left unsaid.
    private var counts: String {
        var counts: [String] = []
        if additions > 0 { counts.append("+\(additions)") }
        if deletions > 0 { counts.append("−\(deletions)") }
        return counts.joined(separator: " ")
    }

    private var changeWord: Text? {
        switch change {
        case .modified: nil
        case .added: Text("New file", comment: "Label on a diff of a file that did not exist before.")
        case .deleted: Text("Deleted", comment: "Label on a diff of a file that was deleted.")
        case .renamed: Text("Renamed", comment: "Label on a diff of a file that was renamed.")
        }
    }
}

/// A diff's lines, as two texts that share one line height: a gutter of
/// line numbers and marks, and the code, which alone scrolls sideways. The
/// tints are drawn behind both, one band a line, so a band runs the
/// surface's full width however far the code is scrolled.
///
/// Two texts and three shapes whatever the diff's length: a transcript
/// scrolls past many diffs, and a view for every line would cost a frame
/// each time one came on screen.
private struct DiffLines: View {
    let rows: [DiffFile.Row]
    /// The passage marked, its row counted among `rows`.
    let passage: DiffPassage?

    // The line box of `TextStyle.code`, set exactly so every band meets its line.
    @ScaledMetric(relativeTo: .footnote) private var lineHeight: CGFloat = 20
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.wrapsToolContent) private var wraps
    @Environment(\.isEnabled) private var isEnabled

    private static let verticalPadding: CGFloat = 6

    var body: some View {
        if wraps { wrappedRows } else { alignedRows }
    }

    private var wrappedRows: some View {
        LazyVStack(alignment: .leading, spacing: 0) {
            ForEach(rows.indices, id: \.self) { index in
                let row = rows[index]
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    if !dynamicTypeSize.isAccessibilitySize, let number = row.newNumber ?? row.oldNumber {
                        Text(verbatim: String(number)).foregroundStyle(Theme.inkTertiary)
                    }
                    Text(verbatim: row.kind == .added ? "+" : row.kind == .removed ? "−" : " ")
                        .foregroundStyle(Theme.inkSecondary)
                    Text(verbatim: row.text.isEmpty && row.kind != .hunk ? " " : Self.drawn(row))
                        .foregroundStyle(row.kind == .hunk || row.kind == .note ? Theme.inkSecondary : Theme.ink)
                        .markdownSelection()
                        .fixedSize(horizontal: false, vertical: true)
                }
                .font(TextStyle.code.font)
                .padding(.horizontal, BlockMetrics.inset)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(row.kind == .added ? Theme.diffAdded : row.kind == .removed ? Theme.diffRemoved : Color.clear)
                .accessibilityElement(children: .ignore)
                .accessibilityLabel(Text(verbatim: Self.spoken(row)))
            }
        }
        .padding(.bottom, BlockMetrics.inset)
    }

    private var alignedRows: some View {
        HStack(alignment: .top, spacing: 0) {
            gutterColumn
            ScrollView(.horizontal) {
                code
                    .foregroundStyle(Theme.ink)
                    .markdownSelection()
                    .fixedSize()
                    .padding(.trailing, BlockMetrics.inset)
                    .disabled(!isEnabled)
            }
            .modifier(SidewaysPan())
        }
        .background(alignment: .topLeading) { passageEnd }
        .font(TextStyle.code.font)
        .lineHeight(.exact(points: lineHeight))
        .padding(.vertical, Self.verticalPadding)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background {
            DiffBands(kinds: rows.map(\.kind), lineHeight: lineHeight, top: Self.verticalPadding)
        }
        .padding(.bottom, BlockMetrics.inset - Self.verticalPadding)
        // Read as one text with a line for each row, each saying what it
        // is, so VoiceOver's rotor steps through the diff line by line.
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Text(verbatim: rows.map(Self.spoken).joined(separator: "\n")))
    }

    private var gutterColumn: some View {
        // At the accessibility sizes the numbers would take the room the code needs.
        Text(verbatim: gutter(showsNumbers: !dynamicTypeSize.isAccessibilitySize))
            .foregroundStyle(Theme.inkSecondary)
            .padding(.leading, BlockMetrics.inset)
            .padding(.trailing, 10)
    }

    @ViewBuilder private var passageEnd: some View {
        if let passage {
            let code = rows.map(Self.drawn).joined(separator: "\n")
            if let found = Range<String.Index>(NSRange(codeRange(of: passage)), in: code) {
                PassageEnd(through: code[..<found.upperBound]) {
                    // Only the gutter's width: its own lines would set the height.
                    gutterColumn.fixedSize().frame(height: 0, alignment: .top)
                }
            }
        }
    }

    /// The passage in UTF-16 units of the code's one text.
    private func codeRange(of passage: DiffPassage) -> Range<Int> {
        let above = rows[..<passage.row].reduce(0) { $0 + Self.drawn($1).utf16.count + 1 }
        return above + passage.text.lowerBound..<above + passage.text.upperBound
    }

    /// A row's line of the code. A hunk that names nothing still has one.
    private static func drawn(_ row: DiffFile.Row) -> String {
        row.kind == .hunk && row.text.isEmpty ? "⋯" : row.text
    }

    /// The gutter, a line for each row: the row's number in the old file,
    /// its number in the new one, and its mark, in columns the monospaced
    /// face keeps aligned. A side the diff gives no numbers for has no
    /// column: an edit has neither, and a new file has no old ones.
    private func gutter(showsNumbers: Bool) -> String {
        func width(_ side: KeyPath<DiffFile.Row, Int?>) -> Int {
            guard showsNumbers, let largest = rows.compactMap({ $0[keyPath: side] }).max() else { return 0 }
            return String(largest).count
        }
        func column(_ number: Int?, width: Int) -> String {
            guard width > 0 else { return "" }
            let digits = number.map(String.init) ?? ""
            return String(repeating: " ", count: width - digits.count) + digits + " "
        }
        let oldWidth = width(\.oldNumber)
        let newWidth = width(\.newNumber)
        return rows.map { row in
            let mark =
                switch row.kind {
                case .added: "+"
                case .removed: "−"
                case .context, .hunk, .note: " "
                }
            return column(row.oldNumber, width: oldWidth) + column(row.newNumber, width: newWidth) + " " + mark
        }.joined(separator: "\n")
    }

    /// The code as one text. A hunk's line names where the hunk is, and
    /// that and a note are set quieter than the code.
    private var code: Text {
        guard passage != nil || rows.contains(where: { $0.kind == .hunk || $0.kind == .note }) else {
            return Text(verbatim: rows.map(\.text).joined(separator: "\n"))
        }
        var code = AttributedString()
        var plain = ""
        func flush() {
            guard !plain.isEmpty else { return }
            code.append(AttributedString(plain))
            plain = ""
        }
        for (index, row) in rows.enumerated() {
            let terminator = index == rows.count - 1 ? "" : "\n"
            switch row.kind {
            case .added, .removed, .context:
                plain += row.text + terminator
            case .hunk, .note:
                flush()
                var quiet = AttributedString(Self.drawn(row) + terminator)
                quiet.swiftUI.foregroundColor = Theme.inkTertiary
                code.append(quiet)
            }
        }
        flush()
        if let passage, let found = Range<AttributedString.Index>(NSRange(codeRange(of: passage)), in: code) {
            code[found].mergeAttributes(.passageMark)
        }
        return Text(code)
    }

    /// A row as VoiceOver reads it. An added or removed line is read behind
    /// its mark, "plus" or "minus", the way a diff is read aloud.
    private static func spoken(_ row: DiffFile.Row) -> String {
        switch row.kind {
        case .added:
            "+ " + row.text
        case .removed:
            "− " + row.text
        case .context, .note:
            row.text
        case .hunk:
            row.text.isEmpty
                ? String(localized: "Further down the file", comment: "VoiceOver: a diff skips unchanged lines here.")
                : String(localized: "Further down the file, in \(row.text)", comment: "VoiceOver: a diff skips to another part of the file. The variable names the part, usually a function.")
        }
    }
}

/// The bands behind a diff's lines: the added and removed tints, and a
/// hairline over a line where the diff skips ahead.
private struct DiffBands: View {
    let kinds: [DiffFile.Row.Kind]
    let lineHeight: CGFloat
    let top: CGFloat

    var body: some View {
        // One shape for each color, however many lines the diff has.
        ZStack {
            Bands(kinds: kinds, kind: .added, lineHeight: lineHeight, top: top, bandHeight: lineHeight)
                .fill(Theme.diffAdded)
            Bands(kinds: kinds, kind: .removed, lineHeight: lineHeight, top: top, bandHeight: lineHeight)
                .fill(Theme.diffRemoved)
            Bands(kinds: kinds, kind: .hunk, lineHeight: lineHeight, top: top, bandHeight: 1)
                .fill(Theme.hairline)
        }
        .accessibilityHidden(true)
    }

    /// A band across the full width at each line of one kind.
    private struct Bands: Shape {
        let kinds: [DiffFile.Row.Kind]
        let kind: DiffFile.Row.Kind
        let lineHeight: CGFloat
        let top: CGFloat
        let bandHeight: CGFloat

        func path(in rect: CGRect) -> Path {
            var path = Path()
            // A hunk that opens the diff has nothing above it to rule off.
            for (index, rowKind) in kinds.enumerated() where rowKind == kind && !(kind == .hunk && index == 0) {
                path.addRect(CGRect(
                    x: rect.minX,
                    y: rect.minY + top + CGFloat(index) * lineHeight,
                    width: rect.width,
                    height: bandHeight
                ))
            }
            return path
        }
    }
}
