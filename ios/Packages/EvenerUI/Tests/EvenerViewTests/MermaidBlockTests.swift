import EvenerMarkdown
import SwiftUI
import Testing
import UIKit
@testable import EvenerDesign

/// A diagram's picture in a hosted scroll view, drawn by the real web view.
@Suite(.serialized) struct MermaidBlockTests {
    private static let width: CGFloat = 360
    private static let tall = """
        flowchart TD
            A[Delivery fails] --> B{Retry budget left?}
            B -- yes --> C[Send again]
            C --> D[Mark delivered]
            B -- no --> E[Move to dead letters]
        """

    /// What a quote takes from the width of the blocks in it.
    private static let quoteInset: CGFloat = 16
    /// Far more text than one screen and a half.
    private static let filler = (1...60).map { "Paragraph \($0) of the notes.\n\n" }.joined()

    private static func fence(_ code: String) -> String {
        "```mermaid\n\(code)\n```\n"
    }

    private static func quoted(_ markdown: String) -> String {
        markdown.split(separator: "\n", omittingEmptySubsequences: false)
            .map { "> \($0)" }
            .joined(separator: "\n")
    }

    @MainActor @Observable fileprivate final class Page {
        let content = MarkdownContent()
        var height: CGFloat = 0
    }

    private struct Harness: View {
        let page: Page
        let renderer: MermaidRenderer

        var body: some View {
            ScrollView {
                VStack(spacing: 0) {
                    MarkdownView(page.content)
                        .drawsMermaidDiagrams()
                        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { page.height = $0 }
                    Color.clear.frame(height: 4000)
                }
            }
            .ignoresSafeArea()
            .environment(\.mermaidRenderer, renderer)
        }
    }

    @MainActor private final class Hosted {
        let page = Page()
        let renderer = MermaidRenderer()
        private let window = UIWindow(frame: CGRect(x: 0, y: 0, width: MermaidBlockTests.width, height: 700))
        private var controller: UIViewController?

        func show(_ code: String) async throws {
            try await show(markdown: MermaidBlockTests.fence(code))
        }

        func show(markdown: String) async throws {
            await page.content.update(markdown, isStreaming: false).value
            if controller == nil {
                try await startRenderer()
                let host = UIHostingController(rootView: Harness(page: page, renderer: renderer))
                window.rootViewController = host
                window.overrideUserInterfaceStyle = .light
                window.makeKeyAndVisible()
                controller = host
            }
            pump()
        }

        /// A run's first web view can take longer to start than one draw is
        /// allowed, and a block whose draw timed out does not ask again.
        private func startRenderer() async throws {
            let key = MermaidDiagram.CacheKey(source: "flowchart TD\n    Warm --> Up", isDark: false, width: 300)
            var answered = false
            for _ in 0..<10 where !answered {
                answered = await renderer.outcome(for: key) != .source(.timedOut)
            }
            try #require(answered, "the web view never drew within the time limit, in 10 tries")
        }

        func pump() {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller?.view.layoutIfNeeded()
        }

        /// Lets the blocks' tasks and the page move on. Running the run loop
        /// alone gives the main actor no turn to resume a task.
        func turn() async throws {
            try await Task.sleep(for: .milliseconds(10))
            pump()
        }

        func scroll(to offset: CGFloat) async throws {
            let scroll = try #require(controller.flatMap { Self.scrollView(in: $0.view) })
            scroll.contentOffset.y = offset
            for _ in 0..<20 { try await turn() }
        }

        private static func scrollView(in view: UIView) -> UIScrollView? {
            if let scroll = view as? UIScrollView { return scroll }
            return view.subviews.lazy.compactMap(scrollView(in:)).first
        }

        /// `indent` is what the Markdown around the block takes from its width.
        func drawnImage(of code: String, indent: CGFloat = 0) -> UIImage? {
            let key = MermaidDiagram.CacheKey(
                source: code, isDark: false, width: MermaidBlockTests.width - indent - 2 * BlockMetrics.inset)
            guard case .picture(let picture)? = renderer.remembered(key) else { return nil }
            return picture.image
        }

        /// Waits for the picture of `code` to be drawn and on the page: the
        /// block shows it some turns after the renderer remembers it. A page
        /// with much other text is that tall before it does, so a few more
        /// turns follow.
        func settle(_ code: String, indent: CGFloat = 0) async throws {
            var drawnHeight: CGFloat? { drawnImage(of: code, indent: indent)?.size.height }
            for _ in 0..<1000 where drawnHeight.map({ page.height < $0 }) ?? true {
                try await turn()
            }
            let height = try #require(drawnHeight, "never drawn")
            #expect(page.height >= height, "drawn, and not on the page")
            for _ in 0..<20 { try await turn() }
        }
    }

    @MainActor @Test func aDiagramOffScreenLetsItsPictureGoAndKeepsItsHeight() async throws {
        let hosted = Hosted()
        try await hosted.show(Self.tall)
        try await hosted.settle(Self.tall)
        let drawnHeight = hosted.page.height
        weak var image: UIImage?
        autoreleasepool { image = hosted.drawnImage(of: Self.tall) }

        try await hosted.scroll(to: 3000)
        NotificationCenter.default.post(
            name: UIApplication.didReceiveMemoryWarningNotification, object: UIApplication.shared)
        for _ in 0..<1000 where image != nil {
            try await hosted.turn()
        }
        #expect(image == nil, "the row off screen still holds its picture")
        #expect(hosted.page.height == drawnHeight)

        // Coming back, it is drawn again, at the same height all the way.
        try await hosted.scroll(to: 0)
        #expect(hosted.page.height == drawnHeight)
        try await hosted.settle(Self.tall)
        #expect(hosted.page.height == drawnHeight)
    }

    @MainActor @Test func anEditedDiagramDoesNotShowTheOldPicture() async throws {
        let hosted = Hosted()
        try await hosted.show(Self.tall)
        try await hosted.settle(Self.tall)
        let drawnHeight = hosted.page.height

        // The renderer draws one diagram at a time, so these hold back the
        // edited one for many times longer than the page takes to change.
        let renderer = hosted.renderer
        let held = (1...40).map { number in
            MermaidDiagram.CacheKey(source: "flowchart TD\n    Held --> N\(number)", isDark: false, width: 300)
        }
        let holding = held.map { key in Task { _ = await renderer.outcome(for: key) } }
        defer { holding.forEach { $0.cancel() } }
        for _ in 0..<1000 where held.allSatisfy({ renderer.remembered($0) == nil }) {
            try await Task.sleep(for: .milliseconds(10))
        }
        let started = held.contains { renderer.remembered($0) != nil }
        #expect(started)
        // Before the new source is drawn, the block shows that source.
        let edited = "flowchart TD\n    A --> B"
        try await hosted.show(edited)
        for _ in 0..<1000 where hosted.page.height >= drawnHeight / 2 && hosted.drawnImage(of: edited) == nil {
            try await hosted.turn()
        }
        #expect(hosted.drawnImage(of: edited) == nil)
        #expect(hosted.page.height < drawnHeight / 2)
    }

    @MainActor @Test func aDiagramFarBelowTheScreenIsDrawnOnlyWhenScrolledTo() async throws {
        try await expectDrawnOnlyWhenScrolledTo(indent: 0) { $0 }
    }

    @MainActor @Test func aDiagramFarDownALongQuoteIsDrawnOnlyWhenScrolledTo() async throws {
        try await expectDrawnOnlyWhenScrolledTo(indent: Self.quoteInset, wrap: Self.quoted)
    }

    /// `wrap` sets the text and the diagram at its end inside other Markdown,
    /// which takes `indent` from the diagram's width.
    @MainActor private func expectDrawnOnlyWhenScrolledTo(
        indent: CGFloat, wrap: (String) -> String
    ) async throws {
        let hosted = Hosted()
        let first = "flowchart TD\n    Start --> End"
        let later = "flowchart TD\n    A --> B"
        let below = wrap(Self.filler + Self.fence(Self.tall))
        try await hosted.show(markdown: Self.fence(first) + "\n" + below)
        try await hosted.settle(first)

        // The renderer draws one diagram at a time, in the order asked, so
        // one asked for now is drawn after any the page already asked for.
        try await hosted.show(markdown: Self.fence(later) + "\n" + below)
        try await hosted.settle(later)
        #expect(hosted.drawnImage(of: Self.tall, indent: indent) == nil, "drawn far below the screen")

        try await hosted.scroll(to: hosted.page.height - 500)
        try await hosted.settle(Self.tall, indent: indent)
    }
}
