import EvenerDesign
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// Rows at the largest accessibility text size: a row wraps to three lines
/// before it cuts, a fold chevron follows the last word, a count line wraps
/// by whole parts, and a patch's file line is the file's name alone.
@MainActor
struct LargestTextRowTests {
    /// The width a row's words get on a phone: the screen less the mark
    /// column and both edges.
    private static let words: CGFloat = 330

    private func rendered(_ view: some View, width: CGFloat = Self.words) throws -> Data {
        let content = view
            .frame(width: width, alignment: .leading)
            .environment(\.dynamicTypeSize, .accessibility5)
        return try #require(ImageRenderer(content: content).uiImage?.pngData())
    }

    private func height(_ view: some View, width: CGFloat = Self.words) -> CGFloat {
        let content = view
            .frame(width: width, alignment: .leading)
            .environment(\.dynamicTypeSize, .accessibility5)
        return UIHostingController(rootView: content)
            .sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude)).height
    }

    private func words(_ count: Int) -> Text {
        Text(verbatim: Array(repeating: "word", count: count).joined(separator: " "))
    }

    @Test func aFoldedRowWrapsToThreeLinesThenCuts() {
        let one = height(FoldLine(words: words(1), isOpen: false))
        let long = height(FoldLine(words: words(40), isOpen: false))
        let longer = height(FoldLine(words: words(80), isOpen: false))
        #expect(long == longer)
        #expect(long > one * 2.5)
        #expect(long < one * 3.5)
    }

    @Test func aFoldedRowsChevronFollowsItsLastWordWhenItIsNotCut() throws {
        // Two lines' worth: wrapped, and not cut.
        let wrapped = words(4)
        #expect(height(FoldLine.text(wrapped, isOpen: false)) > height(FoldLine.text(words(1), isOpen: false)))
        #expect(try rendered(FoldLine(words: wrapped, isOpen: false, foldedLines: 3))
            == rendered(FoldLine.text(wrapped, isOpen: false)))
    }

    @Test func aLinkRowsNameWrapsToThreeLinesThenCuts() {
        func row(_ count: Int) -> some View {
            DestinationRow(
                kind: .job, name: Array(repeating: "word", count: count).joined(separator: " "), standsAlone: true,
                identifier: "row", go: {}) { EmptyView() }
        }
        let one = height(row(1))
        let long = height(row(40))
        #expect(long == height(row(80)))
        #expect(long > one)
    }

    @Test func aCountLineThatWrapsStartsItsSecondPartWithNoDot() throws {
        let tally = ActionTally(count: 5, failed: 2, isRunning: false)
        let line = CountLineWords(tally: tally, isOpen: false)
        // The parts do not fit one line at this size.
        #expect(height(line) > height(FoldLine(words: CountLineWords.count(tally), isOpen: false)))
        let failed = try #require(CountLineWords.failed(tally))
        let stacked = VStack(alignment: .leading, spacing: 0) {
            CountLineWords.count(tally).textStyle(.row).foregroundStyle(Theme.inkSecondary)
            FoldLine.text(failed, isOpen: false)
        }
        #expect(try rendered(line) == rendered(stacked))
    }

    @Test func aPatchsFileLineIsTheFilesNameAloneWrapped() throws {
        func preview(_ path: String) -> some View {
            CallPreviewLinesView(
                preview: CallPreviewLines([path]) { CallPreviewLines.Line(kind: .file, text: AttributedString($0)) },
                identifier: "preview")
        }
        // The same name under different folders reads the same.
        #expect(try rendered(preview("internal/deadletter/replay_test.go"))
            == rendered(preview("cmd/harbor/replay_test.go")))
        // A name longer than a line wraps rather than being cut.
        let name = String(repeating: "x", count: 40) + ".go"
        #expect(height(preview("a/" + name)) > height(preview("a/x.go")))
    }
}
