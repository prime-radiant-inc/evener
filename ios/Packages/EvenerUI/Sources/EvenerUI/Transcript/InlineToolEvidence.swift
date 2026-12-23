import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// A few lines of what a call read, changed or printed, and how many more
/// its full details hold.
struct CallPreviewLines: Equatable {
    struct Line: Equatable {
        enum Kind: Equatable {
            /// A line of a file or of output.
            case plain
            case added, removed
            /// The path of the file whose changed lines follow, in a patch
            /// that changes several files or adds, deletes or moves one.
            case file
            /// The path of a file the patch deletes.
            case deletedFile

            /// The mark ahead of an added or removed line, or a deleted
            /// file's path.
            var marker: String? {
                switch self {
                case .added: "+"
                case .removed, .deletedFile: "−"
                case .plain, .file: nil
                }
            }

            /// The line names a file rather than holding a line of one.
            var namesFile: Bool { self == .file || self == .deletedFile }
        }

        var kind = Kind.plain
        /// The line's number in its file, as a read returned it. The numbers
        /// are the tool's own, so a preview never counts from an assumed
        /// first line.
        var number: Int?
        var text: AttributedString
        /// The whole path of the file the line names, which `text` may hold
        /// only the start of; nil for a line that names none.
        var path: String?

        /// The line as VoiceOver reads it: its number, its marker, then its
        /// words, each where the line has one. A file's line is read with its
        /// whole path, whose end names the file.
        var spoken: String {
            [number.map { String($0) }, kind.marker, path ?? String(text.characters)]
                .compactMap { $0 }.joined(separator: " ")
        }
    }

    var lines: [Line]
    /// How many lines the preview leaves out.
    var hidden: Int
    /// An error's lines wrap; any other line is cut at the block's edge.
    var wrapsLines: Bool

    /// The lines of `source` a preview shows, each made by `line`: the
    /// first of a file or a diff, the last of output.
    init<Source>(_ source: [Source], of content: PreviewWindow.Content = .code, line: (Source) -> Line) {
        let window = PreviewWindow(lines: source.count, of: content)
        lines = source[window.shown].map(line)
        hidden = window.hidden
        wrapsLines = content == .error
    }

    /// The lines of plain text. Code keeps every line it has, blank ones
    /// included; anything else loses the empty lines it ends in. Terminal
    /// output is read whole by the reader its full details use, before its
    /// lines are windowed, so the preview's lines are the full details'
    /// lines whatever controls the text holds.
    init(text: String, of content: PreviewWindow.Content, rendersTerminalOutput: Bool = false) {
        if rendersTerminalOutput {
            var rows = TerminalOutput(parsing: text).lines
            while let last = rows.last, last.allSatisfy({ $0.text.allSatisfy(\.isWhitespace) }) { rows.removeLast() }
            self.init(rows, of: content) { Line(text: AttributedString(terminalLines: CollectionOfOne(Self.cut($0)))) }
        } else {
            var rows = Self.lines(of: text)
            if content == .code {
                // A final newline ends the last line and starts none.
                if rows.last?.isEmpty == true { rows.removeLast() }
            } else {
                while let last = rows.last, last.allSatisfy(\.isWhitespace) { rows.removeLast() }
            }
            self.init(rows, of: content) { Line(text: AttributedString(Self.cut(String($0)))) }
        }
    }

    /// The text's lines, found byte by byte so that long output is not read
    /// character by character. A line ending in a carriage return before
    /// its newline loses it.
    private static func lines(of text: String) -> [Substring] {
        text.utf8.split(separator: UInt8(ascii: "\n"), omittingEmptySubsequences: false).map { bytes in
            let line = Substring(bytes)
            return line.utf8.last == UInt8(ascii: "\r") ? line.dropLast() : line
        }
    }

    /// How much of a line a preview holds: more than the block shows before
    /// its edge. The call's full details hold the whole line.
    private static let keptCharacters = 320

    /// What a preview holds of a line: its first 320 characters.
    static func cut(_ text: String) -> String {
        cut(text, to: keptCharacters)
    }

    /// What a preview holds of a line of terminal output: its first 320
    /// characters of text, each in its own style.
    private static func cut(_ runs: [TerminalOutput.Run]) -> [TerminalOutput.Run] {
        var left = keptCharacters
        var kept: [TerminalOutput.Run] = []
        for run in runs where left > 0 {
            let text = cut(run.text, to: left)
            left -= text.count
            kept.append(TerminalOutput.Run(text: text, style: run.style))
        }
        return kept
    }

    private static func cut(_ text: String, to count: Int) -> String {
        let start = text.prefix(count)
        return start.endIndex == text.endIndex ? text : String(start)
    }
}

/// A shell call's recorded outcome.
struct InlineCommandPreview: Equatable {
    var exitCode: Int?
    var duration: TimeInterval?
    var completed: Bool
    var output: ShellOutput
}

/// A call's preview in the code style. A line is cut at the block's edge,
/// except an error's, which wraps to at most three drawn lines. An added or
/// removed line sits on a tint that runs the block's whole width, so its
/// marker is not the only thing telling the two apart.
struct CallPreviewLinesView: View {
    let preview: CallPreviewLines
    let identifier: String
    @Environment(\.dynamicTypeSize) private var textSize

    var body: some View {
        let width = preview.lines.compactMap(\.number).map { String($0).count }.max() ?? 0
        VStack(alignment: .leading, spacing: 0) {
            ForEach(preview.lines.indices, id: \.self) { index in
                let line = preview.lines[index]
                // At accessibility sizes a path's middle would leave a few
                // letters of it, so a file's line is the file's name alone,
                // wrapped wherever a line ends, after its mark if the patch
                // deletes the file. Its words are not the path, so they are
                // not selectable: touch and hold anywhere on the line copies
                // the path.
                if textSize.isAccessibilitySize, let path = line.path {
                    row(line, width: width) {
                        Text(verbatim: breakableAnywhere(path.split(separator: "/").last.map(String.init) ?? path))
                    }
                    .contentShape(Rectangle())
                    .copiesOnLongPress(path)
                } else {
                    // A line can be selected to copy what the preview holds
                    // of it, past the block's edge: its first 320
                    // characters. The full details hold the whole line.
                    row(line, width: width) {
                        Text(line.text.characters.isEmpty ? AttributedString(" ") : line.text)
                            .textSelection(.enabled)
                    }
                    .lineLimit(preview.wrapsLines ? 3 : 1)
                }
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }

    /// One line of the preview: its number and its marker, where it has
    /// them, then its words, on its tint.
    private func row(_ line: CallPreviewLines.Line, width: Int, @ViewBuilder words: () -> some View) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            if let number = line.number {
                Text(verbatim: numberText(number, width: width)).foregroundStyle(Theme.inkTertiary)
            }
            if let marker = line.kind.marker {
                Text(verbatim: marker).foregroundStyle(Theme.inkSecondary)
            }
            words().foregroundStyle(line.kind.namesFile ? Theme.inkSecondary : Theme.ink)
        }
        .textStyle(.code)
        // A file's line is cut in its middle, so the file's name at its end
        // survives; any other line is cut at its end.
        .truncationMode(line.kind.namesFile ? .middle : .tail)
        .frame(maxWidth: .infinity, alignment: .leading)
        // Selectable text reaches past its line; VoiceOver's frame is the
        // line itself.
        .contentShape(.accessibility, Rectangle())
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(Text(verbatim: line.spoken))
        .accessibilityAddTraits(.isStaticText)
        .accessibilityIdentifier("transcript.preview.line")
        .padding(.horizontal, callBlockInset)
        // Square: a bare style would take the block's rounded corners on
        // every line.
        .background(tint(line.kind), in: Rectangle())
        .padding(.horizontal, -callBlockInset)
    }

    private func tint(_ kind: CallPreviewLines.Line.Kind) -> Color {
        switch kind {
        case .added: Theme.diffAdded
        case .removed: Theme.diffRemoved
        case .plain, .file, .deletedFile: .clear
        }
    }

    /// Numbers in a monospaced gutter keep their right edge aligned without
    /// asking every row to measure the widest number first.
    private func numberText(_ number: Int, width: Int) -> String {
        let digits = String(number)
        return String(repeating: " ", count: max(0, width - digits.count)) + digits
    }
}
