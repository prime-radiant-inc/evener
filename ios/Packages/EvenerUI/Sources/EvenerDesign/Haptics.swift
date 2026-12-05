import SwiftUI

/// The two moments the app marks with a haptic. Nothing else taps.
public enum HapticMoment: Sendable {
    /// The person resolved a Needs-you card. A light tap.
    case cardResolved
    /// A session started needing the person. A firmer tap.
    case needsYou

    fileprivate var feedback: SensoryFeedback {
        switch self {
        case .cardResolved: .impact(weight: .light)
        case .needsYou: .impact(weight: .medium)
        }
    }
}

extension View {
    /// Plays the haptic for `moment` each time `trigger` changes.
    ///
    /// Pass `isEnabled: false` to stay silent, for the person who has turned
    /// alert haptics off.
    public func haptic<Trigger: Equatable>(
        _ moment: HapticMoment,
        trigger: Trigger,
        isEnabled: Bool = true
    ) -> some View {
        sensoryFeedback(trigger: trigger) { _, _ in
            isEnabled ? moment.feedback : nil
        }
    }
}
