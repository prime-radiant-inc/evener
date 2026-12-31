import EvenerDesign
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// Rows at the largest text size the app draws: a row wraps to three lines
/// before it cuts, a fold chevron follows the last word, a count line wraps
/// by whole parts, a folded thought leaves its count for its opened line, and
/// a patch's file line is the file's name alone.
@MainActor
struct LargestTextRowTests {
    /// The width a row's words get on a phone: the screen less the mark
    /// column and both edges.
    private static let words: CGFloat = 330

    private func rendered(
        _ view: some View, width: CGFloat = Self.words, size: DynamicTypeSize = .largestDrawn
    ) throws -> Data {
        let content = view
            .frame(width: width, alignment: .leading)
            .environment(\.dynamicTypeSize, size)
        return try #require(drawnPicture(of: content).pngData())
    }

    private func height(
        _ view: some View, width: CGFloat = Self.words, size: DynamicTypeSize = .largestDrawn
    ) -> CGFloat {
        let content = view
            .frame(width: width, alignment: .leading)
            .environment(\.dynamicTypeSize, size)
        return UIHostingController(rootView: content)
            .sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude)).height
    }

    /// The view drawn at one pixel a point.
    private func image(_ view: some View, width: CGFloat = Self.words) throws -> CGImage {
        let content = view
            .frame(width: width, alignment: .leading)
            .environment(\.dynamicTypeSize, .largestDrawn)
        return try #require(drawnPicture(of: content).cgImage)
    }

    /// The alpha of each pixel of `rect` in `image`, row by row.
    private func alpha(_ image: CGImage, _ rect: CGRect) throws -> [[UInt8]] {
        let crop = try #require(image.cropping(to: rect))
        var bytes = [UInt8](repeating: 0, count: crop.width * crop.height * 4)
        bytes.withUnsafeMutableBytes { buffer in
            let context = CGContext(
                data: buffer.baseAddress, width: crop.width, height: crop.height, bitsPerComponent: 8,
                bytesPerRow: crop.width * 4, space: CGColorSpaceCreateDeviceRGB(),
                bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
            context?.draw(crop, in: CGRect(x: 0, y: 0, width: crop.width, height: crop.height))
        }
        return (0..<crop.height).map { row in (0..<crop.width).map { bytes[(row * crop.width + $0) * 4 + 3] } }
    }

    /// The rows of `image` with ink in its trailing `width` points.
    private func inkedRows(_ image: CGImage, trailing width: Int) throws -> [Int] {
        let pixels = try alpha(image, CGRect(x: image.width - width, y: 0, width: width, height: image.height))
        return pixels.indices.filter { pixels[$0].contains { $0 > 0 } }
    }

    /// The columns of `image` with ink.
    private func inkedColumns(_ image: CGImage) throws -> [Int] {
        let pixels = try alpha(image, CGRect(x: 0, y: 0, width: image.width, height: image.height))
        return (0..<image.width).filter { column in pixels.contains { $0[column] > 0 } }
    }

    private func opening(_ count: Int) -> String {
        Array(repeating: "word", count: count).joined(separator: " ")
    }

    private func words(_ count: Int) -> Text {
        Text(verbatim: opening(count))
    }

    @Test func aFoldedRowWrapsToThreeLinesThenCuts() {
        let one = height(FoldLine(words: words(1), isOpen: false))
        let long = height(FoldLine(words: words(40), isOpen: false))
        let longer = height(FoldLine(words: words(80), isOpen: false))
        #expect(long == longer)
        #expect(long > one * 2.5)
        #expect(long < one * 3.5)
    }

    @Test func anOpenRowShowsAllItsWords() throws {
        let folded = height(FoldLine(words: words(40), isOpen: false))
        let open = height(FoldLine(words: words(40), isOpen: true))
        #expect(open > folded)
        #expect(height(FoldLine(words: words(80), isOpen: true)) > open)
        #expect(try rendered(FoldLine(words: words(40), isOpen: true))
            == rendered(FoldLine.text(words(40), isOpen: true).fixedSize(horizontal: false, vertical: true)))
    }

    @Test func atTheDefaultSizeAFoldedRowIsOneLine() {
        let one = height(FoldLine(words: words(1), isOpen: false), size: .large)
        #expect(height(FoldLine(words: words(40), isOpen: false), size: .large) == one)
        #expect(height(FoldLine(words: words(40), failure: failure, isOpen: false), size: .large) == one)
    }

    @Test func aFoldedRowsChevronFollowsItsLastWordWhenItIsNotCut() throws {
        // Two lines' worth: wrapped, and not cut.
        let wrapped = words(5)
        #expect(height(FoldLine.text(wrapped, isOpen: false)) > height(FoldLine.text(words(1), isOpen: false)))
        #expect(try rendered(FoldLine(words: wrapped, isOpen: false))
            == rendered(FoldLine.text(wrapped, isOpen: false)))
    }

    private func linkRow(_ name: String) -> some View {
        DestinationRow(kind: .job, name: name, standsAlone: true, identifier: "row", go: {}) { EmptyView() }
    }

    @Test func aLinkRowsWordsWrapToExactlyThreeLinesThenCut() {
        /// A name that takes `count` lines on its own.
        func lines(_ count: Int) -> String { Array(repeating: "word", count: count).joined(separator: "\n") }
        let long = Array(repeating: "word", count: 40).joined(separator: " ")
        #expect(height(linkRow(lines(2))) < height(linkRow(lines(3))))
        #expect(height(linkRow(long)) == height(linkRow(lines(3))))
    }

    @Test func aWrappedLinkRowsChevronStaysOnItsFirstLine() throws {
        // The trailing column holds only the chevron.
        let column = 12
        let one = try inkedRows(image(linkRow("word")), trailing: column)
        let wrapped = try inkedRows(image(linkRow(Array(repeating: "word", count: 40).joined(separator: " "))),
                                    trailing: column)
        #expect(!one.isEmpty)
        #expect(wrapped == one)
    }

    /// A count line's whole width on a phone: the screen less both edges.
    private static let countLine: CGFloat = 370

    @Test func aCountLineThatWrapsStartsItsSecondLineWithTheFailedCount() throws {
        // Three digits each, so the two counts do not fit one line.
        let tally = ActionTally(count: 240, failed: 200, isRunning: false)
        let line = try image(ActionGroupLine(tally: tally, isOpen: false, toggle: {}), width: Self.countLine)
        // The bare number of failures at the conversation's reading edge.
        let number = try image(
            Text(verbatim: String(tally.failed)).textStyle(.row).foregroundStyle(Signal.failed.ink),
            width: Self.countLine)
        let inset = Int(Metrics.rowLineInset)
        let lineHeight = number.height
        try #require(line.height >= 2 * (inset + lineHeight))
        // It starts the count line's second line.
        let width = try #require(inkedColumns(number).last) + 1
        let start = try alpha(line, CGRect(x: 0, y: inset + lineHeight, width: width, height: lineHeight))
        #expect(try start == alpha(number, CGRect(x: 0, y: 0, width: width, height: lineHeight)))
    }

    @Test func aCountLineThatFitsKeepsItsDot() throws {
        let tally = ActionTally(count: 5, failed: 2, isRunning: false)
        let wide: CGFloat = 2000
        let line = ActionGroupLine(tally: tally, isOpen: false, toggle: {})
        let count = ActionGroupLine.count(tally)
        #expect(height(line, width: wide) == height(count.textStyle(.row), width: wide) + 2 * Metrics.rowLineInset)
        let failed = try #require(ActionGroupLine.failed(tally))
        /// The count starts at the reading edge, with its failed mark at the far end.
        func row(_ words: some View) -> some View {
            HStack(alignment: .top, spacing: 0) {
                words.padding(.vertical, Metrics.rowLineInset)
                Spacer(minLength: 0)
                RowSlotMark(signal: .failed, identifier: "mark")
            }
        }
        let drawn = try rendered(line, width: wide)
        #expect(try drawn == rendered(row(FoldLine(words: count, failure: failed, isOpen: false)), width: wide))
        // The same row without the dot is another picture.
        let undotted = Text("\(count) \(failed.foregroundStyle(Signal.failed.ink))")
        #expect(try drawn != rendered(row(FoldLine.text(undotted, isOpen: false)), width: wide))
    }

    /// How a step failed, as the step passes it.
    private let failure = Text(verbatim: "failed")

    @Test(arguments: [false, true])
    func aLongFailedStepsWordsTakeTheWholeWidthOfTheirLines(isOpen: Bool) throws {
        let long = words(40)
        let line = try image(FoldLine(words: long, failure: failure, style: .rowAside, isOpen: isOpen))
        let alone = try image(long.textStyle(.rowAside).lineLimit(isOpen ? nil : 3))
        try #require(line.height > alone.height)
        let wordsArea = CGRect(x: 0, y: 0, width: alone.width, height: alone.height)
        #expect(try alpha(line, wordsArea) == alpha(alone, wordsArea))
    }

    @Test(arguments: [false, true])
    func aLongFailedStepsFailureStartsTheLineUnderItsWordsWithNoDot(isOpen: Bool) throws {
        let long = words(40)
        let line = try image(FoldLine(words: long, failure: failure, style: .rowAside, isOpen: isOpen))
        let alone = try image(long.textStyle(.rowAside).lineLimit(isOpen ? nil : 3))
        let bare = try image(failure.textStyle(.row).foregroundStyle(Signal.failed.ink))
        let width = try #require(inkedColumns(bare).last) + 1
        try #require(line.height >= alone.height + bare.height)
        let start = try alpha(line, CGRect(x: 0, y: alone.height, width: width, height: bare.height))
        #expect(try start == alpha(bare, CGRect(x: 0, y: 0, width: width, height: bare.height)))
    }

    @Test func aFailedStepThatFitsIsOneLineWithItsDot() throws {
        let wide: CGFloat = 2000
        let short = words(2)
        let step = FoldLine(words: short, failure: failure, style: .rowAside, isOpen: false)
        #expect(height(step, width: wide) < height(short.textStyle(.rowAside), width: wide) * 1.5)
        // In one style, so the dot is all that tells the two apart.
        let line = FoldLine(words: short, failure: failure, isOpen: false)
        let undotted = FoldLine.text(Text("\(short) \(failure.foregroundStyle(Signal.failed.ink))"), isOpen: false)
        #expect(try rendered(line, width: wide) != rendered(undotted, width: wide))
    }

    /// The two chevrons differ in width, so there are widths where the row
    /// fits one line with only one of them.
    @Test func aFailedStepKeepsItsLinesWhenItOpensAtAWidthOnlyOneChevronFits() throws {
        func step(isOpen: Bool) -> some View {
            FoldLine(words: words(2), failure: failure, style: .rowAside, isOpen: isOpen)
        }
        // Text and spaces before the chevron are the same in both, so one
        // chevron's width over the other's is the whole difference.
        func lineWidth(isOpen: Bool) -> CGFloat {
            let dotted = Text("· \(failure)").font(TextStyle.row.font)
            let line = FoldLine.text(Text("\(words(2)) \(dotted)"), style: .rowAside, isOpen: isOpen)
            return UIHostingController(rootView: line.environment(\.dynamicTypeSize, .largestDrawn))
                .sizeThatFits(in: CGSize(width: 2000, height: CGFloat.greatestFiniteMagnitude)).width
        }
        let widths = [lineWidth(isOpen: false), lineWidth(isOpen: true)].sorted()
        try #require(widths[0] < widths[1])
        for width in [widths[0], (widths[0] + widths[1]) / 2, widths[1]] {
            #expect(height(step(isOpen: false), width: width) == height(step(isOpen: true), width: width))
        }
    }

    /// A thought whose preview words are `preview`, and whose body is `text`.
    private func thought(
        _ preview: String?, text: String = "", characters: Int = 4_000, duration: TimeInterval? = nil, isOpen: Bool = false
    ) -> some View {
        ThoughtLine(
            text: text, preview: preview, characterCount: characters, duration: duration, isOpen: isOpen, toggle: {})
    }

    /// `line` in the row a thought's line stands in.
    private func thoughtRow(_ line: some View, opens: Bool = true) -> some View {
        Button(action: {}) {
            RowSlot { line }
        }
        .buttonStyle(.plain)
        .disabled(!opens)
    }

    /// The fold line of a thought's preview words and nothing else.
    private func openingLine(_ count: Int) -> some View {
        FoldLine(words: words(count).italic(), style: .rowAside, isOpen: false)
    }

    @Test func aFoldedThoughtIsAsTallAsItsOpeningWordsUpToThreeLines() {
        let line = height(openingLine(1))
        // One word, its count and its time together are longer than a line.
        let one = height(thought(opening(1), duration: 90))
        let long = height(thought(opening(40)))
        #expect(one == height(thoughtRow(openingLine(1))))
        #expect(long == height(thought(opening(80))))
        // Two lines more than a row of one line.
        #expect(long - one > line * 1.5)
        #expect(long - one < line * 2.5)
    }

    @Test(arguments: [2, 40])
    func aFoldedThoughtIsTheFoldLineOfItsOpeningWordsAlone(count: Int) throws {
        let alone = try rendered(thoughtRow(openingLine(count)))
        #expect(try rendered(thought(opening(count))) == alone)
        // However long the thought is, and however long it took.
        #expect(try rendered(thought(opening(count), characters: 400_000, duration: 90)) == alone)
    }

    @Test func atTheDefaultSizeAFoldedThoughtIsOneLineWithItsCount() throws {
        #expect(height(thought(opening(40)), size: .large) == height(thought(opening(1)), size: .large))
        #expect(try rendered(thought(opening(40)), size: .large)
            != rendered(thought(opening(40), characters: 400_000), size: .large))
        let counted = FoldLine.text(
            MachineryWords.thought(
                preview: opening(2), tokens: approximateTokenCount(characters: 4_000), duration: 90, readingScale: 1),
            isOpen: false)
        #expect(try rendered(thought(opening(2), duration: 90), size: .large)
            == rendered(thoughtRow(counted.lineLimit(1).fixedSize()), size: .large))
    }

    @Test func aThoughtWithNoWordsYetKeepsItsCount() throws {
        let counted = FoldLine.text(
            MachineryWords.thought(tokens: approximateTokenCount(characters: 4_000), duration: 90),
            isOpen: false, folds: false)
        #expect(try rendered(thought(nil, duration: 90)) == rendered(thoughtRow(counted, opens: false)))
    }

    /// Whether `row` starts with exactly `line`, whatever it opened below.
    /// What a row opens starts inside the space under its line, so that
    /// space is not compared.
    private func starts(_ row: some View, with line: some View) throws -> Bool {
        let whole = try image(row)
        let first = try image(line)
        try #require(whole.height >= first.height)
        let area = CGRect(x: 0, y: 0, width: first.width, height: first.height - Int(Metrics.rowLineInset))
        return try alpha(whole, area) == alpha(first, area)
    }

    @Test func anOpenThoughtKeepsItsCountOnItsLine() throws {
        let tokens = approximateTokenCount(characters: 4_000)
        let counted = FoldLine.text(MachineryWords.thought(tokens: tokens, duration: 90), isOpen: true)
        #expect(try starts(thought(opening(2), text: opening(40), duration: 90, isOpen: true), with: thoughtRow(counted)))
        // While its body loads, the line still holds its preview words.
        let loading = FoldLine.text(
            MachineryWords.thought(preview: opening(2), tokens: tokens, duration: 90, readingScale: 1), isOpen: true)
        #expect(try starts(
            thought(opening(2), duration: 90, isOpen: true),
            with: thoughtRow(loading.fixedSize(horizontal: false, vertical: true))))
    }

    /// The preview of a patch that deletes the file at `path`, or adds it
    /// with one line in it.
    private func patchPreview(_ path: String, deletes: Bool) throws -> some View {
        let change = deletes ? "*** Delete File: \(path)" : "*** Add File: \(path)\n+x"
        var item = ItemModel(id: "call", turnId: "turn", type: "commandExecution")
        item.toolName = "apply_patch"
        item.argumentsJSON = String(
            decoding: try JSONEncoder().encode(["patch": "*** Begin Patch\n\(change)\n*** End Patch\n"]), as: UTF8.self)
        item.output = "Applied patch:\n\(deletes ? "D" : "A") \(path)\n"
        let details = InlineToolDetails(item, summary: ToolSummary(item), intent: nil, completed: true)
        return CallPreviewLinesView(preview: try #require(details.preview), identifier: details.previewIdentifier)
    }

    @Test(arguments: [false, true])
    func aPatchsFileLineIsTheFilesNameAloneWrapped(deletes: Bool) throws {
        // The same name under different folders reads the same.
        #expect(try rendered(patchPreview("internal/deadletter/replay_test.go", deletes: deletes))
            == rendered(patchPreview("cmd/harbor/replay_test.go", deletes: deletes)))
        // A name longer than a line wraps rather than being cut.
        let name = String(repeating: "x", count: 40) + ".go"
        #expect(try height(patchPreview("a/" + name, deletes: deletes))
            > height(patchPreview("a/x.go", deletes: deletes)))
    }

    /// A preview holds the first 320 characters of a line of code, and a
    /// file's path whole, so the name at its end shows.
    @Test(arguments: [false, true])
    func aPatchsFileLineIsTheFilesNameHoweverLongItsPath(deletes: Bool) throws {
        let folders = String(repeating: "folder/", count: 60)
        #expect(try rendered(patchPreview(folders + "replay_test.go", deletes: deletes))
            == rendered(patchPreview("cmd/replay_test.go", deletes: deletes)))
    }

    @Test(arguments: [false, true])
    func atTheDefaultSizeAPatchsFileLineIsItsPathOnOneLine(deletes: Bool) throws {
        let path = "internal/deadletter/replay_test.go"
        #expect(try rendered(patchPreview(path, deletes: deletes), size: .large)
            != rendered(patchPreview("replay_test.go", deletes: deletes), size: .large))
        let long = String(repeating: "folder/", count: 30) + "replay_test.go"
        #expect(try height(patchPreview(long, deletes: deletes), size: .large)
            == height(patchPreview("a.go", deletes: deletes), size: .large))
    }

    @Test func aDeletedFilesLineKeepsItsMarkAheadOfTheName() throws {
        let mark = try #require(CallPreviewLines.Line.Kind.deletedFile.marker)
        let bare = try image(Text(verbatim: mark).textStyle(.code).foregroundStyle(Theme.inkSecondary))
        let width = try #require(inkedColumns(bare).last) + 1
        let area = CGRect(x: 0, y: 0, width: width, height: bare.height)
        #expect(try alpha(image(patchPreview("a/x.go", deletes: true)), area) == alpha(bare, area))
        #expect(try alpha(image(patchPreview("a/x.go", deletes: false)), area) != alpha(bare, area))
    }
}
