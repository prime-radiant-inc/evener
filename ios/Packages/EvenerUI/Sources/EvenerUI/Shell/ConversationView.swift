import EvenerCore
import EvenerDesign
import SwiftUI

/// One session's conversation: the transcript, with the dock under it, and
/// the title, state line and toolbar the transcript's own directory supplies.
struct ConversationView: View {
    let scope: SessionScope
    @Environment(AppModel.self) private var app
    /// Whether this conversation sits beside the system's vertical rail, as
    /// the Duo cover and open poses do: the rail owns the triage button there.
    @State private var duoRail = false
    @State private var resolved = 0
    @State private var selecting: MessageSelection?
    @State private var quoteFocus = false
    @State private var focusAfterSelection = false
    @State private var quoteFailed = false

    var body: some View {
        let approvals = scope.approvals
        let presentation = scope.presentation
        let isReading = presentation.find != nil || presentation.showingLocatedHistory
        let canRevealDraft = !scope.awaitsQuestionOrApproval
        let showsComposer = !isReading && canRevealDraft
        // The floating triage queue, read once and shared with the dock: it
        // is away beside a rail, where the chrome's toolbar item carries it,
        // and while this conversation asks its question or waits on its
        // approval. Passing it in keeps the dock's reservation and the
        // button on one value, and lets the dock stay on screen over located
        // history, where the queue is the only thing it has to show.
        let needsYou = duoRail ? nil : NeedsYouEntries.offered(hub: app.hub, scope: scope)
        // Stop on its own, while the composer that holds it is away. An
        // approval hides it only where Stop would take room from the
        // transcript: at the card, while the hub can take its Deny, with the
        // dock sharing the transcript's room. Reading with Find or in
        // located history, the person is away from the card, and Stop stays.
        let offersStop = !showsComposer && scope.composer.actions.stop.isAvailable
        let approvalHidesStop = !isReading && scope.approvalTakesStopsPlace
        let showsStop = offersStop && !approvalHidesStop
        // The dock's content beyond the triage queue. Without any of it the
        // dock holds only the queue's button, and its bar floats over the
        // transcript instead of ending it at the fold for one control.
        let holdsDockContent = showsComposer || !scope.acpPermissions.pending.isEmpty
            || showsStop || WaitingMessages.hasEntries(in: scope)
        let showsDock = holdsDockContent || needsYou != nil
        let showsStopWhenDivided = offersStop && approvalHidesStop
        ConversationFrame(
            showsDock: showsDock, holdsOnlyTheQueue: !holdsDockContent, holdsStopWhenDivided: showsStopWhenDivided,
            alignsSendWithRail: duoRail && showsComposer
        ) {
            TranscriptView(scope: scope, decisionMade: { resolved += 1 })
        } dock: {
            ConversationDock(
                scope: scope, needsYou: needsYou, showsComposer: showsComposer,
                showsStop: showsStop, showsStopWhenDivided: showsStopWhenDivided,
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
        .onGeometryChange(for: Bool.self) { ConversationRail.sitsBeside($0.safeAreaInsets) } action: { rail in
            duoRail = rail
        }
        .conversationChrome(scope: scope, rail: duoRail)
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
        .environment(\.canRevealDraft, canRevealDraft)
        .alert("Couldn’t save the quote to your draft", isPresented: $quoteFailed) { Button("OK") {} }
    }

    private func revealDraft() {
        if scope.presentation.find != nil { scope.presentation.endFind() }
        scope.presentation.leaveLocatedHistory()
        quoteFocus = true
    }
}

/// Whether a conversation sits beside the system's vertical rail, which
/// takes 84 pt of the leading or trailing safe area on the Duo cover and
/// open poses. Nothing else on a supported device insets a side this much:
/// a slab phone's largest side inset is its landscape notch, under 70 pt.
enum ConversationRail {
    static func sitsBeside(_ insets: EdgeInsets) -> Bool {
        insets.leading > 70 || insets.trailing > 70
    }
}

extension EnvironmentValues {
    /// A draft action can leave Find or located history, but it can't dismiss a decision.
    @Entry var canRevealDraft = true
    /// A read-only transcript has no composer to receive a quote.
    @Entry var messageQuotes: MessageQuoteActions?
    @Entry var quoteFocus: Binding<Bool> = .constant(false)
}

/// The conversation's frame: the transcript fills the space, and the dock
/// sits in a bar at the bottom.
///
/// When the device is folded across the conversation, as a laptop is, the
/// transcript ends above the fold and the dock starts below it: reading on
/// the upright half, typing on the flat one. A dock that holds only the
/// triage queue keeps the bar arrangement instead, floating over the
/// transcript so the reading keeps the space below the fold. The dock stays
/// the same view in the same bar in every arrangement, so folding moves it
/// without ending an edit in progress, and the screens inside never think
/// about the fold.
struct ConversationFrame<Transcript: View, Dock: View>: View {
    private let showsDock: Bool
    /// The dock holds nothing but the triage queue, so its bar floats at the
    /// dock's own height instead of ending the transcript at the fold.
    private let holdsOnlyTheQueue: Bool
    /// The turn can be stopped while a pending approval stands in for Stop.
    /// An approval hides Stop only where Stop would take room from the
    /// transcript: below a fold the dock owns its half, so the dock is drawn
    /// there for Stop and the transcript still ends at the fold.
    private let holdsStopWhenDivided: Bool
    private let alignsSendWithRail: Bool
    private let transcript: Transcript
    private let dock: Dock
    /// How far above the dock the floating triage button reaches, which the
    /// transcript's way back stacks above.
    @State private var floatingTriageHeight: CGFloat = 0

    init(
        showsDock: Bool, holdsOnlyTheQueue: Bool, holdsStopWhenDivided: Bool, alignsSendWithRail: Bool,
        @ViewBuilder transcript: () -> Transcript, @ViewBuilder dock: () -> Dock
    ) {
        self.showsDock = showsDock
        self.holdsOnlyTheQueue = holdsOnlyTheQueue
        self.holdsStopWhenDivided = holdsStopWhenDivided
        self.alignsSendWithRail = alignsSendWithRail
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
                .environment(\.floatingTriageHeight, floatingTriageHeight)
                // The dock floats: the transcript fades out under it in
                // every arrangement, where the system would otherwise keep
                // the hard edge it draws while the bar is opaque.
                .scrollEdgeEffectStyle(.soft, for: .bottom)
                // Dragging the transcript down takes the keyboard with it.
                .scrollDismissesKeyboard(.interactively)
                // The draft and its actions sit inside the keyboard's safe area.
                .safeAreaInset(edge: .bottom, spacing: 0) {
                    if let region = arrangement.dockRegion(
                        showsDock: showsDock, holdsOnlyTheQueue: holdsOnlyTheQueue,
                        holdsContentWhenDivided: holdsStopWhenDivided)
                    {
                        // The rail button sits one margin below Send at rest,
                        // but two points above it when the keyboard lifts both.
                        let bottom = proxy.safeAreaInsets.bottom
                        let besideRail = alignsSendWithRail && region == .bar && bottom >= Metrics.pageMargin
                        let railAdjustment: CGFloat = bottom > Metrics.minimumTarget ? 2 : -Metrics.pageMargin
                        DockRegion(arrangement: region, height: proxy.size.height) { dock }
                            .padding(.bottom, besideRail ? railAdjustment : 0)
                    }
                }
                .onPreferenceChange(FloatingTriageHeightKey.self) { floatingTriageHeight = $0 }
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
