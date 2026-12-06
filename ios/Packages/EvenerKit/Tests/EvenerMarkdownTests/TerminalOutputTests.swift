import Testing
@testable import EvenerMarkdown

/// How terminal colors become the few inks the app has. The interface is
/// ink on paper with three signal hues, so a terminal's sixteen colors fold
/// into those: red, green, and yellow keep their meaning, and every other
/// color becomes a weight of ink.
@Suite struct TerminalOutputTests {
    private func style(_ sequence: String) -> TerminalStyle {
        TerminalOutput(parsing: "\u{1b}[\(sequence)mtext\u{1b}[0m").lines[0][0].style
    }

    @Test func plainOutputIsOneRunOfPrimaryInkPerLine() {
        let output = TerminalOutput(parsing: "first\nsecond\n")
        #expect(output.lines.map { $0.map(\.text) } == [["first"], ["second"]])
        #expect(output.lines.joined().allSatisfy { $0.style == TerminalStyle() })
        #expect(TerminalStyle().ink == .primary)
    }

    @Test func redGreenAndYellowKeepTheirHue() {
        #expect(style("31").ink == .hue(.red))
        #expect(style("91").ink == .hue(.red))
        #expect(style("32").ink == .hue(.green))
        #expect(style("92").ink == .hue(.green))
        #expect(style("33").ink == .hue(.amber))
        #expect(style("93").ink == .hue(.amber))
    }

    @Test func coloursTheAppHasNoHueForBecomeSecondaryInk() {
        for code in ["34", "35", "36", "94", "95", "96"] {
            #expect(style(code).ink == .secondary, "SGR \(code)")
        }
    }

    @Test func theNeutralsMapToWeightsOfInk() {
        #expect(style("30").ink == .primary)
        #expect(style("37").ink == .primary)
        #expect(style("97").ink == .primary)
        // Bright black is what tools use for dim text.
        #expect(style("90").ink == .tertiary)
    }

    @Test func dimSteppsTheInkDownOnce() {
        #expect(style("2").ink == .secondary)
        #expect(style("2;34").ink == .tertiary)
        #expect(style("2;90").ink == .tertiary)
        // A hue stays a hue: there is no dimmer red.
        #expect(style("2;31").ink == .hue(.red))
    }

    @Test func paletteAndTruecolorValuesAreSortedByHueAndLightness() {
        #expect(style("38;5;196").ink == .hue(.red))
        #expect(style("38;2;230;60;50").ink == .hue(.red))
        #expect(style("38;2;40;180;90").ink == .hue(.green))
        #expect(style("38;5;214").ink == .hue(.amber))
        #expect(style("38;2;80;120;255").ink == .secondary)
        #expect(style("38;2;200;80;220").ink == .secondary)
        // Grays: terminals are written for a dark ground, where light is plain and dark is dim.
        #expect(style("38;5;255").ink == .primary)
        #expect(style("38;5;244").ink == .secondary)
        #expect(style("38;5;236").ink == .tertiary)
    }

    @Test func aSignalBackgroundBecomesItsTintWithItsOwnInk() {
        // A white-on-red badge: red ink on the red tint.
        #expect(style("41;37") == TerminalStyle(ink: .hue(.red), ground: .tint(.red)))
        #expect(style("42;30") == TerminalStyle(ink: .hue(.green), ground: .tint(.green)))
        #expect(style("43") == TerminalStyle(ink: .hue(.amber), ground: .tint(.amber)))
    }

    @Test func anyOtherBackgroundBecomesAWash() {
        #expect(style("44") == TerminalStyle(ink: .primary, ground: .wash))
        #expect(style("100;31") == TerminalStyle(ink: .hue(.red), ground: .wash))
    }

    @Test func inverseSwapsInkAndGround() {
        #expect(style("7") == TerminalStyle(ink: .onInk, ground: .ink))
        #expect(style("7;31") == TerminalStyle(ink: .hue(.red), ground: .tint(.red)))
        #expect(style("7;34") == TerminalStyle(ink: .onInk, ground: .ink))
    }

    @Test func weightsAndLinesCarryOver() {
        #expect(style("1").isBold)
        #expect(style("3").isItalic)
        #expect(style("4").isUnderlined)
        #expect(style("9").isStruckThrough)
        #expect(style("8").isHidden)
        #expect(!style("1").isItalic)
    }

    @Test func aStyleThatSpansLinesIsSplitAtEachLine() {
        let output = TerminalOutput(parsing: "\u{1b}[31mFAIL one\nFAIL two\u{1b}[0m ok\nplain")
        #expect(output.lines.map { $0.map(\.text) } == [["FAIL one"], ["FAIL two", " ok"], ["plain"]])
        #expect(output.lines[1].map(\.style.ink) == [.hue(.red), .primary])
    }

    @Test func blankLinesAreKeptAndATrailingNewlineIsNotALine() {
        #expect(TerminalOutput(parsing: "a\n\nb\n").lines.map { $0.map(\.text) } == [["a"], [], ["b"]])
        #expect(TerminalOutput(parsing: "").lines.isEmpty)
        #expect(TerminalOutput(parsing: "\n").lines.map { $0.map(\.text) } == [[]])
    }

    @Test func plainTextIsTheOutputWithoutItsEscapeSequences() {
        let output = TerminalOutput(parsing: "\u{1b}[1;32mPASS\u{1b}[0m  drain_test.go\n\u{1b}]0;title\u{07}done\n")
        #expect(output.plainText == "PASS  drain_test.go\ndone")
    }
}
