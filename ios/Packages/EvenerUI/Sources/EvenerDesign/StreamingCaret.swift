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
    @State private var prefersSteadyCursor = AccessibilitySettings.prefersNonBlinkingTextInsertionIndicator

    private static let secondsPerBreath: TimeInterval = 1.2
    private static let faintest = 0.2
    // Opacity changes slowly enough that thirty frames a second is smooth.
    private static let frameInterval: TimeInterval = 1.0 / 30

    public init() {}

    public var body: some View {
        let isStill = reduceMotion || prefersSteadyCursor
        TimelineView(.animation(minimumInterval: Self.frameInterval, paused: isStill)) { timeline in
            Capsule()
                .fill(Theme.ink)
                .opacity(isStill ? 1 : Self.opacity(at: timeline.date))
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

    /// A raised cosine on the clock: full ink, down to faint, and back.
    private static func opacity(at date: Date) -> Double {
        let phase = (date.timeIntervalSinceReferenceDate / secondsPerBreath).truncatingRemainder(dividingBy: 1)
        return faintest + (1 - faintest) * (0.5 + 0.5 * cos(2 * .pi * phase))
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
