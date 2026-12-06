import SwiftUI

/// The mark that says what an agent is doing: an amber dot when it needs the
/// person, a turning green ring while it works, a red diamond when it failed.
/// An idle session has no mark.
///
/// Each mark has its own shape, so the three read apart without color: a
/// solid dot, an open ring, a diamond.
public struct StatusMark: View {
    // A mark sits in the narrow space ahead of a row's text, so it grows
    // with the text only until it would crowd that space.
    @ScaledMetric(relativeTo: .body) private var scaledSide: CGFloat = 13
    private static let largestSide: CGFloat = 20

    private let signal: Signal

    public init(_ signal: Signal) {
        self.signal = signal
    }

    public var body: some View {
        let side = min(scaledSide, Self.largestSide)
        Group {
            switch signal {
            case .needsYou: NeedsYouDot(side: side)
            case .working: WorkingRing(side: side)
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
        case .failed: LocalizedStringResource("Failed", comment: "Status mark: the session failed.")
        }
    }
}

/// The dot on a session with a reply the person has not seen. It is ink, and
/// smaller than the amber dot, so the two are not mistaken for each other.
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

private struct NeedsYouDot: View {
    let side: CGFloat

    var body: some View {
        Circle()
            .fill(Signal.needsYou.mark)
            .overlay { Circle().strokeBorder(Signal.needsYouRim, lineWidth: side * 0.07) }
            .padding(side * 0.115)
    }
}

private struct FailedDiamond: View {
    let side: CGFloat

    var body: some View {
        // A square on its point whose diagonal nearly fills the frame. Its
        // area matches the dot's, so neither mark looks heavier.
        let edge = side * 0.68
        RoundedRectangle(cornerRadius: edge * 0.16, style: .continuous)
            .rotation(.degrees(45))
            .fill(Signal.failed.mark)
            .frame(width: edge, height: edge)
    }
}

/// The app's heartbeat: a short arc turning on a faint track.
///
/// The angle comes from the clock, not from when the view appeared, so every
/// ring on screen turns in step and a ring scrolled back into view is where
/// it would have been. Under Reduce Motion the arc rests at twelve o'clock:
/// still, and still an open ring.
private struct WorkingRing: View {
    let side: CGFloat

    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private static let secondsPerTurn: TimeInterval = 2.4
    private static let arc: CGFloat = 0.3
    // The arc's tip moves a fraction of a point per frame at this rate, so
    // the higher refresh rates would buy nothing.
    private static let frameInterval: TimeInterval = 1.0 / 60

    var body: some View {
        let lineWidth = side * 0.155
        TimelineView(.animation(minimumInterval: Self.frameInterval, paused: reduceMotion)) { timeline in
            let turn = reduceMotion ? 0 : Self.turn(at: timeline.date)
            ZStack {
                Circle()
                    .strokeBorder(Signal.working.mark.opacity(0.3), lineWidth: lineWidth)
                Circle()
                    .inset(by: lineWidth / 2)
                    .trim(from: 0, to: Self.arc)
                    .stroke(Signal.working.mark, style: StrokeStyle(lineWidth: lineWidth, lineCap: .round))
                    .rotationEffect(.degrees(360 * turn - 90))
            }
        }
    }

    private static func turn(at date: Date) -> Double {
        (date.timeIntervalSinceReferenceDate / secondsPerTurn).truncatingRemainder(dividingBy: 1)
    }
}
