#if DEBUG
import SwiftUI

/// A mock Board: the Needs-you deck, Working rows with their pulse traces,
/// Recent, and Projects.
struct GalleryBoard: View {
    let open: (DesignGallery.Page) -> Void

    // The hub's name is the first thing in the Board's own content, not a
    // navigation bar's large title: the system shows no large title in a
    // split view's sidebar on an open Duo, and the Board should open with
    // its name in every pose. The bar carries the name only once the
    // masthead has scrolled away.
    @State private var mastheadHasScrolledAway = false

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 30) {
                VStack(alignment: .leading, spacing: 18) {
                    Text(verbatim: "Workbench")
                        .textStyle(.largeTitle)
                        .foregroundStyle(Theme.ink)
                        .padding(.horizontal, Metrics.pageMargin)
                        .accessibilityAddTraits(.isHeader)
                    NeedsYouSection()
                }
                WorkingSection(open: open)
                RecentSection(open: open)
                ProjectsSection()
            }
            .padding(.bottom, 32)
        }
        .onScrollGeometryChange(for: Bool.self) { geometry in
            geometry.contentOffset.y + geometry.contentInsets.top > 40
        } action: { _, hasScrolledAway in
            mastheadHasScrolledAway = hasScrolledAway
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .navigationTitle(Text(verbatim: "Workbench"))
        .toolbarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .title) {
                Text(verbatim: "Workbench")
                    .font(.system(.headline, design: .default, weight: .bold))
                    .foregroundStyle(Theme.ink)
                    .opacity(mastheadHasScrolledAway ? 1 : 0)
                    .animation(.easeOut(duration: 0.18), value: mastheadHasScrolledAway)
                    .accessibilityHidden(!mastheadHasScrolledAway)
            }
            ToolbarItem(placement: .topBarLeading) {
                Menu {
                    GalleryPageButton(title: "Parts", symbol: "swatchpalette", page: .parts, open: open)
                    GalleryPageButton(title: "A long reply", symbol: "text.alignleft", page: .reading, open: open)
                    GalleryPageButton(title: "A diff", symbol: "plus.forwardslash.minus", page: .diff, open: open)
                    GalleryPageButton(title: "Command output", symbol: "terminal", page: .output, open: open)
                    GalleryPageButton(title: "A reply streaming", symbol: "ellipsis.bubble", page: .streaming, open: open)
                    GalleryPageButton(title: "A long transcript", symbol: "scroll", page: .transcript, open: open)
                } label: {
                    Label {
                        Text(verbatim: "Gallery pages")
                    } icon: {
                        Image(systemName: "swatchpalette")
                    }
                }
            }
            ToolbarItemGroup(placement: .topBarTrailing) {
                Button {} label: {
                    Label {
                        Text(verbatim: "Search")
                    } icon: {
                        Image(systemName: "magnifyingglass")
                    }
                }
                Button {} label: {
                    Label {
                        Text(verbatim: "New session")
                    } icon: {
                        Image(systemName: "square.and.pencil")
                    }
                }
            }
        }
    }
}

private struct GalleryPageButton: View {
    let title: String
    let symbol: String
    let page: DesignGallery.Page
    let open: (DesignGallery.Page) -> Void

    var body: some View {
        Button {
            open(page)
        } label: {
            Label {
                Text(verbatim: title)
            } icon: {
                Image(systemName: symbol)
            }
        }
    }
}

private struct NeedsYouSection: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            SectionHeader("Needs you", count: 2)
            VStack(spacing: 12) {
                QuestionCardSample()
                ApprovalCardSample()
            }
            .padding(.horizontal, Metrics.pageMargin)
        }
    }
}

private struct WorkingSection: View {
    let open: (DesignGallery.Page) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            SectionHeader("Working", count: 3)
            Button {
                open(.conversation)
            } label: {
                WorkingRowSample(
                    title: "Port the transcript reducer",
                    activity: "Running the fixture suite",
                    detail: "evener · 2 agents · 3m",
                    levels: SampleLevels.busy
                )
            }
            RowSeparator()
            Button {
                open(.conversation)
            } label: {
                WorkingRowSample(
                    title: "Draft the 0.4 release notes",
                    activity: "Reading the merged pull requests",
                    detail: "evener · 41s",
                    levels: SampleLevels.steady
                )
            }
            RowSeparator()
            Button {
                open(.conversation)
            } label: {
                WorkingRowSample(
                    title: "Why is cold launch slow?",
                    activity: "Quiet for 4m",
                    detail: "site · 12m",
                    levels: SampleLevels.goneQuiet
                )
            }
        }
        .buttonStyle(.plain)
    }
}

private struct RecentSection: View {
    let open: (DesignGallery.Page) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            SectionHeader("Recent")
            Button {
                open(.conversation)
            } label: {
                RecentRowSample(title: "Rename the thread store fences", age: "12m", isUnread: true)
            }
            RowSeparator()
            Button {
                open(.conversation)
            } label: {
                RecentRowSample(title: "Sketch the laptop pose for Duo", age: "1h", isUnread: false)
            }
            RowSeparator()
            Button {
                open(.conversation)
            } label: {
                RecentRowSample(title: "Audit the Keychain access groups", age: "3h", isUnread: true)
            }
            RowSeparator()
            Button {
                open(.conversation)
            } label: {
                RecentRowSample(title: "Explain the invitation envelope", age: "Yesterday", isUnread: false)
            }
        }
        .buttonStyle(.plain)
    }
}

private struct ProjectsSection: View {
    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            SectionHeader("Projects")
            ProjectRowSample(name: "evener", count: 14)
            RowSeparator()
            ProjectRowSample(name: "site", count: 3)
            RowSeparator()
            ProjectRowSample(name: "dotfiles", count: 1)
        }
    }
}
#endif
