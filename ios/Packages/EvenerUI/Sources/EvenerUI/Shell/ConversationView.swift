import EvenerCore
import EvenerDesign
import SwiftUI

/// One session's conversation: the transcript, with the dock under it, and
/// the title, state line and toolbar the transcript's own directory supplies.
struct ConversationView: View {
    let scope: SessionScope
    @Environment(AppModel.self) private var app
    @State private var resolved = 0
    @State private var selecting: MessageSelection?
    @State private var quoteFocus = false
    @State private var focusAfterSelection = false
    @State private var quoteFailed = false

    var body: some View {
        let approvals = scope.approvals
        let presentation = scope.presentation
        let isReading = presentation.find != nil || presentation.showingLocatedHistory
        let hasApproval = !approvals.pending.isEmpty
        let showsComposer = !isReading && !hasApproval
        let showsQuestion = !hasApproval && !scope.questions.batches.isEmpty
        let showsDock = showsComposer || showsQuestion || !scope.acpPermissions.pending.isEmpty
            || scope.composer.actions.stop.isAvailable || WaitingMessages.hasEntries(in: scope)
        ConversationFrame(showsDock: showsDock) {
            TranscriptView(scope: scope, approvalDecided: { resolved += 1 })
        } dock: {
            ConversationDock(
                scope: scope, showsComposer: showsComposer, showsQuestion: showsQuestion,
                revealDraft: revealDraft, resolved: $resolved)
        }
        .haptic(.cardResolved, trigger: resolved, isEnabled: app.settings.alertHaptics)
        .task(id: approvals.unconfirmed) {
            var failures = 0
            while approvals.unconfirmed, !Task.isCancelled {
                await approvals.refresh()
                guard approvals.unconfirmed else { return }
                failures += 1
                try? await Task.sleep(for: RetryBackoff.delay(afterFailures: failures))
            }
        }
        .sessionMarkdownLinks(scope: scope)
        .environment(\.messageQuotes, MessageQuoteActions(quote: { text in
            do {
                try scope.composer.appendQuote(text)
                revealDraft()
            } catch { quoteFailed = true }
        }, select: { selecting = MessageSelection(source: $0, scope: scope) }))
        .environment(\.quoteFocus, $quoteFocus)
        .conversationChrome(scope: scope)
        .sheet(item: $selecting, onDismiss: {
            if focusAfterSelection {
                focusAfterSelection = false
                revealDraft()
            }
        }) { message in
            QuoteSelectionSheet(source: message.source) { text in
                try message.scope.composer.appendQuote(text)
                focusAfterSelection = true
            }
        }
        .alert("Couldn’t save the quote to your draft", isPresented: $quoteFailed) { Button("OK") {} }
    }

    private func revealDraft() {
        if scope.presentation.find != nil { scope.presentation.endFind() }
        scope.presentation.leaveLocatedHistory()
        quoteFocus = true
    }
}

extension EnvironmentValues {
    /// A read-only transcript has no composer to receive a quote.
    @Entry var messageQuotes: MessageQuoteActions?
    @Entry var quoteFocus: Binding<Bool> = .constant(false)
}

/// The conversation's frame: the transcript fills the space, and the dock
/// sits in a bar at the bottom.
///
/// When the device is folded across the conversation, as a laptop is, the
/// transcript ends above the fold and the dock starts below it: reading on
/// the upright half, typing on the flat one. The dock stays the same view in
/// the same bar in both arrangements, so folding moves it without ending an
/// edit in progress, and the screens inside never think about the fold.
struct ConversationFrame<Transcript: View, Dock: View>: View {
    private let showsDock: Bool
    private let transcript: Transcript
    private let dock: Dock

    init(showsDock: Bool, @ViewBuilder transcript: () -> Transcript, @ViewBuilder dock: () -> Dock) {
        self.showsDock = showsDock
        self.transcript = transcript()
        self.dock = dock()
    }

    var body: some View {
        GeometryReader { proxy in
            // The system reports the fold as a division in this view's own
            // space, and only while the device is folded there.
            let arrangement = ConversationArrangement(
                size: proxy.size, folds: proxy.reservedRegions(kind: .division).map(\.frame))
            transcript
                // The dock floats: the transcript fades out under it in
                // every arrangement, where the system would otherwise keep
                // the hard edge it draws while the bar is opaque.
                .scrollEdgeEffectStyle(.soft, for: .bottom)
                // Dragging the transcript down takes the keyboard with it.
                .scrollDismissesKeyboard(.interactively)
                // The draft and its actions sit inside the keyboard's safe area.
                .safeAreaInset(edge: .bottom, spacing: 0) {
                    if showsDock {
                        DockRegion(arrangement: arrangement, height: proxy.size.height) { dock }
                    }
                }
        }
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
    }
}

/// The bar the dock sits in. Folded, the bar reaches up to the fold, opaque,
/// so the transcript ends there, and the dock starts below the fold itself.
private struct DockRegion<Dock: View>: View {
    let arrangement: ConversationArrangement
    /// The height of the conversation the bar belongs to.
    let height: CGFloat
    @ViewBuilder let dock: Dock

    var body: some View {
        VStack(spacing: 0) {
            // Nothing lies across the fold.
            Color.clear
                .frame(height: gap)
                .accessibilityHidden(true)
            dock
                // The height the dock may use: the conversation's, or what
                // lies below the fold.
                .environment(
                    \.dockRoom,
                    DockRoom(height: max(0, (foldedHeight ?? height) - gap), sharedWithTranscript: !folded))
            if folded { Spacer(minLength: 0) }
        }
        .frame(height: foldedHeight, alignment: .top)
        .frame(maxWidth: .infinity)
        .background(folded ? Theme.paper : Color.clear, ignoresSafeAreaEdges: .bottom)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(folded ? "conversation.dock.belowFold" : "conversation.dock.bar")
    }

    private var folded: Bool { arrangement != .bar }

    private var gap: CGFloat {
        if case .belowFold(_, let gap) = arrangement { gap } else { 0 }
    }

    /// From the fold's upper edge to the conversation's bottom; nil lets the
    /// bar take the dock's own height.
    private var foldedHeight: CGFloat? {
        if case .belowFold(let transcriptHeight, _) = arrangement { max(0, height - transcriptHeight) } else { nil }
    }
}
