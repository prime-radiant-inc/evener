import UIKit

/// Keeps what the person types as they typed it, in every field of the app.
/// The keyboard's smart punctuation makes two hyphens a dash and straight
/// quotes curly, and then a command sent to an agent does not run and a
/// search for a flag finds nothing. SwiftUI's fields have no setting for it,
/// so each field is set as its editing begins.
@MainActor
final class LiteralTyping: NSObject {
    override init() {
        super.init()
        for name in [UITextField.textDidBeginEditingNotification, UITextView.textDidBeginEditingNotification] {
            NotificationCenter.default.addObserver(self, selector: #selector(editingBegan), name: name, object: nil)
        }
    }

    @objc private func editingBegan(_ notification: Notification) {
        switch notification.object {
        case let field as UITextField where field.smartDashesType != .no || field.smartQuotesType != .no:
            field.smartDashesType = .no
            field.smartQuotesType = .no
            // The keyboard is already up for the field as it was.
            field.reloadInputViews()
        case let view as UITextView where view.smartDashesType != .no || view.smartQuotesType != .no:
            view.smartDashesType = .no
            view.smartQuotesType = .no
            view.reloadInputViews()
        default:
            break
        }
    }
}
