import EvenerCore
import EvenerDesign
import SwiftUI

struct AppearanceView: View {
    @Environment(AppModel.self) private var app

    var body: some View {
        @Bindable var settings = app.settings
        PaperForm {
            Section("Color scheme") {
                Picker("Color scheme", selection: $settings.appearance) {
                    Text("System").tag(AppAppearance.system)
                    Text("Light").tag(AppAppearance.light)
                    Text("Dark").tag(AppAppearance.dark)
                }
                .modifier(SettingsPickerStyle())
                .accessibilityIdentifier("appearance.scheme")
            }
            Section {
                SizeStepper(title: "Text size", choices: AppTextSize.allCases, selection: $settings.textSize) {
                    switch $0 {
                    case .smallest: "Smallest"
                    case .verySmall: "Very small"
                    case .smaller: "Smaller"
                    case .system: "iPhone default"
                    case .larger: "Larger"
                    case .extraLarge: "Extra large"
                    }
                }
                .accessibilityIdentifier("appearance.textSize")
                SizeStepper(title: "Code size", choices: AppCodeSize.allCases, selection: $settings.codeSize) {
                    switch $0 {
                    case .smallest: "Smallest"
                    case .verySmall: "Very small"
                    case .smaller: "Smaller"
                    case .followText: "Follow text size"
                    case .larger: "Larger"
                    case .extraLarge: "Extra large"
                    }
                }
                .accessibilityIdentifier("appearance.codeSize")
            } footer: {
                Text("Text sizes are relative to your iPhone setting, but text in Evener stops growing two steps below the iPhone's largest. Code size also applies to files, diffs and logs.")
            }
            Section("Spacing") {
                Picker("Spacing", selection: $settings.spacing) {
                    Text("Compact").tag(AppSpacing.compact)
                    Text("Comfortable").tag(AppSpacing.comfortable)
                }
                .modifier(SettingsPickerStyle())
                .accessibilityIdentifier("appearance.spacing")
            }
            Section("Preview") {
                AppearanceSample()
                    .padding(.vertical, 6)
            }
            Section {
                Button("Use iPhone text sizes") {
                    settings.textSize = .system
                    settings.codeSize = .followText
                }
                .disabled(settings.textSize == .system && settings.codeSize == .followText)
                .accessibilityIdentifier("appearance.systemSizes")
            }
        }
        .navigationTitle(Text("Appearance"))
        .toolbarTitleDisplayMode(.inline)
    }
}

/// Segments fit at everyday sizes. A menu gives each choice its full width at accessibility sizes.
struct SettingsPickerStyle: ViewModifier {
    @Environment(\.dynamicTypeSize) private var typeSize

    func body(content: Content) -> some View {
        if typeSize.isAccessibilitySize {
            content.pickerStyle(.menu)
        } else {
            content.pickerStyle(.segmented)
        }
    }
}

private struct SizeStepper<Value: Equatable>: View {
    let title: LocalizedStringKey
    let choices: [Value]
    @Binding var selection: Value
    let name: (Value) -> LocalizedStringKey

    var body: some View {
        let index = Binding(
            get: { choices.firstIndex(of: selection) ?? 0 },
            set: { selection = choices[$0] })
        Stepper(value: index, in: 0...(choices.count - 1)) {
            VStack(alignment: .leading, spacing: 3) {
                Text(title)
                    .foregroundStyle(Theme.ink)
                Text(name(selection))
                    .textStyle(.supporting)
                    .foregroundStyle(Theme.inkSecondary)
            }
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityHidden(true)
        }
        .controlSize(.large)
        .accessibilityLabel(Text(title))
        .accessibilityValue(Text(name(selection)))
    }
}

private struct AppearanceSample: View {
    @Environment(\.comfortableSpacing) private var comfortableSpacing

    var body: some View {
        VStack(alignment: .leading, spacing: comfortableSpacing ? 14 : 8) {
            Text("What changed?")
                .textStyle(.message)
                .deliveredMessageBubble()
            Text("Each endpoint now has its own retry budget.")
                .textStyle(.prose)
                .foregroundStyle(Theme.ink)
                .accessibilityIdentifier("appearance.preview.prose")
            CodeBlockView(code: "retries: 20", language: "yaml")
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("appearance.preview.code")
        }
    }
}
