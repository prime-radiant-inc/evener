import EvenerCore
import EvenerDesign
import SwiftUI

/// What sits under a conversation's transcript, from top to bottom, each
/// part present only when it has something to say: the liveness line, the
/// latest failure in Chat, messages waiting to reach the agent, the approval,
/// the question, the way on to the next session, and the composer.
///
/// The shell puts it in the conversation's bottom bar and, on a folded Duo,
/// below the fold. It is given the conversation's width and the height
/// between the transcript's top and the keyboard, and takes what it needs of
/// that, up to a share: past it, what is above the composer scrolls before
/// the dock covers the transcript.
///
/// Every part is its own view reading its own store, so a frame of a
/// streaming reply re-evaluates the liveness line and nothing else here.
struct ConversationDock: View {
    let scope: SessionScope

    @Environment(AppModel.self) private var app
    @Environment(\.dockRoom) private var room
    /// How many times the person resolved something in this conversation
    /// since it came on screen: an answer sent, or a decision confirmed.
    @State private var resolved = 0
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    /// The height of the composer, with Allow and Deny or a question's Send
    /// when there are any: what the parts that scroll leave them.
    @State private var essentialsHeight: CGFloat = 0
    @ScaledMetric(relativeTo: .body) private var leastScrollHeight: CGFloat = dockScrollLeastHeight

    var body: some View {
        let hasApproval = !scope.approvals.pending.isEmpty
        let hasAcpPermission = !scope.acpPermissions.pending.isEmpty
        let hasQuestion = !scope.questions.batches.isEmpty
        let deciding = hasApproval || hasAcpPermission || hasQuestion
        GlassEffectContainer(spacing: Self.gap) {
            VStack(alignment: .leading, spacing: Self.gap) {
                // Everything above the composer scrolls as one once it is
                // taller than the room left: with the keyboard up on a
                // small window, or at the largest text sizes, no part is
                // squeezed and none is cut through its text. One scroll
                // view, always there, so a change of room never rebuilds a
                // part and a field in a card keeps the keyboard.
                HuggingScroll(mostHeight: aboveDecisionsRoom) {
                    VStack(alignment: .leading, spacing: Self.gap) {
                        if !deciding && scope.presentation.isFollowing && scope.presentation.find == nil {
                            LivenessLine(scope: scope)
                        }
                        ChatFailureStatus(scope: scope)
                        WaitingMessages(scope: scope)
                        ApprovalDock(scope: scope)
                        AcpPermissionDock(scope: scope)
                        QuestionDock(scope: scope)
                        if resolved > 0 {
                            NextSession(scope: scope)
                        }
                    }
                }
                // What decides an approval or sends a question's answers
                // never scrolls and never steps aside: it is in sight
                // whatever the room, keyboard or not. In a short window,
                // as with the keyboard up in landscape, there is no height
                // for it above the composer, so it sits beside it. One
                // layout either way, so the field keeps the keyboard.
                let essentials =
                    verticalSizeClass == .compact
                    ? AnyLayout(HStackLayout(alignment: .bottom, spacing: Self.gap))
                    : AnyLayout(VStackLayout(alignment: .leading, spacing: Self.gap))
                essentials {
                    if deciding {
                        VStack(alignment: .trailing, spacing: Self.gap) {
                            ApprovalDockActions(scope: scope, decided: { resolved += 1 })
                            AcpPermissionDockActions(scope: scope, decided: { resolved += 1 })
                            QuestionDockActions(scope: scope, answered: { resolved += 1 })
                        }
                        .fixedSize(horizontal: verticalSizeClass == .compact, vertical: true)
                        .accessibilityElement(children: .contain)
                        .accessibilityIdentifier("dock.decisions")
                    }
                    // The composer keeps its whole height whatever is above
                    // it.
                    HarnessReconnectBar(scope: scope)
                    HarnessFailureBar(scope: scope)
                    ComposerBar(scope: scope)
                        .fixedSize(horizontal: false, vertical: true)
                }
                .onGeometryChange(for: CGFloat.self) { proxy in
                    proxy.size.height
                } action: { height in
                    essentialsHeight = height
                }
            }
        }
        .environment(\.joinedDecision, verticalSizeClass != .compact && hasApproval != hasQuestion)
        .padding(.horizontal, 12)
        .padding(.top, Self.topInset)
        .padding(.bottom, Self.bottomInset)
        // No taller than its room allows, so the transcript stays readable
        // above it, unless a decision and the composer need more: those are
        // never pushed out of the room.
        .frame(maxHeight: dockHeight, alignment: .bottom)
        // And no taller than what it shows. A frame with only a greatest
        // height grows to whatever it is offered, and the bar offers the
        // whole conversation: the dock would claim room it never draws in,
        // and the transcript would end, and take no touches, far above it.
        .fixedSize(horizontal: false, vertical: true)
        // Below a fold the shell fills the rest of the half with a spacer;
        // the dock is offered the half first.
        .layoutPriority(1)
        .haptic(.cardResolved, trigger: resolved, isEnabled: app.settings.alertHaptics)
    }

    /// What the room leaves above the decisions and the composer. The parts
    /// there scroll in no more than this, so the dock keeps to its room and
    /// the transcript keeps its share however short the room gets, as it
    /// does with the keyboard up in landscape.
    private var aboveDecisionsRoom: CGFloat? {
        dockHeight.map { max(0, $0 - essentialsHeight - Self.topInset - Self.bottomInset) }
    }

    /// What the dock always keeps: the decisions and the composer, and,
    /// beside a decision, a few lines of what it decides, so Allow is never
    /// asked for blind. A short window, as with the keyboard up in
    /// landscape, has no height for those lines: there the decisions sit
    /// beside the composer and the lines come back with the room.
    private var essentialHeight: CGFloat {
        let deciding = !scope.approvals.pending.isEmpty || !scope.acpPermissions.pending.isEmpty
            || !scope.questions.batches.isEmpty
        let lines = deciding && verticalSizeClass != .compact ? leastScrollHeight : 0
        return essentialsHeight + lines + Self.topInset + Self.bottomInset
    }

    /// The room the dock may take: its share of a room it shares with the
    /// transcript, or what it always keeps, whichever is more, and never
    /// more than the room.
    private var dockHeight: CGFloat? {
        room.map { min($0.height, max($0.mostDockHeight, essentialHeight)) }
    }

    static let gap: CGFloat = 8
    private static let topInset: CGFloat = 4
    private static let bottomInset: CGFloat = 8
}

/// Chat keeps failures outside the transcript, with the same Retry action
/// as the latest turn's failure cap in the other presets.
private struct ChatFailureStatus: View {
    let scope: SessionScope

    var body: some View {
        if scope.presentation.arrangedVerbosity?.chatOnly == true,
           let error = scope.thread.model?.turns.last?.error {
            FailureCap(error: error, retry: scope.retryEligibility) {
                scope.retry()
            }
        }
    }
}

/// "Next: <session>": after the person resolves what this session waited
/// for, the way straight on to the next one that needs them. The same
/// triage as the Board's deck, without going back to it.
private struct NextSession: View {
    let scope: SessionScope

    @Environment(AppModel.self) private var app
    @Environment(\.dockStepsAside) private var stepsAside

    var body: some View {
        // Nothing more waits here, and something waits elsewhere.
        if !stepsAside, scope.attention == .nothing, let next = app.hub?.deck.next(after: scope.ref) {
            let row = next.row
            Button {
                app.router.open(next.ref)
            } label: {
                HStack(alignment: .center, spacing: 8) {
                    if let signal = row.state.signal {
                        StatusMark(signal)
                    }
                    Text("Next: \(row.title)", comment: "Button that opens the next session that needs the person. The placeholder is its name.")
                        .textStyle(.control)
                        .foregroundStyle(Theme.ink)
                        .lineLimit(1)
                        .truncationMode(.tail)
                    Image(systemName: "chevron.right")
                        .font(.system(.footnote, design: .default, weight: .semibold))
                        .foregroundStyle(Theme.inkTertiary)
                        .accessibilityHidden(true)
                }
                .padding(.horizontal, 16)
                .frame(minHeight: Metrics.minimumTarget)
                .contentShape(Capsule())
            }
            .buttonStyle(.plain)
            .glassEffect(.regular.interactive(), in: Capsule())
            .frame(maxWidth: .infinity, alignment: .trailing)
            .accessibilityIdentifier("dock.next")
        }
    }
}
