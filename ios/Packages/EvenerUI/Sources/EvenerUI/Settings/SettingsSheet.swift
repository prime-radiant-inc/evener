import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// On-device preferences, the active hub and its host-scoped settings.
struct SettingsSheet: View {
    @Environment(AppModel.self) private var app
    @State private var showsShortcuts = false

    var body: some View {
        @Bindable var settings = app.settings
        NavigationStack {
            PaperForm {
                Section {
                    NavigationLink {
                        HubsList(hubs: app.hubs, flow: app.pairing)
                    } label: {
                        LabeledContent {
                            if app.hubs.hubs.count > 1 { Text(app.hubs.hubs.count, format: .number) }
                        } label: {
                            Label("Hubs", systemImage: "network")
                        }
                    }
                    .accessibilityIdentifier("settings.hubs")
                    NavigationLink {
                        AppearanceView()
                    } label: {
                        Label("Appearance", systemImage: "textformat.size")
                    }
                    .accessibilityIdentifier("settings.appearance")
                    NavigationLink {
                        KeyboardSettings()
                    } label: { Label("Keyboard shortcuts", systemImage: "keyboard") }
                    .accessibilityIdentifier("settings.keyboard")
                    NavigationLink {
                        TranscriptDisplaySettings(settings: settings, store: app.hub?.transcriptDisplay)
                    } label: {
                        LabeledContent {
                            Text((app.hub?.transcriptDisplay.effective ?? settings.transcriptOverride ?? .intent).displayName)
                        } label: {
                            Label("Transcript verbosity", systemImage: "text.justify.left")
                        }
                    }
                    .accessibilityIdentifier("settings.verbosity")
                    SettingToggle(isOn: $settings.openAtUnread, identifier: "settings.openAtUnread") {
                        Text("Open at unread", comment: "Setting: a conversation opens at the first reply not yet seen.")
                    } explanation: {
                        Text("A conversation opens at the first reply you haven't seen rather than at the latest message.",
                             comment: "What the Open at unread setting does.")
                    }
                    NavigationLink {
                        NotificationSettings(app: app)
                    } label: { Label("Notifications", systemImage: "bell") }
                    .accessibilityIdentifier("settings.notifications")
                }
                // A row's glyph is never the accent: indigo is for what acts.
                .listItemTint(Theme.inkTertiary)
                if let hub = app.hub {
                    CurrentHubSection(app: app, hub: hub)
                    DownloadedHistorySection(hub: hub)
                }
                AboutSection()
            }
            .navigationTitle(Text("Settings", comment: "Title of the Settings sheet."))
            .toolbarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Close", systemImage: "xmark") { app.router.dismissSheet() }
                    .accessibilityIdentifier("sheet.settings.done")
                    .cancelShortcut(.closeSettings, in: app.hub?.keyboardShortcuts)
                }
            }
        }
        .accessibilityIdentifier("sheet.settings")
        .shortcutCommands(showsShortcuts ? [:] : [.closeSettings: { app.router.dismissSheet() },
                                                 .shortcuts: { showsShortcuts = true }])
        .sheet(isPresented: $showsShortcuts) { KeyboardShortcutSheet() }
    }
}

/// What Evener tells the person about, and how: one switch per kind of
/// event, for the notification and, while the app is open, the banner.
private struct NotificationSettings: View {
    let app: AppModel

    var body: some View {
        @Bindable var settings = app.settings
        PaperForm {
            Section {
                NotificationPermissionRow(app: app)
                kindToggle(.needsYou, "settings.needsYouAlerts") {
                    Text("When a session needs you", comment: "Setting: notify when a session asks, waits for approval or a reply.")
                }
                kindToggle(.failed, "settings.failureAlerts") {
                    Text("When a session fails", comment: "Setting: notify when a session's turn fails.")
                }
                kindToggle(.stopped, "settings.stopAlerts") {
                    Text("When a session stops", comment: "Setting: notify when a working session finishes its turn.")
                }
            } footer: {
                VStack(alignment: .leading, spacing: 8) {
                    Text(
                        "Notifications arrive when iOS next lets Evener check, which can be a while after the app has been closed.",
                        comment: "How promptly notifications arrive, under the notification settings.")
                        .settingsCaption()
                    BackgroundRefreshNotice()
                }
            }
            Section {
                SettingToggle(isOn: $settings.holdAlerts, identifier: "settings.holdAlerts") {
                    Text("Hold banners while reading or typing")
                } explanation: {
                    Text("Banners wait until you leave the document or finish editing.")
                }
                Toggle("Banner haptics", isOn: $settings.alertHaptics)
                    .accessibilityIdentifier("settings.alertHaptics")
            } footer: {
                Text("While Evener is open, a banner shows instead of a notification.",
                     comment: "Under the banner settings: what replaces a notification while the app is open.")
                    .settingsCaption()
            }
        }
        .tint(Theme.accentFill)
        .navigationTitle(Text("Notifications", comment: "Title of the notification settings."))
    }

    private func kindToggle(_ kind: SessionEventKind, _ identifier: String, title: () -> Text) -> some View {
        Toggle(isOn: Binding(get: { app.settings.notifies(kind) }, set: { app.setNotifies(kind, $0) })) { title() }
            .accessibilityIdentifier(identifier)
    }
}

/// Whether iOS lets Evener notify, when it does not: a way to ask while
/// the person has not been asked, and the way to iOS Settings once they
/// said no. Allowed says nothing.
private struct NotificationPermissionRow: View {
    let app: AppModel
    @Environment(\.openURL) private var openURL

    var body: some View {
        switch app.notificationPermission {
        case .undetermined:
            Button {
                app.requestNotificationPermission()
            } label: {
                Label {
                    Text("Allow notifications", comment: "Settings button that asks iOS to allow Evener's notifications.")
                } icon: {
                    Image(systemName: "bell.badge")
                }
            }
            .accessibilityIdentifier("settings.notifications.allow")
        case .denied:
            VStack(alignment: .leading, spacing: 8) {
                Text("Notifications are turned off for Evener in iOS Settings.",
                     comment: "Settings: the person denied Evener's notifications.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("settings.notifications.denied")
                Button {
                    if let url = URL(string: UIApplication.openNotificationSettingsURLString) { openURL(url) }
                } label: {
                    Text("Open iOS Settings", comment: "Settings button that opens Evener's notification settings in iOS.")
                }
                .accessibilityIdentifier("settings.notifications.openSystemSettings")
            }
            .padding(.vertical, 4)
        case .allowed, nil:
            EmptyView()
        }
    }
}

/// Says so when iOS will not let Evener check in the background, which
/// leaves notifications to the times Evener is open. Says nothing otherwise.
private struct BackgroundRefreshNotice: View {
    @State private var status = UIApplication.shared.backgroundRefreshStatus
    @State private var lowPower = ProcessInfo.processInfo.isLowPowerModeEnabled
    @Environment(\.openURL) private var openURL

    var body: some View {
        Group {
            if lowPower {
                Text("Low Power Mode turns off Background App Refresh, so notifications arrive only while Evener is open.",
                     comment: "Under the notification settings, while Low Power Mode is on.")
                    .settingsCaption()
                    .accessibilityIdentifier("settings.notifications.backgroundRefreshOff")
            } else if status != .available {
                Text("Background App Refresh is off for Evener, so notifications arrive only while Evener is open.",
                     comment: "Under the notification settings, when iOS will not run Evener in the background.")
                    .settingsCaption()
                    .accessibilityIdentifier("settings.notifications.backgroundRefreshOff")
                // Someone else, such as a parent, controls a restricted
                // setting; there is nothing for this person to open.
                if status == .denied {
                    Button {
                        if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                    } label: {
                        Text("Open iOS Settings", comment: "Settings button that opens Evener's settings in iOS, where Background App Refresh is.")
                    }
                    .accessibilityIdentifier("settings.notifications.openRefreshSettings")
                }
            }
        }
        .task {
            for await _ in NotificationCenter.default.notifications(named: UIApplication.backgroundRefreshStatusDidChangeNotification) {
                status = UIApplication.shared.backgroundRefreshStatus
            }
        }
        .task {
            for await _ in NotificationCenter.default.notifications(named: .NSProcessInfoPowerStateDidChange) {
                lowPower = ProcessInfo.processInfo.isLowPowerModeEnabled
            }
        }
    }
}

private struct DownloadedHistorySection: View {
    let hub: HubScope
    @State private var confirming = false
    @State private var cleared = false
    @State private var operation = SettingsOperation()

    var body: some View {
        Section {
            Button("Clear downloaded history", systemImage: "trash", role: .destructive) { confirming = true }
                .disabled(operation.busy)
                .accessibilityIdentifier("settings.storage.clear")
                .confirmationDialog("Clear downloaded history?", isPresented: $confirming, titleVisibility: .visible) {
                    Button("Clear downloads", role: .destructive) {
                        Task {
                            cleared = false
                            await operation.perform {
                                try await hub.clearDownloadedHistory()
                                cleared = true
                            }
                        }
                    }
                    .accessibilityIdentifier("settings.storage.confirmClear")
                } message: {
                    Text("You’ll need a connection to download these conversations again.")
                }
            if operation.busy {
                ProgressView("Clearing downloads")
            } else if operation.error != nil {
                SettingsStatus(operation: operation)
            } else if cleared {
                Label("Downloaded history cleared", systemImage: "checkmark")
                    .foregroundStyle(Theme.inkSecondary)
                    .accessibilityIdentifier("settings.storage.cleared")
            }
        } header: {
            Text("Storage").settingsCaption()
        } footer: {
            if hub.isDemo {
                Text("Clears the demo’s downloaded conversations until you open one or return to Evener.").settingsCaption()
            } else {
                Text("Removes this iPhone’s copies of conversations from all paired hubs. Your drafts and queued messages stay here. A conversation downloads again when you open it, and Board sessions download again the next time you return to Evener.")
                    .settingsCaption()
            }
        }
    }
}

/// A switch with a title and one plain sentence under it that says what it
/// does.
private struct SettingToggle<Title: View, Explanation: View>: View {
    @Binding var isOn: Bool
    let identifier: String
    let title: Title
    let explanation: Explanation

    init(
        isOn: Binding<Bool>, identifier: String, @ViewBuilder title: () -> Title,
        @ViewBuilder explanation: () -> Explanation
    ) {
        _isOn = isOn
        self.identifier = identifier
        self.title = title()
        self.explanation = explanation()
    }

    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    var body: some View {
        // At the accessibility sizes the switch moves under its words, so
        // the sentence keeps the row's whole width.
        if dynamicTypeSize.isAccessibilitySize {
            VStack(alignment: .leading, spacing: 10) {
                words
                    .accessibilityHidden(true)
                toggle
                    .labelsHidden()
            }
            .padding(.vertical, 4)
        } else {
            toggle
        }
    }

    private var toggle: some View {
        Toggle(isOn: $isOn) { words }
            .toggleStyle(.switch)
            .tint(Theme.accentFill)
            .accessibilityIdentifier(identifier)
    }

    private var words: some View {
        VStack(alignment: .leading, spacing: 3) {
            title
                .textStyle(.message)
                .foregroundStyle(Theme.ink)
            explanation
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .fixedSize(horizontal: false, vertical: true)
        }
        .padding(.vertical, 4)
    }
}

// MARK: Hubs


/// Configuration and connection details for the selected hub.
private struct CurrentHubSection: View {
    let app: AppModel
    let hub: HubScope

    var body: some View {
        Section {
            ActiveHubRow(name: app.hubName ?? hub.hub.name, reach: hub.reach)
            NavigationLink {
                AdministrationView(hub: hub)
            } label: {
                Label("Manage hub", systemImage: "server.rack")
            }
            .accessibilityIdentifier("settings.administration")
            NavigationLink {
                PairClientView(hub: hub).id(hub.hub.id)
            } label: {
                Label("Pair another client", systemImage: "qrcode")
            }
            .accessibilityIdentifier("settings.pairClient")
            if hub.isDemo {
                Text("The demo hub runs inside this app, with sessions made up to show what Evener does.",
                     comment: "Explains the demo hub in Settings.")
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
                    .fixedSize(horizontal: false, vertical: true)
            } else {
                HubFact(
                    Text("Address", comment: "Label of the hub's address in Settings."),
                    value: hub.hub.origin.serialized)
                    .accessibilityIdentifier("settings.hub.address")
            }
            if let version = hub.session.initializeResult?.serverInfo.version, !version.isEmpty {
                HubFact(
                    Text("Version", comment: "Label of the version of Evener the hub runs, in Settings."),
                    value: version)
                    .accessibilityIdentifier("settings.hub.version")
            }
            if app.isExploringDemo {
                Button {
                    app.router.dismissSheet()
                    app.leaveDemo()
                } label: {
                    Text("Leave the demo", comment: "Settings button that ends the demo.")
                        .textStyle(.message)
                        .foregroundStyle(Theme.ink)
                }
                .accessibilityIdentifier("settings.leaveDemo")
            }
        } header: {
            Text("Current hub", comment: "Settings for the hub this iPhone is using.")
                .settingsCaption()
        }
        .listItemTint(Theme.inkTertiary)
    }
}

/// The hub's name, and under it how the app stands with it, in words.
private struct ActiveHubRow: View {
    let name: String
    let reach: HubReach

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            Text(verbatim: name)
                .textStyle(.sectionTitle)
                .foregroundStyle(Theme.ink)
            reach.words
                .textStyle(.supporting)
                .foregroundStyle(Theme.inkSecondary)
                .fixedSize(horizontal: false, vertical: true)
                .accessibilityIdentifier("settings.hub.reach")
        }
        .padding(.vertical, 4)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("settings.hub")
    }
}

/// A fact about the hub: its label, and the value in SF Mono, which the
/// person can select and copy. At large text sizes the value moves under
/// its label instead of being cut short.
private struct HubFact: View {
    let label: Text
    let value: String

    init(_ label: Text, value: String) {
        self.label = label
        self.value = value
    }

    var body: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .firstTextBaseline, spacing: 12) {
                labelText
                Spacer(minLength: 0)
                valueText.lineLimit(1)
            }
            VStack(alignment: .leading, spacing: 3) {
                labelText
                valueText.fixedSize(horizontal: false, vertical: true)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .accessibilityElement(children: .combine)
    }

    private var labelText: some View {
        label
            .textStyle(.message)
            .foregroundStyle(Theme.ink)
    }

    private var valueText: some View {
        Text(verbatim: value)
            .textStyle(.code)
            .foregroundStyle(Theme.inkSecondary)
            .textSelection(.enabled)
    }
}

extension HubReach {
    /// How the app stands with its hub, in a few words.
    fileprivate var words: Text {
        switch self {
        case .connecting:
            Text("Connecting", comment: "Settings: the app is connecting to its hub.")
        case .connected:
            Text("Connected", comment: "Settings: the app is connected to its hub.")
        case .unreachable:
            Text("Can't reach it. Trying again.",
                 comment: "Settings: the hub does not answer and the app keeps retrying.")
        case .paused:
            Text("Paused while Evener is in the background",
                 comment: "Settings: the app holds no connection while it is in the background.")
        case .credentialRefused:
            Text("Refused this iPhone's credential", comment: "Settings: the hub refused the saved credential.")
        case .appNeedsUpdate:
            Text("Needs a newer Evener on this iPhone",
                 comment: "Settings: the hub needs a newer version of this app.")
        case .hubNeedsUpdate:
            Text("Needs an update on your computer. Evener checks again by itself.",
                 comment: "Settings: the hub runs a version of Evener too old for this app; the app retries.")
        }
    }
}

// MARK: About

/// This app's version and build, and the code it is built on.
private struct AboutSection: View {
    var body: some View {
        Section {
            HubFact(Text("Version", comment: "Label of this app's version in Settings."), value: AppVersion.text)
                .accessibilityIdentifier("settings.appVersion")
            NavigationLink {
                AcknowledgementsList()
            } label: {
                Text("Acknowledgements", comment: "Settings row that opens the list of third-party code.")
                    .textStyle(.message)
                    .foregroundStyle(Theme.ink)
            }
            .accessibilityIdentifier("settings.acknowledgements")
        } header: {
            Text("About Evener", comment: "Header of the section about the app in Settings.")
                .settingsCaption()
        }
    }
}

/// This build's version and build number, as its Info.plist states them.
private enum AppVersion {
    static let text: String = {
        let info = Bundle.main.infoDictionary
        let version = info?["CFBundleShortVersionString"] as? String ?? ""
        let build = info?["CFBundleVersion"] as? String ?? ""
        return build.isEmpty ? version : "\(version) (\(build))"
    }()
}

// MARK: Shared look

extension View {
    /// A section's header or footer. The system's own gray falls below 4.5:1
    /// on the app's paper; the secondary ink clears it in both appearances.
    func settingsCaption() -> some View {
        foregroundStyle(Theme.inkSecondary)
    }
}
