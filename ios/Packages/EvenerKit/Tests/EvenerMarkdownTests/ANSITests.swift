import Foundation
import Testing
@testable import EvenerMarkdown

@Suite struct ANSITests {
    private struct Run: Equatable {
        var text: String
        var foreground: ANSIColor? = nil
        var background: ANSIColor? = nil
        var style: ANSIStyle = []
    }

    private func runs(_ input: String) -> [Run] {
        let output = ANSI.attributedString(input)
        return output.runs.map { run in
            Run(
                text: String(output[run.range].characters),
                foreground: run.ansiForeground,
                background: run.ansiBackground,
                style: run.ansiStyle ?? []
            )
        }
    }

    private func plain(_ input: String) -> String {
        String(ANSI.attributedString(input).characters)
    }

    @Test func namedColorBoldAndSelectiveResets() {
        #expect(runs("\u{1b}[31;1mred\u{1b}[22;39m plain") == [
            Run(text: "red", foreground: .named(.red), style: .bold),
            Run(text: " plain"),
        ])
    }

    @Test func anOutOfRangeParameterIsUnknownRatherThanAReset() {
        #expect(runs("\u{1b}[31;1m\u{1b}[99999999999999999999999mstill red") == [
            Run(text: "still red", foreground: .named(.red), style: .bold),
        ])
    }

    @Test func brightColorsKeepTheirNames() {
        #expect(runs("\u{1b}[94;103mcontrast\u{1b}[0m") == [
            Run(text: "contrast", foreground: .named(.brightBlue), background: .named(.brightYellow)),
        ])
    }

    @Test func paletteIndicesBelowSixteenAreTheNamedColors() {
        #expect(runs("\u{1b}[38;5;1ma\u{1b}[38;5;12mb") == [
            Run(text: "a", foreground: .named(.red)),
            Run(text: "b", foreground: .named(.brightBlue)),
        ])
    }

    @Test func paletteAndTruecolorBecomeRGB() {
        #expect(runs("\u{1b}[38;5;196mi\u{1b}[48;5;42mj\u{1b}[38;2;12;34;56mk\u{1b}[48;5;240ml") == [
            Run(text: "i", foreground: .rgb(red: 255, green: 0, blue: 0)),
            Run(text: "j", foreground: .rgb(red: 255, green: 0, blue: 0), background: .rgb(red: 0, green: 215, blue: 135)),
            Run(text: "k", foreground: .rgb(red: 12, green: 34, blue: 56), background: .rgb(red: 0, green: 215, blue: 135)),
            Run(text: "l", foreground: .rgb(red: 12, green: 34, blue: 56), background: .rgb(red: 88, green: 88, blue: 88)),
        ])
    }

    @Test func decorationsSurviveUntilTheirSelectiveResets() {
        #expect(runs("\u{1b}[3;4;9mdecorated\u{1b}[23;24;29m plain") == [
            Run(text: "decorated", style: [.italic, .underline, .strikethrough]),
            Run(text: " plain"),
        ])
        #expect(runs("\u{1b}[7;8mx\u{1b}[27my\u{1b}[28mz") == [
            Run(text: "x", style: [.inverse, .hidden]),
            Run(text: "y", style: .hidden),
            Run(text: "z"),
        ])
    }

    @Test func nestedStylesLayerAndAFullResetClearsAll() {
        #expect(runs("\u{1b}[1ma\u{1b}[32mb\u{1b}[4mc\u{1b}[22md\u{1b}[0me") == [
            Run(text: "a", style: .bold),
            Run(text: "b", foreground: .named(.green), style: .bold),
            Run(text: "c", foreground: .named(.green), style: [.bold, .underline]),
            Run(text: "d", foreground: .named(.green), style: .underline),
            Run(text: "e"),
        ])
    }

    @Test func emptyParameterIsAReset() {
        #expect(runs("\u{1b}[31mred\u{1b}[mplain") == [
            Run(text: "red", foreground: .named(.red)),
            Run(text: "plain"),
        ])
    }

    @Test func code22ClearsBoldAndDimAnd21ClearsBold() {
        #expect(runs("\u{1b}[1;2mx\u{1b}[22my\u{1b}[1mz\u{1b}[21mw") == [
            Run(text: "x", style: [.bold, .dim]),
            Run(text: "y"),
            Run(text: "z", style: .bold),
            Run(text: "w"),
        ])
    }

    @Test func backgroundResetClearsOnlyTheBackground() {
        #expect(runs("\u{1b}[31;44mx\u{1b}[49my") == [
            Run(text: "x", foreground: .named(.red), background: .named(.blue)),
            Run(text: "y", foreground: .named(.red)),
        ])
    }

    @Test func styleContinuesAcrossLines() {
        #expect(runs("\u{1b}[32mone\ntwo\u{1b}[39m") == [Run(text: "one\ntwo", foreground: .named(.green))])
    }

    @Test func unknownCodesChangeNothing() {
        #expect(runs("\u{1b}[99mtext\u{1b}[0m") == [Run(text: "text")])
    }

    @Test func incompleteOrInvalidExtendedColorsKeepTheActiveColors() {
        #expect(runs("\u{1b}[31;44mactive\u{1b}[38;5;m fg\u{1b}[48;2;;2;3m bg\u{1b}[38;2;300;0;0m big") == [
            Run(text: "active fg bg big", foreground: .named(.red), background: .named(.blue)),
        ])
    }

    @Test func colonSeparatedSequencesAreStrippedWithoutEffect() {
        #expect(runs("\u{1b}[38:2::1:2:3mx") == [Run(text: "x")])
    }

    @Test func oscHyperlinksAndCursorControlsAreStripped() {
        #expect(plain("safe\u{1b}]8;;https://example.com\u{07}link\u{1b}]8;;\u{07}\u{1b}[2J after\u{1b}[H") == "safelink after")
        #expect(plain("a\u{1b}]0;title\u{1b}\\b") == "ab")
    }

    @Test func twoByteEscapesAndCharsetSelectionsAreConsumed() {
        #expect(plain("safe\u{1b}broken") == "saferoken")
        #expect(plain("a\u{1b}7b\u{1b}8c\u{1b}(Bd") == "abcd")
    }

    @Test func carriageReturnAndOtherControlsAreStripped() {
        #expect(plain("before\rafter") == "beforeafter")
        #expect(plain("a\u{07}b\u{00}c\u{7f}d\te") == "abcd\te")
    }

    @Test func controlStringsConsumeTheirPayloadThroughTheTerminator() {
        let input = "a\u{1b}Pdevice\u{1b}\\b\u{1b}_app\u{1b}\\c\u{1b}^privacy\u{1b}\\d\u{1b}Xservice\u{1b}\\e"
        #expect(plain(input) == "abcde")
        #expect(plain("before\u{9d}title\u{9c}after") == "beforeafter")
        #expect(plain("visible\u{1b}]unterminated payload") == "visible")
    }

    @Test func eightBitCSIIsHonored() {
        #expect(runs("\u{9b}31mred") == [Run(text: "red", foreground: .named(.red))])
    }

    @Test func escInterruptsAnIncompleteCSI() {
        #expect(runs("\u{1b}[31\u{1b}[32mPASS") == [Run(text: "PASS", foreground: .named(.green))])
    }

    @Test func cancelAbortsACSI() {
        #expect(runs("\u{1b}[31\u{18}x") == [Run(text: "x")])
    }

    @Test func overlongCSIIsDropped() {
        let long = "\u{1b}[" + String(repeating: "1;", count: 100) + "31m"
        #expect(runs(long + "x") == [Run(text: "x")])
    }

    @Test func unicodeTextPassesThrough() {
        #expect(plain("\u{1b}[1m😀 ünïcode\u{1b}[0m") == "😀 ünïcode")
    }
}
