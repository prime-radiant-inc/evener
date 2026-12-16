import XCTest

final class KeyboardShortcutTests: EvenerUITestCase {
    func testASelectedSkillStaysInlineAndCanBeDeletedAsOnePiece() {
        launch("-demo", "idle", "-session", "working")
        let add = waitFor("dock.add")
        waitUntil("add is laid out") { add.frame.height >= 44 && add.frame.width >= 44 }
        add.tap()
        waitFor("dock.add.photos")
        shot("composer-add-menu")
        app.windows.firstMatch.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.25)).tap()
        let draft = waitFor("dock.field")
        draft.tap()
        let keyboard = waitFor(app.keyboards.firstMatch)
        draft.typeText("keep /")
        waitUntil("the draft contains the exact input before completion") {
            draft.value as? String == "keep /"
        }
        let results = waitFor("completion.results")
        let visibleBottom = min(keyboard.frame.minY, app.frame.maxY)
        XCTAssertLessThanOrEqual(draft.frame.maxY, visibleBottom)
        XCTAssertLessThanOrEqual(waitFor("dock.send").frame.maxY, visibleBottom)
        for identifier in ["completion.skill.test-plan", "completion.skill.review-plan", "completion.command.review:changes"] {
            let option = waitFor(identifier)
            // Liquid Glass makes rows below the first report not hittable to
            // XCUITest even though taps reach them; the bounds and the tap below
            // cover the same reachability check.
            XCTAssertGreaterThanOrEqual(option.frame.height, 44)
            XCTAssertGreaterThanOrEqual(option.frame.minY, results.frame.minY)
            XCTAssertLessThanOrEqual(option.frame.maxY, results.frame.maxY)
            XCTAssertLessThanOrEqual(option.frame.maxY, visibleBottom)
        }
        shot("composer-completions")
        tap("completion.skill.review-plan")
        waitUntil("a lower completion row accepts a tap") {
            draft.value as? String == "keep /review-plan "
        }
        XCTAssertFalse(element("completion.selected.review-plan").exists)
        draft.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("the first deletion removes only the trailing space") {
            draft.value as? String == "keep /review-plan"
        }
        draft.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("deleting the lower skill preserves the surrounding text") {
            draft.value as? String == "keep "
        }
        draft.typeText("/")
        waitUntil("the draft has its completion prefix again") {
            draft.value as? String == "keep /"
        }
        draft.typeText("test")
        tap("completion.skill.test-plan")
        waitUntil("the selected skill is part of the draft text") {
            draft.value as? String == "keep /test-plan "
        }
        XCTAssertFalse(element("completion.selected.test-plan").exists)
        shot("composer-inline-skill")
        draft.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("the first deletion removes only the trailing space") {
            draft.value as? String == "keep /test-plan"
        }
        draft.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("deleting the skill preserves the surrounding text") {
            draft.value as? String == "keep "
        }
    }

    func testRebindingFindFromSettingsChangesTheHardwareShortcutWhileEditing() {
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        tap("settings.keyboard")
        let find = element("keyboard.action.transcript.find")
        let form = app.collectionViews.firstMatch
        for _ in 0..<6 {
            if find.isHittable { break }
            form.swipeUp()
        }
        waitFor(find).tap()
        let field = waitFor("keyboard.chord")
        tap("keyboard.clear")
        field.tap()
        field.typeText("Meta+(KeyG|KeyH)")
        tap("keyboard.save")
        waitUntilGone(field)
        tap("BackButton")
        tap("sheet.settings.done")
        let draft = waitFor("dock.field")
        draft.tap()
        draft.typeText("Keep my place.")
        draft.typeKey("f", modifierFlags: .command)
        XCTAssertFalse(element("find.field").exists)
        draft.typeKey("g", modifierFlags: .command)
        waitFor("find.field")
        XCTAssertFalse(draft.exists)
        tap("find.done")
        XCTAssertEqual(waitFor("dock.field").value as? String, "Keep my place.")
    }

    func testFindStaysInItsConversationWhileSettingsOwnsTheKeyboard() {
        launch("-demo", "idle", "-session", "working")
        let draft = waitFor("dock.field")
        draft.tap()
        draft.typeText("Keep this draft")
        draft.typeKey("f", modifierFlags: .command)
        let find = waitFor("find.field")
        tap("find.done")
        waitUntilGone(find)
        draft.tap()
        draft.typeText("!")
        let saved = draft.value as? String
        XCTAssertEqual(saved?.replacingOccurrences(of: "!", with: ""), "Keep this draft")
        XCTAssertTrue(saved?.contains("!") == true)
        draft.typeKey(",", modifierFlags: .control)
        let settings = waitFor("sheet.settings.done")
        app.typeKey("f", modifierFlags: .command)
        XCTAssertTrue(settings.exists)
        settings.tap()
        waitUntilGone(settings)
        XCTAssertFalse(element("find.field").exists)
        XCTAssertEqual(draft.value as? String, saved)
    }
}
