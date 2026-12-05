import Testing
import UIKit
@testable import EvenerUI

@MainActor
struct ComposerKeyboardTests {
    @Test func returnCommandsUseTheCurrentSelectionAndPreference() throws {
        let field = ComposerTextView.Input()
        var sends = 0
        var steers = 0
        field.send = { sends += 1 }
        field.steer = { steers += 1 }
        field.text = "a🐈b"
        field.selectedRange = NSRange(location: 1, length: 2)
        try pressReturn(in: field, modifiers: [])
        #expect(field.text == "a\nb")
        #expect(field.selectedRange == NSRange(location: 2, length: 0))
        #expect(sends == 0)
        try pressReturn(in: field, modifiers: .shift)
        #expect(steers == 1)

        field.enterToSend = true
        field.selectedRange = NSRange(location: 2, length: 0)
        try pressReturn(in: field, modifiers: .shift)
        #expect(field.text == "a\n\nb")
        try pressReturn(in: field, modifiers: [])
        #expect(sends == 1)
        #expect(steers == 1)
        #expect(field.text == "a\n\nb")
    }

    @Test func composingTextKeepsReturnForTheInputMethod() throws {
        let field = ComposerTextView.Input()
        var sends = 0
        field.enterToSend = true
        field.send = { sends += 1 }
        let command = try returnCommand(in: field, modifiers: [])
        field.setMarkedText("入力", selectedRange: NSRange(location: 2, length: 0))
        #expect(field.markedTextRange != nil)
        #expect(field.keyCommands?.contains { $0.action == command.action } != true)
        // A command resolved just before the composition began must also defer.
        _ = field.perform(command.action, with: command)
        #expect(sends == 0)
        #expect(field.markedTextRange != nil)
        field.unmarkText()
        try pressReturn(in: field, modifiers: [])
        #expect(sends == 1)
    }

    private func pressReturn(in field: UITextView, modifiers: UIKeyModifierFlags) throws {
        let command = try returnCommand(in: field, modifiers: modifiers)
        _ = field.perform(command.action, with: command)
    }

    private func returnCommand(in field: UITextView, modifiers: UIKeyModifierFlags) throws -> UIKeyCommand {
        try #require(field.keyCommands?.first { $0.input == "\r" && $0.modifierFlags == modifiers })
    }
}
