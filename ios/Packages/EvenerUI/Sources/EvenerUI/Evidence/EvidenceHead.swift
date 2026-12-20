import EvenerDesign
import HighlightSwift
import SwiftUI

/// The head every evidence page opens with: what the call acted on in SF
/// Mono, the agent's intent as its row set it, then one line of facts with
/// the state first. It reads as the call's row opened all the way.
struct EvidenceHead: View {
    /// What the call acted on: a path, a command, a pattern, an agent's
    /// name, a tool's name.
    var subject: String?
    /// The copy action a long press on the subject offers.
    var subjectCopyLabel: LocalizedStringResource?
    /// Whether the subject is a shell command, set in its syntax colours.
    var subjectIsCommand = false
    var intent: String?
    var state: EvidenceStateWords?
    var facts: Text?
    var identifier = "evidence.header"
    var subjectIdentifier = "evidence.subject"
    /// The facts line's own identifier, for a page whose facts line holds
    /// what used to be its own fields.
    var factsLineIdentifier: String?

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if let subject {
                subjectText(subject)
                    .textStyle(.code)
                    .textSelection(.enabled)
                    .fixedSize(horizontal: false, vertical: true)
                    .contextMenu {
                        if let subjectCopyLabel { CopyMenuItem(subjectCopyLabel, text: subject) }
                    }
                    .accessibilityIdentifier(subjectIdentifier)
            }
            if let intent {
                Text(verbatim: intent)
                    .textStyle(.aside)
                    .italic()
                    .foregroundStyle(Theme.inkSecondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .padding(.top, Space.xs)
                    .accessibilityIdentifier("evidence.intent")
            }
            if state != nil || facts != nil {
                if let factsLineIdentifier {
                    factsLine
                        .accessibilityElement(children: .contain)
                        .accessibilityIdentifier(factsLineIdentifier)
                } else {
                    factsLine
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier)
    }

    @ViewBuilder private func subjectText(_ subject: String) -> some View {
        if subjectIsCommand {
            CodeText(subject).highlightLanguage(.bash)
        } else {
            Text(verbatim: subject).foregroundStyle(Theme.ink)
        }
    }

    /// The state, then the facts. At the accessibility sizes each takes the
    /// line's width, the facts under the state.
    private var factsLine: some View {
        let stacked = dynamicTypeSize.isAccessibilitySize
        let layout = stacked
            ? AnyLayout(VStackLayout(alignment: .leading, spacing: Space.xxs))
            : AnyLayout(HStackLayout(alignment: .firstTextBaseline, spacing: Space.s))
        return layout {
            if let state { EvidenceState(state) }
            if let facts {
                Group {
                    if state == nil || stacked {
                        facts
                    } else {
                        Text("· \(facts)", comment: "Evidence: the facts after a call's state, such as how long it took.")
                    }
                }
                .textStyle(.caption)
                .foregroundStyle(Theme.inkTertiary)
                .fixedSize(horizontal: false, vertical: true)
                .accessibilityIdentifier("evidence.facts")
            }
        }
        .padding(.vertical, Space.m)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget, alignment: .leading)
    }
}

/// A call's state in words, with the mark of its signal: the ring while it
/// runs, the diamond when it failed, and no mark when it ended as it should.
struct EvidenceStateWords {
    var signal: Signal?
    let word: Text
}

/// A call's state on the facts line. A failure's words are in the failed
/// ink beside the diamond; every other state's are plain secondary ink, the
/// ring alone carrying the working colour.
struct EvidenceState: View {
    let state: EvidenceStateWords

    init(_ state: EvidenceStateWords) {
        self.state = state
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: Space.s) {
            if let signal = state.signal {
                FirstLineMark(signal: signal)
            }
            if state.signal == .failed {
                state.word
                    .textStyle(.state)
                    .foregroundStyle(Signal.failed.ink)
            } else {
                state.word
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
        .fixedSize(horizontal: false, vertical: true)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("evidence.state")
    }
}

/// A status mark centred on the first line of words in `TextStyle.state`
/// beside it, so it stays with that line when the words wrap at large text
/// sizes. Set it in an `HStack` aligned on `.firstTextBaseline`.
private struct FirstLineMark: View {
    let signal: Signal

    var body: some View {
        // The hidden letter gives the stack one line's height and its
        // baseline; the mark, which has no baseline, is centred on it.
        ZStack(alignment: .leading) {
            Text(verbatim: "X")
                .textStyle(.state)
                .hidden()
            StatusMark(signal)
        }
    }
}

/// A row on an evidence page: the glyph of what it is in the mark column,
/// then its words. A hairline from the words' edge sets it off from what is
/// above it.
struct EvidenceRow<Words: View>: View {
    let symbol: String
    @ViewBuilder let words: Words
    private let column = MarkColumn()

    var body: some View {
        RowSlot {
            RowGlyph(symbol: symbol)
        } words: {
            words
        }
        .overlay(alignment: .top) {
            Hairline().padding(.leading, column.width)
        }
    }
}

/// A row that goes somewhere, with its words in secondary ink and, at the
/// trailing edge of the first line, the chevron of another page or the
/// arrow of leaving Evener.
struct EvidenceLinkRow: View {
    let symbol: String
    let words: Text
    var end: OverviewRowEnd = .push

    var body: some View {
        EvidenceRow(symbol: symbol) {
            OverviewRowLines(end: end) {
                words
                    .textStyle(.row)
                    .foregroundStyle(Theme.inkSecondary)
            }
        }
    }
}
