import XCTest

/// The conversation's dock, driven on the demo hub: the composer, queued
/// messages, a question, an approval, and the way on to the next session.
///
/// The approval-testing demo holds a running turn for the queue and
/// steering interactions so they never race a scripted turn's end.
final class DockTests: EvenerUITestCase {
    // Plain words, so the keyboard has nothing to correct.
    private let message = "Then update the changelog"

    /// Waits until the composer's field holds `text`, or, with `gone`, no
    /// longer holds it. An empty field reports its placeholder as its
    /// value, so emptiness is told by what is no longer there.
    private func waitForField(
        _ text: String, gone: Bool = false, file: StaticString = #filePath, line: UInt = #line
    ) {
        let format = gone ? "NOT (value CONTAINS %@)" : "value == %@"
        let expectation = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: format, text), object: element("dock.field"))
        XCTAssertEqual(
            XCTWaiter().wait(for: [expectation], timeout: Self.patience), .completed,
            "the field never \(gone ? "let go of" : "held") \"\(text)\"", file: file, line: line)
    }

    // MARK: Sending

    func testPastingURLItemsAppendsBothAddressesToTheDraft() {
        let urls = ["https://evener.example/first", "https://evener.example/second"]
        launch("-demo", "-session", "long", "-clipboardURL", urls[0], "-clipboardURL", urls[1])
        waitFor(first("transcript.row."))
        let capsule = waitFor("dock.composer").frame
        let add = waitFor("dock.add").frame
        let field = waitFor("dock.field").frame
        let send = waitFor("dock.send").frame
        XCTAssertTrue(capsule.contains(add), "Attach \(add) must be inside the message capsule \(capsule)")
        XCTAssertTrue(capsule.contains(send))
        XCTAssertGreaterThanOrEqual(min(add.width, add.height), 44)
        XCTAssertEqual(add.maxX, field.minX, accuracy: 1, "The draft starts beside Attach inside the same capsule")
        XCTAssertLessThanOrEqual(field.maxX, send.minX)
        shot("composer-attach-inside")
        type(message + " ", into: "dock.field")
        tap("dock.add")
        tap("dock.add.paste")
        waitForField(message + " " + urls.joined(separator: " "))
    }

    func testCompletingSlashGoalWaitsForAnArgumentAndSubmit() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        let objective = "Check the retry budget"
        let command = "/goal " + objective
        type("/go", into: "dock.field")
        tap("completion.builtin.goal")
        waitForField("/goal ")
        element("dock.field").typeText(objective)
        tap("dock.send")
        waitForField(command, gone: true)
        XCTAssertFalse(element("transcript.row.user", holding: command).exists)
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.info")
        waitFor(element("overview.info.goal", holding: objective))
    }

    func testInlineProseDoesNotOfferTheSessionGoalCommand() {
        launch("-demo", "idle", "-session", "working")
        let field = waitFor("dock.field")
        field.tap()
        waitFor(app.keyboards.firstMatch)
        let draft = "Discuss /go"
        field.typeText(draft)
        waitForField(draft)
        // Inline catalog completion remains available in the same draft.
        XCTAssertFalse(element("completion.builtin.goal").exists)
        field.typeText(" /test")
        waitFor("completion.skill.test-plan")
    }

    func testSessionInfoOnlySetsTheGoalOnSubmitAndKeepsTheComposerDraft() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        type(message, into: "dock.field")
        tap("conversation.overview")
        tap("conversation.section.info")
        tap("overview.info.goal")
        let objective = String(UUID().uuidString.prefix(8))
        let abandoned = objective + "\nNext line"
        type(abandoned, into: "overview.info.goal.editor")
        XCTAssertEqual(waitFor("overview.info.goal.editor").value as? String, abandoned)
        tap("sheet.overview.done")
        waitUntilGone(element("overview.info.goal.editor"))
        waitForField(message)
        tap("conversation.overview")
        tap("conversation.section.info")
        waitFor("overview.info.goal")
        XCTAssertFalse(element("overview.info.goal", holding: objective).exists)

        let cancelled = "Cancel " + objective
        tap("overview.info.goal")
        type(cancelled, into: "overview.info.goal.editor")
        let goalEditor = waitFor("overview.info.goal.editor")
        let name = waitFor("overview.info.name")
        XCTAssertEqual(goalEditor.value as? String, cancelled)
        name.tap()
        let retainedGoal = element("overview.info.goal.editor")
        XCTAssertEqual(retainedGoal.exists ? retainedGoal.value as? String : nil, cancelled)
        XCTAssertFalse(element("overview.info.name").isEnabled)
        tap("overview.info.goal.cancel")
        waitFor("overview.info.goal")
        XCTAssertFalse(element("overview.info.goal", holding: objective).exists)
        tap("overview.info.name")
        waitFor("overview.info.name.editor")
        tap("overview.info.name.cancel")

        tap("overview.info.goal")
        type(objective, into: "overview.info.goal.editor")
        tap("overview.info.goal.submit")
        waitFor(element("overview.info.goal", holding: objective))
        XCTAssertTrue(element("overview.info.name").isEnabled)
        tap("sheet.overview.done")
        waitForField(message)
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.info")
        waitFor(element("overview.info.goal", holding: objective))
        tap("overview.info.goal")
        type(String(repeating: XCUIKeyboardKey.delete.rawValue, count: objective.count), into: "overview.info.goal.editor")
        tap("overview.info.goal.submit")
        waitFor("overview.info.goal")
        waitUntilGone(element("overview.info.goal", holding: objective))
    }

    func testQualifiedModelSearchChangesAndRemembersTheSelectedModel() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        let options = app.buttons.matching(identifier: "session.model.option")
        let search = app.searchFields.firstMatch
        let requested = "meridian/meridian-swift-2"

        type("/model", into: "dock.field")
        tap("dock.send")
        waitFor("session.model.provider")
        waitFor(search).tap()
        search.typeText(requested)
        waitUntil("one matching model") { options.count == 1 }
        XCTAssertFalse(options.firstMatch.isSelected)
        options.firstMatch.tap()
        waitForField("/model", gone: true)

        type("/model", into: "dock.field")
        tap("dock.send")
        waitFor("session.model.provider")
        waitFor(search).tap()
        search.typeText(requested)
        waitUntil("the chosen entry is selected") { options.count == 1 && options.firstMatch.isSelected }
    }

    func testComposerModelControlOpensTheCatalogAndKeepsTheDraft() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        XCTAssertFalse(element("dock.model").exists)
        XCTAssertFalse(element("dock.effort").exists)

        let field = waitFor("dock.field")
        field.tap()
        waitFor("dock.model")
        waitFor("dock.effort")
        shot("composer-model-effort-focused")
        tap("dock.effort")
        waitFor("session.effort.option.low").tap()
        waitUntilGone(element("session.effort.option.low"))
        waitForKeyboard()
        waitFor("dock.model")
        dismissTranscriptKeyboard()
        waitUntilGone(element("dock.model"))
        waitUntilGone(element("dock.effort"))

        let draft = "Keep this draft while switching models"
        type(draft, into: "dock.field")
        let initialModel = waitFor("dock.model")
        let initialModelLabel = initialModel.label
        shot("composer-model-effort-typing")
        dismissTranscriptKeyboard()
        waitFor("dock.model")
        tap("dock.model")
        waitFor("session.model.provider")
        shot("composer-model-sheet")
        let options = app.buttons.matching(identifier: "session.model.option")
        let search = app.searchFields.firstMatch
        let requested = "meridian/meridian-swift-2"
        waitFor(search).tap()
        search.typeText(requested)
        waitUntil("one matching model") { options.count == 1 }
        options.firstMatch.tap()
        waitUntilGone(element("session.model.option"))
        shot("composer-model-changed")
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
        waitFor("dock.model")
        waitUntil("the model label updates") { self.element("dock.model").label != initialModelLabel }
        XCTAssertFalse(keyboardIsVisible(app.keyboards.firstMatch))

        tap("dock.model")
        waitFor("session.model.provider")
        waitFor(search).tap()
        search.typeText(requested)
        waitUntil("the chosen entry is selected") { options.count == 1 && options.firstMatch.isSelected }
    }

    func testComposerEffortControlChangesReasoningEffortAndKeepsTheDraft() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        let draft = "Keep this draft while changing effort"
        type(draft, into: "dock.field")
        let initialEffortLabel = waitFor("dock.effort").label
        tap("dock.effort")
        waitFor("session.effort.option.low")
        waitUntil("the default effort is selected") { self.element("session.effort.default").isSelected }
        shot("composer-effort-sheet")
        tap("session.effort.option.low")
        waitUntilGone(element("session.effort.option.low"))
        shot("composer-effort-changed")
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
        waitFor("dock.effort")
        waitUntil("the effort label updates") { self.element("dock.effort").label != initialEffortLabel }

        tap("dock.effort")
        waitFor("session.effort.option.low")
        waitUntil("the chosen effort is selected") { self.element("session.effort.option.low").isSelected }
    }

    func testSoftwareKeyboardKeepsAMultilineDraftWhenHardwareReturnSends() {
        launch("-demo", "-session", "long", "-sheet", "settings")
        tap("settings.keyboard")
        let preference = waitFor("keyboard.enterToSend")
        XCTAssertEqual(preference.value as? String, "0")
        flip(preference)
        XCTAssertEqual(preference.value as? String, "1")
        tap("BackButton")
        tap("sheet.settings.done")
        let draft = waitFor("dock.field")
        draft.tap()
        draft.typeText("First line\nSecond line")
        XCTAssertEqual(draft.value as? String, "First line\nSecond line")
        tap("dock.send")
        waitFor(element("transcript.row.user", holding: "Second line"))
        XCTAssertEqual(count(of: "transcript.row.user", holding: "First line"), 1)
    }

    func testAMessageIsSentAndTheDraftIsCleared() {
        launch("-demo", "-session", "long")
        waitFor(first("transcript.row."))
        // Nothing to send yet, and nothing running to stop.
        XCTAssertFalse(waitFor("dock.send").isEnabled)
        XCTAssertFalse(element("dock.stop").exists)
        // The scroll content stops at the system rail. The scroll view extends under it.
        let scroll = waitFor("transcript").scrollViews.firstMatch
        let content = scroll.children(matching: .other).firstMatch.frame
        let composer = waitFor("dock.composer")
        let resting = composer.frame
        shot("dock-idle")

        type(message, into: "dock.field")
        waitForKeyboard()
        XCTAssertTrue(element("dock.send").isEnabled)
        shot("dock-idle-typed")
        for frame in [resting, composer.frame] {
            XCTAssertEqual(frame.minX, content.minX, accuracy: 1)
            XCTAssertEqual(frame.maxX, content.maxX, accuracy: 1)
        }
        tap("dock.send")

        // The draft is the message now, and the message reaches the
        // transcript once.
        waitForField(message, gone: true)
        waitFor(element("transcript.row.user", holding: message))
        waitUntilGone(element("transcript.pending", holding: message))
        XCTAssertEqual(count(of: "transcript.row.user", holding: message), 1)
        shot("dock-sent")
    }

    func testAMessageSentBeforeTheConversationIsReadShowsAtOnceAndIsSentOnce() {
        // The demo hub answers this conversation's reads a minute late, which
        // leaves room for typing on a slow simulator.
        launch("-demo", "-session", "long", "-lateReads", "60")
        type(message, into: "dock.field")
        XCTAssertFalse(first("transcript.row.").exists, "the read landed before Send could be pressed")
        XCTAssertTrue(element("dock.send").isEnabled)
        XCTAssertFalse(element("dock.notice").exists)
        tap("dock.send")

        // The message is the person's at once, before anything was read.
        waitForField(message, gone: true)
        waitFor(element("transcript.pending", holding: message))
        XCTAssertFalse(first("transcript.row.").exists)
        shot("dock-sent-before-read")

        // The read lands, and the message reaches the transcript once.
        XCTAssertTrue(element("transcript.row.user", holding: message).waitForExistence(timeout: 120))
        waitUntilGone(element("transcript.pending", holding: message))
        XCTAssertEqual(count(of: "transcript.row.user", holding: message), 1)
    }

    func testACommandTypedBeforeTheConversationIsReadSaysWhySendWaits() {
        // A foreign harness takes this as a prompt; only the read can say
        // which kind of session this is, and it answers a minute late.
        launch("-demo", "-session", "long", "-lateReads", "60")
        type("/compact", into: "dock.field")
        XCTAssertFalse(first("transcript.row.").exists, "the read landed before the check")
        XCTAssertFalse(element("dock.send").isEnabled)
        waitFor("dock.notice")
    }

    func testAMultilineDraftGrowsTheCapsuleAndThenScrolls() {
        launch("-demo", "-session", "long")
        let field = waitFor("dock.field")
        let oneLine = field.frame.height
        field.tap()
        field.typeText("one\ntwo\nthree")
        let threeLines = element("dock.field").frame.height
        XCTAssertGreaterThan(threeLines, oneLine)
        shot("dock-three-lines")

        field.typeText("\nfour\nfive\nsix\nseven\neight\nnine\nten")
        // Past its tallest the capsule holds still, and the transcript
        // keeps its room above it.
        let tallest = element("dock.field").frame.height
        field.typeText("\neleven\ntwelve")
        XCTAssertEqual(element("dock.field").frame.height, tallest, accuracy: 1)
        XCTAssertGreaterThan(waitFor("transcript").frame.height, 60)
        shot("dock-tallest")
    }

    // MARK: While the agent works

    func testComposerIndicatorsShareTheButtonCenterLine() {
        launch("-demo", "-session", "long")
        let field = waitFor("dock.field")
        field.tap()
        field.typeText("Center line")
        waitForKeyboard()
        let add = waitFor("dock.add")
        let send = waitFor("dock.send")
        XCTAssertLessThan(field.frame.minX, add.frame.maxX, "The active draft spans the capsule width")
        XCTAssertGreaterThan(field.frame.maxX, send.frame.minX, "The active draft spans the capsule width")
        let indicators = ["dock.context", "dock.model", "dock.effort"].map { waitFor($0) }
        for indicator in indicators {
            XCTAssertEqual(
                indicator.frame.midY, add.frame.midY, accuracy: 1,
                "\(indicator.identifier) \(indicator.frame) vs Add \(add.frame)")
        }
        XCTAssertEqual(send.frame.midY, add.frame.midY, accuracy: 1, "Send \(send.frame) vs Add \(add.frame)")
        let effort = indicators[2]
        XCTAssertEqual(
            effort.frame.maxX, send.frame.minX, accuracy: 1,
            "Effort \(effort.frame) should end at the trailing button \(send.frame)")
        shot("composer-indicators-centered")
    }

    func testComposerDraftSitsAboveStackedControlsAtAccessibilitySize() {
        launch(
            "-demo", "-session", "long",
            "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityM")
        let field = waitFor("dock.field")
        field.tap()
        field.typeText("Accessible draft")
        waitForKeyboard()
        let model = waitFor("dock.model")
        let effort = waitFor("dock.effort")
        XCTAssertGreaterThanOrEqual(effort.frame.minY, model.frame.maxY - 1, "controls should stack")
        XCTAssertLessThanOrEqual(
            field.frame.maxY, model.frame.minY - 1,
            "draft \(field.frame) should end above stacked controls \(model.frame)")
        shot("composer-accessibility-stacked")
    }

    func testRestingComposerStaysClearOfTheSteerAction() {
        launch("-demo", "approval-testing", "-session", "working")
        waitFor("dock.stop")
        type(message, into: "dock.field")
        waitFor("dock.steer")
        tap("dock.send")
        waitForField(message, gone: true)
        waitFor(element("dock.waiting.row", holding: message))
        tap("dock.stop")
        waitUntilGone(element("dock.stop"))
        dismissTranscriptKeyboard()
        let steer = waitFor("dock.steer")
        let field = waitFor("dock.field")
        XCTAssertLessThanOrEqual(
            field.frame.maxX, steer.frame.minX + 1,
            "resting draft \(field.frame) overlaps Steer \(steer.frame)")
        shot("composer-resting-steer")
    }

    func testAMessageQueuedBehindAWorkingTurnCanBeSteeredEditedAndRemoved() {
        launch("-demo", "approval-testing", "-session", "working")
        // The agent is working: with nothing typed the action is Stop.
        waitFor("dock.stop")
        XCTAssertFalse(element("dock.send").exists)
        shot("dock-working")

        // With text the action queues, and Steer is offered beside it.
        type(message, into: "dock.field")
        waitFor("dock.steer")
        XCTAssertTrue(waitFor("dock.send").isEnabled)
        XCTAssertFalse(element("dock.stop").exists)
        shot("dock-working-typed")
        tap("dock.send")
        waitForField(message, gone: true)
        let queued = waitFor(element("dock.waiting.row", holding: message))
        waitFor("dock.stop")
        shot("dock-queued")
        // The actions stand as far inside the card's trailing edge as its
        // words do inside the leading one.
        let card = waitFor("dock.waiting").frame
        XCTAssertEqual(card.maxX - waitFor("dock.waiting.more").frame.maxX, queued.frame.minX - card.minX, accuracy: 1)

        // Steer now takes it out of the queue and into the turn.
        tap("dock.waiting.steerNow")
        waitUntilGone(queued)
        waitFor(element("transcript.row.user", holding: message))
        shot("dock-steered-now")

        // Editing from Find returns to the draft without losing text already there.
        let second = "Second thought"
        let draft = "Keep this draft"
        let restored = draft + "\n\n" + second
        type(second, into: "dock.field")
        tap("dock.send")
        waitFor(element("dock.waiting.row", holding: second))
        type(draft, into: "dock.field")
        dismissTranscriptKeyboard()
        tap("conversation.find")
        let find = waitFor("find.field")
        XCTAssertFalse(element("dock.field").exists)
        tap("dock.waiting.more")
        shot("dock-queued-menu")
        tap("dock.waiting.edit")
        waitUntilGone(element("dock.waiting.row", holding: second))
        waitUntilGone(find)
        waitForField(restored)

        // Remove takes one out of the queue for good.
        tap("dock.send")
        let queuedForRemoval = waitFor(element("dock.waiting.row", holding: second))
        dismissTranscriptKeyboard()
        tap("conversation.find")
        waitFor("find.field")
        XCTAssertFalse(element("dock.field").exists)
        waitFor(queuedForRemoval)
        tap("dock.waiting.more")
        tap("dock.waiting.remove")
        waitUntilGone(queuedForRemoval)
        tap("find.done")
        waitFor("dock.field")
        waitForField(second, gone: true)
        XCTAssertEqual(count(of: "transcript.row.user", holding: second), 0)
    }

    func testAQueuedActionStaysReachableWhileTheExpandedComposerFillsTheRoom() {
        launch("-demo", "approval-testing", "-session", "working")
        let first = "Check the invoice"
        let second = "Then verify the total"
        for text in [first, second] {
            type(text, into: "dock.field")
            waitFor("dock.steer")
            tap("dock.send")
            waitForField(text, gone: true)
            waitFor(element("dock.waiting.row", holding: text))
        }
        waitForKeyboard()

        // A taller phone takes one more line to bring the composer's share
        // of the dock below the reserved scrolling height; the shorter cover
        // reaches it with one line less.
        let lines = app.windows.firstMatch.frame.height > 700 ? 4 : 3
        let expandedDraft = (1...lines).map { "Line \($0)" }.joined(separator: "\n")
        element("dock.field").typeText(expandedDraft)
        waitForField(expandedDraft)
        let keyboard = waitForKeyboard()
        let model = waitFor("dock.model")
        shot("dock-queued-expanded-composer")

        // It stands under the queue's last card, so it may take a scroll.
        let steer = element("dock.waiting.steerAll")
        for _ in 0..<3 where !steer.isHittable {
            element("dock.waiting.row", holding: first).swipeUp()
        }
        XCTAssertTrue(steer.exists, "steer missing; model \(model.frame) keyboard \(keyboard.frame)")
        XCTAssertTrue(keyboardIsVisible(keyboard), "keyboard \(keyboard.frame)")
        XCTAssertTrue(model.exists, "model missing")
        XCTAssertLessThanOrEqual(model.frame.maxY, keyboard.frame.minY, "model \(model.frame) keyboard \(keyboard.frame)")
        XCTAssertGreaterThanOrEqual(model.frame.minY, 0, "model \(model.frame)")
        XCTAssertTrue(steer.isHittable, "steer \(steer.frame) keyboard \(keyboard.frame)")

        steer.tap()
        waitUntilGone(element("dock.waiting.row", holding: first))
        waitUntilGone(element("dock.waiting.row", holding: second))
        waitFor(element("transcript.row.user", holding: first))
        waitFor(element("transcript.row.user", holding: second))
    }

    func testSteerAllDeliversQueuedMessagesTogetherWhileStopRemainsAvailable() {
        launch("-demo", "approval-testing", "-session", "working")
        let messages = ["Check the invoice", "Then verify the total"]
        for text in messages {
            type(text, into: "dock.field")
            tap("dock.send")
            waitForField(text, gone: true)
            waitFor(element("dock.waiting.row", holding: text))
        }
        waitFor("dock.stop")
        // Steering all of the queue stands under its last card.
        XCTAssertGreaterThan(
            waitFor("dock.waiting.steerAll").frame.minY,
            element("dock.waiting.row", holding: messages[1]).frame.maxY)
        tap("dock.waiting.steerAll")
        for text in messages {
            waitUntilGone(element("dock.waiting.row", holding: text))
            waitFor(element("transcript.row.user", holding: text))
        }
        waitFor("dock.stop")
    }

    func testSteeringSendsTheDraftIntoTheRunningTurn() {
        launch("-demo", "approval-testing", "-session", "working")
        waitFor("dock.stop")
        type(message, into: "dock.field")
        tap("dock.steer")
        waitForField(message, gone: true)
        // It never waits in the queue: it is in the turn.
        waitFor(element("transcript.row.user", holding: message))
        XCTAssertFalse(element("dock.waiting.row", holding: message).exists)
        shot("dock-steered")
    }

    func testStopEndsTheRunningTurn() {
        launch("-demo", "approval-testing", "-session", "working")
        tap("conversation.find")
        waitFor("find.field")
        XCTAssertFalse(element("dock.field").exists)
        let stop = waitFor("dock.stop")
        _ = XCTWaiter().wait(for: [XCTestExpectation(description: "Stop arms")], timeout: 1)
        stop.tap()
        waitUntilGone(element("dock.stop"))
        tap("find.done")
        XCTAssertFalse(waitFor("dock.send").isEnabled)
        // The turn is over, but the agent it started still runs: the status
        // names that wait and opens the agent, not the stopped turn's step.
        waitFor("conversation.status").tap()
        waitFor("sheet.overview")
        waitFor("overview.agent")
        shot("dock-stopped")
    }

    // MARK: A question

    /// One scroll view holds the conversation and the entire answer form.
    func testTheQuestionScrollsWithTheTranscript() {
        launch("-demo", "-session", "question")
        let card = waitFor("dock.question")
        let scroll = app.scrollViews.containing(.any, identifier: "dock.question").firstMatch
        XCTAssertTrue(scroll.waitForExistence(timeout: Self.patience), "the question is not in a scroll view")
        XCTAssertTrue(
            first("transcript.row.", in: scroll).waitForExistence(timeout: Self.patience),
            "the question's scroll view holds no transcript rows")
        XCTAssertTrue(card.buttons["dock.question.send"].exists)
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertTrue(waitFor(first("dock.question.otherField", in: card)).isHittable)
        XCTAssertFalse(element("dock.question.other").exists)
        XCTAssertTrue(card.buttons["dock.question.send"].exists)
        XCTAssertFalse(element("dock.field").exists)
    }

    func testDeferringAnApprovalAndAQuestionKeepsBothOpen() {
        launch("-demo", "-session", "approval")
        waitFor("transcript.approval")
        XCTAssertTrue(waitFor("conversation.deferDecision").isHittable)
        shot("harbor-approval-defer")
        tap("conversation.deferDecision")
        waitFor("dock.question")
        let custom = "Two weeks offline"
        let field = waitFor("dock.question.otherField")
        field.tap()
        field.typeText(custom)
        // In a short window the keyboard leaves room for just the prompt,
        // the active field and Send. Put it away to see the other controls.
        waitForKeyboard()
        dismissTranscriptKeyboard()
        waitUntilStill(waitFor("dock.question.option.2"), "the question's option came to rest")
        tap("dock.question.option.2")
        waitFor("dock.question.note")
        XCTAssertTrue(element("dock.question.option.2").isSelected)
        let note = "Keep saved stations"
        type(note, into: "dock.question.note")
        waitForKeyboard()
        dismissTranscriptKeyboard()
        shot("harbor-question-defer")
        // The way on to the next waiting session sits under the composer.
        tap("conversation.deferDecision")
        waitFor("transcript.retry")

        tap("conversation.needsYou")
        waitFor("transcript.approval")
        shot("harbor-approval-returned")
        tap("conversation.deferDecision")
        waitFor("dock.question")
        XCTAssertTrue(waitFor("dock.question.option.2").isSelected)
        XCTAssertEqual(waitFor("dock.question.note").value as? String, note)
        XCTAssertTrue(element("dock.question.send").isEnabled)
        shot("harbor-question-returned")
        // The own-words draft the option set aside comes back to the field.
        tap("dock.question.otherField")
        XCTAssertEqual(waitFor("dock.question.otherField").value as? String, custom)
        shot("harbor-custom-returned")
    }

    func testAnsweringAQuestionSendsItAndOffersTheNextSession() {
        launch("-demo", "-session", "long")
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        let button = waitFor("conversation.needsYou")
        // Hold, and the queue shows itself: the deck behind the button has
        // landed, so the question's gate can be judged against it. The rows
        // follow the Board's order: the approval, then the question.
        button.press(forDuration: 1.2)
        waitUntil("the queue lists every session that needs the person") { rows.count == 3 }
        rows.element(boundBy: 1).tap()
        waitFor("dock.question")
        waitFor("dock.question.text")
        // Nothing is chosen, so there is nothing to send, and while the
        // question is up the triage button is away.
        XCTAssertFalse(waitFor("dock.question.send").isEnabled)
        XCTAssertFalse(element("conversation.needsYou").exists)
        shot("dock-question")

        tap("dock.question.option.1")
        XCTAssertTrue(element("dock.question.option.1").isSelected)
        XCTAssertFalse(element("dock.question.option.0").isSelected)
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertTrue(first("dock.question.note", in: element("dock.question")).exists)
        XCTAssertTrue(element("dock.question.send").isEnabled)
        shot("dock-question-chosen")
        tap("dock.question.send")

        // The question leaves, and another session that needs the person is
        // one tap away.
        waitUntilGone(element("dock.question"))
        waitFor("dock.field")
        let next = waitFor("conversation.needsYou")
        shot("conversation-needs-you")
        next.tap()
        // The approval at the head of the queue still offers a way onward.
        waitFor("transcript.approval")
        XCTAssertTrue(waitFor("conversation.deferDecision").isHittable)
        shot("conversation-needs-you-opened")
    }

    /// Drags across `target` the ways a scroll or a swipe that starts on it
    /// would: sideways along it, a short way down inside it, and from it
    /// down past the options below.
    private func drag(across target: XCUIElement) {
        func point(_ x: CGFloat, _ y: CGFloat) -> XCUICoordinate {
            target.coordinate(withNormalizedOffset: CGVector(dx: x, dy: y))
        }
        XCTAssertTrue(target.isHittable)
        // Leftward: a rightward swipe anywhere goes back to the Board.
        point(0.85, 0.5).press(forDuration: 0.05, thenDragTo: point(0.15, 0.5))
        point(0.5, 0.2).press(
            forDuration: 0.05, thenDragTo: point(0.5, 0.8), withVelocity: .slow, thenHoldForDuration: 0.12)
        // How far the list coasts after that varies, and the last drag needs
        // the room below the option.
        backToTheEnd(showing: target)
        let end = point(0.5, 2.5)
        XCTAssertTrue(app.windows.firstMatch.frame.contains(end.screenPoint))
        point(0.5, 0.5).press(forDuration: 0.05, thenDragTo: end)
    }

    /// Returns to the live end, where a drag down may have scrolled away
    /// from it, and waits for `target` to come to rest there.
    private func backToTheEnd(showing target: XCUIElement) {
        element("transcript").swipeUp()
        waitUntilStill(target, "the option came to rest")
    }

    func testDraggingAcrossTheOptionsChoosesAndSendsNothing() {
        launch("-demo", "-session", "question")
        waitFor("dock.question.text")
        // The first two options, which show without a scroll on any screen.
        let options = (0..<2).map { element("dock.question.option.\($0)") }
        let chosenBefore = options.map(\.isSelected)
        for (index, option) in options.enumerated().reversed() {
            backToTheEnd(showing: waitFor(option))
            drag(across: option)
            shot("dock-question-dragged-\(index)")
        }
        shot("dock-question-dragged")
        XCTAssertEqual(options.map(\.isSelected), chosenBefore, "a drag chose an option")
        XCTAssertTrue(element("dock.question").exists, "a drag sent the answer")
    }

    func testATapOnlyChoosesAndSendSends() {
        launch("-demo", "-session", "question")
        let option = waitFor("dock.question.option.2")
        option.tap()
        XCTAssertTrue(option.isSelected)
        // Chosen, and still waiting for Send.
        _ = XCTWaiter().wait(for: [XCTestExpectation(description: "nothing more happens")], timeout: 1)
        XCTAssertTrue(element("dock.question").exists)
        tap("dock.question.send")
        waitUntilGone(element("dock.question"))
    }

    /// The answer field is the composer: the add menu, the field and Send
    /// in one capsule, with the same rest and typing poses as the
    /// conversation's own. The note on a choice sits above the composer.
    func testTheAnswerFieldIsAComposerWithSendBesideIt() {
        launch("-demo", "-session", "question")
        let card = waitFor("dock.question").frame
        let field = waitFor("dock.question.otherField")
        let send = waitFor("dock.question.send")
        let add = waitFor("dock.add")
        XCTAssertFalse(element("dock.question.other").exists, "a separate own-words button remains")
        XCTAssertTrue(card.contains(field.frame))
        for control in [add, send] {
            XCTAssertTrue(card.contains(control.frame), "\(control.identifier) left the card")
            // Frames round down a fraction of a point short of the target.
            XCTAssertGreaterThanOrEqual(min(control.frame.width, control.frame.height) + 1, 44)
        }
        // The capsule's two poses. At rest the row holds the add menu, the
        // field and Send, and nothing sits under the field. While the person
        // writes, the field stacks above the footer's model and effort, and
        // Send stays in reach above the keyboard.
        let restingUnderField = ["dock.model", "dock.effort", "dock.question.send", "dock.question.continue",
                                  "conversation.deferDecision"].compactMap { id in
            element(id).exists ? element(id) : nil
        }
        for control in restingUnderField {
            XCTAssertFalse(
                control.frame.intersects(field.frame),
                "\(control.identifier) \(control.frame) is under the resting field \(field.frame)")
        }
        XCTAssertLessThan(add.frame.minX, field.frame.minX + 1)
        XCTAssertFalse(send.isEnabled)
        field.tap()
        field.typeText("Keep a week")
        XCTAssertTrue(send.isEnabled)
        let keyboard = waitForKeyboard()
        XCTAssertLessThanOrEqual(send.frame.maxY, keyboard.frame.minY + 1, "Send is under the keyboard")
        XCTAssertFalse(
            send.frame.intersects(field.frame),
            "Send \(send.frame) is under the field while typing \(field.frame)")
        for id in ["dock.model", "dock.effort"] {
            XCTAssertTrue(waitFor(id).isHittable, "\(id) is not reachable while answering")
        }
        shot("dock-question-composer")
        tap("dock.question.send")
        waitUntilGone(element("dock.question"))
        waitFor(element("transcript.row.user", holding: "Keep a week"))
    }

    /// Choosing an option keeps the answer field as the place a note goes.
    func testTheNoteFieldFollowsTheOtherAnswer() {
        launch("-demo", "-session", "question")
        tap("dock.question.option.0")
        let note = waitFor("dock.question.note")
        let field = waitFor("dock.question.otherField")
        XCTAssertFalse(element("dock.question.other").exists)
        XCTAssertGreaterThanOrEqual(field.frame.minY, note.frame.maxY, "the field is above the note")
        // A chosen option, so Send is ready and the note stays optional.
        XCTAssertTrue(element("dock.question.send").isEnabled)
        // Tapping the field without typing leaves the chosen option in place.
        field.tap()
        XCTAssertTrue(waitFor("dock.question.option.0").isSelected, "tapping the field dropped the chosen option")
        XCTAssertTrue(waitFor("dock.question.send").isEnabled)
        waitFor("dock.question.note")
    }

    /// The model and effort in the question's composer open their pickers,
    /// as they do in the conversation's.
    func testTheQuestionComposerOpensTheModelAndEffortPickers() {
        launch("-demo", "-session", "question")
        let field = waitFor("dock.question.otherField")
        field.tap()
        field.typeText("Keep a week")
        waitFor("dock.model")
        waitFor("dock.effort")
        shot("dock-question-model-effort")
        tap("dock.effort")
        waitFor("session.effort.option.low").tap()
        waitUntilGone(element("session.effort.option.low"))
        // A typed answer keeps the composer open, so the model stays in reach.
        waitFor("dock.model")
        XCTAssertEqual(waitFor("dock.question.otherField").value as? String, "Keep a week")
        dismissTranscriptKeyboard()
        waitFor("dock.model")
        tap("dock.model")
        waitFor("session.model.provider")
        shot("dock-question-model-sheet")
    }

    /// With Return sends a message off, Return in an answer adds a line and
    /// leaves the answer unsent, as it does in the conversation's composer.
    func testReturnInAnAnswerFollowsTheReturnToSendSetting() {
        launch("-demo", "-session", "question")
        let field = waitFor("dock.question.otherField")
        field.tap()
        field.typeText("Keep a week")
        // A press of Return itself, which the setting governs. Typing a line
        // feed inserts a line whatever the setting says.
        field.typeKey("\n", modifierFlags: [])
        field.typeText("and ask again")
        XCTAssertEqual(field.value as? String, "Keep a week\nand ask again")
        XCTAssertTrue(waitFor("dock.question").exists, "Return sent the answer before it was finished")
        XCTAssertTrue(waitFor("dock.question.send").isEnabled)
        shot("dock-question-return-setting")
    }

    func testAQuestionIsAnsweredInThePersonsOwnWords() {
        launch("-demo", "-session", "question")
        let field = waitFor("dock.question.otherField")
        XCTAssertFalse(element("dock.question.send").isEnabled)
        let answer = "Keep a week and ask again later"
        field.tap()
        field.typeText(answer)
        XCTAssertTrue(element("dock.question.send").isEnabled)
        shot("dock-question-own-words")

        // An option taken instead puts the own-words draft away, and
        // tapping the field brings it back.
        waitForKeyboard()
        dismissTranscriptKeyboard()
        waitUntilStill(waitFor("dock.question.option.2"), "the question's option came to rest")
        tap("dock.question.option.2")
        XCTAssertEqual(waitFor("dock.question.note").value as? String, "")
        tap("dock.question.otherField")
        XCTAssertEqual(waitFor("dock.question.otherField").value as? String, answer)
        tap("dock.question.send")
        waitUntilGone(element("dock.question"))
        waitFor(element("transcript.row.user", holding: answer))
    }

    // MARK: An approval

    func testAllowingAnApprovalClearsItAndTheWorkGoesOn() {
        launch("-demo", "-session", "approval")
        let transcript = waitFor("transcript")
        let approval = waitFor(
            transcript.descendants(matching: .any).matching(identifier: "transcript.approval").firstMatch)
        let details = waitFor(
            approval.descendants(matching: .any).matching(identifier: "transcript.approval.details").firstMatch)
        let allow = waitFor(approval.buttons.matching(identifier: "transcript.approval.allow").firstMatch)
        let deny = waitFor(approval.buttons.matching(identifier: "transcript.approval.deny").firstMatch)
        XCTAssertTrue(allow.isHittable)
        XCTAssertTrue(deny.isHittable)
        XCTAssertTrue(transcript.frame.contains(details.frame))
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertFalse(app.keyboards.firstMatch.exists)
        // The approval is this conversation's own decision: the triage
        // button is away until it is decided.
        XCTAssertFalse(element("conversation.needsYou").exists)
        XCTAssertFalse(element("conversation.status").exists)
        shot("transcript-approval")
        waitFor("conversation.state")
        allow.tap()
        waitUntilGone(approval)
        waitFor("conversation.status")
        waitFor("dock.field")
        waitFor("conversation.needsYou")
        shot("transcript-approval-allowed")
    }

    /// A pending approval takes the place of the composer, Stop and the
    /// Needs you button: the card ends the screen, Deny refuses the request, and
    /// the composer and the queue come back once it is decided.
    func testAnApprovalTakesTheDockUntilItIsDenied() {
        launch("-demo", "-session", "long")
        // Reach the approval through the queue, so the queue is known to be
        // loaded when it steps aside. The rows follow the Board's order: the
        // approval, the question, then the failed session.
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitFor("conversation.needsYou").press(forDuration: 1.2)
        waitUntil("the queue lists every session that needs the person") { rows.count == 3 }
        rows.element(boundBy: 0).tap()

        let approval = waitFor("transcript.approval")
        let allow = element("transcript.approval.allow")
        let deny = element("transcript.approval.deny")
        waitUntil("the approval can be decided") { allow.isHittable && deny.isHittable }
        XCTAssertTrue(app.windows.firstMatch.frame.contains(approval.frame), "the approval runs off the screen")
        waitUntilGone(element("conversation.needsYou"))
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertFalse(element("dock.stop").exists)
        XCTAssertFalse(element("conversation.dock.bar").exists)
        shot("dock-approval-alone")

        // Reading with Find, the person is away from the card, and Stop is
        // theirs again until they come back to it.
        tap("conversation.find")
        waitFor("find.field")
        waitFor("dock.stop")
        tap("find.done")
        waitUntilGone(element("dock.stop"))

        deny.tap()
        waitUntilGone(approval)
        waitFor("dock.field")
        waitFor("conversation.needsYou")
    }

    func testComposerReturnsAfterTheFinalPendingApproval() {
        launch("-demo", "queued-approval", "-session", "approval")
        let first = element("transcript.approval.details", holding: "tax.proto")
        let second = element("transcript.approval.details", holding: "invoice.proto")
        waitFor(first)
        XCTAssertFalse(element("dock.field").exists)
        let followUp = "Update the billing client changelog."
        let queued = waitFor(element("dock.waiting.row", holding: followUp))
        tap("dock.waiting.more")
        XCTAssertFalse(waitFor("dock.waiting.edit").isEnabled)
        XCTAssertEqual(
            app.descendants(matching: .any).matching(identifier: "dock.waiting.editWaits").count, 1,
            "one line says when the queued messages can be edited")
        tap("dock.waiting.remove")
        waitUntilGone(queued)
        XCTAssertTrue(first.exists)
        shot("transcript-approval-first-of-two")
        tap("transcript.approval.deny")
        waitUntilGone(first)
        waitFor(second)
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertFalse(app.keyboards.firstMatch.exists)
        shot("transcript-approval-second")
        tap("transcript.approval.allow")
        waitUntilGone(second)
        waitFor("dock.field")
        XCTAssertEqual(count(of: "transcript.row.user", holding: followUp), 0)
    }

    // MARK: Attachments

    func testAPhotoFromTheLibraryIsAttachedAndRemoved() {
        launch("-demo", "-session", "long")
        attachLibraryPhoto()
        let chip = waitFor("dock.attachment")
        // A photo alone is a message.
        XCTAssertTrue(waitFor("dock.send").isEnabled)
        shot("dock-attachment")

        tap("dock.attachment.remove")
        waitUntilGone(chip)
        XCTAssertFalse(element("dock.send").isEnabled)
    }

    func testSelectedSkillAndPhotoAppearInlineAmongDraftText() {
        launch("-demo", "idle", "-session", "working")
        let field = waitFor("dock.field")
        field.tap()
        waitFor(app.keyboards.firstMatch)
        field.typeText("keep /test")
        tap("completion.skill.test-plan")
        waitUntil("the selected skill is in the draft") { field.value as? String == "keep /test-plan " }
        field.typeText("and ")
        attachLibraryPhoto()
        waitFor("dock.attachment")
        waitUntil("the staged image is in the draft") { field.value as? String == "keep /test-plan and [image 1] " }
        shot("composer-inline-skill-and-image")
        field.coordinate(withNormalizedOffset: CGVector(dx: 0.97, dy: 0.5)).tap()
        field.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("backspace first removes the space after the image") {
            field.value as? String == "keep /test-plan and [image 1]"
        }
        field.typeText(XCUIKeyboardKey.delete.rawValue)
        waitUntil("the attachment marker deletes as a whole") { field.value as? String == "keep /test-plan and " }
        XCTAssertTrue(element("dock.attachment").exists)
    }

    private func attachLibraryPhoto() {
        tap("dock.add")
        shot("dock-add-menu")
        tap("dock.add.photos")

        // The system's picker has no identifiers of ours: a cell of its
        // grid, then its confirming button, which carries the system's own
        // label and none of ours. It sits in a top bar, or in the Duo's
        // vertical bar.
        let photo = app.images.matching(identifier: "PXGGridLayout-Info").firstMatch
        waitFor(photo).tap()
        let done = app.buttons.matching(NSPredicate(format: "label == 'Done' AND isEnabled == true")).firstMatch
        shot("dock-photo-picked")
        waitFor(done).tap()
    }

    // MARK: The draft

    func testTheDraftIsThereAfterLeavingTheConversationAndComingBack() {
        launch("-demo")
        // On a short screen Recent starts below the Needs-you cards, and a
        // lazy stack builds its rows only once they come into view.
        let row = first("board.row.", in: waitFor("board.section.recent"))
        for _ in 0..<6 where !(row.waitForExistence(timeout: 2) && row.isHittable) {
            app.swipeUp()
        }
        waitFor(row)
        let session = row.identifier
        row.tap()
        type(message, into: "dock.field")

        // Back to the Board, and into the same session again. The system's
        // back button is in a top bar or in the Duo's vertical bar.
        tap("BackButton")
        waitFor("board.title")
        tap(session)
        waitForField(message)
        shot("dock-draft-restored")
    }

    func testRotatingWhileTypingKeepsTheDraftAndTheKeyboard() {
        launch("-demo", "-session", "question")
        tap("dock.question.option.0")
        tap("dock.question.send")
        waitUntilGone(element("dock.question"))
        type(message, into: "dock.field")
        XCUIDevice.shared.orientation = .landscapeLeft
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        waitForField(message)
        // The field still has the keyboard: typing goes on where it was.
        element("dock.field").typeText(" today")
        waitForField(message + " today")
        XCTAssertGreaterThan(waitFor("transcript").frame.height, 40)
        shot("dock-landscape-typing")

        XCUIDevice.shared.orientation = .portrait
        waitForField(message + " today")
        shot("dock-portrait-again")
    }

    func testADraftTypedAsAnApprovalArrivesIsKept() {
        launch("-demo", "-session", "failed")
        let retry = waitFor("transcript.retry")
        type(message, into: "dock.field")
        waitForField(message)
        waitFor(app.keyboards.firstMatch)
        let latest = element("transcript.jumpToLatest")
        if latest.isHittable { latest.tap() }
        // Retrying the failed turn makes it request approval while the draft is open.
        waitUntil("Retry is visible above the composer") {
            retry.isHittable && retry.frame.maxY <= self.element("dock.field").frame.minY
        }
        retry.tap()
        XCTAssertTrue(app.keyboards.firstMatch.exists)
        shot("dock-draft-during-retry")
        waitFor("transcript.approval")
        waitUntilGone(element("dock.field"))
        waitUntilGone(app.keyboards.firstMatch)
        shot("dock-draft-approval-arrived")
        tap("transcript.approval.deny")
        waitUntilGone(element("transcript.approval"))
        waitForField(message)
        XCTAssertFalse(app.keyboards.firstMatch.exists)
        shot("dock-draft-after-approval")
    }

    func testTypingOnRightAfterSendingKeepsWhatIsTyped() {
        launch("-demo", "-session", "long")
        type(message, into: "dock.field")
        tap("dock.send")
        // The turn starts while the person types the next message.
        element("dock.field").typeText("And the readme")
        waitFor("dock.steer")
        waitForField("And the readme")
        XCTAssertTrue(waitFor("dock.send").isEnabled)
        XCTAssertFalse(element("dock.stop").exists)
        shot("dock-typing-after-send")
    }
}
