import XCTest

final class CommandPaletteTests: EvenerUITestCase {
    func testCommandKFindsFilesAndHandsOffToSettingsWithoutChangingTheDraft() {
        launch("-demo", "idle", "-session", "working")
        let draft = waitFor("dock.field")
        draft.tap()
        let message = "Keep the retry budget with this session."
        draft.typeText(message)
        pressShortcut("k", modifiers: .command, in: draft)
        let field = waitFor("palette.query")
        field.typeText("files")
        tap("palette.files")
        waitFor("files.folder.docs")
        tap("BackButton")
        XCTAssertEqual(waitFor("dock.field").value as? String, message)
        pressShortcut("k", modifiers: .command)
        let next = waitFor("palette.query")
        next.typeText("settings")
        tap("palette.settings")
        waitFor("settings.appearance")
        tap("sheet.settings.done")
        XCTAssertEqual(waitFor("dock.field").value as? String, message)
    }

    func testSearchSwitchesSessionsAndScopesCommandsToTheOpenedTranscript() {
        launch("-demo", "idle", "-session", "working")
        let source = waitFor("dock.field")
        let sourceDraft = "Only in the retry budget session."
        source.tap()
        source.typeText(sourceDraft)
        pressShortcut("k", modifiers: .command, in: source)
        let field = waitFor("palette.query")
        field.typeText("session")
        tap("palette.sessions")
        waitUntilGone(element("palette.new"))
        field.typeText("signatures")
        let match = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "palette.session.")).firstMatch
        waitFor(match).tap()
        waitFor("conversation.overview")
        let destination = waitFor("dock.field")
        XCTAssertNotEqual(destination.value as? String, sourceDraft)
        destination.tap()
        destination.typeText("Check the signatures in this session.")
        pressShortcut("k", modifiers: .command, in: destination)
        waitFor("palette.query").typeText("find")
        tap("palette.find")
        waitFor("find.field")
    }
}
