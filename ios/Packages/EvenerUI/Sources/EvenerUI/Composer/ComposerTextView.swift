import AppWireTypes
import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// UIKit reports the current range as the person types. Only an explicit
/// move (quote, completion or attachment) asks UIKit to set it back.
struct ComposerSelection {
    var current: TextSelection?
    private(set) var move = 0

    var target: TextSelection? {
        get { current }
        set {
            current = newValue
            move += 1
        }
    }
}

func composerInsertionRange(_ selection: TextSelection?, in text: String) -> Range<String.Index> {
    if let selection, case .selection(let range) = selection.indices,
       range.lowerBound >= text.startIndex, range.upperBound <= text.endIndex,
       Range(NSRange(range, in: text), in: text) != nil { return range }
    return text.endIndex..<text.endIndex
}

/// The focused text input owns Return. A command on an ancestor can lose
/// to UIKit's multiline editing and input-method confirmation commands.
struct ComposerTextView: UIViewRepresentable {
    let text: () -> String
    let didEdit: (String, NSRange?) -> Void
    @Binding var selection: ComposerSelection
    var focused: Binding<Bool>
    let mentions: () -> [InputMention]
    let attachmentRanges: () -> [NSRange]
    var accessibilityIdentifier = "dock.field"
    var accessibilityLabel: String?
    var minLines = 1
    let lines: Int
    let enterToSend: Bool
    let send: () -> Void
    let steer: () -> Void
    var commandReturn: (() -> Void)?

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
        view.accessibilityIdentifier = accessibilityIdentifier
        view.accessibilityLabel = accessibilityLabel
        view.setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        return view
    }

    func updateUIView(_ view: Input, context: Context) {
        let coordinator = context.coordinator
        coordinator.field = self
        coordinator.updating = true
        defer { coordinator.updating = false }
        let font = context.environment.readingBodyFont
        if view.font != font, view.markedTextRange == nil { view.font = font }
        view.enterToSend = enterToSend
        if view.isEditable != context.environment.isEnabled { view.isEditable = context.environment.isEnabled }
        view.send = send
        view.steer = steer
        view.commandReturn = commandReturn
        let shouldFocus = focused.wrappedValue && view.isEditable
        let gainingFocus = shouldFocus && !view.isFirstResponder && view.window != nil
        if view.markedTextRange == nil {
            let text = text()
            let replaced = !coordinator.publishingEdit && coordinator.lastModelText != text && view.text != text
            if replaced { view.text = text }
            let matchesModel = view.text == text
            if matchesModel { coordinator.lastModelText = text }
            view.updatePills(mentions: mentions(), attachmentRanges: matchesModel ? attachmentRanges() : [], repaint: replaced)
            // SwiftUI may deliver an old caret after newer native edits, or
            // deliver a quote's move one update after the text itself.
            if matchesModel, replaced || selection.move > coordinator.appliedMove,
               let current = selection.current, case .selection(let range) = current.indices,
               range.lowerBound >= text.startIndex, range.upperBound <= text.endIndex {
                let desired = view.snappingSelection(NSRange(range, in: text))
                if view.selectedRange != desired { view.selectedRange = desired }
                coordinator.appliedMove = selection.move
            }
        }
        // Moving focus during a view update reenters SwiftUI's responder graph.
        if gainingFocus {
            Task { @MainActor [weak view, weak coordinator = context.coordinator] in
                guard let view, view.window != nil, view.isEditable, coordinator?.field.focused.wrappedValue == true else { return }
                view.becomeFirstResponder()
            }
        }
        if !shouldFocus, view.isFirstResponder { view.resignFirstResponder() }
    }

    func sizeThatFits(_ proposal: ProposedViewSize, uiView: Input, context: Context) -> CGSize? {
        guard let width = proposal.width, width > 0, let font = uiView.font else { return nil }
        let needed = uiView.sizeThatFits(CGSize(width: width, height: .greatestFiniteMagnitude)).height
        return CGSize(width: width, height: ceil(max(font.lineHeight * CGFloat(minLines), min(needed, font.lineHeight * CGFloat(lines)))))
    }

    final class Coordinator: NSObject, UITextViewDelegate {
        var field: ComposerTextView
        var updating = false
        private(set) var publishingEdit = false
        // An unchanged binding does not replace UIKit's uncommitted text.
        var lastModelText: String?
        var appliedMove = 0
        private var pendingEdit: (result: String, range: NSRange)?
        init(_ field: ComposerTextView) {
            self.field = field
        }

        func textView(_ view: UITextView, shouldChangeTextIn range: NSRange, replacementText replacement: String) -> Bool {
            let before = view.text ?? ""
            if before == field.text(), let splice = Range(range, in: before) {
                pendingEdit = (before.replacingCharacters(in: splice, with: replacement), range)
            }
            return true
        }
        func textViewDidChange(_ view: UITextView) {
            guard !updating, view.markedTextRange == nil, field.text() == lastModelText else { return }
            reconcileText(view)
            view.invalidateIntrinsicContentSize()
        }
        private func reconcileText(_ view: UITextView) {
            if view.text != field.text() {
                let edit = pendingEdit.flatMap { $0.result == view.text ? $0.range : nil }
                pendingEdit = nil
                // Saving the draft can refresh SwiftUI while its binding still
                // contains the text from before this UIKit edit.
                publishingEdit = true
                defer { publishingEdit = false }
                lastModelText = view.text
                field.didEdit(view.text, edit)
                lastModelText = field.text()
            }
        }
        func textViewDidChangeSelection(_ view: UITextView) {
            guard !updating, view.markedTextRange == nil, field.text() == lastModelText else { return }
            reconcileText(view)
            if let input = view as? Input {
                let nativeSelection = view.selectedRange
                updating = true
                input.updatePills(mentions: field.mentions(), attachmentRanges: field.attachmentRanges())
                let snapped = input.snappingSelection(nativeSelection)
                if snapped != view.selectedRange { view.selectedRange = snapped }
                updating = false
            }
            guard let range = Range(view.selectedRange, in: field.text()) else { return }
            field.selection.current = TextSelection(range: range)
        }
        func textViewDidBeginEditing(_ view: UITextView) { field.focused.wrappedValue = true }
        func textViewDidEndEditing(_ view: UITextView) { field.focused.wrappedValue = false }
    }

    final class Input: UITextView {
        var enterToSend = false
        var send: (() -> Void)?
        var steer: (() -> Void)?
        var commandReturn: (() -> Void)?
        fileprivate var pillStorage: NSTextStorage?
        private var atomicPills: [NSRange] = []
        private var paintedPills: [NSRange] = []

        func updatePills(mentions: [InputMention], attachmentRanges: [NSRange], repaint: Bool = false) {
            guard let layout = layoutManager as? ComposerPillLayout else { return }
            let draft = text ?? ""
            atomicPills = mentions.compactMap { $0.range(in: draft).map { NSRange($0, in: draft) } } + attachmentRanges
            let files = draft.matches(of: #/(?:^|[\s(\[{"<'])(@(?:"(?:[^"\\\r\n]|\\.)+"|[^\s@"(),;!?\[\]{}]+))/#)
                .map { $0.1.startIndex..<$0.1.endIndex }
            if repaint || atomicPills != paintedPills {
                let ink = UIColor(Theme.ink)
                let accent = UIColor(Theme.accentInk)
                textStorage.beginEditing()
                textStorage.addAttribute(.foregroundColor, value: ink, range: NSRange(location: 0, length: textStorage.length))
                for pill in atomicPills where NSMaxRange(pill) <= textStorage.length {
                    textStorage.addAttribute(.foregroundColor, value: accent, range: pill)
                }
                textStorage.endEditing()
                paintedPills = atomicPills
            }
            let caret = selectedRange.location
            let inactiveFiles = files.map { NSRange($0, in: draft) }
                .filter { caret < $0.location || caret > NSMaxRange($0) }
            layout.pills = atomicPills + inactiveFiles
        }

        func snappingSelection(_ selection: NSRange) -> NSRange {
            let start = selection.location
            let end = NSMaxRange(selection)
            let first = atomicPills.first { $0.location < start && start < NSMaxRange($0) }
            if start == end, let first {
                let nearest = start - first.location < NSMaxRange(first) - start ? first.location : NSMaxRange(first)
                return NSRange(location: nearest, length: 0)
            }
            let last = atomicPills.first { $0.location < end && end < NSMaxRange($0) }
            let lower = first?.location ?? start
            return NSRange(location: lower, length: (last.map(NSMaxRange) ?? end) - lower)
        }

        override func deleteBackward() {
            if markedTextRange == nil, selectedRange.length == 0,
               let pill = atomicPills.first(where: { NSMaxRange($0) == selectedRange.location }) {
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
            if modifiers.contains(.command) {
                (commandReturn ?? send)?()
            } else if modifiers.contains(.control) || (modifiers.isEmpty && enterToSend) {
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
        let accent = UIColor(Theme.accentInk)
        accent.withAlphaComponent(0.18).setFill()
        accent.withAlphaComponent(0.40).setStroke()
        for pill in pills {
            let range = NSIntersectionRange(glyphs, glyphRange(forCharacterRange: pill, actualCharacterRange: nil))
            guard range.length > 0, let container = textContainer(forGlyphAt: range.location, effectiveRange: nil) else { continue }
            enumerateEnclosingRects(forGlyphRange: range, withinSelectedGlyphRange: NSRange(location: NSNotFound, length: 0),
                                    in: container) { rect, _ in
                let frame = rect.offsetBy(dx: origin.x, dy: origin.y).insetBy(dx: -2, dy: 1)
                let shape = UIBezierPath(roundedRect: frame, cornerRadius: frame.height / 2)
                shape.lineWidth = 0.5
                shape.fill()
                shape.stroke()
            }
        }
        super.drawBackground(forGlyphRange: glyphs, at: origin)
    }
}
