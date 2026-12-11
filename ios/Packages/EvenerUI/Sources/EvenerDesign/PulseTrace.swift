import SwiftUI

/// A strip of ticks showing an agent's recent activity, oldest at the leading
/// edge and newest at the trailing edge.
///
/// Each level runs from 0 (nothing happened) to 1 (as busy as the scale
/// goes); `PulseLevels` in EvenerCore turns the hub's activity counts into
/// them. A level of 0 draws a quiet dot of ink, anything above it a green
/// tick that grows with the level, and older ticks fade so the eye lands on
/// now. A working agent that has gone quiet is a flat row of dots.
///
/// The strip is one tick per level, so pass a window of fixed length to keep
/// its width steady. It moves only when its levels change, easing from one
/// window to the next: there is no timeline behind it, and it draws no
/// frames while its data is still. Under Reduce Motion it changes at once.
///
/// It is hidden from VoiceOver. The row it sits in says what the agent is
/// doing in words.
public struct PulseTrace: View {
    // The strip grows with the text, but only so far: it is a glance, and at
    // the largest sizes a strip scaled like the type would push the title it
    // sits beside off the row.
    @ScaledMetric(relativeTo: .footnote) private var textScale: CGFloat = 1
    private static let largestScale: CGFloat = 1.6
    private static let tickWidth: CGFloat = 3
    private static let gap: CGFloat = 3
    private static let height: CGFloat = 20

    @Environment(\.displayScale) private var displayScale
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private let levels: [Double]

    public init(levels: [Double]) {
        self.levels = levels.map { min(max($0, 0), 1) }
    }

    public var body: some View {
        let scale = min(textScale, Self.largestScale)
        // Whole pixels, so every tick has the same crisp edges.
        let tick = (Self.tickWidth * scale * displayScale).rounded() / displayScale
        let pitch = ((Self.tickWidth + Self.gap) * scale * displayScale).rounded() / displayScale
        PulseTicks(levels: AnimatableLevels(values: levels), tick: tick, pitch: pitch)
            .frame(width: max(0, CGFloat(levels.count) * pitch - (pitch - tick)), height: Self.height * scale)
            .centeredOnRowTitle()
            .animation(reduceMotion ? nil : .smooth(duration: 0.55), value: levels)
            .accessibilityHidden(true)
    }
}

/// The drawing. SwiftUI animates `levels` between two windows, so a tick
/// grows or settles instead of jumping.
@Animatable
private struct PulseTicks: View {
    var levels: AnimatableLevels
    var tick: CGFloat
    var pitch: CGFloat

    // A tick is fully green by this level, so the faintest activity already
    // reads as activity.
    private static let fullColorLevel = 0.06
    private static let oldestOpacity = 0.45
    private static let restingOpacity = 0.6

    var body: some View {
        Canvas { context, size in
            let values = levels.values
            let resting = context.resolve(GraphicsContext.Shading.color(Theme.inkTertiary))
            let active = context.resolve(GraphicsContext.Shading.color(Signal.working.mark))
            for (index, value) in values.enumerated() {
                // An animation may carry a value a little past either end.
                let level = min(max(value, 0), 1)
                let tickHeight = tick + (size.height - tick) * level
                let rect = CGRect(
                    x: CGFloat(index) * pitch,
                    y: (size.height - tickHeight) / 2,
                    width: tick,
                    height: tickHeight
                )
                let path = Path(roundedRect: rect, cornerRadius: tick / 2)
                let age = values.count > 1 ? Double(index) / Double(values.count - 1) : 1
                let fade = Self.oldestOpacity + (1 - Self.oldestOpacity) * age
                let color = min(1, level / Self.fullColorLevel)
                if color < 1 {
                    context.opacity = fade * Self.restingOpacity * (1 - color)
                    context.fill(path, with: resting)
                }
                if color > 0 {
                    context.opacity = fade * color
                    context.fill(path, with: active)
                }
            }
        }
    }
}

/// A window of levels that SwiftUI can interpolate. Two windows of different
/// lengths combine as if the shorter one ended in zeros.
private struct AnimatableLevels: VectorArithmetic {
    var values: [Double]

    static var zero: AnimatableLevels { AnimatableLevels(values: []) }

    static func + (lhs: AnimatableLevels, rhs: AnimatableLevels) -> AnimatableLevels {
        combine(lhs, rhs, +)
    }

    static func - (lhs: AnimatableLevels, rhs: AnimatableLevels) -> AnimatableLevels {
        combine(lhs, rhs, -)
    }

    mutating func scale(by rhs: Double) {
        for index in values.indices {
            values[index] *= rhs
        }
    }

    var magnitudeSquared: Double {
        values.reduce(0) { $0 + $1 * $1 }
    }

    private static func combine(
        _ lhs: AnimatableLevels,
        _ rhs: AnimatableLevels,
        _ operation: (Double, Double) -> Double
    ) -> AnimatableLevels {
        let count = max(lhs.values.count, rhs.values.count)
        return AnimatableLevels(values: (0..<count).map { index in
            operation(
                index < lhs.values.count ? lhs.values[index] : 0,
                index < rhs.values.count ? rhs.values[index] : 0
            )
        })
    }
}
