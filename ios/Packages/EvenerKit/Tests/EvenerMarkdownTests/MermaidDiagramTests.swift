import Testing
@testable import EvenerMarkdown

@Suite struct MermaidDiagramTests {
    private func block(_ language: String?, _ code: String = "graph TD\n  A --> B") -> MarkdownCodeBlock {
        MarkdownCodeBlock(language: language, code: code)
    }

    @Test func aBlockFencedAsMermaidIsADiagramInAnyCase() {
        #expect(MermaidDiagram.isDiagram(language: "mermaid"))
        #expect(MermaidDiagram.isDiagram(language: "Mermaid"))
        #expect(!MermaidDiagram.isDiagram(language: "swift"))
        #expect(!MermaidDiagram.isDiagram(language: nil))
    }

    @Test func aFencedBlockIsReadyOnlyOnceItsReplyIsPastIt() {
        #expect(MermaidDiagram.isReady(block("mermaid"), endsStreamingReply: false))
        #expect(!MermaidDiagram.isReady(block("mermaid"), endsStreamingReply: true))
    }

    @Test func aBlockThatIsNotADiagramOrHasNothingToDrawIsNeverReady() {
        #expect(!MermaidDiagram.isReady(block("swift"), endsStreamingReply: false))
        #expect(!MermaidDiagram.isReady(block("mermaid", " \n\t"), endsStreamingReply: false))
    }

    @Test func theCompleteStreamedBlockIsReadyAndTheOpenOneIsNot() {
        func lastBlock(of source: String, streaming: Bool) throws -> MarkdownCodeBlock {
            let document = MarkdownDocument.parse(source, streaming: streaming)
            guard case .codeBlock(let code)? = document.blocks.last?.content else {
                throw MermaidTestError.noCodeBlock
            }
            return code
        }
        let open = "Here:\n\n```mermaid\ngraph TD\n  A --> B\n"
        let closed = open + "```\n"
        let openBlock = try? lastBlock(of: open, streaming: true)
        let closedBlock = try? lastBlock(of: closed, streaming: false)
        #expect(openBlock.map { MermaidDiagram.isReady($0, endsStreamingReply: true) } == false)
        #expect(closedBlock.map { MermaidDiagram.isReady($0, endsStreamingReply: false) } == true)
    }

    @Test func theCacheKeyTellsSourceAppearanceAndWidthApart() {
        let base = MermaidDiagram.CacheKey(source: "graph TD\n  A --> B", isDark: false, width: 320)
        #expect(base == MermaidDiagram.CacheKey(source: "graph TD\n  A --> B", isDark: false, width: 320.2))
        #expect(base != MermaidDiagram.CacheKey(source: "graph TD\n  A --> C", isDark: false, width: 320))
        #expect(base != MermaidDiagram.CacheKey(source: "graph TD\n  A --> B", isDark: true, width: 320))
        #expect(base != MermaidDiagram.CacheKey(source: "graph TD\n  A --> B", isDark: false, width: 390))
    }

    @Test func aPictureComesBackWhenTheRenderSucceeds() async {
        let outcome = await MermaidDiagram.outcome(timeout: .seconds(5)) { 7 }
        #expect(outcome == .picture(7))
    }

    @Test func aRenderErrorFallsBackToSource() async {
        struct Rejected: Error {}
        let outcome = await MermaidDiagram.outcome(timeout: .seconds(5)) { () async throws -> Int in throw Rejected() }
        #expect(outcome == .source(.failed))
    }

    @Test func aRenderThatNeverReturnsFallsBackToSourceAtTheTimeout() async {
        let outcome = await MermaidDiagram.outcome(timeout: .milliseconds(50)) { () async throws -> Int in
            try await Task.sleep(for: .seconds(60))
            return 1
        }
        #expect(outcome == .source(.timedOut))
    }

    /// A picture here is its own size in bytes.
    private func cache(budget: Int) -> MermaidDiagram.Cache<Int> {
        MermaidDiagram.Cache<Int>(budget: budget, cost: { $0 })
    }

    private func key(_ source: String) -> MermaidDiagram.CacheKey {
        MermaidDiagram.CacheKey(source: source, isDark: false, width: 300)
    }

    @Test func theCacheRemembersPicturesAndErrorsButNotTimeouts() {
        var cache = cache(budget: 100)
        cache.store(.picture(1), for: key("a"))
        cache.store(.source(.failed), for: key("b"))
        cache.store(.source(.timedOut), for: key("c"))
        #expect(cache.outcome(for: key("a")) == .picture(1))
        #expect(cache.outcome(for: key("b")) == .source(.failed))
        #expect(cache.outcome(for: key("c")) == nil)
    }

    @Test func aCacheOverItsBudgetForgetsItsOldestPicturesFirst() {
        var cache = cache(budget: 10)
        for name in ["a", "b", "c"] { cache.store(.picture(4), for: key(name)) }
        #expect(cache.outcome(for: key("a")) == nil)
        #expect(cache.outcome(for: key("b")) == .picture(4))
        #expect(cache.outcome(for: key("c")) == .picture(4))
    }

    @Test func aPictureLargerThanTheWholeBudgetIsNotKept() {
        var cache = cache(budget: 10)
        cache.store(.picture(4), for: key("small"))
        cache.store(.picture(11), for: key("huge"))
        #expect(cache.outcome(for: key("huge")) == nil)
        #expect(cache.outcome(for: key("small")) == nil)
    }

    @Test func errorsCostNothingAndNeverPushPicturesOut() {
        var cache = cache(budget: 10)
        cache.store(.picture(10), for: key("picture"))
        for number in 0..<50 { cache.store(.source(.failed), for: key("broken \(number)")) }
        #expect(cache.outcome(for: key("picture")) == .picture(10))
        #expect(cache.outcome(for: key("broken 49")) == .source(.failed))
    }

    @Test func storingAgainReplacesTheCostAndMakesTheEntryNewest() {
        var cache = cache(budget: 10)
        cache.store(.picture(4), for: key("a"))
        cache.store(.picture(4), for: key("b"))
        cache.store(.picture(3), for: key("a"))
        cache.store(.picture(4), for: key("c"))
        #expect(cache.outcome(for: key("b")) == nil)
        #expect(cache.outcome(for: key("a")) == .picture(3))
        #expect(cache.outcome(for: key("c")) == .picture(4))
    }

    @Test func forgettingEverythingEmptiesTheCacheAndItsCount() {
        var cache = cache(budget: 10)
        cache.store(.picture(10), for: key("a"))
        cache.removeAll()
        #expect(cache.outcome(for: key("a")) == nil)
        cache.store(.picture(10), for: key("b"))
        #expect(cache.outcome(for: key("b")) == .picture(10))
    }
}

private enum MermaidTestError: Error { case noCodeBlock }
