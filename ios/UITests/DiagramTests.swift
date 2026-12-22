import XCTest

/// Mermaid diagrams in a reply, drawn by the real web view on the demo hub.
final class DiagramTests: EvenerUITestCase {
    func testAFlowchartIsDrawnAndOpensFullScreen() {
        launch("-demo", "-session", "diagram")
        let picture = waitFor("markdown.diagram.picture")
        // The block is taller than the screen's reading area: show its top.
        waitFor("transcript").swipeDown()
        shot("mermaid-flowchart")
        waitUntilStill(picture, "the picture to settle")
        picture.tap()
        waitFor("markdown.diagram.fullScreen")
        shot("mermaid-full-screen")
        tap("markdown.diagram.close")
        waitFor("markdown.diagram.picture")
        // The toggle swaps the picture for the source and back.
        tap("markdown.diagram.toggle")
        waitUntilGone(element("markdown.diagram.picture"))
        tap("markdown.diagram.toggle")
        waitFor("markdown.diagram.picture")
    }

    func testAMarkdownFilesDiagramIsDrawnWhenItScrollsIntoView() {
        launch("-demo", "-session", "working")
        tap("conversation.overview")
        tap("conversation.overview.details")
        waitFor("sheet.overview.done")
        tap("overview.directory.files")
        tap("files.folder.docs")
        tap("files.file.retry-flow.md")
        waitFor("file.contents")
        let picture = element("markdown.diagram.picture")
        // The diagram is screens below, so nothing has drawn it yet.
        XCTAssertFalse(picture.waitForExistence(timeout: 5), "drawn before it scrolled into view")
        for _ in 0..<12 where !picture.waitForExistence(timeout: 2) {
            // The whole app: every line of the file answers to file.contents,
            // so a swipe on that would only cross the first line.
            app.swipeUp()
        }
        waitFor(picture)
        shot("mermaid-in-a-file")
        // Scrolled away, the diagram lets its picture go, and draws it again
        // on the way back.
        for _ in 0..<12 where picture.exists {
            app.swipeDown()
        }
        waitUntilGone(picture)
        for _ in 0..<12 where !picture.waitForExistence(timeout: 2) {
            app.swipeUp()
        }
        waitFor(picture)
    }

    func testADiagramMermaidRejectsStaysSource() {
        launch("-demo", "-session", "brokenDiagram")
        waitFor("transcript")
        // Once mermaid has rejected the diagram the block adds a one-point
        // marker. The transcript row names every element inside it, so the
        // marker is found by its size.
        let rows = app.descendants(matching: .any).matching(identifier: "transcript.row.assistant")
        waitUntil("the block to say its diagram could not be drawn") {
            rows.allElementsBoundByIndex.contains { $0.exists && $0.frame.width == 1 }
        }
        shot("mermaid-broken")
        XCTAssertFalse(element("markdown.diagram.picture").exists)
        XCTAssertFalse(element("markdown.diagram.toggle").exists)
    }
}
