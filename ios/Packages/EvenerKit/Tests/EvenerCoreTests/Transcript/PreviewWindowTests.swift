import Testing
@testable import EvenerCore

@Suite struct PreviewWindowTests {
    @Test func shortCodeIsShownWhole() {
        let window = PreviewWindow(lines: 6, of: .code)
        #expect(window.shown == 0..<6)
        #expect(window.hidden == 0)
    }

    @Test func longCodeShowsItsFirstSixLinesAndCountsTheRest() {
        let window = PreviewWindow(lines: 10, of: .code)
        #expect(window.shown == 0..<6)
        #expect(window.hidden == 4)
    }

    @Test func shortOutputIsShownWhole() {
        let window = PreviewWindow(lines: 3, of: .commandOutput)
        #expect(window.shown == 0..<3)
        #expect(window.hidden == 0)
    }

    @Test func longOutputKeepsItsLastThreeLines() {
        let window = PreviewWindow(lines: 10, of: .commandOutput)
        #expect(window.shown == 7..<10)
        #expect(window.hidden == 7)
    }

    @Test func anotherToolsLongResultShowsItsFirstThreeLines() {
        let window = PreviewWindow(lines: 10, of: .result)
        #expect(window.shown == 0..<3)
        #expect(window.hidden == 7)
    }

    @Test func anErrorOfUpToSixLinesIsShownWhole() {
        let window = PreviewWindow(lines: 6, of: .error)
        #expect(window.shown == 0..<6)
        #expect(window.hidden == 0)
    }

    @Test func aLongerErrorKeepsItsLastThreeLines() {
        let window = PreviewWindow(lines: 40, of: .error)
        #expect(window.shown == 37..<40)
        #expect(window.hidden == 37)
    }

    @Test func nothingReturnedShowsNoLines() {
        for content in [PreviewWindow.Content.code, .commandOutput, .result, .error] {
            let window = PreviewWindow(lines: 0, of: content)
            #expect(window.shown.isEmpty)
            #expect(window.hidden == 0)
        }
    }
}
