import SwiftUI
import UIKit

/// The native roles mirror the shared Evener palette in
/// `appwire-client/typescript/palette.ts`. Increased Contrast strengthens
/// text, controls, and their boundaries while retaining each role's hue.
public enum Theme {
    /// Page, surface, and inset (code or command output).
    public static let paper = Color(light: Tone(0xF6F7F9), dark: Tone(0x111214))
    public static let raised = Color(light: Tone(0xFFFFFF), dark: Tone(0x1D2025))
    public static let inset = Color(light: Tone(0xF2F4F7), dark: Tone(0x191C21))

    /// Camera letterboxing stays black in either appearance.
    public static let cameraBackdrop = Color.black

    public static let ink = Color(
        light: Tone(0x1A1D23), dark: Tone(0xF1F3F6),
        increasedContrastLight: Tone(0x111214), increasedContrastDark: Tone(0xFFFFFF)
    )
    public static let inkSecondary = Color(
        light: Tone(0x555B66), dark: Tone(0xB2B7C0),
        increasedContrastLight: Tone(0x343943), increasedContrastDark: Tone(0xDDE0E6)
    )
    public static let inkTertiary = Color(
        light: Tone(0x5C626D), dark: Tone(0x9AA1AC),
        increasedContrastLight: Tone(0x414650), increasedContrastDark: Tone(0xC5CAD3)
    )
    public static let onInk = Color(light: Tone(0xFFFFFF), dark: Tone(0x111214))

    public static let hairline = Color(
        light: Tone(0xD5D9E0), dark: Tone(0x333842),
        increasedContrastLight: Tone(0x828995), increasedContrastDark: Tone(0x707987)
    )
    public static let edge = Color(
        light: Tone(0xA7AEBA), dark: Tone(0x4C535F),
        increasedContrastLight: Tone(0x69717D), increasedContrastDark: Tone(0x939CAA)
    )
    public static let wash = Color(light: Tone(0xE7EAEF), dark: Tone(0x252931))

    /// The primary action uses an adaptive indigo fill and contrasting label.
    public static let accent = Color(
        light: Tone(0x4F5BF5), dark: Tone(0x8A96FF),
        increasedContrastLight: Tone(0x3840CC), increasedContrastDark: Tone(0xAEB8FF)
    )
    public static let onAccent = Color(light: Tone(0xFFFFFF), dark: Tone(0x111214))
    public static let accentInk = Color(
        light: Tone(0x3A44D6), dark: Tone(0x96A1FF),
        increasedContrastLight: Tone(0x2832A8), increasedContrastDark: Tone(0xBFC7FF)
    )
    /// The web accent wash leaves room for the working ring to clear 3:1 against the row.
    public static let selectedRow = Color(light: Tone(0xE1E8FF), dark: Tone(0x2B3041))
        .mix(with: paper, by: 0.2)
    /// Found text uses the web selection wash with primary ink.
    public static let selection = Color(light: Tone(0xB1C2FF), dark: Tone(0x454C74))

    /// Solid brand indigo for delivered messages and the system switch's white thumb.
    public static let accentFill = Color(
        light: Tone(0x4F5BF5), dark: Tone(0x4F5BF5),
        increasedContrastLight: Tone(0x3840CC), increasedContrastDark: Tone(0x3840CC)
    )
    public static let onFill = Color.white

    /// Native swipe actions draw a white label over their tint in both appearances.
    public static let destructiveAction = Color(
        light: Tone(0xBD1B21), dark: Tone(0xBD1B21),
        increasedContrastLight: Tone(0x921319), increasedContrastDark: Tone(0x921319)
    )
    public static let secondaryAction = Color(light: Tone(0x555B66), dark: Tone(0x555B66))

    // MARK: Diffs

    /// Muted green and rose carry add and delete notation in a diff.
    public static let diffAdded = Color(light: Tone(0xDCEFE4), dark: Tone(0x16261B))

    /// Behind a removed line.
    public static let diffRemoved = Color(light: Tone(0xF3DFE8), dark: Tone(0x261722))
}

/// The colors, readable text, and quiet fills for agent state.
public enum Signal: Hashable, Sendable, CaseIterable {
    /// A person is needed: a question, an approval, a warning. Amber.
    case needsYou
    /// The agent is working. Green.
    case working
    /// The session failed. Red.
    case failed

    /// The color of the status mark itself.
    public var mark: Color {
        switch self {
        case .needsYou: Self.needsYouMark
        case .working: Self.workingMark
        case .failed: Self.failedMark
        }
    }

    /// The signal as text. It clears WCAG AA on `paper`, on `raised`, and on
    /// its own `tint` in both appearances, which `mark` in the light
    /// appearance does not.
    public var ink: Color {
        switch self {
        case .needsYou: Self.needsYouInk
        case .working: Self.workingInk
        case .failed: Self.failedInk
        }
    }

    /// A quiet ground for a chip that carries the signal's ink.
    public var tint: Color {
        switch self {
        case .needsYou: Self.needsYouTint
        case .working: Self.workingTint
        case .failed: Self.failedTint
        }
    }

    private static let needsYouMark = Color(light: Tone(0xF59E0B), dark: Tone(0xF68F3C))
    /// The rim separates the light amber mark from the page.
    static let needsYouRim = Color(
        light: Tone(0xB36C00), dark: Tone(0xF68F3C),
        increasedContrastLight: Tone(0x864000), increasedContrastDark: Tone(0xFFB879)
    )
    private static let needsYouInk = Color(
        light: Tone(0x9C4908), dark: Tone(0xF68F3C),
        increasedContrastLight: Tone(0x743300), increasedContrastDark: Tone(0xFFB879)
    )
    private static let needsYouTint = Color(light: Tone(0xFFF1E2), dark: Tone(0x3A302C))

    private static let workingMark = Color(
        light: Tone(0x189A4D), dark: Tone(0x3DBB72),
        increasedContrastLight: Tone(0x08793B), increasedContrastDark: Tone(0x73D99A)
    )
    private static let workingInk = Color(
        light: Tone(0x0F6E36), dark: Tone(0x3DBB72),
        increasedContrastLight: Tone(0x075329), increasedContrastDark: Tone(0x73D99A)
    )
    private static let workingTint = Color(light: Tone(0xE1F0E3), dark: Tone(0x253530))

    private static let failedMark = Color(
        light: Tone(0xE3474C), dark: Tone(0xEE5C61),
        increasedContrastLight: Tone(0xBC292E), increasedContrastDark: Tone(0xFF9C9F)
    )
    private static let failedInk = Color(
        light: Tone(0xBD1B21), dark: Tone(0xF17478),
        increasedContrastLight: Tone(0x921319), increasedContrastDark: Tone(0xFF9C9F)
    )
    private static let failedTint = Color(light: Tone(0xFFE5E3), dark: Tone(0x3A2A2E))
}

/// One appearance of a color: an sRGB hex value and its opacity.
struct Tone {
    let hex: UInt32
    init(_ hex: UInt32) {
        self.hex = hex
    }

    var uiColor: UIColor {
        UIColor(
            red: CGFloat((hex >> 16) & 0xFF) / 255,
            green: CGFloat((hex >> 8) & 0xFF) / 255,
            blue: CGFloat(hex & 0xFF) / 255,
            alpha: 1
        )
    }
}

extension Color {
    /// A color that follows the appearance, and Increase Contrast when the
    /// role has a stronger variant.
    init(
        light: Tone,
        dark: Tone,
        increasedContrastLight: Tone? = nil,
        increasedContrastDark: Tone? = nil
    ) {
        let standard = (light: light.uiColor, dark: dark.uiColor)
        let increased = (
            light: (increasedContrastLight ?? light).uiColor,
            dark: (increasedContrastDark ?? dark).uiColor
        )
        self.init(uiColor: UIColor { traits in
            let pair = traits.accessibilityContrast == .high ? increased : standard
            return traits.userInterfaceStyle == .dark ? pair.dark : pair.light
        })
    }
}

extension View {
    /// System controls, links, cursors, and selections inherit the app's indigo.
    public func evenerTheme() -> some View {
        tint(Theme.accentInk)
    }
}
