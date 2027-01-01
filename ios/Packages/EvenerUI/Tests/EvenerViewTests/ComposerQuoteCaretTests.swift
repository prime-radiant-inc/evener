import SwiftUI
import Testing
import UIKit
@testable import EvenerUI

/// UIKit reports the caret while typing. Completions and quotes move it,
/// sometimes one update after their text reaches the field.
@MainActor
struct ComposerQuoteCaretTests {
    @Test func typingThroughADelayedSelectionUpdateKeepsCharactersInOrder() throws {
        let draft = Draft(text: "ab")
        let hosted = Hosted(draft)
        defer { hosted.close() }
        let field = try hosted.field(focused: true)
        field.selectedRange = NSRange(location: 1, length: 0)
        hosted.update()
        draft.renderedSelection = draft.selection
        field.insertText("c")
        field.insertText("d")
        hosted.update()
        field.insertText("e")
        #expect(draft.text == "acdeb")
        #expect(field.selectedRange == NSRange(location: 4, length: 0))
    }

    @Test func completingAnAlreadySpelledPathMovesTheCaretPastIt() throws {
        let draft = Draft(text: "@file here")
        let hosted = Hosted(draft)
        defer { hosted.close() }
        let field = try hosted.field(focused: true)
        field.selectedRange = NSRange(location: 2, length: 0)
        hosted.update()
        draft.selection.target = TextSelection(insertionPoint: draft.text.index(draft.text.startIndex, offsetBy: 5))
        hosted.update()
        #expect(field.selectedRange == NSRange(location: 5, length: 0))
    }

    @Test func theCaretFollowsAQuoteIntoAFieldThatHasFocus() throws {
        try checkCaretFollowsAQuote(focusedBefore: true)
    }

    @Test func theCaretFollowsAQuoteIntoAFieldWithoutFocus() throws {
        try checkCaretFollowsAQuote(focusedBefore: false)
    }

    /// The field does not report a caret moved while the draft's text is
    /// ahead of its own, so the binding can hold an older place.
    @Test func anUnrelatedUpdateLeavesTheCaretWhereThePersonPutIt() throws {
        let draft = Draft(text: "Initial observations")
        let hosted = Hosted(draft)
        defer { hosted.close() }
        let field = try hosted.field(focused: true)
        let older = draft.selection.current
        let text = draft.text
        let place = NSRange(location: 7, length: 0)

        draft.text += " and more"
        field.selectedRange = place
        draft.text = text
        draft.enterToSend = true
        hosted.update()
        try #require(field.enterToSend)
        try #require(draft.selection.current == older)
        #expect(field.selectedRange == place)
    }

    private func checkCaretFollowsAQuote(focusedBefore: Bool) throws {
        let draft = Draft(text: "Initial observations")
        let hosted = Hosted(draft)
        defer { hosted.close() }
        let field = try hosted.field(focused: focusedBefore)

        draft.text += "\n\n> A quoted passage\n\n"
        hosted.update()
        try #require(field.text == draft.text)
        try #require(field.isFirstResponder == focusedBefore)

        draft.selection.target = TextSelection(insertionPoint: draft.text.endIndex)
        draft.focused = true
        hosted.update()
        #expect(field.selectedRange == NSRange(location: draft.text.utf16.count, length: 0))
    }
}

/// The message field in a window of its own.
@MainActor
private final class Hosted {
    private let draft: Draft
    private let controller: UIHostingController<Harness>
    private let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 400))

    init(_ draft: Draft) {
        self.draft = draft
        controller = UIHostingController(rootView: Harness(draft: draft))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        update()
    }

    func close() { window.isHidden = true }

    func update() {
        for _ in 0..<20 {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }
    }

    /// The field with its caret at the draft's end, with or without focus.
    func field(focused: Bool) throws -> ComposerTextView.Input {
        let field = try #require(Self.input(in: controller.view))
        if focused {
            try #require(field.becomeFirstResponder())
            update()
        }
        try #require(field.isFirstResponder == focused)
        try #require(field.selectedRange == NSRange(location: draft.text.utf16.count, length: 0))
        return field
    }

    private static func input(in view: UIView) -> ComposerTextView.Input? {
        if let field = view as? ComposerTextView.Input { return field }
        return view.subviews.lazy.compactMap { input(in: $0) }.first
    }
}

@MainActor @Observable
private final class Draft {
    var text: String
    var selection = ComposerSelection()
    var renderedSelection: ComposerSelection?
    var focused = false
    var enterToSend = false

    init(text: String) {
        self.text = text
        selection.target = TextSelection(insertionPoint: text.endIndex)
    }
}

private struct Harness: View {
    @Bindable var draft: Draft

    var body: some View {
        // The composer updates its field when any of these changes.
        let _ = (draft.text, draft.selection, draft.focused)
        ComposerTextView(
            text: { draft.text }, didEdit: { text, _ in draft.text = text },
            selection: Binding(get: { draft.renderedSelection ?? draft.selection }, set: { draft.selection = $0 }),
            focused: $draft.focused,
            mentions: { [] }, attachmentRanges: { [] },
            lines: 6, enterToSend: draft.enterToSend, send: {}, steer: {})
    }
}
