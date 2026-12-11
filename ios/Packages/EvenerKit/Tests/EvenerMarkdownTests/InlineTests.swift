import Foundation
import Testing
@testable import EvenerMarkdown

@Suite struct InlineTests {
    private func runs(_ source: String) -> [InlineRun] {
        guard let block = MarkdownDocument.parse(source).blocks.first else { return [] }
        switch block.content {
        case .paragraph(let text), .heading(_, let text): return inlineRuns(text)
        default: return []
        }
    }

    @Test func strongEmphasisCodeAndStrikethrough() {
        #expect(runs("**b** *i* `c` ~~s~~ _u_") == [
            InlineRun(text: "b", intent: .stronglyEmphasized),
            InlineRun(text: " "),
            InlineRun(text: "i", intent: .emphasized),
            InlineRun(text: " "),
            InlineRun(text: "c", intent: .code),
            InlineRun(text: " "),
            InlineRun(text: "s", intent: .strikethrough),
            InlineRun(text: " "),
            InlineRun(text: "u", intent: .emphasized),
        ])
    }

    @Test func nestedEmphasisCombinesIntents() {
        #expect(runs("***both*** **bold *and em***") == [
            InlineRun(text: "both", intent: [.stronglyEmphasized, .emphasized]),
            InlineRun(text: " "),
            InlineRun(text: "bold ", intent: .stronglyEmphasized),
            InlineRun(text: "and em", intent: [.stronglyEmphasized, .emphasized]),
        ])
    }

    @Test func linksCarryTheirDestination() {
        #expect(runs("see [the **docs**](https://example.com/a?b=c) now") == [
            InlineRun(text: "see "),
            InlineRun(text: "the ", link: URL(string: "https://example.com/a?b=c")),
            InlineRun(text: "docs", intent: .stronglyEmphasized, link: URL(string: "https://example.com/a?b=c")),
            InlineRun(text: " now"),
        ])
        #expect(runs("<https://example.com>") == [InlineRun(text: "https://example.com", link: URL(string: "https://example.com"))])
        #expect(runs("[report](notes/report.md)") == [InlineRun(text: "report", link: URL(string: "notes/report.md"))])
    }

    @Test func bareURLsBecomeLinksWithoutTrailingPunctuation() {
        #expect(runs("Open https://example.com/path?q=1. Then go.") == [
            InlineRun(text: "Open "),
            InlineRun(text: "https://example.com/path?q=1", link: URL(string: "https://example.com/path?q=1")),
            InlineRun(text: ". Then go."),
        ])
        #expect(runs("(see https://example.com/a_(b))") == [
            InlineRun(text: "(see "),
            InlineRun(text: "https://example.com/a_(b)", link: URL(string: "https://example.com/a_(b)")),
            InlineRun(text: ")"),
        ])
        #expect(runs("visit www.example.com, or http://localhost:8080/x!") == [
            InlineRun(text: "visit "),
            InlineRun(text: "www.example.com", link: URL(string: "http://www.example.com")),
            InlineRun(text: ", or "),
            InlineRun(text: "http://localhost:8080/x", link: URL(string: "http://localhost:8080/x")),
            InlineRun(text: "!"),
        ])
    }

    @Test func bareURLsInsideEmphasisAreLinkedAndKeepTheirEmphasis() {
        #expect(runs("**https://example.com**") == [
            InlineRun(text: "https://example.com", intent: .stronglyEmphasized, link: URL(string: "https://example.com")),
        ])
    }

    @Test func editableNoteDestinationsKeepTheWholeLabelAndStandalonePagesUseOnlySystemLinks() {
        let text = MarkdownLinks.inline("[the **plan**](task:4), [again](task:4), ftp://example.org/bin and dev@example.org. `ci@example.org`")
        let links = MarkdownLinks.destinations(in: text)
        #expect(links.map(\.label) == ["the plan", "ftp://example.org/bin", "dev@example.org"])
        #expect(links.map(\.url.absoluteString) == ["task:4", "ftp://example.org/bin", "mailto:dev@example.org"])
        let external = MarkdownLinks.destinations(in: MarkdownLinks.externalOnly(text))
        #expect(external.map(\.url) == Array(links.dropFirst()).map(\.url))
        #expect(MarkdownLinks.isExternal(URL(string: "tel:+15550100")!) == true)
        #expect(MarkdownLinks.isExternal(URL(string: "javascript:ignored")!) == false)
    }

    @Test func bareURLsSplitAcrossTextNodesAreLinkedWhole() {
        #expect(runs("https://example.com/a&amp;b[1]") == [
            InlineRun(text: "https://example.com/a&b[1]", link: URL(string: "https://example.com/a&b%5B1%5D")),
        ])
    }

    @Test func urlsInCodeAndExistingLinksAreLeftAlone() {
        #expect(runs("`https://example.com`") == [InlineRun(text: "https://example.com", intent: .code)])
        #expect(runs("[https://a.example](https://b.example)") == [
            InlineRun(text: "https://a.example", link: URL(string: "https://b.example")),
        ])
    }

    @Test func wordsThatOnlyResembleURLsAreNotLinked() {
        #expect(runs("main.go and https:// and wwwx.example.com and www.") == [
            InlineRun(text: "main.go and https:// and wwwx.example.com and www."),
        ])
    }

    @Test func softBreaksAreSpacesMarkedAsSoftBreaks() {
        #expect(runs("one\ntwo") == [
            InlineRun(text: "one"),
            InlineRun(text: " ", intent: .softBreak),
            InlineRun(text: "two"),
        ])
    }

    @Test func hardBreaksAreNewlinesMarkedAsLineBreaks() {
        let expected = [
            InlineRun(text: "one"),
            InlineRun(text: "\n", intent: .lineBreak),
            InlineRun(text: "two"),
        ]
        #expect(runs("one  \ntwo") == expected)
        #expect(runs("one\\\ntwo") == expected)
    }

    @Test func inlineHTMLIsLiteralText() {
        #expect(runs("a <b onclick=\"x\">bold</b> c") == [InlineRun(text: "a <b onclick=\"x\">bold</b> c")])
    }

    @Test func imagesShowTheirAltTextLinkedToTheSource() {
        #expect(runs("![a chart](https://example.com/c.png)") == [
            InlineRun(text: "a chart", link: URL(string: "https://example.com/c.png")),
        ])
    }

    @Test func punctuationIsNotMadeTypographic() {
        #expect(runs("use --force and \"quotes\" -- 'single' ...") == [
            InlineRun(text: "use --force and \"quotes\" -- 'single' ..."),
        ])
    }

    @Test func escapesAndEntitiesResolve() {
        #expect(runs("\\*not em\\* &amp; &lt;tag&gt;") == [InlineRun(text: "*not em* & <tag>")])
    }

    @Test func headingsCarryInlineFormatting() {
        #expect(runs("## Run `make test`") == [
            InlineRun(text: "Run "),
            InlineRun(text: "make test", intent: .code),
        ])
    }
}
