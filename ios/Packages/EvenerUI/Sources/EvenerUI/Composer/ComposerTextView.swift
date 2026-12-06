import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// The focused text input owns Return. A command on an ancestor can lose
/// to UIKit's multiline editing and input-method confirmation commands.
struct ComposerTextView: UIViewRepresentable {
    let text: () -> String
    let didEdit: (String, NSRange?) -> Void
    @Binding var selection: TextSelection?
    var focused: Binding<Bool>
    let mentions: () -> [InputMention]
    let attachments: [ComposerAttachment]
    let lines: Int
    let enterToSend: Bool
    let send: () -> Void
    let steer: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> Input {
        let storage = NSTextStorage()
        let layout = ComposerPillLayout()
        storage.addLayoutManager(layout)
        let container = NSTextContainer()
        layout.addTextContainer(container)
        let view = Input(frame: .zero, textContainer: container)
        view.pillStorage = storage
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
            let text = text()
            if coordinator.lastModelText != text {
                if view.text != text { view.text = text }
                coordinator.lastModelText = text
            }
            view.updatePills(mentions: mentions(), attachments: attachments)
            if view.text == text, let selection, case .selection(let range) = selection.indices,
               range.lowerBound >= text.startIndex, range.upperBound <= text.endIndex {
                let desired = view.snappingSelection(NSRange(range, in: text))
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
        // An unchanged binding does not replace UIKit's uncommitted text.
        var lastModelText: String?
        private var pendingEdit: (result: String, range: NSRange)?
        init(_ field: ComposerTextView) { self.field = field }

        func textView(_ view: UITextView, shouldChangeTextIn range: NSRange, replacementText replacement: String) -> Bool {
            let before = view.text ?? ""
            if before == field.text(), let splice = Range(range, in: before) {
                pendingEdit = (before.replacingCharacters(in: splice, with: replacement), range)
            }
            return true
        }
        func textViewDidChange(_ view: UITextView) {
            guard !updating, view.markedTextRange == nil else { return }
            textViewDidChangeSelection(view)
            view.invalidateIntrinsicContentSize()
        }
        func textViewDidChangeSelection(_ view: UITextView) {
            guard !updating, view.markedTextRange == nil, field.text() == lastModelText else { return }
            if view.text != field.text() {
                let edit = pendingEdit.flatMap { $0.result == view.text ? $0.range : nil }
                pendingEdit = nil
                field.didEdit(view.text, edit)
                lastModelText = field.text()
            }
            if let input = view as? Input {
                input.updatePills(mentions: field.mentions(), attachments: field.attachments)
                let snapped = input.snappingSelection(view.selectedRange)
                if snapped != view.selectedRange {
                    updating = true
                    view.selectedRange = snapped
                    updating = false
                }
            }
            guard let range = Range(view.selectedRange, in: field.text()) else { return }
            field.selection = TextSelection(range: range)
        }
        func textViewDidBeginEditing(_ view: UITextView) { field.focused.wrappedValue = true }
        func textViewDidEndEditing(_ view: UITextView) { field.focused.wrappedValue = false }
    }

    final class Input: UITextView {
        var enterToSend = false
        var send: (() -> Void)?
        var steer: (() -> Void)?
        fileprivate var pillStorage: NSTextStorage?
        private var slashPills: [NSRange] = []

        func updatePills(mentions: [InputMention], attachments: [ComposerAttachment]) {
            guard let layout = layoutManager as? ComposerPillLayout else { return }
            let draft = text ?? ""
            slashPills = mentions.compactMap { $0.range(in: draft).map { NSRange($0, in: draft) } }
            let files = draft.matches(of: #/(?:^|[\s(\[{"<'])(@(?:"(?:[^"\\\r\n]|\\.)+"|[^\s@"(),;!?\[\]{}]+))/#)
                .map { $0.1.startIndex..<$0.1.endIndex }
            let anchors = attachments.flatMap { draft.ranges(of: $0.markerText) }
            layout.pills = slashPills + (files + anchors).map { NSRange($0, in: draft) }
        }

        func snappingSelection(_ selection: NSRange) -> NSRange {
            let start = selection.location
            let end = NSMaxRange(selection)
            let first = slashPills.first { $0.location < start && start < NSMaxRange($0) }
            if start == end, let first {
                let nearest = start - first.location < NSMaxRange(first) - start ? first.location : NSMaxRange(first)
                return NSRange(location: nearest, length: 0)
            }
            let last = slashPills.first { $0.location < end && end < NSMaxRange($0) }
            let lower = first?.location ?? start
            return NSRange(location: lower, length: (last.map(NSMaxRange) ?? end) - lower)
        }

        override func deleteBackward() {
            if markedTextRange == nil, selectedRange.length == 0,
               let pill = slashPills.first(where: { NSMaxRange($0) == selectedRange.location }) {
                selectedRange = pill
                // UIKit's smart deletion also consumes neighboring spaces
                // for selected words. The pill owns only its slash reference.
                let original = smartInsertDeleteType
                smartInsertDeleteType = .no
                super.deleteBackward()
                smartInsertDeleteType = original
                return
            }
            super.deleteBackward()
        }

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

/// The editor keeps its real text, ranges and UIKit editing pipeline. Pills
/// are drawn behind the corresponding glyphs and never enter the text storage.
private final class ComposerPillLayout: NSLayoutManager {
    var pills: [NSRange] = [] {
        didSet {
            guard pills != oldValue, let textStorage else { return }
            invalidateDisplay(forCharacterRange: NSRange(location: 0, length: textStorage.length))
        }
    }

    override func drawBackground(forGlyphRange glyphs: NSRange, at origin: CGPoint) {
        UIColor(Theme.accentInk).withAlphaComponent(0.14).setFill()
        for pill in pills {
            let range = NSIntersectionRange(glyphs, glyphRange(forCharacterRange: pill, actualCharacterRange: nil))
            guard range.length > 0, let container = textContainer(forGlyphAt: range.location, effectiveRange: nil) else { continue }
            enumerateEnclosingRects(forGlyphRange: range, withinSelectedGlyphRange: NSRange(location: NSNotFound, length: 0),
                                    in: container) { rect, _ in
                let frame = rect.offsetBy(dx: origin.x, dy: origin.y).insetBy(dx: -2, dy: 1)
                UIBezierPath(roundedRect: frame, cornerRadius: 5).fill()
            }
        }
        super.drawBackground(forGlyphRange: glyphs, at: origin)
    }
}
