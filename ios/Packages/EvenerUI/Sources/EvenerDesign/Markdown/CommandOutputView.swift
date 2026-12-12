import EvenerMarkdown
import SwiftUI

/// What a command printed: SF Mono on the inset surface, in the inks its
/// terminal colors fold into.
///
/// The interface has three hues and they mean agent state. Output is the
/// one other place they appear, and they keep their meaning there: red is
/// what failed, green what passed, amber what warns. Every other terminal
/// color is a weight of ink.
public struct CommandOutputView: View {
    private let output: TerminalOutput
    private let command: String?
    private let exitStatus: Int?
    private let surface: BlockSurfaceStyle
    private let title: LocalizedStringResource?

    @State private var isExpanded = false
    @Environment(\.blocksShowEveryLine) private var showsEveryLine

    /// - Parameters:
    ///   - output: The output, read away from the main actor.
    ///   - command: The command line that printed it, shown in the header.
    ///   - exitStatus: The command's exit status, shown in the header when
    ///     given. Leave it nil while the command runs.
    ///   - title: A section heading for full output on a page with its own Copy action.
    public init(_ output: TerminalOutput, command: String? = nil, exitStatus: Int? = nil, surface: BlockSurfaceStyle = .inset,
                title: LocalizedStringResource? = nil) {
        self.output = output
        self.command = command
        self.exitStatus = exitStatus
        self.surface = surface
        self.title = title
    }

    public var body: some View {
        if let title {
            VStack(alignment: .leading, spacing: 8) {
                Text(title)
                    .font(.subheadline.weight(.semibold))
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityAddTraits(.isHeader)
                MonospacedLines(text: Text(AttributedString(terminalLines: output.lines)), inset: false)
            }
        } else {
            block
        }
    }

    private var block: some View {
        let lineCount = output.lines.count
        let isLong = lineCount > BlockMetrics.lineLimit && !showsEveryLine
        let shown = isLong && !isExpanded ? output.lines.prefix(BlockMetrics.previewLines) : output.lines[...]
        let hasLabel = command != nil || exitStatus != nil
        return BlockSurface(
            copies: output.plainText,
            copyLabel: LocalizedStringResource("Copy output", comment: "Button on a block of command output: copies the output."),
            hasLabel: hasLabel,
            hiddenLineCount: lineCount - shown.count,
            lineCount: lineCount,
            style: surface,
            isExpanded: $isExpanded
        ) {
            CommandLabel(command: command, exitStatus: exitStatus)
        } content: {
            MonospacedLines(
                text: Text(AttributedString(terminalLines: shown)),
                clearsCopyControl: !hasLabel
            )
        }
    }
}

extension AttributedString {
    /// Lines of terminal output as one text, each run in the ink and weight
    /// its style names: red what failed, green what passed, amber what
    /// warns, and every other terminal color a weight of ink. Set it in
    /// `TextStyle.code`.
    public init(terminalLines lines: some Sequence<[TerminalOutput.Run]>) {
        var text = AttributedString()
        var plain = ""
        func flush() {
            guard !plain.isEmpty else { return }
            text.append(AttributedString(plain))
            plain = ""
        }
        for (offset, line) in lines.enumerated() {
            if offset > 0 { plain += "\n" }
            var column = 0
            for run in line {
                let runText = Self.expandingTabs(run.text, from: &column)
                // Most output is plain; it is gathered and appended once.
                guard run.style != TerminalStyle() else {
                    plain += runText
                    continue
                }
                flush()
                var piece = AttributedString(runText)
                piece.swiftUI.foregroundColor = run.style.isHidden ? .clear : Self.color(of: run.style.ink)
                if let ground = run.style.ground { piece.swiftUI.backgroundColor = Self.color(of: ground) }
                var font = TextStyle.code.font
                if run.style.isBold { font = font.weight(.semibold) }
                if run.style.isItalic { font = font.italic() }
                if run.style.isBold || run.style.isItalic { piece.swiftUI.font = font }
                if run.style.isUnderlined { piece.swiftUI.underlineStyle = .single }
                if run.style.isStruckThrough { piece.swiftUI.strikethroughStyle = .single }
                text.append(piece)
            }
        }
        flush()
        self = text
    }

    /// `text` with each tab turned into the spaces that reach the next
    /// eight-column stop, as a terminal sets it. Text lays a tab past its
    /// last tab stop out as a line break, which would wrap a long line of
    /// output that must scroll sideways instead. `column` is where `text`
    /// starts on its line, and is moved to where it ends.
    private static func expandingTabs(_ text: String, from column: inout Int) -> String {
        guard text.contains("\t") else {
            column += text.count
            return text
        }
        var expanded = ""
        for character in text {
            if character == "\t" {
                let width = 8 - column % 8
                expanded += String(repeating: " ", count: width)
                column += width
            } else {
                expanded.append(character)
                column += 1
            }
        }
        return expanded
    }

    private static func color(of ink: TerminalStyle.Ink) -> Color {
        switch ink {
        case .primary: Theme.ink
        case .secondary: Theme.inkSecondary
        case .tertiary: Theme.inkTertiary
        case .hue(let hue): signal(for: hue).ink
        case .onInk: Theme.onInk
        }
    }

    private static func color(of ground: TerminalStyle.Ground) -> Color {
        switch ground {
        case .wash: Theme.wash
        case .ink: Theme.ink
        case .tint(let hue): signal(for: hue).tint
        }
    }

    private static func signal(for hue: TerminalStyle.Hue) -> Signal {
        switch hue {
        case .red: .failed
        case .green: .working
        case .amber: .needsYou
        }
    }
}

private struct CommandLabel: View {
    let command: String?
    let exitStatus: Int?

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            if let command {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Text(verbatim: "$")
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                    Text(verbatim: command)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(1)
                        .truncationMode(.tail)
                }
                .font(.system(.caption, design: .monospaced, weight: .regular))
                .layoutPriority(-1)
            }
            Spacer(minLength: 0)
            if let exitStatus {
                ExitStatusLabel(status: exitStatus)
            }
        }
    }
}

/// A command's exit status. Zero is said quietly. Anything else is said in
/// the failed ink behind a cross, so it does not rest on the color.
private struct ExitStatusLabel: View {
    let status: Int

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 4) {
            if status != 0 {
                Image(systemName: "xmark")
                    .font(.system(.caption2, design: .default, weight: .bold))
                    .accessibilityHidden(true)
            }
            Text("Exit \(status)", comment: "A command's exit status, in the header of its output. The variable is the status number.")
                .font(.system(.caption, design: .monospaced, weight: status == 0 ? .regular : .semibold))
                .lineLimit(1)
        }
        .foregroundStyle(status == 0 ? Theme.inkTertiary : Signal.failed.ink)
        .accessibilityElement(children: .combine)
    }
}
