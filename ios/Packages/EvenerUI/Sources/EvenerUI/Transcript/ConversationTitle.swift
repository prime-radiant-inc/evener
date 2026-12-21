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

    func body(content: Content) -> some View {
        content
            .environment(\.conversationHeadingHidden, $hidden)
            .navigationTitle(Text(verbatim: scope.title))
            .toolbar(removing: .title)
            // The heading is one of the system's bars, so the transcript fades
            // out under it.
            .scrollEdgeEffectStyle(.soft, for: .top)
            .safeAreaBar(edge: .top, spacing: 0) {
                VStack(alignment: .leading, spacing: 0) {
                    if !hidden {
                        heading
                            .transition(.move(edge: .top).combined(with: .opacity))
                    }
                    if scope.attention != .approval {
                        LivenessLine(scope: scope)
                            .padding(.horizontal, Metrics.pageMargin)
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

    @ViewBuilder private var heading: some View {
        let identity = scope.delegateIdentity
        let name = identity?.alias ?? scope.title
        if !name.isEmpty || scope.boardRow != nil || scope.thread.model != nil {
            let titleText = name.isEmpty
                ? scope.boardRow?.titleText ?? Text("Untitled session")
                : Text(verbatim: name)
            VStack(alignment: .leading, spacing: 3) {
                if let identity {
                    Button {
                        showingIdentity = true
                    } label: {
                        HStack(alignment: .firstTextBaseline, spacing: 8) {
                            title(titleText)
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
                    title(titleText)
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

extension EnvironmentValues {
    /// Whether the transcript has scrolled the session's heading out of the
    /// way while the person reads earlier messages. Transcripts outside a
    /// conversation with a heading leave it false.
    @Entry var conversationHeadingHidden: Binding<Bool> = .constant(false)
    /// Horizontal travel shared by the visible blocks, zero at rest.
    @Entry var transcriptTimeReveal: CGFloat = 0
}
