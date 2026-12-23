import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// What a message's menu does with its words. It holds the session and
/// bindings, which stay the same from one pass of the conversation to the
/// next, and no closures, which would not: SwiftUI replaces an open menu when
/// its environment changes, and a menu being replaced drops a tap.
@MainActor
struct MessageQuoteActions {
    let scope: SessionScope
    /// Nil in a read-only transcript, which has no composer to receive a quote.
    let quoteFocus: Binding<Bool>?
    let selecting: Binding<MessageSelection?>
    /// Nil where `quoteFocus` is.
    let quoteFailed: Binding<Bool>?

    var canQuote: Bool { quoteFocus != nil }

    func quote(_ text: String) {
        do {
            try scope.composer.appendQuote(text)
            revealDraft()
        } catch { quoteFailed?.wrappedValue = true }
    }

    func select(_ source: String) {
        selecting.wrappedValue = MessageSelection(source: source, scope: scope)
    }

    func revealDraft() {
        if scope.presentation.find != nil { scope.presentation.endFind() }
        scope.presentation.leaveLocatedHistory()
        quoteFocus?.wrappedValue = true
    }
}

struct MessageSelection: Identifiable {
    let id = UUID()
    let source: String
    let scope: SessionScope
}

struct MessageQuoteMenu: View {
    let passage: () -> String
    let source: () -> String
    @Environment(\.messageQuotes) private var actions
    @Environment(\.canRevealDraft) private var canRevealDraft

    var body: some View {
        if let actions {
            if actions.canQuote {
                Button { actions.quote(passage()) } label: {
                    Label("Quote in reply", systemImage: "text.quote")
                }
                .disabled(!canRevealDraft)
                .accessibilityIdentifier("transcript.menu.quote")
            }
            Button { actions.select(source()) } label: {
                Label("Select text…", systemImage: "selection.pin.in.out")
            }
            .accessibilityIdentifier("transcript.menu.select")
        }
    }
}

struct QuoteSelectionSheet: View {
    let source: String
    /// Nil when there is no draft to quote into; the sheet then only selects.
    let quote: ((String) throws -> Void)?
    @Environment(\.dismiss) private var dismiss
    @Environment(\.canRevealDraft) private var canRevealDraft
    @State private var selection = ""
    @State private var saveFailed = false

    private var canInsert: Bool { quote != nil && canRevealDraft && !selection.isEmpty }

    var body: some View {
        NavigationStack {
            SelectableMessageText(source: source, selection: $selection)
                .background(Theme.paper)
                .navigationTitle(Text("Select text"))
                .toolbarTitleDisplayMode(.inline)
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button { dismiss() } label: { Label("Cancel", systemImage: "xmark") }
                            .accessibilityIdentifier("quote.cancel")
                    }
                    if quote != nil {
                        ToolbarItem(placement: .confirmationAction) {
                            Button(action: insert) { Label("Quote in reply", systemImage: "text.quote") }
                            .disabled(!canInsert)
                            .accessibilityIdentifier("quote.insert")
                        }
                    }
                }
                .alert("Couldn’t save the quote to your draft", isPresented: $saveFailed) { Button("OK") {} }
        }
        .presentationDetents([.large])
        .shortcutCommands(canInsert ? [.quote: insert] : [:])
    }

    private func insert() {
        do { try quote?(selection); dismiss() }
        catch { saveFailed = true }
    }
}

/// Only the selection sheet creates a text view. UIKit provides the same
/// selection handles, keyboard commands and VoiceOver rotor as a document.
private struct SelectableMessageText: UIViewRepresentable {
    let source: String
    @Binding var selection: String

    func makeCoordinator() -> Coordinator { Coordinator(selection: $selection) }

    func makeUIView(context: Context) -> UITextView {
        let view = UITextView()
        view.isEditable = false
        view.isSelectable = true
        view.backgroundColor = .clear
        view.textColor = UIColor(Theme.ink)
        view.tintColor = UIColor(Theme.accentInk)
        view.textContainerInset = UIEdgeInsets(top: 16, left: Metrics.pageMargin, bottom: 16, right: Metrics.pageMargin)
        view.textContainer.lineFragmentPadding = 0
        view.text = source
        view.delegate = context.coordinator
        view.accessibilityIdentifier = "quote.text"
        return view
    }

    func updateUIView(_ view: UITextView, context: Context) {
        let font = context.environment.readingBodyFont
        if view.font != font { view.font = font }
    }

    final class Coordinator: NSObject, UITextViewDelegate {
        let selection: Binding<String>
        init(selection: Binding<String>) { self.selection = selection }

        func textViewDidChangeSelection(_ textView: UITextView) {
            selection.wrappedValue = textView.selectedTextRange.flatMap { textView.text(in: $0) } ?? ""
        }
    }
}
