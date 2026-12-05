import CoreGraphics

/// Where a conversation puts its dock: the liveness line, the queue, the
/// approval, the question and the composer.
///
/// It is decided from the conversation's own size and from where the system
/// says the device is folded now, never from a device model, an orientation
/// or a hinge angle.
public enum ConversationArrangement: Hashable, Sendable {
    /// The dock floats in a bar at the conversation's bottom edge.
    case bar
    /// The device is folded across the conversation, as a laptop is: the
    /// transcript takes the first `transcriptHeight` points, the fold takes
    /// `gap`, and the dock starts below it. Reading on the upright half,
    /// typing on the flat one.
    case belowFold(transcriptHeight: CGFloat, gap: CGFloat)

    /// The least of a transcript worth showing above a fold.
    static let leastTranscript: CGFloat = 160
    /// The least room below a fold that holds a one-line composer.
    static let leastDock: CGFloat = 56

    /// - Parameters:
    ///   - size: The conversation's size.
    ///   - folds: Where the device is folded now, as frames in the
    ///     conversation's own space
    ///     (`GeometryProxy.reservedRegions(kind: .division)`).
    public init(size: CGSize, folds: [CGRect]) {
        for fold in folds where fold.width > fold.height {
            // The fold has to cross the conversation from side to side, with
            // room for a transcript above it and a composer below.
            guard fold.minX <= 0, fold.maxX >= size.width else { continue }
            guard fold.minY >= Self.leastTranscript, size.height - fold.maxY >= Self.leastDock else { continue }
            self = .belowFold(transcriptHeight: fold.minY, gap: fold.height)
            return
        }
        self = .bar
    }
}
