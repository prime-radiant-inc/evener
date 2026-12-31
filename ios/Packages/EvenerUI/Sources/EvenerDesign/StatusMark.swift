import SwiftUI

/// A solid dot asks for input. An open ring shows work. Each state has its
/// own silhouette and spoken label, even when two states share a color.
public struct StatusMark: View {
    // A mark sits in the narrow space ahead of a row's text, so it grows
    // with the text only until it would crowd that space.
    @ScaledMetric(relativeTo: .body) private var scaledSide: CGFloat = 11
    private static let largestSide: CGFloat = 20

    private let signal: Signal

    public init(_ signal: Signal) {
        self.signal = signal
    }

    public var body: some View {
        let side = min(scaledSide, Self.largestSide)
        Group {
            switch signal {
            case .needsYou: Circle().fill(signal.mark)
            case .working: WorkingRing(side: side)
            case .warning, .success:
                Image(systemName: signal == .warning ? "exclamationmark.triangle.fill" : "checkmark.circle.fill")
                    .resizable()
                    .scaledToFit()
                    .foregroundStyle(signal.mark)
            case .failed: FailedDiamond(side: side)
            }
        }
        .frame(width: side, height: side)
        .accessibilityElement()
        .accessibilityLabel(Text(label))
        .accessibilityAddTraits(.isImage)
    }

    private var label: LocalizedStringResource {
        switch signal {
        case .needsYou: LocalizedStringResource("Needs you", comment: "Status mark: the session is waiting for the person.")
        case .working: LocalizedStringResource("Working", comment: "Status mark: the agent is working.")
        case .warning: LocalizedStringResource("Warning", comment: "Status mark: something may need attention.")
        case .success: LocalizedStringResource("Succeeded", comment: "Status mark: the work succeeded.")
        case .failed: LocalizedStringResource("Failed", comment: "Status mark: the session failed.")
        }
    }
}

/// The dot on a session with a reply the person has not seen. It is ink, and
/// smaller than the input dot, so the two are not mistaken for each other.
public struct UnreadDot: View {
    @ScaledMetric(relativeTo: .body) private var scaledDiameter: CGFloat = 8
    private static let largestDiameter: CGFloat = 12

    public init() {}

    public var body: some View {
        let diameter = min(scaledDiameter, Self.largestDiameter)
        Circle()
            .fill(Theme.ink)
            .frame(width: diameter, height: diameter)
            .accessibilityElement()
            .accessibilityLabel(Text("Unread", comment: "Mark on a session with a reply the person has not seen."))
            .accessibilityAddTraits(.isImage)
    }
}

/// The circle that says how far a task has got: empty before it starts, half
/// filled while it is underway, filled once done and crossed out if it was
/// cancelled. The shape alone tells them apart. It has no VoiceOver words of
/// its own: the row that holds it says the state.
public struct TaskMark: View {
    public enum Fill: Sendable {
        case empty, half, full, crossed
    }

    @ScaledMetric(relativeTo: .body) private var scaledSide: CGFloat = 13
    private static let largestSide: CGFloat = 20

    private let fill: Fill

    public init(_ fill: Fill) {
        self.fill = fill
    }

    public var body: some View {
        let side = min(scaledSide, Self.largestSide)
        let lineWidth = side * 1.6 / 13
        ZStack {
            switch fill {
            case .empty:
                EmptyView()
            case .half:
                Circle()
                    .mask(alignment: .leading) { Rectangle().frame(width: side / 2) }
            case .full:
                Circle()
            case .crossed:
                Path { path in
                    let near = side * 0.32
                    let far = side - near
                    path.move(to: CGPoint(x: near, y: near))
                    path.addLine(to: CGPoint(x: far, y: far))
                    path.move(to: CGPoint(x: far, y: near))
                    path.addLine(to: CGPoint(x: near, y: far))
                }
                .stroke(style: StrokeStyle(lineWidth: lineWidth, lineCap: .round))
            }
            Circle().strokeBorder(lineWidth: lineWidth)
        }
        .foregroundStyle(Theme.inkSecondary)
        .frame(width: side, height: side)
        .accessibilityHidden(true)
    }
}

private struct FailedDiamond: View {
    let side: CGFloat

    var body: some View {
        // A square on its point, its corners reaching just past the frame.
        // Its area is close to the dot's, so neither mark looks heavier.
        let edge = side * 9 / 11
        RoundedRectangle(cornerRadius: edge * 0.16, style: .continuous)
            .rotation(.degrees(45))
            .fill(Signal.failed.mark)
            .frame(width: edge, height: edge)
    }
}

enum ReduceMotionOverrideKey: EnvironmentKey {
    static let defaultValue: Bool? = nil
}

enum SteadyCursorOverrideKey: EnvironmentKey {
    static let defaultValue: Bool? = nil
}

/// Reports whether a repeating animation is active, because SwiftUI pure-Shape
/// animations run in RenderBox rather than attaching CAAnimation keys to CALayer.
struct MotionAnimationActive: PreferenceKey {
    static let defaultValue = false

    static func reduce(value: inout Bool, nextValue: () -> Bool) {
        value = value || nextValue()
    }
}

extension EnvironmentValues {
    /// Internal test seam because `accessibilityReduceMotion` is read-only.
    var reduceMotionOverride: Bool? {
        get { self[ReduceMotionOverrideKey.self] }
        set { self[ReduceMotionOverrideKey.self] = newValue }
    }

    /// Internal test seam so cursor-blink tests do not depend on simulator settings.
    var steadyCursorOverride: Bool? {
        get { self[SteadyCursorOverrideKey.self] }
        set { self[SteadyCursorOverrideKey.self] = newValue }
    }
}

/// The app's heartbeat: a short arc turning on a faint track.
///
/// Each ring seeds its starting angle from the wall clock on appear, then
/// turns continuously on the render server so rings stay in step without
/// waking SwiftUI every frame. Under Reduce Motion the arc rests at twelve
/// o'clock: still, and still an open ring.
private struct WorkingRing: View {
    let side: CGFloat

    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @Environment(\.reduceMotionOverride) private var reduceMotionOverride
    @Environment(\.scenePhase) private var scenePhase
    @State private var startTurn: Double = 0
    @State private var isSpinning = false

    private static let secondsPerTurn: TimeInterval = 2.4
    private static let arc: CGFloat = 0.3

    var body: some View {
        let isReduced = reduceMotionOverride ?? reduceMotion
        let lineWidth = side * 1.8 / 11
        let shouldSpin = !isReduced && scenePhase == .active
        let isActive = isSpinning && shouldSpin
        ZStack {
            Circle()
                .strokeBorder(Signal.working.mark.opacity(0.3), lineWidth: lineWidth)
            Circle()
                .inset(by: lineWidth / 2)
                .trim(from: 0, to: Self.arc)
                .stroke(Signal.working.mark, style: StrokeStyle(lineWidth: lineWidth, lineCap: .round))
                .rotationEffect(.degrees(isReduced ? -90 : 360 * startTurn - 90))
                .transaction { $0.animation = nil }
                .rotationEffect(.degrees(isActive ? 360 : 0))
                .animation(
                    isActive
                        ? .linear(duration: Self.secondsPerTurn).repeatForever(autoreverses: false)
                        : nil,
                    value: isActive
                )
        }
        .onAppear {
            if shouldSpin {
                startTurn = Self.turn(at: .now)
            }
        }
        .preference(key: MotionAnimationActive.self, value: isActive)
        .onDisappear {
            isSpinning = false
        }
        .task(id: shouldSpin) {
            guard !Task.isCancelled, shouldSpin else {
                isSpinning = false
                return
            }
            startTurn = Self.turn(at: .now)
            isSpinning = true
        }
    }

    private static func turn(at date: Date) -> Double {
        let remainder = (date.timeIntervalSinceReferenceDate / secondsPerTurn).truncatingRemainder(dividingBy: 1)
        return remainder < 0 ? remainder + 1 : remainder
    }
}
