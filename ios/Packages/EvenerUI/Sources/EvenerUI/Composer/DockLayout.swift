import EvenerDesign
import SwiftUI

/// The height the dock has to work within, as the shell that places it
/// knows it: the conversation's own height, which ends above the keyboard,
/// or the part of it below a Duo's fold.
struct DockRoom: Equatable {
    var height: CGFloat
    /// Whether the transcript shares that height with the dock. Below a
    /// fold it does not: the dock has the flat half to itself.
    var sharedWithTranscript: Bool

    /// The most of a shared height the dock takes, so the transcript stays
    /// readable above it.
    static let share: CGFloat = 0.72

    /// The tallest the dock may be. What scrolls inside it (`HuggingScroll`)
    /// scrolls once the dock would be taller.
    var mostDockHeight: CGFloat {
        sharedWithTranscript ? height * Self.share : height
    }
}

extension EnvironmentValues {
    /// Set by the shell on the dock it places. Nil where nothing has said,
    /// and the dock then takes the height it needs.
    @Entry var dockRoom: DockRoom?
}

/// About three lines of body text at the default size: the least of what
/// it holds that `HuggingScroll` shows, scaled with the text.
let dockScrollLeastHeight: CGFloat = 66

/// Content that takes its own height while there is room for it, and
/// scrolls once there is not.
///
/// A plain `ScrollView` takes all the height it is offered, which would
/// stretch a short dock. This one is never taller than what it holds or
/// than `mostHeight`, and within that it keeps a few lines of what it holds
/// on screen however little else it is offered.
struct HuggingScroll<Content: View>: View {
    /// The most it may ever take, whatever its content would like; nil
    /// for no limit beyond the content's own height.
    var mostHeight: CGFloat?
    @ViewBuilder var content: Content

    /// The content's own height; nil until it has been laid out once.
    @State private var contentHeight: CGFloat?
    /// The height of what shows: the content, or the part of it in view.
    @State private var viewportHeight: CGFloat = 0
    @ScaledMetric(relativeTo: .body) private var leastHeight: CGFloat = dockScrollLeastHeight

    var body: some View {
        let tallest = contentHeight.map { min($0, mostHeight ?? $0) }
        // Too little room to show even a few lines, as with the keyboard up
        // in landscape: the parts step aside for the transcript until the
        // room comes back. They stay in place, hidden, so a field keeps
        // what it holds; the glass ones also leave (see `dockStepsAside`).
        let cramped = (mostHeight ?? .infinity) < leastHeight
        ScrollViewReader { proxy in
            ScrollView {
                content
                    .onGeometryChange(for: CGFloat.self) { proxy in
                        proxy.size.height
                    } action: { height in
                        contentHeight = height
                    }
            }
            .scrollBounceBehavior(.basedOnSize)
            .scrollDismissesKeyboard(.interactively)
            .onGeometryChange(for: CGFloat.self) { proxy in
                proxy.size.height
            } action: { height in
                viewportHeight = height
            }
            .environment(\.dockScroll, DockScroll(proxy: proxy, viewportHeight: viewportHeight))
            .environment(\.dockStepsAside, cramped)
            .frame(
                minHeight: cramped ? 0 : tallest.map { min($0, leastHeight) },
                maxHeight: cramped ? 0 : tallest)
            .opacity(cramped ? 0 : 1)
            .accessibilityHidden(cramped)
        }
    }
}

extension EnvironmentValues {
    /// Whether the parts above the composer have stepped aside for want of
    /// room. A part with glass leaves while this holds: the dock's glass
    /// container draws glass past the scroll's clip and opacity, so it
    /// would melt into the composer's.
    @Entry var dockStepsAside = false
}

/// The scroll that holds the parts above the composer, as a part inside it
/// sees it: how to scroll, and how much of it shows.
struct DockScroll {
    var proxy: ScrollViewProxy
    var viewportHeight: CGFloat
}

extension EnvironmentValues {
    /// Set by `HuggingScroll` on what it holds.
    @Entry var dockScroll: DockScroll?
}

/// Keeps a view in sight in the dock's scroll while `active` holds: when it
/// becomes active, and whenever the scroll's visible height changes, as it
/// does when the keyboard comes up under a field being typed in.
private struct KeptInSight: ViewModifier {
    let id: String
    let active: Bool
    let anchor: UnitPoint

    @Environment(\.dockScroll) private var scroll

    func body(content: Content) -> some View {
        content
            .id(id)
            .onAppear { reveal() }
            .onChange(of: active) { reveal() }
            .onChange(of: scroll?.viewportHeight) { reveal() }
    }

    private func reveal() {
        guard active, let scroll else { return }
        scroll.proxy.scrollTo(id, anchor: anchor)
    }
}

extension View {
    /// Scrolls the dock to keep this view in sight while `active` holds:
    /// its bottom edge by default, or the edge `anchor` names. `id` names it
    /// in the dock's scroll and must be unique there.
    func keptInDockSight(_ id: String, while active: Bool, anchor: UnitPoint = .bottom) -> some View {
        modifier(KeptInSight(id: id, active: active, anchor: anchor))
    }
}

/// The surface of a card in the dock: the same raised paper and hairline as
/// a Needs-you card on the Board, because it is the same decision.
struct DockCardSurface: ViewModifier {
    enum Part { case entire, details, actions }
    var part: Part = .entire
    @Environment(\.joinedDecision) private var joined

    func body(content: Content) -> some View {
        let top = joined && part == .actions ? 0 : Metrics.surfaceCorner
        let bottom = joined && part == .details ? 0 : Metrics.surfaceCorner
        let shape = UnevenRoundedRectangle(
            topLeadingRadius: top, bottomLeadingRadius: bottom,
            bottomTrailingRadius: bottom, topTrailingRadius: top)
        content
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Theme.raised, in: shape)
            .overlay { shape.strokeBorder(Theme.hairline, lineWidth: 1) }
            .clipShape(shape)
    }
}

extension EnvironmentValues {
    /// Details scroll and actions stay pinned, but they belong to one decision.
    @Entry var joinedDecision = false
}

extension View {
    func dockCardSurface(_ part: DockCardSurface.Part = .entire) -> some View {
        modifier(DockCardSurface(part: part))
    }

    /// The surface under Allow and Deny or a question's Send. In a short
    /// window they sit beside the composer, as high as it and no higher,
    /// so they go bare there.
    func dockDecisionSurface() -> some View {
        modifier(DockDecisionSurface())
    }
}

private struct DockDecisionSurface: ViewModifier {
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    func body(content: Content) -> some View {
        if verticalSizeClass == .compact {
            content
        } else {
            content
                .padding(.horizontal, 16)
                .padding(.vertical, 6)
                .dockCardSurface(.actions)
        }
    }
}

/// The line of a dock card that carries its color: the mark, the state
/// word, and, at the trailing edge, whatever counts or steps the card has.
struct DockCardHeader<Trailing: View>: View {
    let signal: Signal
    let state: Text
    @ViewBuilder var trailing: Trailing

    var body: some View {
        HStack(alignment: .center, spacing: 7) {
            HStack(alignment: .center, spacing: 7) {
                StatusMark(signal)
                state
                    .textStyle(.state)
                    .foregroundStyle(signal.ink)
            }
            // One heading: "Needs you, Question".
            .accessibilityElement(children: .combine)
            .accessibilityAddTraits(.isHeader)
            Spacer(minLength: 8)
            trailing
        }
    }
}

/// Shows its content only once it has been wanted for a moment, so work
/// that ends at once never flashes a word or a spinner.
struct AfterAMoment<Content: View>: View {
    @ViewBuilder var content: Content

    @State private var shown = false

    var body: some View {
        ZStack {
            if shown { content }
        }
        .task {
            try? await Task.sleep(for: .milliseconds(800))
            shown = !Task.isCancelled
        }
    }
}
