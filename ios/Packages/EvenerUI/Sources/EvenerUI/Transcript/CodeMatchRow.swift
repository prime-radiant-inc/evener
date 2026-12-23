import EvenerCore
import EvenerDesign
import SwiftUI

/// A reply's code block with the match Find is on, or the one it left, in
/// one piece. A match in sight is marked in the block. One the block cuts
/// off with its later lines, or that runs off its side, has its line under
/// the block, in the block's face.
///
/// One row of the transcript whichever it is, so a tap on the block's own
/// Show all moves the mark into the block and keeps the block open.
struct CodeMatchRow: View {
    let block: TranscriptBlock
    let match: TranscriptMatch
    let words: String
    /// Whether the reply's clock belongs to the match, not to its first block.
    let navigating: Bool
    let scope: SessionScope
    let shelf: TranscriptImageShelf
    let openImage: (AttachmentImage) -> Void

    @State private var isHidden = false

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            TranscriptBlockView(block: source, isFound: !isHidden, findWords: words,
                                scope: scope, shelf: shelf, openImage: openImage)
                .equatable()
                .environment(\.codePassage, match.utf16Range)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier(isHidden ? "" : "find.passage")
                .backgroundPreferenceValue(PassageLine.self) { line in
                    GeometryReader { proxy in
                        // By its width, not its place, so that scrolling the
                        // code sideways moves nothing under the finger.
                        let hidden = line.map { proxy[$0].width > proxy.size.width } ?? true
                        Color.clear.onChange(of: hidden, initial: true) { isHidden = hidden }
                    }
                }
                .transformPreference(PassageLine.self) { if isHidden { $0 = nil } }
            if isHidden {
                FindPassage(result: match, isCurrent: true, words: words)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .modifier(TranscriptTime(timestamp: navigating ? block.timestamp : nil))
                    .textStyle(.code)
                    .padding(.vertical, 8)
                    .anchorPreference(key: PassageLine.self, value: .bounds) { $0 }
            }
        }
    }

    /// The block, without the clock while that stands beside the line under it.
    private var source: TranscriptBlock {
        var source = block
        if isHidden, navigating { source.timestamp = nil }
        return source
    }
}

extension TranscriptBlock {
    /// Whether the block is a code block of a reply.
    @MainActor var isCode: Bool {
        guard case .prose(let reply) = content, case .codeBlock? = reply.row?.content else { return false }
        return true
    }
}
