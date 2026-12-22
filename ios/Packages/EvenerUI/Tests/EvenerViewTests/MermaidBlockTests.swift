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

        func show(_ code: String) async {
            await page.content.update("```mermaid\n\(code)\n```\n", isStreaming: false).value
            if controller == nil {
                let host = UIHostingController(rootView: Harness(page: page, renderer: renderer))
                window.rootViewController = host
                window.overrideUserInterfaceStyle = .light
                window.makeKeyAndVisible()
                controller = host
            }
            pump()
        }

        func pump() {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller?.view.layoutIfNeeded()
        }

        func scroll(to offset: CGFloat) async throws {
            let scroll = try #require(controller.flatMap { Self.scrollView(in: $0.view) })
            scroll.contentOffset.y = offset
            for _ in 0..<20 { pump() }
        }

        private static func scrollView(in view: UIView) -> UIScrollView? {
            if let scroll = view as? UIScrollView { return scroll }
            return view.subviews.lazy.compactMap(scrollView(in:)).first
        }

        func drawnImage(of code: String) -> UIImage? {
            let key = MermaidDiagram.CacheKey(
                source: code, isDark: false, width: MermaidBlockTests.width - 2 * BlockMetrics.inset)
            guard case .picture(let picture)? = renderer.remembered(key) else { return nil }
            return picture.image
        }

        /// Waits for the picture of `code` to be drawn and on the page.
        func settle(_ code: String) async throws {
            for _ in 0..<1000 where drawnImage(of: code) == nil {
                try await Task.sleep(for: .milliseconds(10))
                pump()
            }
            #expect(drawnImage(of: code) != nil)
            for _ in 0..<20 { pump() }
        }
    }

    @MainActor @Test func aDiagramOffScreenLetsItsPictureGoAndKeepsItsHeight() async throws {
        let hosted = Hosted()
        await hosted.show(Self.tall)
        try await hosted.settle(Self.tall)
        let drawnHeight = hosted.page.height
        weak var image: UIImage?
        autoreleasepool { image = hosted.drawnImage(of: Self.tall) }

        try await hosted.scroll(to: 3000)
        NotificationCenter.default.post(
            name: UIApplication.didReceiveMemoryWarningNotification, object: UIApplication.shared)
        for _ in 0..<100 where image != nil {
            try await Task.sleep(for: .milliseconds(10))
            hosted.pump()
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
        await hosted.show(Self.tall)
        try await hosted.settle(Self.tall)
        let drawnHeight = hosted.page.height

        // Before the new source is drawn, the block shows that source.
        await hosted.show("flowchart TD\n    A --> B")
        #expect(hosted.page.height < drawnHeight / 2)
    }
}
