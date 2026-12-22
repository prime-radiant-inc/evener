import EvenerCore
import EvenerDesign
import SwiftUI
import UIKit

/// Resolves app preferences against the person's system size, outside any
/// overrides applied to the window and its presented controllers.
struct ReadingPreferences: ViewModifier {
    /// The largest size text and code are drawn at, whatever the person's
    /// system size and their choices in the app.
    static let largestSize = DynamicTypeSize.accessibility3

    let settings: AppSettings?
    @State private var systemSize = DynamicTypeSize(UIApplication.shared.preferredContentSizeCategory) ?? .large
    @Environment(\.scenePhase) private var scenePhase

    func body(content: Content) -> some View {
        let sizes = Self.sizes(
            system: systemSize, text: settings?.textSize ?? .system, code: settings?.codeSize ?? .followText)
        let text = sizes.text
        let code = sizes.code
        content
            .dynamicTypeSize(text.category)
            .environment(\.readingTextScale, text.scale)
            .environment(\.readingCodeScale, code.scale)
            .environment(\.readingCodeDynamicType, code.category)
            .environment(\.comfortableSpacing, settings?.spacing != .compact)
            .background {
                ReadingWindowStyle(appearance: settings?.appearance ?? .system,
                                   category: text.category == systemSize ? nil : UIContentSizeCategory(text.category))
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

    typealias Size = (category: DynamicTypeSize, scale: CGFloat)

    /// The sizes text and code are drawn at for a person whose system size
    /// is `system` and who chose `text` and `code` in the app.
    static func sizes(system: DynamicTypeSize, text: AppTextSize, code: AppCodeSize) -> (text: Size, code: Size) {
        (size(system: system, offset: text.offset), size(system: system, offset: text.offset + code.offset))
    }

    private static func size(system: DynamicTypeSize, offset: Int) -> Size {
        let system = min(system, largestSize)
        let sizes = DynamicTypeSize.allCases.filter { $0 <= largestSize }
        guard let base = sizes.firstIndex(of: system) else { return (system, 1) }
        let index = base + offset
        let category = sizes[min(max(0, index), sizes.count - 1)]
        if system.isAccessibilitySize { return (max(system, category), 1) }
        // UIKit has no category below extra small. Offer two further reading sizes
        // while leaving the system controls and their hit targets at that category.
        return (category, index >= 0 ? 1 : index == -1 ? 0.90 : 0.80)
    }
}

private extension AppTextSize {
    var offset: Int {
        switch self {
        case .smallest: -5
        case .verySmall: -3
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
        case .smallest: -5
        case .verySmall: -3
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
