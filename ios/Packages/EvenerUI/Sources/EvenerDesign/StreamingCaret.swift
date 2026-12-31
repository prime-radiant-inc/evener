import Accessibility
import SwiftUI

/// The caret that trails text an agent is still writing: a bar of ink that
/// breathes.
///
/// It holds still at full ink under Reduce Motion, and for a person who has
/// asked for a cursor that does not blink.
///
/// On its own it fills the frame it is given. To trail a text, use
/// `streamingCaret(_:)`.
public struct StreamingCaret: View {
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.reduceMotionOverride) private var reduceMotionOverride
    @Environment(\.steadyCursorOverride) private var steadyCursorOverride
    @Environment(\.scenePhase) private var scenePhase
    @State private var prefersSteadyCursor = AccessibilitySettings.prefersNonBlinkingTextInsertionIndicator
    @State private var isBreathing = false

    private static let secondsPerBreath: TimeInterval = 1.2
    private static let faintest = 0.2

    public init() {}

    public var body: some View {
        let isReduced = reduceMotionOverride ?? reduceMotion
        let isSteady = steadyCursorOverride ?? prefersSteadyCursor
        let shouldAnimate = !isReduced && !isSteady && scenePhase == .active
        let isAnimating = isBreathing && shouldAnimate
        Capsule()
            .fill(Theme.ink)
            .opacity(isAnimating ? Self.faintest : 1)
            .animation(
                isAnimating
                    ? .easeInOut(duration: Self.secondsPerBreath / 2).repeatForever(autoreverses: true)
                    : nil,
                value: isAnimating
            )
            .preference(key: MotionAnimationActive.self, value: isAnimating)
            .onDisappear {
                isBreathing = false
            }
            .task(id: shouldAnimate) {
                guard !Task.isCancelled, shouldAnimate else {
                    isBreathing = false
                    return
                }
                isBreathing = true
            }
            .onReceive(
                NotificationCenter.default
                    .publisher(for: AccessibilitySettings.prefersNonBlinkingTextInsertionIndicatorDidChangeNotification)
                    .receive(on: RunLoop.main)
            ) { _ in
                prefersSteadyCursor = AccessibilitySettings.prefersNonBlinkingTextInsertionIndicator
            }
            .accessibilityHidden(true)
    }
}

extension View {
    /// Trails the streaming caret after the last line of the text in this
    /// view while `isStreaming` is true.
    ///
    /// The caret is drawn over the view, just past the end of the line, and
    /// takes no room of its own: the text does not reflow when streaming
    /// starts or ends. Leave it a few points of trailing space.
    public func streamingCaret(_ isStreaming: Bool = true) -> some View {
        modifier(StreamingCaretPlacement(isStreaming: isStreaming))
    }
}

private struct StreamingCaretPlacement: ViewModifier {
    let isStreaming: Bool

    @ScaledMetric(relativeTo: .body) private var width: CGFloat = 3
    @ScaledMetric(relativeTo: .body) private var gap: CGFloat = 3
    @Environment(\.layoutDirection) private var layoutDirection

    // The caret stands on the baseline and reaches about cap height, the
    // way a letter would, rather than filling the whole line box.
    private static let riseOverAscent = 0.78
    private static let dropOverDescent = 0.25

    func body(content: Content) -> some View {
        content.overlayPreferenceValue(Text.LayoutKey.self) { texts in
            if isStreaming, let text = texts.last, let line = text.layout.last {
                GeometryReader { proxy in
                    let origin = proxy[text.origin]
                    let bounds = line.typographicBounds
                    let rise = bounds.ascent * Self.riseOverAscent
                    let drop = bounds.descent * Self.dropOverDescent
                    let leadingX = layoutDirection == .rightToLeft
                        ? bounds.rect.minX - gap - width
                        : bounds.rect.maxX + gap
                    StreamingCaret()
                        .frame(width: width, height: rise + drop)
                        .offset(x: origin.x + leadingX, y: origin.y + bounds.origin.y - rise)
                }
            }
        }
    }
}
