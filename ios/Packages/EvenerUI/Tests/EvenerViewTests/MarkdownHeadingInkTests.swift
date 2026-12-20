import SwiftUI
import Testing
@testable import EvenerDesign

struct MarkdownHeadingInkTests {
    /// Markdown set wholly in one ink sets its headings in it too; deeper
    /// and quiet headings stay secondary, and by default the first three
    /// levels are in full ink.
    @Test func headingsTakeTheInkTheirMarkdownIsSetIn() {
        for level in 1...3 {
            #expect(markdownHeadingInk(level: level, quiet: false, headings: Theme.inkSecondary) == Theme.inkSecondary)
            #expect(markdownHeadingInk(level: level, quiet: false, headings: Theme.ink) == Theme.ink)
            #expect(markdownHeadingInk(level: level, quiet: true, headings: Theme.ink) == Theme.inkSecondary)
        }
        #expect(markdownHeadingInk(level: 4, quiet: false, headings: Theme.ink) == Theme.inkSecondary)
    }
}
