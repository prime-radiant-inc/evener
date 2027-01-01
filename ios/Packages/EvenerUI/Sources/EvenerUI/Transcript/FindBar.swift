import EvenerCore
import EvenerDesign
import SwiftUI

/// The toolbar button that opens Find.
struct FindButton: View {
    let presentation: TranscriptPresentation

    var body: some View {
        Button {
            presentation.beginFind()
        } label: {
            Label {
                Text("Find", comment: "Toolbar button that opens Find in a conversation's transcript.")
            } icon: {
                Image(systemName: "magnifyingglass")
            }
        }
        .accessibilityIdentifier("conversation.find")
    }
}

/// Find's bar: the words, how many blocks of the transcript hold them and
/// which one the person is on, and the way to the one before and after.
///
/// The previous match can be in an older history page.
struct FindBar: View {
    let presentation: TranscriptPresentation
    /// The block at the top of the transcript, where the search starts from.
    /// With none it starts from where the person is reading.
    let near: () -> String?

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @FocusState private var isFocused: Bool
    @State private var showsResults = false
    /// The words in the field, which the field owns. Setting the
    /// presentation's query can update this bar synchronously, before the
    /// presentation holds the new words; the field reading them from the
    /// presentation would then put the words before the last key back into
    /// it. While a bar exists only that bar changes the query: when the
    /// presentation opens Find with its own words, the bar's identity
    /// follows `findsOpenedWithOwnWords`, so a new bar starts from them.
    @State private var typed: String

    init(presentation: TranscriptPresentation, near: @escaping () -> String?) {
        self.presentation = presentation
        self.near = near
        _typed = State(initialValue: presentation.find?.query ?? "")
    }

    /// The field's words, sent to the presentation as each one changes.
    private var words: Binding<String> {
        Binding(
            get: { typed },
            set: { words in
                typed = words
                if words != presentation.find?.query { presentation.setFindQuery(words, near: near()) }
            })
    }

    var body: some View {
        let find = presentation.find
        let hasMatches = find?.results.isEmpty == false
        GlassEffectContainer(spacing: 8) {
            // At the largest sizes the field needs the whole width to show
            // what was typed, so the controls move under it.
            let layout = dynamicTypeSize.isAccessibilitySize
                ? AnyLayout(VStackLayout(alignment: .trailing, spacing: 8))
                : AnyLayout(HStackLayout(alignment: .center, spacing: 8))
            layout {
                field(find)
                HStack(spacing: 8) {
                    GlassIconButton("Previous match", systemImage: "chevron.up") { presentation.findPrevious() }
                        .disabled((!hasMatches && (find?.query.isEmpty != false || !presentation.canSearchEarlier)) || presentation.searchingEarlier)
                        .accessibilityIdentifier("find.previous")
                    GlassIconButton("Next match", systemImage: "chevron.down") { presentation.findNext() }
                        .disabled((!hasMatches && !presentation.canSearchEarlier) || find?.query.isEmpty != false || presentation.searchingEarlier)
                        .accessibilityIdentifier("find.next")
                    GlassIconButton("Close Find", systemImage: "xmark") { presentation.endFind() }
                        .accessibilityIdentifier("find.done")
                }
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .onAppear { isFocused = true }
        .sheet(isPresented: $showsResults) {
            NavigationStack {
                List {
                    if presentation.canSearchEarlier || presentation.earlierSearchIncomplete {
                        if presentation.searchingEarlier {
                            HStack { ProgressView(); Text("Searching conversation…") }
                        } else if presentation.canSearchEarlier {
                            Button {
                                presentation.searchEntireConversation()
                            } label: { Label("Search entire conversation", systemImage: "magnifyingglass") }
                            .accessibilityIdentifier("find.searchEntire")
                        } else if presentation.earlierSearchIncomplete {
                            Label("Showing downloaded history", systemImage: "arrow.down.circle")
                        }
                    }
                    ForEach(presentation.find?.results ?? []) { result in
                        Button {
                            presentation.selectMatch(result.id)
                            showsResults = false
                        } label: {
                            FindPassage(result: result)
                                .lineLimit(3)
                        }
                        .accessibilityIdentifier("find.result.\(result.id.block).\(result.id.occurrence)")
                    }
                }
                .overlay {
                    if presentation.find?.results.isEmpty == true && !presentation.findPending
                        && !presentation.canSearchEarlier && !presentation.earlierSearchIncomplete {
                        ContentUnavailableView.search(text: presentation.find?.query ?? "")
                    }
                }
                .navigationTitle("Search results")
                .searchable(text: words, placement: .navigationBarDrawer(displayMode: .always), prompt: "Find in conversation")
                .task(id: presentation.canSearchEarlier ? presentation.find?.query : nil) {
                    guard presentation.canSearchEarlier else { return }
                    // The sheet searches the entire session. Let the reader
                    // finish typing before starting the next body sweep.
                    do { try await Task.sleep(for: .milliseconds(240)) }
                    catch { return }
                    presentation.searchEntireConversation()
                }
                .onDisappear { presentation.stopSearchingEarlier() }
                .toolbar {
                    ToolbarItem(placement: .cancellationAction) {
                        Button { showsResults = false } label: { Label("Close", systemImage: "xmark") }
                    }
                }
            }
        }
    }

    private func field(_ find: TranscriptFind?) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Image(systemName: "magnifyingglass")
                .foregroundStyle(Theme.inkTertiary)
                .accessibilityHidden(true)
            TextField(text: words) {
                Text("Find in conversation", comment: "Placeholder of the field that searches a conversation's transcript.")
            }
            .focused($isFocused)
            .submitLabel(.search)
            .autocorrectionDisabled()
            .textInputAutocapitalization(.never)
            .onSubmit { presentation.findNext() }
            .accessibilityIdentifier("find.field")
            if let find, !find.query.trimmingCharacters(in: .whitespaces).isEmpty {
                Button {
                    isFocused = false
                    showsResults = true
                } label: {
                    HStack(spacing: 3) {
                        count(find)
                        Image(systemName: "list.bullet").accessibilityHidden(true)
                    }
                    .textStyle(.caption)
                    .foregroundStyle(Theme.accentInk)
                    .lineLimit(1)
                    .frame(minHeight: Metrics.minimumTarget)
                }
                .layoutPriority(1)
                .accessibilityLabel(count(find))
                .accessibilityHint("Show matching passages")
                .accessibilityIdentifier("find.count")
            }
        }
        .textStyle(.message)
        .foregroundStyle(Theme.ink)
        .padding(.horizontal, 14)
        .frame(maxWidth: .infinity, minHeight: Metrics.minimumTarget)
        .glassEffect(.regular, in: Capsule())
    }

    private func count(_ find: TranscriptFind) -> Text {
        if presentation.searchingEarlier { return Text("Searching earlier…") }
        if presentation.findPending {
            return Text("Searching…", comment: "In Find's bar: the words are being searched for.")
        }
        guard let current = find.current else {
            if presentation.earlierSearchIncomplete { return Text("Search incomplete") }
            if presentation.canSearchEarlier { return Text("Search earlier ↑") }
            return Text("No matches", comment: "In Find's bar: nothing in the transcript holds the words.")
        }
        if presentation.earlierSearchIncomplete {
            return Text("\(current + 1) of \(find.results.count) downloaded")
        }
        return Text(
            "\(current + 1) of \(find.results.count)",
            comment: "In Find's bar: which match the person is on, and how many there are.")
    }
}

/// The same exact source passage in the results list and at its destination.
/// In the conversation it draws the current match, on the accent fill in a
/// wash block; in the results list a match is on the selection ground. Other
/// occurrences of `words` in the surrounding text take the selection ground.
struct FindPassage: View {
    let result: TranscriptMatch
    var includesContext = true
    var isCurrent = false
    var words = ""

    var body: some View {
        if let field = result.agentReceiptField {
            VStack(alignment: .leading, spacing: 2) {
                Text("Agent · \(ToolValueContent.label(field))")
                    .textStyle(.caption).foregroundStyle(Theme.inkSecondary)
                passage(identifier: "")
            }
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier(identifier)
        } else {
            passage(identifier: identifier)
        }
    }

    /// The conversation's current passage is what a test finds; a result is found by its row.
    private var identifier: String { isCurrent ? "find.passage" : "" }

    /// The wash reaches past the words by padding that the negative padding
    /// takes back, and it stands outside the passage's accessibility element,
    /// so the element's frame is the words' frame.
    private func passage(identifier: String) -> some View {
        Text(passageText).foregroundStyle(Theme.ink)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier(identifier)
            .padding(.horizontal, isCurrent ? 8 : 0)
            .padding(.vertical, isCurrent ? 4 : 0)
            .background {
                if isCurrent {
                    RoundedRectangle(cornerRadius: Radius.block, style: .continuous)
                        .fill(Theme.wash)
                        .accessibilityHidden(true)
                }
            }
            .padding(.horizontal, isCurrent ? -8 : 0)
            .padding(.vertical, isCurrent ? -4 : 0)
    }

    var passageText: AttributedString {
        func context(_ text: String) -> AttributedString {
            let plain = AttributedString(text)
            return words.isEmpty ? plain : plain.marking(words)
        }
        var found = AttributedString(result.matched)
        found.swiftUI.backgroundColor = isCurrent ? Theme.accent : Theme.selection
        if isCurrent { found.swiftUI.foregroundColor = Theme.onAccent }
        var text = includesContext ? context(result.before) : AttributedString()
        text.append(found)
        if includesContext { text.append(context(result.after)) }
        return text
    }
}
