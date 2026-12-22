import EvenerDesign
import SwiftUI

/// Where a destination row goes.
enum DestinationKind {
    case job, watch, agent

    /// A destination row's identifier: the area, `go`, the kind, and the
    /// thing's id when the area holds more than one of a kind, as in
    /// `transcript.go.agent.<ref>`.
    func identifier(_ area: String, _ id: String? = nil) -> String {
        let kind =
            switch self {
            case .job: "job"
            case .watch: "watch"
            case .agent: "agent"
            }
        return ["\(area).go.\(kind)", id].compactMap { $0 }.joined(separator: ".")
    }
}

/// A row that goes to where a job, a watch or an agent lives: its log, its
/// details, its conversation. One target, one destination.
///
/// Its words read as one sentence: what happened, or the bare kind where
/// nothing happened, in the app's voice and secondary ink, then the thing's
/// name in primary ink. A little evidence may sit under them inside the same
/// target. A forward chevron at the trailing edge, level with the first
/// line, says it goes somewhere; a row that goes nowhere has none and is not
/// a button. What unfolds in place carries its chevron after its words
/// instead (`FoldLine`).
struct DestinationRow<Evidence: View>: View {
    let kind: DestinationKind
    /// What happened, in place of the bare kind.
    var event: Text?
    let name: String?
    /// The state of what the row goes to, marked in the column ahead of the
    /// words of a row that stands alone.
    var signal: Signal?
    /// The glyph of the work the row stands for, in the column of a row that
    /// stands alone and carries no state.
    var symbol: String?
    /// The work is still in flight: the working mark stands in its glyph's
    /// place, as on every running call, and the words keep their ink.
    var inFlight = false
    /// Whether the row is one of the conversation's own rows, with the mark
    /// column ahead of its words. A row inside what another row opened, or
    /// on another screen, starts at its container's edge.
    var standsAlone = false
    let identifier: String
    let go: (() -> Void)?
    @ViewBuilder var evidence: Evidence
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.readingTextScale) private var readingScale

    /// The space above and below the words of a row inside another row,
    /// which they fill only at the largest text sizes.
    private static var nestedInset: CGFloat { 6 }

    var body: some View {
        if let go {
            Button(action: go) { row(goes: true) }
                .buttonStyle(.plain)
                .accessibilityHint(hint)
                .accessibilityIdentifier(identifier)
        } else {
            row(goes: false)
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier(identifier)
        }
    }

    @ViewBuilder private func row(goes: Bool) -> some View {
        if standsAlone {
            RowSlot {
                if let signal {
                    StatusMark(signal)
                } else if inFlight {
                    StatusMark(.working)
                } else if let symbol {
                    RowGlyph(symbol: symbol)
                }
            } words: {
                line(goes: goes)
            }
        } else {
            line(goes: goes)
                .padding(.vertical, Self.nestedInset)
                .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
                .linkTarget()
        }
    }

    /// The row's words with its evidence under them, and the chevron of a
    /// row that goes somewhere at the trailing edge of the first line.
    private func line(goes: Bool) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 7) {
            VStack(alignment: .leading, spacing: 3) {
                words
                    .textStyle(standsAlone ? .row : .supporting)
                    .foregroundStyle(signal?.ink ?? Theme.inkSecondary)
                    .multilineTextAlignment(.leading)
                    .lineLimit(nameLines(goes: goes))
                    .fixedSize(horizontal: false, vertical: true)
                evidence
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if goes {
                Image(systemName: "chevron.forward")
                    // Beside a conversation's row it follows the reading
                    // text size, as the row's words do.
                    .font(TextStyle.mark.font.scaled(by: standsAlone ? readingScale : 1))
                    .foregroundStyle(Theme.inkTertiary)
                    .accessibilityHidden(true)
            }
        }
    }

    /// How many lines the row's words may take; nil is all they need.
    ///
    /// A name can be a whole sentence, and the row stays a glance: a
    /// conversation's own row that goes somewhere is one line, as every row
    /// there is, and any other row is two. At accessibility sizes a line
    /// holds only a few words, so a conversation's own row that goes
    /// somewhere wraps to three lines before it cuts, and any other row
    /// wraps to show them all.
    private func nameLines(goes: Bool) -> Int? {
        if dynamicTypeSize.isAccessibilitySize { return standsAlone && goes ? 3 : nil }
        return standsAlone && goes ? 1 : 2
    }

    private var words: Text {
        let lead = event ?? kindWord
        guard let name else { return lead }
        let named = Text(verbatim: name).foregroundStyle(Theme.ink)
        return Text("\(lead) \(named)", comment: "A row that opens a job, watch or agent: what happened, then its name.")
    }

    private var kindWord: Text {
        switch kind {
        case .job: Text("Job", comment: "A row that opens a job's log, before the job's name.")
        case .watch: Text("Watch", comment: "A row that opens a watch's details, before the watch's name.")
        case .agent: Text("Agent", comment: "A row that opens an agent's conversation, before the agent's name.")
        }
    }

    private var hint: Text {
        switch kind {
        case .job: Text("Opens the job log")
        case .watch: Text("Opens watch details")
        case .agent: Text("Opens the agent’s conversation")
        }
    }
}

extension DestinationRow where Evidence == EmptyView {
    init(kind: DestinationKind, event: Text? = nil, name: String?, identifier: String, go: (() -> Void)?) {
        self.init(kind: kind, event: event, name: name, identifier: identifier, go: go) {
            EmptyView()
        }
    }
}
