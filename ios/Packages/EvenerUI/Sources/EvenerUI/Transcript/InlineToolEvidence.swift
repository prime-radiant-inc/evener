import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

/// A read's returned lines as the tool numbered them. The line numbers are
/// the tool's own, so a preview never has to count from an assumed first line.
struct InlineSourcePreview: Equatable {
    struct Line: Equatable {
        var number: Int
        var text: String
    }

    var lines: [Line]
    var hiddenCount: Int

    var lineRange: ClosedRange<Int>? {
        consecutiveRange(lines.map(\.number))
    }
}

/// An edit's changed lines, with the counts the diff itself recorded.
struct InlineDiffPreview: Equatable {
    var lines: [DiffLine]
    var added: Int
    var removed: Int
    var hiddenCount: Int

    /// The lines a single contiguous hunk changes, when the diff carries
    /// real numbers for every one on the same side. An edit synthesized
    /// from old and new strings carries none, and a replacement mixes old
    /// and new numbers, so neither gets a range.
    var lineRange: ClosedRange<Int>? {
        let added = lines.allSatisfy { $0.kind == .added }
        let removed = lines.allSatisfy { $0.kind == .removed }
        guard added || removed else { return nil }
        let numbers = lines.compactMap { line in
            line.kind == .added ? line.newNumber : line.oldNumber
        }
        return numbers.count == lines.count ? consecutiveRange(numbers) : nil
    }
}

private func consecutiveRange(_ numbers: [Int]) -> ClosedRange<Int>? {
    guard let first = numbers.first, let last = numbers.last else { return nil }
    for (left, right) in zip(numbers, numbers.dropFirst()) {
        guard left < Int.max, right == left + 1 else { return nil }
    }
    return first...last
}

/// A shell call's recorded outcome and the output the shell tool returned.
struct InlineCommandPreview: Equatable {
    var exitCode: Int?
    var duration: TimeInterval?
    var completed: Bool
    var output: ShellOutput
}

/// A read's source excerpt, each line behind its recorded number.
struct InlineSourcePreviewView: View {
    let preview: InlineSourcePreview

    var body: some View {
        ToolPreviewSection(title: nil, identifier: "transcript.toolOutput") {
            if let range = preview.lineRange {
                rangeLabel(range)
            }
            VStack(alignment: .leading, spacing: 1) {
                ForEach(preview.lines.indices, id: \.self) { index in
                    let line = preview.lines[index]
                    HStack(alignment: .firstTextBaseline, spacing: 10) {
                        Text(verbatim: numberText(line.number))
                            .foregroundStyle(Theme.inkTertiary)
                        Text(verbatim: line.text.isEmpty ? " " : line.text)
                            .foregroundStyle(Theme.ink)
                    }
                    .textStyle(.code)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                }
            }
            if preview.hiddenCount > 0 {
                Text("^[\(preview.hiddenCount) more line](inflect: true)")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }

    private func rangeLabel(_ range: ClosedRange<Int>) -> some View {
        let label = range.lowerBound == range.upperBound
            ? Text("Line \(range.lowerBound)", comment: "A read preview: the one line it returned.")
            : Text("Lines \(range.lowerBound)–\(range.upperBound)", comment: "A read preview: the lines it returned.")
        return label
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
    }

    /// Numbers in a monospaced gutter keep their right edge aligned without
    /// asking every row to measure the widest number first.
    private func numberText(_ number: Int) -> String {
        let width = preview.lines.map { String($0.number).count }.max() ?? 0
        let digits = String(number)
        return String(repeating: " ", count: max(0, width - digits.count)) + digits
    }
}

/// An edit's changed lines: each marker and line sits on the added or
/// removed tint, so the marker is not the only thing telling them apart.
struct InlineDiffPreviewView: View {
    let preview: InlineDiffPreview

    var body: some View {
        ToolPreviewSection(title: nil, identifier: "transcript.toolChanges") {
            if let range = preview.lineRange {
                Group {
                    if range.lowerBound == range.upperBound {
                        Text("Line \(range.lowerBound)", comment: "An edit preview: the line the change touched.")
                    } else {
                        Text("Lines \(range.lowerBound)–\(range.upperBound)", comment: "An edit preview: the lines the change touched.")
                    }
                }
                .textStyle(.caption)
                .foregroundStyle(Theme.inkSecondary)
            } else {
                Text(verbatim: "+\(preview.added) −\(preview.removed)")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityLabel(Text("\(preview.added) added, \(preview.removed) removed", comment: "VoiceOver: how many lines an edit adds and removes."))
            }
            VStack(alignment: .leading, spacing: 2) {
                ForEach(preview.lines.indices, id: \.self) { index in
                    let line = preview.lines[index]
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(verbatim: line.kind == .added ? "+" : "−")
                            .foregroundStyle(Theme.inkSecondary)
                            .accessibilityHidden(true)
                        Text(verbatim: line.text.isEmpty ? " " : line.text)
                            .foregroundStyle(Theme.ink)
                            .textSelection(.enabled)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    .textStyle(.code)
                    .padding(.horizontal, 6)
                    .padding(.vertical, 2)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(
                        line.kind == .added ? Theme.diffAdded : Theme.diffRemoved,
                        in: RoundedRectangle(cornerRadius: 4, style: .continuous)
                    )
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel(Text(verbatim: (line.kind == .added ? "+ " : "− ") + line.text))
                }
            }
            if preview.hiddenCount > 0 {
                Text("^[\(preview.hiddenCount) more changed line](inflect: true)")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }
}

/// A shell call's outcome: the recorded exit status and duration, then the
/// start of its output, bounded by the compact terminal rendering every
/// other tool result uses.
struct InlineCommandPreviewView: View {
    let preview: InlineCommandPreview
    let scope: SessionScope

    var body: some View {
        ToolPreviewSection(title: nil, identifier: "transcript.toolOutput") {
            if outcome != nil || preview.duration != nil {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    if let outcome {
                        outcome.word
                            .textStyle(.caption)
                            .fontWeight(.medium)
                            .foregroundStyle(outcome.ink)
                        if preview.duration != nil {
                            Text(verbatim: "·").textStyle(.caption).foregroundStyle(Theme.inkTertiary)
                        }
                    }
                    if let duration = preview.duration {
                        Text(verbatim: elapsed(duration))
                            .textStyle(.caption)
                            .foregroundStyle(Theme.inkSecondary)
                    }
                }
            }
            if !preview.output.text.isEmpty {
                ToolResultContent(
                    parts: [.literal(preview.output.text)], compact: true, rendersTerminalOutput: true, scope: scope)
            }
        }
    }

    private var outcome: (word: Text, ink: Color)? {
        if !preview.completed {
            return (Text("Running", comment: "A command preview: the command has not finished."), Signal.working.ink)
        }
        if preview.output.timedOut {
            return (Text("Timed out", comment: "A command preview: the command ran out of time."), Signal.failed.ink)
        }
        if preview.output.stillRunning {
            return (Text("Still running", comment: "A command preview: the command outlived the wait and kept running as a job."), Theme.inkSecondary)
        }
        if let code = preview.exitCode {
            return (Text("Exit \(code)", comment: "A command preview: the command's recorded exit status. The variable is the status number."), Theme.inkSecondary)
        }
        return nil
    }
}
