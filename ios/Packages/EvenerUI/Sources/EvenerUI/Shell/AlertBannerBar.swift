import Combine
import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// The banner that drops in when a session other than the one on screen
/// starts needing the person: its name, and why. Tapping it opens that
/// session; it leaves by itself.
///
/// This is the content of a top safe-area bar under a column's navigation
/// bar, so it floats over content and never covers a toolbar. With no alert
/// it is empty and takes no room.
struct AlertBannerBar: View {
    let app: AppModel

    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        ZStack {
            if let alert = app.alert {
                AlertBanner(
                    alert.row.state.signal ?? .needsYou,
                    session: Text(verbatim: alert.row.title),
                    reason: alert.row.needsYouReason
                ) {
                    app.open(alert)
                }
                // A banner is a glance: a long question is cut short here
                // and read in full in the conversation.
                .lineLimit(3)
                .accessibilityShowsLargeContentViewer {
                    Label {
                        Text(verbatim: alert.row.title)
                    } icon: {
                        Image(systemName: "bell")
                    }
                }
                .accessibilityHint(Text("Opens the session", comment: "Accessibility hint of the alert banner."))
                .accessibilityIdentifier("alert.banner")
                .frame(maxWidth: 560)
                .padding(.horizontal, Metrics.pageMargin)
                .padding(.vertical, 6)
                .transition(reduceMotion ? .opacity : .move(edge: .top).combined(with: .opacity))
                // A newer alert replaces the banner instead of editing it.
                .id(alert.id)
            }
        }
        .frame(maxWidth: .infinity)
        .animation(.snappy(duration: 0.3), value: app.alert?.id)
    }
}

extension View {
    /// Marks the moment a session starts needing the person, once for the
    /// whole app however many columns show the banner: the firmer haptic,
    /// unless the person turned it off, and a word to VoiceOver.
    func alertArrival(app: AppModel) -> some View {
        // The count changes only when an alert arrives, never when one
        // leaves, so the banner going away is silent.
        haptic(.needsYou, trigger: app.alertsRaised, isEnabled: app.settings.alertHaptics)
            .modifier(EditorAlertHold(app: app))
            .onChange(of: app.alertsRaised) {
                guard let alert = app.alert else { return }
                AccessibilityNotification.Announcement(
                    String(
                        localized: "\(alert.row.title) needs you",
                        comment: "VoiceOver announcement when a session starts needing the person. The placeholder is its name.")
                ).post()
            }
    }
}

extension FocusedValues {
    @Entry var evenerDraftHasText: Bool? = nil
}

/// Observe the focused editor in any native form, including a hardware keyboard.
/// The composer also publishes its value because Send clears the draft in place.
private struct EditorAlertHold: ViewModifier {
    let app: AppModel
    @FocusedValue(\.evenerDraftHasText) private var draftHasText
    @State private var owner = UUID()
    @State private var editor: ObjectIdentifier?
    @State private var hasText = false

    private static let events = [
        UITextField.textDidBeginEditingNotification, UITextField.textDidChangeNotification, UITextField.textDidEndEditingNotification,
        UITextView.textDidBeginEditingNotification, UITextView.textDidChangeNotification, UITextView.textDidEndEditingNotification
    ]

    func body(content: Content) -> some View {
        content
            .onReceive(Publishers.MergeMany(Self.events.map { NotificationCenter.default.publisher(for: $0) })) { note in
                guard let view = note.object as? UIView else { return }
                let id = ObjectIdentifier(view)
                if note.name == UITextField.textDidEndEditingNotification || note.name == UITextView.textDidEndEditingNotification {
                    guard editor == id else { return }
                    editor = nil
                    hasText = false
                } else {
                    guard view.isFirstResponder else { return }
                    editor = id
                    let text: String?
                    if let field = view as? UITextField { text = field.text }
                    else if let area = view as? UITextView, area.isEditable { text = area.text }
                    else { text = nil }
                    hasText = text?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == false
                }
            }
            .onChange(of: draftHasText ?? hasText, initial: true) { _, active in
                app.setAlertEditing(owner, active: active)
            }
            .onDisappear { app.setAlertEditing(owner, active: false) }
    }
}
