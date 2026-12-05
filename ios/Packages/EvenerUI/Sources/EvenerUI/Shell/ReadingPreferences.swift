import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// Resolves app preferences against the person's system size, outside any
/// overrides applied to the window and its presented controllers.
struct ReadingPreferences: ViewModifier {
    let settings: AppSettings?
    @State private var systemSize = DynamicTypeSize(UIApplication.shared.preferredContentSizeCategory) ?? .large
    @Environment(\.scenePhase) private var scenePhase

    func body(content: Content) -> some View {
        let text = size(from: systemSize, by: settings?.textSize.offset ?? 0)
        let code = size(from: text, by: settings?.codeSize.offset ?? 0)
        content
            .dynamicTypeSize(text)
            .environment(\.readingCodeDynamicType, code)
            .environment(\.comfortableSpacing, settings?.spacing != .compact)
            .background {
                ReadingWindowStyle(appearance: settings?.appearance ?? .system,
                                   category: text == systemSize ? nil : UIContentSizeCategory(text))
                    .frame(width: 0, height: 0)
                    .accessibilityHidden(true)
            }
            .onReceive(NotificationCenter.default.publisher(for: UIContentSizeCategory.didChangeNotification)) { _ in
                updateSystemSize()
            }
            .onChange(of: scenePhase) { _, phase in
                if phase == .active { updateSystemSize() }
            }
    }

    private func updateSystemSize() {
        systemSize = DynamicTypeSize(UIApplication.shared.preferredContentSizeCategory) ?? .large
    }

    private func size(from base: DynamicTypeSize, by offset: Int) -> DynamicTypeSize {
        let sizes = DynamicTypeSize.allCases
        guard let index = sizes.firstIndex(of: base) else { return base }
        let adjusted = sizes[min(max(sizes.startIndex, index + offset), sizes.endIndex - 1)]
        return systemSize.isAccessibilitySize ? max(systemSize, adjusted) : adjusted
    }
}

private extension AppTextSize {
    var offset: Int {
        switch self {
        case .smaller: -1
        case .system: 0
        case .larger: 1
        case .extraLarge: 2
        }
    }
}

private extension AppCodeSize {
    var offset: Int {
        switch self {
        case .smaller: -1
        case .followText: 0
        case .larger: 1
        case .extraLarge: 2
        }
    }
}

/// UIKit owns presentation chrome, including the Duo's detached panels.
/// The window supplies the same live appearance and text size to each one.
private struct ReadingWindowStyle: UIViewRepresentable {
    let appearance: AppAppearance
    let category: UIContentSizeCategory?

    func makeUIView(context: Context) -> WindowStyleView { WindowStyleView() }

    func updateUIView(_ view: WindowStyleView, context: Context) {
        view.appearance = appearance
        view.category = category
        view.apply()
    }

    final class WindowStyleView: UIView {
        var appearance = AppAppearance.system
        var category: UIContentSizeCategory?

        override func didMoveToWindow() {
            super.didMoveToWindow()
            apply()
        }

        func apply() {
            guard let window else { return }
            let style: UIUserInterfaceStyle = switch appearance {
            case .system: .unspecified
            case .light: .light
            case .dark: .dark
            }
            if window.overrideUserInterfaceStyle != style { window.overrideUserInterfaceStyle = style }
            if let category {
                if !window.traitOverrides.contains(UITraitPreferredContentSizeCategory.self)
                    || window.traitOverrides.preferredContentSizeCategory != category {
                    window.traitOverrides.preferredContentSizeCategory = category
                }
            } else if window.traitOverrides.contains(UITraitPreferredContentSizeCategory.self) {
                window.traitOverrides.remove(UITraitPreferredContentSizeCategory.self)
            }
        }
    }
}
