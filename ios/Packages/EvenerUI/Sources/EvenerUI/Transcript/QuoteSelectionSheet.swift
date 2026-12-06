import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

struct MessageQuoteActions {
    let quote: @MainActor (String) -> Void
    let select: @MainActor (String) -> Void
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

    var body: some View {
        if let actions {
            Button { actions.quote(passage()) } label: {
                Label("Quote in reply", systemImage: "text.quote")
            }
            .accessibilityIdentifier("transcript.menu.quote")
            Button { actions.select(source()) } label: {
                Label("Select text…", systemImage: "selection.pin.in.out")
            }
            .accessibilityIdentifier("transcript.menu.select")
        }
    }
}

struct QuoteSelectionSheet: View {
    let source: String
    let quote: (String) throws -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var selection = ""
    @State private var saveFailed = false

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
                    ToolbarItem(placement: .confirmationAction) {
                        Button(action: insert) { Label("Quote in reply", systemImage: "text.quote") }
                        .disabled(selection.isEmpty)
                        .accessibilityIdentifier("quote.insert")
                    }
                }
                .alert("Couldn’t save the quote to your draft", isPresented: $saveFailed) { Button("OK") {} }
        }
        .presentationDetents([.large])
        .shortcutCommands(selection.isEmpty ? [:] : [.quote: insert])
    }

    private func insert() {
        do { try quote(selection); dismiss() }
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
        let category = UIContentSizeCategory(context.environment.dynamicTypeSize)
        let traits = UITraitCollection(preferredContentSizeCategory: category)
        let base = UIFont.preferredFont(forTextStyle: .body, compatibleWith: traits)
        let font = base.withSize(base.pointSize * context.environment.readingTextScale)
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
