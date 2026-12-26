import AppWireTypes
import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI
import UIKit

/// The person's editable note and the agent's read-only note.
struct OverviewNotes: View {
    let notes: NotesController
    let agentNote: String
    /// While the session cannot take a note, the draft waits on this iPhone.
    let writable: Bool

    @FocusState private var focused: Bool

    var body: some View {
        Section {
            NoteField(notes: notes, writable: writable, focused: $focused)
                .overviewRow()
            let agentNote = agentNote.trimmingCharacters(in: .whitespacesAndNewlines)
            if !agentNote.isEmpty {
                AgentNote(text: agentNote)
                    .overviewRow()
            }
        }
        .overviewSection()
        .onChange(of: focused) { _, focused in
            if focused { notes.focus() } else { notes.blur() }
        }
        .onDisappear { Task { await notes.flush() } }
    }
}

/// The URLs saved to this session. Removal requires a writable session.
struct OverviewLinks: View {
    let notes: NotesController
    let links: [SessionURL]
    let model: ThreadModel
    let writable: Bool
    @State private var removalFailed: SessionURL?

    var body: some View {
        Section {
            ForEach(links, id: \.id) { link in
                LinkRow(link: link, model: model, remove: writable ? { remove(link) } : nil)
                    .overviewRow()
            }
        }
        .overviewSection()
        .alert(
            LocalizedStringResource("Couldn't remove the link", comment: "Title when removing a session link failed."),
            item: $removalFailed
        ) { _ in
            Button(role: .cancel) {} label: {
                Text("OK", comment: "Closes a message.")
            }
        } message: { link in
            Text(verbatim: link.url)
        }
    }

    private func remove(_ link: SessionURL) {
        Task {
            switch await notes.removeLink(link.id) {
            case .removed, .noInstance:
                // A removed link leaves with the hub's next notes update;
                // with no live session there was nothing to send.
                break
            case .failed:
                removalFailed = link
            }
        }
    }
}

/// The person's note. Every keystroke goes to the store, which keeps the
/// draft on the device and saves it to the hub after the field is left.
private struct NoteField: View {
    let notes: NotesController
    let writable: Bool
    var focused: FocusState<Bool>.Binding

    /// What the field shows. The store clips the note at its limit, but a
    /// keystroke past the limit leaves the store's text unchanged, so a
    /// field bound straight to it is never told to drop the extra
    /// characters and shows text that will not be saved. This copy changes
    /// on every keystroke and is put back to the store's text after each,
    /// which makes the field let go of anything clipped.
    @State private var shown: String

    init(notes: NotesController, writable: Bool, focused: FocusState<Bool>.Binding) {
        self.notes = notes
        self.writable = writable
        self.focused = focused
        _shown = State(initialValue: notes.text)
    }

    /// From here on the field shows how much room is left.
    private static let countFrom = NotesController.noteLimit * 9 / 10

    /// The note has not reached the hub and is waiting on this iPhone: a
    /// save failed, or the field was left while the session could not take
    /// it. It goes once the session has a live instance again.
    private var kept: Bool {
        switch notes.phase {
        case .failed: true
        case .editing, .scheduled: !writable && !focused.wrappedValue
        case .clean, .saving, .saved: false
        }
    }

    var body: some View {
        let length = notes.text.unicodeScalars.count
        let kept = kept
        return MarkedRow {
            Image(systemName: "person")
                .font(.system(.footnote, design: .default, weight: .medium))
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
        } content: {
            VStack(alignment: .leading, spacing: 6) {
                ZStack(alignment: .topLeading) {
                    // A field that has scrolled within itself reports no
                    // first baseline, which would drop the row's mark to the
                    // count below. This line, set as the field's first line
                    // is, gives the row that baseline.
                    Text(verbatim: "X")
                        .textStyle(.message)
                        .hidden()
                        .accessibilityHidden(true)
                    TextField(
                        text: $shown,
                        prompt: Text("Add a note for this session", comment: "Placeholder of the person's note in the Overview."),
                        axis: .vertical
                    ) {
                        Text("Your note", comment: "Accessibility label of the person's note in the Overview.")
                    }
                    .textStyle(.message)
                    .foregroundStyle(Theme.ink)
                    // A long note scrolls inside the field, which keeps the
                    // caret and the count above the keyboard.
                    .lineLimit(1...12)
                    .focused(focused)
                    .onChange(of: shown) { _, typed in
                        guard typed != notes.text else { return }
                        notes.edit(typed)
                        if shown != notes.text { shown = notes.text }
                    }
                    // The hub's note, or a kept draft, replaced the text.
                    .onChange(of: notes.text) { _, stored in
                        if shown != stored { shown = stored }
                    }
                    .accessibilityIdentifier("overview.note")
                }
                if !focused.wrappedValue {
                    LinkedMarkdown(MarkdownLinks.inline(shown)) { text in
                        let destinations = MarkdownLinks.destinations(in: text)
                        // The scan needs a view to attach to before it finds the first link.
                        VStack(alignment: .leading) {
                            if destinations.count == 1, let link = destinations.first {
                                Link(destination: link.url) { Label(link.label, systemImage: "link") }
                                    .accessibilityIdentifier("overview.note.link")
                            } else if !destinations.isEmpty {
                                Menu("Links in note", systemImage: "link") {
                                    ForEach(destinations, id: \.url) { link in
                                        Link(link.label, destination: link.url)
                                    }
                                }
                            }
                        }
                        .textStyle(.caption)
                    }
                }
                if length >= Self.countFrom || kept {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        if kept {
                            Text(
                                "Kept on this iPhone until the hub takes it",
                                comment: "The person's note has not reached the hub yet and is saved on the phone.")
                        }
                        Spacer(minLength: 0)
                        if length >= Self.countFrom {
                            Text(
                                "\(length) of \(NotesController.noteLimit)",
                                comment: "Characters used in the person's note, of the most it can hold.")
                                .accessibilityIdentifier("overview.note.count")
                        }
                    }
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                }
            }
        }
        .inspectorRowPadding()
    }
}

/// What the agent keeps for itself on this session. Only the agent writes
/// it.
private struct AgentNote: View {
    let text: String

    var body: some View {
        MarkedRow {
            Image(systemName: "sparkles")
                .font(.system(.footnote, design: .default, weight: .medium))
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
        } content: {
            VStack(alignment: .leading, spacing: 3) {
                Text("The agent's note", comment: "Label over the agent's own note in the Overview.")
                    .textStyle(.caption)
                    .foregroundStyle(Theme.inkTertiary)
                SessionMarkdownText(text, style: .prose)
                    .foregroundStyle(Theme.ink)
            }
        }
        .inspectorRowPadding()
        .accessibilityElement(children: .contain)
        .copiesOnLongPress(text)
        .accessibilityIdentifier("overview.agentNote")
    }
}

/// A link on the session. Tapping opens it; a swipe or the long-press menu
/// removes it.
private struct LinkRow: View {
    let link: SessionURL
    let model: ThreadModel
    /// Nil while the session cannot take a removal.
    let remove: (() -> Void)?

    @Environment(\.openURL) private var openURL

    var body: some View {
        // A link that opens nothing is a plain row, so it does not announce
        // itself as a button or a link.
        Group {
            if let url = destinationURL {
                Button { openURL(url) } label: { rowLabel }
                    .buttonStyle(.plain)
            } else {
                rowLabel
            }
        }
        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
            if let remove {
                Button(action: remove) { removeLabel }
                    .tint(Theme.destructiveAction)
                    .accessibilityIdentifier("overview.link.remove")
            }
        }
        .contextMenu {
            Button(action: copy) { copyLabel }
            if let remove {
                Button(action: remove) { removeLabel }
            }
        }
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(destinationURL == nil ? [] : .isLink)
        .accessibilityActions {
            Button(action: copy) { copyLabel }
            if let remove {
                Button(action: remove) { removeLabel }
            }
        }
        .accessibilityIdentifier("overview.link")
    }

    private var rowLabel: some View {
        MarkedRow {
            RowGlyph(symbol: OverviewSection.links.symbol)
        } content: {
            // The end mark, not an accent title, says where a tap goes.
            // A link saved without a label is titled by its address, set
            // as the address line is, and the address is not repeated.
            let titledByAddress = title == link.url
            OverviewRowLines(end: end) {
                Text(verbatim: title)
                    .textStyle(titledByAddress ? .code : .rowTitle)
                    .fontWeight(.regular)
                    .foregroundStyle(Theme.ink)
                    .lineLimit(2)
            } lines: {
                if !titledByAddress {
                    Text(verbatim: link.url)
                        .textStyle(.code)
                        .foregroundStyle(Theme.inkTertiary)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
            }
        }
        .inspectorRowPadding()
        .contentShape(Rectangle())
    }

    /// The label the link was saved with, else its address.
    private var title: String {
        let label = link.label.trimmingCharacters(in: .whitespacesAndNewlines)
        return label.isEmpty ? link.url : label
    }

    /// What a tap opens, decided by the session link handler this page sits
    /// under, so the mark and the tap cannot disagree.
    private var destination: SessionLinkDestination? {
        URL(string: link.url).flatMap { SessionLinkDestination($0, model: model) }
    }

    /// The address a tap hands to the handler; nil when it opens nothing.
    private var destinationURL: URL? {
        destination == nil ? nil : URL(string: link.url)
    }

    private var end: OverviewRowEnd {
        switch destination {
        case .outside: .leaves
        case .entity, .file: .push
        case nil: .none
        }
    }

    private func copy() {
        UIPasteboard.general.string = link.url
    }

    private var copyLabel: some View {
        Label {
            Text("Copy link", comment: "Menu item that copies a session link.")
        } icon: {
            Image(systemName: "doc.on.doc")
        }
    }

    private var removeLabel: some View {
        Label {
            Text("Remove", comment: "Action that removes a link from a session.")
        } icon: {
            Image(systemName: "minus.circle")
        }
    }
}
