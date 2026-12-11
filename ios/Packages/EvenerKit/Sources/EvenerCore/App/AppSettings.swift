import Foundation
import Observation

public enum AppAppearance: String, CaseIterable, Sendable { case system, light, dark }
public enum AppTextSize: String, CaseIterable, Sendable { case smallest, verySmall, smaller, system, larger, extraLarge }
public enum AppCodeSize: String, CaseIterable, Sendable { case smallest, verySmall, smaller, followText, larger, extraLarge }
public enum AppSpacing: String, CaseIterable, Sendable { case compact, comfortable }

/// The app's settings, kept between launches. They belong to the phone,
/// not to a hub, so switching hubs leaves them as they are.
@MainActor
@Observable
public final class AppSettings {
    private struct Stored: Codable, Equatable {
        var openAtUnread = true
        var alertHaptics = true
        var failureAlerts: Bool?
        /// `needsYouAlerts`, saved under this name.
        var questionAlerts: Bool?
        var stopAlerts: Bool?
        var notificationOfferDismissed: Bool?
        var holdAlerts: Bool?
        var enterToSend: Bool?
        var characterKeyShortcuts: Bool?
        var appearance: String?
        var textSize: String?
        var codeSize: String?
        var spacing: String?
        var verbosity: String?
        var transcriptOverride: TranscriptVerbosity?
    }

    private var stored: Stored
    @ObservationIgnored private let persistence: any Persistence
    private static let key = "app.settings"

    /// Missing or unrecognized reading choices use their individual defaults.
    public init(persistence: any Persistence) {
        self.persistence = persistence
        stored = (try? persistence.load(Stored.self, forKey: Self.key)) ?? Stored()
    }

    /// A conversation opens at the first finished reply the person has not
    /// seen, instead of at its live end.
    public var openAtUnread: Bool {
        get { stored.openAtUnread }
        set { change { $0.openAtUnread = newValue } }
    }

    /// A haptic accompanies the banner when another session starts needing
    /// the person.
    public var alertHaptics: Bool {
        get { stored.alertHaptics }
        set { change { $0.alertHaptics = newValue } }
    }

    /// The banner and the notification when a session's turn fails.
    public var failureAlerts: Bool {
        get { stored.failureAlerts ?? true }
        set { change { $0.failureAlerts = newValue } }
    }
    public var enterToSend: Bool {
        get { stored.enterToSend ?? false }
        set { change { $0.enterToSend = newValue } }
    }
    public var characterKeyShortcuts: Bool {
        get { stored.characterKeyShortcuts ?? true }
        set { change { $0.characterKeyShortcuts = newValue } }
    }
    /// The banner and the notification when a session newly needs the
    /// person: a question, an approval, an awaited reply, a warning or a
    /// restart.
    public var needsYouAlerts: Bool {
        get { stored.questionAlerts ?? true }
        set { change { $0.questionAlerts = newValue } }
    }
    /// The notification when a working session stops with a reply. Off
    /// unless the person turns it on: a turn that ends otherwise alerts
    /// nothing by default.
    public var stopAlerts: Bool {
        get { stored.stopAlerts ?? false }
        set { change { $0.stopAlerts = newValue } }
    }
    /// The person has answered or dismissed the Board's one offer to turn
    /// notifications on.
    public var notificationOfferDismissed: Bool {
        get { stored.notificationOfferDismissed ?? false }
        set { change { $0.notificationOfferDismissed = newValue } }
    }
    public var holdAlerts: Bool {
        get { stored.holdAlerts ?? true }
        set { change { $0.holdAlerts = newValue } }
    }

    func wantsAlert(for state: BoardState) -> Bool {
        switch state {
        case .failed: failureAlerts
        case .question, .approval, .awaitingAnswer, .warning, .restartNeeded: needsYouAlerts
        case .idle, .working, .waiting, .shutDown: false
        }
    }

    public func notifies(_ kind: SessionEventKind) -> Bool {
        switch kind {
        case .needsYou: needsYouAlerts
        case .failed: failureAlerts
        case .stopped: stopAlerts
        }
    }

    /// Whether any kind of notification is on.
    public var notifiesAny: Bool { SessionEventKind.allCases.contains(where: notifies) }

    public var appearance: AppAppearance {
        get { stored.appearance.flatMap(AppAppearance.init(rawValue:)) ?? .system }
        set { change { $0.appearance = newValue.rawValue } }
    }

    public var textSize: AppTextSize {
        get { stored.textSize.flatMap(AppTextSize.init(rawValue:)) ?? .system }
        set { change { $0.textSize = newValue.rawValue } }
    }

    public var codeSize: AppCodeSize {
        get { stored.codeSize.flatMap(AppCodeSize.init(rawValue:)) ?? .followText }
        set { change { $0.codeSize = newValue.rawValue } }
    }

    public var spacing: AppSpacing {
        get { stored.spacing.flatMap(AppSpacing.init(rawValue:)) ?? .comfortable }
        set { change { $0.spacing = newValue.rawValue } }
    }

    public var transcriptOverride: TranscriptVerbosity? {
        get { stored.transcriptOverride ?? stored.verbosity.flatMap { name in TranscriptVerbosity.allCases.first { $0.rawValue == name } } }
        set { change { $0.transcriptOverride = newValue; $0.verbosity = nil } }
    }

    private func change(_ body: (inout Stored) -> Void) {
        var next = stored
        body(&next)
        guard next != stored else { return }
        stored = next
        // A setting that cannot be saved still holds for this launch.
        try? persistence.save(next, forKey: Self.key)
    }
}
