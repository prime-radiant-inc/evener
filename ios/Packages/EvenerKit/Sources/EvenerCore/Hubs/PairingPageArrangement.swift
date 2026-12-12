import CoreGraphics

/// How a pairing screen divides the window it is given between what there is
/// to read and what there is to do.
///
/// It is decided from the window's own size and from where the system says
/// the device folds, never from a device model or an orientation.
public enum PairingPageArrangement: Equatable, Sendable {
    /// One column: reading above, actions below.
    case stacked
    /// Side by side: the reading is `first` wide, then `gap`, then the actions.
    case columns(first: CGFloat, gap: CGFloat)
    /// One above the other: the reading is `first` high, then `gap`, then
    /// the actions.
    case rows(first: CGFloat, gap: CGFloat)

    /// The narrowest window that is divided in two without a fold to divide it.
    static let wideWidth: CGFloat = 700
    /// The least space between two columns.
    static let gutter: CGFloat = 24
    /// A fold nearer than this to an edge leaves too little on that side to
    /// hold half a screen, so the window is not divided along it.
    static let narrowestPane: CGFloat = 220

    /// - Parameters:
    ///   - size: The window's size.
    ///   - folds: Where the device is folded now, as frames in the window's
    ///     own space.
    ///   - creases: Everywhere the device can fold, folded or lying flat, in
    ///     the same space.
    public init(size: CGSize, folds: [CGRect], creases: [CGRect]) {
        // Nothing may lie across a fold, whichever way it runs.
        if let divided = folds.lazy.compactMap({ Self.divided(size, along: $0) }).first {
            self = divided
            return
        }
        guard size.width >= Self.wideWidth else {
            self = .stacked
            return
        }
        // A device lying flat still has its crease. Parting the columns
        // there means that folding the device moves nothing.
        for crease in creases {
            if case .columns(let first, let gap)? = Self.divided(size, along: crease) {
                self = .columns(first: first, gap: max(gap, Self.gutter))
                return
            }
        }
        self = .columns(first: (size.width - Self.gutter) / 2, gap: Self.gutter)
    }

    /// The arrangement that keeps both panes clear of a fold, or nil when the
    /// fold does not cross the window with room on both sides.
    private static func divided(_ size: CGSize, along fold: CGRect) -> PairingPageArrangement? {
        if fold.height >= fold.width {
            guard fold.minX >= narrowestPane, size.width - fold.maxX >= narrowestPane else { return nil }
            return .columns(first: fold.minX, gap: fold.width)
        }
        guard fold.minY >= narrowestPane, size.height - fold.maxY >= narrowestPane else { return nil }
        return .rows(first: fold.minY, gap: fold.height)
    }
}
