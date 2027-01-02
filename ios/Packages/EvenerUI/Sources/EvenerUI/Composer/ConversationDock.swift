import EvenerCore
import EvenerDesign
import SwiftUI

/// The dock holds messages waiting to reach the agent, a harness permission
/// choice, and the composer. A failed turn's Retry is on its card in the
/// transcript. A question replaces
/// the composer with one form in the transcript. The Needs you button floats
/// over the first row or lives in the system rail. A sandbox approval's card
/// is a transcript row too. While the hub can take its Deny it stands in for the
/// composer, Stop and the Needs you button alike: with no messages waiting,
/// there is no dock. Below a fold, where the dock owns its half, Stop stays,
/// since there it takes nothing from the transcript.
///
/// The shell puts it in the conversation's bottom bar and, on a folded Duo,
/// below the fold. It is given the conversation's width and the height
/// between the transcript's top and the keyboard, and takes what it needs of
/// that, up to a share: past it, what is above the composer scrolls before
/// the dock covers the transcript.
struct ConversationDock: View {
    let scope: SessionScope
    /// The triage queue the floating Needs you button offers, passed in by
    /// the conversation so the reservation and the button read one value:
    /// nil while the button is away, whether because nothing needs the
    /// person, this conversation asks its question or waits on its
    /// approval, Find is on, or the chrome's rail toolbar item carries it
    /// instead.
    let needsYou: NeedsYouEntries?
    let showsComposer: Bool
    /// Stop on its own, in the composer's place while the composer is away
    /// and no approval in front of the person stands in for it. Passed in so
    /// the button and the conversation's decision to show the dock read one
    /// value.
    let showsStop: Bool
    /// Stop that a pending approval stands in for where the dock shares the
    /// transcript's room. Where the dock owns the half below a fold, Stop
    /// takes nothing from the transcript, and shows.
    let showsStopWhenDivided: Bool
    let revealDraft: () -> Void

    @Environment(\.dockRoom) private var room
    /// How many times the person resolved something in this conversation
    /// since it came on screen: an answer sent, or a decision confirmed.
    @Binding var resolved: Int
    /// How far above the dock's top edge the floating Needs you button
    /// reaches over the transcript; zero while it does not.
    @Binding var reachOverTranscript: CGFloat
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    /// The height of the dock's fixed controls.
    @State private var essentialsHeight: CGFloat = 0
    @ScaledMetric(relativeTo: .body) private var leastScrollHeight: CGFloat = dockScrollLeastHeight
    private var showsAcpPermission: Bool { !scope.acpPermissions.pending.isEmpty }
    @Environment(AppModel.self) private var app

    var body: some View {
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
                        WaitingMessages(scope: scope, revealDraft: revealDraft)
                        AcpPermissionDock(scope: scope)
                    }
                    // The first row keeps its trailing edge clear when the
                    // floating triage button is out on its line: the intent
                    // pill and its neighbours stop short of the button instead
                    // of running underneath it.
                    .padding(.trailing, needsYou != nil ? Self.triageReserve : 0)
                }
                .onGeometryChange(for: CGFloat.self) { proxy in
                    proxy.size.height
                } action: { height in
                    firstRowHeight = height
                }
                // Where the dock owns a half below a fold, the button with no
                // first row to share cannot float up across the fold: the
                // scroll's slot holds its line above the composer instead.
                .frame(minHeight: reservesTriageLine ? Metrics.minimumTarget + Self.floatingClearance : 0)
                .padding(.horizontal, Metrics.pageMargin)
                // In a short window, permission actions sit beside the
                // composer. One layout keeps the field's keyboard in place.
                let companionEdges: Edge.Set = verticalSizeClass == .compact && showsComposer ? .leading : .horizontal
                let essentials =
                    verticalSizeClass == .compact
                    ? AnyLayout(HStackLayout(alignment: .bottom, spacing: Self.gap))
                    : AnyLayout(VStackLayout(alignment: .leading, spacing: Self.gap))
                essentials {
                    if showsAcpPermission {
                        AcpPermissionDockActions(scope: scope, decided: { resolved += 1 })
                            .fixedSize(horizontal: verticalSizeClass == .compact, vertical: true)
                            .accessibilityElement(children: .contain)
                            .accessibilityIdentifier("dock.decisions")
                            .padding(companionEdges, Metrics.pageMargin)
                    }
                    if showsComposer {
                        // The composer keeps its whole height whatever is above it.
                        HarnessReconnectBar(scope: scope)
                            .padding(companionEdges, Metrics.pageMargin)
                        HarnessFailureBar(scope: scope)
                            .padding(companionEdges, Metrics.pageMargin)
                        ComposerBar(scope: scope)
                            .fixedSize(horizontal: false, vertical: true)
                    } else if showsStop || (showsStopWhenDivided && room?.sharedWithTranscript == false) {
                        DockStop(scope: scope)
                            .padding(.horizontal, Metrics.pageMargin)
                    }
                }
                .onGeometryChange(for: CGFloat.self) { proxy in
                    proxy.size.height
                } action: { height in
                    essentialsHeight = height
                }
            }
        }
        // The transcript draws what waits while the cards here are not to
        // be seen. A dock that leaves does not say so: the one replacing it
        // may already have appeared.
        .onAppear { scope.transcript.dockShowsWaiting = showsWaiting }
        .onChange(of: showsWaiting) { scope.transcript.dockShowsWaiting = showsWaiting }
        .padding(.top, Self.topInset)
        .padding(.bottom, Self.bottomInset)
        // The triage button floats over the transcript's last line and the
        // dock's first row, so it takes no row of its own and content flows
        // under it. Attached here, before the room frames, its top-trailing
        // corner is the dock content's. It shares the first row's line when
        // there is one, clears the composer when there is not and the
        // transcript is there to flow under it, and takes the line the dock
        // reserves for it where the dock owns a half below a fold. The
        // anchor is the dock's unpadded edge, so the button carries the edge
        // inset itself.
        .overlay(alignment: .topTrailing) {
            if let entries = needsYou, let next = entries.next {
                NeedsYouButton(app: app, entries: entries, next: next, pose: .floating)
                    .equatable()
                    .padding(.trailing, Self.triageEdgeInset)
                    .offset(y: floatsAboveDock ? -Self.floatingTriageHeight : 0)
            }
        }
        .onChange(of: floatsAboveDock, initial: true) { _, floats in
            reachOverTranscript = floats ? Self.floatingTriageHeight : 0
        }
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
    }

    /// What the room leaves above the decisions and the composer. The parts
    /// there scroll in no more than this, so the dock keeps to its room and
    /// the transcript keeps its share however short the room gets, as it
    /// does with the keyboard up in landscape.
    private var aboveDecisionsRoom: CGFloat? {
        dockHeight.map { max(0, $0 - essentialsHeight - Self.topInset - Self.bottomInset) }
    }

    private var showsWaiting: Bool {
        !dockScrollIsCramped(mostHeight: aboveDecisionsRoom, leastHeight: leastScrollHeight)
    }

    /// What the dock always keeps: the decisions and the composer, and a few
    /// lines of messages waiting above the composer. A short window, as with
    /// the keyboard up in landscape, puts the decision beside the composer.
    private var essentialHeight: CGFloat {
        essentialsHeight + Self.topInset + Self.bottomInset
            + (reservesTriageLine ? Metrics.minimumTarget + Self.floatingClearance : 0)
            + (hasScrollingContent ? leastScrollHeight : 0)
    }

    /// Whether the scrolling part of the dock has anything to show. Reserving
    /// a few lines for it keeps a taller composer from squeezing a waiting
    /// message out of sight.
    private var hasScrollingContent: Bool {
        WaitingMessages.hasEntries(in: scope) || showsAcpPermission
    }

    /// Where the dock owns a half of its own below a fold, the transcript is
    /// not there to flow under the button and no first row exists to share
    /// its line: the dock reserves the button's line above the composer
    /// instead of floating it across the fold.
    private var reservesTriageLine: Bool {
        needsYou != nil && firstRowHeight == 0 && room?.sharedWithTranscript == false
    }

    /// The triage button has no first row to share and the transcript is
    /// there to flow under it: it floats above the dock's top edge.
    private var floatsAboveDock: Bool {
        needsYou?.next != nil && firstRowHeight == 0 && !reservesTriageLine
    }

    /// How far above the dock's top edge a floating triage button reaches.
    private static let floatingTriageHeight = Metrics.minimumTarget + floatingClearance

    /// The room the dock may take: its share of a room it shares with the
    /// transcript, or what it always keeps, whichever is more, and never
    /// more than the room.
    private var dockHeight: CGFloat? {
        room.map { min($0.height, max($0.mostDockHeight, essentialHeight)) }
    }

    static let gap: CGFloat = 8
    private static let topInset: CGFloat = 4
    private static let bottomInset: CGFloat = 8
    /// The inset the floating triage button carries from the dock's edge.
    private static let triageEdgeInset = Metrics.pageMargin
    /// How far what floats over the transcript clears the dock: the triage
    /// button when no first row shares its line, and the way back to the live
    /// end, which shares that line.
    static let floatingClearance: CGFloat = 10
    /// The trailing edge the floating triage button keeps for itself: its tap
    /// target, the edge inset it carries, and a gap before the content. The
    /// reserve sits inside the first row's inset, so the content clears the
    /// button by the inset and the gap together.
    private static let triageReserve: CGFloat = Metrics.minimumTarget + triageEdgeInset + gap

    /// The height of what sits above the composer, measured as it renders:
    /// the line the floating triage button shares when there is one, so it
    /// never covers the composer's own actions.
    @State private var firstRowHeight: CGFloat = 0
}

/// Leaving a decision open only changes the reader. Bind the button to the
/// destination on screen so a reorder cannot redirect a press in progress.
struct SkipDecision: View {
    let belongsTo: (SessionScope) -> Bool

    @Environment(AppModel.self) private var app: AppModel?
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        if let app, let scope = app.visibleSessionScope, belongsTo(scope), scope.presentation.find == nil,
            let destination = app.hub?.deck.next(from: scope) {
            Button {
                app.deferDecision(from: scope, to: destination)
            } label: {
                Text("Skip for now", comment: "Move to the next waiting session without answering this one.")
                    .frame(maxWidth: dynamicTypeSize.isAccessibilitySize ? .infinity : nil)
            }
            .buttonStyle(.quiet)
            .accessibilityHint(Text("Leave this decision open and switch to another waiting session.",
                                    comment: "What skipping a pending decision does."))
            .accessibilityIdentifier("conversation.deferDecision")
            .id(destination)
        }
    }
}

/// Only these values change what the button's menu shows. A Board pulse or
/// streamed word can update the underlying models while a finger is selecting
/// a native menu row.
struct NeedsYouEntries: Equatable, Sendable {
    struct Destination: Identifiable, Equatable, Sendable {
        let id: String
        let title: Text
        let subtitle: Text?
    }

    let scope: SessionScope

    /// Every session that needs the person, beyond the conversation on
    /// screen, in Live order. The session selected beneath a pushed
    /// conversation is among them, so a link away never strands the person
    /// from the session that needs them.
    let needing: [Destination]

    /// The session a tap opens: the one after the conversation on screen in
    /// the Board's order, wrapping at the end, or the queue's head when that
    /// conversation is not in it — or has just had its question answered
    /// there, whose row the Board has not dropped yet. The successor rule
    /// the deck owns; both placements share it.
    let next: String?

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.scope === rhs.scope && lhs.needing == rhs.needing && lhs.next == rhs.next
    }

    @MainActor init(hub: HubScope, scope: SessionScope) {
        self.scope = scope
        let cards = hub.deck.cards
        needing = cards.lazy.filter { $0.ref != scope.ref }
            .map { Destination(id: $0.ref, title: $0.row.titleText, subtitle: $0.row.state.word) }
        next = hub.deck.next(from: scope)
    }

    /// The queue the Needs you control offers this conversation, nil while
    /// the control is away: while this conversation asks its own question
    /// or waits on its own approval, during Find, or with nothing needing
    /// the person. Placement decides the rest: the dock floats it where no
    /// rail is, the chrome's toolbar item holds it where one is.
    @MainActor static func offered(hub: HubScope?, scope: SessionScope) -> NeedsYouEntries? {
        guard !scope.awaitsDecision, scope.presentation.find == nil, let hub else { return nil }
        let entries = NeedsYouEntries(hub: hub, scope: scope)
        return entries.next == nil ? nil : entries
    }
}

/// The Needs you control. Tapping goes to the session after the one on
/// screen in the Board's order, returning to the conversation selected
/// beneath when that is the one; holding lists every session that does,
/// the conversation beneath among them. One control, two poses: a
/// floating glass circle over the dock's first row, or a toolbar item in
/// the system's vertical rail. Built only while the queue offers
/// something, so it does not exist when it has nothing to say.
struct NeedsYouButton: View, Equatable {
    enum Pose {
        case floating, rail
    }
    let app: AppModel
    let entries: NeedsYouEntries
    let next: String
    let pose: Pose

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.app === rhs.app && lhs.entries == rhs.entries && lhs.next == rhs.next && lhs.pose == rhs.pose
    }

    /// Keep UIKit's menu and its selectable rows intact when the hub updates
    /// the queue while a finger is choosing.
    private var menu: some View {
        Menu {
            ForEach(entries.needing) { entry in
                Button { app.openWaitingSession(from: entries.scope, to: entry.id) } label: {
                    entry.title
                    entry.subtitle
                }
                .accessibilityIdentifier("conversation.needsYou.\(entry.id)")
            }
        } label: {
            if pose == .floating {
                Image(systemName: "arrow.right")
                    .font(.system(.body, design: .default, weight: .medium))
                    .foregroundStyle(Theme.ink)
                    .frame(width: Metrics.minimumTarget, height: Metrics.minimumTarget)
                    .contentShape(Circle())
                    // A round control keeps its size at every text size, as
                    // the design system's round buttons do. The cap stops at
                    // the glyph: the queue's rows below the hold keep the
                    // person's chosen size.
                    .dynamicTypeSize(...DynamicTypeSize.xxxLarge)
            } else {
                Label("Needs you", systemImage: "arrow.right.circle")
            }
        } primaryAction: {
            app.openWaitingSession(from: entries.scope, to: next)
        }
        .menuOrder(.fixed)
        .accessibilityIdentifier("conversation.needsYou")
        .accessibilityLabel(Text("Needs you", comment: "Button that opens the next session that needs the person."))
    }

    var body: some View {
        switch pose {
        case .floating:
            menu
                .glassEffect(.regular.interactive(), in: Circle())
                // A long press shows the round control large.
                .accessibilityShowsLargeContentViewer {
                    Label("Needs you", systemImage: "arrow.right")
                }
        case .rail:
            menu
        }
    }
}
