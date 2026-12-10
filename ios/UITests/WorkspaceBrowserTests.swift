import XCTest

final class WorkspaceBrowserTests: EvenerUITestCase {
    func testWorkingDirectoryInSessionDetailsOpensHiddenFileAndReturns() {
        launch("-demo", "idle", "-session", "working")
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.info")
        tap("overview.info.directory")
        waitFor("files.folder.docs")

        let hidden = element("files.file..editorconfig")
        if hidden.exists {
            tap("files.showHidden")
            waitUntilGone(hidden)
        }
        tap("files.showHidden")
        waitFor(hidden).tap()
        waitFor("file.contents")
        rotate(to: .landscapeLeft)
        defer { XCUIDevice.shared.orientation = .portrait }
        waitFor("file.contents")
        shot("inspector-hidden-file-rotated", wholeScreen: true)
        tap("BackButton")
        waitFor(hidden)
        tap("files.showHidden")
        waitUntilGone(hidden)
        tap("BackButton")
        waitFor("overview.info.name")
        rotate(to: .portrait)
        waitFor("overview.info.directory")
    }
}
