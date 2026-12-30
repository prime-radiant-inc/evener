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
    /// What the dock last reported of its floating Needs you button.
    @State private var triageReach: CGFloat = 0
    @State private var selecting: MessageSelection?
    @State private var quoteFocus = false
    @State private var focusAfterSelection = false
    @State private var quoteFailed = false
    /// The message box or a field of the question card has the focus.
    @State private var fieldTyping = false
    @State private var keyboardUp = false
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    @Environment(\.horizontalSizeClass) private var horizontalSizeClass
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        let approvals = scope.approvals
        let presentation = scope.presentation
        let isReading = presentation.find != nil || presentation.showingLocatedHistory
        let canRevealDraft = !scope.awaitsQuestionOrApproval
        let showsComposer = scope.showsComposer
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
        // With a short window's room mostly under the on-screen keyboard,
        // the toolbar, the heading and the rest of a question's card give
        // theirs to what is being written. Find keeps its own layout, and so do
        // the accessibility text sizes, where the short card has not been fitted.
        let shortWindow = verticalSizeClass == .compact || (duoRail && horizontalSizeClass == .compact)
        let typingInShortWindow = shortWindow && keyboardUp && fieldTyping
            && presentation.find == nil && !typeSize.isAccessibilitySize
        ConversationFrame(
            showsDock: showsDock, holdsOnlyTheQueue: !holdsDockContent, holdsStopWhenDivided: showsStopWhenDivided,
            alignsSendWithRail: duoRail && showsComposer
        ) {
            TranscriptView(scope: scope, decisionMade: { resolved += 1 })
                // The dock can leave with its button and report nothing more.
                .environment(\.triageReachOverTranscript, needsYou == nil ? 0 : triageReach)
        } dock: {
            ConversationDock(
                scope: scope, needsYou: needsYou, showsComposer: showsComposer,
                showsStop: showsStop, showsStopWhenDivided: showsStopWhenDivided,
                revealDraft: quotes.revealDraft, resolved: $resolved, reachOverTranscript: $triageReach)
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
        .environment(\.messageQuotes, quotes)
        .environment(\.quoteFocus, $quoteFocus)
        .onGeometryChange(for: Bool.self) { ConversationRail.sitsBeside($0.safeAreaInsets) } action: { rail in
            duoRail = rail
        }
        .onPreferenceChange(FieldTyping.self) { fieldTyping = $0 }
        .onGeometryChange(for: Bool.self) { ScreenKeyboard.isUp($0.safeAreaInsets) } action: { up in
            keyboardUp = up
        }
        .conversationChrome(scope: scope, rail: duoRail)
        .environment(\.typingInShortWindow, typingInShortWindow)
        .sheet(item: $selecting, onDismiss: {
            if focusAfterSelection {
                focusAfterSelection = false
                quotes.revealDraft()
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

    private var quotes: MessageQuoteActions {
        MessageQuoteActions(scope: scope, quoteFocus: $quoteFocus, selecting: $selecting, quoteFailed: $quoteFailed)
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

/// Whether the on-screen keyboard is up, as the conversation's own bottom
/// inset shows it: only the keyboard reaches higher than a tap target, and
/// a hardware keyboard raises nothing that high.
enum ScreenKeyboard {
    static func isUp(_ insets: EdgeInsets) -> Bool {
        insets.bottom > Metrics.minimumTarget
    }
}

/// Set by the message box and the question card while one of their fields
/// has the focus.
struct FieldTyping: PreferenceKey {
    static let defaultValue = false

    static func reduce(value: inout Bool, nextValue: () -> Bool) {
        value = value || nextValue()
    }
}

extension EnvironmentValues {
    /// A message or an answer is being typed on the on-screen keyboard on a
    /// landscape phone or on the narrow Duo cover.
    @Entry var typingInShortWindow = false
    /// A draft action can leave Find or located history, but it can't dismiss a decision.
    @Entry var canRevealDraft = true
    /// What a message's menu can do with its words, from the view that holds the transcript.
    @Entry var messageQuotes: MessageQuoteActions?
    @Entry var quoteFocus: Binding<Bool> = .constant(false)
    /// How far up from its bottom edge the floating Needs you button covers
    /// the transcript; zero while no button floats there.
    @Entry var triageReachOverTranscript: CGFloat = 0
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
                        let railAdjustment: CGFloat = ScreenKeyboard.isUp(proxy.safeAreaInsets) ? 2 : -Metrics.pageMargin
                        DockRegion(arrangement: region, height: proxy.size.height) { dock }
                            .padding(.bottom, besideRail ? railAdjustment : 0)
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
