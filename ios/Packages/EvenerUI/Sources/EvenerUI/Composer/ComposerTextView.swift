import EvenerDesign
import SwiftUI
import UIKit

/// The focused text input owns Return. A command on an ancestor can lose
/// to UIKit's multiline editing and input-method confirmation commands.
struct ComposerTextView: UIViewRepresentable {
    @Binding var text: String
    @Binding var selection: TextSelection?
    var focused: Binding<Bool>
    let lines: Int
    let enterToSend: Bool
    let send: () -> Void
    let steer: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> Input {
        let view = Input()
        view.delegate = context.coordinator
        view.backgroundColor = .clear
        view.textColor = UIColor(Theme.ink)
        view.tintColor = UIColor(Theme.accentInk)
        view.textContainerInset = .zero
        view.textContainer.lineFragmentPadding = 0
        view.accessibilityIdentifier = "dock.field"
        view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        return view
    }

    func updateUIView(_ view: Input, context: Context) {
        let coordinator = context.coordinator
        coordinator.field = self
        coordinator.updating = true
        defer { coordinator.updating = false }
        let traits = UITraitCollection(preferredContentSizeCategory: UIContentSizeCategory(context.environment.dynamicTypeSize))
        view.font = UIFont.preferredFont(forTextStyle: .body, compatibleWith: traits)
        view.enterToSend = enterToSend
        view.send = send
        view.steer = steer
        if view.markedTextRange == nil {
            if view.text != text { view.text = text }
            if let selection, case .selection(let range) = selection.indices,
               range.lowerBound >= text.startIndex, range.upperBound <= text.endIndex {
                let desired = NSRange(range, in: text)
                if view.selectedRange != desired { view.selectedRange = desired }
            }
        }
        if focused.wrappedValue, !view.isFirstResponder, view.window != nil { view.becomeFirstResponder() }
        if !focused.wrappedValue, view.isFirstResponder { view.resignFirstResponder() }
    }

    func sizeThatFits(_ proposal: ProposedViewSize, uiView: Input, context: Context) -> CGSize? {
        guard let width = proposal.width, width > 0, let font = uiView.font else { return nil }
        let needed = uiView.sizeThatFits(CGSize(width: width, height: .greatestFiniteMagnitude)).height
        return CGSize(width: width, height: ceil(max(font.lineHeight, min(needed, font.lineHeight * CGFloat(lines)))))
    }

    final class Coordinator: NSObject, UITextViewDelegate {
        var field: ComposerTextView
        var updating = false
        init(_ field: ComposerTextView) { self.field = field }

        func textViewDidChange(_ view: UITextView) {
            guard !updating else { return }
            field.text = view.text
            textViewDidChangeSelection(view)
            view.invalidateIntrinsicContentSize()
        }
        func textViewDidChangeSelection(_ view: UITextView) {
            guard !updating, view.text == field.text, let range = Range(view.selectedRange, in: field.text) else { return }
            field.selection = TextSelection(range: range)
        }
        func textViewDidBeginEditing(_ view: UITextView) { field.focused.wrappedValue = true }
        func textViewDidEndEditing(_ view: UITextView) { field.focused.wrappedValue = false }
    }

    final class Input: UITextView {
        var enterToSend = false
        var send: (() -> Void)?
        var steer: (() -> Void)?

        override var keyCommands: [UIKeyCommand]? {
            guard markedTextRange == nil else { return super.keyCommands }
            let modifiers: [UIKeyModifierFlags] = [[], .shift, .alternate, .control, .command]
            let keys = modifiers.map { flags in
                let command = UIKeyCommand(input: "\r", modifierFlags: flags, action: #selector(performReturn(_:)))
                command.wantsPriorityOverSystemBehavior = true
                return command
            }
            return keys + (super.keyCommands ?? [])
        }

        @objc private func performReturn(_ command: UIKeyCommand) {
            guard markedTextRange == nil else { return }
            let modifiers = command.modifierFlags
            if !modifiers.intersection([.command, .control]).isEmpty || (modifiers.isEmpty && enterToSend) {
                send?()
            } else if modifiers == .shift && !enterToSend {
                steer?()
            } else { insertText("\n") }
        }
    }
}
