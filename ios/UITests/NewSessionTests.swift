import XCTest

/// New session on the demo hub: the start gate, one session per start, the
/// draft kept across closing, and each picker.
final class NewSessionTests: EvenerUITestCase {
    override func tearDown() async throws {
        await MainActor.run { XCUIDevice.shared.orientation = .portrait }
        try await super.tearDown()
    }

    func testSelectedSkillAndFileMentionReachTheFirstTurn() {
        launch("-demo", "-sheet", "new-session")
        waitFor("newSession.project")
        waitFor(app.keyboards.firstMatch)
        type("/test", into: "newSession.prompt")
        tap("completion.skill.test-plan")
        let prompt = waitFor("newSession.prompt")
        waitUntil("the skill stays inline at the insertion point") { (prompt.value as? String)?.contains("/test-plan") == true }
        prompt.typeText("@README")
        waitUntil("typing continues after the inline skill") { prompt.value as? String == "/test-plan @README" }
        tap("completion.file.README.md")
        tap("newSession.start")
        waitFor("dock.field")
        waitFor(element("transcript.row.user", holding: "README.md"))
        waitFor(element("transcript.row.user", holding: "/test-plan"))
    }

    func testAdvancedOverrideSurvivesReopeningTheLaunchDraft() {
        launch("-demo", "-sheet", "new-session")
        scrollUntilVisible(element("newSession.options"))
        tap("newSession.options")
        tap("newSession.advanced")
        tap("newSession.advanced.maxRounds")
        let inherit = waitFor("settings.launchField.inherit")
        inherit.coordinate(withNormalizedOffset: CGVector(dx: 0.92, dy: 0.5)).tap()
        type("14", into: "settings.launchField.value")
        tap("settings.launchField.save")
        waitFor("newSession.advanced.maxRounds")
        goBack()
        goBack()
        tap("sheet.newSession.cancel")
        tap("newSession.keepDraft")
        tap("board.newSession")
        scrollUntilVisible(element("newSession.options"))
        tap("newSession.options")
        tap("newSession.advanced")
        tap("newSession.advanced.maxRounds")
        XCTAssertEqual(waitFor("settings.launchField.value").value as? String, "14")
        goBack()
        tap("newSession.advanced.preview")
        waitFor("newSession.advanced.configuration")
    }

    func testLaunchOptionsSurviveReturningToThePrompt() {
        launch("-demo", "-sheet", "new-session")
        scrollUntilVisible(element("newSession.options"))
        tap("newSession.options")
        let off = waitFor("newSession.manager.option.off")
        let allProjects = waitFor("newSession.manager.option.allProjects")
        let thisProject = waitFor("newSession.manager.option.thisProject")
        // Every choice shows at once, in order, with Off chosen on a fresh session.
        XCTAssertLessThan(off.frame.minY, allProjects.frame.minY)
        XCTAssertLessThan(allProjects.frame.minY, thisProject.frame.minY)
        XCTAssertTrue(off.isSelected)
        XCTAssertFalse(allProjects.isSelected)
        XCTAssertFalse(thisProject.isSelected)
        shot("new-session-manager")
        scrollUntilVisible(thisProject)
        thisProject.tap()
        waitUntil("This project only becomes the single chosen option") {
            thisProject.isSelected && !off.isSelected && !allProjects.isSelected
        }
        goBack()
        scrollUntilVisible(element("newSession.options"))
        tap("newSession.options")
        let restored = waitFor("newSession.manager.option.thisProject")
        XCTAssertTrue(restored.isSelected)
        let next = waitFor("newSession.manager.option.allProjects")
        next.tap()
        waitUntil("All projects replaces This project only") {
            next.isSelected && !restored.isSelected
        }
    }

    func testInspectingPluginContentsPreservesTheLaunchSelection() {
        launch("-demo", "-sheet", "new-session")
        scrollUntilVisible(element("newSession.options"))
        tap("newSession.options")
        let plugin = waitFor("newSession.plugin.toggle.review")
        let before = plugin.value as? String
        tap("newSession.plugin.contents.review")
        waitFor("plugins.component.changes")
        goBack()
        XCTAssertEqual(waitFor("newSession.plugin.toggle.review").value as? String, before)
    }

    func testStartWaitsForAPromptAndMakesOneSession() {
        launch("-demo", "-sheet", "new-session")
        let start = waitFor("newSession.start")
        // The demo has recent projects, so the project fills itself in and
        // only the prompt holds Start.
        waitFor(element("newSession.project"))
        XCTAssertFalse(start.isEnabled)
        shot("new-session-empty")

        let prompt = "Harbor"
        let field = waitFor("newSession.prompt")
        field.tap()
        typeOnTheKeys(prompt, in: field)
        waitUntil(start, is: "isEnabled == true")
        XCTAssertGreaterThanOrEqual(start.frame.width, 44)
        XCTAssertGreaterThanOrEqual(start.frame.height, 44)
        shot("new-session-ready")

        // A second press while the first start is out must not start twice.
        start.tap()
        if start.exists, start.isHittable { start.tap() }
        waitUntilGone(element("newSession.prompt"))
        waitFor("dock.field")
        shot("new-session-started")

        goBack()
        let rows = app.descendants(matching: .any).matching(
            NSPredicate(format: "identifier BEGINSWITH %@ AND label CONTAINS %@", "board.row.", prompt))
        // At the larger text sizes the new session's row starts below the fold.
        scrollUntilVisible(rows.firstMatch)
        XCTAssertEqual(rows.count, 1)
    }

    func testCommandReturnStartsTheFocusedPromptWhileReturnAddsALine() {
        launch("-demo", "-sheet", "new-session")
        waitFor("newSession.project")
        waitFor(app.keyboards.firstMatch)
        let editor = waitFor("newSession.prompt")
        editor.typeText("Review the harbor")
        editor.typeText("\n")
        editor.typeText("Check its changelog")
        waitUntil("plain Return adds a line break to the prompt") {
            editor.value as? String == "Review the harbor\nCheck its changelog"
        }
        waitUntil(waitFor("newSession.start"), is: "isEnabled == true")
        // XCTest synthesizes the hardware Return key from a line feed.
        editor.typeKey("\n", modifierFlags: .command)
        waitUntilGone(editor)
        waitFor("dock.field")
    }

    /// The composer spans the form, with the add menu, model and Start in
    /// its footer above the project row.
    func testThePromptIsAComposerWithStartAndTheModelBesideIt() {
        launch("-demo", "-sheet", "new-session")
        let prompt = waitFor("newSession.prompt")
        let start = waitFor("newSession.start")
        let add = waitFor("dock.add")
        let model = waitFor("newSession.model")
        let addFrame = add.frame
        let startFrame = start.frame
        for frame in [startFrame, addFrame] {
            XCTAssertGreaterThanOrEqual(min(frame.width, frame.height), 44)
        }
        XCTAssertLessThan(addFrame.minX, startFrame.minX, "Start is not at the trailing edge")
        XCTAssertLessThanOrEqual(prompt.frame.maxY, startFrame.minY + 1, "Start is not under the prompt")
        // The model is under the prompt, before the project row.
        XCTAssertGreaterThanOrEqual(model.frame.minY, prompt.frame.maxY)
        let project = waitFor("newSession.project").frame
        XCTAssertLessThan(model.frame.minY, project.minY)
        shot("new-session-composer")
        XCTAssertEqual(addFrame.minX, project.minX, accuracy: 1)
        XCTAssertEqual(startFrame.maxX, project.maxX, accuracy: 1)
        prompt.tap()
        typeOnTheKeys("Harbor", in: prompt)
        XCTAssertTrue(start.isEnabled)
        XCTAssertLessThanOrEqual(start.frame.maxY, waitForKeyboard().frame.minY + 1, "Start is under the keyboard")
        model.tap()
        waitFor("newSession.model.default")
    }

    func testTheDraftSurvivesClosingTheSheetUntilDeleted() {
        launch("-demo")
        tap("board.newSession")
        let draft = "Keep this for later"
        type(draft, into: "newSession.prompt")

        tap("sheet.newSession.cancel")
        tap("newSession.keepDraft")
        waitUntilGone(element("newSession.prompt"))

        tap("board.newSession")
        XCTAssertEqual(waitFor("newSession.prompt").value as? String, draft)
        shot("new-session-draft-kept")

        tap("sheet.newSession.cancel")
        tap("newSession.deleteDraft")
        waitUntilGone(element("newSession.prompt"))

        tap("board.newSession")
        let value = waitFor("newSession.prompt").value as? String ?? ""
        XCTAssertFalse(value.contains(draft))
    }

    func testAProjectComesFromRecentsOrATypedPath() {
        launch("-demo", "-sheet", "new-session")
        let project = waitFor("newSession.project")
        project.tap()
        let recents = app.descendants(matching: .any).matching(identifier: "newSession.project.recent")
        waitFor(recents.firstMatch)
        XCTAssertGreaterThan(recents.count, 1)
        shot("new-session-project-recents")
        // The demo's working sessions keep reordering the recents, so the
        // choice is found by being unchosen, then found again by its label.
        let other = recents.matching(NSPredicate(format: "isSelected == false")).firstMatch
        let otherLabel = waitFor(other).label
        other.tap()
        waitFor("newSession.model")

        project.tap()
        waitFor(recents.firstMatch)
        XCTAssertTrue(element("newSession.project.recent", holding: otherLabel).isSelected)
        goBack()

        project.tap()
        type("/Users/demo/src/", into: "newSession.project.path")
        waitFor(first("newSession.project.suggestion"))
        shot("new-session-project-suggestions")
        element("newSession.project.path").typeText("mint")
        tap("newSession.project.create")
        waitUntil(project, is: "label CONTAINS 'mint'")
        shot("new-session-project-created")
    }

    func testAFolderTheHostWillNotMakeSaysSoAndStays() {
        launch("-demo", "-sheet", "new-session")
        let project = waitFor("newSession.project")
        let projectBefore = project.label
        project.tap()
        // The demo's person can write only under their home folder, so the
        // root refuses a new folder as a real filesystem would.
        type("/mintleaf", into: "newSession.project.path")
        tap("newSession.project.create")
        waitFor("newSession.project.createFailure")
        XCTAssertTrue(element("newSession.project.path").exists)
        shot("new-session-project-create-failed")
        goBack()
        XCTAssertEqual(waitFor("newSession.project").label, projectBefore)
    }

    func testABareNameIsMadeInTheHomeFolder() {
        launch("-demo", "-sheet", "new-session")
        let project = waitFor("newSession.project")
        project.tap()
        type("mintleaf", into: "newSession.project.path")
        tap("newSession.project.create")
        waitUntil(project, is: "label CONTAINS 'mintleaf'")
        XCTAssertFalse(element("newSession.project.createFailure").exists)
    }

    /// Landscape on a slab iPhone, saved from the screen rather than the
    /// app, whose own capture comes out sideways in landscape.
    func testLandscapeKeepsTheBarAndTheForm() {
        launch("-demo", "-sheet", "new-session")
        type("Rename the ledger exports", into: "newSession.prompt")
        XCUIDevice.shared.orientation = .landscapeLeft
        XCTAssertTrue(waitFor("sheet.newSession.cancel").isHittable)
        XCTAssertTrue(waitFor("newSession.start").isHittable)
        shot("new-session-landscape-typing", wholeScreen: true)
        tap("newSession.project")
        waitFor("newSession.project.path")
        shot("new-session-landscape-project", wholeScreen: true)
        goBack()
        waitUntilGone(app.keyboards.firstMatch)
        shot("new-session-landscape-form", wholeScreen: true)
        XCTAssertEqual(waitFor("newSession.prompt").value as? String, "Rename the ledger exports")
    }

    func testTheModelPickerGroupsRecentAndProvidersAndSearches() {
        launch("-demo", "-sheet", "new-session")
        let model = waitFor("newSession.model")
        let modelBefore = model.label
        model.tap()
        let options = app.descendants(matching: .any).matching(identifier: "newSession.model.option")
        let providers = app.descendants(matching: .any).matching(identifier: "newSession.model.provider")
        // Recently used first, then one group for each of the demo's two
        // providers.
        let recent = waitFor("newSession.model.recent")
        waitForCount(of: providers, 2)
        XCTAssertLessThan(recent.frame.minY, providers.element(boundBy: 0).frame.minY)
        let everyRow = options.count
        shot("new-session-model-groups")

        let search = app.searchFields.firstMatch
        XCTAssertTrue(search.waitForExistence(timeout: Self.patience))
        search.tap()
        search.typeText("swift")
        waitForCount(of: options, 1)
        XCTAssertLessThan(options.count, everyRow)
        XCTAssertFalse(element("newSession.model.recent").exists)
        shot("new-session-model-search")
        options.firstMatch.tap()
        // Choosing returns to the form, with the chosen model on its row.
        waitUntil(model, is: "label != %@", modelBefore)
    }

    func testModelEffortAndAccessEachChangeTheirRow() {
        launch("-demo", "-sheet", "new-session")
        let model = waitFor("newSession.model")
        let modelBefore = model.label
        model.tap()
        let options = app.descendants(matching: .any).matching(identifier: "newSession.model.option")
        waitFor(options.firstMatch).tap()
        waitFor("newSession.project")
        waitUntil(model, is: "label != %@", modelBefore)
        let modelChosen = model.label
        // Choosing returns to the form, where the effort is its own row.
        let effort = element("newSession.effort")
        scrollUntilVisible(effort)
        let effortBefore = effort.label
        effort.tap()
        waitFor(first("newSession.effort.option.")).tap()
        waitUntil(effort, is: "label != %@", effortBefore)
        XCTAssertEqual(model.label, modelChosen)
        shot("new-session-model")

        let access = element("newSession.access")
        scrollUntilVisible(access)
        let accessBefore = access.label
        access.tap()
        let modes = app.descendants(matching: .any).matching(identifier: "newSession.access.option")
        waitFor(modes.firstMatch)
        shot("new-session-access")
        let mode = modes.element(boundBy: 2)
        scrollUntilVisible(mode)
        mode.tap()
        waitUntil(access, is: "label != %@", accessBefore)
        shot("new-session-chosen")
    }

    func testEffortChangesWithoutReselectingTheModel() {
        launch("-demo", "-sheet", "new-session")
        let draft = "Tidy the tide tables"
        type(draft, into: "newSession.prompt")
        let model = element("newSession.model")
        scrollUntilVisible(model)
        let modelBefore = model.label
        model.tap()
        let options = app.descendants(matching: .any).matching(identifier: "newSession.model.option")
        waitFor(options.firstMatch).tap()
        // Choosing a model with efforts returns to the form, where the
        // effort is its own row and the draft is untouched.
        waitFor("newSession.project")
        waitUntil(model, is: "label != %@", modelBefore)
        let modelChosen = model.label
        XCTAssertEqual(waitFor("newSession.prompt").value as? String, draft)

        let effort = element("newSession.effort")
        scrollUntilVisible(effort)
        let effortBefore = effort.label
        effort.tap()
        waitFor(first("newSession.effort.option.")).tap()
        waitUntil(effort, is: "label != %@", effortBefore)
        // The effort changed on its own row; the model and the draft stayed.
        XCTAssertEqual(model.label, modelChosen)
        XCTAssertEqual(waitFor("newSession.prompt").value as? String, draft)
        shot("new-session-effort")
    }

    func testRotatingWhileTypingKeepsEveryWord() {
        launch("-demo", "-sheet", "new-session")
        type("Rename the ledger ", into: "newSession.prompt")
        XCUIDevice.shared.orientation = .landscapeLeft
        let field = waitFor("newSession.prompt")
        field.typeText("exports")
        XCTAssertEqual(field.value as? String, "Rename the ledger exports")
        XCUIDevice.shared.orientation = .portrait
        XCTAssertEqual(waitFor("newSession.prompt").value as? String, "Rename the ledger exports")
    }

    /// Visits every page of the sheet and saves each, at whatever appearance
    /// and text size the simulator is set to. Coming back from a picker
    /// leaves the keyboard down, so the form shows whole.
    func testEveryPageOfTheSheet() {
        launch("-demo", "-sheet", "new-session")
        type("Add a retry budget to the harbor client", into: "newSession.prompt")
        XCTAssertTrue(waitFor("sheet.newSession.cancel").isHittable)
        XCTAssertTrue(waitFor("newSession.start").isHittable)

        tap("newSession.project")
        waitFor("newSession.project.path")
        shot("new-session-page-project")
        goBack()
        waitFor("newSession.project")
        waitUntilGone(app.keyboards.firstMatch)
        shot("new-session-page-form")

        let model = element("newSession.model")
        scrollUntilVisible(model)
        model.tap()
        waitFor("newSession.model.default")
        shot("new-session-page-model")
        goBack()

        let access = element("newSession.access")
        scrollUntilVisible(access)
        access.tap()
        waitFor("newSession.access.default")
        shot("new-session-page-access")
        goBack()
        waitFor("newSession.access")
    }

    /// Goes back one page with the system's back button, found by its
    /// identifier: on a closed Duo the system moves it out of the navigation
    /// bar into its vertical bar.
    private func goBack(file: StaticString = #filePath, line: UInt = #line) {
        waitFor(app.buttons.matching(identifier: "BackButton").firstMatch, file: file, line: line).tap()
    }

    /// Scrolls the page up until `element` is on screen. Lists build only
    /// the rows they show, so at the larger text sizes a row further down
    /// does not exist until it is scrolled to.
    private func scrollUntilVisible(_ element: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let keyboard = app.keyboards.firstMatch
        for _ in 0..<10 {
            if element.exists && element.isHittable { return }
            // The Duo keyboard frame excludes the suggestions above its keys.
            if keyboardIsVisible(keyboard) {
                let start = keyboard.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0))
                    .withOffset(CGVector(dx: 0, dy: -80))
                let end = start.withOffset(CGVector(dx: 0, dy: -120))
                start.press(forDuration: 0.04, thenDragTo: end, withVelocity: .slow, thenHoldForDuration: 0.12)
            } else {
                app.swipeUp()
            }
        }
        XCTAssertTrue(element.exists && element.isHittable, "never scrolled into view: \(element)", file: file, line: line)
    }

    /// Waits until `query` finds `count` elements; fails the test if it never does.
    private func waitForCount(
        of query: XCUIElementQuery, _ count: Int, file: StaticString = #filePath, line: UInt = #line
    ) {
        let expectation = XCTNSPredicateExpectation(predicate: NSPredicate(format: "count == %d", count), object: query)
        let result = XCTWaiter().wait(for: [expectation], timeout: Self.patience)
        XCTAssertEqual(result, .completed, "never found \(count): \(query)", file: file, line: line)
    }

    /// Waits until `element` matches `format`; fails the test if it never does.
    private func waitUntil(
        _ element: XCUIElement, is format: String, _ arguments: Any..., file: StaticString = #filePath, line: UInt = #line
    ) {
        let expectation = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: format, argumentArray: arguments), object: element)
        let result = XCTWaiter().wait(for: [expectation], timeout: Self.patience)
        XCTAssertEqual(result, .completed, "never became \(format): \(element)", file: file, line: line)
    }
}
