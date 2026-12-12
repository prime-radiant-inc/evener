/// Whether the person lets Evener notify them, as the system says.
public enum NotificationPermission: Sendable {
    /// They have not been asked yet.
    case undetermined
    case allowed
    /// They said no, here or in the system's settings for the app.
    case denied
}

/// The system's notifications, as the app model uses them: the one outer
/// boundary of notifying, so the app model stays testable without them.
///
/// Posting, withdrawing and badging are requests the system carries out in
/// the order they were made.
@MainActor
public protocol SessionNotifications: AnyObject {
    /// Called with where a notification leads when the person opens it. A
    /// notification opened before this is set is handed over when it is.
    var opened: (@MainActor (SessionEventTarget) -> Void)? { get set }
    func permission() async -> NotificationPermission
    /// Shows the system's prompt when the person has not been asked, and
    /// returns what they decided.
    func requestPermission() async -> NotificationPermission
    func post(_ event: SessionEvent)
    /// Removes these events' notifications, shown or still to be shown.
    func withdraw(_ ids: [String])
    /// The identities of the notifications on show.
    func delivered() async -> [String]
    func setBadge(_ count: Int)
    /// Returns once every post and withdrawal asked for so far has reached
    /// the system, so an app about to be suspended leaves none half-made.
    func flush() async
}
