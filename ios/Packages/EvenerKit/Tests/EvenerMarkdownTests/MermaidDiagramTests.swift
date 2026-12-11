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

    @Test func theCacheRemembersPicturesAndErrorsButNotTimeouts() {
        var cache = MermaidDiagram.Cache<Int>(capacity: 4)
        let picture = MermaidDiagram.CacheKey(source: "a", isDark: false, width: 300)
        let broken = MermaidDiagram.CacheKey(source: "b", isDark: false, width: 300)
        let slow = MermaidDiagram.CacheKey(source: "c", isDark: false, width: 300)
        cache.store(.picture(1), for: picture)
        cache.store(.source(.failed), for: broken)
        cache.store(.source(.timedOut), for: slow)
        #expect(cache.outcome(for: picture) == .picture(1))
        #expect(cache.outcome(for: broken) == .source(.failed))
        #expect(cache.outcome(for: slow) == nil)
    }

    @Test func aFullCacheForgetsItsOldestEntry() {
        var cache = MermaidDiagram.Cache<Int>(capacity: 2)
        let keys = (0..<3).map { MermaidDiagram.CacheKey(source: "\($0)", isDark: false, width: 300) }
        for (number, key) in keys.enumerated() { cache.store(.picture(number), for: key) }
        #expect(cache.outcome(for: keys[0]) == nil)
        #expect(cache.outcome(for: keys[1]) == .picture(1))
        #expect(cache.outcome(for: keys[2]) == .picture(2))
    }
}

private enum MermaidTestError: Error { case noCodeBlock }
