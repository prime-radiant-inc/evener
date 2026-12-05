import Foundation

/// Turns activity counts into the levels a pulse trace draws.
///
/// The hub reports a session's activity as counts per interval, oldest first
/// (`SessionActivity.minutes` from `evener/activity/read`). A trace draws one
/// tick per level, where a level runs from 0 (nothing happened) to 1 (as busy
/// as the scale goes).
///
/// The scale is fixed rather than relative to a session's own peak, so two
/// traces on the same screen compare and a trickle never looks like a flood.
/// It is the scale `mobile-native/src/board/pulse.ts` uses.
public enum PulseLevels {
    /// The count at which a tick reaches full height.
    public static let fullScaleEvents = 64

    /// The level for one interval's count: 0 for none, rising logarithmically
    /// to 1 at `fullScaleEvents`, and 1 for anything busier.
    public static func level(forEvents events: Int) -> Double {
        guard events > 0 else { return 0 }
        return min(1, log2(1 + Double(events)) / log2(1 + Double(fullScaleEvents)))
    }

    /// The newest `ticks` counts as levels, oldest first.
    ///
    /// The result is always exactly `ticks` long, so a trace keeps its width
    /// while a session's history fills in: a short history is padded with
    /// zeros on the old side, and a long one loses its oldest counts.
    public static func levels(forCounts counts: [Int], ticks: Int) -> [Double] {
        guard ticks > 0 else { return [] }
        let recent = counts.suffix(ticks)
        return Array(repeating: 0, count: ticks - recent.count) + recent.map(level(forEvents:))
    }
}
