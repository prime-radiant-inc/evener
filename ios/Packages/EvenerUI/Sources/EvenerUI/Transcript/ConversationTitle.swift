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

    func body(content: Content) -> some View {
        content
            .navigationTitle(name)
            .navigationBarTitleDisplayMode(.inline)
            .toolbarMinimizationBehavior(.never, for: .navigationBar)
            .toolbar {
                ToolbarItem(placement: .principal) {
                    if isNamed { heading }
                }
            }
            .scrollEdgeEffectStyle(.soft, for: .top)
            .safeAreaBar(edge: .top, spacing: 0) {
                if scope.attention != .approval {
                    LivenessLine(scope: scope)
                        .padding(.horizontal, Metrics.pageMargin)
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

    private var name: Text {
        if !ownName.isEmpty { return Text(verbatim: ownName) }
        guard isNamed else { return Text(verbatim: "") }
        return scope.boardRow?.titleText ?? Text("Untitled session")
    }

    private var project: String? {
        if let name = scope.boardRow?.project, !name.isEmpty { return name }
        if let path = scope.thread.model?.projectPath, !path.isEmpty { return FolderPaths.projectName(path) }
        return nil
    }

    private var heading: some View {
        VStack(spacing: 0) {
            if let identity = scope.delegateIdentity {
                Button {
                    showingIdentity = true
                } label: {
                    VStack(spacing: 0) {
                        HStack(spacing: Space.xs) {
                            name
                            Image(systemName: "chevron.down").font(.caption2)
                        }
                        subtitle(Text("Parent: \(identity.parentName ?? identity.parentRef)"))
                    }
                    .frame(minHeight: Metrics.minimumTarget)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel(name)
                .accessibilityValue(Text(verbatim: identity.parentName ?? identity.parentRef))
                .accessibilityHint("Shows the conversation name and parent")
                .accessibilityIdentifier("conversation.agentIdentity")
            } else {
                name
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("conversation.title")
                subtitle(project.map { Text(verbatim: $0) })
                    .accessibilityIdentifier("conversation.project")
            }
        }
        .font(.headline)
        .foregroundStyle(Theme.ink)
        .lineLimit(1)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("conversation.heading")
    }

    private func subtitle(_ context: Text?) -> some View {
        HStack(spacing: Space.xs) {
            context
            if !stateLine.isEmpty {
                if context != nil { Text(verbatim: "·").accessibilityHidden(true) }
                Text(verbatim: stateLine).layoutPriority(1)
            }
        }
        .font(.caption)
        .foregroundStyle(Theme.inkSecondary)
    }
}

extension EnvironmentValues {
    /// Horizontal travel shared by the visible blocks, zero at rest.
    @Entry var transcriptTimeReveal: CGFloat = 0
}
