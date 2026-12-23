import EvenerCore
import EvenerDesign
import SwiftUI

extension View {
    func conversationTitle(scope: SessionScope, stateLine: String = "") -> some View {
        modifier(ConversationTitle(scope: scope, stateLine: stateLine))
    }
}

/// Every transcript of the same child uses the identity of the visible session.
private struct ConversationTitle: ViewModifier {
    let scope: SessionScope
    let stateLine: String
    @State private var showingIdentity = false
    /// Whether the transcript has scrolled the heading out of its way. The
    /// transcript sets it from the person's reading direction.
    @State private var hidden = false
    /// Whether the transcript has content scrolled up under the heading. The
    /// transcript sets it from its scroll geometry.
    @State private var contentUnderHeading = false
    @Environment(\.typingInShortWindow) private var typingInShortWindow
    /// How far below the heading the transcript reaches full strength.
    private static let fadeHeight: CGFloat = 30

    func body(content: Content) -> some View {
        // Typing in a short window takes the heading away whatever the
        // person's scrolling says, and leaves that as it was.
        let headingShown = !typingInShortWindow
            && showsHeading(readingBack: hidden, finding: scope.presentation.find != nil)
        // At rest at its top the first row stands clear of the fade, and the
        // transcript's own bar for located history must not be veiled by it.
        let showsFade = headingShown && contentUnderHeading
            && !scope.presentation.showingLocatedHistory && !scope.presentation.isSeekingBoardHit
        content
            .environment(\.conversationHeadingHidden, $hidden)
            .environment(\.transcriptUnderHeading, $contentUnderHeading)
            // The bar's inline title stands in for the heading, and only then.
            .navigationTitle(name)
            .toolbar(removing: headingShown ? .title : nil)
            // Under the bar's inline title the transcript fades as it does under
            // any system bar. The large heading is too tall for that effect to
            // keep its words clear, so it stands on paper and the transcript
            // fades in below it.
            .scrollEdgeEffectStyle(.soft, for: .top)
            .safeAreaBar(edge: .top, spacing: 0) {
                VStack(alignment: .leading, spacing: 0) {
                    if headingShown {
                        heading
                            .transition(.move(edge: .top).combined(with: .opacity))
                    }
                    if scope.attention != .approval {
                        LivenessLine(scope: scope)
                            .padding(.horizontal, Metrics.pageMargin)
                    }
                }
                .background(headingShown ? Theme.paper : Color.clear, ignoresSafeAreaEdges: .all)
                .overlay(alignment: .bottom) {
                    if showsFade {
                        LinearGradient(
                            colors: [Theme.paper, Theme.paper.opacity(0)], startPoint: .top, endPoint: .bottom
                        )
                        .frame(height: Self.fadeHeight)
                        .offset(y: Self.fadeHeight)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                    }
                }
            }
            .sheet(isPresented: $showingIdentity) {
                NavigationStack {
                    PaperForm {
                        Section("Conversation") {
                            Text(verbatim: scope.title)
                                .accessibilityIdentifier("conversation.identity.name")
                        }
                        if let identity = scope.delegateIdentity {
                            Section("Parent conversation") {
                                Text(verbatim: identity.parentName ?? identity.parentRef)
                                    .accessibilityIdentifier("conversation.identity.parent")
                            }
                        }
                    }
                    .navigationTitle("Agent identity")
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar {
                        ToolbarItem(placement: .topBarTrailing) {
                            Button("Close", systemImage: "xmark") { showingIdentity = false }
                                .accessibilityIdentifier("conversation.identity.close")
                        }
                    }
                }
                .presentationDetents([.medium, .large])
            }
    }

    /// Whether anything is known yet that the conversation could be called by.
    private var isNamed: Bool {
        !ownName.isEmpty || scope.boardRow != nil || scope.thread.model != nil
    }

    /// An agent goes by its alias, a session by its title.
    private var ownName: String { scope.delegateIdentity?.alias ?? scope.title }

    /// What both the heading and the inline title call the conversation.
    private var name: Text {
        if !ownName.isEmpty { return Text(verbatim: ownName) }
        guard isNamed else { return Text(verbatim: "") }
        return scope.boardRow?.titleText ?? Text("Untitled session")
    }

    @ViewBuilder private var heading: some View {
        let identity = scope.delegateIdentity
        if isNamed {
            VStack(alignment: .leading, spacing: 3) {
                if let identity {
                    Button {
                        showingIdentity = true
                    } label: {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            title(name)
                            Image(systemName: "chevron.down")
                                .font(.caption2)
                                .accessibilityHidden(true)
                        }
                        .frame(minHeight: Metrics.minimumTarget)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityHint("Shows the conversation name and parent")
                    .accessibilityIdentifier("conversation.agentIdentity")

                    Text("Parent: \(identity.parentName ?? identity.parentRef)")
                        .textStyle(.caption)
                        .foregroundStyle(Theme.inkSecondary)
                        .lineLimit(1)
                        .accessibilityIdentifier("conversation.parent")
                } else {
                    title(name)
                        .accessibilityIdentifier("conversation.title")
                }
                metadata(project: identity == nil ? project : nil)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, Metrics.pageMargin)
            .padding(.vertical, 6)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("conversation.heading")
        }
    }

    private var project: String? {
        if let name = scope.boardRow?.project, !name.isEmpty { return name }
        if let path = scope.thread.model?.projectPath, !path.isEmpty { return FolderPaths.projectName(path) }
        return nil
    }

    @ViewBuilder private func metadata(project: String?) -> some View {
        let projectLabel = project.map { name in
            Text(verbatim: name)
                .accessibilityLabel(Text("Project: \(name)"))
                .accessibilityIdentifier("conversation.project")
        }
        let stateLabel = stateLine.isEmpty ? nil : Text(verbatim: stateLine)
        if projectLabel != nil || stateLabel != nil {
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 6) {
                    projectLabel
                    if projectLabel != nil, stateLabel != nil {
                        Text(verbatim: "·").accessibilityHidden(true)
                    }
                    stateLabel
                }
                VStack(alignment: .leading, spacing: 3) {
                    projectLabel
                    stateLabel
                }
            }
            .textStyle(.caption)
            .foregroundStyle(Theme.inkSecondary)
            .lineLimit(1)
        }
    }

    private func title(_ name: Text) -> some View {
        name
            .textStyle(.heading1)
            .foregroundStyle(Theme.ink)
            .lineLimit(2)
            .accessibilityAddTraits(.isHeader)
    }
}

/// The large heading shows at the live end with Find closed. The bar's inline
/// title shows exactly when it does not.
func showsHeading(readingBack: Bool, finding: Bool) -> Bool {
    !readingBack && !finding
}

extension EnvironmentValues {
    /// Whether the transcript has scrolled the session's heading out of the
    /// way while the person reads earlier messages. Transcripts outside a
    /// conversation with a heading leave it false.
    @Entry var conversationHeadingHidden: Binding<Bool> = .constant(false)
    /// Whether content has scrolled up under the session's heading.
    @Entry var transcriptUnderHeading: Binding<Bool> = .constant(false)
    /// Horizontal travel shared by the visible blocks, zero at rest.
    @Entry var transcriptTimeReveal: CGFloat = 0
}
