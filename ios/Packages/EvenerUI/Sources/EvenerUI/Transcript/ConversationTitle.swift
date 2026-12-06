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
            .navigationTitle(Text(verbatim: scope.title))
            .navigationSubtitle(Text(verbatim: stateLine))
            .toolbar {
                if let identity = scope.delegateIdentity {
                    ToolbarItem(placement: .principal) {
                        Button {
                            showingIdentity = true
                        } label: {
                            VStack(spacing: 0) {
                                Label {
                                    Text(verbatim: identity.alias ?? scope.title)
                                } icon: {
                                    Image(systemName: "chevron.down")
                                        .font(.caption2)
                                }
                                .font(.headline)
                                if !stateLine.isEmpty {
                                    Text(verbatim: stateLine)
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                }
                            }
                            .lineLimit(1)
                            .frame(minHeight: 44)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel(Text(verbatim: identity.alias ?? scope.title))
                        .accessibilityValue(Text(verbatim: stateLine))
                        .accessibilityHint("Shows the conversation name and parent")
                        .accessibilityIdentifier("conversation.agentIdentity")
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
}
