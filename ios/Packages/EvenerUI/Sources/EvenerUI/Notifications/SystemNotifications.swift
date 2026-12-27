import EvenerCore
import Foundation
import UserNotifications

/// The system's notification center, as the app model's
/// `SessionNotifications`: it posts an event's notification, withdraws it,
/// keeps the icon's badge, and hands back the session a tapped notification
/// names.
///
/// It is the center's delegate, so it must exist before the app finishes
/// launching: a tap that launches the app is delivered then, before the app
/// model exists, and is held until the model takes it.
@MainActor
public final class SystemNotifications: NSObject, SessionNotifications, UNUserNotificationCenterDelegate {
    private let center: UNUserNotificationCenter
    /// The last request made of the center; each waits for the one before,
    /// so a withdrawal never overtakes the post it withdraws.
    private var work: Task<Void, Never>?
    /// Where the center's removals run. Removing pending requests holds its
    /// thread until the system answers, which can take any length of time, so
    /// it keeps off the main thread and off the few threads Swift's tasks
    /// share.
    private let removals = DispatchQueue(label: "SystemNotifications.removals")
    /// A notification opened before anyone took it.
    private var unclaimed: SessionEventTarget?

    public var opened: (@MainActor (SessionEventTarget) -> Void)? {
        didSet {
            guard let opened, let target = unclaimed else { return }
            unclaimed = nil
            opened(target)
        }
    }

    public init(center: UNUserNotificationCenter) {
        self.center = center
        super.init()
        center.delegate = self
        center.setNotificationCategories(Set(SessionEventKind.allCases.map { kind in
            UNNotificationCategory(
                identifier: kind.category, actions: [], intentIdentifiers: [],
                hiddenPreviewsBodyPlaceholder: kind.hiddenPreview, options: [])
        }))
    }

    public func permission() async -> NotificationPermission {
        NotificationPermission(await center.notificationSettings().authorizationStatus)
    }

    public func requestPermission() async -> NotificationPermission {
        // A refusal, or an error, leaves the answer to the settings read.
        _ = try? await center.requestAuthorization(options: [.alert, .sound, .badge])
        return await permission()
    }

    public func post(_ event: SessionEvent) {
        let content = UNMutableNotificationContent()
        content.title = event.notificationTitle
        content.body = event.notificationBody
        content.threadIdentifier = event.identity.thread
        content.categoryIdentifier = event.kind.category
        content.userInfo = event.target.userInfo
        content.sound = .default
        let request = UNNotificationRequest(identifier: event.id, content: content, trigger: nil)
        enqueue { center in try? await center.add(request) }
    }

    public func withdraw(_ ids: [String]) {
        enqueue { [removals] center in
            // The center is documented for use from any thread at any time but
            // is not marked Sendable.
            nonisolated(unsafe) let center = center
            await withCheckedContinuation { done in
                removals.async {
                    center.removePendingNotificationRequests(withIdentifiers: ids)
                    center.removeDeliveredNotifications(withIdentifiers: ids)
                    done.resume()
                }
            }
        }
    }

    public func delivered() async -> [String] {
        await work?.value
        return await center.deliveredNotifications().map(\.request.identifier)
    }

    public func flush() async {
        await work?.value
    }

    public func setBadge(_ count: Int) {
        // Not one of the ordered requests: the center may never answer a
        // badge change, and nothing waits on one.
        center.setBadgeCount(count, withCompletionHandler: nil)
    }

    private func enqueue(_ request: @escaping @MainActor (UNUserNotificationCenter) async -> Void) {
        let previous = work
        work = Task { [center] in
            await previous?.value
            await request(center)
        }
    }

    private func received(_ target: SessionEventTarget) {
        if let opened { opened(target) } else { unclaimed = target }
    }

    // MARK: UNUserNotificationCenterDelegate

    /// The app posts only while it is not active, yet iOS asks here when
    /// the app is still on screen under Control Center or the app switcher:
    /// a notification it posted is meant to be seen.
    public nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, willPresent notification: UNNotification
    ) async -> UNNotificationPresentationOptions {
        [.banner, .list, .sound]
    }

    /// UIKit requires the completion on the main thread: the async form of
    /// this method completes elsewhere, and UIKit aborts the app.
    public nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping @Sendable () -> Void
    ) {
        let target = response.actionIdentifier == UNNotificationDefaultActionIdentifier
            ? SessionEventTarget(userInfo: response.notification.request.content.userInfo) : nil
        Task { @MainActor in
            if let target { received(target) }
            completionHandler()
        }
    }
}

extension NotificationPermission {
    init(_ status: UNAuthorizationStatus) {
        switch status {
        case .notDetermined: self = .undetermined
        case .denied: self = .denied
        case .authorized, .provisional, .ephemeral: self = .allowed
        @unknown default: self = .denied
        }
    }
}

extension SessionEventKind {
    var category: String { "evener.\(rawValue)" }

    /// What a locked phone that hides previews shows in place of the body.
    fileprivate var hiddenPreview: String {
        switch self {
        case .needsYou:
            String(localized: "A session needs you", comment: "A notification's text when the phone hides previews.")
        case .failed:
            String(localized: "A session failed", comment: "A notification's text when the phone hides previews.")
        case .stopped:
            String(localized: "A session stopped", comment: "A notification's text when the phone hides previews.")
        }
    }
}

extension SessionEvent {
    /// The session's name, or what stands in for one it does not have.
    var notificationTitle: String {
        title.isEmpty ? String(localized: StateWords.untitled) : title
    }

    /// Why the session is worth a look, as the Board says it.
    var notificationBody: String {
        let detail = detail.map(Self.plain)
        switch state {
        case .question:
            return detail ?? String(localized: StateWords.question)
        case .awaitingAnswer:
            return detail ?? String(localized: StateWords.awaitingAnswer)
        case .approval:
            guard let detail else { return String(localized: StateWords.approval) }
            return String(
                localized: "Waiting for approval: \(detail)",
                comment: "Why a session needs the person. The placeholder is the path or command it wants approved.")
        case .failed:
            return detail ?? String(localized: StateWords.failed)
        case .warning:
            return String(localized: StateWords.warning)
        case .restartNeeded:
            return String(localized: StateWords.restartNeeded)
        case .idle, .working, .waiting, .shutDown:
            return detail ?? String(localized: StateWords.stopped)
        }
    }

    /// Inline Markdown, such as an agent's message, as the words it sets.
    private static func plain(_ markdown: String) -> String {
        let options = AttributedString.MarkdownParsingOptions(interpretedSyntax: .inlineOnlyPreservingWhitespace)
        guard let attributed = try? AttributedString(markdown: markdown, options: options) else { return markdown }
        return String(attributed.characters)
    }
}
