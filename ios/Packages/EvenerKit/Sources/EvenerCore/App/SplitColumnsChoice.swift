import CoreGraphics

/// What the shell's split view shows when it is not collapsed to one column.
public enum SplitColumns: Hashable, Sendable {
    /// The Board beside the conversation.
    case boardAndConversation
    /// The conversation alone, the Board out of its way.
    case conversationOnly
}

/// Decides which columns the shell's split view shows, from the window's
/// horizontal size class and its own width, never from a device or a pose.
///
/// With nothing selected the Board shows, since a hidden Board would leave
/// an empty window. With a session selected, a window wide enough for two
/// shows both, and a narrower one shows the conversation alone. The person
/// can collapse the Board themselves while the window is wide; that holds
/// until the window changes shape or the selection changes.
///
/// While a window changes shape the split view reports the columns it is
/// passing through, such as the one column it showed collapsed when a fold
/// opens. Until the shell calls `settled()` those reports are the system's,
/// not the person's, and are ignored.
public struct SplitColumnsChoice: Hashable, Sendable {
    /// The narrowest window with room for both columns side by side: the
    /// width from which a pairing screen divides in two as well.
    public static let widthForBoth: CGFloat = 700

    /// Whether the window has room for both columns; nil until measured.
    public private(set) var roomy: Bool?
    /// Columns the person chose in this shape of window, if they did.
    public private(set) var personChoice: SplitColumns?
    /// The window changed shape and the split view has not settled into it.
    public private(set) var settling = false

    public init() {}

    /// The columns to show; nil leaves an unmeasured window to the system.
    public func columns(hasSelection: Bool) -> SplitColumns? {
        guard hasSelection else { return .boardAndConversation }
        guard let roomy else { return nil }
        guard roomy else { return .conversationOnly }
        return personChoice ?? .boardAndConversation
    }

    /// The window's horizontal size class and width, as measured now. A
    /// changed shape forgets the person's choice and starts settling.
    public mutating func measured(regularWidth: Bool, width: CGFloat) {
        let next = regularWidth && width >= Self.widthForBoth
        guard next != roomy else { return }
        if roomy != nil { settling = true }
        roomy = next
        personChoice = nil
    }

    /// The split view has had its moment to take the window's new shape.
    public mutating func settled() {
        settling = false
    }

    /// Another session, or none, was selected.
    public mutating func selectionChanged() {
        personChoice = nil
    }

    /// The split view reports showing `columns`, as it does when the person
    /// collapses or brings back the Board. Only a settled, wide window with
    /// a session selected takes it as the person's choice.
    public mutating func splitViewShows(_ columns: SplitColumns, hasSelection: Bool) {
        guard hasSelection, roomy == true, !settling else { return }
        personChoice = columns == .boardAndConversation ? nil : columns
    }
}
